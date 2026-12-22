package sql

// colneed.go: decode only the columns a SELECT reads (deep-look D-39).
//
// A scan used to decode every column of every row, and decoding was
// most of an aggregate scan's cost: SELECT count(*), sum(amount) FROM
// orders built the status and note strings of 100k rows to throw them
// away. A SELECT now tells the engine which columns it can ever look at
// (bytdb.ScanOptions.Cols); the rest stay nil in the row. That includes
// primary-key columns (NP-38, ScanOptions.MaskKey): the count/sum above
// also decoded, and boxed, the id of every row it never read.
//
// Masking the key is safe for the same reason masking any column is: a
// SELECT reads row values only through the columns it names. The places
// that look at a key without naming it — UPDATE/DELETE collecting the
// keys of matched rows, FK and CHECK validation, upsert — never get a
// mask (colUse is set only by the SELECT executors), and a scan's own
// stop checks test the key columns its WHERE or ON pushed down, which
// are named there.
//
// The set is deliberately an over-approximation. A name the walk
// over-collects costs a decode; one it missed would read a stored value
// as NULL, so anything it does not understand (a star, a whole-row
// reference, an unknown node) turns the mask off for the statement.
// Until N-117 it was every column NAME the statement mentions anywhere,
// whatever it was qualified with, so c.id = o.cust decoded orders.id as
// well as cust.id. Now each reference is resolved the way evaluation
// resolves it (colUse, below): at the innermost query level whose FROM
// claims it, and only a reference that can land on the statement's own
// FROM marks a column of a step there, and only of the step its
// qualifier names. Every doubt still resolves toward marking.
//
// Only the SELECT executors set it, on their join steps, and only once a
// step plans a real scan (a point get decodes one row; the mask is not
// worth its walk). Writes and FK checks read whole rows as before. Of
// the reduced subquery runners, those that read many rows (a lone
// aggregate, an IN / ANY / ALL or ARRAY value set) set it too
// (readSubColumnsOf, N-160, N-163); EXISTS and a non-aggregate scalar
// subquery read whole rows.

import (
	"strings"

	"github.com/rohanthewiz/bytdb"
)

// useColumnMasks switches the masks on; tests turn it off to check a
// query's answer does not depend on them.
var useColumnMasks = true

// nameSet is a set of column names (colUse keeps one per qualifier and
// one for unqualified names).
type nameSet struct {
	names map[string]struct{}
}

func (ns *nameSet) add(name string) {
	if ns.names == nil {
		ns.names = map[string]struct{}{}
	}
	ns.names[name] = struct{}{}
}

func (ns *nameSet) has(name string) bool {
	_, ok := ns.names[name]
	return ok
}

// hasStored is has for a name as the catalog stores it. A column or
// table stored under a name over 63 bytes before N-063 is mentioned by
// its truncation, the only form the lexer now produces, so that form
// counts too; missing it would read the column as NULL.
func (ns *nameSet) hasStored(name string) bool {
	return ns.has(name) || (len(name) > bytdb.MaxIdentLen && ns.has(bytdb.TruncateIdent(name)))
}

// --- per-statement analysis (N-117) ---
//
// A reference names a column of one of the statement's own FROM items
// (the "top" level, whose tables are the join steps being masked) only
// if no query level nested between it and the top claims it first:
//
//	SELECT count(*) FROM orders WHERE cust IN (SELECT id FROM cust WHERE id < 500)
//	                    top: {orders}                  └ level 1: {cust}
//	  cust  (top)  -> no level below claims it, orders has it: marks orders.cust
//	  id    (lvl1) -> cust claims it at level 1: marks nothing on the top
//
//	SELECT count(*) FROM orders o JOIN cust c ON c.id = o.cust
//	  c.id   -> qualifier c is the top's: marks cust.id only (step c)
//	  o.cust -> marks orders.cust only (step o)
//
// That is evaluation's own rule (exEnv.lookupIn): the innermost scope
// that claims a name decides it, by qualifier for a qualified name and
// by column for a bare one. Where the walk cannot be sure, it marks:
//   - a level whose FROM item's shape is unknown (a deferred CTE, a broken
//     view) claims no bare name, so the name goes on outward;
//   - a FROM function's arguments, and a LATERAL body, skip their own
//     level's claims: a non-lateral function's arguments see only the
//     enclosing queries, so a name its own level has may still be the
//     top's;
//   - a WITH body (written, derived, or hoisted from a subquery, N-103)
//     is walked as nested in the level that holds it, though most of
//     them see less. Only the statement's own body carries its WITH: a
//     query that runs apart from it (a UNION arm, a WITH entry's own
//     body, a subquery or LATERAL body scanning its own tables) finds the
//     derived tables its subqueries read, whose bodies may read its row,
//     through the DB it runs on (deferredBody, N-167);
//   - a name no level claims (an outer query's column when the statement
//     is itself a subquery body, a whole-row reference, an output alias,
//     a typo) is kept as if the top could claim it.

// colUse is a SELECT's column references, resolved against the levels
// of the query, as far as they can land on the SELECT's own FROM. It is
// computed once per FROM plan, on the first step that asks (needCols),
// and shared by every step of that plan.
//
// It lives inside its fromPlan (fromPlan.use) and builds its lookup only
// when a nested level needs one, so a plan that never asks for a mask
// (a point select, whose first-step get decodes the whole row) pays no
// allocation for it: built eagerly, it cost a point select 4 allocations
// and 5%.
type colUse struct {
	sel *Select
	top *scope // the FROM plan's scope: the steps' tables
	// d and tx make lk, the shapes for the FROM items of nested levels
	// (DB.shapeLookup: no rows, since a catalog table's rows cost a
	// build), on first use.
	d    *DB
	tx   *bytdb.Txn
	lk   tableLookup
	done bool
	all  bool
	// topLevel is the walk's top level, kept here so it is not one more
	// allocation.
	topLevel useLevel
	// bare holds the unqualified names that may bind on the top level;
	// qual, per qualifier, the names qualified with it there. qualAll
	// holds the qualifiers of a q.* on the top level.
	bare    nameSet
	qual    map[string]*nameSet
	qualAll map[string]bool
}

// useLevel is one query level of the walk: the FROM items whose
// qualifiers and columns claim a reference there. The top level reads
// the plan's own scope (sc); a nested level holds its items, with a nil
// descriptor where the shape is unknown. A level with neither claims
// nothing. Claims go through the descriptors' name indexes (ColIndex,
// which also matches a pre-N-063 name by its truncation), so a level
// costs no map.
type useLevel struct {
	sc    *scope
	items []levelItem
	top   bool
	outer *useLevel
}

// levelItem is one FROM item of a nested level: the name a qualifier
// matches and its shape (nil when unknown).
type levelItem struct {
	name string
	desc *bytdb.TableDesc
}

// claims reports whether c resolves at this level: by its qualifier
// when it has one, else by a column some known item has.
func (l *useLevel) claims(c ColRef) bool {
	if c.Table != "" {
		return l.claimsQualifier(c.Table)
	}
	if l.sc != nil {
		for _, st := range l.sc.tables {
			if st.desc.ColIndex(c.Name) >= 0 {
				return true
			}
		}
		return false
	}
	for _, it := range l.items {
		if it.desc != nil && it.desc.ColIndex(c.Name) >= 0 {
			return true
		}
	}
	return false
}

// claimsQualifier reports whether a FROM item of this level answers to q.
func (l *useLevel) claimsQualifier(q string) bool {
	if l.sc != nil {
		for _, st := range l.sc.tables {
			if st.name == q {
				return true
			}
		}
		return false
	}
	for _, it := range l.items {
		if it.name == q {
			return true
		}
	}
	return false
}

// analyze runs the walk once.
func (u *colUse) analyze() {
	if u.done {
		return
	}
	u.done = true
	u.topLevel = useLevel{sc: u.top, top: true}
	u.walkSelect(u.sel, &u.topLevel)
}

// level builds the level a nested SELECT's own FROM makes. An item whose
// shape cannot be had here keeps a nil shape (claims none of its
// columns); its qualifier still claims, which needs no shape.
func (u *colUse) level(sel *Select, outer *useLevel) *useLevel {
	l := &useLevel{outer: outer}
	if len(sel.From) > 0 {
		l.items = make([]levelItem, 0, len(sel.From))
	}
	for _, it := range sel.From {
		name := it.Alias
		if name == "" {
			name = it.Table
			if _, bare, ok := strings.Cut(name, "."); ok {
				name = bare
			}
		}
		var desc *bytdb.TableDesc
		if it.FuncArgs != nil {
			if d, _, err := fromFuncTable(it, name); err == nil {
				desc = d
			}
		} else if u.lookup() != nil {
			desc, _ = u.lk(it.Table)
		}
		l.items = append(l.items, levelItem{name: name, desc: desc})
	}
	return l
}

// lookup returns the shape lookup for nested levels, making it on first
// use; nil without a database (an item's columns then stay unknown).
func (u *colUse) lookup() tableLookup {
	if u.lk == nil && u.d != nil && u.tx != nil {
		u.lk = u.d.shapeLookup(u.tx.TableShared)
	}
	return u.lk
}

// ref resolves one column reference made at level lvl.
func (u *colUse) ref(c ColRef, lvl *useLevel) {
	for l := lvl; l != nil; l = l.outer {
		if !l.claims(c) {
			continue
		}
		if l.top {
			u.mark(c)
		}
		return // claimed below the top: a nested level's own column
	}
	u.mark(c) // claimed nowhere: keep it, as if the top could
}

// mark records a reference that may land on the top level.
func (u *colUse) mark(c ColRef) {
	if c.Table == "" {
		u.bare.add(c.Name)
		return
	}
	if u.qual == nil {
		u.qual = map[string]*nameSet{}
	}
	ns := u.qual[c.Table]
	if ns == nil {
		ns = &nameSet{}
		u.qual[c.Table] = ns
	}
	ns.add(c.Name)
}

// star records q.* or * at level lvl: a bare * reads the level's own FROM
// (the top's: every column), a qualified one the item its qualifier
// names, wherever that resolves.
func (u *colUse) star(q string, lvl *useLevel) {
	if q == "" {
		if lvl.top {
			u.all = true
		}
		return
	}
	for l := lvl; l != nil; l = l.outer {
		if l.claimsQualifier(q) {
			if l.top {
				if u.qualAll == nil {
					u.qualAll = map[string]bool{}
				}
				u.qualAll[q] = true
			}
			return
		}
	}
	u.all = true // a qualifier nothing claims: read it as everything
}

// walkSelect walks sel, whose own level is lvl (built by the caller).
func (u *colUse) walkSelect(sel *Select, lvl *useLevel) {
	if sel == nil || u.all {
		return
	}
	if sel.Star {
		u.star("", lvl)
	}
	for _, c := range sel.With {
		u.walkSelect(c.Sel, u.level(c.Sel, lvl))
	}
	u.deferredBodies(sel, lvl)
	// A FROM function's arguments (and a LATERAL body) resolve past
	// their own level's claims: see the section comment. Past the top
	// nothing claims, so there every name they hold marks.
	var fnLvl *useLevel
	for _, f := range sel.From {
		u.boolRefs(f.On, lvl)
		for _, c := range f.Using {
			u.ref(ColRef{Name: c}, lvl)
		}
		if f.FuncArgs != nil && fnLvl == nil {
			fnLvl = &useLevel{} // claims nothing
			if !lvl.top {
				fnLvl.outer = lvl.outer
			}
		}
		for _, a := range f.FuncArgs {
			u.exprRefs(a, fnLvl)
		}
	}
	for _, it := range sel.Items {
		u.itemRefs(it, lvl)
	}
	u.boolRefs(sel.Where, lvl)
	for _, g := range sel.GroupBy {
		if g.Ex == nil && g.Pos == 0 {
			u.ref(g.Col, lvl)
		}
		u.exprRefs(g.Ex, lvl)
	}
	u.boolRefs(sel.Having, lvl)
	for _, o := range sel.OrderBy {
		u.itemRefs(o.SelectItem, lvl)
	}
	// The calls moved here from sel's subqueries (N-105) read sel's own
	// columns, in sel's scan: they are this level's references. Their
	// stand-ins (exUpAgg) read none.
	for _, a := range sel.OuterAggs {
		u.exprRefs(a, lvl)
	}
	for _, arm := range sel.Union {
		// An arm is a sibling of this core, not nested in it: it sees
		// what this core's enclosing levels see.
		var outer *useLevel
		if !lvl.top {
			outer = lvl.outer
		}
		u.walkSelect(arm.Sel, u.level(arm.Sel, outer))
	}
}

// deferredBodies walks the bodies of the deferred derived tables (N-103,
// vtab.deferred) sel's FROM names. The parser lifts a derived table out
// of an expression subquery to a WITH entry of the statement, so nothing
// in the subquery but the entry's name leads to what it reads, and that
// may be a column of the row being scanned here:
//
//	... UNION ALL SELECT k, (SELECT s FROM (SELECT t.n s) e) FROM t
//	    └ this arm scans t        └ e: *derived*1, reads t.n
//
// Until N-167 only the statement's own body, which carries the WITH, was
// masked with that in view. Any other query masked t.n out and the
// derived table read it as NULL: a wrong answer with nothing to show it.
//
// A derived table sees the queries around the FROM it sits in, not that
// FROM (typePending), so its level opens on lvl's enclosing one: a name
// lvl claims may still be the scanned row's. The bound body is walked,
// which has every reference the forms that run have (typed, or with
// calls moved out by a hoist).
func (u *colUse) deferredBodies(sel *Select, lvl *useLevel) {
	if u.d == nil || len(u.d.vtabs) == 0 || len(u.sel.With) > 0 {
		return // a body with the WITH walks its entries itself
	}
	var outer *useLevel
	if !lvl.top {
		outer = lvl.outer
	}
	for _, f := range sel.From {
		if f.FuncArgs != nil {
			continue
		}
		cte := u.d.vtabs[f.Table].deferred
		if cte == nil {
			continue
		}
		body := cte.Untyped
		if body == nil {
			body = cte.Sel
		}
		u.walkSelect(body, u.level(body, outer))
	}
}

func (u *colUse) itemRefs(it SelectItem, lvl *useLevel) {
	switch {
	case it.Star && it.Agg == AggNone:
		u.star(it.Col.Table, lvl) // SELECT * or t.*
	case it.Ex != nil:
		u.exprRefs(it.Ex, lvl)
	case !it.IsLit && !it.Star && it.Col.Name != "":
		u.ref(it.Col, lvl) // a column, or an aggregate's argument column
	}
}

func (u *colUse) boolRefs(b BoolExpr, lvl *useLevel) {
	switch n := b.(type) {
	case nil:
	case *Pred:
		u.itemRefs(n.Item, lvl)
		if n.RItem != nil {
			u.itemRefs(*n.RItem, lvl)
		}
	case *Cond:
		u.exprRefs(n.Ex, lvl)
	case *Not:
		u.boolRefs(n.Expr, lvl)
	case *And:
		for _, sub := range n.Exprs {
			u.boolRefs(sub, lvl)
		}
	case *Or:
		for _, sub := range n.Exprs {
			u.boolRefs(sub, lvl)
		}
	default:
		u.all = true
	}
}

func (u *colUse) exprRefs(e Expr, lvl *useLevel) {
	walkExpr(e, func(x Expr) bool {
		switch n := x.(type) {
		case *ExCol:
			u.ref(n.Col, lvl)
		case *ExAgg:
			if !n.Star {
				u.ref(n.Col, lvl)
			}
		case *ExSub:
			u.walkSelect(n.Sel, u.level(n.Sel, lvl))
			return false
		case *ExWindow:
			// walkExpr visits a window's ORDER BY expressions but not its
			// column-shaped items.
			for _, o := range n.OrderBy {
				u.itemRefs(o.SelectItem, lvl)
			}
		case *ExLit, *ExAnd, *ExOr, *ExNot, *ExCmp, *ExAny, *ExIsNull, *ExIn, *ExBetween, *ExDistinct,
			*ExCase, *ExFunc, *ExCast, *ExIndex, *ExArray, *ExArith, *exUpAgg:
		default:
			u.all = true // a node this walk does not know may hide references
		}
		return !u.all
	})
}

// needCols returns the step's column mask for bytdb.ScanOptions.Cols,
// computing it on first use: nil (decode everything) for a virtual
// table, a step outside a SELECT, a statement that may read unnamed
// columns, or a mask that would skip nothing.
func (step *joinStep) needCols() []bool {
	if step.colsDone {
		return step.cols
	}
	step.colsDone = true
	if !useColumnMasks || step.colUse == nil || step.st.rows != nil || step.st.desc == nil {
		return nil
	}
	u := step.colUse
	u.analyze()
	desc := step.st.desc
	// A bare name equal to the table's own name or alias may be a
	// whole-row reference (SELECT t FROM t): keep every column. So does
	// t.* on this step.
	if u.all || u.qualAll[step.st.name] || u.bare.has(step.st.name) || u.bare.hasStored(desc.Name) {
		return nil
	}
	qual := u.qual[step.st.name]
	need := make([]bool, len(desc.Columns))
	skips := false
	for i, c := range desc.Columns {
		if u.bare.hasStored(c.Name) || (qual != nil && qual.hasStored(c.Name)) {
			need[i] = true
		} else {
			// Key columns count too: scanPlanOne sets MaskKey, so an
			// unnamed key column is skipped like any other (NP-38).
			skips = true
		}
	}
	if !skips {
		return nil
	}
	step.cols = need
	return need
}

// readColumnsOf marks every step of a SELECT's FROM plan with the
// statement whose column references bound what its scans decode. d and
// tx give the analysis its shape lookup for nested levels, made only if
// a step asks for its mask (colUse).
func (fp *fromPlan) readColumnsOf(sel *Select, d *DB, tx *bytdb.Txn) {
	fp.use = colUse{sel: sel, top: fp.sc, d: d, tx: tx}
	for i := range fp.steps {
		fp.steps[i].colUse = &fp.use
	}
}

// readSubColumnsOf is readColumnsOf for the plan of a reduced subquery
// runner (one that runs sel's FROM itself, not through runSubSelect):
// runScalarSub's lone aggregate (N-160), and the runners that collect a
// whole value set, runSubColumn for IN / ANY / ALL and runArraySub for
// ARRAY(SELECT ...) (N-163).
//
// Each reads row values only through names sel holds: its one select
// item, the WHERE and the ON conditions, correlated or not (a correlated
// conjunct's template Pred names the inner column too). A name that
// belongs to an enclosing query counts as this level's when a table here
// has such a column, so the mask can only hold too much. With the
// analysis set the scans decode only those columns, and a first scan
// its index covers reads index entries alone: coveredFirst, through
// runJoinLent, or the engine's any-order scan for the aggregate. So x IN
// (SELECT id FROM cust WHERE region = 3), over an index on region,
// collects its set without fetching a row.
//
// prepareSubFrom keeps the plan across outer rows, so the analysis is
// set once, on the plan's first run, and its masks are computed once
// too (needCols); a plan rebuilt per run (no memo, or the unbound
// fallback) sets it per run, a struct assignment, and walks sel only if
// a scan asks for its mask.
//
// EXISTS and a non-aggregate scalar subquery keep reading whole rows:
// they read one row (two at most, to report a second), and the covered
// path costs a run a dozen allocations that one row's fetch does not
// repay (see uniqueLookup).
func (fp *fromPlan) readSubColumnsOf(sel *Select, env *exEnv) {
	if fp.use.sel == nil {
		fp.readColumnsOf(sel, env.d, env.tx)
	}
}
