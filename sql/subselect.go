package sql

// subselect.go: subqueries through the real SELECT executor (deep-look
// D-27).
//
// The four subquery runners in expr.go (scalar, IN/ANY column, ARRAY,
// EXISTS) are a second, reduced executor: one FROM clause, a WHERE and a
// single item, with a per-outer-row plan cache for correlated
// predicates (corrsub.go). They never sorted, ignored LIMIT and OFFSET,
// and refused GROUP BY, HAVING, UNION and aggregates inside expressions
// — which is how (SELECT amt FROM o ORDER BY amt DESC LIMIT 1) returned
// the first row scanned, and why D-09 had to refuse those shapes.
//
// Every shape the runners do not implement now runs through
// runSelectBody, the executor every top-level SELECT uses, so sorting,
// LIMIT/OFFSET, grouping, HAVING, UNION, DISTINCT and aggregate
// expressions all come from one implementation:
//
//	subquery ─► subNeedsExecutor? ─no──► reduced runner (fast path, plan cache)
//	                 │ yes
//	                 ▼
//	         decorrelated body (cached per statement) ─► runSelectBody on a DB copy
//	         bound to the statement's transaction, with the outer row as the
//	         correlation scope (DB.outer → every root exEnv's outer)
//
// The simple shapes keep the runners because a correlated subquery
// re-runs per outer row, and the runners' plan cache rebinds scan bounds
// instead of re-planning; they answer those shapes correctly. An
// uncorrelated subquery on either path still runs once per statement
// (subMemo).

import (
	"maps"
	"slices"

	"github.com/rohanthewiz/bytdb"
	"github.com/rohanthewiz/serr"
)

// subNeedsExecutor reports whether a subquery has a shape the reduced
// runners do not implement. kind distinguishes the scalar runner, the
// only one that folds a plain aggregate item itself.
func subNeedsExecutor(d *DB, sel *Select, kind subKind) bool {
	// A deferred CTE in FROM (N-103) is materialized per run, which
	// only runSubSelect does.
	if len(d.deferredRefs(sel)) > 0 {
		return true
	}
	// OuterAggs: aggregates it owns in its own subqueries (N-105) make
	// it an aggregate query, which only the executor runs.
	if len(sel.Union) > 0 || len(sel.GroupBy) > 0 || sel.Having != nil || len(sel.OrderBy) > 0 ||
		sel.Limit >= 0 || sel.Offset > 0 || sel.LimitParam != 0 || sel.OffsetParam != 0 ||
		len(sel.OuterAggs) > 0 {
		return true
	}
	// The reduced runners read one written item. A star is as many
	// columns as its table has, which the executor counts: one is fine
	// (x IN (SELECT * FROM ids)), more is errSubOneColumn's or
	// errSubTooManyColumns' refusal (N-175). EXISTS reads no column.
	if sel.Star && kind != subExists {
		return true
	}
	for _, it := range sel.Items {
		if it.Star && it.Agg == AggNone && kind != subExists {
			return true
		}
		if it.Agg != AggNone && kind != subScalar {
			return true
		}
		if it.Ex != nil && (findAgg(it.Ex) != AggNone || exprHasWindow(it.Ex) || exprHasSRF(it.Ex)) {
			return true
		}
	}
	return false
}

// exprHasWindow reports whether an expression contains a window call.
func exprHasWindow(e Expr) bool {
	found := false
	walkExpr(e, func(sub Expr) bool {
		if _, ok := sub.(*ExWindow); ok {
			found = true
		}
		return !found
	})
	return found
}

// runSubSelect executes a subquery through the full SELECT executor,
// inside the statement's transaction, with env — the outer row — as the
// correlation scope for references the subquery's own FROM does not
// resolve.
func runSubSelect(env *exEnv, sel *Select) (*Result, error) {
	dd := *env.d
	dd.tx = env.tx
	dd.outer = env
	// Deferred CTEs this run reads materialize first, with env as their
	// outer row, so the decorrelation below sees their shapes.
	if err := dd.withDeferred(env, sel); err != nil {
		return nil, err
	}
	body, err := decorrelatedBody(env, &dd, sel)
	if err != nil {
		return nil, err
	}
	return dd.runSelectBody(body)
}

// deferredRefs lists the deferred CTEs (vtab.deferred, N-103) that sel
// reads directly: its FROM items' and its UNION arms'. A deferred CTE
// used only by a subquery nested inside sel is that subquery's to
// materialize, with its own outer row.
func (d *DB) deferredRefs(sel *Select) []string {
	var out []string
	for _, f := range sel.From {
		if v, ok := d.vtabs[f.Table]; ok && v.deferred != nil {
			out = append(out, f.Table)
		}
	}
	for _, u := range sel.Union {
		out = append(out, d.deferredRefs(u.Sel)...)
	}
	return out
}

// withDeferred materializes the deferred CTEs sel reads into d, a DB
// copy that belongs to one run of a subquery: d.vtabs is replaced by a
// clone first, so the materialized rows never leak to another run (the
// next outer row reads different rows). env is the row the subquery
// runs for, which a derived table in its FROM reads as its enclosing
// query's (a derived table does not see the FROM it sits in; Postgres
// would need LATERAL for that).
//
//	select x, (select count(*) from (select t2.n from t t2 where t2.x = t.x) s) from t
//	                                  └── *derived*1, deferred; per t row: s ─▶ count
//
// A deferred CTE over another deferred CTE (a derived table in a derived
// table) materializes its input first, with the same env: the inner one
// also sits in a FROM, so its enclosing row is the same outer row.
func (d *DB) withDeferred(env *exEnv, sel *Select) error {
	names := d.deferredRefs(sel)
	if len(names) == 0 {
		return nil
	}
	d.vtabs = maps.Clone(d.vtabs)
	for _, name := range names {
		if err := d.materializeDeferred(env, name); err != nil {
			return err
		}
	}
	return nil
}

// materializeDeferred runs one deferred CTE's body for env and stores
// its rows in d.vtabs (withDeferred's clone). One already materialized
// by an earlier dependency is skipped.
func (d *DB) materializeDeferred(env *exEnv, name string) error {
	cte := d.vtabs[name].deferred
	if cte == nil {
		return nil
	}
	for _, dep := range d.deferredRefs(cte.Sel) {
		if err := d.materializeDeferred(env, dep); err != nil {
			return err
		}
	}
	run := *d
	run.outer = env
	body, err := deferredBody(env, &run, cte)
	if err != nil {
		return serr.Wrap(err, "with_query", displayCTEName(cte.Name))
	}
	res, err := run.runSelectBody(body)
	if err != nil {
		return serr.Wrap(err, "with_query", displayCTEName(cte.Name))
	}
	desc, err := cteDesc(cte, res)
	if err != nil {
		return err
	}
	// A column that is only an outer reference reports no type of its own
	// here, which reads as text, and sum or avg over it was refused: the
	// statement's typing pass resolved it (N-173).
	if len(cte.colTypes) == len(desc.Columns) {
		for i, typ := range cte.colTypes {
			if desc.Columns[i].Type == bytdb.TString && concrete(typ) {
				desc.Columns[i].Type = typ
			}
		}
	}
	d.vtabs[name] = materialized(desc, res.Rows)
	return nil
}

// deferredBody prepares a deferred CTE's body for run (N-103). The
// statement's With pass typed it with no enclosing scope, so it is
// typed again from the bound body (CTE.Untyped) with the scopes of
// env's chain as its enclosing queries, the way a correlated subquery
// is typed in place, unless the pass did that itself and its answer
// must stand (CTE.hoisted, CTE.settled). It is then decorrelated as a
// subquery body is: a predicate naming an outer column becomes a Cond
// leaf the planner leaves alone. Both depend only on the shapes in
// scope, which are the same on every run, so the result is cached per
// statement.
func deferredBody(env *exEnv, run *DB, cte *CTE) (*Select, error) {
	src := cte.Untyped
	if src == nil {
		src = cte.Sel // not typed by a pass that knew it was InSub
	}
	m := env.subMemo()
	if m != nil {
		if b, ok := m.bodies[src]; ok {
			return b, nil
		}
	}
	var typed *Select
	if cte.hoisted || cte.settled {
		// An enclosing query took calls out of the body (N-164): the
		// statement's pass typed it against these same scopes
		// (typePending) and left exUpAgg stand-ins for the calls, which
		// read the enclosing group's results. Typing the bound body
		// again would bring the calls back, to be refused here. Or
		// the pass placed the body's own calls by what the derived
		// tables under them read, which typing it here cannot (N-165).
		typed = cte.scoped
	} else {
		var err error
		if typed, _, err = run.newTyper(nil).sel(src, typerScopes(env)); err != nil {
			return nil, err
		}
	}
	body := decorrelateSelect(env, run, typed)
	if m != nil {
		if m.bodies == nil {
			m.bodies = map[*Select]*Select{}
		}
		m.bodies[src] = body
	}
	return body, nil
}

// typerScopes is the typer's view of env's chain: each query level's
// scope, innermost first.
func typerScopes(env *exEnv) *tscope {
	if env == nil {
		return nil
	}
	return &tscope{sc: env.sc, outer: typerScopes(env.outer)}
}

// decorrelatedBody returns sel with every reference to an enclosing
// query rewritten into a form the executor evaluates per row: a lowered
// predicate (WHERE, ON) naming an outer column becomes a Cond leaf, and
// a plain select-list or ORDER BY column becomes an expression item.
// The planner and projector resolve those shapes against the
// subquery's own scope; expressions fall back to the outer row at
// evaluation (exEnv.lookupVal). The rewrite depends only on the
// subquery and the catalog, so it is cached per statement.
//
// d is the DB the body will run on: its lookup must see the deferred
// CTEs withDeferred materialized (N-103), or the scope cannot be built
// and the body would go uncorrelated.
func decorrelatedBody(env *exEnv, d *DB, sel *Select) (*Select, error) {
	m := env.subMemo()
	if m != nil {
		if b, ok := m.bodies[sel]; ok {
			return b, nil
		}
	}
	body := decorrelateSelect(env, d, sel)
	if m != nil {
		if m.bodies == nil {
			m.bodies = map[*Select]*Select{}
		}
		m.bodies[sel] = body
	}
	return body, nil
}

func decorrelateSelect(env *exEnv, d *DB, sel *Select) *Select {
	sc, err := buildScope(d.shapeLookup(env.tx.TableShared), sel.From)
	if err != nil {
		return sel // an unknown table: the executor reports it
	}
	c := *sel
	c.Where = decorrelate(sel.Where, sc)
	if len(sel.From) > 0 {
		c.From = append([]FromItem(nil), sel.From...)
		for k := range c.From {
			c.From[k].On = decorrelate(c.From[k].On, sc.onScope(sel.From, k))
		}
	}
	outerCol := func(it SelectItem) bool {
		if it.Ex != nil || it.IsLit || it.Star || it.Agg != AggNone {
			return false
		}
		// Claimed-but-unresolved (ambiguous) stays a plain item so the
		// subquery's executor reports it; only references this scope
		// does not claim at all belong to an enclosing query.
		_, err := sc.resolve(it.Col)
		return err != nil && !sc.claims(it.Col)
	}
	for i, it := range sel.Items {
		if outerCol(it) {
			if c.Items == nil || &c.Items[0] == &sel.Items[0] {
				c.Items = append([]SelectItem(nil), sel.Items...)
			}
			c.Items[i].Ex = &ExCol{Col: it.Col}
		}
	}
	// A bare ORDER BY name that one of the subquery's own items is
	// aliased to is that output column, as Postgres reads ORDER BY
	// (output names first), never an enclosing query's: (select t3.z
	// as w from t3 order by w limit 1) failed with column "w" does not
	// exist (found under N-164). Only an AS alias counts here: a name
	// that is an outer column's own output name keeps its outer reading.
	aliased := func(c ColRef) bool {
		return c.Table == "" && slices.ContainsFunc(sel.Items, func(it SelectItem) bool { return it.As == c.Name })
	}
	for i, o := range sel.OrderBy {
		if outerCol(o.SelectItem) && !aliased(o.Col) {
			if &c.OrderBy[0] == &sel.OrderBy[0] {
				c.OrderBy = append([]OrderItem(nil), sel.OrderBy...)
			}
			c.OrderBy[i].Ex = &ExCol{Col: o.Col}
		}
	}
	if len(sel.Union) > 0 {
		c.Union = append([]UnionArm(nil), sel.Union...)
		for i := range c.Union {
			c.Union[i].Sel = decorrelateSelect(env, d, c.Union[i].Sel)
		}
	}
	return &c
}

// errSubOneColumn and errSubTooManyColumns are Postgres's refusals of a
// subquery with more than one column (42601, N-175): the first for a
// scalar or ARRAY subquery, the second for one a single value is compared
// with (IN, ANY, ALL).
func errSubOneColumn() error      { return serr.New("subquery must return only one column") }
func errSubTooManyColumns() error { return serr.New("subquery has too many columns") }

// subColumnValues is a one-column result's values, in result order.
func subColumnValues(res *Result) []any {
	vals := make([]any, len(res.Rows))
	for i, r := range res.Rows {
		vals[i] = r[0]
	}
	return vals
}

// errSubManyRows is Postgres's refusal of a scalar subquery with a second
// row, in its words; pgwire sends it as 21000, cardinality_violation
// (N-170).
func errSubManyRows() error {
	return serr.New("more than one row returned by a subquery used as an expression")
}

// scalarFromExecutor runs a scalar subquery through the executor: no
// row is NULL, one row is its value, more is an error.
func scalarFromExecutor(env *exEnv, sel *Select) (any, error) {
	res, err := runSubSelect(env, sel)
	if err != nil {
		return nil, err
	}
	if len(res.Cols) != 1 {
		return nil, errSubOneColumn()
	}
	switch len(res.Rows) {
	case 0:
		return nil, nil
	case 1:
		return res.Rows[0][0], nil
	}
	return nil, errSubManyRows()
}

// subSet is an uncorrelated IN-subquery's values as a hash set, built
// once per statement (deep-look D-28): x IN (SELECT ...) used to walk
// the memoized value list for every outer row — 449 ms for 100k outer
// rows against 500 values, beside a 30 ms scan.
type subSet struct {
	keys    map[string]struct{}
	hasNull bool
	// class is the one value kind every non-NULL element has; usable is
	// false when the elements mix kinds (or one cannot be keyed), in
	// which case comparisons need checkPred's coercion and the set is
	// not used.
	class  valueClass
	usable bool
}

// valueClass groups the runtime kinds that compare by equality of their
// canonical hash key: numbers (int64 and float64 together, as hashKey
// folds them), strings, booleans and byte strings.
type valueClass int

const (
	classNone valueClass = iota
	classNumber
	classString
	classBool
	classBytes
)

func classOf(v any) valueClass {
	switch v.(type) {
	case int64, float64:
		return classNumber
	case string:
		return classString
	case bool:
		return classBool
	case []byte:
		return classBytes
	}
	return classNone
}

// inSubquerySet answers x IN (sel) from a memoized hash set when sel is
// uncorrelated and its values are hash-comparable with x. handled is
// false when the set cannot decide, and the caller falls back to the
// comparison loop. Three-valued like the loop: a match is true; no match
// is NULL when the set holds a NULL (x = NULL is unknown) or x is NULL,
// and false otherwise; IN over no rows is false even for a NULL x.
func inSubquerySet(env *exEnv, sel *Select, x any) (result any, handled bool, err error) {
	m := env.subMemo()
	if m == nil || !m.uncorrelated(env, sel) {
		return nil, false, nil
	}
	set, ok := m.sets[sel]
	if !ok {
		vals, err := collectSubColumn(env, sel)
		if err != nil {
			return nil, true, err
		}
		set = buildSubSet(vals)
		if m.sets == nil {
			m.sets = map[*Select]*subSet{}
		}
		m.sets[sel] = set
	}
	if !set.usable {
		return nil, false, nil
	}
	if len(set.keys) == 0 && !set.hasNull {
		return false, true, nil
	}
	if x == nil {
		return nil, true, nil
	}
	if classOf(x) != set.class && len(set.keys) > 0 {
		return nil, false, nil // needs coercion: let the loop decide
	}
	// Built in a stack buffer and read in place by the lookup: the probe
	// runs once per outer row and keeps nothing (NP-42).
	var buf [64]byte
	k, err := appendHashKey1(buf[:0], x)
	if err != nil {
		return nil, false, nil
	}
	if _, hit := set.keys[string(k)]; hit {
		return true, true, nil
	}
	if set.hasNull {
		return nil, true, nil
	}
	return false, true, nil
}

func buildSubSet(vals []any) *subSet {
	set := &subSet{keys: make(map[string]struct{}, len(vals)), usable: true}
	var buf []byte
	for _, v := range vals {
		if v == nil {
			set.hasNull = true
			continue
		}
		c := classOf(v)
		if c == classNone || (set.class != classNone && c != set.class) {
			set.usable = false
			return set
		}
		set.class = c
		// Each value's key is built in buf, reused; the map keeps its
		// own copy (NP-42).
		k, err := appendHashKey1(buf[:0], v)
		if err != nil {
			set.usable = false
			return set
		}
		buf = k
		set.keys[string(k)] = struct{}{}
	}
	return set
}
