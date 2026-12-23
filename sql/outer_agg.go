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
// The hoist also reaches into the subquery's FROM (N-164): its FROM
// functions and LATERAL bodies, whose typed form is FromItem.fn, and its
// derived tables. The parser lifts a derived table to a WITH entry of
// the statement, run per run of its subquery (deferred, N-103) with the
// subquery's outer row as its enclosing row, so it sits at the
// subquery's depth. typePending keeps its body as typed against those
// scopes (CTE.scoped), the hoist rewrites that body, and the deferred
// entry runs the rewritten body instead of typing the bound one again.
//
//	select x, (select s from (select sum(t.n) s) dt) from t group by x
//	          └─ S, depth 1 ─┘└─ *derived*1, depth 1 too: sum(t.n) moves
//	                             to the top query's OuterAggs, and the
//	                             body reads its exUpAgg
//
// A call whose own parts hold a subquery counts what that subquery reads
// toward its level, as Postgres does (levelFrame, below): sum(t.n +
// (select t.k)) is the enclosing query's call, sum(t.n + (select t2.y))
// in a subquery from t2 that subquery's own.
//
// A moved call may itself hold a call of a level further out, directly
// or through a subquery (N-165). It keeps it when it moves, and the
// further-out query takes it from there in its own hoist, which walks
// each query's OuterAggs beside its clauses (aggHoist.upCalls):
//
//	select x, (select (select sum(t2.y + max(t.n))) from t2 limit 1)
//	from t group by x                                  -- 1 106 | 2 146 | 3 NULL
//
//	  T  top       OuterAggs: [max(t.n)] ◄───────────────┐ 2. T's hoist
//	  └─ M  from t2  OuterAggs: [sum(t2.y + max(t.n))] ──┘    (exUpAgg left
//	      │                          ▲                         in sum's argument)
//	      └─ S  (select sum(...)) ───┘ 1. M's hoist (exUpAgg left in S)
//
// max's LevelsUp is 2, counted from S, where it is written; found in M's
// OuterAggs it is one level below T. The levels are not rewritten when a
// call moves: ExAgg.moved records the distance instead, and the walk of
// its parts starts that much deeper. That keeps right every level inside
// them, whatever sits in between (a subquery, a derived table's body, a
// LATERAL body, a call that moved within the parts).
//
// What stays refused (0A000, outerOnlyAggErr): a call the hoist leaves
// where it is written (take), because the typing pass could not settle
// its level (ExAgg.pinned: part of a subquery in its parts went
// untyped). It still has LevelsUp > 0 when an executor meets it, and
// accumFor refuses it there instead of folding a constant over the wrong
// rows.

import (
	"errors"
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
// not entered: a call whose parts hold one takes its level from the
// levelFrame the typing pass kept while typing them instead (N-164).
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

// --- the level of a call whose parts hold a subquery (N-164) ---
//
// Postgres's check_agg_arguments walks into the subqueries of a call's
// argument, ORDER BY and FILTER too: a column read d levels inside one,
// at varlevelsup v counted from where it is read, counts as level v - d
// from the call, and is ignored when that is negative (the subquery's own
// column); the same for a call inside one, by its agglevelsup.
//
//	select x, (select sum(t.n + (select t.k))) from t group by x
//	                  └────────┬──────────┘
//	          t.n: level 1 ─┘  └─ t.k: level 2 from (select t.k), d = 1
//	                               → 1 from the call: sum is t's (33 | 33 | NULL)
//
//	select k, (select sum(t.n + (select t2.y)) from t2) from t
//	                               └─ t2.y: level 1 from inside, d = 1
//	                                  → 0: sum is the subquery's own
//
// aggLevel cannot follow those columns: the scopes that resolve them are
// gone once the subquery is typed. So while the typing pass types such a
// call's parts it keeps a levelFrame open (typer.aggCall), and every
// column and call it types in there, at whatever depth, is noted in it,
// with the scope it was typed in: the distance from that scope out to
// the call's own is the d above.
//
// A frame can only miss columns, never invent them, and a missed column
// can only make the level come out too high: a call moved to an owner
// it does not belong to, folding a constant there, is a wrong answer.
// So where the pass leaves part of the subquery untyped (an unknown
// table, a FROM function that does not type, a derived table it cannot
// type in place) the frame is marked unsure, and a call whose level
// came out above 0 is pinned where it is written. It is refused when it
// runs (0A000), as every such call was before N-164.

// levelFrame collects, while one aggregate call's parts are typed, the
// levels of the columns and calls typed inside them, counted outward
// from base, the scope the call itself is typed in. typer.core opens one
// around a FROM function whose arguments hold a subquery as well, to
// learn whether anything in there reads the items to its left (N-166).
type levelFrame struct {
	base   *tscope
	minVar int // smallest level among the columns noted; -1: none
	minAgg int // smallest level among the calls noted; -1: none
	// unsure: some part of the call's parts went untyped, so a column
	// may have been missed (see above).
	unsure bool
}

// note records a column (call false) or an aggregate call read at ts
// that belongs lvl levels out from ts.
func (f *levelFrame) note(ts *tscope, lvl int, call bool) {
	d := 0
	s := ts
	for s != nil && s != f.base {
		s, d = s.outer, d+1
	}
	if s == nil {
		// Typed somewhere the frame's scope does not enclose: nothing
		// the pass does, but nothing to rely on either.
		f.unsure = true
		return
	}
	rel := lvl - d
	if rel < 0 {
		return // the subquery's own column or call
	}
	m := &f.minVar
	if call {
		m = &f.minAgg
	}
	if *m < 0 || rel < *m {
		*m = rel
	}
}

// level is the call's level from what the frame noted, Postgres's
// min(min_varlevel, min_agglevel), 0 when it noted nothing; held is the
// smallest level among the calls it holds, -1 for none.
func (f *levelFrame) level() (lvl, held int) {
	lvl = f.minVar
	if f.minAgg >= 0 && (lvl < 0 || f.minAgg < lvl) {
		lvl = f.minAgg
	}
	return max(lvl, 0), f.minAgg
}

// colRef is the typing pass's step for every column reference it types
// by name: it is noted in the open frames, and resolved. The type is ""
// for a name the check lets pass.
//
// A name that does not resolve is refused here, before any row is read,
// as Postgres refuses it at analysis (42703, 42702, 42P01). Evaluation
// looks an expression's names up only when a row reaches them, so
//
//	update a set y = nosuch
//	select case when nosuch = 1 then 1 end from a
//	select nosuch + 1 where false
//
// all succeeded on an empty table, behind a filter that kept no row, or
// in a branch not taken, and a typo passed its test to fail later. The
// check began with subquery bodies (N-113), then ON (N-183), and covers
// every clause since N-184. The error is scope.resolve's, the one
// evaluation raises.
//
// The exception is a chain that reads a system catalog: client tools
// send catalog queries naming columns bytdb's catalogs do not have, in
// branches that never run, and those work as long as nothing evaluates
// them (scopeHasCatalog).
//
// A derived table's body that the With pass types with no enclosing
// scope (withEntries, CTE.InSub) fails here on an enclosing query's
// column. That makes the entry pending, and typePending types it again
// from the FROM that names it, against its real scopes.
func (t *typer) colRef(c ColRef, ts *tscope) (bytdb.ColType, error) {
	t.noteCol(c, ts)
	typ, err := ts.resolve(c)
	if err == nil || ts.hasCatalog() {
		return typ, nil
	}
	t.nameErr = err
	return "", err
}

// isNameErr reports whether err is the failure of a name to resolve
// (colRef), which is the statement's error wherever the pass meets it.
// Other failures of a derived table's body or a function in FROM wait
// for evaluation to report them, if it ever gets there.
func (t *typer) isNameErr(err error) bool {
	return err != nil && t.nameErr != nil && errors.Is(err, t.nameErr)
}

// noteCol notes a column reference typed at ts in the open frames. A
// name no level claims is left to the executor, which reports it, but
// a frame cannot count it, so it is unsure; while withEntries probes a
// derived table's body it is an enclosing query's column
// (typer.probeOuter).
func (t *typer) noteCol(c ColRef, ts *tscope) {
	if len(t.frames) == 0 && !t.probeOuter {
		return
	}
	lvl, ok := ts.level(c)
	if !ok {
		t.readsOuter = t.readsOuter || t.probeOuter
		t.noteUnsure()
		return
	}
	for _, f := range t.frames {
		f.note(ts, lvl, false)
	}
}

// noteKeyCol notes a GROUP BY or ORDER BY key written as a bare column,
// which the pass otherwise leaves for the executor, in the open frames.
// A name that may be one of the query's own output columns is the
// query's own, however an enclosing query names its columns: ORDER BY
// reads an output name first, and GROUP BY one of its own FROM's
// columns, then an output name (Postgres's rules), before either looks
// outward.
func (t *typer) noteKeyCol(c ColRef, items []SelectItem, ts *tscope) {
	if (len(t.frames) == 0 && !t.probeOuter) || c.Name == "" {
		return
	}
	if c.Table == "" && slices.ContainsFunc(items, func(it SelectItem) bool { return outputNamed(it, c.Name) }) {
		return
	}
	t.noteCol(c, ts)
}

// outputNamed reports whether a select item's output column may be
// named name: its alias, a column's own name, a literal's, a call's or
// an expression's, as a result names them.
func outputNamed(it SelectItem, name string) bool {
	switch {
	case it.As != "":
		return it.As == name
	case it.Ex != nil:
		return exprName(it.Ex) == name
	case it.Agg != AggNone:
		return it.Agg.name() == name
	case it.IsLit:
		return it.LitName == name || name == "?column?"
	}
	return it.Col.Name == name
}

// noteAgg notes, in the open frames, an aggregate call typed at ts that
// belongs lvl levels out from ts.
func (t *typer) noteAgg(lvl int, ts *tscope) {
	for _, f := range t.frames {
		f.note(ts, lvl, true)
	}
}

// noteUnsure marks every open frame unsure: part of what they enclose
// was not typed, or not as it will run. It counts the gap, too, for the
// body being typed around it (typer.gaps).
func (t *typer) noteUnsure() {
	t.gaps++
	for _, f := range t.frames {
		f.unsure = true
	}
}

// dropFrame closes f if it is the innermost open frame. aggCall closes
// its frame once its parts are typed and again, by defer, on its way
// out, so the second call is a no-op.
func (t *typer) dropFrame(f *levelFrame) {
	if n := len(t.frames); n > 0 && t.frames[n-1] == f {
		t.frames[n-1] = nil
		t.frames = t.frames[:n-1]
	}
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
// or ORDER BY holds a subquery. It runs for every call the typing pass
// types (typer.aggCall), so it walks the parts in place rather than
// through aggParts, whose slice cost the pass an allocation per call.
func aggReadsSubquery(n *ExAgg) bool {
	if exprHasSub(n.Arg) || exprHasSub(n.Sep) || exprHasSub(n.Filter) {
		return true
	}
	for _, o := range n.OrderBy {
		if exprHasSub(o.Ex) {
			return true
		}
	}
	return false
}

// anyAggIn reports whether an aggregate call is written anywhere in s
// (selectHasAgg looks at its select items only): its items, ORDER BY,
// GROUP BY, WHERE, HAVING, ON conditions, FROM function arguments,
// UNION arms and every subquery among them, in the legacy item shapes
// too (sum(x) as a SelectItem or a Pred item). Only such a body can
// hold a call an enclosing query must take (N-164), so withEntries
// probes no other.
func anyAggIn(s *Select) bool {
	if s == nil {
		return false
	}
	item := func(it SelectItem) bool { return it.Agg != AggNone || exprHasAgg(it.Ex) }
	if slices.ContainsFunc(s.Items, item) ||
		slices.ContainsFunc(s.OrderBy, func(o OrderItem) bool { return item(o.SelectItem) }) ||
		slices.ContainsFunc(s.GroupBy, func(g GroupItem) bool { return exprHasAgg(g.Ex) }) ||
		boolHasAgg(s.Where) || boolHasAgg(s.Having) {
		return true
	}
	for _, f := range s.From {
		if boolHasAgg(f.On) || slices.ContainsFunc(f.FuncArgs, exprHasAgg) {
			return true
		}
	}
	return slices.ContainsFunc(s.Union, func(u UnionArm) bool { return anyAggIn(u.Sel) })
}

// exprHasAgg is anyAggIn for an expression, its subqueries entered.
func exprHasAgg(e Expr) bool {
	found := false
	walkExpr(e, func(x Expr) bool {
		switch n := x.(type) {
		case *ExAgg, *exUpAgg:
			found = true
		case *ExSub:
			found = anyAggIn(n.Sel)
			return false
		}
		return !found
	})
	return found
}

// boolHasAgg is anyAggIn for a WHERE-style tree.
func boolHasAgg(b BoolExpr) bool {
	switch n := b.(type) {
	case *Pred:
		return n.Item.Agg != AggNone || exprHasAgg(n.Item.Ex) ||
			(n.RItem != nil && (n.RItem.Agg != AggNone || exprHasAgg(n.RItem.Ex)))
	case *Cond:
		return exprHasAgg(n.Ex)
	case *Not:
		return boolHasAgg(n.Expr)
	case *And:
		return slices.ContainsFunc(n.Exprs, boolHasAgg)
	case *Or:
		return slices.ContainsFunc(n.Exprs, boolHasAgg)
	}
	return false
}

// aggHoist collects the calls one query takes from its subqueries
// (hoistOuterAggs). Its walks copy on write: a node is rebuilt only
// when something under it was replaced, so a subtree with nothing to
// move is shared with the typed tree it came from.
type aggHoist struct {
	calls []*ExAgg
	// derived resolves a FROM name to a derived table the typing pass
	// typed against its real enclosing scopes (typer.derived, N-164):
	// its body is walked where a FROM inside a subquery names it.
	derived map[string]*CTE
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
	case n.pinned, aggReadsSubquery(n) && !n.deepLevel:
		// Stays, refused if it runs (file comment): its level is in
		// doubt (pinned, or a subquery in its parts the typing pass
		// never measured).
		return n, nil
	}
	c := *n
	// It is evaluated at the owner's level from now on; what it holds
	// keeps levels counted from where it was written (N-165).
	c.LevelsUp, c.moved = 0, n.LevelsUp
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

// upCalls walks the calls a query depth levels below the owner took from
// its own subqueries (its OuterAggs): one may hold a call of the
// owner's (N-165, file comment). The parts are walked at the depth they
// were written at, moved levels below the query that now evaluates them,
// since that is where the levels inside them count from.
//
// A call that gave one up is rewritten in place, not copied: the exUpAgg
// left where it was written finds its accumulator by this pointer
// (upAggVal). The node is this statement's own, made by the take that
// moved it, so nothing else shares it. The report says whether any was
// rewritten, so that the body of a derived table counts as changed
// (derivedBody) even when nothing else in it did.
func (h *aggHoist) upCalls(calls []*ExAgg, depth int, clause string, inAgg bool) (bool, error) {
	changed := false
	for _, call := range calls {
		r, err := mapExprChildren(call, func(x Expr) (Expr, error) {
			return h.nested(x, depth+call.moved, clause, inAgg)
		})
		if err != nil {
			return false, err
		}
		if r != Expr(call) {
			*call, changed = *r.(*ExAgg), true
		}
	}
	return changed, nil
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
// is the same for every row), and the calls it took from its own
// subqueries (upCalls). Its UNION arms sit at its own depth, and
// so do its FROM functions' calls and the bodies of the derived tables
// in its FROM (each typed with the subquery's enclosing scopes, not
// below it); a LATERAL body sits one level further down (N-164).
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
		f := &c.From[k]
		if err := boolx(&f.On); err != nil {
			return nil, err
		}
		switch {
		case f.fn != nil:
			// A FROM function or LATERAL body of the subquery (N-164):
			// its typed form is what runs, so it is what is rewritten.
			fn, err := h.fromFunc(f.fn, depth, clause, inAgg)
			if err != nil {
				return nil, err
			}
			if fn != f.fn {
				f.fn, changed = fn, true
			}
		case f.FuncArgs == nil:
			// A derived table: its body lives in the statement's WITH,
			// and is rewritten there (derivedBody); this FROM item, a
			// name, stays as it is.
			if err := h.derivedBody(f.Table, depth, clause, inAgg); err != nil {
				return nil, err
			}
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
	up, err := h.upCalls(s.OuterAggs, depth, clause, inAgg)
	if err != nil {
		return nil, err
	}
	if !changed && !up {
		return s, nil
	}
	return &c, nil
}

// fromFunc walks a FROM function item of a query depth levels below the
// owner (N-164): its typed calls sit at that query's level (their scope
// is the query's enclosing ones, plus the items to their left), and a
// LATERAL body one level below it, as typer.core typed them. The verdict
// is rebuilt only when a call moved: execution reads calls and sub, the
// walkers read FuncArgs, which keep the call as written (a correlated
// reference to the walkers, which is what an exUpAgg is too).
func (h *aggHoist) fromFunc(ft *fromFuncType, depth int, clause string, inAgg bool) (*fromFuncType, error) {
	if ft.err != nil {
		return ft, nil // never runs: the scan build raises ft.err
	}
	if ft.sub != nil {
		sub, err := h.sel(ft.sub, depth+1, clause, inAgg)
		if err != nil || sub == ft.sub {
			return ft, err
		}
		c := *ft
		c.sub, c.calls = sub, []Expr{&ExSub{Sel: sub}}
		return &c, nil
	}
	var calls []Expr
	for i, call := range ft.calls {
		r, err := h.nested(call, depth, clause, inAgg)
		if err != nil {
			return nil, err
		}
		if r != call {
			if calls == nil {
				calls = slices.Clone(ft.calls)
			}
			calls[i] = r
		}
	}
	if calls == nil {
		return ft, nil
	}
	c := *ft
	c.calls = calls
	return &c, nil
}

// derivedBody walks the body of the derived table a FROM item of a
// subquery names, when the typing pass typed it against its real
// enclosing scopes (CTE.scoped, N-164). The parser lifted the derived
// table to a WITH entry of the statement, which runs per run of the
// subquery (deferred, N-103) with the subquery's own outer row as its
// enclosing row: it sees the queries around the subquery, not the
// subquery's FROM, so it sits at the subquery's depth.
//
//	select x, (select s from (select sum(t.n) s) dt) from t group by x
//	          └─ S, depth 1 ─┘└─ *derived*1, depth 1: sum(t.n) is LevelsUp 1,
//	                                                   t's call
//
// The body is rewritten in place on the CTE, whose value is the typed
// statement's own WITH element, and marked hoisted so that its runs use
// it as it stands. A walk that only refuses (WHERE, GROUP BY, ...)
// fails before take replaces anything, so it changes nothing here.
func (h *aggHoist) derivedBody(name string, depth int, clause string, inAgg bool) error {
	cte := h.derived[name]
	if cte == nil || cte.scoped == nil {
		return nil
	}
	body, err := h.sel(cte.scoped, depth, clause, inAgg)
	if err != nil || body == cte.scoped {
		return err
	}
	cte.scoped, cte.hoisted = body, true
	return nil
}

// hoistOuterAggs moves into s.OuterAggs the calls in s's subqueries that
// belong to s, and refuses the ones s may not aggregate where they sit
// (see the file comment). s is a typed core; the result shares every
// part of s that held nothing to move. The typing pass calls it at the
// end of each core while any call of an outer level is pending
// (typer.upAggs), so a statement without one pays nothing.
func hoistOuterAggs(s *Select, derived map[string]*CTE) (*Select, error) {
	h := &aggHoist{derived: derived}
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
func refuseOuterAggs(derived map[string]*CTE, clause string, exprs ...Expr) error {
	h := &aggHoist{derived: derived}
	for _, e := range exprs {
		if _, err := h.own(e, clause, false); err != nil {
			return err
		}
	}
	return nil
}

// refuseOuterAggsBool is refuseOuterAggs for a WHERE tree.
func refuseOuterAggsBool(derived map[string]*CTE, clause string, b BoolExpr) error {
	_, err := (&aggHoist{derived: derived}).boolx(b, 0, clause, false)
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
