package sql

// views.go: CTEs, derived tables, and views — all one mechanism. A
// statement's WITH entries (written, or synthesized from FROM
// (SELECT ...) at parse) materialize once, in order, into per-
// statement virtual tables (DB.vtabs) that lookup layers over the
// catalog; a view is the same thing sourced from stored SELECT text,
// materialized for any statement that references its name. The join
// machinery already runs virtual tables (that is how the system
// catalog is served), so downstream nothing changes.

import (
	"slices"
	"strconv"
	"strings"

	"github.com/rohanthewiz/bytdb"
	"github.com/rohanthewiz/serr"
)

// vtabDesc builds a virtual table's synthetic descriptor from a
// result shape.
func vtabDesc(name string, res *Result) *bytdb.TableDesc {
	cols := make([]bytdb.Column, len(res.Cols))
	for i, cn := range res.Cols {
		cols[i] = bytdb.Column{Name: cn, Type: res.Types[i]}
	}
	return &bytdb.TableDesc{Name: name, Columns: cols}
}

// cteDesc is vtabDesc for a WITH entry or derived table, its column list
// applied.
func cteDesc(cte *CTE, res *Result) (*bytdb.TableDesc, error) {
	names, err := cteColNames(cte, res.Cols)
	if err != nil {
		return nil, err
	}
	desc := vtabDesc(displayCTEName(cte.Name), res)
	for i, n := range names {
		desc.Columns[i].Name = n
	}
	return desc, nil
}

// cteColNames is the output names of cte, whose body's are names: its
// column list renames the first of them and the rest keep their own
// (N-174), as for a FROM function and a LATERAL subquery. A longer list is
// Postgres's 42P10.
func cteColNames(cte *CTE, names []string) ([]string, error) {
	if len(cte.Cols) == 0 {
		return names, nil
	}
	if len(cte.Cols) > len(names) {
		what := `WITH query "` + cte.Name + `"`
		if strings.HasPrefix(cte.Name, "*derived*") {
			what = `table "` + cte.alias + `"`
		}
		return nil, serr.New(what + " has " + strconv.Itoa(len(names)) + " columns available but " +
			strconv.Itoa(len(cte.Cols)) + " columns specified")
	}
	return append(slices.Clone(cte.Cols), names[len(cte.Cols):]...), nil
}

// execSelectWith is the SELECT entry point above runSelectCore: it
// materializes the statement's WITH entries onto a DB copy, then runs
// the body (union chain or single core) with them visible.
func (d *DB) execSelectWith(s *Select) (*Result, error) {
	if len(s.With) > 0 {
		dw := *d
		dw.vtabs = make(map[string]vtab, len(d.vtabs)+len(s.With))
		for k, v := range d.vtabs {
			dw.vtabs[k] = v
		}
		for i := range s.With {
			cte := &s.With[i]
			if cte.hoisted {
				// An enclosing query took calls out of this derived
				// table (N-164): its body reads that query's group
				// results, so it only runs per run of its subquery
				// (deferredBody). Running the body as written here
				// could even succeed, when the outer column sits in a
				// subquery that no row reaches (select sum((select
				// t.n)) s where false), and its one aggregate row would
				// then be read in place of the moved call's none.
				dw.vtabs[cte.Name] = vtab{deferred: cte}
				continue
			}
			// Each entry sees the ones before it (and the statement's
			// views); its own With is always empty — Parse hoists
			// everything to the top level.
			res, err := dw.runSelectBody(cte.Sel)
			if err != nil {
				if cte.InSub {
					// A derived table inside an expression subquery may
					// read the enclosing query's row, which does not exist
					// yet (N-103): the subquery materializes it per run
					// instead (withDeferred). Any error defers, as
					// Postgres runs such a subquery's FROM only when the
					// subquery runs: one that never runs never fails, and
					// one that does reports the error then.
					dw.vtabs[cte.Name] = vtab{deferred: cte}
					continue
				}
				return nil, serr.Wrap(err, "with_query", displayCTEName(cte.Name))
			}
			desc, err := cteDesc(cte, res)
			if err != nil {
				return nil, err
			}
			dw.vtabs[cte.Name] = materialized(desc, res.Rows)
		}
		d = &dw
	}
	return d.runSelectBody(s)
}

// runSelectBody runs a SELECT's body — union chain or single core —
// ignoring any With (the caller has materialized it).
func (d *DB) runSelectBody(s *Select) (*Result, error) {
	if len(s.Union) > 0 {
		return d.execUnion(s)
	}
	return d.runSelectCore(s)
}

// displayCTEName strips the synthetic marker off a derived table's
// generated name for error messages; written CTE names pass through.
func displayCTEName(name string) string {
	if strings.HasPrefix(name, "*derived*") {
		return "subquery in FROM"
	}
	return name
}

// --- views ---

// maxViewDepth bounds view-over-view expansion. Cycles cannot be
// created in one statement (CREATE VIEW validates by running the
// body), but OR REPLACE can close a loop after the fact; the bound
// turns that into an error instead of unbounded recursion.
const maxViewDepth = 32

// withViews returns d, or a copy with every view the statement
// references materialized into vtabs. The common statement touches no
// views and pays one map probe per referenced name.
func (d *DB) withViews(st Statement) (*DB, error) {
	if !d.e.HasViews() {
		return d, nil // no view exists: nothing to materialize (D-40 step 1)
	}
	names := map[string]bool{}
	collectStmtTables(st, names)
	var dw *DB
	for name := range names {
		if _, shadowed := d.vtabs[name]; shadowed {
			continue
		}
		if d.e.View(name) == nil {
			continue
		}
		if dw == nil {
			c := *d
			c.vtabs = make(map[string]vtab, len(d.vtabs)+1)
			for k, v := range d.vtabs {
				c.vtabs[k] = v
			}
			dw = &c
		}
		if err := dw.materializeView(name, 0); err != nil {
			return nil, err
		}
	}
	if dw == nil {
		return d, nil
	}
	return dw, nil
}

// parseView parses a view's stored query through the DB's statement
// cache (NP-46). Every statement that reads a view parsed its text
// again: twice for a SELECT (viewsWriteSequences, then
// materializeView), and once more for each view typing or describing
// reaches (staticView), 2.5 µs for a four-column view. The text is the
// same until the view is replaced, so the cache serves it like any
// repeated statement. Sharing the tree is sound for the reason every
// cached tree is (parsecache.go): typing rebuilds what it changes and
// execution never writes to it (TestNP46ViewTreesStayPristine).
// Notices are dropped, as the Parse call this replaced dropped them:
// they belong to the CREATE VIEW that stored the text, not to the
// statements that read the view.
func (d *DB) parseView(query string) (Statement, error) {
	st, _, err := d.parse(query)
	return st, err
}

// materializeView parses and runs one view's stored query, first
// materializing any views it references itself, and registers the
// result under the view's name.
func (dw *DB) materializeView(name string, depth int) error {
	if _, done := dw.vtabs[name]; done {
		return nil
	}
	vd := dw.e.View(name)
	if vd == nil {
		return nil
	}
	if depth >= maxViewDepth {
		return serr.New("views nest too deeply (circular view definitions?)", "view", name)
	}
	st, err := dw.parseView(vd.Query)
	if err != nil {
		return serr.Wrap(err, "op", "parse view", "view", name)
	}
	sel, ok := st.(*Select)
	if !ok {
		return serr.New("stored view query is not a SELECT", "view", name)
	}
	// A locking clause in the body that reaches another view is checked
	// against that view's body now, as Postgres does when it expands the
	// view (it accepts such a view at CREATE VIEW). The error is
	// returned as is: it is Postgres's, word for word (N-162).
	if refs := sel.lockViews; len(refs) > 0 {
		if err := dw.lockedViews(refs, depth+1); err != nil {
			return err
		}
	}
	inner := map[string]bool{}
	collectSelTables(sel, inner)
	for n := range inner {
		if _, done := dw.vtabs[n]; !done && dw.e.View(n) != nil {
			if err := dw.materializeView(n, depth+1); err != nil {
				return err
			}
		}
	}
	// A view body is a statement of its own, typed like any other: the
	// pass used to see only the outer statement, so a literal compared
	// inside a view never took its column's type (deep-look D-23).
	if sel, err = dw.typeSelectStmt(sel); err != nil {
		return serr.Wrap(err, "view", name)
	}
	res, err := dw.execSelectWith(sel)
	if err != nil {
		return serr.Wrap(err, "view", name)
	}
	dw.vtabs[name] = materialized(vtabDesc(name, res), res.Rows)
	return nil
}

// collectStmtTables gathers every table name a statement's FROM
// clauses reference, at any depth — subqueries, union arms, and WITH
// bodies included — so view expansion can see the whole statement.
func collectStmtTables(st Statement, out map[string]bool) {
	switch s := st.(type) {
	case *Select:
		collectSelTables(s, out)
	case *Insert:
		if s.Query != nil {
			collectSelTables(s.Query, out)
		}
		for _, row := range s.Rows {
			for _, v := range row {
				if ex, ok := v.(Expr); ok {
					collectExprTables(ex, out)
				}
			}
		}
		if oc := s.Conflict; oc != nil {
			for _, ex := range oc.SetEx {
				collectExprTables(ex, out)
			}
			collectBoolTables(oc.Where, out)
		}
		collectItemsTables(s.RetItems, out)
	case *Update:
		collectFromTables(s.From, out, nil)
		for _, ex := range s.SetEx {
			collectExprTables(ex, out)
		}
		collectBoolTables(s.Where, out)
		collectItemsTables(s.RetItems, out)
	case *Delete:
		collectFromTables(s.Using, out, nil)
		collectBoolTables(s.Where, out)
		collectItemsTables(s.RetItems, out)
	case *Explain:
		collectStmtTables(s.Stmt, out)
	}
}

func collectSelTables(s *Select, out map[string]bool) {
	collectSelTablesIn(s, out, nil)
}

// collectSelTablesIn is collectSelTables under the CTE names visible
// from an enclosing query (shadow). A FROM name that a visible CTE
// defines reads the CTE, not a relation, so it is not collected: WITH v
// AS (...) SELECT * FROM v used to materialize a view also named v —
// all its work wasted, and any error it raised failing a statement
// that never read it (NP-29). A CTE body sees only the CTEs before it
// (a non-recursive CTE cannot read itself), so its own name inside its
// body still means the relation.
func collectSelTablesIn(s *Select, out map[string]bool, shadow map[string]bool) {
	if len(s.With) > 0 {
		inner := make(map[string]bool, len(shadow)+len(s.With))
		for k := range shadow {
			inner[k] = true
		}
		for _, c := range s.With {
			collectSelTablesIn(c.Sel, out, inner)
			inner[c.Name] = true
		}
		shadow = inner
	}
	collectFromTables(s.From, out, shadow)
	collectBoolTablesIn(s.Where, out, shadow)
	collectBoolTablesIn(s.Having, out, shadow)
	collectItemsTablesIn(s.Items, out, shadow)
	for _, g := range s.GroupBy {
		collectExprTablesIn(g.Ex, out, shadow)
	}
	for _, o := range s.OrderBy {
		collectExprTablesIn(o.Ex, out, shadow)
	}
	for _, arm := range s.Union {
		collectSelTablesIn(arm.Sel, out, shadow)
	}
}

// collectFromTables collects a FROM (or UPDATE ... FROM, DELETE ...
// USING) list's relation names, its ON conditions' subqueries, and the
// subqueries in its set-returning functions' arguments. A function item
// names a function, not a relation: UPDATE ... FROM generate_series(...)
// used to collect "generate_series" as a table and skip its arguments
// (NP-29). SELECT, UPDATE and DELETE share it so they cannot drift.
func collectFromTables(from []FromItem, out map[string]bool, shadow map[string]bool) {
	for _, f := range from {
		if f.Table != "" && f.FuncArgs == nil && !shadow[f.Table] {
			out[f.Table] = true
		}
		collectBoolTablesIn(f.On, out, shadow)
		for _, a := range f.FuncArgs {
			collectExprTablesIn(a, out, shadow)
		}
	}
}

func collectItemsTables(items []SelectItem, out map[string]bool) {
	collectItemsTablesIn(items, out, nil)
}

func collectItemsTablesIn(items []SelectItem, out map[string]bool, shadow map[string]bool) {
	for _, it := range items {
		collectExprTablesIn(it.Ex, out, shadow)
	}
}

func collectBoolTables(e BoolExpr, out map[string]bool) {
	collectBoolTablesIn(e, out, nil)
}

func collectBoolTablesIn(e BoolExpr, out map[string]bool, shadow map[string]bool) {
	switch n := e.(type) {
	case *Cond:
		collectExprTablesIn(n.Ex, out, shadow)
	case *Not:
		collectBoolTablesIn(n.Expr, out, shadow)
	case *And:
		for _, sub := range n.Exprs {
			collectBoolTablesIn(sub, out, shadow)
		}
	case *Or:
		for _, sub := range n.Exprs {
			collectBoolTablesIn(sub, out, shadow)
		}
	}
}

func collectExprTables(e Expr, out map[string]bool) {
	collectExprTablesIn(e, out, nil)
}

func collectExprTablesIn(e Expr, out map[string]bool, shadow map[string]bool) {
	walkExpr(e, func(sub Expr) bool {
		if s, ok := sub.(*ExSub); ok {
			collectSelTablesIn(s.Sel, out, shadow)
			return false
		}
		return true
	})
}

// viewsWriteSequences reports whether any view the statement reads, at
// any depth, calls nextval or setval. Reading such a view writes, so
// the statement needs a writable transaction: it used to get the read
// snapshot every view-reading SELECT gets, and failed (NP-29).
func (d *DB) viewsWriteSequences(st Statement) bool {
	if !d.e.HasViews() {
		return false
	}
	names := map[string]bool{}
	collectStmtTables(st, names)
	seen := map[string]bool{}
	var walk func(name string, depth int) bool
	walk = func(name string, depth int) bool {
		if seen[name] || depth >= maxViewDepth {
			return false
		}
		seen[name] = true
		if _, shadowed := d.vtabs[name]; shadowed {
			return false
		}
		vd := d.e.View(name)
		if vd == nil {
			return false
		}
		vst, err := d.parseView(vd.Query)
		if err != nil {
			return false // materialization reports it
		}
		sel, ok := vst.(*Select)
		if !ok {
			return false
		}
		if selectWritesSequences(sel) {
			return true
		}
		inner := map[string]bool{}
		collectSelTables(sel, inner)
		for n := range inner {
			if walk(n, depth+1) {
				return true
			}
		}
		return false
	}
	for name := range names {
		if walk(name, 0) {
			return true
		}
	}
	return false
}

// usesViews reports whether the statement references any view — the
// cheap pre-check that decides whether execution needs the wrapping
// snapshot and materialization pass.
func (d *DB) usesViews(st Statement) bool {
	if !d.e.HasViews() {
		return false
	}
	names := map[string]bool{}
	collectStmtTables(st, names)
	for name := range names {
		if _, shadowed := d.vtabs[name]; shadowed {
			continue
		}
		if d.e.View(name) != nil {
			return true
		}
	}
	return false
}

// staticWith registers a SELECT's WITH entries as empty-row virtual
// tables with statically derived shapes — for the paths that must
// resolve names without executing anything (EXPLAIN, Describe).
func (d *DB) staticWith(s *Select) (*DB, error) {
	if len(s.With) == 0 {
		return d, nil
	}
	dw := *d
	dw.vtabs = make(map[string]vtab, len(d.vtabs)+len(s.With))
	for k, v := range d.vtabs {
		dw.vtabs[k] = v
	}
	for _, cte := range s.With {
		res := &Result{}
		if err := describeSelect(dw.lookup(dw.e.TableShared), cte.Sel,
			func(any, bytdb.ColType) {}, res); err != nil {
			if cte.InSub {
				// A subquery's derived table reading the enclosing row
				// (N-103) has no static shape here, as it has no rows
				// before its subquery runs; the typing pass derives its
				// shape where the subquery's FROM names it.
				continue
			}
			return nil, serr.Wrap(err, "with_query", displayCTEName(cte.Name))
		}
		desc, err := cteDesc(&cte, res)
		if err != nil {
			return nil, err
		}
		dw.vtabs[cte.Name] = vtab{desc: desc, rows: [][]any{}}
	}
	return &dw, nil
}

// staticViews is withViews without execution: each referenced view's
// shape comes from describing its stored query, and it registers with
// no rows. Depth-limited like the real expansion.
func (d *DB) staticViews(st Statement) (*DB, error) {
	if !d.e.HasViews() {
		return d, nil
	}
	names := map[string]bool{}
	collectStmtTables(st, names)
	dw := d
	for name := range names {
		next, err := dw.staticView(name, 0)
		if err != nil {
			return nil, err
		}
		dw = next
	}
	return dw, nil
}

func (d *DB) staticView(name string, depth int) (*DB, error) {
	if _, done := d.vtabs[name]; done {
		return d, nil
	}
	vd := d.e.View(name)
	if vd == nil {
		return d, nil
	}
	if depth >= maxViewDepth {
		return nil, serr.New("views nest too deeply (circular view definitions?)", "view", name)
	}
	st, err := d.parseView(vd.Query)
	if err != nil {
		return nil, serr.Wrap(err, "op", "parse view", "view", name)
	}
	sel, ok := st.(*Select)
	if !ok {
		return nil, serr.New("stored view query is not a SELECT", "view", name)
	}
	inner := map[string]bool{}
	collectSelTables(sel, inner)
	dw := d
	for n := range inner {
		if dw, err = dw.staticView(n, depth+1); err != nil {
			return nil, err
		}
	}
	if sel, err = dw.typeSelectStmt(sel); err != nil {
		return nil, serr.Wrap(err, "view", name)
	}
	// The body's CTE shapes live on a side copy used only to describe
	// it — they must not leak into the outer scope, where they could
	// shadow real names.
	cteDW, err := dw.staticWith(sel)
	if err != nil {
		return nil, err
	}
	res := &Result{}
	if err := describeSelect(cteDW.lookup(cteDW.e.TableShared), sel,
		func(any, bytdb.ColType) {}, res); err != nil {
		return nil, serr.Wrap(err, "view", name)
	}
	desc := vtabDesc(name, res)
	out := *dw
	out.vtabs = make(map[string]vtab, len(dw.vtabs)+1)
	for k, v := range dw.vtabs {
		out.vtabs[k] = v
	}
	out.vtabs[name] = vtab{desc: desc, rows: [][]any{}}
	return &out, nil
}

// execCreateView validates the view statically — parsed, typed and
// described against the catalog, with referenced views described the
// same way — and stores the text.
//
// It used to run the body once. Postgres never does: a view over a
// large join was computed in full just to be discarded, a body calling
// nextval was refused (the run was read-only) or would have drawn, and
// one that fails only on data (select 1/0) could not be created at all
// (NP-29). Typing and describing check what running did: every name
// resolves, every operator exists, the output columns are known.
func (d *DB) execCreateView(s *CreateView) (*Result, error) {
	st, err := Parse(s.Query)
	if err != nil {
		return nil, err
	}
	// The body is stored as text and re-parsed at every use, where no
	// arguments exist to bind: CREATE VIEW v AS SELECT $1 used to be
	// accepted and then yield the raw placeholder (deep-look D-21).
	if n := numParams(st); n > 0 {
		return nil, serr.New("there is no parameter $"+strconv.Itoa(n),
			"hint", "a view body cannot use placeholders")
	}
	dv, err := d.staticViews(st)
	if err != nil {
		return nil, err
	}
	// Typed like every executed SELECT (and as each later use will be).
	sel, err := dv.typeSelectStmt(st.(*Select))
	if err != nil {
		return nil, err
	}
	// The body's CTEs, described statically, on a side copy (as
	// staticView does for a stored view).
	cteDW, err := dv.staticWith(sel)
	if err != nil {
		return nil, err
	}
	res := &Result{}
	if err := describeSelect(cteDW.lookup(cteDW.e.TableShared), sel,
		func(any, bytdb.ColType) {}, res); err != nil {
		return nil, err
	}
	if err := checkViewColumnNames(res.Cols); err != nil {
		return nil, err
	}
	if err := d.e.CreateView(s.Name, s.Query, s.OrReplace); err != nil {
		return nil, err
	}
	return &Result{}, nil
}

// checkViewColumnNames refuses a view whose output columns repeat a
// name, as Postgres does: a view is a relation, and a relation's
// column names are unique (42701 `column "min" specified more than
// once`). Repeats come easily since output columns are named after
// their function (min(a), min(b) -> min, min; N-075). Even identical
// expressions (select a, a) are refused, since the rule is about
// names; AS gives each column its own.
//
// It runs at CREATE [OR REPLACE] VIEW only. A view stored before this
// check (or through Engine.CreateView, which takes text unvalidated)
// may repeat a name; it keeps opening, because materializeView
// re-derives the columns at each use and scope lookup reports a
// by-name reference to the repeated name as ambiguous — the same
// behaviour a derived table or CTE with repeated names has, which
// Postgres allows. Postgres words CREATE OR REPLACE over an existing
// view differently (`column "a" of relation "v" already exists`, from
// its add-column path), with the same 42701; one wording serves both
// here.
func checkViewColumnNames(cols []string) error {
	seen := make(map[string]bool, len(cols))
	for _, c := range cols {
		if seen[c] {
			return serr.New(`column "`+c+`" specified more than once`, "column", c)
		}
		seen[c] = true
	}
	return nil
}

// execDropView runs DROP VIEW [IF EXISTS] v [CASCADE]. Views that read
// v, directly or through other views, refuse the drop unless CASCADE
// drops them too (Engine.DropViewWith).
func (d *DB) execDropView(s *DropView) (*Result, error) {
	existed, deps, err := d.e.DropViewWith(s.Name, dropOpts(s.Cascade))
	if err != nil {
		return nil, err
	}
	if !existed {
		if s.IfExists {
			return &Result{Notice: `view "` + s.Name + `" does not exist, skipping`}, nil
		}
		return nil, serr.New(`view "` + s.Name + `" does not exist`)
	}
	return &Result{Notice: strings.Join(cascadeNotices(deps), "\n")}, nil
}
