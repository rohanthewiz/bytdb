package sql

// fklookup.go: one statement's foreign-key probes, planned once
// (NP-47).
//
// Every row a statement checks used to plan its probe from scratch:
// build one equality Pred per column, planScan them (a plan, its binds
// map, the pushed slices), allocate a tableEnv (a scope and a subquery
// memo of three maps), resolve each referenced column's ordinal by name,
// and copy the key tuple out of the row. For a 10k-row INSERT into a
// child table that was 10k plans reaching the same access path each
// time: which columns carry an equality, and the Go type of each value,
// are fixed for a statement, so planScan's choice is too.
//
// An fkLookup is that work done once per (table, column list) per
// statement. Its Pred nodes are allocated once and their Vals rebound
// per probe; the plan built on the first probe is refreshed with
// plan.rebind, as a join step's inner scan is (joinStep.rowPlan); the
// env and the lent row slot are reused.
//
//	first probe:  preds.Val = vals ─▶ planScan ─▶ plan (kept) ─▶ scan
//	later probes: preds.Val = vals ─▶ plan.rebind ─────────────▶ scan
//	                                    │
//	                                    └─ exact primary-key equality: tx.Exists
//
// When the equalities are exactly the table's primary key, the plan is a
// point get, and the probe asks the engine whether the key is present
// (Txn.Exists) instead of fetching and decoding the row only to drop it.
// That is the same answer: a foreign key's columns have the referenced
// columns' types (the engine refuses others), so every value fits its
// key column, and two values that encode to one key compare equal under
// compareVals, so the residual filter a Get would run cannot reject a
// row the key found. Exists marks the key read as Get does, for
// serializable conflict detection.

import (
	"github.com/rohanthewiz/bytdb"
)

// fkPlanOnce switches the per-statement reuse on. Tests turn it off to
// run the per-row path it replaced on a twin database: every probe
// planned afresh and run as a scan (fkRowExists's work), and DELETE's
// parent re-check not skipped (np47_test.go).
var fkPlanOnce = true

type fkLookup struct {
	d     *DB
	table string
	desc  *bytdb.TableDesc
	// preds holds one equality per column, in the caller's column order;
	// each probe overwrites their Vals. expr is them as one condition,
	// the plan's residual filter, so it sees the new values too.
	preds []*Pred
	expr  BoolExpr
	// pl is planned on the first probe and rebound after. kinds records
	// the pushKind each value had when it was planned: a value of
	// another kind (impossible for stored columns of one type, checked
	// anyway as joinStep.rowPlan checks) re-plans rather than rebinding
	// a bound the plan encoded for a different type.
	pl    *plan
	kinds []pushKind
	// exists is set when pl is a point get on exactly these equalities:
	// presence of the key is the whole answer (see the file comment).
	exists bool
	env    *exEnv
	// scratch is the lent row slot an existence scan decodes into; the
	// row is never kept, only whether one matched (NP-39).
	scratch []any
}

// newFKLookup prepares probes of table by equality on cols. Nothing is
// planned until the first probe.
func (d *DB) newFKLookup(tx *bytdb.Txn, table string, desc *bytdb.TableDesc, cols []string) *fkLookup {
	l := &fkLookup{d: d, table: table, desc: desc,
		preds: make([]*Pred, len(cols)), kinds: make([]pushKind, len(cols))}
	exprs := make([]BoolExpr, len(cols))
	for i, name := range cols {
		l.preds[i] = &Pred{Item: SelectItem{Col: ColRef{Name: name}}, Op: OpEQ}
		exprs[i] = l.preds[i]
	}
	// fkRowExists always wrapped its conjuncts in an And, even one; the
	// planner reads a lone Pred and a one-element And alike, so this is
	// the same plan.
	l.expr = &And{Exprs: exprs}
	l.env = d.tableEnv(tx, table, desc)
	return l
}

// bind installs one probe's values (vals[i] for cols[i]) and returns
// the plan to run, planning on the first call or when a value's kind
// changed.
func (l *fkLookup) bind(vals []any) (*plan, error) {
	replan := l.pl == nil || !fkPlanOnce
	for i, pr := range l.preds {
		pr.Val = vals[i]
		if !replan && pushKindOf(vals[i]) != l.kinds[i] {
			replan = true
		}
	}
	if !replan {
		l.pl.rebind()
		return l.pl, nil
	}
	pl, err := planScan(l.desc, l.table, l.expr)
	if err != nil {
		return nil, err
	}
	for i, v := range vals {
		l.kinds[i] = pushKindOf(v)
	}
	l.pl = pl
	// Exists answers only when the point get is the whole condition:
	// every equality pushed, and they are the primary key's. A unique
	// key that merely contains the primary key — (id, x) beside PRIMARY
	// KEY (id) — also plans a get on id, but x = ? still has to be
	// checked on the row.
	l.exists = fkPlanOnce && pl.get != nil && pl.in == nil && len(pl.pushed) == len(l.preds) &&
		len(l.preds) == len(l.desc.PKCols)
	return pl, nil
}

// has reports whether table holds a row whose cols equal vals: the same
// answer as fkRowExists, without re-planning.
func (l *fkLookup) has(tx *bytdb.Txn, vals []any) (bool, error) {
	pl, err := l.bind(vals)
	if err != nil {
		return false, err
	}
	if l.exists {
		return tx.Exists(l.table, pl.get...)
	}
	found := false
	var slot *[]any
	if lendRows {
		slot = &l.scratch
	}
	err = scanPlan(l.d.ctx, tx, l.table, pl, l.env, slot, func(bytdb.Row) bool {
		found = true
		return false
	})
	return found, err
}

// deleteMatching deletes every row whose cols equal vals and returns
// the old images of the rows it removed: fkDeleteMatching on the kept
// plan.
func (l *fkLookup) deleteMatching(tx *bytdb.Txn, vals []any) ([][]any, error) {
	pl, err := l.bind(vals)
	if err != nil {
		return nil, err
	}
	var rows [][]any
	pks, err := collectPKs(l.d.ctx, tx, l.table, l.desc, pl, l.env, l.d.budget(), func(rowVals []any) {
		rows = append(rows, rowVals)
	})
	if err != nil {
		return nil, err
	}
	removed := make([][]any, 0, len(rows))
	for i, pk := range pks {
		ok, err := tx.Delete(l.table, pk...)
		if err != nil {
			return nil, err
		}
		if ok {
			removed = append(removed, rows[i])
		}
	}
	return removed, nil
}

// refCheck is one inbound foreign key's parent-side check, prepared
// for a statement: the referenced columns' ordinals in the parent row,
// the referencing columns' names, and the two lookups it runs — the
// parent (is the old key still there?) and the child (does anything
// still point at it?).
type refCheck struct {
	ref       bytdb.FKRef
	refOrds   []int    // parent ordinals of ref.FK.RefCols; -1 when a column is gone
	childCols []string // the child's referencing columns, by name
	parent    *fkLookup
	child     *fkLookup
	key       []any // the probe's key tuple, reused row to row
}

// newRefChecks prepares the parent-side checks of desc's inbound
// foreign keys. Lookups are created on first use.
func newRefChecks(desc *bytdb.TableDesc, refs []bytdb.FKRef) []refCheck {
	out := make([]refCheck, len(refs))
	for i, r := range refs {
		rc := refCheck{ref: r, refOrds: make([]int, len(r.FK.RefCols)),
			childCols: fkChildCols(&r), key: make([]any, len(r.FK.RefCols))}
		for j, name := range r.FK.RefCols {
			rc.refOrds[j] = desc.ColIndex(name)
		}
		out[i] = rc
	}
	return out
}

// tuple fills rc.key with a parent row's referenced-key values. ok is
// false when any is NULL (or its column is gone): a NULL key tuple can
// never be referenced. fkRefTuple, without the per-row name lookups and
// slice.
func (rc *refCheck) tuple(vals []any) bool {
	for i, ord := range rc.refOrds {
		if ord < 0 || vals[ord] == nil {
			return false
		}
		rc.key[i] = vals[ord]
	}
	return true
}
