package sql

import (
	"github.com/rohanthewiz/bytdb"
)

// stmtView gives a DML statement's subqueries Postgres's statement
// snapshot: the database as of the statement's start, without the
// rows the statement itself writes (N-127).
//
// Postgres runs every subquery of a statement under one snapshot taken
// when the statement starts, so its own writes stay invisible to them.
// bytdb evaluates some clauses per row, in between the statement's
// writes:
//
//	INSERT ... VALUES (r1), (r2) ON CONFLICT DO UPDATE SET v = (sub) RETURNING (sub)
//	  r1: VALUES exprs → write r1 → RETURNING
//	  r2: VALUES exprs → conflict → DO UPDATE SET/WHERE → write → RETURNING
//	      └──────────── each subquery here would see r1 ────────────┘
//
// Read through the live transaction, those subqueries saw the rows
// written before them: an upsert's DO UPDATE counted a row inserted
// earlier in the same statement, and RETURNING (select count(*) ...)
// counted the row it was returning. The clauses evaluated before any
// write (UPDATE's SET and WHERE, which UPDATE materializes first, D-29;
// DELETE's WHERE) already read the statement-start state and need
// nothing.
//
// The fix reads those clauses through a read view of the transaction
// (bytdb.Txn.ReadView) taken before the statement's first write: the
// transaction's earlier statements are in it, this statement's writes
// are not. The view is taken only for a clause that has a subquery,
// since nothing else in these clauses reads the database (column
// references read the row at hand, and nextval goes through the view to
// the transaction). An open view makes each write copy the B-tree path
// it shares, like a savepoint, so a plain INSERT must not pay for one.
//
// One per statement, made at the top of its write closure and closed
// when that returns. Every clause of the statement shares the one view
// (taken at the first clause that needs it, which is still before any
// write: the clauses are prepared before the write loop starts).
type stmtView struct {
	tx   *bytdb.Txn // the statement's transaction
	view *bytdb.Txn // nil until a clause asks for it
}

// readTx returns the transaction a clause evaluated in between the
// statement's writes should read through: the statement's view when
// the clause has a subquery (sub), else the transaction itself.
// It must be called before the statement's first write.
func (sv *stmtView) readTx(sub bool) (*bytdb.Txn, error) {
	if !sub {
		return sv.tx, nil
	}
	if sv.view == nil {
		v, err := sv.tx.ReadView()
		if err != nil {
			return nil, err
		}
		sv.view = v
	}
	return sv.view, nil
}

// close releases the view, if one was taken. Deferred by the statement.
func (sv *stmtView) close() {
	if sv.view != nil {
		sv.view.Rollback() //nolint:errcheck // releasing a read view cannot fail
		sv.view = nil
	}
}

// exprHasSub reports whether e contains a subquery (scalar, EXISTS, IN
// or ARRAY: every form parses to an *ExSub).
func exprHasSub(e Expr) bool {
	found := false
	walkExpr(e, func(x Expr) bool {
		if _, ok := x.(*ExSub); ok {
			found = true
		}
		return !found
	})
	return found
}

// boolHasSub is exprHasSub over a WHERE-style condition tree, walked as
// boolCalls walks one.
func boolHasSub(b BoolExpr) bool {
	switch n := b.(type) {
	case *Pred:
		return exprHasSub(n.Item.Ex) || (n.RItem != nil && exprHasSub(n.RItem.Ex))
	case *Cond:
		return exprHasSub(n.Ex)
	case *Not:
		return boolHasSub(n.Expr)
	case *And:
		for _, x := range n.Exprs {
			if boolHasSub(x) {
				return true
			}
		}
	case *Or:
		for _, x := range n.Exprs {
			if boolHasSub(x) {
				return true
			}
		}
	}
	return false
}

// returningHasSub reports whether a RETURNING clause has a subquery.
func returningHasSub(r *Returning) bool {
	for _, it := range r.RetItems {
		if exprHasSub(it.Ex) {
			return true
		}
	}
	return false
}

// conflictHasSub reports whether ON CONFLICT DO UPDATE's SET or WHERE
// has a subquery.
func conflictHasSub(oc *OnConflict) bool {
	if oc == nil || !oc.Update {
		return false
	}
	for _, e := range oc.SetEx {
		if exprHasSub(e) {
			return true
		}
	}
	return oc.Where != nil && boolHasSub(oc.Where)
}

// valuesHaveSub reports whether any VALUES row holds an expression with
// a subquery. Literal values are not expressions and are skipped.
func valuesHaveSub(rows [][]any) bool {
	for _, row := range rows {
		for _, v := range row {
			if e, ok := v.(Expr); ok && exprHasSub(e) {
				return true
			}
		}
	}
	return false
}
