package sql

// srf_window.go: set-returning functions in a window's PARTITION BY or
// ORDER BY (N-101).
//
// Postgres computes a window's PARTITION BY and ORDER BY expressions
// below the WindowAgg, as part of the window's input rows. A set
// function among them makes that input a ProjectSet, so the rows expand
// before any window runs, and every window of the query sees the
// expanded rows, not only the one whose definition holds the call:
//
//	select count(*) over (), count(*) over (partition by generate_series(1, 2)) from t
//
//	t (4 rows) ──▶ ProjectSet: generate_series(1, 2) ──▶ WindowAgg ──▶ 8 rows of (8, 4)
//
// bytdb does the same with one extra column per expression. Each
// distinct window-definition expression that holds a set function is
// evaluated once per step of its input row's expansion, and the value
// is appended to the row (winSRFInputs.expand). The window definitions
// are rewritten to read those columns (exOrd), so computeWindow
// partitions and sorts the expanded rows with no change of its own:
//
//	input row      x  n                         (FROM columns, or a group row)
//	expanded rows  x  n  | gs(1,2)              one per step, width + k = column of exprs[k]
//	window def     PARTITION BY gs(1,2)  ──▶  PARTITION BY exOrd{width + 0}
//
// The select list and the query's ORDER BY run above the WindowAgg.
// Postgres's planner matches their subexpressions against what the
// window input already computes (split_pathtarget_at_srfs, then
// setrefs): a subexpression equal to a whole window-definition
// expression reads that column instead of expanding again. Over a 4-row
// t, with PARTITION BY generate_series(1, 2):
//
//	select generate_series(1, 2), ...          8 rows: the item reads the column
//	select generate_series(1, 2) + 1, ...      8 rows: so does a subexpression
//	select generate_series(1, 3), ...          24 rows: a call of its own expands above
//
// and the match is on whole expressions only: beside PARTITION BY
// generate_series(1, 2) + x, a select item generate_series(1, 2) is
// 16 rows, since the window input holds the sum, not the call.
// winSRFInputs.match does this matching. What is left of the select
// list's calls expands above the windows (srfExpand, N-083).
//
// The aggregate + window path is the same over group rows: Postgres's
// ProjectSet sits between the Agg and the WindowAgg, so the groups that
// HAVING kept expand before the windows run, and the definitions'
// expressions are already rewritten onto the group phase
// (aggQuery.rewriteWindow).
//
// A set function in a frame offset stays refused, as in Postgres
// (windowSRF).

import (
	"slices"

	"github.com/rohanthewiz/bytdb"
)

// winSRFInputs is the window input expansion of one query: the
// distinct window-definition expressions holding a set function, and
// the set that steps their calls.
type winSRFInputs struct {
	sc *scope
	// width is the input rows' width; expanded row column width+k holds
	// exprs[k]'s value.
	width int
	// exprs are the expressions as the window definitions hold them, in
	// first-seen order, for matching. keys[k] is exprs[k]'s exprKey, ""
	// when exprKey cannot render it (an outer column it cannot resolve):
	// structural equality decides then.
	exprs []Expr
	keys  []string
	types []bytdb.ColType
	// evals is a copy of exprs with the calls rewritten out into set's
	// exSRFRef slots: what each expansion step evaluates.
	evals []Expr
	set   *srfSet
}

// windowDefHasSRF reports whether a window's PARTITION BY or ORDER BY
// holds a set function: the expressions computed below the WindowAgg.
func windowDefHasSRF(w *ExWindow) bool {
	for _, p := range w.Partition {
		if exprHasSRF(p) {
			return true
		}
	}
	for _, o := range w.OrderBy {
		if exprHasSRF(o.Ex) {
			return true
		}
	}
	return false
}

// windowSRFInputs collects the window input expansion of wins, whose
// input rows are width columns wide. It returns nil and wins unchanged
// when no definition holds a set function, the common case, at the cost
// of one walk per definition expression. Otherwise each window with such
// an expression is replaced by a copy whose expression reads its column:
// wins are the statement's own nodes (a prepared statement runs them
// again), so they are never written to.
//
// Two windows with the same expression (PARTITION BY g in one, ORDER BY
// g in another) share one column, as they share one target entry in
// Postgres. Expressions that differ but hold the same call, like
// generate_series(1, 2) and generate_series(1, 2) + 1, are two columns
// whose calls step in lock-step, so they read the same element on every
// row: the same answer as Postgres, which steps the call once.
func windowSRFInputs(sc *scope, wins []*ExWindow, width int) (*winSRFInputs, []*ExWindow) {
	var in *winSRFInputs
	out := wins
	for wi, w := range wins {
		if !windowDefHasSRF(w) {
			continue
		}
		if in == nil {
			in = &winSRFInputs{sc: sc, width: width}
			out = slices.Clone(wins)
		}
		c := *w
		c.Partition = slices.Clone(w.Partition)
		for i, p := range c.Partition {
			if exprHasSRF(p) {
				c.Partition[i] = in.column(p)
			}
		}
		c.OrderBy = slices.Clone(w.OrderBy)
		for i := range c.OrderBy {
			if exprHasSRF(c.OrderBy[i].Ex) {
				c.OrderBy[i].Ex = in.column(c.OrderBy[i].Ex)
			}
		}
		out[wi] = &c
	}
	if in == nil {
		return nil, wins
	}
	in.evals = slices.Clone(in.exprs)
	in.set = selectSRFs(in.evals) // never nil: every expression holds a call
	return in, out
}

// column returns the read of e's input column, adding the column when e
// is new.
func (in *winSRFInputs) column(e Expr) Expr {
	k := in.lookup(e)
	if k < 0 {
		k = len(in.exprs)
		key, err := exprKey(in.sc, e)
		if err != nil {
			key = ""
		}
		in.exprs = append(in.exprs, e)
		in.keys = append(in.keys, key)
		in.types = append(in.types, exprType(in.sc, e))
	}
	return in.ref(k)
}

// ref reads input column k of the current (expanded) row.
func (in *winSRFInputs) ref(k int) Expr {
	return &exOrd{ord: in.width + k, typ: in.types[k]}
}

// lookup finds the input column computing e, or -1. Expressions match
// by their canonical key (so x and t.x agree, as Postgres's equal() on
// resolved Vars does) or, failing that, as equal trees: a key renders a
// subquery by pointer, and the aggregate path's group-phase expressions
// (exOrd reads) likewise, so two copies of one written expression are
// only equal structurally.
func (in *winSRFInputs) lookup(e Expr) int {
	key, err := exprKey(in.sc, e)
	for k, x := range in.exprs {
		if err == nil && in.keys[k] != "" && key == in.keys[k] {
			return k
		}
		if sameItemExpr(e, x) {
			return k
		}
	}
	return -1
}

// match returns e with every subexpression equal to a window input
// expression replaced by a read of its column; e itself when nothing
// matched. Only subexpressions holding a set function are tried: an
// input expression always holds one, and the rest compute the same
// value above the windows as below. The containers are srfCollect's,
// the ones a set function may sit under in the select list (the
// placement check refused CASE, COALESCE and aggregates), and only
// the paths that lead to a match are copied. A window call is not
// entered: its definition was rewritten already, and its arguments
// cannot hold a set function.
func (in *winSRFInputs) match(e Expr) Expr {
	if e == nil || !exprHasSRF(e) {
		return e
	}
	if k := in.lookup(e); k >= 0 {
		return in.ref(k)
	}
	switch n := e.(type) {
	case *ExFunc:
		c := *n
		c.Args = slices.Clone(n.Args)
		for i, a := range c.Args {
			c.Args[i] = in.match(a)
		}
		return &c
	case *ExAnd:
		c := *n
		c.Exprs = slices.Clone(n.Exprs)
		for i, s := range c.Exprs {
			c.Exprs[i] = in.match(s)
		}
		return &c
	case *ExOr:
		c := *n
		c.Exprs = slices.Clone(n.Exprs)
		for i, s := range c.Exprs {
			c.Exprs[i] = in.match(s)
		}
		return &c
	case *ExNot:
		c := *n
		c.E = in.match(n.E)
		return &c
	case *ExCmp:
		c := *n
		c.L, c.R = in.match(n.L), in.match(n.R)
		return &c
	case *ExAny:
		c := *n
		c.L, c.R = in.match(n.L), in.match(n.R)
		return &c
	case *ExIsNull:
		c := *n
		c.E = in.match(n.E)
		return &c
	case *ExBetween:
		c := *n
		c.E, c.Lo, c.Hi = in.match(n.E), in.match(n.Lo), in.match(n.Hi)
		return &c
	case *ExDistinct:
		c := *n
		c.L, c.R = in.match(n.L), in.match(n.R)
		return &c
	case *ExIn:
		c := *n
		c.E = in.match(n.E)
		c.List = slices.Clone(n.List)
		for i, s := range c.List {
			c.List[i] = in.match(s)
		}
		return &c
	case *ExCast:
		c := *n
		c.E = in.match(n.E)
		return &c
	case *ExIndex:
		c := *n
		c.E, c.Idx = in.match(n.E), in.match(n.Idx)
		return &c
	case *ExArray:
		// A struct copy keeps Types, the typing pass's element types.
		c := *n
		c.Elems = slices.Clone(n.Elems)
		for i, el := range c.Elems {
			c.Elems[i] = in.match(el)
		}
		return &c
	case *ExArith:
		// A struct copy keeps Kind and Elem (see rewriteWindows).
		c := *n
		c.L, c.R = in.match(n.L), in.match(n.R)
		return &c
	}
	return e
}

// matchAll applies match to each expression of exprs, in place.
func (in *winSRFInputs) matchAll(exprs []Expr) {
	for i, ex := range exprs {
		exprs[i] = in.match(ex)
	}
}

// expand runs every input row through the expansion: one output row
// per step, the input's columns followed by each expression's value.
// An input whose sets are all empty yields no rows, as a ProjectSet
// does (PARTITION BY generate_series(1, 0) leaves the query empty). The
// rows are charged to the row budget as they are made (srfExpand), and
// env.row is left nil.
func (in *winSRFInputs) expand(env *exEnv, base [][]any) ([][]any, error) {
	rows, err := srfExpand(env, in.set, len(base), func(i int) []any {
		env.row = base[i]
		return base[i]
	}, in.evals)
	env.row = nil
	return rows, err
}

// levels is the ProjectSet depth of the expansion, for EXPLAIN.
func (in *winSRFInputs) levels() int {
	return len(in.set.levels)
}

// matchWindowInputs rewrites the group phase's outputs and sort keys to
// read the window input columns in. A sort key that is an output keeps
// sharing that output's expression, since sortOutput tells them apart
// by pointer (groupSRFs then reads the output's column rather than
// stepping a copy of its calls).
func (q *aggQuery) matchWindowInputs(in *winSRFInputs) {
	done := make(map[Expr]Expr, len(q.outs))
	for i, ex := range q.outs {
		m := in.match(ex)
		done[ex] = m
		q.outs[i] = m
	}
	for i := range q.sorts {
		if m, ok := done[q.sorts[i].ex]; ok {
			q.sorts[i].ex = m
			continue
		}
		q.sorts[i].ex = in.match(q.sorts[i].ex)
	}
}
