package sql

import (
	"cmp"
	"context"
	"slices"
	"strings"

	"github.com/rohanthewiz/bytdb"
	"github.com/rohanthewiz/serr"
)

// scope is the row shape a FROM clause produces: each table's columns
// concatenated in FROM order. Column references resolve to ordinals
// in the combined row.
type scope struct {
	tables []scopeTable
	width  int
	// correlated marks the scope of a subquery the full executor runs
	// per outer row (subselect.go): a column it does not resolve may be
	// an outer reference, which evaluation finds through exEnv.outer.
	// Only the aggregate rewriter consults it — it otherwise insists that
	// every column be a group key or an aggregate argument.
	correlated bool
	// outers lists the scopes of the queries enclosing this one,
	// innermost first, when it runs as a correlated subquery (empty
	// otherwise). Evaluation reaches outer columns through the exEnv
	// chain; this copy serves the static work done before any row
	// exists: the aggregate rewriter keys and types an aggregate's
	// argument that reads an enclosing query's column, as in
	// (select sum(t2.y * t.k) from t2), and spots an aggregate that
	// reads only such columns (resolveOuter, exprKey, exprType).
	outers []*scope
	// merged holds the columns of JOIN ... USING: to an unqualified
	// reference a join's two copies are one column, as in Postgres, so
	// they are not ambiguous with each other. They still are with a
	// column of that name in a table the USING did not join (resolve).
	// For the INNER and LEFT joins bytdb has, the merged value is the
	// left table's (equal to the right's, or the left row's own when the
	// right side is NULL-extended). nil without USING.
	merged usingMerges
	// colMemo remembers the ordinal each column-reference node resolved
	// to in this scope (NP-45; exEnv.colVal), so a statement resolves a
	// node by name once rather than once per row. It is written during
	// evaluation, which is safe because a scope belongs to one statement
	// running on one goroutine: scopes are built per execution and never
	// cached across statements. A cache that shares a scope between
	// goroutines must drop this memo (or copy the scope) first.
	// Every entry stays true for the scope's life: tables, width and
	// merged are only written while buildScope builds the scope.
	// It is a pointer to keep scope in its size class (see colMemo).
	colMemo *colMemo
}

// usingMerges holds the merged columns of a FROM's USING joins, as the
// combined ordinals of the two columns each equates: the right-hand copy
// maps to the left-hand one. A right-hand copy is in at most one merge:
// once merged, a column is hidden from every join around that one. It is
// a map because a long USING chain asks about each of its columns once
// per join (hides).
type usingMerges map[int]int

// hides reports whether ord, a column of one of sc's tables, is the
// right-hand copy of a USING column merged within sc: an unqualified
// name means the left copy, so the right one does not count as a second
// match.
//
// Scopes over part of a FROM (window) share the whole map, so a merge
// counts only when its left copy is in sc too: a parenthesised join's
// own conditions do not see what a join around it merges. The left copy
// always precedes ord, so only sc's start needs checking.
func (sc *scope) hides(ord int) bool {
	left, ok := sc.merged[ord]
	return ok && left >= sc.tables[0].off
}

// usingCol finds the column a USING name means on one side of a join
// (sc is that side alone): its table and ordinal, and how many visible
// columns have the name. A column merged by an earlier USING counts
// once, so a JOIN b USING (x) JOIN c USING (x) equates c.x with a.x.
func (sc *scope) usingCol(name string) (st scopeTable, ord, n int) {
	for _, t := range sc.tables {
		if i := t.desc.ColIndex(name); i >= 0 && !sc.hides(t.off+i) {
			if n++; n == 1 {
				st, ord = t, t.off+i
			}
		}
	}
	return st, ord, n
}

type scopeTable struct {
	name string // what qualifiers match: the alias, or the table name
	desc *bytdb.TableDesc
	off  int     // this table's first ordinal in the combined row
	rows [][]any // materialized rows of a virtual system table; nil for real tables
	// fn is set for a function in FROM (srf.go). Its rows are produced
	// per join run (runJoin) rather than held here, so rows is only the
	// empty, non-nil marker that makes every planner path treat the
	// table as virtual: no index, no pushdown, no column masks.
	fn *fromFuncScan
}

func buildScope(lookup tableLookup, items []FromItem) (*scope, error) {
	sc := newScope(len(items))
	seen := map[string]bool{}
	using := false
	for _, it := range items {
		name := it.Alias
		if name == "" {
			// A schema-qualified system table is referenced by its bare
			// name (pg_catalog.pg_class c aside, ON n.oid = ... uses
			// pg_class.oid), as in Postgres. A function item's default
			// name is the function's (generate_series), qualified or not.
			name = it.Table
			if _, bare, ok := strings.Cut(name, "."); ok {
				name = bare
			}
		}
		var desc *bytdb.TableDesc
		var rows [][]any
		var fn *fromFuncScan
		if it.FuncArgs != nil {
			// A function in FROM: a virtual table whose rows come later,
			// per join run (srf.go). The name never consults the catalog,
			// so a table called generate_series cannot shadow the call.
			var err error
			if desc, fn, err = fromFuncTable(it, name); err != nil {
				return nil, err
			}
			rows = [][]any{}
		} else if desc, rows = lookup(it.Table); desc == nil {
			return nil, noSuchTable(it.Table)
		}
		if seen[name] {
			return nil, serr.New("table name appears twice in FROM; alias one of them", "name", name)
		}
		seen[name] = true
		using = using || len(it.Using) > 0
		sc.tables = append(sc.tables, scopeTable{name: name, desc: desc, off: sc.width, rows: rows, fn: fn})
		sc.width += len(desc.Columns)
	}
	if using {
		sc.mergeUsing(items)
	}
	return sc, nil
}

// mergeUsing records the USING columns of items' joins. A join is
// visited once both its sides are complete (by the item its right side
// ends at, innermost first where several end together), because what a
// name means on a side depends on the merges inside it. A name either
// side lacks is left for foldUsing to refuse; so is a join whose right
// side runs past items, which a caller may cut short (the scope to the
// left of a lateral item).
func (sc *scope) mergeUsing(items []FromItem) {
	type join struct{ lo, k, hi int }
	var joins []join
	for k := range items {
		if len(items[k].Using) > 0 {
			if lo, hi := joinWindow(items, k); k > 0 && hi <= len(items) {
				joins = append(joins, join{lo, k, hi})
			}
		}
	}
	slices.SortFunc(joins, func(a, b join) int { return cmp.Or(a.hi-b.hi, b.k-a.k) })
	sc.merged = usingMerges{} // the windows below share it, and see each join's merges once added
	for _, j := range joins {
		left, right := sc.window(j.lo, j.k), sc.window(j.k, j.hi)
		for _, c := range items[j.k].Using {
			_, l, ln := left.usingCol(c)
			_, r, rn := right.usingCol(c)
			if ln > 0 && rn > 0 {
				sc.merged[r] = l
			}
		}
	}
}

// joinWindow gives the items the join item k starts is made of, as the
// half-open range [lo, hi): k's right side runs from k to hi (one item,
// or a parenthesised join's Span), and its left side from lo, the start
// of the innermost parentheses around k, or of the FROM. It is also
// what the join's ON condition may name:
//
//	a LEFT JOIN (b JOIN c ON p) ON q     p: [1, 3)   q: [0, 3)
//
// hi may lie past the end of items when a caller passes only the first
// ones.
func joinWindow(items []FromItem, k int) (lo, hi int) {
	hi = k + items[k].span()
	for g := k - 1; g > 0; g-- {
		if g+items[g].span() > k {
			return g, hi
		}
	}
	return 0, hi
}

// nullable reports whether a LEFT JOIN of items can NULL-extend item k:
// k is its right side, or lies in the parenthesised join that is. A
// condition from outside that join must not narrow k's scan, since a
// row it dropped early would come back NULL-extended.
func nullable(items []FromItem, k int) bool {
	for ; k > 0; k, _ = joinWindow(items, k) {
		if items[k].Join == JoinLeft {
			return true
		}
	}
	return false
}

// scopeOfOne is a one-table scope and its table in one allocation.
type scopeOfOne struct {
	sc scope
	t  [1]scopeTable
}

// newScope returns an empty scope with room for n tables. A one-table
// scope — every single-table statement builds at least two, one to type
// it and one to run it — comes with its table slot in the same
// allocation (scopeOfOne), and a larger one sizes its tables once
// rather than growing them (NP-47). The scope itself keeps its size, and
// so its size class, for the scopes made elsewhere (prefix, the typing
// pass).
func newScope(n int) *scope {
	switch {
	case n == 1:
		one := &scopeOfOne{}
		one.sc.tables = one.t[:0]
		return &one.sc
	case n > 1:
		return &scope{tables: make([]scopeTable, 0, n)}
	}
	return &scope{}
}

// prefix is the scope of the first n tables: what a lateral item after
// them may read.
func (sc *scope) prefix(n int) *scope { return sc.window(0, n) }

// window is the scope of tables lo to hi (exclusive). They keep their
// offsets, so ordinals stay those of the combined row.
func (sc *scope) window(lo, hi int) *scope {
	last := sc.tables[hi-1]
	return &scope{tables: sc.tables[lo:hi], width: last.off + len(last.desc.Columns), merged: sc.merged}
}

// onScope is the scope item k's ON condition sees: its join's two sides
// (joinWindow). items must be the whole FROM sc was built from.
func (sc *scope) onScope(items []FromItem, k int) *scope { return sc.window(joinWindow(items, k)) }

// resolve maps a column reference to its combined-row ordinal. An
// unqualified name must be unambiguous across the scope's tables, and
// a name must be unique within its table: stored tables cannot repeat
// a column name, but a derived table or CTE can (SELECT a.id, b.id
// FROM a, b), and Postgres then calls any reference to it ambiguous —
// resolving to the first silently picked a column the query never
// named (deep-look D-21). TableDesc.ColIndexUnique answers both
// questions in one pass, through a name index on wide descriptors.
//
// A USING column needs no case of its own. Each join hides its right
// copy, so a merged column is one candidate however long the chain, and
// like any other it is ambiguous beside a second one (c has an x too):
//
//	a JOIN b USING (x) JOIN c USING (x)       x: a.x
//	a JOIN b USING (x) JOIN c ON c.id = a.id  x: a.x or c.x, refused
//
// The second form read a.x until N-181: the merged column was looked up
// first and hid every other x in the FROM. Postgres refuses it (42702),
// and the statement gave no sign of which x it had read.
//
// A qualifier matches one table, since buildScope refuses a repeated
// name. The exception is ON CONFLICT DO UPDATE's scope (conflictScope),
// where the target can be called excluded too. Reading the first match
// there would make SET y = excluded.y assign the row its own value.
func (sc *scope) resolve(c ColRef) (int, error) {
	if c.Table != "" {
		for i, st := range sc.tables {
			if st.name == c.Table {
				if slices.ContainsFunc(sc.tables[i+1:], func(o scopeTable) bool { return o.name == c.Table }) {
					return -1, ambiguousTable(c.Table)
				}
				ord, unique := st.desc.ColIndexUnique(c.Name)
				if ord < 0 {
					return -1, noSuchColumn(c.Table, c.Name)
				}
				if !unique {
					return -1, ambiguousColumn(c.Name)
				}
				return st.off + ord, nil
			}
		}
		return -1, noTableInFrom(c.Table)
	}
	found := -1
	for _, st := range sc.tables {
		if ord, unique := st.desc.ColIndexUnique(c.Name); ord >= 0 && !sc.hides(st.off+ord) {
			if found >= 0 || !unique {
				return -1, ambiguousColumn(c.Name)
			}
			found = st.off + ord
		}
	}
	if found < 0 {
		return -1, noSuchColumn("", c.Name)
	}
	return found, nil
}

// outerScopes lists the scopes of the queries enclosing the one env
// starts, innermost first: env's own scope, then each outer env's.
// Copies of an env share their scope, so a chain holds one entry per
// query level.
func outerScopes(env *exEnv) []*scope {
	var out []*scope
	for e := env; e != nil; e = e.outer {
		out = append(out, e.sc)
	}
	return out
}

// setOuter marks sc as the scope of a query that runs inside env's (a
// correlated subquery; env is DB.outer, nil at the top level).
func (sc *scope) setOuter(env *exEnv) {
	sc.correlated = env != nil
	sc.outers = outerScopes(env)
}

// claims reports whether c belongs to this scope by name: its
// qualifier names one of the scope's tables, or, unqualified, one of
// the tables has a column of that name. A reference the scope claims
// but cannot resolve (an ambiguous name, a missing column of a named
// table) is an error here, never an outer reference — Postgres looks
// outward only for a name the inner query does not have.
func (sc *scope) claims(c ColRef) bool {
	if c.Table != "" {
		return slices.ContainsFunc(sc.tables, func(st scopeTable) bool { return st.name == c.Table })
	}
	return slices.ContainsFunc(sc.tables, func(st scopeTable) bool { return st.desc.ColIndex(c.Name) >= 0 })
}

// resolveOuter resolves a reference this scope does not claim against
// the enclosing queries' scopes (sc.outers), innermost first: lvl is
// the index into sc.outers (0 is the query directly enclosing this
// one) and ord the column's ordinal in that scope. ok is false when
// this scope claims c, or no enclosing scope resolves it.
func (sc *scope) resolveOuter(c ColRef) (lvl, ord int, ok bool) {
	return sc.resolveIn(sc.outers, c)
}

// resolveIn is resolveOuter against an explicit list of enclosing
// scopes, for a scope whose own outers are not set (the reduced
// subquery runners, which keep their scope across runs).
func (sc *scope) resolveIn(outers []*scope, c ColRef) (lvl, ord int, ok bool) {
	if sc.claims(c) {
		return 0, 0, false
	}
	for i, o := range outers {
		if ord, err := o.resolve(c); err == nil {
			return i, ord, true
		}
		if o.claims(c) {
			return 0, 0, false // that level's error (ambiguous) stands
		}
	}
	return 0, 0, false
}

func ambiguousColumn(name string) error {
	return serr.New(`column reference "`+name+`" is ambiguous; qualify it`, "column", name)
}

// ambiguousTable is the error for a qualifier that two tables of its
// scope answer to (42P09), which takes an INSERT target called excluded.
// An alias is the way out, for a table of that name as well.
func ambiguousTable(name string) error {
	return serr.New(`table reference "`+name+`" is ambiguous`, "table", name,
		"hint", "Give the INSERT's target another alias: INSERT INTO ... AS t.")
}

// table finds a scope table by alias or name (for t.* expansion).
func (sc *scope) table(name string) (scopeTable, error) {
	for _, st := range sc.tables {
		if st.name == name {
			return st, nil
		}
	}
	return scopeTable{}, noTableInFrom(name)
}

// starTables is the scope tables a star select item expands over, in
// FROM order: the one it names for t.*, every table for a bare * that
// sits beside other items (select *, count(*) over () from t, N-108).
// A bare * needs a FROM clause, as SELECT * does.
func (sc *scope) starTables(it SelectItem) ([]scopeTable, error) {
	if it.Col.Table == "" {
		if len(sc.tables) == 0 {
			return nil, serr.New("SELECT * requires a FROM clause")
		}
		return sc.tables, nil
	}
	st, err := sc.table(it.Col.Table)
	if err != nil {
		return nil, err
	}
	return []scopeTable{st}, nil
}

// column is the descriptor column behind a combined ordinal.
func (sc *scope) column(ord int) bytdb.Column {
	st := sc.tables[sc.tableOf(ord)]
	return st.desc.Columns[ord-st.off]
}

// qualName names the column behind a combined ordinal the way Postgres
// does in its grouping errors: the FROM item's alias (or table name),
// a dot, the column name — "t.n" however the query spelled the
// reference (n, t.n, or through a USING merge).
func (sc *scope) qualName(ord int) string {
	st := sc.tables[sc.tableOf(ord)]
	return st.name + "." + st.desc.Columns[ord-st.off].Name
}

// tableOf is the index of the scope table containing ordinal ord.
func (sc *scope) tableOf(ord int) int {
	for i := len(sc.tables) - 1; i >= 0; i-- {
		if ord >= sc.tables[i].off {
			return i
		}
	}
	return 0
}

// binding is one predicate's resolved operand ordinals in the
// combined row; r is -1 when the right side is a literal.
type binding struct{ l, r int }

// binds maps a condition's predicate leaves to their bindings. The
// zero value is empty and ready to use.
//
// The first bindsInline leaves sit in an inline array, searched by
// pointer; any beyond go to a map (NP-47). Almost every condition a plan
// or a join binds has one to four leaves, and a map cost each plan two
// allocations (the map and its first group) and a hash per lookup,
// which evalPreds does for every leaf of every row it filters. A long
// OR chain still gets constant-time lookups for all but its first
// leaves from the map.
//
// A binds is written only while its plan is built (set, bind) and only
// read after. Copying one (chooseOrderedPlan's candidates) copies the
// inline entries and shares the map, which is safe because neither
// copy is written again.
type binds struct {
	n   int
	inl [bindsInline]bindEntry
	m   map[*Pred]binding
}

const bindsInline = 4

type bindEntry struct {
	pr *Pred
	b  binding
}

// set records pr's binding, replacing any earlier one for the same node
// (a tree that reaches one Pred twice binds it twice, as the map did).
func (b *binds) set(pr *Pred, bd binding) {
	for i := 0; i < b.n; i++ {
		if b.inl[i].pr == pr {
			b.inl[i].b = bd
			return
		}
	}
	if b.n < bindsInline {
		b.inl[b.n] = bindEntry{pr, bd}
		b.n++
		return
	}
	if b.m == nil {
		b.m = map[*Pred]binding{}
	}
	b.m[pr] = bd
}

// get returns pr's binding, or the zero binding for a node never bound,
// as a map read did.
func (b *binds) get(pr *Pred) binding {
	for i := 0; i < b.n; i++ {
		if b.inl[i].pr == pr {
			return b.inl[i].b
		}
	}
	return b.m[pr]
}

// bind resolves every column reference in a condition against sc,
// recording each leaf's ordinals.
func (b *binds) bind(e BoolExpr, sc *scope) error {
	return walkPreds(e, func(pr *Pred) error {
		l, err := sc.resolve(pr.Item.Col)
		if err != nil {
			return err
		}
		r := -1
		if pr.RItem != nil {
			if r, err = sc.resolve(pr.RItem.Col); err != nil {
				return err
			}
		}
		b.set(pr, binding{l, r})
		return nil
	})
}

// evalPreds evaluates a bound condition over one combined row. base
// supplies the evaluation environment for Cond leaves (nil when the
// tree is known to hold none).
func evalPreds(e BoolExpr, b *binds, base *exEnv, vals []any) (tri, error) {
	return evalBool(e, func(leaf BoolExpr) (tri, error) {
		switch n := leaf.(type) {
		case *Pred:
			bd := b.get(n)
			rhs := n.Val
			if bd.r >= 0 {
				rhs = vals[bd.r]
			}
			return checkPred(vals[bd.l], n.Op, rhs)
		case *Cond:
			if base == nil {
				return triUnknown, serr.New("internal: expression condition without an environment")
			}
			// Point the caller's env at this row for the call instead of
			// copying it: a copy escaped to the heap, one ~96-byte
			// allocation per row per Cond (deep-look D-44). Evaluation
			// never keeps the env past the call (a subquery links it as
			// its outer scope only while it runs), and the previous row
			// is restored for whoever set it.
			prev := base.row
			base.row = vals
			t, err := evalTruth(base, n.Ex)
			base.row = prev
			return t, err
		}
		return triUnknown, serr.New("internal: unknown condition leaf")
	})
}

// fromPlan is a prepared FROM clause: the scope, one nested-loop step
// per table, and the bound WHERE, applied to full combined rows.
type fromPlan struct {
	sc    *scope
	steps []joinStep
	where BoolExpr
	b     binds // combined-space bindings for the WHERE and every ON

	// flip lets a two-table inner hash join hash its left table instead
	// of its right one when the left holds fewer rows (flipShape,
	// buildLeft; NP-44). Only callers that promise nothing about row
	// order set it: a SELECT, an aggregate, a window's base rows, and
	// their EXPLAIN. UPDATE ... FROM and DELETE ... USING take each
	// target row's first match, and a correlated subquery's plan
	// (corrsub.go) keeps its right table's build across outer rows,
	// which a left build would rebuild per row.
	flip bool
	// nest is what a FROM needs beyond a plain chain of joins (joinNest);
	// nil for almost every statement.
	nest *joinNest
	// use is the SELECT's column-reference analysis its steps' masks
	// read (colneed.go, N-117), held here so setting it allocates
	// nothing; readColumnsOf points every step at it.
	use colUse
}

// joinNest is the part of a prepared FROM that only some joins need.
//
// Parenthesised joins (FromItem.Span, N-176) run in the same nested loop
// as any other, one step per table, because the parentheses change only
// when a condition is checked and what a LEFT JOIN extends with NULLs:
//
//	a LEFT JOIN (b JOIN c ON p) ON q JOIN d ON r
//
//	step 0  a
//	step 1    b            starts the parentheses: clears hit[1]
//	step 2      c, p       the last item inside
//	        ── ends[3]: q true? then hit[1] = true, go on; else drop the row
//	step 3        d, r
//	after step 1's scan: hit[1] still false ─► a + NULLs for b and c ─► step 3
//
// So each step still scans with the bounds its conditions give it, per
// row of the steps before, and c may be reached through an index on a
// value of a, which materializing the inner join would lose.
type joinNest struct {
	// ends[k] lists the parenthesised joins whose last item is k-1, by
	// the item each starts at, innermost first; nil without any. Those
	// with nothing to do at their end are left out (FromItem.grouped), so
	// a comma or an UPDATE's FROM costs a run nothing.
	ends [][]int
	// on[k] is the scope step k's ON is evaluated in when it holds an
	// expression condition and does not see the whole FROM. Such a
	// condition finds its columns by name as it runs, where an
	// unqualified name must not meet a table the ON does not see:
	//
	//	a JOIN b ON abs(y) = 1 JOIN c ON ...     c may have a y as well
	//
	// Plain comparisons need none; they are bound to ordinals up front.
	on []*scope
}

// newJoinNest builds a FROM's joinNest, nil when it needs none.
func newJoinNest(sc *scope, items []FromItem) *joinNest {
	var ends [][]int
	for k := len(items) - 1; k > 0; k-- { // later starts are the inner ones
		if !items[k].grouped() {
			continue
		}
		if ends == nil {
			ends = make([][]int, len(items)+1)
		}
		end := k + items[k].span()
		ends[end] = append(ends[end], k)
	}
	var ons []*scope
	for k := range items {
		if on := items[k].On; on == nil || !hasCond(on) {
			continue
		}
		if on := sc.onScope(items, k); len(on.tables) < len(sc.tables) {
			if ons == nil {
				ons = make([]*scope, len(items))
			}
			ons[k] = on
		}
	}
	if ends == nil && ons == nil {
		return nil
	}
	return &joinNest{ends: ends, on: ons}
}

// hasCond reports whether a condition holds an expression leaf (Cond).
func hasCond(e BoolExpr) bool {
	switch n := e.(type) {
	case *Cond:
		return true
	case *And:
		return slices.ContainsFunc(n.Exprs, hasCond)
	case *Or:
		return slices.ContainsFunc(n.Exprs, hasCond)
	case *Not:
		return hasCond(n.Expr)
	}
	return false
}

// joinStep scans one table once per combination of the tables before
// it. static conjuncts mention only this table and push into every
// scan; each template re-binds a conjunct between this table and an
// earlier one, turning it into a literal predicate per outer row (the
// index nested-loop: an equality template on a key prefix makes the
// inner scan a point get or bounded range).
type joinStep struct {
	it     FromItem
	st     scopeTable
	static []BoolExpr
	tmpls  []predTmpl
	// colUse is the analysis of the SELECT whose column references bound
	// what this step's scans decode (colneed.go), shared by the plan's
	// steps; nil outside a SELECT. cols caches the mask, computed on
	// first use (colsDone).
	colUse   *colUse
	cols     []bool
	colsDone bool
	// hashInts keys the hash table by int64 (joinTable's int-key mode):
	// one key column, stored as int64 on both sides (intHashKeys). It
	// sits beside colsDone, in that bool's padding, so joinStep (copied
	// into every fromPlan) stays the size it was before NP-42.
	hashInts bool
	// keepHash keeps this hash step's build table across runs of its
	// plan, in the statement's subquery memo (subMemo.hashes): a
	// correlated subquery's step whose build reads nothing of the outer
	// row (keepHashes, NP-44). In the same padding as hashInts.
	keepHash bool

	// probes are IN-list conjuncts on this table's columns (col IN
	// (constants), col = ANY(array)). They are Conds, so they cannot join
	// static — the step's scan filter runs without an evaluation
	// environment — but the planner may turn one into key probes
	// (inlist.go, deep-look D-38); the WHERE or ON that holds them still
	// checks every row.
	probes []BoolExpr
	plan   *plan // precomputed access path (order-aware single-table scan); nil: plan per outer row

	// tmplPreds/tmplPlan cache the nested-loop inner scan across outer
	// rows. Planning from scratch per outer row cost ~6 map allocations
	// plus a full predicate re-analysis, all to reach the same access
	// path every time: which columns are bound and the Go type of each
	// bound value (fixed per source column) fully determine planScan's
	// choice. So the template Pred nodes are allocated once and their
	// Vals mutated per outer row, and the plan built on the first row is
	// reused with only its pushed bounds refreshed (plan.rebind).
	//
	// "Fixed per source column" holds for stored columns but not for a
	// virtual-table source (a CTE or derived table whose column is an
	// untyped expression), whose values can change Go type from row to
	// row. tmplTypes records the kind each bound value had when the plan
	// was built (pushKind: Go type, and uuid-sized or not); a row
	// bringing a different one drops the cached plan and plans afresh,
	// as corrsub's bind does — rebinding a bound the plan encoded for
	// another type failed with "value does not fit column type"
	// (deep-look D-21).
	tmplPreds []*Pred
	tmplPlan  *plan
	tmplTypes []pushKind

	// hashEq, when non-empty, switches this step from the nested loop
	// to a hash join: the inner table (filtered by the static
	// conjuncts) is scanned once into a hash table keyed by these
	// equality columns, and each outer row probes instead of scanning.
	// Chosen only when no index could serve the equalities — the case
	// where the nested loop degrades to a full inner scan per outer
	// row. The templates it replaces are still re-verified through the
	// full ON/WHERE evaluation, so the bucket only has to be a
	// superset of the true matches.
	hashEq []hashEqKey
}

// hashEqKey is one hash-join key column: the inner table's own
// ordinal (build side) and the outer combined-row ordinal (probe
// side) of an equality conjunct.
type hashEqKey struct{ innerOrd, srcOrd int }

// predTmpl is "this table's column op the value at srcOrd of the
// outer row". pr is the conjunct it was made from (EXPLAIN needs the
// identity; execution does not).
type predTmpl struct {
	item   SelectItem
	op     PredOp
	srcOrd int
	pr     *Pred
}

// prepareFrom builds the scope, binds every ON (against the tables
// joined so far) and the WHERE (against everything), and assigns each
// step its pushable conjuncts. ON conjuncts always narrow their
// table's scan; WHERE conjuncts narrow a table's scan only when the
// table is not NULL-extended (the right side of a LEFT JOIN), where
// they must wait for the post-join filter.
func prepareFrom(lk tableLookup, items []FromItem, where BoolExpr) (*fromPlan, error) {
	sc, err := buildScope(lk, items)
	if err != nil {
		return nil, err
	}
	if items, err = foldUsing(sc, items); err != nil {
		return nil, err
	}
	fp := newFromPlan(len(items))
	fp.sc, fp.where = sc, where
	for k, it := range items {
		if it.On != nil {
			if err := fp.b.bind(it.On, sc.onScope(items, k)); err != nil {
				return nil, sc.outsideJoin(err)
			}
		}
	}
	fp.nest = newJoinNest(sc, items)
	if err := fp.b.bind(where, sc); err != nil {
		return nil, err
	}

	// The conjunct lists are built in stack buffers (appendConjuncts)
	// and only read here: a step keeps the Preds, never the list. A step
	// with no ON conjuncts reads the WHERE's list as is, where it used to
	// copy it (NP-47).
	var wbuf, abuf [8]*Pred
	var obuf [4]int
	whereConj := appendConjuncts(wbuf[:0], where)
	for k, it := range items {
		st := sc.tables[k]
		step := joinStep{it: it, st: st}
		if !it.grouped() {
			// To the run, and to EXPLAIN, a plain chain. The scopes of the
			// conditions inside still come from items, which keep the span.
			step.it.Span = 0
		}
		avail := appendConjuncts(abuf[:0], it.On)
		ons := append(obuf[:0], k) // the items whose ON narrows this step
		// The conditions of the parentheses around this item narrow its
		// scan too, from the inside out, until a LEFT JOIN has this item on
		// its right: a condition outside that one must see the rows it
		// NULL-extends. The WHERE is outside them all.
		outer := k
		for items[outer].Join != JoinLeft && outer > 0 {
			if outer, _ = joinWindow(items, outer); outer > 0 {
				avail = appendConjuncts(avail, items[outer].On)
				ons = append(ons, outer)
			}
		}
		pushWhere := items[outer].Join != JoinLeft
		if pushWhere {
			if len(avail) == 0 {
				avail = whereConj
			} else {
				avail = append(avail, whereConj...)
			}
		}
		end := st.off + len(st.desc.Columns)
		// IN-list conjuncts whose column is this table's. The column is
		// resolved in the scope its condition sees (for the WHERE, as far
		// as this step), so an unqualified name that belongs to another
		// table never probes this one.
		var see *scope
		addProbe := func(part BoolExpr) {
			if col, ok := isInShape(part); ok {
				if ord, err := see.resolve(col); err == nil && ord >= st.off && ord < end {
					step.probes = append(step.probes, part)
				}
			}
		}
		for _, g := range ons {
			if items[g].On != nil {
				see = sc.onScope(items, g)
				eachPart(items[g].On, addProbe)
			}
		}
		if pushWhere && where != nil {
			if see = sc; k < len(items)-1 {
				see = sc.prefix(k + 1)
			}
			eachPart(where, addProbe)
		}
		for _, pr := range avail {
			bd := fp.b.get(pr)
			lIn := bd.l >= st.off && bd.l < end
			rIn := bd.r >= st.off && bd.r < end
			switch {
			case lIn && (bd.r < 0 || rIn):
				step.static = append(step.static, pr)
			case lIn && bd.r >= 0 && bd.r < st.off:
				step.tmpls = append(step.tmpls, predTmpl{item: pr.Item, op: pr.Op, srcOrd: bd.r, pr: pr})
			case rIn && bd.l < st.off:
				step.tmpls = append(step.tmpls, predTmpl{item: *pr.RItem, op: flip(pr.Op), srcOrd: bd.l, pr: pr})
			}
		}
		// A lateral function's rows differ per outer row, so they can
		// never be built into a hash table once (N-083).
		if k > 0 && hashJoins && !(st.fn != nil && st.fn.lateral) {
			step.hashEq = chooseHashJoin(sc, &step)
			step.hashInts = intHashKeys(sc, &step)
		}
		fp.steps = append(fp.steps, step)
	}
	return fp, nil
}

// fromPlanOfOne is a one-table fromPlan and its step in one allocation.
type fromPlanOfOne struct {
	fp fromPlan
	s  [1]joinStep
}

// newFromPlan returns an empty fromPlan with room for n steps: for one
// table, in the plan's own allocation (fromPlanOfOne), and otherwise
// sized once (NP-47). Steps are only ever appended by prepareFrom, up to
// n, so the slot never reallocates and &fp.steps[k] stays valid.
func newFromPlan(n int) *fromPlan {
	if n == 1 {
		one := &fromPlanOfOne{}
		one.fp.steps = one.s[:0]
		return &one.fp
	}
	return &fromPlan{steps: make([]joinStep, 0, n)}
}

// chooseHashJoin decides whether a join step should build and probe a
// hash table instead of re-scanning per outer row. The conditions:
// the step has equality templates whose two sides hash compatibly,
// and no index or primary key could serve any of them (when one
// could, the nested loop's per-row point get or bounded scan is the
// better plan — it reads only the matching region and builds
// nothing). Virtual tables (CTEs, derived tables, views, catalog
// tables) have no indexes at all, so any equality qualifies them.
//
// Two refinements (NP-44):
//
//   - An index "could serve" an equality only if the outer value can be
//     pushed into it: a numeric outer column against an indexed int
//     column brings Decimals, which litFits refuses for an int key, so
//     the nested loop scanned the whole inner table per outer row while
//     an index it could never use kept the hash join away. srcCanPush
//     asks the static version of litFits's question.
//   - An equality whose sides do not hash compatibly no longer gives up
//     on the other keys: it is left out of the key, and the step's ON or
//     the WHERE, which hold every template, still decide it per bucket
//     row. Only when no key is left does the step stay a nested loop.
func chooseHashJoin(sc *scope, step *joinStep) []hashEqKey {
	var keys []hashEqKey
	for _, tp := range step.tmpls {
		if tp.op != OpEQ {
			continue
		}
		innerOrd := step.st.desc.ColIndex(tp.item.Col.Name)
		if innerOrd < 0 {
			return nil // resolution failed; leave it to the nested loop's error
		}
		innerT, srcT := step.st.desc.Columns[innerOrd].Type, sc.column(tp.srcOrd).Type
		if step.st.rows == nil && indexServes(step.st.desc, innerOrd) && srcCanPush(innerT, srcT) {
			return nil
		}
		if !hashCompatible(innerT, srcT) {
			// Sides that only compare through dynamic coercion cannot
			// share a hash key; ON/WHERE keep exact semantics for this
			// one, over whatever the other keys select.
			continue
		}
		keys = append(keys, hashEqKey{innerOrd: innerOrd, srcOrd: tp.srcOrd})
	}
	return keys
}

// srcCanPush reports whether values of an outer column of type src can
// be pushed into a key bound on an inner column of type inner: litFits
// asked of the Go type src's values have at run time. It answers true
// whenever it cannot rule pushing out — an untyped or unknown source
// (a virtual table's expression column), a bytea source against a uuid
// key (16-byte values push, others do not) — so the hash join is only
// chosen over an index the nested loop provably cannot use.
func srcCanPush(inner, src bytdb.ColType) bool {
	var v any
	switch src {
	case bytdb.TInt, bytdb.TDate, bytdb.TTimestamp, bytdb.TTimestampNTZ, bytdb.TMoney:
		v = int64(0)
	case bytdb.TFloat:
		v = float64(0)
	case bytdb.TNumeric:
		v = bytdb.Decimal{}
	case bytdb.TString, bytdb.TBit, bytdb.TVarBit:
		v = ""
	case bytdb.TBool:
		v = false
	case bytdb.TUUID:
		v = make([]byte, 16)
	case bytdb.TBytes:
		if inner == bytdb.TUUID {
			return true
		}
		v = []byte{}
	case bytdb.TCIText:
		v = bytdb.CIText("")
	case bytdb.TInterval:
		v = bytdb.Interval{}
	default:
		return true
	}
	return litFits(v, inner)
}

// isHashKey reports whether template tp is one of the step's hash-join
// key equalities. Not every equality template is one since NP-44: one
// whose sides do not hash compatibly is left to ON/WHERE (chooseHashJoin).
func (step *joinStep) isHashKey(tp predTmpl) bool {
	if tp.op != OpEQ {
		return false
	}
	inner := step.st.desc.ColIndex(tp.item.Col.Name)
	for _, k := range step.hashEq {
		if k.innerOrd == inner && k.srcOrd == tp.srcOrd {
			return true
		}
	}
	return false
}

// indexServes reports whether an equality on the column could push
// into the primary key or an index (it is some access path's first
// key column).
func indexServes(d *bytdb.TableDesc, ord int) bool {
	if len(d.PKCols) > 0 && d.PKCols[0] == ord {
		return true
	}
	for i := range d.Indexes {
		if len(d.Indexes[i].Cols) > 0 && d.Indexes[i].Cols[0] == ord {
			return true
		}
	}
	return false
}

// hashCompatible reports whether equal values of the two column types
// always encode to the same hash key. Identical types do; ints, floats
// and numerics do via the float line in appendJoinKey, and so does an
// int against a date or timestamp (compared as the day or microsecond
// count, which the typed bind pass accepts). A date against a timestamp
// does not: their int64s count different units, so they must never
// share a bucket (deep-look D-26) — the bind pass casts one side, which
// takes such a join off the hash path anyway. Everything else — notably
// text against a non-text — compares through coercion the key cannot
// reproduce.
//
// Numeric joined NP-44. Two equal numbers land in one bucket because
// each goes to the float line by correct rounding: an int64 by Go's
// conversion, a numeric by Decimal.Float64 (an exact quotient or
// strconv's parse), a float as itself, with -0 and every NaN
// canonicalized by tuple.AppendFloat. Equal exact values round to the
// same float64. Postgres compares numeric with float8 as float8, which
// that rounding is, and numeric with an integer exactly; rounding can
// only merge distinct values into one bucket, and ON/WHERE compare every
// bucket row exactly.
func hashCompatible(a, b bytdb.ColType) bool {
	if a == b {
		return true
	}
	num := func(t bytdb.ColType) bool { return t == bytdb.TInt || t == bytdb.TFloat || t == bytdb.TNumeric }
	if num(a) && num(b) {
		return true
	}
	if bytdb.IsTimestamp(a) && bytdb.IsTimestamp(b) {
		return true // timestamp = timestamptz: the same microseconds (N-124)
	}
	return (a == bytdb.TInt && temporalType(b)) || (b == bytdb.TInt && temporalType(a))
}

// hashJoinKey encodes one side's key values; ok is false when any
// value is NULL (a NULL never equals anything, so it never joins) or
// unencodable. Integers normalize to float64 so cross-numeric
// equality (1 = 1.0) lands in the same bucket; the loss above 2^53
// only ever merges buckets, and every bucket row is re-verified by
// the full ON/WHERE evaluation. Numerics fold onto the same float line
// (see appendJoinKey).
//
// The join itself builds keys with appendJoinKeys in a table's scratch
// buffer (joinTable); this is the same key as a string, which the
// cross-type tests (TestNP22CrossTypeNumericKeys) compare directly.
func hashJoinKey(vals []any, ord func(hashEqKey) int, keys []hashEqKey) (string, bool) {
	var kb []byte
	for _, k := range keys {
		var ok bool
		if kb, ok = appendJoinKey(kb, vals[ord(k)]); !ok {
			return "", false
		}
	}
	return string(kb), true
}

// appendJoinKeys appends the hash-join key of one row to dst: the
// inner (build) side's columns when inner, else the outer (probe)
// side's. ok is false when the row cannot join (a NULL or unencodable
// key value). hashJoinKey's bytes, without the per-row key slice, boxed
// float64s, encode buffer and string the old builder cost (NP-42).
func appendJoinKeys(dst []byte, vals []any, keys []hashEqKey, inner bool) (_ []byte, ok bool) {
	for _, k := range keys {
		ord := k.srcOrd
		if inner {
			ord = k.innerOrd
		}
		if dst, ok = appendJoinKey(dst, vals[ord]); !ok {
			return dst, false
		}
	}
	return dst, true
}

// joinTable is one hash-join step's build side: the inner rows that can
// join, grouped by key (NP-42).
//
//	idx:     key bytes ──► i        (one string per distinct key)
//	ints:    int64     ──► i        (int-key mode, see below)
//	buckets: [i] ──► rows with that key, in build-scan order
//
// The maps hold bucket indexes rather than the buckets themselves so
// that a row for a key already present is filed with a lookup and an
// append, no map assignment. Assigning m[string(kb)] converts kb to a
// string, which allocates, on every call; looking up m[string(kb)] does
// not (the compiler reads the bytes in place). A map of buckets paid
// that conversion once per build row, the map of indexes pays it once
// per distinct key, the one time the key must be kept. Keys are built
// in the table's own scratch buffer (kb), so neither side allocates per
// row for its key.
//
// Int-key mode: a join on one column whose two sides are both stored as
// int64 (int, date, timestamp, money; see intHashKeys) — the integer
// foreign-key join, the catalog's oid joins — keys its buckets by the
// int64 itself, with no encoding and an integer map. On the float line
// two int64s share a key only when they round to one float64 (above
// 2^53), and ON re-verifies such pairs as integers, which tells them
// apart; so keying by the exact int64 yields the same matches. The mode
// is a plan-time choice from static types, so it is guarded at run
// time: a value of any other type on either side (a virtual table's
// column slipping to a float) moves the table to the float line first
// (toGeneric), and the join goes on exactly as the generic table would.
type joinTable struct {
	keys    []hashEqKey
	kb      []byte
	idx     map[string]int // generic mode: appendJoinKeys bytes → bucket
	ints    map[int64]int  // int-key mode: the key column's int64 → bucket; nil once generic
	buckets [][][]any
}

func newJoinTable(keys []hashEqKey, ints bool) *joinTable {
	if ints && len(keys) == 1 && specializeJoins {
		return &joinTable{keys: keys, ints: map[int64]int{}}
	}
	return &joinTable{keys: keys, idx: map[string]int{}}
}

// specializeJoins switches the int-key mode on. Tests turn it off to
// check that the generic table joins exactly as it does.
var specializeJoins = true

// hashJoins switches hash joins on. Tests turn it off to check a hash
// join's answer against the nested loop's (NP-44).
var hashJoins = true

// flipJoins lets a two-table hash join build its left table (flipShape).
// Tests turn it off to check a flipped join against the written order.
var flipJoins = true

// add files one build row under its key; a row that cannot join (a NULL
// key value) is dropped. A lent row (the build scan's reused slice) is
// copied as it goes in, and only then.
func (t *joinTable) add(row []any, lent bool) {
	if t.ints != nil {
		switch v := row[t.keys[0].innerOrd].(type) {
		case nil:
			return // NULL never joins
		case int64:
			if lent {
				row = slices.Clone(row)
			}
			if i, ok := t.ints[v]; ok {
				t.buckets[i] = append(t.buckets[i], row)
				return
			}
			t.ints[v] = len(t.buckets)
			t.buckets = append(t.buckets, [][]any{row})
			return
		}
		t.toGeneric()
	}
	var ok bool
	if t.kb, ok = appendJoinKeys(t.kb[:0], row, t.keys, true); !ok {
		return
	}
	if lent {
		row = slices.Clone(row)
	}
	if i, ok := t.idx[string(t.kb)]; ok {
		t.buckets[i] = append(t.buckets[i], row)
		return
	}
	t.idx[string(t.kb)] = len(t.buckets)
	t.buckets = append(t.buckets, [][]any{row})
}

// rows returns the bucket an outer (probe) row's key selects: nil when
// no build row has that key, or the row cannot join.
func (t *joinTable) rows(row []any) [][]any {
	if t.ints != nil {
		switch v := row[t.keys[0].srcOrd].(type) {
		case nil:
			return nil
		case int64:
			if i, ok := t.ints[v]; ok {
				return t.buckets[i]
			}
			return nil
		}
		t.toGeneric()
	}
	var ok bool
	if t.kb, ok = appendJoinKeys(t.kb[:0], row, t.keys, false); !ok {
		return nil
	}
	if i, ok := t.idx[string(t.kb)]; ok {
		return t.buckets[i]
	}
	return nil
}

// toGeneric re-keys an int-key table onto the float line, as if it had
// been built there. Buckets are walked in creation order (first
// occurrence in the build scan), and two ints that round to one float64
// merge, the later bucket's rows appended to the earlier's — the only
// way the result can differ from a generic build is the order of rows
// within such a merged bucket (generic keeps them interleaved in scan
// order), which no ORDER BY-less join promises anyway.
func (t *joinTable) toGeneric() {
	keyOf := make([]int64, len(t.buckets))
	for n, i := range t.ints {
		keyOf[i] = n
	}
	t.idx = make(map[string]int, len(t.buckets))
	for i, n := range keyOf {
		t.kb = appendJoinInt(t.kb[:0], n)
		if j, ok := t.idx[string(t.kb)]; ok {
			t.buckets[j] = append(t.buckets[j], t.buckets[i]...)
			t.buckets[i] = nil
			continue
		}
		t.idx[string(t.kb)] = i
	}
	t.ints = nil
}

// intHashKeys reports whether a hash-join step can key its table by
// int64 (joinTable's int-key mode): one key column, both of whose sides
// are statically of a type stored as an int64.
func intHashKeys(sc *scope, step *joinStep) bool {
	if len(step.hashEq) != 1 {
		return false
	}
	k := step.hashEq[0]
	return int64Type(step.st.desc.Columns[k.innerOrd].Type) && int64Type(sc.column(k.srcOrd).Type)
}

// int64Type reports whether a column type's runtime value is an int64.
func int64Type(t bytdb.ColType) bool {
	switch t {
	case bytdb.TInt, bytdb.TDate, bytdb.TTimestamp, bytdb.TTimestampNTZ, bytdb.TMoney:
		return true
	}
	return false
}

// runJoin nested-loops the FROM clause within tx's snapshot, yielding
// each combined row on which every ON and the WHERE are definitely
// true. env is the evaluation environment for expression conditions
// (its row is set per combined row). yield returning false stops the
// whole join. Each yielded row is the consumer's to keep.
func runJoin(tx *bytdb.Txn, fp *fromPlan, env *exEnv, yield func([]any) bool) error {
	return runJoinWith(tx, fp, env, false, yield)
}

// runJoinLent is runJoin for a consumer that only reads each combined
// row while yield runs and keeps nothing of it but values read out of
// it: an aggregate feeding its accumulators, a subquery taking one
// column's value, a window copying the row it keeps (NP-39). Rows are
// then lent rather than handed over — a stored table's row may be the
// scan's reused slice, a virtual table's its shared materialized row —
// so none is copied for the consumer's sake. A consumer that keeps a
// row, a sub-slice of one, or appends to one must use runJoin.
//
//	runJoin:      decode ─► [scratch] ─► WHERE ─► clone ─► yield (kept)
//	runJoinLent:  decode ─► [scratch] ─► WHERE ─────────► yield (read, dropped)
func runJoinLent(tx *bytdb.Txn, fp *fromPlan, env *exEnv, yield func([]any) bool) error {
	return runJoinWith(tx, fp, env, true, yield)
}

// lendRows switches row lending on (NP-39): scans decode into reused
// scratch slices and runJoinLent yields rows uncopied. Tests turn it
// off to check a query's answer does not depend on it; off, no caller
// passes scanPlan a scratch slot, so every scan hands over fresh rows,
// and every row is handled as it was before lending.
var lendRows = true

// runJoinWith is runJoin and runJoinLent; lend says which.
//
// A SELECT whose first step's scan its index's entries cover runs in
// runJoinCovered instead (N-160): see there, and coveredFirst. The
// check comes before this run's joinRun exists, so that the covered
// run's escaping closure cannot reach it: j here stays on the stack.
// yield already leaks here (the go build -m output says so), so
// handing it to runJoinCovered costs no caller anything.
func runJoinWith(tx *bytdb.Txn, fp *fromPlan, env *exEnv, lend bool, yield func([]any) bool) error {
	if pl := fp.coveredFirst(); pl != nil {
		return runJoinCovered(tx, fp, env, lend, pl, yield)
	}
	j := &joinRun{tx: tx, fp: fp, env: env, yield: yield, lend: lend && lendRows}
	// Functions in FROM after the first step produce their rows now,
	// once for this run: the nested loop reads a later step once per
	// outer row, so its rows are held. Their arguments read only
	// constants and the enclosing query's row, which is fixed for the
	// run (a correlated subquery starts a new run per outer row). A
	// function in the first step is read exactly once, so rec streams
	// it instead and never holds the series: SELECT count(*) FROM
	// generate_series(1, 1e9) costs time, not memory. See srf.go.
	for k := range fp.steps {
		fn := fp.steps[k].st.fn
		if fn == nil || k == 0 || fn.lateral {
			continue // a lateral function runs per combined row, in rec (N-083)
		}
		rows, err := fn.rows(env)
		if err != nil {
			return err
		}
		if j.fnRows == nil {
			j.fnRows = make([][][]any, len(fp.steps))
		}
		j.fnRows[k] = rows
	}
	// A lone virtual table's rows reach the WHERE uncopied (see
	// stepNext), so the ones that pass are copied on their way out —
	// for a consumer that keeps them; see rec's lent.
	j.borrowed = len(fp.steps) == 1 && fp.steps[0].st.rows != nil
	if env != nil && env.d != nil {
		j.ctx = env.d.ctx // the statement's cancellation scope, polled by each step's scan
	}
	if fp.flipShape() {
		flip, err := buildLeft(tx, fp.steps[0].it.Table, fp.steps[1].it.Table)
		if err != nil {
			return err
		}
		if flip {
			j.runFlipped()
			return j.err
		}
	}
	j.rec(0, nil, false)
	return j.err
}

// runJoinAnyOrder is runJoinLent for a consumer whose result is the same
// whatever order the combined rows arrive in, and that reads them all:
// an aggregate whose every call is order-insensitive (aggQuery.anyOrder,
// AggFunc.orderFree). When the first step is a forward scan of a
// secondary index, that scan may then fetch a long range's rows in
// primary-key batches (scanPlanAnyOrder, N-153), up to twice as fast
// over a range holding most of a table, and its rows come in no
// particular order. Every later step runs as in runJoinLent, once per
// row of the first: its scans keep their order, and their ranges, one
// per outer row, are usually short. Any other first step (a function,
// a virtual table, a point get, a primary-key or reverse scan, a LEFT
// join, the flipped two-step shape) is runJoinLent's.
//
// The first step runs here (firstApart) rather than in rec, and the
// run's joinRun is on the heap. The any-order scan makes the closure it
// calls per row escape (see scanPlanAnyOrder), and with it everything
// the closure reaches: in rec that would be the run itself and rec's
// per-step state, which today stay on the stack. Escape analysis does
// not look at which branch runs, so the cost would land on every join
// step of every query, once per outer row; here it is one allocation
// per run.
func runJoinAnyOrder(tx *bytdb.Txn, fp *fromPlan, env *exEnv, yield func([]any) bool) error {
	pl, err := fp.anyOrderFirst()
	if err != nil {
		return err
	}
	if pl == nil {
		return runJoinLent(tx, fp, env, yield)
	}
	j := &joinRun{tx: tx, fp: fp, env: env, yield: yield, lend: lendRows}
	if err := j.prepare(); err != nil {
		return err
	}
	j.firstApart(pl, scanPlanAnyOrder)
	return j.err
}

// anyOrderFirst returns the first step's plan when runJoinAnyOrder runs
// it in any order, and nil when that FROM goes to runJoinLent instead:
// no steps, the flipped two-step shape, a first step that is a function,
// a virtual table, a hash build, LEFT, or has join templates, or a plan
// anyOrderPlan refuses. It is apart from runJoinAnyOrder so that EXPLAIN
// asks the same question (fromPlan.firstCovered, N-161); a run calls it
// once, and it allocates nothing the inline code did not.
//
// The plan is rec's: a step with no templates (the first never has any:
// nothing before it binds them) is planned once from its static
// conjuncts and kept in the step, so runJoinLent's fallback plans
// nothing again. A planning error is returned, as rec would report it.
func (fp *fromPlan) anyOrderFirst() (*plan, error) {
	if len(fp.steps) == 0 || fp.flipShape() {
		return nil, nil
	}
	first := &fp.steps[0]
	if first.st.fn != nil || first.st.rows != nil || len(first.hashEq) > 0 || len(first.tmpls) > 0 ||
		first.it.Join == JoinLeft {
		return nil, nil
	}
	pl := first.plan
	if pl == nil {
		var err error
		if pl, err = first.rowPlan(nil); err != nil {
			return nil, err
		}
	}
	if !anyOrderPlan(pl) {
		return nil, nil
	}
	return pl, nil
}

// firstCovered reports whether a run of fp reads its first step's rows
// from index entries alone, fetching none: what EXPLAIN labels "Index
// Only Scan" (N-161). anyOrder says how the consumer takes the rows: an
// aggregate whose calls are all order-free (aggQuery.anyOrder) runs the
// FROM through runJoinAnyOrder, everything else through runJoinWith.
//
// It asks the executors' own questions, in their order, so the label
// cannot drift from the run:
//
//	anyOrder && anyOrderFirst != nil -> the engine's any-order scan, which
//	                                    covers whenever planCovers does
//	                                    (bytdb.Txn.ScanAnyOrder re-checks
//	                                    the same way, per scan)
//	otherwise                        -> runJoinWith: coveredFirst
//
// The any-order arm has no uniqueLookup exception: the engine decides
// it, and an aggregate's one-row lookup is answered from the entry too.
// fp must be set up as the executor sets it: its column analysis
// (readColumnsOf) for a SELECT, and an order-eliminating plan in its
// first step (orderedScan); without the analysis nothing is covered,
// as for UPDATE and DELETE. A planning error reads as not covered:
// EXPLAIN meets it again where it renders the scan.
func (fp *fromPlan) firstCovered(anyOrder bool) bool {
	if anyOrder {
		pl, err := fp.anyOrderFirst()
		if err != nil {
			return false
		}
		if pl != nil {
			return planCovers(pl)
		}
	}
	return fp.coveredFirst() != nil
}

// runJoinCovered is runJoinWith for a FROM whose first step a SELECT's
// index answers alone (coveredFirst, N-160): select k from t where k
// between 10 and 20, over an index on k. That step's scan decodes each
// row from its index entry and fetches none (scanPlanCovered), in the
// plan's order, so a sort the plan skipped, a LIMIT, or a later step
// sees what it would have; every later step runs as in runJoinWith,
// once per row of the first. A SELECT of a thousand-row range ran 2.7x
// faster (BenchmarkDLIndexOnlySelectRange, 390 -> 147 us), read
// backward 2.2x; one of a single row pays about 5%, the allocations
// below (see uniqueLookup).
//
// It is runJoinAnyOrder's sibling, built the same way and for the same
// reason: the covered scan calls a closure that escapes, so the first
// step runs here (firstApart), not in rec, and the run's joinRun is on
// the heap, one allocation per run; inside rec every query would pay
// it, once per outer row of each nested-loop join.
func runJoinCovered(tx *bytdb.Txn, fp *fromPlan, env *exEnv, lend bool, pl *plan, yield func([]any) bool) error {
	j := &joinRun{tx: tx, fp: fp, env: env, yield: yield, lend: lend && lendRows}
	if err := j.prepare(); err != nil {
		return err
	}
	j.firstApart(pl, scanPlanCovered)
	return j.err
}

// coveredFirst returns the first step's plan when runJoinCovered may run
// this FROM: nil when it may not.
//
// It may when the FROM is a SELECT's (readColumnsOf set its column
// analysis: the statement declared every column it reads), neither FOR
// UPDATE/SHARE nor run for one (a derived table or view of one:
// DB.lockRows), and its first step is a stored table's scan that rec
// would run as is, in a shape runJoinWith does not hand elsewhere: not a
// function or virtual table, no hash build or join templates (the first
// step has none anyway), not LEFT, not the flipped two-step shape; and
// that scan reads only columns its index's entries hold (coveredPlan).
//
// FOR UPDATE is out because its promise is the rows': a concurrent
// write to any of them must conflict with the block (sql.go upgrades its
// reads), and a covered scan claims the index range alone, as is right
// for a plain read (see bytdb.Txn.ScanCovered). Writes (UPDATE ... FROM
// is runJoin's too) and the reduced subquery runners set no analysis,
// so they never get here. A scalar subquery's lone aggregate does
// (runScalarSub), when its order matters (runJoinAnyOrder has the rest).
//
// The plan is rec's: the step's ordered plan, else rowPlan's, which
// keeps what it plans for the next call. A statement whose scan is not
// covered pays one rowPlan call more (a rebind of a few bounds, the
// planning itself is done once either way). Its error is left for rec
// to meet and report in its usual turn.
func (fp *fromPlan) coveredFirst() *plan {
	if !coverSelects || fp.use.sel == nil || fp.use.sel.ForUpdate || (fp.use.d != nil && fp.use.d.lockRows) || len(fp.steps) == 0 {
		return nil
	}
	first := &fp.steps[0]
	if first.st.fn != nil || first.st.rows != nil || first.st.desc == nil || len(first.st.desc.Indexes) == 0 ||
		len(first.hashEq) > 0 || len(first.tmpls) > 0 || first.it.Join == JoinLeft || fp.flipShape() {
		return nil
	}
	pl := first.plan
	if pl == nil {
		var err error
		if pl, err = first.rowPlan(nil); err != nil {
			return nil
		}
	}
	if !coveredPlan(pl) {
		return nil
	}
	return pl
}

// coverSelects switches runJoinCovered on. Tests turn it off to check a
// covered SELECT answers as its row-fetching twin does.
var coverSelects = true

// firstApart runs the first step of a join whose first scan is kept
// apart from rec (runJoinAnyOrder, runJoinCovered): its plan's scan,
// through scan (scanPlanAnyOrder or scanPlanCovered), each row offered
// to stepNext, which runs the later steps for it, as rec's scan branch
// does for step 0. scan is a top-level function, so passing it costs
// no allocation.
func (j *joinRun) firstApart(pl *plan, scan func(context.Context, *bytdb.Txn, string, *plan, *exEnv, *[]any, func(bytdb.Row) bool) error) {
	step := &j.fp.steps[0]
	// rec's slot choice for step 0's scan (see there): the step's
	// scratch slice, unless lending is off, or the consumer keeps every
	// row exactly as the scan yields it (a lone step with no condition
	// left to drop one), where a lent row would only be copied back out.
	// An any-order run always lends (runJoinAnyOrder), so it always
	// takes the slot.
	keepsAll := !j.lend && len(j.fp.steps) == 1 && j.fp.where == nil && step.it.On == nil && pl.filter == nil
	var slot *[]any
	if lendRows && !keepsAll {
		slot = j.scratchFor(0)
	}
	lent := slot != nil
	// matched only matters to a LEFT step's NULL extension, which both
	// callers leave to rec.
	var matched bool
	err := scan(j.ctx, j.tx, step.it.Table, pl, nil, slot, func(r bytdb.Row) bool {
		return j.stepNext(0, nil, r.Vals, lent, &matched)
	})
	if err != nil && j.err == nil {
		j.err = err
	}
}

// prepare readies runJoinAnyOrder's run before its first step: the rows
// of the later steps' functions, whether the lone step's rows are
// borrowed, and the statement's cancellation scope. It is runJoinWith's
// setup, which keeps its own copy inline: called from there, it cost a
// point select 1.2% (BenchmarkDLPointSelect, n=10, against a copy with
// the lines inline, which ran even with the code before it). A change to
// either copy belongs in both.
func (j *joinRun) prepare() error {
	fp, env := j.fp, j.env
	// Functions in FROM after the first step produce their rows now,
	// once for this run: the nested loop reads a later step once per
	// outer row, so its rows are held. Their arguments read only
	// constants and the enclosing query's row, which is fixed for the
	// run (a correlated subquery starts a new run per outer row). A
	// function in the first step is read exactly once, so rec streams
	// it instead and never holds the series: SELECT count(*) FROM
	// generate_series(1, 1e9) costs time, not memory. See srf.go.
	for k := range fp.steps {
		fn := fp.steps[k].st.fn
		if fn == nil || k == 0 || fn.lateral {
			continue // a lateral function runs per combined row, in rec (N-083)
		}
		rows, err := fn.rows(env)
		if err != nil {
			return err
		}
		if j.fnRows == nil {
			j.fnRows = make([][][]any, len(fp.steps))
		}
		j.fnRows[k] = rows
	}
	// A lone virtual table's rows reach the WHERE uncopied (see
	// stepNext), so the ones that pass are copied on their way out —
	// for a consumer that keeps them; see rec's lent.
	j.borrowed = len(fp.steps) == 1 && fp.steps[0].st.rows != nil
	if env != nil && env.d != nil {
		j.ctx = env.d.ctx // the statement's cancellation scope, polled by each step's scan
	}
	return nil
}

type joinRun struct {
	tx    *bytdb.Txn
	fp    *fromPlan
	env   *exEnv
	ctx   context.Context
	yield func([]any) bool
	stop  bool
	err   error

	// polls counts candidate combinations for pollCancel. A scan step
	// polls in its own scan, but a virtual table (CTE, derived table,
	// view) or a hash bucket feeds candidates from memory with no scan
	// underneath, so WITH a, b ... CROSS JOIN, or one skewed bucket,
	// could run for minutes past statement_timeout (NP-19). Every
	// candidate passes through stepNext, which polls.
	polls int

	// borrowed marks a plan whose combined row, at the WHERE, is a
	// virtual table's own materialized row rather than a fresh slice:
	// a single-step FROM over a system table, CTE, derived table or
	// view. Those rows are shared (a memoized catalog table's rows are
	// shared by every session; see catmemo.go), so rec copies a row
	// before yielding it to a consumer that may keep or change it.
	// That copy now follows the row's own lent flag (rec), which
	// covers these rows and lent scan rows alike; borrowed still tells
	// virtualRows that the lone step's rows go to the WHERE unfiltered.
	borrowed bool

	// lend marks a consumer that only reads each yielded row while its
	// yield runs (runJoinLent): rec then yields lent rows as they are,
	// rather than copying them for a consumer that might keep them.
	lend bool

	// combos holds, per step, the slice that step's combined rows are
	// built in (comboFor, N-123): the earlier steps' row followed by
	// this step's, lent like a scan row.
	combos [][]any

	// scratch holds, per step, the row slice that step's scans decode
	// into (scanPlan's scratch, NP-39), so a nested loop's inner step
	// reuses one slice across every outer row's scan. It is per run,
	// like hashes and vrows: a run's steps scan one at a time and each
	// step's scans one after another, while a fromPlan can outlive the
	// run (a correlated subquery's prepared FROM is re-run per outer
	// row), so its steps are no place for state a scan writes. nil
	// until a step first scans.
	scratch [][]any

	// hashes are the hash-join steps' build tables (see joinTable),
	// built lazily the first time each step runs.
	hashes []*joinTable

	// vrows are the virtual-table steps' rows that pass the step's
	// static conjuncts, filtered lazily the first time each step runs
	// (see virtualRows). nil until then.
	vrows [][][]any

	// fnRows are the FROM-function steps' rows for this run, indexed by
	// step; nil when the FROM has no function (see runJoin).
	fnRows [][][]any

	// hit[k] says a row of the parenthesised join starting at step k has
	// matched the current row of the steps before it (joinNest). One flag
	// per join is enough: the nested loop never enters step k again from
	// inside it. nil without parenthesised joins.
	hit []bool
}

// evalOn evaluates step k's ON over a combined row, in the scope the
// condition sees (joinNest.on).
func (j *joinRun) evalOn(k int, vals []any) (tri, error) {
	on := j.fp.steps[k].it.On
	if n := j.fp.nest; n != nil && n.on != nil && n.on[k] != nil && j.env != nil {
		prev := j.env.sc
		j.env.sc = n.on[k]
		t, err := evalPreds(on, &j.fp.b, j.env, vals)
		j.env.sc = prev
		return t, err
	}
	return evalPreds(on, &j.fp.b, j.env, vals)
}

// proceed hands the combined row of steps 0..k-1 to step k, first
// closing the parenthesised joins that end there: each one's ON must
// hold, and then it has matched. below leaves out the joins starting at
// that step or later, for a row that already is one's NULL extension;
// the ones around it still judge the row.
func (j *joinRun) proceed(k, below int, vals []any, lent bool) {
	if n := j.fp.nest; n != nil && n.ends != nil {
		for _, g := range n.ends[k] {
			if g >= below {
				continue
			}
			if j.fp.steps[g].it.On != nil {
				t, err := j.evalOn(g, vals)
				if err != nil {
					j.err = err
					return
				}
				if t != triTrue {
					return
				}
			}
			j.hit[g] = true
		}
	}
	j.rec(k, vals, lent)
}

// enter readies step k for the current row of the steps before it: a
// parenthesised join starting there has matched nothing yet.
func (j *joinRun) enter(k int) {
	if j.fp.steps[k].it.Span > 1 {
		if j.hit == nil {
			j.hit = make([]bool, len(j.fp.steps))
		}
		j.hit[k] = false
	}
}

// extend ends step k's scan for one row of the steps before it: a LEFT
// JOIN that matched nothing goes on with NULLs for its right side, which
// is step k's table or the whole parenthesised join. matched is the
// step's own account; for parentheses, whose match is only known at
// their end, hit is.
func (j *joinRun) extend(k int, partial []any, matched bool) {
	step := &j.fp.steps[k]
	if step.it.Join != JoinLeft {
		return
	}
	hi := k + 1
	if step.it.Span > 1 {
		hi, matched = k+step.it.span(), j.hit[k]
	}
	if matched {
		return
	}
	last := &j.fp.steps[hi-1].st
	vals := make([]any, last.off+len(last.desc.Columns))
	copy(vals, partial)
	j.proceed(hi, k, vals, false)
}

// stepRows is virtual-table step k's materialized rows: a FROM
// function's for this run, or the scope table's own.
func (j *joinRun) stepRows(k int) [][]any {
	if j.fnRows != nil && j.fnRows[k] != nil {
		return j.fnRows[k]
	}
	return j.fp.steps[k].st.rows
}

// scratchFor is step k's scan scratch slot (see joinRun.scratch).
func (j *joinRun) scratchFor(k int) *[]any {
	j.slots()
	return &j.scratch[k]
}

// comboFor is step k's reused combined-row slice (stepNext, N-123), per
// run for the reason scratch is.
func (j *joinRun) comboFor(k int) *[]any {
	j.slots()
	return &j.combos[k]
}

// slots makes scratch and combos together, as the two halves of one
// array: a run that scans with a lent slot and also combines rows (any
// join past its first step) then pays one allocation for both, which
// matters for a correlated subquery's join, run once per outer row.
func (j *joinRun) slots() {
	if j.scratch == nil {
		n := len(j.fp.steps)
		both := make([][]any, 2*n)
		j.scratch, j.combos = both[:n:n], both[n:]
	}
}

// rec extends partial, the combined row of steps 0..k-1, with step k's
// candidates, and at the last step applies the WHERE and yields.
//
// lent records whether partial is a slice the consumer may not keep: a
// stored table's row in its scan's reused scratch, a virtual table's
// shared materialized row, or (N-123) a combination in a step's reused
// combined-row slice. The flag is decided where the combined row is
// made and carried down with it:
//
//	step 0 row ─passthrough─► partial (lent) ─► step 1 ─copy into combos[1]─► partial (lent)
//
// Only a LEFT JOIN's NULL-extended row is fresh (not lent).
//
// At the leaf a lent row is copied before it reaches a consumer that
// keeps rows (runJoin), and yielded as is to one that only reads them
// (runJoinLent).
func (j *joinRun) rec(k int, partial []any, lent bool) {
	if k == len(j.fp.steps) {
		t, err := evalPreds(j.fp.where, &j.fp.b, j.env, partial)
		if err != nil {
			j.err = err
			return
		}
		if t == triTrue {
			row := partial
			if lent && !j.lend {
				row = slices.Clone(partial)
			}
			if !j.yield(row) {
				j.stop = true
			}
		}
		return
	}
	step := &j.fp.steps[k]
	j.enter(k)
	if len(step.hashEq) > 0 {
		j.hashStep(k, partial)
		return
	}

	// A NULL source value can never satisfy its conjunct, so the scan
	// is skipped outright (a LEFT JOIN still NULL-extends below).
	skip := false
	for _, tp := range step.tmpls {
		if partial[tp.srcOrd] == nil {
			skip = true
			break
		}
	}

	matched := false
	if !skip {
		// next offers one candidate row of this step; lent says whether
		// the row is shared or reused (a virtual table's, a scan's) rather
		// than fresh (a function's rows are made per call: see stream).
		next := func(rowVals []any, lent bool) bool {
			return j.stepNext(k, partial, rowVals, lent, &matched)
		}
		fresh := func(rowVals []any) bool { return next(rowVals, false) }
		if step.st.fn != nil && k == 0 {
			// A function in the first step, streamed (see runJoin). Its
			// rows skip the static-conjunct prefilter virtualRows applies,
			// which only saves work: the WHERE re-checks every conjunct.
			if err := step.st.fn.stream(j.env, fresh); err != nil && j.err == nil {
				j.err = err
			}
		} else if step.st.fn != nil && step.st.fn.lateral {
			// A lateral function (N-083): run again for every combined
			// row of the steps before it, its arguments reading that row.
			if err := step.st.fn.streamAt(j.env, j.fp.sc.prefix(k), partial, fresh); err != nil && j.err == nil {
				j.err = err
			}
		} else if step.st.rows != nil {
			// A virtual table: its materialized rows, narrowed by the
			// step's static conjuncts; ON and WHERE still filter fully.
			rows, ok := j.virtualRows(k)
			if !ok {
				return
			}
			for _, rv := range rows {
				if !next(rv, true) {
					break
				}
			}
		} else {
			pl := step.plan
			if pl == nil {
				var err error
				if pl, err = step.rowPlan(partial); err != nil {
					j.err = err
					return
				}
			}
			// The step's rows are lent (NP-39): decoded into the step's
			// scratch slice, which stepNext either copies into a fresh
			// combined row or passes through flagged lent, so a row the
			// WHERE rejects costs no slice and an inner step reuses one
			// across all of its scans. A point get decodes into the slot
			// too (Txn.GetWith, N-146) where its row is not kept as is:
			// past the first step, where stepNext copies it into the
			// combined row anyway, and for a consumer that only reads
			// rows (j.lend, such as a correlated scalar subquery on a
			// primary key, per outer row). The inner side of a primary-key
			// nested-loop join then reuses one slice for every probe. A
			// first-step get whose row a consumer keeps is not given the
			// slot: lent, it would only be copied at the yield, one
			// allocation plus a clear and a copy. A plan is a get for all
			// of its probes or for none (rebind keeps get), so the check
			// holds for an IN-list too.
			//
			// Nor is a scan whose every row goes, as is, to a consumer
			// that keeps rows: a step with nothing before it (its row
			// passes through) and nothing after it, no ON, and no WHERE
			// that could drop a row on the way. There every lent row
			// would be copied at the yield — the same allocation, plus a
			// clear and a copy per row (2-3% of a 100k-row wire scan) —
			// so the scan hands its rows over, as it did before lending.
			keepsAll := !j.lend && len(partial) == 0 && k == len(j.fp.steps)-1 &&
				j.fp.where == nil && step.it.On == nil && pl.filter == nil
			var slot *[]any
			if lendRows && !keepsAll && (pl.get == nil || k > 0 || j.lend) {
				slot = j.scratchFor(k)
			}
			lent := slot != nil
			// A point get past the first step runs once per outer row with
			// the plan rowPlan keeps, so its column mask, computed once per
			// step, pays for itself: the inner side of a primary-key
			// nested-loop join decodes only the columns the statement reads
			// (N-146; BenchmarkDLIndexNLJoin -12.6% allocations). A
			// first-step get reads one row per statement, where computing
			// the mask cost more than it saved (a point select ran 6%
			// slower with it), so it decodes the whole row as before.
			if pl.get != nil && k > 0 && pl.cols == nil {
				pl.cols = step.needCols()
			}
			// The pushed conjuncts are all plain Preds, so no
			// environment is needed for this scan's residual filter.
			err := scanPlan(j.ctx, j.tx, step.it.Table, pl, nil, slot, func(r bytdb.Row) bool {
				return next(r.Vals, lent)
			})
			if err != nil && j.err == nil {
				j.err = err
			}
		}
		if j.stop || j.err != nil {
			return
		}
	}
	j.extend(k, partial, matched)
}

// virtualRows returns the rows of virtual-table step k that pass the
// step's static conjuncts, filtering them on first use and reusing the
// result for the rest of the join. ok is false when a conjunct failed
// to evaluate; j.err then holds the error.
//
// A stored table's statics push into its scan (planScan), so its
// rejected rows are never decoded. A virtual table has no scan to push
// into, and its rows used to reach the step unfiltered: every
// candidate was combined with the outer row, and for a hash step put
// in the build table, before the WHERE threw it away. An introspection
// join such as
//
//	pg_attribute a JOIN pg_class c ON c.oid = a.attrelid
//	WHERE c.relname = 'users'
//
// built a combined row for every attribute in the schema to keep the
// handful that belong to one table. Filtering by the static
// c.relname = 'users' first leaves one pg_class row in the build
// table, so the probes for other tables' attributes miss without
// building anything (deep-look D-47).
//
// The filter is an early application of conjuncts the WHERE (or, for
// a LEFT JOIN step, the ON) applies anyway, so it changes how much
// work is done, never which rows come out. Statics are static: they
// reference only this step's columns and constants or bound
// parameters, never an outer row, so one pass per join run serves
// every outer row of a nested loop. The binds address combined-row
// ordinals, so each candidate is evaluated in a scratch row with its
// values at the step's offset; statics never read the slots before
// it, which stay nil.
//
//	scratch: [ nil ... nil | rv[0] rv[1] ... rv[n-1] ]
//	          0 ... off-1    off  ...         off+n-1
func (j *joinRun) virtualRows(k int) ([][]any, bool) {
	step := &j.fp.steps[k]
	if len(step.static) == 0 || j.borrowed {
		// A lone step's rows go straight to the WHERE, uncopied, and the
		// WHERE holds these same conjuncts: filtering first would only
		// evaluate them twice.
		return j.stepRows(k), true
	}
	if j.vrows == nil {
		j.vrows = make([][][]any, len(j.fp.steps))
	}
	if rows := j.vrows[k]; rows != nil {
		return rows, true
	}
	expr := combineStatic(step.static)
	rows := j.stepRows(k)
	scratch := make([]any, step.st.off+len(step.st.desc.Columns))
	// kept stays nil while every row so far has passed, and is
	// allocated at the first rejection with the passing prefix. A
	// conjunct most rows satisfy (pg_attribute's attnum > 0) then costs
	// no copy of the row list at all; a selective one (relname = 'x')
	// copies only what it keeps.
	var kept [][]any
	for i, rv := range rows {
		copy(scratch[step.st.off:], rv)
		t, err := evalPreds(expr, &j.fp.b, j.env, scratch)
		if err != nil {
			j.err = err
			return nil, false
		}
		switch pass := t == triTrue; {
		case pass && kept != nil:
			kept = append(kept, rv)
		case !pass && kept == nil:
			kept = append(make([][]any, 0, i+8), rows[:i]...)
		}
	}
	if kept == nil {
		// Every row passed. rows is non-nil (it marks the step
		// virtual), so the memo entry below still reads as filtered.
		kept = rows
	}
	j.vrows[k] = kept
	return kept, true
}

// rowPlan returns the step's inner-scan plan bound to the current
// outer row. The first call allocates the template Preds, assembles the
// pushdown expression, and plans; later calls mutate the template Vals
// in place and refresh the plan's pushed bounds. The residual filter
// and binds reference the same Pred nodes, so they see the new values
// with no rebuild.
func (step *joinStep) rowPlan(partial []any) (*plan, error) {
	if step.tmplPlan != nil {
		for i, tp := range step.tmpls {
			if pushKindOf(partial[tp.srcOrd]) != step.tmplTypes[i] {
				step.tmplPlan, step.tmplPreds = nil, nil
				break
			}
		}
	}
	if step.tmplPlan == nil && len(step.tmpls) == 0 {
		// No templates: the condition is the static conjuncts alone, read
		// in place rather than copied (NP-47). The plan is still kept
		// for the next outer row, which binds nothing new.
		var expr BoolExpr
		switch len(step.static) {
		case 0:
		case 1:
			expr = step.static[0]
		default:
			expr = &And{Exprs: step.static}
		}
		pl, err := planScan(step.st.desc, step.st.name, expr, step.probes...)
		if err != nil {
			return nil, err
		}
		if pl.get == nil { // a get's mask is decided where it runs (rec, N-146)
			pl.cols = step.needCols()
		}
		step.tmplPlan = pl
		return pl, nil
	}
	if step.tmplPlan == nil {
		exprs := make([]BoolExpr, 0, len(step.static)+len(step.tmpls))
		exprs = append(exprs, step.static...)
		step.tmplPreds = make([]*Pred, len(step.tmpls))
		step.tmplTypes = make([]pushKind, len(step.tmpls))
		for i, tp := range step.tmpls {
			pr := &Pred{Item: tp.item, Op: tp.op, Val: partial[tp.srcOrd]}
			step.tmplPreds[i] = pr
			step.tmplTypes[i] = pushKindOf(pr.Val)
			exprs = append(exprs, pr)
		}
		var expr BoolExpr
		switch {
		case len(exprs) == 1:
			expr = exprs[0]
		case len(exprs) > 1:
			expr = &And{Exprs: exprs}
		}
		pl, err := planScan(step.st.desc, step.st.name, expr, step.probes...)
		if err != nil {
			return nil, err
		}
		if pl.get == nil { // a get's mask is decided where it runs (rec, N-146)
			pl.cols = step.needCols()
		}
		step.tmplPlan = pl
		return pl, nil
	}
	for i, tp := range step.tmpls {
		step.tmplPreds[i].Val = partial[tp.srcOrd]
	}
	step.tmplPlan.rebind()
	return step.tmplPlan, nil
}

// stepNext extends the outer row with one candidate inner row,
// applies the step's ON, and recurses to the next step. Returns false
// to stop the current step's row source. rowLent says rowVals is not
// the run's to keep (a scan's reused slice, a virtual table's shared
// row); it carries over to the combined row when rowVals passes through
// as is, and is dropped when the combined row is a fresh copy.
func (j *joinRun) stepNext(k int, partial, rowVals []any, rowLent bool, matched *bool) bool {
	if err := pollCancel(j.ctx, &j.polls); err != nil {
		if j.err == nil {
			j.err = err
		}
		return false
	}
	step := &j.fp.steps[k]
	var vals []any
	lent := false
	if len(partial) == 0 && (step.st.rows == nil || k == 0) {
		// The first table's row IS the combined row, so it passes
		// through instead of being copied.
		//
		// A stored table's row used to be decoded freshly for this call,
		// with nothing else holding it: copying it was about 10% of a
		// one-table scan (deep-look D-44). Its scan now lends it — the
		// step's reused scratch slice (NP-39) — so it is read-only here
		// in the same way as a virtual table's row below, and rec copies
		// it at the yield for a consumer that keeps rows. The copy moved
		// from every decoded row to every row the WHERE keeps.
		//
		// A virtual table's row (k == 0 only) is a shared
		// materialization, so it may only be read. Nothing below
		// writes into the combined row: ON and WHERE only read it, and
		// a later step builds a fresh slice for its combination. The
		// one place a row escapes is the yield after the WHERE, and rec
		// copies it there when the plan has no later step (borrowed).
		// Copying only the rows the WHERE keeps matters for catalog
		// introspection. information_schema.columns filtered to one
		// table of 200 used to copy all ~1000 rows, 98% of the query's
		// allocation once the rows themselves were memoized (D-47).
		// The k == 0 bound keeps a virtual table behind a zero-width
		// first table (len(partial) is 0 there too) on the copying
		// path, since borrowed covers single-step plans only.
		vals, lent = rowVals, rowLent
	} else if !lendRows {
		// Lending off (a test switch): every combination fresh, as before.
		vals = make([]any, len(partial)+len(rowVals))
		copy(vals, partial)
		copy(vals[len(partial):], rowVals)
	} else {
		// A combination of an earlier row with this step's row goes in
		// this step's reused slice, lent like a scan row (N-123): rec
		// copies it at the yield for a consumer that keeps rows, and one
		// that only reads them (runJoinLent: aggregates, subqueries)
		// takes it as is. Before, every match was a fresh slice: 100k of
		// DLHashJoin's 227k allocations. A consumer that keeps rows now
		// pays for the rows the WHERE keeps, not for every match.
		//
		// Reuse is safe because nothing holds a combined row past the
		// call that made it: a later step copies it into its own
		// combination, rowPlan and the correlated subquery templates
		// copy values out of it, a LEFT JOIN's NULL extension copies it,
		// and a lateral function or subquery reads it only while it runs
		// (inside rec below). The slice is only overwritten by this
		// step's next match, after rec for this one has returned.
		n := len(partial) + len(rowVals)
		buf := j.comboFor(k)
		if cap(*buf) < n {
			*buf = make([]any, n)
		}
		vals = (*buf)[:n]
		copy(vals, partial)
		copy(vals[len(partial):], rowVals)
		lent = true
	}
	if step.it.On != nil && step.it.Span <= 1 { // parentheses are judged at their end (proceed)
		t, err := j.evalOn(k, vals)
		if err != nil {
			j.err = err
			return false
		}
		if t != triTrue {
			return true
		}
	}
	*matched = true
	j.proceed(k+1, k+1, vals, lent)
	return !j.stop && j.err == nil
}

// hashStep runs one hash-join step: build the inner hash table once
// (statics pushed into the build scan), then probe with the outer
// row's key. Rows in a bucket still pass through the full ON (and
// later the WHERE), so bucket collisions and dropped non-equality
// templates cost work, never correctness.
func (j *joinRun) hashStep(k int, partial []any) {
	step := &j.fp.steps[k]
	if j.hashes == nil {
		j.hashes = make([]*joinTable, len(j.fp.steps))
	}
	ht := j.hashes[k]
	// A correlated subquery's step whose build reads nothing of the outer
	// row keeps its table across runs (keepHashes, NP-44): the first run
	// builds it, every later one probes it. The table is only probed
	// after its build — rows() and toGeneric touch its scratch buffer
	// and keys, never its contents' meaning — and runs of one plan
	// follow one another, so the reuse is the same as a second probe in
	// one run.
	var memo *subMemo
	if step.keepHash && j.env != nil {
		memo = j.env.subMemo()
	}
	if ht == nil && memo != nil {
		ht = memo.hashes[step]
		j.hashes[k] = ht
	}
	if ht == nil {
		ht = newJoinTable(step.hashEq, step.hashInts)
		// add files one inner row under its key. A lent row (the build
		// scan's reused slice) is copied as it goes in, and only then:
		// a row with a NULL key never joins and is never held, so it
		// costs no copy. A virtual table's rows are held as they are —
		// shared and read-only, like everything else that reads them.
		add := func(rowVals []any, lent bool) { ht.add(rowVals, lent) }
		if step.st.rows != nil {
			rows, ok := j.virtualRows(k)
			if !ok {
				return
			}
			for _, rv := range rows {
				add(rv, false)
			}
		} else {
			pl, err := planScan(step.st.desc, step.st.name, combineStatic(step.static), step.probes...)
			if err != nil {
				j.err = err
				return
			}
			pl.cols = step.needCols()
			// The build table holds the inner side's matching rows in
			// memory for the whole join, so it is charged like any other
			// row set (see rowbudget.go). A virtual table's rows (the branch
			// above) were already charged when they were materialized.
			var d *DB
			if j.env != nil {
				d = j.env.d
			}
			budget := d.budget()
			var capErr error
			n := 0
			// Static conjuncts are plain Preds (conjuncts() only yields
			// those), so the residual filter needs no environment. The
			// rows are lent (NP-39) and add copies the ones it holds, so
			// the rows the statics reject cost no slice. The build scan
			// runs once per run, so its slot is a local, not a step's.
			var scratch []any
			var slot *[]any
			if lendRows {
				slot = &scratch
			}
			err = scanPlan(j.ctx, j.tx, step.it.Table, pl, nil, slot, func(r bytdb.Row) bool {
				add(r.Vals, slot != nil)
				n++
				capErr = budget.check(n)
				return capErr == nil
			})
			if err == nil {
				err = capErr
			}
			if err != nil {
				j.err = err
				return
			}
		}
		j.hashes[k] = ht
		if memo != nil { // built in full: a failed build (budget, cancel) returned above
			if memo.hashes == nil {
				memo.hashes = map[*joinStep]*joinTable{}
			}
			memo.hashes[step] = ht
		}
	}

	matched := false
	// Bucket rows are shared by every probe, so they are lent.
	for _, rowVals := range ht.rows(partial) {
		if !j.stepNext(k, partial, rowVals, true, &matched) {
			break
		}
	}
	if j.stop || j.err != nil {
		return
	}
	j.extend(k, partial, matched)
}

// Build-side choice for a two-table inner hash join (NP-44).
//
// A hash step hashes the table it joins (the right one) and streams the
// one before it (the left one) through probes. Written as
// FROM customers c JOIN orders o ON o.cust = c.id with orders.cust
// unindexed, that hashed every order to probe it once per customer:
// against the same join written the other way round, 82% more bytes,
// 57% more allocations and 22% more time at 10k customers and 100k
// orders. Building costs a held copy of each row and a map insert;
// probing a lent row costs a key and a lookup. So the smaller table
// should be the one built, as Postgres's planner arranges.
//
// flipShape says when the roles may be exchanged. buildLeft decides by
// counting. runFlipped runs the exchanged join. Rows come out in the
// right table's scan order, then each bucket's (left) order, where the
// unflipped join gives left order, then right; no ORDER BY-less join
// promises either.
const (
	// flipRatio is how many times the left table's rows the right must
	// hold before the left is built. At equal sizes the choice saves
	// nothing, and keeping the written order keeps plans stable.
	flipRatio = 2
	// flipMinRows is the fewest rows the right table must hold. Below
	// it either build is cheap, and small joins keep their written order.
	flipMinRows = 1024
	// flipFirstCap is buildLeft's first counting cap (see there).
	flipFirstCap = 1024
)

// flipShape reports whether the plan is a join buildLeft may turn
// around:
//
//   - a caller that allows it (fromPlan.flip),
//   - exactly two tables, both stored (a virtual table's rows are
//     already in memory, a function's are produced per run),
//   - the second a hash step of an inner or cross join (in a LEFT JOIN
//     each left row probes to learn whether anything matched, and is
//     NULL-extended when nothing did; built on the left, that would only
//     be known once the whole right table had been scanned),
//   - nothing pushed into the right table's scan (no static conjunct,
//     no IN-list probe), so its row count is exactly what it would
//     build; a filtered right table may build far fewer rows than it
//     holds, and the written order already builds that,
//   - no order-aware plan on the left table (orderedScan sets one only
//     for single-table plans; checked anyway, since a flipped join
//     would not keep that order).
//
// The left table may be filtered: its count can only overstate what
// it would build, which errs toward the written order.
func (fp *fromPlan) flipShape() bool {
	if !fp.flip || !flipJoins || len(fp.steps) != 2 {
		return false
	}
	l, r := &fp.steps[0], &fp.steps[1]
	return len(r.hashEq) > 0 && r.it.Join != JoinLeft &&
		l.st.rows == nil && l.st.fn == nil && r.st.rows == nil && r.st.fn == nil &&
		len(r.static) == 0 && len(r.probes) == 0 && l.plan == nil
}

// buildLeft decides whether a flipShape join should hash its left
// table: when the right holds at least flipRatio times the left's rows,
// and at least flipMinRows.
//
// Neither size is known, and counting a table walks its keys (about
// 6 ns a key: 0.63 ms for 100k rows), so each is counted only as far as
// the answer needs, under caps that grow eightfold:
//
//	cap c: count left up to c
//	         fewer than c ─► left is exact (nl): build left iff right
//	                         holds max(flipRatio·nl, flipMinRows) rows
//	         else count right up to flipRatio·c
//	                fewer ──► right < flipRatio·c <= flipRatio·left: build right
//	                else ───► c *= 8, again
//
// The rounds end once c passes the left table or half the right one,
// whichever is smaller, so the walk is a small multiple (under about
// ten) of that smaller count. Each counted key is a row the join then
// decodes, at well over ten times a key step, so deciding costs at most
// a few percent of the join it decides: about 1% for 100k orders
// against 10k customers. CountUpTo records no read, so the decision
// adds nothing to a serializable transaction's read set.
func buildLeft(tx *bytdb.Txn, left, right string) (bool, error) {
	for c := flipFirstCap; ; c *= 8 {
		nl, err := tx.CountUpTo(left, c)
		if err != nil {
			return false, err
		}
		if nl < c {
			need := max(flipRatio*nl, flipMinRows)
			nr, err := tx.CountUpTo(right, need)
			return nr >= need, err
		}
		nr, err := tx.CountUpTo(right, flipRatio*c)
		if err != nil {
			return false, err
		}
		if nr < flipRatio*c {
			return false, nil
		}
	}
}

// flipKeys turns the right step's hash keys around for a left build:
// the left table sits at offset 0, so a key's outer (probe) ordinal is
// the left column's own ordinal, and the right row arrives by itself,
// so its column is the key's inner ordinal. joinTable reads build rows
// by innerOrd and probe rows by srcOrd, so the two swap.
func flipKeys(keys []hashEqKey) []hashEqKey {
	out := make([]hashEqKey, len(keys))
	for i, k := range keys {
		out[i] = hashEqKey{innerOrd: k.srcOrd, srcOrd: k.innerOrd}
	}
	return out
}

// runFlipped runs a flipShape join with the roles exchanged: the left
// table, filtered by its static conjuncts and probes as its scan would
// be, is built into the hash table, and the right table is scanned once
// with each row probing it.
//
//	unflipped: scan left ─► probe ─► [hash of right] ─► ON ─► WHERE ─► yield
//	flipped:   scan right ─► probe ─► [hash of left] ─► ON ─► WHERE ─► yield
//
// Each match goes through stepNext exactly as a bucket row of the
// unflipped join does: the combined row is the left row then the right
// row (the scope's layout), the right step's ON decides it, and rec
// applies the WHERE and yields. So every conjunct is checked on every
// combined row either way; only the order and the memory held differ.
// An empty build ends the join without reading the right table, as an
// empty left table does unflipped.
func (j *joinRun) runFlipped() {
	l, r := &j.fp.steps[0], &j.fp.steps[1]
	ht := newJoinTable(flipKeys(r.hashEq), r.hashInts)
	lp, err := l.rowPlan(nil)
	if err != nil {
		j.err = err
		return
	}
	// The build table is charged to the row budget as hashStep charges
	// its own (see rowbudget.go).
	var d *DB
	if j.env != nil {
		d = j.env.d
	}
	budget := d.budget()
	var capErr error
	n := 0
	// Both scans lend their rows (NP-39): add copies the left rows it
	// keeps, and stepNext copies each match into its combined row (the
	// step's reused slice, N-123), so the right row is only read.
	var lscratch, rscratch []any
	var lslot, rslot *[]any
	if lendRows {
		lslot, rslot = &lscratch, &rscratch
	}
	err = scanPlan(j.ctx, j.tx, l.it.Table, lp, nil, lslot, func(row bytdb.Row) bool {
		ht.add(row.Vals, lslot != nil)
		n++
		capErr = budget.check(n)
		return capErr == nil
	})
	if err == nil {
		err = capErr
	}
	if err != nil {
		j.err = err
		return
	}
	if len(ht.buckets) == 0 {
		return
	}
	// flipShape guarantees the right step pushes nothing, so its scan is
	// the whole table, decoding only what the statement reads.
	rp, err := planScan(r.st.desc, r.st.name, nil)
	if err != nil {
		j.err = err
		return
	}
	rp.cols = r.needCols()
	matched := false // an inner join never NULL-extends; stepNext wants somewhere to say so
	err = scanPlan(j.ctx, j.tx, r.it.Table, rp, nil, rslot, func(row bytdb.Row) bool {
		for _, lrow := range ht.rows(row.Vals) {
			if !j.stepNext(1, lrow, row.Vals, rslot != nil, &matched) {
				return false
			}
		}
		return true
	})
	if err != nil && j.err == nil {
		j.err = err
	}
}

// foldUsing turns each JOIN ... USING (cols) into ON conditions, now
// that the scope knows every table's columns: for each column, the one
// column of that name on the join's left side equals the one on its
// right (deep-look D-52). A copy an earlier USING merged does not count
// again (usingCol), so chains over one name join it throughout.
// Items are copied before any is changed — they belong to a parsed tree
// that may be shared.
//
// Unlike Postgres, a USING column is not merged into one in SELECT *:
// both tables' copies are listed (docs/gotchas.md).
func foldUsing(sc *scope, items []FromItem) ([]FromItem, error) {
	copied := false
	for k, it := range items {
		if len(it.Using) == 0 {
			continue
		}
		if !copied {
			items, copied = slices.Clone(items), true
		}
		lo, hi := joinWindow(items, k)
		left, right := sc.window(lo, k), sc.window(k, hi)
		var conds []BoolExpr
		for _, c := range it.Using {
			// The left side first, as Postgres checks them.
			lt, _, n := left.usingCol(c)
			if n > 1 {
				return nil, serr.New(`common column name "` + c + `" appears more than once in left table`)
			}
			if n == 0 {
				return nil, serr.New(`column "` + c + `" specified in USING clause does not exist in left table`)
			}
			rt, _, n := right.usingCol(c)
			if n == 0 {
				return nil, serr.New(`column "` + c + `" specified in USING clause does not exist in right table`)
			}
			if n > 1 { // only a parenthesised join has two
				return nil, serr.New(`common column name "` + c + `" appears more than once in right table`)
			}
			r := SelectItem{Col: ColRef{Table: rt.name, Name: c}}
			conds = append(conds, &Pred{Item: SelectItem{Col: ColRef{Table: lt.name, Name: c}}, Op: OpEQ, RItem: &r})
		}
		if it.On != nil {
			conds = append(conds, it.On)
		}
		items[k].On = &And{Exprs: conds}
		if len(conds) == 1 {
			items[k].On = conds[0]
		}
		items[k].Using = nil
	}
	return items, nil
}
