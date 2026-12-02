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
// subquery). The arguments may not read the other FROM items of their
// own level, since bytdb has no LATERAL; the typing pass refuses that.
// A multi-argument unnest(a, b) is one unnest call per array, and a
// scalar function in FROM (SELECT * FROM lower('X')) is a one-row
// table, both as in Postgres.
//
// In the select list, the plain SELECT path (execSelect) rewrites each
// set-returning call into an exSRFRef placeholder, steps the calls for
// every joined row, and evaluates the select expressions once per step
// with the placeholders reading the current elements. Sorting, DISTINCT,
// OFFSET and LIMIT then see the expanded rows, as in Postgres. The
// aggregate and window paths sort and limit groups before they project,
// so a set function in their select lists is refused (0A000) rather
// than expanded in the wrong place.

import (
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

// errSRFUnsupported refuses a placement Postgres allows but bytdb does
// not implement (0A000).
func errSRFUnsupported(what string) error {
	return serr.New("set-returning functions " + what + " are not supported")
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
//	FROM function arguments               must appear at top level of FROM
//	select list, ORDER BY                 allowed (plain SELECT only)
//	GROUP BY, aggregate/window queries,
//	a set function inside another's args  allowed by Postgres, not here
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
	for _, g := range s.GroupBy {
		if exprHasSRF(g.Ex) {
			return errSRFUnsupported("in GROUP BY")
		}
	}
	// Every statement passes through here, so an expression without a
	// set function costs one walk; only one with a call gets the
	// construct-by-construct check.
	listed := false
	for _, it := range s.Items {
		if !exprHasSRF(it.Ex) {
			continue
		}
		if err := srfNesting(it.Ex); err != nil {
			return err
		}
		listed = true
	}
	for _, o := range s.OrderBy {
		if !exprHasSRF(o.Ex) {
			continue
		}
		if err := srfNesting(o.Ex); err != nil {
			return err
		}
		listed = true
	}
	if listed && (s.isAggregate() || hasWindow(s)) {
		return errSRFUnsupported("in the select list of an aggregate or window query")
	}
	return nil
}

// srfNesting checks the constructs a set function may not sit under
// within an allowed expression. Each forbidding construct is tested
// over its whole subtree, so depth does not matter: a set function
// anywhere below a CASE is "in CASE".
func srfNesting(e Expr) error {
	var err error
	walkExpr(e, func(x Expr) bool {
		if err != nil {
			return false
		}
		switch n := x.(type) {
		case *ExFunc:
			if isSetFunc(n.Name) {
				for _, a := range n.Args {
					if exprHasSRF(a) {
						err = errSRFUnsupported("nested in another set-returning function's arguments")
						return false
					}
				}
			} else if n.Name == "coalesce" && exprHasSRF(n) {
				err = errSRFNotAllowed("COALESCE")
				return false
			}
		case *ExCase:
			if exprHasSRF(n) {
				err = errSRFNotAllowed("CASE")
				return false
			}
		case *ExAgg:
			if exprHasSRF(n) {
				err = serr.New("aggregate function calls cannot contain set-returning function calls")
				return false
			}
		case *ExWindow:
			if exprHasSRF(n) {
				err = serr.New("window function calls cannot contain set-returning function calls")
				return false
			}
		}
		return true
	})
	return err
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

// exSRFRef reads the current element of the select list's idx'th
// set-returning call from env.srf. execSelect rewrites each call into
// one (rewriteSRFs); it never comes from the parser.
type exSRFRef struct{ idx int }

func (*exSRFRef) expr() {}

// rewriteSRFs returns e with each set-returning call replaced by an
// exSRFRef, appending the calls to *out in order. Only the paths that
// lead to a call are copied; a subtree without one is shared. The
// placement check has already refused calls under CASE, COALESCE, an
// aggregate or a window, and a subquery is a separate query, so those
// containers are not entered.
func rewriteSRFs(e Expr, out *[]*ExFunc) Expr {
	if !exprHasSRF(e) {
		return e
	}
	rw := func(x Expr) Expr { return rewriteSRFs(x, out) }
	switch n := e.(type) {
	case *ExFunc:
		if isSetFunc(n.Name) {
			*out = append(*out, n)
			return &exSRFRef{idx: len(*out) - 1}
		}
		c := &ExFunc{Name: n.Name, Args: make([]Expr, len(n.Args))}
		for i, a := range n.Args {
			c.Args[i] = rw(a)
		}
		return c
	case *ExAnd:
		c := &ExAnd{Exprs: make([]Expr, len(n.Exprs))}
		for i, s := range n.Exprs {
			c.Exprs[i] = rw(s)
		}
		return c
	case *ExOr:
		c := &ExOr{Exprs: make([]Expr, len(n.Exprs))}
		for i, s := range n.Exprs {
			c.Exprs[i] = rw(s)
		}
		return c
	case *ExNot:
		return &ExNot{E: rw(n.E)}
	case *ExCmp:
		return &ExCmp{Op: n.Op, L: rw(n.L), R: rw(n.R)}
	case *ExAny:
		return &ExAny{Op: n.Op, L: rw(n.L), R: rw(n.R), All: n.All}
	case *ExIsNull:
		return &ExIsNull{E: rw(n.E), Not: n.Not}
	case *ExIn:
		c := &ExIn{E: rw(n.E), Not: n.Not, List: make([]Expr, len(n.List))}
		for i, s := range n.List {
			c.List[i] = rw(s)
		}
		return c
	case *ExCast:
		return &ExCast{E: rw(n.E), Type: n.Type, From: n.From, Func: n.Func, SignFold: n.SignFold}
	case *ExIndex:
		return &ExIndex{E: rw(n.E), Idx: rw(n.Idx), Kind: n.Kind, Elem: n.Elem}
	case *ExArray:
		// Types is the typing pass's record of each element's type;
		// it must survive the copy, as ExArith.Kind must (N-079).
		c := &ExArray{Elems: make([]Expr, len(n.Elems)), Types: n.Types}
		for i, el := range n.Elems {
			c.Elems[i] = rw(el)
		}
		return c
	case *ExArith:
		// Kind (and Elem) carry the typing pass's operator decision;
		// see rewriteWindows for why they must survive the copy.
		c := *n
		c.L, c.R = rw(n.L), rw(n.R)
		return &c
	}
	// A container this rewrite does not know: leave the call in place,
	// and evaluation reports errSRFContext rather than a wrong answer.
	return e
}

// selectSRFs rewrites the set-returning calls out of a plain SELECT's
// per-row expressions (select items and hidden ORDER BY keys, as
// projectSelect and buildSortKeys collected them), in place. It
// returns nil when there are none, the common case, at the cost of one
// walk per expression.
func selectSRFs(exprs []Expr) *srfRunner {
	var calls []*ExFunc
	for i, ex := range exprs {
		if exprHasSRF(ex) {
			exprs[i] = rewriteSRFs(ex, &calls)
		}
	}
	if len(calls) == 0 {
		return nil
	}
	r := &srfRunner{exprs: make([]Expr, len(calls))}
	for i, c := range calls {
		r.exprs[i] = c
	}
	return r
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

// typeTargetFuncs types the function items of UPDATE ... FROM and
// DELETE ... USING as core types a SELECT's, with no enclosing query.
// The target table is never in a FROM function's scope, in Postgres
// either, which refuses a reference to it as below (42P10); a reference
// to an earlier FROM item is the LATERAL refusal. It returns a copy of
// items when any was typed; a typing error rides in the item and is
// raised when the scope is built (targetScope).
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
		if sc, err := buildScope(t.lookup, target); err == nil {
			if _, ok := refIn(it.FuncArgs, sc); ok {
				return nil, false, serr.New(`invalid reference to FROM-clause entry for table "`+sc.tables[0].name+`"`,
					"hint", `There is an entry for table "`+sc.tables[0].name+`", but it cannot be referenced from this part of the query.`)
			}
		}
		if k > 0 {
			if sc, err := buildScope(t.lookup, out[:k]); err == nil {
				if err := lateralRef(it.FuncArgs, sc); err != nil {
					return nil, false, err
				}
			}
		}
		out[k].fn = t.typeFromFunc(it, &tscope{})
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
	if n == 1 && it.Alias != "" {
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
	return desc, &fromFuncScan{runner: srfRunner{exprs: ft.calls}, ordinality: it.Ordinality, lateral: ft.lateral}, nil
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

// lateralRef reports a reference in a FROM function's arguments that
// resolves to an earlier FROM item of the same level — what Postgres's
// implicit LATERAL would read, and bytdb cannot (0A000). sc is the
// scope of the items before the function. Subqueries in the arguments
// are not entered.
func lateralRef(args []Expr, sc *scope) error {
	if c, ok := refIn(args, sc); ok {
		return serr.New("function arguments in FROM cannot reference other FROM items: LATERAL is not supported",
			"column", c.String())
	}
	return nil
}

// refIn finds the first column reference in args (outside subqueries)
// that resolves in sc.
func refIn(args []Expr, sc *scope) (ColRef, bool) {
	var found *ColRef
	for _, a := range args {
		walkExpr(a, func(x Expr) bool {
			if c, ok := x.(*ExCol); ok && found == nil {
				if _, err := sc.resolve(c.Col); err == nil {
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
//	(timestamp, timestamp, interval) → timestamp  a date or timestamp bound,
//	                                              or an interval step
//	(numeric, numeric [, numeric])   → numeric    any numeric argument
//	(bigint, bigint [, bigint])      → bigint     integers
//
// A date bound becomes a timestamp (Postgres reads it as timestamptz,
// bytdb's one timestamp type). Untyped literals take the chosen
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
		for i := range 2 {
			switch t := f.types[i]; {
			case t == bytdb.TTimestamp:
			case t == bytdb.TDate || loose(t):
				f.castArg(i, "timestamp")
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
		return bytdb.TTimestamp, nil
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
