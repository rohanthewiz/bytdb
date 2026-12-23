package sql

// srf.go: set-returning functions (N-077) — generate_series, unnest,
// regexp_matches and regexp_split_to_table — in FROM and in a plain
// SELECT's select list.
//
// A set function is an ordinary library entry (funcs.go) whose set
// field replaces eval: given its non-NULL arguments it opens an
// iterator over its rows. Typing goes through the same typ rule as any
// function, so Describe, column types and argument casts need nothing
// new. Evaluating one where a single value is expected (WHERE, VALUES,
// a CASE branch the placement check did not see) is Postgres's runtime
// refusal, "set-returning function called in context that cannot
// accept a set".
//
// Both placements share one evaluator, srfRunner, which steps several
// calls in lock-step, Postgres 10+'s rule (ProjectSet): one output row
// per step, each call contributing its next element, a call that has
// run out contributing NULL, until every call has run out.
//
//	generate_series(1,3)  unnest('{a,b}')        out
//	        1                  a          ──▶  (1, a)
//	        2                  b          ──▶  (2, b)
//	        3              (exhausted)    ──▶  (3, NULL)
//	   (exhausted)         (exhausted)    ──▶  stop
//
// In FROM, a function item becomes a virtual table (scopeTable.fn)
// whose rows are produced when the join starts (runJoin), once per
// join run: a correlated subquery's FROM function sees the outer row
// it is running for, which is what psql's catalog queries need
// (generate_series(0, array_upper(pr.prattrs, 1)) inside a correlated
// subquery). Arguments that read the FROM items to their left make
// the function lateral (N-083): it runs per combined row of those items
// instead (fromFuncScan.streamAt).
// A multi-argument unnest(a, b) is one unnest call per array, and a
// scalar function in FROM (SELECT * FROM lower('X')) is a one-row
// table, both as in Postgres.
//
// In the select list, each SELECT path rewrites every set-returning
// call into an exSRFRef placeholder (srfSet), steps the calls once per
// row it would otherwise project, and evaluates the select expressions
// once per step with the placeholders reading the current elements.
// Sorting, DISTINCT, OFFSET and LIMIT then see the expanded rows, as in
// Postgres. Where that row comes from depends on the path (N-083):
//
//	plain SELECT        each joined row           (execSelect)
//	aggregate           each group HAVING kept    (execSelectAgg)
//	window              each row, windows already computed
//	aggregate + window  each group row, windows already computed
//
// which is Postgres's plan shape, ProjectSet above Agg and WindowAgg:
// select count(*), generate_series(1, 2) from t counts first, then
// repeats the count twice, and a window sees the unexpanded rows.
//
// A set function in a window's PARTITION BY or ORDER BY runs below the
// windows instead, so they all see the expanded rows, and a select item
// equal to such an expression reads its value rather than expanding
// again (N-101; srf_window.go).
//
// A set function in GROUP BY runs below the aggregation instead
// (aggScanGroups): each joined row expands before it is grouped, so
// select generate_series(1, n) g, count(*) from t group by g counts the
// expanded rows per g. A select item that is the GROUP BY expression
// reads the group's key, as any grouped expression does, and does not
// expand again.
//
// A set function in another's arguments is Postgres's stacked
// ProjectSet: calls are leveled by nesting depth, the innermost level
// steps first, and each of its rows runs the next level, whose calls
// read the inner elements through their placeholders. Calls at one
// depth step together in lock-step, wherever they sit in the list:
//
//	select generate_series(1, 2) a, generate_series(1, generate_series(1, 3)) b
//
//	level 1  gs(1,2) ‖ gs(1,3)     (1,1) (2,2) (NULL,3)
//	level 2  gs(1, level-1 value)  b: 1 | 1,2 | 1,2,3   ─▶ six rows

import (
	"slices"
	"strconv"
	"strings"

	"github.com/rohanthewiz/bytdb"
	"github.com/rohanthewiz/bytdb/decimal"
	"github.com/rohanthewiz/bytdb/interval"
	"github.com/rohanthewiz/serr"
)

// srfIter yields a set function's rows one at a time; ok is false once
// the set is exhausted. Iterators are lazy so generate_series(1, 1e9)
// under a LIMIT, or one the row budget stops, never materializes the
// whole series.
type srfIter func() (v any, ok bool, err error)

// sliceIter iterates a precomputed list (unnest's elements, regexp
// matches): those functions must read their whole input anyway.
func sliceIter(vals []any) srfIter {
	i := 0
	return func() (any, bool, error) {
		if i >= len(vals) {
			return nil, false, nil
		}
		v := vals[i]
		i++
		return v, true, nil
	}
}

// isSetFunc reports whether name (an internal name: citext versions
// carry their ~ci suffix) is a set-returning library function.
func isSetFunc(name string) bool {
	f, ok := scalarFuncs[name]
	return ok && f.set != nil
}

// isSRFCall reports whether e is a set-returning function call.
func isSRFCall(e Expr) bool {
	f, ok := e.(*ExFunc)
	return ok && isSetFunc(f.Name)
}

// exprHasSRF reports whether e contains a set-returning call outside
// any subquery (a subquery's select list is its own business).
func exprHasSRF(e Expr) bool {
	found := false
	walkExpr(e, func(x Expr) bool {
		if isSRFCall(x) {
			found = true
		}
		return !found
	})
	return found
}

// boolHasSRF is exprHasSRF over a lowered condition's expression leaves.
func boolHasSRF(b BoolExpr) bool {
	switch n := b.(type) {
	case *Cond:
		return exprHasSRF(n.Ex)
	case *Pred:
		return exprHasSRF(n.Item.Ex) || (n.RItem != nil && exprHasSRF(n.RItem.Ex))
	case *Not:
		return boolHasSRF(n.Expr)
	case *And:
		for _, sub := range n.Exprs {
			if boolHasSRF(sub) {
				return true
			}
		}
	case *Or:
		for _, sub := range n.Exprs {
			if boolHasSRF(sub) {
				return true
			}
		}
	}
	return false
}

// --- errors ---

// errSRFContext is Postgres's run-time refusal of a set function where
// a single value is needed (0A000). The typing pass rejects the
// placements it can see with errSRFNotAllowed first; this is the
// backstop for the rest (INSERT VALUES, UPDATE SET, a DEFAULT).
func errSRFContext() error {
	return serr.New("set-returning function called in context that cannot accept a set")
}

// errSRFNotAllowed is Postgres's placement refusal (0A000), naming the
// clause or construct: "set-returning functions are not allowed in
// WHERE".
func errSRFNotAllowed(where string) error {
	return serr.New("set-returning functions are not allowed in " + where)
}

// srfLateralHint is the hint Postgres attaches to the refusals of a set
// function inside an expression that needs one value per row (CASE,
// COALESCE, an aggregate's or a window's arguments). The advice works
// here since implicit LATERAL did (N-083).
const srfLateralHint = "You might be able to move the set-returning function into a LATERAL FROM item."

// errSRFInside refuses a set function under a construct that cannot
// take a set, with Postgres's hint.
func errSRFInside(msg string) error {
	return serr.New(msg, "hint", srfLateralHint)
}

// notUnique is Postgres's refusal of a call whose untyped arguments fit
// several overloads equally well (42725): unnest('{1,2}'), which could
// be any array type.
func notUnique(name string, types []bytdb.ColType) error {
	names := make([]string, len(types))
	for i, t := range types {
		names[i] = pgTypeName(t)
	}
	return serr.New("function "+name+"("+strings.Join(names, ", ")+") is not unique",
		"hint", "Could not choose a best candidate function. You might need to add explicit type casts.")
}

// --- placement (typing pass) ---

// checkSRFPlacement enforces where set functions may appear in one
// typed SELECT core, with Postgres's errors where Postgres refuses too:
//
//	WHERE, JOIN ... ON, HAVING            not allowed (Postgres's wording)
//	CASE / COALESCE / aggregate / window  not allowed inside (Postgres's wording)
//	  arguments, window frame offsets
//	FROM function arguments               must appear at top level of FROM
//	select list, ORDER BY, GROUP BY,      allowed, in any SELECT shape, and
//	  another set function's arguments    nested (N-083)
//	PARTITION BY / ORDER BY of a window   allowed: expands the window's input (N-101)
func checkSRFPlacement(s *Select) error {
	for _, it := range s.From {
		if boolHasSRF(it.On) {
			return errSRFNotAllowed("JOIN conditions")
		}
		for _, a := range it.FuncArgs {
			if exprHasSRF(a) {
				return serr.New("set-returning functions must appear at top level of FROM")
			}
		}
	}
	if boolHasSRF(s.Where) {
		return errSRFNotAllowed("WHERE")
	}
	if boolHasSRF(s.Having) {
		return errSRFNotAllowed("HAVING")
	}
	// Every statement passes through here, so an expression without a
	// set function costs one walk; only one with a call gets the
	// construct-by-construct check. A GROUP BY written as a position or
	// an output name reaches its select item's expression, which the
	// select-list loop checks.
	for _, g := range s.GroupBy {
		if exprHasSRF(g.Ex) {
			if err := srfNesting(g.Ex); err != nil {
				return err
			}
		}
	}
	for _, it := range s.Items {
		if exprHasSRF(it.Ex) {
			if err := srfNesting(it.Ex); err != nil {
				return err
			}
		}
	}
	for _, o := range s.OrderBy {
		if exprHasSRF(o.Ex) {
			if err := srfNesting(o.Ex); err != nil {
				return err
			}
		}
	}
	return nil
}

// srfNesting checks the constructs a set function may not sit under
// within an allowed expression. Each forbidding construct is tested
// over its whole subtree, so depth does not matter: a set function
// anywhere below a CASE is "in CASE". Another set function is not such
// a construct: generate_series(1, generate_series(1, 3)) is a stacked
// expansion (srfSet). Neither is a window call whose PARTITION BY or
// ORDER BY holds one, since that expression is computed below the
// windows (N-101): coalesce(count(*) over (partition by
// generate_series(1, 2)), 0) is as allowed as the window call alone, so
// those constructs test their subtree without entering window calls.
// The window call is still walked into, and windowSRF and the cases
// here check its own expressions.
func srfNesting(e Expr) error {
	var err error
	walkExpr(e, func(x Expr) bool {
		if err != nil {
			return false
		}
		switch n := x.(type) {
		case *ExFunc:
			if n.Name == "coalesce" && srfOutsideWindows(n) {
				err = errSRFInside("set-returning functions are not allowed in COALESCE")
				return false
			}
		case *ExCase:
			if srfOutsideWindows(n) {
				err = errSRFInside("set-returning functions are not allowed in CASE")
				return false
			}
		case *ExAgg:
			if srfOutsideWindows(n) {
				err = errSRFInside("aggregate function calls cannot contain set-returning function calls")
				return false
			}
		case *ExWindow:
			err = windowSRF(n)
			return err == nil
		}
		return true
	})
	return err
}

// windowSRF sorts a set function in a window call by where it sits, as
// Postgres does: in the call's own arguments it is refused like an
// aggregate's; in a frame offset it is "not allowed in window
// definitions"; in PARTITION BY or the window's ORDER BY it expands the
// rows before the windows run (a ProjectSet below the WindowAgg; N-101,
// srf_window.go), so it is allowed, subject to srfNesting's checks of
// those expressions.
func windowSRF(w *ExWindow) error {
	if exprHasSRF(w.Arg) || exprHasSRF(w.Offset) || exprHasSRF(w.Default) || exprHasSRF(w.Sep) || exprHasSRF(w.Filter) {
		return errSRFInside("window function calls cannot contain set-returning function calls")
	}
	if w.Frame != nil && (exprHasSRF(w.Frame.Start.Offset) || exprHasSRF(w.Frame.End.Offset)) {
		return errSRFNotAllowed("window definitions")
	}
	return nil
}

// srfOutsideWindows is exprHasSRF without entering window calls: a set
// function in a window's PARTITION BY or ORDER BY runs below the
// windows (N-101), not where the call sits. One in a window's
// arguments or frame is windowSRF's refusal either way.
func srfOutsideWindows(e Expr) bool {
	found := false
	walkExpr(e, func(x Expr) bool {
		if _, ok := x.(*ExWindow); ok {
			return false
		}
		if isSRFCall(x) {
			found = true
		}
		return !found
	})
	return found
}

// --- the lock-step runner ---

// srfRunner steps a list of expressions in lock-step (see the file
// comment). Each is a set-returning call, iterated, or — for a scalar
// function in FROM — any expression, which contributes one row.
type srfRunner struct {
	exprs []Expr
}

// run evaluates every call's arguments against env, opens the sets and
// calls emit once per output row with cur[i] the i'th expression's
// current element. cur is reused between calls; emit must not keep it.
// emit returning false stops the run early (a LIMIT reached, an error
// recorded by the caller).
//
// A strict set function with a NULL argument returns no rows, so it
// opens as an exhausted set: generate_series(1, NULL) and unnest(NULL)
// are empty, as in Postgres. The statement's cancellation is polled
// every 1024 steps, since a long series costs no scan to poll from.
func (r *srfRunner) run(env *exEnv, emit func(cur []any) bool) error {
	iters := make([]srfIter, len(r.exprs))
	for i, ex := range r.exprs {
		it, err := openSet(env, ex)
		if err != nil {
			return err
		}
		iters[i] = it
	}
	cur := make([]any, len(r.exprs))
	for step := 1; ; step++ {
		if step%1024 == 0 && env != nil && env.d != nil && env.d.ctx != nil {
			if err := env.d.ctx.Err(); err != nil {
				return serr.Wrap(err, "state", "statement canceled")
			}
		}
		live := false
		for i, it := range iters {
			cur[i] = nil
			if it == nil {
				continue
			}
			v, ok, err := it()
			if err != nil {
				return err
			}
			if !ok {
				iters[i] = nil
				continue
			}
			cur[i], live = v, true
		}
		if !live || !emit(cur) {
			return nil
		}
	}
}

// openSet starts one runner expression's rows: a set function's
// iterator over its evaluated arguments, or a single row holding a
// scalar expression's value.
func openSet(env *exEnv, ex Expr) (srfIter, error) {
	call, ok := ex.(*ExFunc)
	var f *scalarFunc
	if ok {
		f = scalarFuncs[call.Name]
	}
	if f == nil || f.set == nil {
		v, err := evalEx(env, ex)
		if err != nil {
			return nil, err
		}
		return sliceIter([]any{v}), nil
	}
	args := make([]any, len(call.Args))
	for i, a := range call.Args {
		v, err := evalEx(env, a)
		if err != nil {
			return nil, err
		}
		if v == nil && !f.nullSafe {
			return nil, nil // strict: no rows
		}
		args[i] = v
	}
	if len(args) < f.min || (f.max >= 0 && len(args) > f.max) {
		return nil, serr.New("wrong number of arguments", "function", call.Name, "got", strconv.Itoa(len(args)))
	}
	return f.set(args)
}

// --- the select list ---

// exSRFRef reads the current element of a select list's (or GROUP BY's)
// idx'th set-returning call from env.srf. selectSRFs rewrites each call
// into one (srfCollect.rewrite); it never comes from the parser.
type exSRFRef struct{ idx int }

func (*exSRFRef) expr() {}

// srfCollect gathers the set-returning calls rewrite takes out of
// one list of expressions, each with its nesting depth: 1 for a call
// whose arguments hold no set function, else one more than the deepest
// call in its arguments. calls[i] is the call exSRFRef{idx: i} reads,
// with its own arguments already rewritten, so a nested call reads the
// inner call's element instead of re-running it.
type srfCollect struct {
	calls  []Expr
	depths []int
}

// rewrite returns e with each set-returning call replaced by an
// exSRFRef, and the deepest nesting of the calls it replaced (0: none).
// Calls are appended to c innermost first, so a call's arguments only
// read slots with smaller indexes. Only the paths that lead to a call
// are copied; a subtree without one is shared. The placement check has
// already refused calls under CASE, COALESCE, an aggregate or a window,
// and a subquery is a separate query, so those containers are not
// entered.
func (c *srfCollect) rewrite(e Expr) (Expr, int) {
	if !exprHasSRF(e) {
		return e, 0
	}
	depth := 0
	rw := func(x Expr) Expr {
		r, d := c.rewrite(x)
		depth = max(depth, d)
		return r
	}
	switch n := e.(type) {
	case *ExFunc:
		cp := &ExFunc{Name: n.Name, Args: make([]Expr, len(n.Args))}
		for i, a := range n.Args {
			cp.Args[i] = rw(a)
		}
		if isSetFunc(n.Name) {
			c.calls = append(c.calls, cp)
			c.depths = append(c.depths, depth+1)
			return &exSRFRef{idx: len(c.calls) - 1}, depth + 1
		}
		return cp, depth
	case *ExAnd:
		cp := &ExAnd{Exprs: make([]Expr, len(n.Exprs))}
		for i, s := range n.Exprs {
			cp.Exprs[i] = rw(s)
		}
		return cp, depth
	case *ExOr:
		cp := &ExOr{Exprs: make([]Expr, len(n.Exprs))}
		for i, s := range n.Exprs {
			cp.Exprs[i] = rw(s)
		}
		return cp, depth
	case *ExNot:
		return &ExNot{E: rw(n.E)}, depth
	case *ExCmp:
		return &ExCmp{Op: n.Op, L: rw(n.L), R: rw(n.R)}, depth
	case *ExAny:
		return &ExAny{Op: n.Op, L: rw(n.L), R: rw(n.R), All: n.All}, depth
	case *ExIsNull:
		return &ExIsNull{E: rw(n.E), Not: n.Not}, depth
	case *ExBetween:
		cp := *n
		cp.E, cp.Lo, cp.Hi = rw(n.E), rw(n.Lo), rw(n.Hi)
		return &cp, depth
	case *ExDistinct:
		return &ExDistinct{L: rw(n.L), R: rw(n.R), Not: n.Not}, depth
	case *ExIn:
		cp := &ExIn{E: rw(n.E), Not: n.Not, List: make([]Expr, len(n.List))}
		for i, s := range n.List {
			cp.List[i] = rw(s)
		}
		return cp, depth
	case *ExCast:
		return &ExCast{E: rw(n.E), Type: n.Type, From: n.From, Func: n.Func, SignFold: n.SignFold}, depth
	case *ExIndex:
		return &ExIndex{E: rw(n.E), Idx: rw(n.Idx), Kind: n.Kind, Elem: n.Elem}, depth
	case *ExArray:
		// Types is the typing pass's record of each element's type;
		// it must survive the copy, as ExArith.Kind must (N-079).
		cp := &ExArray{Elems: make([]Expr, len(n.Elems)), Types: n.Types}
		for i, el := range n.Elems {
			cp.Elems[i] = rw(el)
		}
		return cp, depth
	case *ExArith:
		// Kind (and Elem) carry the typing pass's operator decision;
		// see rewriteWindows for why they must survive the copy.
		cp := *n
		cp.L, cp.R = rw(n.L), rw(n.R)
		return &cp, depth
	}
	// A container this rewrite does not know: leave the call in place,
	// and evaluation reports errSRFContext rather than a wrong answer.
	return e, 0
}

// srfSet is the set-returning calls of one list of per-row expressions
// (a select list with its hidden ORDER BY keys, or the GROUP BY keys),
// rewritten out into exSRFRef slots and stacked by nesting depth (see
// the file comment). levels[d] steps the calls of depth d+1 in
// lock-step; its runner's i'th expression fills slot idxs[d][i].
type srfSet struct {
	width  int // slots: one per call
	levels []srfRunner
	idxs   [][]int
}

// selectSRFs rewrites the set-returning calls out of exprs, in place,
// and returns the set that steps them. It returns nil when there are
// none, the common case, at the cost of one walk per expression.
func selectSRFs(exprs []Expr) *srfSet {
	var c srfCollect
	for i, ex := range exprs {
		if exprHasSRF(ex) {
			exprs[i], _ = c.rewrite(ex)
		}
	}
	if len(c.calls) == 0 {
		return nil
	}
	top := slices.Max(c.depths)
	set := &srfSet{width: len(c.calls), levels: make([]srfRunner, top), idxs: make([][]int, top)}
	for i, call := range c.calls {
		d := c.depths[i] - 1
		set.levels[d].exprs = append(set.levels[d].exprs, call)
		set.idxs[d] = append(set.idxs[d], i)
	}
	return set
}

// srfLevels is the number of stacked ProjectSet levels the set
// functions in exprs need: 0 with none, 1 unless calls nest. EXPLAIN
// draws one node per level. The rewrite's copies are discarded.
func srfLevels(exprs []Expr) int {
	var c srfCollect
	top := 0
	for _, ex := range exprs {
		_, d := c.rewrite(ex)
		top = max(top, d)
	}
	return top
}

// run expands one input row, positioned in env by the caller: emit runs
// once per output row with env.srf holding every call's current
// element, and returning false stops the expansion (a LIMIT reached, an
// error the caller recorded). An input whose innermost sets are all
// empty yields nothing, as in Postgres; so does an inner row whose next
// level's sets are all empty. env.srf is cleared on return.
func (s *srfSet) run(env *exEnv, emit func() bool) error {
	env.srf = make([]any, s.width)
	_, err := s.runLevel(env, 0, emit)
	env.srf = nil
	return err
}

// runLevel steps level lv's calls for the current elements of the
// levels below it, recursing per row into the level above; the top
// level's rows are the output. It reports whether to go on.
func (s *srfSet) runLevel(env *exEnv, lv int, emit func() bool) (bool, error) {
	more := true
	var innerErr error
	err := s.levels[lv].run(env, func(cur []any) bool {
		for i, slot := range s.idxs[lv] {
			env.srf[slot] = cur[i]
		}
		if lv+1 == len(s.levels) {
			more = emit()
			return more
		}
		more, innerErr = s.runLevel(env, lv+1, emit)
		return more && innerErr == nil
	})
	if err == nil {
		err = innerErr
	}
	return more && err == nil, err
}

// srfExpand runs set over n inputs and collects one row per output.
// at(i) positions env on input i and returns the columns every output
// row of it starts with (nil for none: the aggregate paths' rows are
// their expressions alone); exprs, evaluated against env, follow. The
// aggregate and window paths expand their finished rows through it,
// and the collected rows are charged to the row budget, since a short
// group list can expand without limit.
func srfExpand(env *exEnv, set *srfSet, n int, at func(i int) []any, exprs []Expr) ([][]any, error) {
	budget := env.d.budget()
	var rows [][]any
	var evalErr error
	for i := 0; i < n; i++ {
		lead := at(i)
		err := set.run(env, func() bool {
			row := make([]any, len(lead), len(lead)+len(exprs))
			copy(row, lead)
			for _, ex := range exprs {
				var v any
				if v, evalErr = evalEx(env, ex); evalErr != nil {
					return false
				}
				row = append(row, v)
			}
			rows = append(rows, row)
			evalErr = budget.check(len(rows))
			return evalErr == nil
		})
		if err == nil {
			err = evalErr
		}
		if err != nil {
			return nil, err
		}
	}
	return rows, nil
}

// --- FROM ---

// fromFuncType is the typing pass's verdict on a function in FROM.
type fromFuncType struct {
	// lateral marks a function whose arguments read the FROM items to
	// its left (implicit LATERAL, N-083): FROM t, unnest(t.tags). Its
	// rows are produced per combined row of those items, not once per
	// join run.
	lateral bool
	// calls are the typed expressions behind the item's columns, in
	// order: the call itself, or one unnest per array of a
	// multi-argument unnest(a, b).
	calls []Expr
	types []bytdb.ColType
	// err is a typing failure, raised when the scan is built rather than
	// at prepare: psql's catalog queries carry FROM functions bytdb
	// cannot type (array_upper over int2[]) inside subqueries that never
	// run, and they worked while such a scan was only an error if built.
	err error
	// sub is a LATERAL subquery item's typed body (N-110), and names its
	// output column names; calls then holds the one *ExSub, kept for the
	// walkers, and the rows come from running sub, not from calls.
	sub   *Select
	names []string
	// hidden is how many leading tables of the join a lateral item must
	// not see: 1 under UPDATE ... FROM and DELETE ... USING, whose join
	// starts with the target table, which Postgres keeps out of the
	// FROM items' scope (typeTargetFuncs).
	hidden int
}

// fromFuncName is the library name of a FROM function item:
// pg_catalog-qualified names are the same functions.
func fromFuncName(table string) string {
	return strings.TrimPrefix(table, "pg_catalog.")
}

// fromFuncCalls splits a FROM function item into its per-column calls.
// unnest with several arrays is Postgres's shorthand for one unnest per
// array, stepped together (ROWS FROM (unnest(a), unnest(b))).
func fromFuncCalls(it FromItem) []*ExFunc {
	name := fromFuncName(it.Table)
	// A function with composite rows (pg_options_to_table) is one
	// internal call per output column over the same arguments; see
	// compositeSRFs.
	if cols, ok := compositeSRFs[name]; ok {
		calls := make([]*ExFunc, len(cols))
		for i, col := range cols {
			calls[i] = &ExFunc{Name: name + "~" + col, Args: it.FuncArgs}
		}
		return calls
	}
	if name == "unnest" && len(it.FuncArgs) > 1 {
		calls := make([]*ExFunc, len(it.FuncArgs))
		for i, a := range it.FuncArgs {
			calls[i] = &ExFunc{Name: name, Args: []Expr{a}}
		}
		return calls
	}
	return []*ExFunc{{Name: name, Args: it.FuncArgs}}
}

// typeFromFunc types a function item's calls with ts as their scope:
// the enclosing queries, plus, for a lateral item, the FROM items to
// its left (N-083).
// Aggregates are refused as Postgres refuses them; anything else the
// typing pass accepts as a function call is accepted.
func (t *typer) typeFromFunc(it FromItem, ts *tscope) *fromFuncType {
	if it.Lateral {
		return t.typeLateralSub(it, ts)
	}
	ft := &fromFuncType{}
	for _, call := range fromFuncCalls(it) {
		if _, agg := aggNames[call.Name]; agg {
			ft.err = serr.New("aggregate functions are not allowed in functions in FROM")
			return ft
		}
		ex, typ, err := t.expr(call, ts)
		if err != nil {
			ft.err = err
			return ft
		}
		if !concrete(typ) {
			typ = bytdb.TString
		}
		ft.calls = append(ft.calls, ex)
		ft.types = append(ft.types, typ)
	}
	return ft
}

// typeFuncOver types the function item it with left, the FROM items
// before it (nil when it is the first, or their scope cannot be built),
// in scope where it reads them, and marks it lateral then, so the join
// runs it per combined row of those items. outer is the enclosing
// queries' chain. A SELECT's FROM (typer.core) and UPDATE ... FROM's and
// DELETE ... USING's (typeTargetFuncs) share it.
//
// A column written directly in an argument shows itself (refIn). A
// subquery there is typed with left in scope too, and whether anything
// in it, at any depth, reads an item to the left is only known then: a
// levelFrame open around the call notes each column by the level it
// resolves at, 0 being this one (N-166).
//
//	FROM t, generate_series(1, (select t.k)) g                 per row of t
//	FROM t, generate_series(1, (select max(u.y) from u)) g     once
//
// Typing the second in the wider scope changes nothing in it: a name
// that could mean a left item would have resolved there.
func (t *typer) typeFuncOver(it FromItem, left *scope, outer *tscope) *fromFuncType {
	if left == nil {
		return t.typeFromFunc(it, &tscope{outer: outer})
	}
	ts := &tscope{sc: left, outer: outer}
	if _, ok := refIn(it.FuncArgs, left); ok || it.Lateral {
		fn := t.typeFromFunc(it, ts)
		fn.lateral = true
		return fn
	}
	if !slices.ContainsFunc(it.FuncArgs, exprHasSub) {
		return t.typeFromFunc(it, &tscope{outer: outer})
	}
	fr := &levelFrame{base: ts, minVar: -1, minAgg: -1}
	t.frames = append(t.frames, fr)
	fn := t.typeFromFunc(it, ts)
	t.dropFrame(fr)
	// A part that went untyped may read the left as well: per row is then
	// the safe reading, as it only costs time.
	fn.lateral = fr.minVar == 0 || fr.unsure
	return fn
}

// --- LATERAL subqueries (N-110) ---
//
// A LATERAL (subquery) item is a function item whose one argument is the
// subquery (FromItem.Lateral). From there on it takes the lateral
// function path: typed with the FROM items to its left in scope
// (typer.core), it joins per combined row of those items (joinRun.rec,
// fromFuncScan.streamAt), never by hash, and holds no index or column
// mask, like any virtual table.
//
//	FROM t, LATERAL (SELECT u.v FROM u WHERE u.k = t.k ORDER BY u.v LIMIT 2) s
//	     │          └─ body: typed with scope {t} as its enclosing query
//	     └─ per row of t: runSubSelect(body, outer row = t's row) ─► rows of s
//
// The body runs through runSubSelect, the full SELECT executor a
// correlated expression subquery uses, with the combined row so far as
// its outer row. Its ORDER BY, LIMIT, grouping and set operations are
// therefore the same code as everywhere else.

// typeLateralSub types a lateral subquery item's body in ts (the
// enclosing queries, plus the FROM items to its left once it has any)
// and derives its shape: the body's output names, with the types the
// pass found. A failure rides in the verdict, raised when the scan is
// built, as a function item's does.
func (t *typer) typeLateralSub(it FromItem, ts *tscope) *fromFuncType {
	ft := &fromFuncType{}
	sub := it.FuncArgs[0].(*ExSub)
	// A name in the body that resolves nowhere is an error at once
	// (colRef, N-113): the scan raises it when it is built, before any row.
	typed, types, err := t.sel(sub.Sel, ts)
	if err != nil {
		ft.err = err
		return ft
	}
	names, colTypes, err := lateralShape(t.lookup, typed, types)
	if err != nil {
		ft.err = err
		return ft
	}
	ft.sub, ft.names, ft.types = typed, names, colTypes
	ft.calls = []Expr{&ExSub{Sel: typed}}
	return ft
}

// lateralShape lists a SELECT's output columns without running it, by
// projectSelect's rule: an item's AS alias, else the name its
// expression gives (exprName), a literal's, an aggregate's or the
// column's own; a star expands to its tables' columns, which needs the
// body's own FROM scope (lookup must see the shapes the typing pass
// registered for its CTEs). colTypes are the typing pass's types of those
// columns, in order (typer.items); a star's column it has none for keeps
// its declared type. A set operation's names are its first arm's, as in
// Postgres, and its types are the ones the pass resolved across the arms.
// An undetermined type (a NULL or untyped literal) reads as text, as
// Postgres resolves an unknown subquery output.
func lateralShape(lookup tableLookup, sel *Select, colTypes []bytdb.ColType) ([]string, []bytdb.ColType, error) {
	var sc *scope
	scopeOf := func() (*scope, error) {
		if sc == nil {
			var err error
			if sc, err = buildScope(lookup, sel.From); err != nil {
				return nil, err
			}
		}
		return sc, nil
	}
	var names []string
	var types []bytdb.ColType
	// add takes the next output column, whose type is the pass's, or
	// declared ("" for an item that is not a star's column).
	add := func(name string, declared bytdb.ColType) {
		typ := declared
		if i := len(types); i < len(colTypes) && concrete(colTypes[i]) {
			typ = colTypes[i]
		}
		if !concrete(typ) {
			typ = bytdb.TString
		}
		names = append(names, name)
		types = append(types, typ)
	}
	addTables := func(sts []scopeTable) {
		for _, st := range sts {
			for _, c := range st.desc.Columns {
				add(c.Name, c.Type)
			}
		}
	}
	if sel.Star {
		s, err := scopeOf()
		if err != nil {
			return nil, nil, err
		}
		if len(s.tables) == 0 {
			return nil, nil, serr.New("SELECT * requires a FROM clause")
		}
		addTables(s.tables)
		return names, types, nil
	}
	for _, it := range sel.Items {
		if it.Star && it.Agg == AggNone {
			s, err := scopeOf()
			if err != nil {
				return nil, nil, err
			}
			sts, err := s.starTables(it)
			if err != nil {
				return nil, nil, err
			}
			addTables(sts)
			continue
		}
		add(aggOutputName(it), "")
	}
	return names, types, nil
}

// lateralRows runs a lateral subquery's body once, for the combined row
// row of the FROM items in sc (the items to the item's left; empty for
// a first item), and yields its rows. env is the join's environment:
// the body's enclosing queries are env's outer chain behind sc, the
// shape it was typed with (typer.core).
func (fs *fromFuncScan) lateralRows(env *exEnv, sc *scope, row []any, yield func(row []any) bool) error {
	if env == nil || env.d == nil {
		return serr.New("LATERAL subquery run without a database")
	}
	subEnv := &exEnv{d: env.d, tx: env.tx, sc: sc, row: row, outer: env.outer, subs: env.subs}
	res, err := runSubSelect(subEnv, fs.sub)
	if err != nil {
		return err
	}
	for _, r := range res.Rows {
		// The result's rows belong to this run alone, so each is handed
		// over as the fresh row stream promises its consumer.
		if !yield(r) {
			break
		}
	}
	return nil
}

// typeTargetFuncs types the function items and LATERAL subqueries of
// UPDATE ... FROM and DELETE ... USING as core types a SELECT's, with no
// enclosing query: they read the FROM items to their left (N-110 for a
// LATERAL subquery, N-169 for a function's arguments), and run per
// combined row of them when they do.
//
//	UPDATE t SET ... FROM u, generate_series(1, u.y) g WHERE ...
//	       │              │                     └ reads u: lateral
//	       │              └ in scope
//	       └ not in scope: hidden
//
// The target table is never in scope there, in Postgres either, which
// refuses a reference to it as below (42P10). At run time the join's
// prefix starts with the target, so the scan hides that table from the
// item (fromFuncType.hidden). It returns a copy of items when any was
// typed; a typing error rides in the item and is raised when the scope
// is built (targetScope).
func (t *typer) typeTargetFuncs(table, alias string, items []FromItem) ([]FromItem, bool, error) {
	var out []FromItem
	target := []FromItem{{Table: table, Alias: alias}}
	for k, it := range items {
		if it.FuncArgs == nil {
			continue
		}
		if out == nil {
			out = append([]FromItem(nil), items...)
		}
		var left *scope
		if k > 0 {
			// Without one (an unknown table) targetScope reports it.
			left, _ = buildScope(t.lookup, out[:k])
		}
		if !it.Lateral {
			// Checked before the items to the left: Postgres refuses a
			// bare name the target has even where one of them has it too.
			// Inside a subquery such a name is left's here (N-169).
			sc, err := buildScope(t.lookup, target)
			if err != nil {
				sc = &scope{}
			}
			if _, ok := refIn(it.FuncArgs, sc); ok {
				return nil, false, serr.New(`invalid reference to FROM-clause entry for table "`+sc.tables[0].name+`"`,
					"hint", `There is an entry for table "`+sc.tables[0].name+`", but it cannot be referenced from this part of the query.`)
			}
		}
		if left == nil && !it.Lateral && slices.ContainsFunc(it.FuncArgs, exprHasSub) {
			// No query encloses the statement and nothing is to the left,
			// so a name a subquery here does not resolve itself (the
			// target's, most likely) resolves nowhere, and colRef says so.
			// An empty scope, rather than none, takes the call through
			// typeFuncOver's levelFrame, as one with items to its left is.
			left = &scope{}
		}
		fn := t.typeFuncOver(it, left, nil)
		if fn.lateral {
			fn.hidden = 1
		}
		// An aggregate in there over the items to the left would be this
		// statement's own, which aggregates nothing (as in core's hoist).
		if t.upAggs > 0 && fn.err == nil {
			clause := "functions in FROM"
			if it.Lateral {
				clause = "FROM clause of their own query level"
			}
			if err := refuseOuterAggs(t.derived, clause, fn.calls...); err != nil {
				return nil, false, err
			}
		}
		out[k].fn = fn
	}
	if out == nil {
		return items, false, nil
	}
	return out, true, nil
}

// untypedFromFunc is a function item's verdict when no typing pass has
// run over it: the calls as written, typed statically.
func untypedFromFunc(it FromItem) *fromFuncType {
	ft := &fromFuncType{}
	if it.Lateral {
		// A lateral subquery's shape and its outer references come from
		// the typing pass (typeLateralSub), which every statement path
		// that builds a FROM runs first. Running the body untyped could
		// resolve a name to the wrong level silently, so refuse instead.
		ft.err = serr.New("LATERAL subquery was not typed before its scan was built")
		return ft
	}
	empty := &scope{}
	for _, call := range fromFuncCalls(it) {
		typ := exprType(empty, call)
		if typ == "" {
			typ = bytdb.TString
		}
		ft.calls = append(ft.calls, call)
		ft.types = append(ft.types, typ)
	}
	return ft
}

// fromFuncScan is a FROM function's run-time half, kept on its scope
// table: the runner over its calls, and whether WITH ORDINALITY appends
// the row number.
type fromFuncScan struct {
	runner     srfRunner
	ordinality bool
	lateral    bool // arguments read earlier FROM items: run per combined row (N-083)
	// sub is a LATERAL subquery item's typed body (N-110): its rows come
	// from running it (lateralRows), and runner is unused. hidden is
	// fromFuncType.hidden.
	sub    *Select
	hidden int
}

// fromFuncTable builds a function item's virtual-table shape. Column
// names follow Postgres: a single-call function's column is named by
// the column alias, else the table alias, else the function; a
// multi-array unnest's columns are each "unnest"; the ordinality column
// is "ordinality". A column alias list may rename a prefix of the
// columns and may not be longer than they are (42P10).
func fromFuncTable(it FromItem, tableName string) (*bytdb.TableDesc, *fromFuncScan, error) {
	ft := it.fn
	if ft == nil {
		ft = untypedFromFunc(it)
	}
	if ft.err != nil {
		return nil, nil, ft.err
	}
	n := len(ft.calls)
	names := make([]string, n, n+1)
	for i, c := range ft.calls {
		names[i] = exprName(c)
		if call, ok := c.(*ExFunc); ok {
			names[i] = funcDisplayName(call.Name)
		}
	}
	if ft.sub != nil {
		// A lateral subquery's columns are its body's output columns;
		// the table alias names the item only, as for a derived table.
		n = len(ft.names)
		names = append(make([]string, 0, n), ft.names...)
	} else if n == 1 && it.Alias != "" {
		names[0] = it.Alias
	}
	// A composite function's columns carry its row type's names
	// (option_name, option_value), not the function's; a table alias
	// names the item only, as in Postgres.
	if cols, ok := compositeSRFs[fromFuncName(it.Table)]; ok && len(cols) == n {
		copy(names, cols)
	}
	types := append([]bytdb.ColType(nil), ft.types...)
	if it.Ordinality {
		names = append(names, "ordinality")
		types = append(types, bytdb.TInt)
	}
	if len(it.ColAliases) > len(names) {
		return nil, nil, serr.New(`table "` + tableName + `" has ` + strconv.Itoa(len(names)) +
			` columns available but ` + strconv.Itoa(len(it.ColAliases)) + ` columns specified`)
	}
	copy(names, it.ColAliases)
	cols := make([]bytdb.Column, len(names))
	for i := range names {
		cols[i] = bytdb.Column{Name: names[i], Type: types[i]}
	}
	desc := &bytdb.TableDesc{Name: tableName, Columns: cols}
	return desc, &fromFuncScan{runner: srfRunner{exprs: ft.calls}, ordinality: it.Ordinality, lateral: ft.lateral,
		sub: ft.sub, hidden: ft.hidden}, nil
}

// stream produces the function's rows for one join run, each a fresh
// slice the consumer may keep, until yield returns false. The arguments
// see the enclosing query's row through env.outer and nothing of the
// join itself: their scope is empty, so a reference to a sibling FROM
// item cannot silently read a stale slot (a lateral function goes
// through streamAt instead).
func (fs *fromFuncScan) stream(env *exEnv, yield func(row []any) bool) error {
	return fs.streamAt(env, &scope{}, nil, yield)
}

// streamAt is stream with the arguments evaluated against sc and row:
// for a lateral function (N-083), the FROM items to its left and the
// combined row built so far, so FROM t, unnest(t.tags) unnests each
// row's own tags.
func (fs *fromFuncScan) streamAt(env *exEnv, sc *scope, row []any, yield func(row []any) bool) error {
	if fs.hidden > 0 && len(sc.tables) >= fs.hidden {
		// The tables keep their offsets into the combined row, so the
		// narrowed scope still reads row as it is.
		sc = &scope{tables: sc.tables[fs.hidden:], width: sc.width, merged: sc.merged}
	}
	if fs.sub != nil {
		return fs.lateralRows(env, sc, row, yield)
	}
	argEnv := &exEnv{sc: sc, row: row}
	if env != nil {
		argEnv.d, argEnv.tx, argEnv.outer, argEnv.subs = env.d, env.tx, env.outer, env.subs
	}
	width := len(fs.runner.exprs)
	n := int64(0)
	return fs.runner.run(argEnv, func(cur []any) bool {
		row := make([]any, width, width+1)
		copy(row, cur)
		if fs.ordinality {
			n++
			row = append(row, n)
		}
		return yield(row)
	})
}

// rows materializes the function's rows for one join run (a step after
// the first, which the nested loop reads once per outer row), charged
// to the row budget like any held row set.
func (fs *fromFuncScan) rows(env *exEnv) ([][]any, error) {
	var d *DB
	if env != nil {
		d = env.d
	}
	budget := d.budget()
	rows := [][]any{} // non-nil: an empty set is still a (virtual) table
	var capErr error
	err := fs.stream(env, func(row []any) bool {
		rows = append(rows, row)
		capErr = budget.check(len(rows))
		return capErr == nil
	})
	if err == nil {
		err = capErr
	}
	return rows, err
}

// refIn finds the first column reference in args (outside subqueries)
// that is sc's by name. One sc claims but cannot resolve counts, as the
// search for a name ends there (tscope.resolve):
//
//	FROM a, b, generate_series(1, id)         ambiguous, not unknown
//	FROM a, generate_series(1, a.nosuch)      a has no such column
//
// Only a name that is not sc's at all is an outer query's. What a
// subquery in the arguments reads is only known once it is typed:
// typeFuncOver learns that from a levelFrame.
func refIn(args []Expr, sc *scope) (ColRef, bool) {
	var found *ColRef
	for _, a := range args {
		walkExpr(a, func(x Expr) bool {
			if c, ok := x.(*ExCol); ok && found == nil {
				if sc.claims(c.Col) {
					found = &c.Col
				}
			}
			return found == nil
		})
	}
	if found == nil {
		return ColRef{}, false
	}
	return *found, true
}

// --- the library ---

// registerSetFuncs adds generate_series and unnest. regexp_matches and
// regexp_split_to_table live with their family in regexp_funcs.go.
func registerSetFuncs(lib map[string]*scalarFunc) {
	lib["generate_series"] = &scalarFunc{min: 2, max: 3, typ: generateSeriesTyp, set: generateSeries}
	lib["unnest"] = &scalarFunc{min: 1, max: 1, typ: unnestTyp, set: func(a []any) (srfIter, error) {
		s, ok := a[0].(string)
		if !ok {
			return nil, serr.New("unnest expects an array")
		}
		elems, err := bytdb.ParseTextArray(s)
		if err != nil {
			return nil, err
		}
		return sliceIter(elems), nil
	}}
}

// unnestTyp: bytdb's one array type, text[], unnests to text. An
// untyped literal could be any array type, which Postgres calls
// ambiguous. An argument with no static type ("") is accepted for a
// tree the typing pass did not type (ARRAY[...] itself is text[] since
// N-084); evaluation refuses a value that is not an array.
func unnestTyp(f *funcCall) (bytdb.ColType, error) {
	// The arity is checked before typ on the typing pass, but not when a
	// result type is recomputed statically (scalarFunc.resultType).
	if len(f.types) != 1 {
		return "", noFunc(f.name, f.types)
	}
	switch f.types[0] {
	case bytdb.TTextArray, "":
		return bytdb.TString, nil
	case tyUnknown, tyNull:
		return "", notUnique(f.name, f.types)
	}
	return "", noFunc(f.name, f.types)
}

// generateSeriesTyp picks generate_series's overload, as Postgres's
// resolution lands for the argument types bytdb has:
//
//	(timestamptz, timestamptz, interval) → timestamptz  a date or timestamp
//	                                                    bound, or an interval
//	                                                    step (see below)
//	(timestamp, timestamp, interval)     → timestamp    a timestamp bound and
//	                                                    no timestamptz one
//	(numeric, numeric [, numeric])       → numeric      any numeric argument
//	(bigint, bigint [, bigint])          → bigint       integers
//
// A date bound becomes a timestamptz unless a timestamp bound picks
// the timestamp overload (N-124). Untyped literals take the chosen
// overload's type; with no typed argument at all the integer and
// numeric overloads tie, which Postgres reports as not unique. A float
// has no overload (Postgres has no float generate_series).
func generateSeriesTyp(f *funcCall) (bytdb.ColType, error) {
	if len(f.types) < 2 || len(f.types) > 3 { // see unnestTyp
		return "", noFunc(f.name, f.types)
	}
	loose := func(t bytdb.ColType) bool { return t == tyUnknown || t == tyNull }
	temporal := len(f.types) == 3 && f.types[2] == bytdb.TInterval
	for _, t := range f.types[:2] {
		temporal = temporal || temporalType(t)
	}
	if temporal {
		if len(f.types) != 3 {
			return "", noFunc(f.name, f.types)
		}
		// Postgres has a timestamp and a timestamptz overload (N-124).
		// A timestamptz bound picks the latter; otherwise a timestamp
		// bound picks the former, being an exact match; with neither
		// (dates, literals) timestamptz, the category's preferred type.
		// The other bound is cast to the kind picked: the same
		// microseconds for a timestamp, a date's midnight, a literal's
		// reading with or without its zone.
		kind := bytdb.TTimestamp
		if !slices.Contains(f.types[:2], bytdb.TTimestamp) && slices.Contains(f.types[:2], bytdb.TTimestampNTZ) {
			kind = bytdb.TTimestampNTZ
		}
		name := "timestamptz"
		if kind == bytdb.TTimestampNTZ {
			name = "timestamp"
		}
		for i := range 2 {
			switch t := f.types[i]; {
			case t == kind:
			case bytdb.IsTimestamp(t) || t == bytdb.TDate || loose(t):
				f.castArg(i, name)
			default:
				return "", noFunc(f.name, f.types)
			}
		}
		switch t := f.types[2]; {
		case t == bytdb.TInterval:
		case loose(t):
			f.castArg(2, "interval")
		default:
			return "", noFunc(f.name, f.types)
		}
		return kind, nil
	}
	numeric, integer := false, false
	for _, t := range f.types {
		switch {
		case t == bytdb.TNumeric:
			numeric = true
		case t == bytdb.TInt:
			integer = true
		case loose(t):
		default:
			return "", noFunc(f.name, f.types)
		}
	}
	if !numeric && !integer {
		return "", notUnique(f.name, f.types)
	}
	to, ret := "bigint", bytdb.TInt
	if numeric {
		to, ret = "numeric", bytdb.TNumeric
	}
	for i, t := range f.types {
		if t != ret {
			f.castArg(i, to)
		}
	}
	return ret, nil
}

// generateSeries opens a series by the runtime kinds of its (typed)
// arguments: int64 bounds are integers or timestamps (an interval step
// tells them apart), Decimals numerics.
func generateSeries(a []any) (srfIter, error) {
	if len(a) == 3 {
		if step, ok := a[2].(bytdb.Interval); ok {
			start, ok1 := a[0].(int64)
			stop, ok2 := a[1].(int64)
			if !ok1 || !ok2 {
				return nil, serr.New("generate_series expects timestamp bounds with an interval step")
			}
			return timestampSeries(start, stop, step)
		}
	}
	switch a[0].(type) {
	case int64:
		return intSeries(a)
	case bytdb.Decimal:
		return numericSeries(a)
	}
	return nil, serr.New("generate_series expects integer, numeric or timestamp arguments")
}

// intSeries is generate_series_step_int8: the step defaults to 1, may
// not be 0, and a next value that would overflow ends the series after
// the current one rather than raising (Postgres's behaviour).
func intSeries(a []any) (srfIter, error) {
	start, ok1 := a[0].(int64)
	stop, ok2 := a[1].(int64)
	step, ok3 := int64(1), true
	if len(a) == 3 {
		step, ok3 = a[2].(int64)
	}
	if !ok1 || !ok2 || !ok3 {
		return nil, serr.New("generate_series expects integer arguments")
	}
	if step == 0 {
		return nil, serr.New("step size cannot equal zero")
	}
	cur, done := start, false
	return func() (any, bool, error) {
		if done || (step > 0 && cur > stop) || (step < 0 && cur < stop) {
			return nil, false, nil
		}
		v := cur
		next := cur + step
		// Signed overflow wraps toward the other sign: the series is over.
		if (step > 0 && next < cur) || (step < 0 && next > cur) {
			done = true
		}
		cur = next
		return v, true, nil
	}, nil
}

// numericSeries is generate_series_step_numeric: NaN and infinite
// bounds and steps are refused up front, in Postgres's order and words
// (start, stop, then step), and each value keeps the display scale
// numeric addition gives it (1, 1.5, 2.0 for a 0.5 step from 1).
func numericSeries(a []any) (srfIter, error) {
	vals := make([]decimal.Decimal, 3)
	vals[2] = decimal.FromInt64(1)
	for i, v := range a {
		d, ok := v.(bytdb.Decimal)
		if !ok {
			return nil, serr.New("generate_series expects numeric arguments")
		}
		vals[i] = d
	}
	what := []string{"start value", "stop value", "step size"}
	for i := range a {
		switch {
		case vals[i].IsNaN():
			return nil, serr.New(what[i] + " cannot be NaN")
		case !vals[i].IsFinite():
			return nil, serr.New(what[i] + " cannot be infinity")
		}
	}
	start, stop, step := vals[0], vals[1], vals[2]
	sign := step.Sign()
	if sign == 0 {
		return nil, serr.New("step size cannot equal zero")
	}
	cur := start
	return func() (any, bool, error) {
		if c := cur.Cmp(stop); (sign > 0 && c > 0) || (sign < 0 && c < 0) {
			return nil, false, nil
		}
		v := cur
		next, err := cur.Add(step)
		if err != nil {
			return nil, false, err
		}
		cur = next
		return v, true, nil
	}, nil
}

// timestampSeries is generate_series_timestamp: the step's sign (by its
// span, as interval comparison orders it) sets the direction and may not
// be zero, and an infinite step is refused (Postgres 17). The next value
// is computed before the current one is returned, as Postgres does, so
// a step past the timestamp range raises "timestamp out of range". An
// infinite start equal to the stop repeats forever in Postgres too;
// LIMIT, the row budget and cancellation end it.
func timestampSeries(start, stop int64, step bytdb.Interval) (srfIter, error) {
	sign := step.Cmp(interval.Interval{})
	if sign == 0 {
		return nil, serr.New("step size cannot equal zero")
	}
	if !step.IsFinite() {
		return nil, serr.New("step size cannot be infinite")
	}
	cur := start
	return func() (any, bool, error) {
		if (sign > 0 && cur > stop) || (sign < 0 && cur < stop) {
			return nil, false, nil
		}
		v := cur
		next, err := interval.AddTo(cur, step)
		if err != nil {
			return nil, false, err
		}
		cur = next
		return v, true, nil
	}, nil
}
