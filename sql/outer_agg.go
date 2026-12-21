package sql

// outer_agg.go: an aggregate that belongs to an enclosing query (N-105).
//
// An aggregate call belongs to the query level of the columns it reads,
// not to the level it is written in. Postgres's rule (check_agg_arguments)
// gives a call to the innermost level among the columns its argument,
// ORDER BY and FILTER read, and to its own level when it reads none:
//
//	select x, (select sum(t.n)) from t group by x        -- 1 30 | 2 30 | 3 NULL
//	                  └──┬───┘
//	                     t.n is the outer query's column: sum is the
//	                     outer query's aggregate, computed per group of
//	                     x, and the subquery reads its result as a
//	                     constant.
//
//	select (select sum(t.n)) from t                      -- one row: 60
//	                                                        (the call makes the
//	                                                        outer query an
//	                                                        aggregate query)
//
//	select k, (select sum(t2.y * t.k) from t2) from t    -- t2.y is the subquery's:
//	                                                        its aggregate, t.k a
//	                                                        constant per run
//
// The typing pass does the work, because it is the one place that sees
// every query level's scope at once and runs once per statement:
//
//	typer.expr(ExAgg)  ──► LevelsUp = aggLevel(call, tscope chain)
//	typer.core(Select) ──► hoistOuterAggs: every call in this query's
//	                       subqueries whose LevelsUp equals its subquery
//	                       depth moves to Select.OuterAggs; an exUpAgg
//	                       is left in its place
//
//	  owner Q  ─ OuterAggs: [sum(t.n)]                   resolveAgg gives each
//	    │                       ▲                         an accumulator, fed by
//	    └─ (select ...)          │ call (pointer)          Q's scan like any of
//	          └─ exUpAgg{call} ──┘                        Q's own calls
//
// At run time an exUpAgg climbs its environment chain to the group phase
// of the query whose aggQuery holds its call (exEnv.gq), and reads that
// group's accumulator. Nested queries are always evaluated from their
// enclosing query's environment (the outer row, or here the group), so
// the climb finds the owner wherever the subquery sits: a select item,
// HAVING, ORDER BY, the subquery's own WHERE or GROUP BY, or a subquery
// nested deeper.
//
// Placement follows Postgres. A call may move to its owner only from a
// subquery in the owner's select list, HAVING or ORDER BY. Found under
// the owner's WHERE, GROUP BY, JOIN conditions or FROM functions, or
// under an UPDATE, DELETE or RETURNING, it is Postgres's 42803 refusal
// ("aggregate functions are not allowed in WHERE"); found inside one of
// the owner's own aggregates, it is "aggregate function calls cannot be
// nested".
//
// Inside the subquery the call may sit anywhere, its WHERE and FILTER
// and another aggregate's argument included: to the subquery it is a
// constant. So the refusals of an aggregate in WHERE, ON and FILTER and
// of a nested call moved from the parser, which cannot tell the levels
// apart, to the typing pass (typer.noAgg, aggNesting), which refuses
// only a call of the clause's own level. The parser now keeps an
// aggregate in WHERE or ON in a Cond leaf (parser.boolExpr), which fails
// if it is ever evaluated, so a tree the pass did not type cannot
// compare a column's value in its place.
//
// What stays refused (0A000, outerOnlyAggErr): a call the hoist does not
// reach — one in a derived table inside the subquery (lifted to a WITH
// entry by the parser, and run as a query of its own), or in a FROM
// function or LATERAL body of the subquery — and a call whose own
// argument holds a subquery, whose level would depend on the columns
// that subquery reads, which aggLevel does not follow. Each still has
// LevelsUp > 0 when an executor meets it, and accumFor refuses it there
// instead of folding a constant over the wrong rows (N-164).

import (
	"slices"

	"github.com/rohanthewiz/bytdb"
	"github.com/rohanthewiz/serr"
)

// exUpAgg stands, inside a subquery, for an aggregate call that belongs
// to an enclosing query (see the file comment). call is the call itself,
// as it sits in the owner's Select.OuterAggs: evaluation recognizes the
// owner by it, so a copy of the owner's Select (which shares the slice)
// still matches. slot is the call's index there. typ is the call's
// result type as the typing pass found it ("" when unknown). It never
// comes from the parser.
type exUpAgg struct {
	call *ExAgg
	slot int
	typ  bytdb.ColType
}

func (*exUpAgg) expr() {}

// upAggVal evaluates an exUpAgg: the current group's result of its call,
// in the query that owns the call.
//
// The owner is found by climbing env's chain to the group phase whose
// aggQuery registered the call. A level in between may be an aggregate
// query too (a subquery with sum(t2.y) of its own beside the outer call),
// so a group phase is not enough: its gq must hold this very call at
// slot. Reading the owner's group goes the two ways the group phase
// does (groupColVal): through env.grp, or in the window-over-groups
// phase through the group row, whose accumulator results follow the key
// values.
func upAggVal(env *exEnv, n *exUpAgg) (any, error) {
	for e := env; e != nil; e = e.outer {
		q := e.gq
		if q == nil || n.slot >= len(q.upCalls) || q.upCalls[n.slot] != n.call {
			continue
		}
		i := q.upAccs[n.slot]
		if e.grp != nil {
			return e.grp.accs[i].value(), nil
		}
		if k := len(q.keys) + i; k < len(e.row) {
			return e.row[k], nil
		}
		break
	}
	// Unreachable for a typed statement: the call's subquery is only
	// evaluated in its owner's group phase. Say what failed rather than
	// return a NULL that looks like an answer.
	return nil, serr.New("an outer query's aggregate is not available here",
		"function", n.call.Fn.name())
}

// level is the query level c resolves at, counted outward from ts (0:
// ts's own), the way evaluation resolves it (exEnv.lookupIn): the first
// level whose FROM claims the name decides, even when it cannot resolve
// it (an ambiguous name stays that level's error). ok is false when no
// level claims it: an unknown name, which the executor reports.
func (ts *tscope) level(c ColRef) (lvl int, ok bool) {
	for s := ts; s != nil; s = s.outer {
		if s.sc != nil {
			if _, err := s.sc.resolve(c); err == nil || s.sc.claims(c) {
				return lvl, true
			}
		}
		lvl++
	}
	return 0, false
}

// aggParts lists the expressions an aggregate call evaluates per input
// row: its argument, string_agg's delimiter, FILTER and the ORDER BY
// keys inside the call. A column argument (n.Col) is not an expression
// and is not listed.
func aggParts(n *ExAgg) []Expr {
	parts := []Expr{n.Arg, n.Sep, n.Filter}
	for _, o := range n.OrderBy {
		parts = append(parts, o.Ex)
	}
	return parts
}

// aggLevel is ExAgg.LevelsUp for a call typed in ts, as Postgres
// computes agglevelsup: the smallest level among the columns the call
// reads (min_varlevel) and the calls it holds (min_agglevel), or 0 when
// it reads neither. A held call counts by its own level, already typed,
// and is not entered: sum(max(t.n)) in a subquery is at max's level,
// which aggNesting then refuses as nested. A subquery inside the call is
// not entered either: what it reads is its own business here, and
// hoistOuterAggs keeps such a call in place (aggReadsSubquery).
func aggLevel(n *ExAgg, ts *tscope) int {
	lvl := -1
	at := func(l int) {
		if lvl < 0 || l < lvl {
			lvl = l
		}
	}
	see := func(c ColRef) {
		if l, ok := ts.level(c); ok {
			at(l)
		}
	}
	if n.Arg == nil && !n.Star {
		see(n.Col)
	}
	for _, e := range aggParts(n) {
		walkExpr(e, func(x Expr) bool {
			switch c := x.(type) {
			case *ExSub:
				return false
			case *ExAgg:
				at(c.LevelsUp)
				return false
			case *ExCol:
				see(c.Col)
			}
			return true
		})
	}
	return max(lvl, 0)
}

// aggNesting refuses a call that holds a call of its own level in its
// argument, delimiter, ORDER BY or FILTER: Postgres's "aggregate
// function calls cannot be nested", as in sum(max(x)). A held call of an
// enclosing level is a constant to this one and passes: in a subquery,
// sum(t2.y + max(t.n)) folds t2's rows with the enclosing group's
// max(t.n). The held calls are typed already, so their levels are
// known. A call's level is the smallest among the columns it reads and
// the levels of the calls it holds (aggLevel), so a held call's level
// is never below its holder's; equal is the error.
func aggNesting(n *ExAgg) error {
	var err error
	for _, e := range aggParts(n) {
		walkExpr(e, func(x Expr) bool {
			switch in := x.(type) {
			case *ExSub:
				return false // its calls belong to its own levels
			case *ExAgg:
				if in.LevelsUp == n.LevelsUp {
					err = errAggNested()
				}
				return false // what it holds is its own concern
			}
			return err == nil
		})
		if err != nil {
			return err
		}
	}
	return nil
}

// aggReadsSubquery reports whether a call's argument, delimiter, FILTER
// or ORDER BY holds a subquery.
func aggReadsSubquery(n *ExAgg) bool {
	found := false
	for _, e := range aggParts(n) {
		walkExpr(e, func(x Expr) bool {
			if _, ok := x.(*ExSub); ok {
				found = true
			}
			return !found
		})
	}
	return found
}

// aggHoist collects the calls one query takes from its subqueries
// (hoistOuterAggs). Its walks copy on write: a node is rebuilt only
// when something under it was replaced, so a subtree with nothing to
// move is shared with the typed tree it came from.
type aggHoist struct {
	calls []*ExAgg
}

// errAggNested is Postgres's refusal of an aggregate inside another of
// its own level, here reached through a subquery:
// select sum((select sum(t.n))) from t.
func errAggNested() error { return serr.New("aggregate function calls cannot be nested") }

// take handles a call found depth levels below the owner whose LevelsUp
// is depth, so the owner's. clause is the owner's clause the subquery
// sits in when the owner may not aggregate there ("WHERE", "GROUP BY",
// ...), "" in the select list, HAVING and ORDER BY; inAgg is set under
// one of the owner's own aggregates.
func (h *aggHoist) take(n *ExAgg, clause string, inAgg bool) (Expr, error) {
	switch {
	case inAgg:
		return nil, errAggNested()
	case clause != "":
		return nil, serr.New("aggregate functions are not allowed in " + clause)
	case aggReadsSubquery(n), slices.ContainsFunc(aggParts(n), func(e Expr) bool { return findAgg(e) != AggNone }):
		// Stays, refused if it runs (file comment). A call holding a
		// further-out level's call would carry it here with a level
		// counted from the subquery, so it stays too.
		return n, nil
	}
	c := *n
	c.LevelsUp = 0 // it is evaluated at the owner's level from now on
	h.calls = append(h.calls, &c)
	return &exUpAgg{call: &c, slot: len(h.calls) - 1, typ: n.upTyp}, nil
}

// own walks an expression of the owner's own level: a subquery in it is
// one level down, and the owner's own aggregate calls (LevelsUp 0) make
// anything moved out from under them a nested aggregate.
func (h *aggHoist) own(e Expr, clause string, inAgg bool) (Expr, error) {
	switch n := e.(type) {
	case nil:
		return nil, nil
	case *ExSub:
		sel, err := h.sel(n.Sel, 1, clause, inAgg)
		if err != nil || sel == n.Sel {
			return n, err
		}
		return &ExSub{Sel: sel, Typ: n.Typ}, nil
	case *ExAgg:
		if n.LevelsUp == 0 {
			inAgg = true
		}
	}
	return mapExprChildren(e, func(x Expr) (Expr, error) { return h.own(x, clause, inAgg) })
}

// nested walks an expression depth levels below the owner, where a call
// with LevelsUp == depth is the owner's.
func (h *aggHoist) nested(e Expr, depth int, clause string, inAgg bool) (Expr, error) {
	switch n := e.(type) {
	case nil:
		return nil, nil
	case *ExSub:
		sel, err := h.sel(n.Sel, depth+1, clause, inAgg)
		if err != nil || sel == n.Sel {
			return n, err
		}
		return &ExSub{Sel: sel, Typ: n.Typ}, nil
	case *ExAgg:
		if n.LevelsUp == depth {
			return h.take(n, clause, inAgg)
		}
		// Another level's call: its argument may still hold a subquery
		// with one of the owner's calls, which is a constant to it.
	}
	return mapExprChildren(e, func(x Expr) (Expr, error) { return h.nested(x, depth, clause, inAgg) })
}

// boolx walks a WHERE, HAVING or ON tree, at the owner's level (depth
// 0) or below it. Pred leaves carry no subquery and, after the typing
// pass, no call of another level (typer.boolx turns such a leaf into a
// Cond), so only Cond leaves are walked.
func (h *aggHoist) boolx(b BoolExpr, depth int, clause string, inAgg bool) (BoolExpr, error) {
	walk := func(e Expr) (Expr, error) {
		if depth == 0 {
			return h.own(e, clause, inAgg)
		}
		return h.nested(e, depth, clause, inAgg)
	}
	list := func(in []BoolExpr) ([]BoolExpr, error) {
		var out []BoolExpr
		for i, sub := range in {
			r, err := h.boolx(sub, depth, clause, inAgg)
			if err != nil {
				return nil, err
			}
			if r != sub {
				if out == nil {
					out = slices.Clone(in)
				}
				out[i] = r
			}
		}
		if out == nil {
			return in, nil
		}
		return out, nil
	}
	switch n := b.(type) {
	case *Cond:
		ex, err := walk(n.Ex)
		if err != nil || ex == n.Ex {
			return n, err
		}
		return &Cond{Ex: ex}, nil
	case *Not:
		sub, err := h.boolx(n.Expr, depth, clause, inAgg)
		if err != nil || sub == n.Expr {
			return n, err
		}
		return &Not{Expr: sub}, nil
	case *And:
		subs, err := list(n.Exprs)
		if err != nil || slices.Equal(subs, n.Exprs) {
			return n, err
		}
		return &And{Exprs: subs}, nil
	case *Or:
		subs, err := list(n.Exprs)
		if err != nil || slices.Equal(subs, n.Exprs) {
			return n, err
		}
		return &Or{Exprs: subs}, nil
	}
	return b, nil
}

// sel walks a subquery depth levels below the owner: every clause of it,
// since a constant from the owner may be read anywhere in a subquery
// (Postgres takes (select count(*) from t2 group by sum(t.n)), a key that
// is the same for every row). Its UNION arms sit at its own depth. Not
// entered, so their calls stay (file comment): its WITH bodies, and its
// FROM functions and LATERAL bodies, whose typed form lives in
// FromItem.fn rather than in the expressions walked here.
func (h *aggHoist) sel(s *Select, depth int, clause string, inAgg bool) (*Select, error) {
	if s == nil {
		return nil, nil
	}
	c := *s
	changed := false
	expr := func(p *Expr) error {
		r, err := h.nested(*p, depth, clause, inAgg)
		if err != nil {
			return err
		}
		if r != *p {
			*p, changed = r, true
		}
		return nil
	}
	boolx := func(p *BoolExpr) error {
		r, err := h.boolx(*p, depth, clause, inAgg)
		if err != nil {
			return err
		}
		if r != *p {
			*p, changed = r, true
		}
		return nil
	}
	c.Items = slices.Clone(s.Items)
	for i := range c.Items {
		if err := expr(&c.Items[i].Ex); err != nil {
			return nil, err
		}
	}
	if err := boolx(&c.Where); err != nil {
		return nil, err
	}
	c.From = slices.Clone(s.From)
	for k := range c.From {
		if err := boolx(&c.From[k].On); err != nil {
			return nil, err
		}
	}
	c.GroupBy = slices.Clone(s.GroupBy)
	for i := range c.GroupBy {
		if err := expr(&c.GroupBy[i].Ex); err != nil {
			return nil, err
		}
	}
	if err := boolx(&c.Having); err != nil {
		return nil, err
	}
	c.OrderBy = slices.Clone(s.OrderBy)
	for i := range c.OrderBy {
		if err := expr(&c.OrderBy[i].Ex); err != nil {
			return nil, err
		}
	}
	c.Union = slices.Clone(s.Union)
	for i := range c.Union {
		arm, err := h.sel(s.Union[i].Sel, depth, clause, inAgg)
		if err != nil {
			return nil, err
		}
		if arm != s.Union[i].Sel {
			c.Union[i].Sel, changed = arm, true
		}
	}
	if !changed {
		return s, nil
	}
	return &c, nil
}

// hoistOuterAggs moves into s.OuterAggs the calls in s's subqueries that
// belong to s, and refuses the ones s may not aggregate where they sit
// (see the file comment). s is a typed core; the result shares every
// part of s that held nothing to move. The typing pass calls it at the
// end of each core while any call of an outer level is pending
// (typer.upAggs), so a statement without one pays nothing.
func hoistOuterAggs(s *Select) (*Select, error) {
	h := &aggHoist{}
	c := *s
	// The places an aggregate of s may be: rewritten.
	var items []SelectItem
	for i, it := range s.Items {
		ex, err := h.own(it.Ex, "", false)
		if err != nil {
			return nil, err
		}
		if ex != it.Ex {
			if items == nil {
				items = slices.Clone(s.Items)
			}
			items[i].Ex = ex
		}
	}
	if items != nil {
		c.Items = items
	}
	having, err := h.boolx(s.Having, 0, "", false)
	if err != nil {
		return nil, err
	}
	if having != s.Having {
		c.Having = having
	}
	// A set operation's ORDER BY sorts the combined rows by output
	// column; Postgres allows no expression there to aggregate in.
	if len(s.Union) == 0 {
		var order []OrderItem
		for i, o := range s.OrderBy {
			ex, err := h.own(o.Ex, "", false)
			if err != nil {
				return nil, err
			}
			if ex != o.Ex {
				if order == nil {
					order = slices.Clone(s.OrderBy)
				}
				order[i].Ex = ex
			}
		}
		if order != nil {
			c.OrderBy = order
		}
	}
	// The places it may not be, with Postgres's words: walked only to
	// refuse (take errors before it replaces anything there).
	if _, err := h.boolx(s.Where, 0, "WHERE", false); err != nil {
		return nil, err
	}
	for _, g := range s.GroupBy {
		if _, err := h.own(g.Ex, "GROUP BY", false); err != nil {
			return nil, err
		}
	}
	for _, f := range s.From {
		if _, err := h.boolx(f.On, 0, "JOIN conditions", false); err != nil {
			return nil, err
		}
		switch {
		case f.fn == nil:
		case f.fn.sub != nil:
			// A LATERAL body is typed one level below the FROM it sits
			// in, with the items to its left as that level's scope.
			if _, err := h.sel(f.fn.sub, 1, "FROM clause of their own query level", false); err != nil {
				return nil, err
			}
		default:
			for _, call := range f.fn.calls {
				if _, err := h.own(call, "functions in FROM", false); err != nil {
					return nil, err
				}
			}
		}
	}
	// take is the only walk step that replaces a node, and it records
	// every call it replaces: no call, no change.
	if len(h.calls) == 0 {
		return s, nil
	}
	c.OuterAggs = append(slices.Clip(s.OuterAggs), h.calls...)
	return &c, nil
}

// refuseOuterAggs refuses, with Postgres's 42803, a call of the
// statement's own level found in a subquery of an UPDATE, DELETE or
// INSERT clause (clause names it: "UPDATE", "WHERE", "RETURNING"). A
// data-changing statement aggregates nothing.
func refuseOuterAggs(clause string, exprs ...Expr) error {
	h := &aggHoist{}
	for _, e := range exprs {
		if _, err := h.own(e, clause, false); err != nil {
			return err
		}
	}
	return nil
}

// refuseOuterAggsBool is refuseOuterAggs for a WHERE tree.
func refuseOuterAggsBool(clause string, b BoolExpr) error {
	_, err := (&aggHoist{}).boolx(b, 0, clause, false)
	return err
}

// mapExprChildren returns e with f applied to each subexpression
// walkExpr visits directly (a window frame's offsets excepted: they are
// row-independent constants), rebuilding e only when f changed one.
// Every other field of the node is kept, so the typing pass's records
// (ExArith.Kind, ExCast.From, ExArray.Types, ...) survive.
func mapExprChildren(e Expr, f func(Expr) (Expr, error)) (Expr, error) {
	changed := false
	var err error
	one := func(x Expr) Expr {
		if err != nil || x == nil {
			return x
		}
		var r Expr
		if r, err = f(x); err == nil && r != x {
			changed = true
			return r
		}
		return x
	}
	list := func(xs []Expr) []Expr {
		var out []Expr
		for i, x := range xs {
			if r := one(x); r != x {
				if out == nil {
					out = slices.Clone(xs)
				}
				out[i] = r
			}
		}
		if out == nil {
			return xs
		}
		return out
	}
	order := func(os []OrderItem) []OrderItem {
		var out []OrderItem
		for i, o := range os {
			if r := one(o.Ex); r != o.Ex {
				if out == nil {
					out = slices.Clone(os)
				}
				out[i].Ex = r
			}
		}
		if out == nil {
			return os
		}
		return out
	}
	var c Expr
	switch n := e.(type) {
	case *ExAgg:
		cp := *n
		cp.Arg, cp.Sep, cp.Filter, cp.OrderBy = one(n.Arg), one(n.Sep), one(n.Filter), order(n.OrderBy)
		c = &cp
	case *ExWindow:
		cp := *n
		cp.Arg, cp.Offset, cp.Default = one(n.Arg), one(n.Offset), one(n.Default)
		cp.Sep, cp.Filter = one(n.Sep), one(n.Filter)
		cp.Partition, cp.OrderBy = list(n.Partition), order(n.OrderBy)
		c = &cp
	case *ExAnd:
		c = &ExAnd{Exprs: list(n.Exprs)}
	case *ExOr:
		c = &ExOr{Exprs: list(n.Exprs)}
	case *ExNot:
		cp := *n
		cp.E = one(n.E)
		c = &cp
	case *ExCmp:
		cp := *n
		cp.L, cp.R = one(n.L), one(n.R)
		c = &cp
	case *ExAny:
		cp := *n
		cp.L, cp.R = one(n.L), one(n.R)
		c = &cp
	case *ExIsNull:
		cp := *n
		cp.E = one(n.E)
		c = &cp
	case *ExBetween:
		cp := *n
		cp.E, cp.Lo, cp.Hi = one(n.E), one(n.Lo), one(n.Hi)
		c = &cp
	case *ExDistinct:
		cp := *n
		cp.L, cp.R = one(n.L), one(n.R)
		c = &cp
	case *ExIn:
		cp := *n
		cp.E, cp.List = one(n.E), list(n.List)
		c = &cp
	case *ExCase:
		cp := *n
		cp.Operand, cp.Else = one(n.Operand), one(n.Else)
		var whens []ExWhen
		for i, w := range n.Whens {
			when, then := one(w.When), one(w.Then)
			if when != w.When || then != w.Then {
				if whens == nil {
					whens = slices.Clone(n.Whens)
				}
				whens[i] = ExWhen{When: when, Then: then}
			}
		}
		if whens != nil {
			cp.Whens = whens
		}
		c = &cp
	case *ExFunc:
		cp := *n
		cp.Args = list(n.Args)
		c = &cp
	case *ExCast:
		cp := *n
		cp.E = one(n.E)
		c = &cp
	case *ExIndex:
		cp := *n
		cp.E, cp.Idx = one(n.E), one(n.Idx)
		c = &cp
	case *ExArray:
		cp := *n
		cp.Elems = list(n.Elems)
		c = &cp
	case *ExArith:
		cp := *n
		cp.L, cp.R = one(n.L), one(n.R)
		c = &cp
	default:
		return e, nil // a leaf, or a node with no expression children
	}
	if err != nil {
		return nil, err
	}
	if !changed {
		return e, nil
	}
	return c, nil
}
