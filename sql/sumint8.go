package sql

import "github.com/rohanthewiz/bytdb"

// sumint8.go: SUM over a bigint argument totals as numeric (N-094).
//
// Postgres sums int2 and int4 into bigint, and int8 into numeric, so
// sum(bigint) never overflows: a total past 2^63-1 is simply a larger
// numeric. bytdb has one integer type in expressions (TInt, which
// describes as int8), and only a stored column remembers its declared
// width (Column.IntBytes). Treating every integer argument as int8
// would make sum(int4_col) and sum(1) numeric, where Postgres says
// bigint, so the widening applies only where the argument is KNOWN to
// be int8:
//
//	argument                         int8?   why
//	-------------------------------  ------  ------------------------------
//	bigint column of a stored table  yes     IntBytes 0 is bigint
//	int/smallint column              no      IntBytes 4 / 2
//	CTE, derived, view, catalog col  no      their width is not tracked, so
//	                                         they keep the old bigint total
//	x::bigint, int8(x)               yes     the cast names the width
//	literal outside int4's range     yes     Postgres types it int8
//	a + b, a * b, CASE, coalesce...  if any operand is (int4 op int8 is int8)
//	nextval, currval, lastval ...    yes     they return bigint
//
// Anything else stays on the old path (an int64 total that raises
// "bigint out of range"), which is what Postgres does for the int4
// arguments it most likely is. A widened SUM is accumulated as a
// numeric argument: integers still add into the int64 running total,
// which folds into the exact decimal total only when the next addition
// would overflow (accum.add), and value() returns the exact total, so
// the common case pays nothing per row.

// colLookup resolves a column reference for int8Expr: the column, and
// whether it belongs to a stored table (virtual tables don't track an
// integer width). ok is false when the reference does not resolve.
type colLookup func(ColRef) (c bytdb.Column, stored bool, ok bool)

// colLookup adapts a scope to int8Expr.
func (sc *scope) colLookup() colLookup {
	return func(c ColRef) (bytdb.Column, bool, bool) {
		if sc == nil {
			return bytdb.Column{}, false, false
		}
		ord, err := sc.resolve(c)
		if err != nil {
			return bytdb.Column{}, false, false
		}
		return sc.column(ord), sc.storedOrd(ord), true
	}
}

// storedOrd reports whether ordinal ord belongs to a stored table:
// a virtual one (CTE, derived table, view, system catalog, function in
// FROM) carries rows, or the empty non-nil marker.
func (sc *scope) storedOrd(ord int) bool {
	return sc.tables[sc.tableOf(ord)].rows == nil
}

// colLookup adapts a typing scope, innermost block first, as colType
// resolves.
func (ts *tscope) colLookup() colLookup {
	return func(c ColRef) (bytdb.Column, bool, bool) {
		for s := ts; s != nil; s = s.outer {
			if s.sc == nil {
				continue
			}
			if ord, err := s.sc.resolve(c); err == nil {
				return s.sc.column(ord), s.sc.storedOrd(ord), true
			}
		}
		return bytdb.Column{}, false, false
	}
}

// int8Col reports whether a column is known to be bigint.
func int8Col(c bytdb.Column, stored bool) bool {
	return stored && c.Type == bytdb.TInt && c.IntBytes == 0
}

// int8Expr reports whether an integer expression is known to be int8
// (see the table above). It answers false whenever it cannot tell.
func int8Expr(look colLookup, e Expr) bool {
	switch n := e.(type) {
	case *ExCol:
		c, stored, ok := look(n.Col)
		return ok && int8Col(c, stored)
	case *ExLit:
		if v, ok := n.Val.(int64); ok && n.Typ == "" {
			return v < -1<<31 || v > 1<<31-1
		}
	case *ExCast:
		return n.Type == "bigint" || n.Type == "int8"
	case *ExArith:
		switch n.Op {
		case "+", "-", "*", "/", "%", "&", "|", "#":
			return int8Expr(look, n.L) || int8Expr(look, n.R)
		case "<<", ">>":
			return int8Expr(look, n.L) // a shift keeps its left operand's type
		}
	case *ExCase:
		for _, w := range n.Whens {
			if int8Expr(look, w.Then) {
				return true
			}
		}
		return n.Else != nil && int8Expr(look, n.Else)
	case *ExFunc:
		switch n.Name {
		case "abs", "mod", "gcd", "lcm", "coalesce", "greatest", "least", "nullif":
			for _, a := range n.Args {
				if int8Expr(look, a) {
					return true
				}
			}
		case "nextval", "currval", "lastval", "setval":
			return true
		}
	}
	return false
}

// sumArgType is the type SUM totals an argument of type t in: numeric
// for a known int8 argument (Postgres's sum(int8) is numeric), t
// otherwise. Other aggregates take t as is (avg already totals
// integers exactly, and min/max keep the argument's type).
func sumArgType(fn AggFunc, t bytdb.ColType, int8 bool) bytdb.ColType {
	if fn == AggSum && t == bytdb.TInt && int8 {
		return bytdb.TNumeric
	}
	return t
}
