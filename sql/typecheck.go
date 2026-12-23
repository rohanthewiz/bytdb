package sql

// typecheck.go: the typed bind pass (deep-look D-23).
//
// A SQL value's type used to exist only in the catalog and in exprType.
// At runtime a timestamp and a date are both int64 and a uuid is a
// []byte, so correct behavior hung on one pass, coerceLiterals, which
// converted quoted literals only in a top-level statement's simple
// predicates. Everything it missed — CASE conditions, select-list
// comparisons, IN lists, subqueries, CTE and view bodies, CHECK
// constraints — fell to checkPred, which guessed the type from the Go
// kind, failed, swallowed the error, and treated the comparison as
// unknown: rows silently dropped.
//
//	         before                                   after
//	literal ─► coerceLiterals (top-level Pred only)   literal ─► typeStatement
//	              │ miss                                         (every Expr, every
//	              ▼                                              nested SELECT, CHECK,
//	        checkPred: kindOf(v) guess                           view body)
//	              │ fail                                            │
//	              ▼                                                 ▼
//	        error swallowed → unknown → row dropped       typed literals, explicit
//	                                                      conversions, errors at bind
//
// The pass walks a statement with the scope of every SELECT block
// (subqueries see their enclosing scopes, as correlation does) and,
// working bottom-up, gives each expression a static type. Then:
//
//  1. An untyped literal — a quoted string, or a bound string or
//     time.Time argument — takes the type of its sibling operand
//     (comparison, IN list, ANY, BETWEEN, arithmetic, CASE branch,
//     COALESCE argument) and is converted to that type's runtime
//     representation once, here, instead of per row.
//  2. Two typed operands that differ but compare meaningfully get an
//     explicit conversion: a date compared with a timestamp is cast to
//     a timestamp (days to microseconds).
//  3. Combinations Postgres has no operator for are refused with its
//     42883 wording — 1 = true, text = integer, timestamp + integer
//     (plan decision Q1), integer || integer.
//  4. Casts record their operand's type (ExCast.From), so ts::date and
//     u::text convert the value instead of reinterpreting it (D-24).
//
// What the pass cannot resolve it leaves alone — an unknown table, a
// column it cannot see, an ORDER BY alias — so the executor reports
// that in its own words. It is strict only where both sides are
// definitely typed. And it is copy-on-write: a node is rebuilt only if
// something under it changed. Prepared statements share their parsed
// tree across executions and goroutines (bindParams returns it as is
// when there are no parameters), so mutating in place would race.

import (
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/rohanthewiz/bytdb"
	"github.com/rohanthewiz/bytdb/interval"
	"github.com/rohanthewiz/serr"
)

// Pseudo-types the pass uses internally; they never leave it.
const (
	// tyUnknown is an untyped literal: a quoted string, or a bound
	// string or time.Time, whose type comes from its context — Postgres
	// calls the same thing "unknown".
	tyUnknown bytdb.ColType = "?unknown"
	// tyNull is the NULL literal, which fits any type.
	tyNull bytdb.ColType = "?null"
)

// concrete reports whether t is a real column type the pass can act on
// ("" means the pass could not determine one).
func concrete(t bytdb.ColType) bool { return t != "" && t != tyUnknown && t != tyNull }

func numericType(t bytdb.ColType) bool {
	return t == bytdb.TInt || t == bytdb.TFloat || t == bytdb.TNumeric
}

// temporalType reports the date/time types: date and both timestamp
// kinds. They compare with one another, as Postgres's implicit casts
// between them let them.
func temporalType(t bytdb.ColType) bool { return t == bytdb.TDate || bytdb.IsTimestamp(t) }

// tsKindOf is the timestamp kind two date/time operands meet as, as
// Postgres's select_common_type picks it: timestamptz (the category's
// preferred type) if either side is one, otherwise timestamp without
// time zone, which a date widens to (N-124). Their runtime values agree
// (the session time zone is UTC), so only the static type depends on it.
func tsKindOf(a, b bytdb.ColType) bytdb.ColType {
	if a == bytdb.TTimestamp || b == bytdb.TTimestamp {
		return bytdb.TTimestamp
	}
	return bytdb.TTimestampNTZ
}

// pgTypeName spells a column type the way Postgres's error messages do.
func pgTypeName(t bytdb.ColType) string {
	switch t {
	case bytdb.TInt:
		return "bigint"
	case bytdb.TFloat:
		return "double precision"
	case bytdb.TString:
		return "text"
	case bytdb.TBool:
		return "boolean"
	case bytdb.TBytes:
		return "bytea"
	case bytdb.TTimestamp:
		return "timestamp with time zone"
	case bytdb.TTimestampNTZ:
		return "timestamp without time zone"
	case bytdb.TDate:
		return "date"
	case bytdb.TUUID:
		return "uuid"
	case bytdb.TTextArray:
		return "text[]"
	case bytdb.TJSONB:
		return "jsonb"
	case bytdb.TNumeric:
		return "numeric"
	case bytdb.TInterval:
		return "interval"
	case bytdb.TMoney:
		return "money"
	case bytdb.TCIText:
		return "citext"
	case bytdb.TBit:
		return "bit"
	case bytdb.TVarBit:
		return "bit varying"
	case tyUnknown:
		return "unknown"
	}
	return string(t)
}

// noOperator is Postgres's refusal for an operand pairing it has no
// operator for (SQLSTATE 42883).
func noOperator(op string, l, r bytdb.ColType) error {
	return noOperatorNames(op, pgTypeName(l), pgTypeName(r))
}

// noOperatorNames is noOperator for operand types already spelled out,
// such as an array's (text[], bigint[]), which has no ColType of its
// own when it is a constructor over a non-text element type.
func noOperatorNames(op, l, r string) error {
	return serr.New("operator does not exist: "+l+" "+op+" "+r,
		"hint", "no operator matches the given name and argument types; you might need explicit casts")
}

// typer is one run of the pass over a statement.
type typer struct {
	d *DB
	// base resolves catalog tables, system tables and any virtual tables
	// already materialized on d (a view body typed while it runs sees the
	// views it depends on).
	base tableLookup
	// ctes holds the statement's WITH entries as their typed shapes, in
	// the order registered: each entry and the body see the ones before.
	ctes map[string]*bytdb.TableDesc
	// pending holds the WITH entries hoisted from expression subqueries
	// (CTE.InSub) whose shape the WITH pass could not derive, because
	// their bodies read an enclosing query's columns (N-103). core types
	// one when a FROM names it: that FROM's enclosing scopes are the
	// derived table's too.
	pending map[string]*CTE
	// derived holds the statement's InSub WITH entries by name (the
	// derived tables lifted out of expression subqueries), pointing at
	// the typed statement's own With elements, so what is recorded on
	// them is what execution sees. typePending leaves an entry's body,
	// typed against its real scopes, in CTE.scoped, and hoistOuterAggs
	// walks into it where a FROM inside a subquery names it (N-164).
	derived map[string]*CTE
	// frames are the levelFrames open around the node being typed, one
	// per aggregate call whose parts hold a subquery and are being typed,
	// innermost last (typer.aggCall, N-164). Nil for nearly every
	// statement, so the hooks that feed them cost one length check.
	frames []*levelFrame
	// gaps counts the places the pass left part of a core untyped
	// (noteUnsure), so that typePending can tell a body it typed whole,
	// whose verdicts a later typing could not better (CTE.settled).
	gaps int
	// probeOuter is set while withEntries types an InSub entry that
	// holds an aggregate call, and readsOuter is then set by any column
	// reference that no scope of the chain claims (noteCol): with no
	// enclosing scope there, that is a column of an enclosing query of
	// the subquery the derived table came from. Such a body can describe
	// fine, when the column sits in a subquery nested in it (select
	// sum((select t.n)) s), and would then never be typed against its
	// real scopes, where the hoist finds the call (N-164). A body that
	// names a pending entry counts as well (typePending, N-165).
	probeOuter bool
	readsOuter bool
	// inWith is above zero while sel types a statement's InSub WITH
	// entries (one a query wrote itself has no enclosing scope to miss).
	// typePending waits until it is zero: an InSub entry whose FROM names
	// another pending one (a derived table in a derived table inside a
	// subquery) is typed there with no enclosing scope at all, so the
	// inner one would be typed against none too, and spent (typePending
	// types each entry once). Left pending, both are typed from the
	// FROM inside the subquery, against the scopes they run with, and
	// the calls in them can be moved to their owner (N-164).
	inWith int
	// views caches static shapes of views resolved on demand.
	views map[string]*bytdb.TableDesc
	// note, when set (Describe), receives the type a placeholder takes
	// from its context.
	note func(any, bytdb.ColType)
	// inSub counts the expression subqueries and LATERAL bodies being
	// typed around the current node; above zero, a column reference that
	// resolves in no enclosing scope is an error now (subNameErr, N-113).
	// nameErr is the last such error, so typePending can tell it from
	// the failures it leaves for evaluation.
	inSub   int
	nameErr error
	// noAgg names the clause being typed where the query level typed
	// in noAggAt may not aggregate ("WHERE", "JOIN conditions",
	// "FILTER"): a call of that level found there is Postgres's 42803,
	// "aggregate functions are not allowed in WHERE" (boolxNoAgg). A
	// call of an enclosing level is that level's business (N-105), and
	// a subquery's own calls are typed in the subquery's tscope, which
	// is not noAggAt. It lives here rather than on the tscope so that
	// typing a WHERE allocates no scope copy.
	noAgg   string
	noAggAt *tscope
	// upAggs counts the aggregate calls typed so far that belong to an
	// enclosing query (ExAgg.LevelsUp > 0) and that no core has moved to
	// its owner yet (N-105). Each core runs hoistOuterAggs only while it
	// is above zero, so a statement without such a call never walks for
	// one. A count that runs high only costs a walk.
	upAggs int
}

// coerceLit is coerceLit under the typer's session IntervalStyle: the
// literals the typer converts are the ones a client wrote, so they read
// as the session reads interval text (N-069 (2)).
func (t *typer) coerceLit(v any, ct bytdb.ColType) (any, error) {
	return coerceLitStyle(v, ct, t.d.intervalStyle())
}

func (d *DB) newTyper(note func(any, bytdb.ColType)) *typer {
	tableFn := d.e.TableShared
	switch {
	case d.rtx != nil: // a cursor types against the catalog it reads
		tableFn = d.rtx.TableShared
	case d.tx != nil:
		tableFn = d.tx.TableShared
	}
	return &typer{d: d, base: d.shapeLookup(tableFn), note: note}
}

// lookup resolves a FROM name: statement CTEs first (they shadow real
// tables, as in Postgres), then the catalog, then views — only when the
// engine has any, and computed statically, once per statement.
func (t *typer) lookup(name string) (*bytdb.TableDesc, [][]any) {
	if desc, ok := t.ctes[name]; ok {
		return desc, [][]any{}
	}
	desc, rows := t.base(name)
	if desc != nil || !t.d.e.HasViews() {
		return desc, rows
	}
	if desc, ok := t.views[name]; ok {
		return desc, [][]any{}
	}
	dv, err := t.d.staticView(name, 0)
	if err != nil || dv.vtabs[name].desc == nil {
		return nil, nil // the executor reports a broken or missing view
	}
	if t.views == nil {
		t.views = map[string]*bytdb.TableDesc{}
	}
	t.views[name] = dv.vtabs[name].desc
	return t.views[name], [][]any{}
}

// tscope is a SELECT block's scope plus its enclosing blocks', for
// correlated references. sc is nil where a block has no FROM.
type tscope struct {
	sc    *scope
	outer *tscope
}

// colType resolves a column reference to its type, innermost scope
// first; "" when it does not resolve (the executor reports why).
func (ts *tscope) colType(c ColRef) bytdb.ColType {
	for s := ts; s != nil; s = s.outer {
		if s.sc == nil {
			continue
		}
		ord, err := s.sc.resolve(c)
		if err == nil {
			return s.sc.column(ord).Type
		}
		if strings.Contains(err.Error(), "ambiguous") {
			return ""
		}
	}
	return ""
}

// subNameErr reports a column reference inside an expression
// subquery's body (or a LATERAL body) that resolves in no scope of its
// chain, the way evaluation would resolve it (exEnv.lookupIn):
// innermost first, the first scope that claims the name deciding,
// ambiguity included. nil outside a subquery, or when it resolves.
//
// Why only inside subqueries (N-113): a top-level query resolves its
// names when its plan and projection are built, before any row, so an
// unknown column already fails at statement start. A subquery's body is
// planned lazily, per run, so the same mistake surfaced only when a row
// reached it: select (select nosuch from e) from t answered NULL while
// e was empty, and nothing at all while t was. Postgres refuses both at
// analysis. Checking here, against the chain the typing pass already
// holds, gives the same error whatever the data, with the executor's
// own wording (it is scope.resolve's error).
//
// It stays silent where the chain may not be the one evaluation sees,
// or the name may be a gap of bytdb's rather than the user's:
//   - no scope in the chain has a FROM: evaluation reports it on the
//     one row such a query has;
//   - a system catalog is in the chain: client tools send catalog
//     queries whose subqueries name catalog columns bytdb does not
//     have, in branches that never run, and those keep working as long
//     as nothing evaluates them (scopeHasCatalog).
func (t *typer) subNameErr(c ColRef, ts *tscope) error {
	if t.inSub == 0 {
		return nil
	}
	var first error
	for s := ts; s != nil; s = s.outer {
		if s.sc == nil {
			continue
		}
		_, err := s.sc.resolve(c)
		if err == nil {
			return nil
		}
		if first == nil || s.sc.claims(c) {
			first = err
		}
		if s.sc.claims(c) {
			break
		}
	}
	if first == nil || ts.hasCatalog() {
		return nil
	}
	t.nameErr = first
	return first
}

// hasCatalog reports whether any scope of the chain reads a system
// catalog (pg_catalog or information_schema), whose bytdb shape may lack
// a column Postgres has (subNameErr).
func (ts *tscope) hasCatalog() bool {
	for s := ts; s != nil; s = s.outer {
		if s.sc != nil && scopeHasCatalog(s.sc) {
			return true
		}
	}
	return false
}

// scopeHasCatalog reports whether sc holds a system catalog. The table's
// descriptor name is its bare name (pg_class, columns), so a user table
// named like an information_schema view (columns, tables) counts too,
// which only makes the check lenient for it.
func scopeHasCatalog(sc *scope) bool {
	for _, st := range sc.tables {
		if sysLookup("pg_catalog."+st.desc.Name) != nil || sysLookup("information_schema."+st.desc.Name) != nil {
			return true
		}
	}
	return false
}

// innermost returns the nearest scope with tables, or nil.
func (ts *tscope) innermost() *scope {
	for s := ts; s != nil; s = s.outer {
		if s.sc != nil {
			return s.sc
		}
	}
	return nil
}

// typeStatement runs the pass over a whole statement. note is nil at
// execution and set by Describe.
func (d *DB) typeStatement(st Statement, note func(any, bytdb.ColType)) (Statement, error) {
	t := d.newTyper(note)
	switch s := st.(type) {
	case *Explain:
		inner, err := d.typeStatement(s.Stmt, note)
		if err != nil {
			return nil, err
		}
		if inner == s.Stmt {
			return s, nil
		}
		return &Explain{Stmt: inner}, nil
	case *Select:
		out, _, err := t.sel(s, nil)
		if err != nil {
			return nil, err
		}
		return regOutputs(out), nil
	case *Insert:
		return t.insert(s)
	case *Update:
		return t.update(s)
	case *Delete:
		return t.delete(s)
	}
	return st, nil
}

// typeSelectStmt types a stored SELECT (a view body) on d.
func (d *DB) typeSelectStmt(s *Select) (*Select, error) {
	out, _, err := d.newTyper(nil).sel(s, nil)
	return out, err
}

// typeRowExpr types an expression evaluated against one row of a table
// — a CHECK constraint or ALTER COLUMN TYPE's USING — over that table's
// scope alone.
func typeRowExpr(sc *scope, ex Expr) (Expr, error) {
	t := &typer{}
	out, _, err := t.expr(ex, &tscope{sc: sc})
	return out, err
}

// --- SELECT ---

// sel types one SELECT (its WITH entries, body and UNION arms) and
// returns its output column types, where they can be determined (""
// otherwise): the core's, or for a set-operation chain the types
// resolved across every arm (setOpTypes).
func (t *typer) sel(s *Select, outer *tscope) (*Select, []bytdb.ColType, error) {
	if s == nil {
		return nil, nil, nil
	}
	// The copy of *s is made only at the end, when something changed.
	// Taking it up front (c := *s) put a 224-byte Select on the heap for
	// every SELECT typed, and almost every execution of a prepared or
	// parse-cached statement changes nothing (N-045's measurement: two
	// such copies were 2 of a prepared point read's 75 allocations).
	var newWith []CTE
	changed := false
	if len(s.With) > 0 {
		with, withChanged, err := t.withEntries(s.With, outer)
		if err != nil {
			return nil, nil, err
		}
		if withChanged {
			newWith, changed = with, true
		}
	}
	core, types, err := t.core(s, outer)
	if err != nil {
		return nil, nil, err
	}
	if core != s {
		changed = true
	}
	var newUnion []UnionArm
	if len(s.Union) > 0 {
		arms := make([]UnionArm, len(s.Union))
		armsChanged := false
		// The chain's output types are resolved across every arm
		// (N-070), so a scalar subquery over SELECT 1 UNION SELECT 2.5
		// types as numeric, as its rows will be. Non-strict: a column
		// the pass cannot settle resolves to "", and a mismatch is left
		// for execUnion to refuse in its own words.
		armTypes := make([][]bytdb.ColType, 1, len(s.Union)+1)
		armTypes[0] = types
		for i, arm := range s.Union {
			typed, at, err := t.sel(arm.Sel, outer)
			if err != nil {
				return nil, nil, err
			}
			arms[i] = arm
			arms[i].Sel = typed
			armsChanged = armsChanged || typed != arm.Sel
			armTypes = append(armTypes, at)
		}
		if types != nil {
			types, _ = setOpTypes(armTypes, nil, false)
		}
		if armsChanged {
			newUnion = arms
			changed = true
		}
	}
	if !changed {
		return s, types, nil
	}
	c := *s
	if newWith != nil {
		c.With = newWith
	}
	if core != s {
		c.From, c.Where, c.Items, c.GroupBy, c.Having, c.OrderBy =
			core.From, core.Where, core.Items, core.GroupBy, core.Having, core.OrderBy
		c.OuterAggs = core.OuterAggs // the calls core moved here (N-105)
	}
	if newUnion != nil {
		c.Union = newUnion
	}
	return &c, types, nil
}

// withEntries types a statement's WITH entries, in order, registering
// each one's shape for the entries after it and the body (typer.ctes).
// An InSub entry (a derived table lifted out of an expression subquery)
// whose shape cannot be derived here becomes pending: typePending types
// it from the FROM that names it, against that FROM's enclosing scopes.
// changed reports a rebuilt slice, which is always the case with an
// InSub entry (its Untyped is recorded).
func (t *typer) withEntries(in []CTE, outer *tscope) ([]CTE, bool, error) {
	with := make([]CTE, len(in))
	changed := false
	for i, cte := range in {
		with[i] = cte
		if cte.InSub {
			// A derived table inside an expression subquery may read
			// the enclosing query's columns, which have no scope
			// here: if it is deferred, it is typed again from this
			// body against the real scopes (N-103, CTE.Untyped).
			with[i].Untyped = cte.Sel
			changed = true
			if t.derived == nil {
				t.derived = map[string]*CTE{}
			}
			t.derived[cte.Name] = &with[i]
		}
		// An InSub body that names a column no scope here claims reads
		// its enclosing queries (or misspells one): see typer.probeOuter.
		// Only a body with an aggregate call in it is probed: the probe
		// is for the calls an enclosing query must take, and it costs a
		// failed name lookup per enclosing column.
		t.probeOuter, t.readsOuter = cte.InSub && anyAggIn(cte.Sel), false
		// No pending entry is typed while an InSub one is: this pass has
		// none of its enclosing scopes (see typer.inWith). A WITH entry
		// the query wrote has all of its own here, so the derived tables
		// its subqueries read are typed from it, and the calls in them
		// moved to it, as from the statement's body (N-165).
		if cte.InSub {
			t.inWith++
		}
		typed, _, err := t.sel(cte.Sel, outer)
		if cte.InSub {
			t.inWith--
		}
		readsOuter := cte.InSub && t.readsOuter
		t.probeOuter = false
		if err != nil {
			if cte.InSub {
				// It cannot run with the statement's CTEs either, and
				// is deferred (execSelectWith); its typing waits for
				// the FROM that names it (typer.core).
				t.addPending(&with[i])
				continue
			}
			return nil, false, serr.Wrap(err, "with_query", displayCTEName(cte.Name))
		}
		with[i].Sel = typed
		changed = changed || typed != cte.Sel
		// Register the entry's shape so later entries and the body
		// resolve its columns with their real types. A shape that
		// cannot be derived is left out; execution reports why.
		res := &Result{}
		if err := describeSelect(t.lookup, typed, func(any, bytdb.ColType) {}, res); err == nil {
			if desc, err := cteDesc(&cte, res); err == nil {
				if t.ctes == nil { // allocated only for statements with a WITH
					t.ctes = map[string]*bytdb.TableDesc{}
				}
				t.ctes[cte.Name] = desc
			}
			if readsOuter {
				// Described all the same (the enclosing column sits in a
				// nested subquery, which the description does not
				// resolve), but typed only against no scope: pending
				// too, so the FROM that names it types it against its
				// real ones, and the hoist can find an enclosing
				// query's call in it (N-164). The shape registered
				// above stands until then.
				t.addPending(&with[i])
			}
		} else if cte.InSub {
			t.addPending(&with[i])
		}
	}
	return with, changed, nil
}

// addPending records an InSub WITH entry whose shape is not known yet.
func (t *typer) addPending(c *CTE) {
	if t.pending == nil {
		t.pending = map[string]*CTE{}
	}
	t.pending[c.Name] = c
}

// typePending derives the shape of each pending entry (typer.pending)
// that from names, by typing its body with outer as its enclosing
// scopes: a derived table sees the queries around the FROM it sits in,
// not that FROM. The shape is the body's output names (the WITH column
// list, when given) with the types the pass found, so the subquery
// reading it types as Postgres types it (sum(s.y) is bigint, not text).
// Execution types the body again per run (deferredBody), unless an
// enclosing query's hoist took a call out of it: the typed body is kept
// in CTE.scoped for that hoist (N-164), and then runs as rewritten. A
// body that still fails stays unknown, as before, unless the failure is
// a name that resolves nowhere (subNameErr, N-113): that one is the
// statement's error now, as it is for the subquery around the derived
// table, since the body would raise it on its first run anyway. A body
// with a star, whose columns cannot be named from its items, takes its
// shape from a description instead (starPending).
//
// While a levelFrame is open (N-164) a derived table the With pass
// already typed is typed again here, so the frame sees what it reads.
//
// While the With pass types an InSub entry nothing is typed here, but a
// body that names a pending entry anywhere is noted as reading an
// enclosing query (typer.readsOuter), since the entry does: it must be
// typed against its real scopes too. It would otherwise describe fine
// when the entry sits under a subquery nested in it, whose core goes
// untyped here, and in
//
//	select (select s from (select sum((select m from (select t.n m) e)) s) d) from t
//
// sum stayed d's own call, one row per row of t, where it is t's
// (N-165).
func (t *typer) typePending(from []FromItem, outer *tscope) error {
	if t.inWith > 0 {
		if len(t.pending) > 0 && !t.readsOuter {
			t.readsOuter = slices.ContainsFunc(from, func(it FromItem) bool { return t.pending[it.Table] != nil })
		}
		return nil
	}
	for _, it := range from {
		c, ok := t.pending[it.Table]
		if !ok {
			if d := t.derived[it.Table]; d != nil && d.scoped == nil && len(t.frames) > 0 {
				// A derived table the With pass typed alone, or one
				// typed earlier with no frame open: typed again against
				// the scopes it runs with, only so the open frames see
				// what it reads (N-164).
				if _, _, err := t.sel(d.Untyped, outer); err != nil {
					t.noteUnsure()
				}
			}
			continue
		}
		delete(t.pending, it.Table) // once; a failure stays unknown
		src := c.Untyped
		if src == nil {
			src = c.Sel
		}
		if src.Star || slices.ContainsFunc(src.Items, func(si SelectItem) bool { return si.Star && si.Agg == AggNone }) {
			t.starPending(c, src, outer)
			continue
		}
		gaps := t.gaps
		typed, types, err := t.sel(src, outer)
		if err != nil && t.nameErr != nil && errors.Is(err, t.nameErr) {
			return err
		}
		if err == nil {
			// Kept for the enclosing queries' hoists (N-164): a call in
			// the body over an enclosing query's columns belongs to that
			// query, which finds it here through the FROM naming c
			// (typer.derived).
			c.scoped, c.settled = typed, t.gaps == gaps && anyAggIn(src)
		} else {
			t.noteUnsure() // a frame around missed what the body reads
		}
		// A set chain's names are its first arm's. A column list that does
		// not fit is reported when the entry runs.
		names, namesErr := cteColNames(c, aggOutputNames(src))
		if err != nil || namesErr != nil || len(types) != len(names) {
			continue
		}
		cols := make([]bytdb.Column, len(names))
		c.colTypes = make([]bytdb.ColType, len(names))
		for i, n := range names {
			c.colTypes[i] = outputType(types[i])
			cols[i] = bytdb.Column{Name: n, Type: c.colTypes[i]}
		}
		if t.ctes == nil {
			t.ctes = map[string]*bytdb.TableDesc{}
		}
		t.ctes[c.Name] = &bytdb.TableDesc{Name: displayCTEName(c.Name), Columns: cols}
	}
	return nil
}

// starPending is typePending for a body with a star (select * from
// d1), whose columns cannot be named from its items. It is typed against
// its real scopes all the same: a derived table it reads is typed then
// (typePending, from its core), any open frame sees what it reads, and
// the hoist can walk it (N-164). Its shape is then described from the
// typed body, as the With pass describes its entries. That resolves
// names in the body's own FROM alone, so it fails on a body with an
// enclosing query's column or call among its items (select u.*, t.k from
// u): the shape then comes from the types the pass just found, with the
// star expanded over the body's FROM, as a LATERAL body's does
// (lateralShape, N-168). For a set operation those are the types resolved
// across the arms (N-172); where one is undetermined the entry stays
// unknown, as before, rather than take the first arm's: the statement
// does not fail here, since nothing typed this body before N-164 either.
//
// Until N-164 the With pass typed such an entry with no scope at all,
// and in passing a derived table it reads; typer.inWith now holds both
// back for the FROM that names them, so this is where the star body's
// shape comes from.
func (t *typer) starPending(c *CTE, src *Select, outer *tscope) {
	gaps := t.gaps
	typed, types, err := t.sel(src, outer)
	if err != nil {
		t.noteUnsure() // a frame around missed what the body reads
		return
	}
	c.scoped, c.settled = typed, t.gaps == gaps && anyAggIn(src)
	res := &Result{}
	if describeSelect(t.lookup, typed, func(any, bytdb.ColType) {}, res) != nil {
		if len(typed.Union) > 0 && (len(types) == 0 || slices.Contains(types, "")) {
			return
		}
		names, colTypes, err := lateralShape(t.lookup, typed, types)
		if err != nil {
			return
		}
		res = &Result{Cols: names, Types: colTypes}
	}
	desc, err := cteDesc(c, res)
	if err != nil {
		return
	}
	c.colTypes = make([]bytdb.ColType, len(desc.Columns))
	for i, col := range desc.Columns {
		c.colTypes[i] = col.Type
	}
	if t.ctes == nil {
		t.ctes = map[string]*bytdb.TableDesc{}
	}
	t.ctes[c.Name] = desc
}

// core types one SELECT core: FROM's ON conditions, WHERE, the select
// list, GROUP BY, HAVING and ORDER BY.
func (t *typer) core(s *Select, outer *tscope) (*Select, []bytdb.ColType, error) {
	if err := t.typePending(s.From, outer); err != nil {
		return nil, nil, err
	}
	ts := &tscope{outer: outer}
	// Each rebuilt part lands in its own local, and *s is copied only
	// at the end if one of them differs: see sel for why the copy is
	// deferred.
	from, groupBy, orderBy := s.From, s.GroupBy, s.OrderBy
	changed := false
	fromCopied := false

	// Functions in FROM are typed first, since their result types are
	// their columns' types. Their arguments see the enclosing queries,
	// plus the FROM items to their left when they name one (below). A call
	// that fails to type keeps its error for the scan to raise if it is
	// ever built (fromFuncType.err), and the rest of this core goes
	// untyped, as a core over an unknown table does.
	for k, it := range s.From {
		if it.FuncArgs == nil {
			continue
		}
		// Postgres reads a function's arguments with the FROM items to
		// its left in scope (implicit LATERAL, N-083): FROM t,
		// unnest(t.tags). A function whose arguments name one of them is
		// typed in that scope and marked lateral, so the join runs it
		// per combined row of those items. Items to its right, and its
		// own columns, are not in scope in Postgres either, so a name
		// matching only those reads the outer query.
		//
		// A LATERAL subquery (N-110) gets the same scope, always: refIn
		// does not look inside a subquery, and a lateral body is written
		// to read its left. Past the first item it therefore runs per
		// combined row, even in the rare body that reads nothing to its
		// left, which costs time but not correctness.
		var left *scope
		if k > 0 {
			// A scope that cannot be built (an unknown table) is left
			// out: building the whole FROM's below meets the same error.
			left, _ = buildScope(t.lookup, from[:k])
		}
		if !fromCopied {
			from, fromCopied = append([]FromItem(nil), s.From...), true
		}
		from[k].fn = t.typeFuncOver(it, left, outer)
		changed = true
		if from[k].fn.err != nil {
			t.noteUnsure() // the rest of the core goes untyped
			c := *s
			c.From = from
			return &c, nil, nil
		}
	}
	if len(s.From) > 0 {
		sc, err := buildScope(t.lookup, from)
		if err != nil {
			t.noteUnsure() // the core goes untyped
			// Unknown table and the like: the executor reports it. The
			// function items' verdicts typed above are kept, though: a
			// LATERAL subquery (N-110) cannot run untyped, and its own
			// error (a column alias list too long, say) is the one the
			// executor's scan build should raise.
			if fromCopied {
				c := *s
				c.From = from
				return &c, nil, nil
			}
			return s, nil, nil
		}
		ts.sc = sc
	}

	for k, it := range s.From {
		if it.On == nil || ts.sc == nil {
			continue
		}
		on, err := t.typeOn(ts.sc, s.From, k, outer)
		if err != nil {
			return nil, nil, err
		}
		if on != it.On {
			if !fromCopied {
				from, fromCopied = append([]FromItem(nil), s.From...), true
			}
			from[k].On = on
			changed = true
		}
	}

	where, err := t.boolxNoAgg(s.Where, ts, "WHERE")
	if err != nil {
		return nil, nil, err
	}
	if where != s.Where {
		changed = true
	}

	items, types, itemsChanged, err := t.items(s.Items, ts)
	if err != nil {
		return nil, nil, err
	}
	if itemsChanged {
		changed = true
	}
	if s.Star && ts.sc != nil {
		for i := range ts.sc.width {
			types = append(types, ts.sc.column(i).Type)
		}
	}

	if len(s.GroupBy) > 0 {
		var group []GroupItem
		for i, g := range s.GroupBy {
			if g.Ex == nil {
				if g.Pos == 0 {
					t.noteKeyCol(g.Col, s.Items, ts)
				}
				continue
			}
			ex, _, err := t.expr(g.Ex, ts)
			if err != nil {
				return nil, nil, err
			}
			if ex != g.Ex {
				if group == nil {
					group = append([]GroupItem(nil), s.GroupBy...)
				}
				group[i].Ex = ex
			}
		}
		if group != nil {
			groupBy, changed = group, true
		}
	}

	having, err := t.boolx(s.Having, ts, true)
	if err != nil {
		return nil, nil, err
	}
	if having != s.Having {
		changed = true
	}

	if len(s.OrderBy) > 0 {
		var order []OrderItem
		for i, o := range s.OrderBy {
			if o.Ex == nil && o.Agg != AggNone {
				// ORDER BY sum(t.n) over an enclosing query's column:
				// that query's call, in the expression form (N-105).
				ex, _, ok, err := t.upAggItem(o.SelectItem, ts)
				if err != nil {
					return nil, nil, err
				}
				if ok {
					if order == nil {
						order = append([]OrderItem(nil), s.OrderBy...)
					}
					order[i].SelectItem = SelectItem{Ex: ex}
				}
				continue
			}
			if o.Ex == nil {
				if !o.IsLit && !o.Star && o.Agg == AggNone {
					t.noteKeyCol(o.Col, s.Items, ts)
				}
				continue
			}
			ex, _, err := t.expr(o.Ex, ts)
			if err != nil {
				return nil, nil, err
			}
			if ex != o.Ex {
				if order == nil {
					order = append([]OrderItem(nil), s.OrderBy...)
				}
				order[i].Ex = ex
			}
		}
		if order != nil {
			orderBy, changed = order, true
		}
	}
	if !changed {
		if err := checkSRFPlacement(s); err != nil {
			return nil, nil, err
		}
		return t.hoist(s, types)
	}
	c := *s
	c.From, c.Where, c.Items, c.GroupBy, c.Having, c.OrderBy = from, where, items, groupBy, having, orderBy
	// Set functions are checked on the typed core: typing resolves the
	// citext versions (regexp_matches~ci), and those are set functions
	// too.
	if err := checkSRFPlacement(&c); err != nil {
		return nil, nil, err
	}
	return t.hoist(&c, types)
}

// hoist ends a core: the calls its subqueries hold that belong to it
// move to its OuterAggs (N-105, hoistOuterAggs). Its subqueries were
// typed above, so their own calls are already moved, and a call still
// pending in them is this core's or a level further out's. Only runs
// while a call of an outer level is pending.
func (t *typer) hoist(s *Select, types []bytdb.ColType) (*Select, []bytdb.ColType, error) {
	if t.upAggs == 0 {
		return s, types, nil
	}
	h, err := hoistOuterAggs(s, t.derived)
	if err != nil {
		return nil, nil, err
	}
	t.upAggs -= len(h.OuterAggs) - len(s.OuterAggs)
	return h, types, nil
}

// outerStars replaces each t.* of a subquery's select list whose t is an
// enclosing query's FROM item, not one of its own, by t's columns, as
// Postgres expands it (N-171):
//
//	select k, (select count(*) from (select t.*) d) from t
//	                                        └─ t.x, t.n, t.k
//
// Projection expands a star over the query's own FROM alone, and refused
// this one. The columns are plain references then, resolved outward like
// any other, so a grouped query's ungrouped ones are refused too. in is
// returned as it is when it holds no such star.
func outerStars(in []SelectItem, ts *tscope) []SelectItem {
	var out []SelectItem
	for i, it := range in {
		var from *scopeTable
		if it.Star && it.Agg == AggNone && it.Col.Table != "" {
			for s := ts; s != nil; s = s.outer {
				if s.sc == nil {
					continue
				}
				if st, err := s.sc.table(it.Col.Table); err == nil {
					if s != ts {
						from = &st
					}
					break // the innermost item of that name decides
				}
			}
		}
		if from == nil {
			if out != nil {
				out = append(out, it)
			}
			continue
		}
		if out == nil {
			out = append(make([]SelectItem, 0, len(in)+len(from.desc.Columns)), in[:i]...)
		}
		for _, c := range from.desc.Columns {
			out = append(out, SelectItem{Col: ColRef{Table: it.Col.Table, Name: c.Name}})
		}
	}
	if out == nil {
		return in
	}
	return out
}

// items types a select list (or RETURNING list) and reports the type of
// each output column ("" where unknown): one per item, except that a star
// over the query's own FROM gives one per column it expands to, so that
// the lists of a set operation's arms line up (N-172). It is a single ""
// when its table is unknown.
func (t *typer) items(in []SelectItem, ts *tscope) ([]SelectItem, []bytdb.ColType, bool, error) {
	var out []SelectItem
	if ts.outer != nil {
		if exp := outerStars(in, ts); len(exp) != len(in) || (len(in) > 0 && &exp[0] != &in[0]) {
			in, out = exp, exp // a new slice, so typing may write to it
		}
	}
	types := make([]bytdb.ColType, 0, len(in))
	for i, it := range in {
		switch {
		case it.Ex != nil:
			ex, typ, err := t.expr(it.Ex, ts)
			if err != nil {
				return nil, nil, false, err
			}
			if ex != it.Ex {
				if out == nil {
					out = append([]SelectItem(nil), in...)
				}
				out[i].Ex = ex
			}
			types = append(types, outputType(typ))
		case it.Agg != AggNone: // before Star: count(*) is an aggregate with Star set
			if err := t.itemNameErr(it, ts); err != nil {
				return nil, nil, false, err
			}
			// sum(t.n) over an enclosing query's column is that query's
			// call (N-105): it takes the expression form, which carries
			// the level, for the owner's core to move.
			if ex, typ, ok, err := t.upAggItem(it, ts); err != nil {
				return nil, nil, false, err
			} else if ok {
				if out == nil {
					out = append([]SelectItem(nil), in...)
				}
				out[i] = SelectItem{Ex: ex, As: it.As}
				types = append(types, outputType(typ))
				continue
			}
			types = append(types, t.aggType(it.Agg, it.Star, t.aggColType(it, ts), it.Col))
		case it.Star:
			// t.* expands at projection, to its table's columns.
			var sts []scopeTable
			if ts.sc != nil {
				sts, _ = ts.sc.starTables(it)
			}
			if sts == nil {
				types = append(types, "") // projection reports it
			}
			for _, st := range sts {
				for _, c := range st.desc.Columns {
					types = append(types, c.Type)
				}
			}
		case it.IsLit:
			types = append(types, outputType(litStaticType(it.Lit, "")))
		default:
			if err := t.colRef(it.Col, ts); err != nil {
				return nil, nil, false, err
			}
			types = append(types, ts.colType(it.Col))
		}
	}
	if out == nil {
		return in, types, false, nil
	}
	return out, types, true, nil
}

// outputType maps a pseudo-type to what a result column reports: an
// untyped literal or NULL is text, as Postgres resolves them in a
// select list.
func outputType(t bytdb.ColType) bytdb.ColType {
	if t == tyUnknown || t == tyNull {
		return bytdb.TString
	}
	return t
}

// aggColType is the argument type a column aggregate item totals in:
// the column's type, or numeric for sum over a bigint column (N-094).
func (t *typer) aggColType(it SelectItem, ts *tscope) bytdb.ColType {
	arg := ts.colType(it.Col)
	return sumArgType(it.Agg, arg, int8Expr(ts.colLookup(), &ExCol{Col: it.Col}))
}

// upAggItem types a legacy aggregate item (Agg + Col: sum(t.n)) whose
// column an enclosing query's FROM claims, as the expression call it
// abbreviates, so the call records its level (N-105). ok is false, and
// the item stays as it is, for a call of the item's own level, count(*)
// included.
func (t *typer) upAggItem(it SelectItem, ts *tscope) (Expr, bytdb.ColType, bool, error) {
	if it.Star {
		return nil, "", false, nil
	}
	if lvl, ok := ts.level(it.Col); !ok || lvl == 0 {
		return nil, "", false, nil
	}
	ex, typ, err := t.expr(&ExAgg{Fn: it.Agg, Col: it.Col}, ts)
	return ex, typ, err == nil, err
}

// upAggPred reports whether a lowered comparison leaf has an aggregate
// item over an enclosing query's column (HAVING sum(t.n) > 10 inside a
// subquery): typer.boolx turns such a leaf into a Cond, whose call
// records its level (N-105).
func upAggPred(n *Pred, ts *tscope) bool {
	up := func(it *SelectItem) bool {
		if it == nil || it.Agg == AggNone || it.Star {
			return false
		}
		lvl, ok := ts.level(it.Col)
		return ok && lvl > 0
	}
	return up(&n.Item) || up(n.RItem)
}

func (t *typer) aggType(fn AggFunc, star bool, arg bytdb.ColType, _ ColRef) bytdb.ColType {
	if typ, ok := fn.fixedType(); ok { // count, the D-53 aggregates
		return typ
	}
	switch fn {
	case AggBitAnd, AggBitOr, AggBitXor:
		return sumAvgType(fn, arg) // bit for bit strings, else the argument's
	case AggSum, AggAvg:
		if concrete(arg) {
			return sumAvgType(fn, arg)
		}
		if fn == AggAvg {
			return bytdb.TFloat // avg of an untyped argument: as before
		}
		return ""
	}
	if star {
		return ""
	}
	return arg
}

// noteCastParams notes each untyped placeholder argument a function's
// typing rule wrapped in a cast with the cast's type.
func (t *typer) noteCastParams(args []Expr, types []bytdb.ColType) {
	if t.note == nil {
		return
	}
	for i, a := range args {
		c, ok := a.(*ExCast)
		if !ok || types[i] != tyUnknown {
			continue
		}
		if lit, ok := c.E.(*ExLit); ok {
			if p, ok := lit.Val.(Param); ok {
				t.note(p, castColType(c.Type))
			}
		}
	}
}

// --- DML ---

func (t *typer) insert(s *Insert) (Statement, error) {
	desc, _ := t.lookup(s.Table)
	if desc == nil {
		return s, nil
	}
	var cols []bytdb.Column
	if s.Cols == nil {
		cols = desc.Columns
	} else {
		for _, name := range s.Cols {
			i := desc.ColIndex(name)
			if i < 0 {
				return s, nil
			}
			cols = append(cols, desc.Columns[i])
		}
	}
	ts := &tscope{sc: tableScope(s.Table, desc)}
	c := *s
	changed := false
	rows := make([][]any, len(s.Rows))
	for i, row := range s.Rows {
		var r []any
		for j, v := range row {
			if j >= len(cols) {
				break // arity: the engine reports it
			}
			nv, err := t.value(v, cols[j], ts)
			if err != nil {
				return nil, err
			}
			if !sameValue(nv, v) {
				if r == nil {
					r = append([]any(nil), row...)
				}
				r[j] = nv
			}
		}
		if r != nil {
			rows[i], changed = r, true
		} else {
			rows[i] = row
		}
	}
	if changed {
		c.Rows = rows
	}
	if s.Query != nil {
		q, _, err := t.sel(s.Query, nil)
		if err != nil {
			return nil, err
		}
		if q != s.Query {
			c.Query, changed = q, true
		}
	}
	if oc := s.Conflict; oc != nil {
		// The DO UPDATE arm resolves over the target plus "excluded";
		// both share the descriptor.
		ocTS := &tscope{sc: &scope{tables: []scopeTable{
			{name: s.Table, desc: desc},
			{name: "excluded", desc: desc, off: len(desc.Columns)},
		}, width: 2 * len(desc.Columns)}}
		set, setEx, err := t.assignments(desc, oc.Set, oc.SetEx, ocTS)
		if err != nil {
			return nil, err
		}
		where, err := t.boolxNoAgg(oc.Where, ocTS, "WHERE")
		if err != nil {
			return nil, err
		}
		if set != nil || setEx != nil || where != oc.Where {
			oc2 := *oc
			if set != nil {
				oc2.Set = set
			}
			if setEx != nil {
				oc2.SetEx = setEx
			}
			oc2.Where = where
			c.Conflict, changed = &oc2, true
		}
	}
	ret, retChanged, err := t.returning(s.Returning, ts)
	if err != nil {
		return nil, err
	}
	if retChanged {
		c.Returning, changed = ret, true
	}
	// ON CONFLICT DO UPDATE's SET and WHERE are an UPDATE's to Postgres.
	if oc := c.Conflict; oc != nil {
		if err := t.refuseDMLAggs(nil, oc.SetEx, oc.Where, nil); err != nil {
			return nil, err
		}
	}
	if err := t.refuseDMLAggs(nil, nil, nil, c.Returning.RetItems); err != nil {
		return nil, err
	}
	if !changed {
		return s, nil
	}
	return &c, nil
}

func (t *typer) update(s *Update) (Statement, error) {
	// An assignment is one value per row: Postgres refuses a set
	// function there before any row is read (N-077), where evaluation
	// would only refuse it if a row matched.
	for _, ex := range s.SetEx {
		if exprHasSRF(ex) {
			return nil, errSRFNotAllowed("UPDATE")
		}
	}
	desc, _ := t.lookup(s.Table)
	if desc == nil {
		return s, nil
	}
	// Functions in UPDATE ... FROM are typed first: their result types
	// are their columns' (N-077).
	from, changed, err := t.typeTargetFuncs(s.Table, s.Alias, s.From)
	if err != nil {
		return nil, err
	}
	// SET, WHERE and RETURNING see the target under its alias and the
	// FROM tables of UPDATE ... FROM, as in Postgres (RETURNING read the
	// target alone before N-138).
	ts, err := t.targetScope(s.Table, s.Alias, desc, from)
	if err != nil {
		return nil, err
	}
	from, onChanged, err := t.typeTargetOns(s.Table, s.Alias, from, ts)
	if err != nil {
		return nil, err
	}
	changed = changed || onChanged
	c := *s
	c.From = from
	set, setEx, err := t.assignments(desc, s.Set, s.SetEx, ts)
	if err != nil {
		return nil, err
	}
	if set != nil {
		c.Set, changed = set, true
	}
	if setEx != nil {
		c.SetEx, changed = setEx, true
	}
	where, err := t.boolxNoAgg(s.Where, ts, "WHERE")
	if err != nil {
		return nil, err
	}
	if where != s.Where {
		c.Where, changed = where, true
	}
	ret, retChanged, err := t.returning(s.Returning, ts)
	if err != nil {
		return nil, err
	}
	if retChanged {
		c.Returning, changed = ret, true
	}
	if err := t.refuseDMLAggs(c.From, c.SetEx, c.Where, c.Returning.RetItems); err != nil {
		return nil, err
	}
	if !changed {
		return s, nil
	}
	return &c, nil
}

// refuseDMLAggs refuses an aggregate call of a data-changing statement's
// own level, written in a subquery of its ON conditions (those of from,
// its FROM or USING items), SET, WHERE or RETURNING
// (update t set n = (select sum(t.n))): the statement aggregates no
// rows, and Postgres refuses the call with 42803 before running
// anything (N-105, refuseOuterAggs). Only while such a call is pending.
func (t *typer) refuseDMLAggs(from []FromItem, set map[string]Expr, where BoolExpr, ret []SelectItem) error {
	if t.upAggs == 0 {
		return nil
	}
	for _, it := range from {
		if err := refuseOuterAggsBool(t.derived, "JOIN conditions", it.On); err != nil {
			return err
		}
	}
	for _, ex := range set {
		if err := refuseOuterAggs(t.derived, "UPDATE", ex); err != nil {
			return err
		}
	}
	if err := refuseOuterAggsBool(t.derived, "WHERE", where); err != nil {
		return err
	}
	for _, it := range ret {
		if err := refuseOuterAggs(t.derived, "RETURNING", it.Ex); err != nil {
			return err
		}
	}
	return nil
}

// targetScope is the scope an UPDATE or DELETE's WHERE (and SET) sees:
// the target under its alias, then any FROM / USING tables.
func (t *typer) targetScope(table, alias string, desc *bytdb.TableDesc, more []FromItem) (*tscope, error) {
	if len(more) == 0 {
		return &tscope{sc: tableScope(targetName(table, alias), desc)}, nil
	}
	items := targetFrom(table, alias, more)
	sc, err := buildScope(t.lookup, items)
	if err != nil {
		return nil, err
	}
	return &tscope{sc: sc}, nil
}

// typeOn types item k's ON condition in the scope of its own join. items
// is the whole FROM, sc its scope, and outer the enclosing queries'.
//
// A name the join does not have is refused here. A comparison's columns
// are bound when the FROM is prepared, but an expression's are looked up
// as it runs, so without this
//
//	FROM a, c JOIN d ON a.id IN (1, 2)
//
// failed or not depending on whether a row got as far as the condition.
// Catalog queries keep that leniency, for subNameErr's reason.
func (t *typer) typeOn(sc *scope, items []FromItem, k int, outer *tscope) (BoolExpr, error) {
	ts := &tscope{sc: sc.onScope(items, k), outer: outer}
	on, err := t.boolxNoAgg(items[k].On, ts, "JOIN conditions")
	if err == nil {
		if err = ts.unresolvedInConds(on); err != nil && ts.hasCatalog() {
			err = nil
		}
	}
	if err != nil {
		return nil, sc.outsideJoin(err)
	}
	return on, nil
}

// typeTargetOns types the ON conditions of an UPDATE's FROM or DELETE's
// USING items, as core types a SELECT's: in the scope of the condition's
// own join, which the target is not part of (targetFrom). ts is the whole
// statement's scope (targetScope). It returns a copy of items when a
// condition changed.
//
// Until N-183 these conditions ran as written. A literal kept its text
// form, so ON e.ts = '2020-01-01' failed and a uuid in capitals matched
// nothing, a placeholder was described as untyped, and a name the
// condition may not use was only met by a row that reached it.
func (t *typer) typeTargetOns(table, alias string, items []FromItem, ts *tscope) ([]FromItem, bool, error) {
	var all, out []FromItem // all is made for the first ON: most have none
	for k, it := range items {
		if it.On == nil {
			continue
		}
		if all == nil {
			all = targetFrom(table, alias, items)
		}
		on, err := t.typeOn(ts.sc, all, k+1, nil)
		if err != nil {
			return nil, false, err
		}
		if on == it.On {
			continue
		}
		if out == nil {
			out = slices.Clone(items)
		}
		out[k].On = on
	}
	if out == nil {
		return items, false, nil
	}
	return out, true, nil
}

func (t *typer) delete(s *Delete) (Statement, error) {
	desc, _ := t.lookup(s.Table)
	if desc == nil {
		return s, nil
	}
	// Functions in DELETE ... USING, typed as UPDATE's are.
	using, changed, err := t.typeTargetFuncs(s.Table, s.Alias, s.Using)
	if err != nil {
		return nil, err
	}
	// WHERE and RETURNING both see the USING tables (N-138).
	ts, err := t.targetScope(s.Table, s.Alias, desc, using)
	if err != nil {
		return nil, err
	}
	using, onChanged, err := t.typeTargetOns(s.Table, s.Alias, using, ts)
	if err != nil {
		return nil, err
	}
	changed = changed || onChanged
	c := *s
	c.Using = using
	where, err := t.boolxNoAgg(s.Where, ts, "WHERE")
	if err != nil {
		return nil, err
	}
	if where != s.Where {
		c.Where, changed = where, true
	}
	ret, retChanged, err := t.returning(s.Returning, ts)
	if err != nil {
		return nil, err
	}
	if retChanged {
		c.Returning, changed = ret, true
	}
	if err := t.refuseDMLAggs(c.Using, nil, c.Where, c.Returning.RetItems); err != nil {
		return nil, err
	}
	if !changed {
		return s, nil
	}
	return &c, nil
}

// assignments types SET col = value pairs: plain values convert to the
// column's type, expressions are typed over the row's scope and, when
// their own type is still unknown, converted to the column's. Each map
// is returned only if something in it changed.
func (t *typer) assignments(desc *bytdb.TableDesc, set map[string]any, setEx map[string]Expr, ts *tscope) (map[string]any, map[string]Expr, error) {
	var outSet map[string]any
	for name, v := range set {
		i := desc.ColIndex(name)
		if i < 0 {
			continue
		}
		nv, err := t.value(v, desc.Columns[i], ts)
		if err != nil {
			return nil, nil, err
		}
		if !sameValue(nv, v) {
			if outSet == nil {
				outSet = make(map[string]any, len(set))
				for k, x := range set {
					outSet[k] = x
				}
			}
			outSet[name] = nv
		}
	}
	var outEx map[string]Expr
	for name, ex := range setEx {
		i := desc.ColIndex(name)
		if i < 0 {
			continue
		}
		nv, err := t.value(ex, desc.Columns[i], ts)
		if err != nil {
			return nil, nil, err
		}
		if nex, _ := nv.(Expr); nex != ex {
			if outEx == nil {
				outEx = make(map[string]Expr, len(setEx))
				for k, x := range setEx {
					outEx[k] = x
				}
			}
			outEx[name] = nex
		}
	}
	return outSet, outEx, nil
}

// value types one value headed for a column of type ct: a plain literal
// converts to the column's type; an expression is typed and, if its
// result is still an untyped literal, converted too.
func (t *typer) value(v any, col bytdb.Column, ts *tscope) (any, error) {
	ct := col.Type
	// Interval text bound for a column with a type modifier reads with
	// the modifier (N-053): '5' is 5 minutes in an interval minute
	// column, not 5 seconds truncated away, so it cannot be converted by
	// type alone like every other literal.
	if ct == bytdb.TInterval && col.IntervalTypmod != 0 {
		if s, ok := untypedText(v); ok {
			return interval.ParseTypmodStyle(s, col.IntervalTypmod, t.d.intervalStyle())
		}
	}
	// Text bound for a smallint or integer column is that type's input
	// (N-072), so a value past the width is int4in's or int2in's error
	// (value "3000000000" is out of range for type integer), as the
	// integer cast reads it (N-058). A number past it is the engine's
	// write check ("integer out of range"), which is Postgres's message
	// for that case.
	if ct == bytdb.TInt && col.IntBytes != 0 {
		if s, ok := untypedText(v); ok {
			return castVal(nil, s, bytdb.IntTypeName(col))
		}
	}
	// A number assigned to money is whole units (N-053), and a
	// money column's runtime value is cents, so a typed integer or
	// numeric expression gets Postgres's assignment cast; float8 has
	// none. (Untyped literals and bare constants convert below, in
	// coerceLit.)
	if ct == bytdb.TMoney {
		if e, ok := v.(Expr); ok {
			ex, typ, err := t.expr(e, ts)
			if err != nil {
				return nil, err
			}
			switch typ {
			case bytdb.TInt, bytdb.TNumeric:
				return &ExCast{E: ex, Type: "money", From: typ}, nil
			case bytdb.TFloat:
				return nil, serr.New(`column "`+col.Name+`" is of type money but expression is of type double precision`,
					"hint", "You will need to rewrite or cast the expression.")
			}
		}
	}
	switch x := v.(type) {
	case defaultMarker:
		return v, nil
	case Expr:
		ex, typ, err := t.expr(x, ts)
		if err != nil {
			return nil, err
		}
		if typ == tyUnknown {
			if ex, err = t.coerceTo(ex, ct); err != nil {
				return nil, err
			}
		}
		if ct == bytdb.TString && textAssignable(typ) {
			return &ExCast{E: ex, Type: "text", From: typ}, nil // N-080
		}
		return ex, nil
	case Param:
		if t.note != nil {
			t.note(x, ct)
		}
		return v, nil
	}
	if ct == bytdb.TMoney {
		return moneyAssign(v) // a constant: numbers are whole units
	}
	if ct == bytdb.TString {
		// A typed constant assigned to text is its text output, as
		// Postgres's assignment cast gives it (N-080): 5 is '5', true
		// 'true'. A time.Time argument (untyped elsewhere, since it adapts
		// to its context) is a timestamptz here, rendered in the session
		// time zone as now()::text is. Converted here, to a constant: an
		// UPDATE's constant SET values are not evaluated per row.
		from, cv := litStaticType(v, ""), v
		if tm, ok := v.(time.Time); ok {
			from, cv = bytdb.TTimestamp, tm.UnixMicro()
		}
		if textAssignable(from) {
			return castValFrom(&exEnv{d: t.d}, cv, from, "text")
		}
	}
	return t.coerceLit(v, ct)
}

// textAssignable reports whether a value of static type typ assigned to
// a text column goes through the assignment cast to text (N-080).
// Postgres has one from every type, through the type's output function:
// insert into t (s) values (now()) stores the timestamp's text. bytdb
// refused every non-text value ("value does not fit column type").
// Text itself, untyped values (converted as literals) and NULL need
// none.
func textAssignable(typ bytdb.ColType) bool {
	return concrete(typ) && typ != bytdb.TString
}

// untypedText is a value's text when it is an untyped string literal,
// bare (an INSERT ... VALUES constant) or as an expression.
func untypedText(v any) (string, bool) {
	switch x := v.(type) {
	case string:
		return x, true
	case *ExLit:
		if s, ok := x.Val.(string); ok && x.Typ == "" {
			return s, true
		}
	}
	return "", false
}

// sameValue reports whether a typed value is still the original one: a
// conversion always yields a new value, so identity is the test, and a
// value of a kind that cannot be compared counts as changed (copying it
// is merely conservative).
func sameValue(a, b any) bool {
	switch x := a.(type) {
	case Expr:
		y, ok := b.(Expr)
		return ok && x == y
	case []byte:
		y, ok := b.([]byte)
		return ok && len(x) == len(y) && (len(x) == 0 || &x[0] == &y[0])
	case nil, string, int64, float64, bool, Param:
		return a == b
	}
	return false
}

func (t *typer) returning(r Returning, ts *tscope) (Returning, bool, error) {
	if len(r.RetItems) == 0 {
		return r, false, nil
	}
	items, _, changed, err := t.items(r.RetItems, ts)
	if err != nil || !changed {
		return r, false, err
	}
	r.RetItems = items
	return r, true, nil
}

// --- conditions ---

// boolx types a WHERE/ON/HAVING tree. having types Pred items that are
// aggregate calls by the aggregate's result type.
func (t *typer) boolx(e BoolExpr, ts *tscope, having bool) (BoolExpr, error) {
	switch n := e.(type) {
	case nil:
		return nil, nil
	case *Pred:
		if upAggPred(n, ts) {
			ex, err := havingToExpr(n)
			if err != nil {
				return nil, err
			}
			return t.boolx(&Cond{Ex: ex}, ts, having)
		}
		return t.pred(n, ts, having)
	case *Cond:
		ex, _, err := t.expr(n.Ex, ts)
		if err != nil {
			return nil, err
		}
		if !having {
			if pr := t.foldCastPred(ex, ts); pr != nil {
				return pr, nil
			}
		}
		if ex == n.Ex {
			return n, nil
		}
		return &Cond{Ex: ex}, nil
	case *Not:
		sub, err := t.boolx(n.Expr, ts, having)
		if err != nil {
			return nil, err
		}
		if sub == n.Expr {
			return n, nil
		}
		return &Not{Expr: sub}, nil
	case *And:
		exprs, changed, err := t.bools(n.Exprs, ts, having)
		if err != nil {
			return nil, err
		}
		if !changed {
			return n, nil
		}
		return &And{Exprs: exprs}, nil
	case *Or:
		exprs, changed, err := t.bools(n.Exprs, ts, having)
		if err != nil {
			return nil, err
		}
		if !changed {
			return n, nil
		}
		return &Or{Exprs: exprs}, nil
	}
	return e, nil
}

// boolxNoAgg types a WHERE or ON condition, where ts's own level may
// not aggregate (see typer.noAgg).
func (t *typer) boolxNoAgg(e BoolExpr, ts *tscope, clause string) (BoolExpr, error) {
	if e == nil {
		return nil, nil
	}
	prev, prevAt := t.noAgg, t.noAggAt
	t.noAgg, t.noAggAt = clause, ts
	out, err := t.boolx(e, ts, false)
	t.noAgg, t.noAggAt = prev, prevAt
	return out, err
}

func (t *typer) bools(in []BoolExpr, ts *tscope, having bool) ([]BoolExpr, bool, error) {
	var out []BoolExpr
	for i, e := range in {
		ne, err := t.boolx(e, ts, having)
		if err != nil {
			return nil, false, err
		}
		if ne != e {
			if out == nil {
				out = append([]BoolExpr(nil), in...)
			}
			out[i] = ne
		}
	}
	if out == nil {
		return in, false, nil
	}
	return out, true, nil
}

// itemNameErr is subNameErr for a select-list or Pred item that names
// a column: a plain column, or an aggregate over one (sum(x)). Other
// items (expressions, literals, stars, count(*)) name none here; an
// expression's columns are checked as it is typed.
func (t *typer) itemNameErr(it SelectItem, ts *tscope) error {
	if it.Ex != nil || it.IsLit || it.Star || it.Col.Name == "" {
		return nil
	}
	return t.colRef(it.Col, ts)
}

// itemType is a Pred item's type: a column's, or in HAVING an
// aggregate's result type.
func (t *typer) itemType(it SelectItem, ts *tscope, having bool) bytdb.ColType {
	if having && it.Agg != AggNone {
		var arg bytdb.ColType
		if !it.Star {
			arg = t.aggColType(it, ts)
		}
		return t.aggType(it.Agg, it.Star, arg, it.Col)
	}
	if it.Ex != nil || it.IsLit || it.Star {
		return ""
	}
	return ts.colType(it.Col)
}

// pred types a lowered comparison leaf.
func (t *typer) pred(n *Pred, ts *tscope, having bool) (BoolExpr, error) {
	if err := t.itemNameErr(n.Item, ts); err != nil {
		return nil, err
	}
	if n.RItem != nil {
		if err := t.itemNameErr(*n.RItem, ts); err != nil {
			return nil, err
		}
	}
	if patternOp(n.Op) && n.RItem == nil {
		return t.bytePatternPred(n, ts, having)
	}
	if !orderingOp(n.Op) {
		return n, nil // IS NULL, patterns, jsonb operators: not typed here
	}
	lt := t.itemType(n.Item, ts, having)
	if c, ok, err := t.arrayPred(n, lt, ts, having); ok || err != nil {
		return c, err
	}
	if n.RItem != nil {
		rt := t.itemType(*n.RItem, ts, having)
		if !concrete(lt) || !concrete(rt) {
			return n, nil
		}
		l, r, err := t.cmpPair(n.Op, itemToExpr(n.Item), lt, itemToExpr(*n.RItem), rt)
		if err != nil {
			return nil, err
		}
		if _, lc := l.(*ExCast); lc {
			return &Cond{Ex: &ExCmp{Op: n.Op, L: l, R: r}}, nil
		}
		if _, rc := r.(*ExCast); rc {
			return &Cond{Ex: &ExCmp{Op: n.Op, L: l, R: r}}, nil
		}
		return n, nil
	}
	if !concrete(lt) {
		return n, nil
	}
	switch v := n.Val.(type) {
	case nil:
		return n, nil
	case Param:
		if t.note != nil {
			t.note(v, lt)
		}
		return n, nil
	}
	vt := litStaticType(n.Val, "")
	if vt == tyUnknown {
		cv, err := t.coerceLit(n.Val, lt)
		if err != nil {
			return nil, err
		}
		if sameValue(cv, n.Val) {
			return n, nil
		}
		c := *n
		c.Val = cv
		return &c, nil
	}
	if err := compatible(opText(n.Op), lt, vt, n.Bound); err != nil {
		return nil, err
	}
	return n, nil
}

// arrayPred lowers a text[] ordering leaf (v < '{b}', v >= w) to a Cond
// over the typed comparison, which compares order-preserving keys
// (array_order.go, N-139). A Pred would compare the literals' text, and
// could push into a scan whose stored order is that text. ok is false
// when the leaf is not one (it is then typed as before); HAVING leaves,
// whose items may be aggregates, are left alone.
func (t *typer) arrayPred(n *Pred, lt bytdb.ColType, ts *tscope, having bool) (BoolExpr, bool, error) {
	if having || lt == "" {
		return nil, false, nil
	}
	var r Expr
	var rt bytdb.ColType
	if n.RItem != nil {
		r, rt = itemToExpr(*n.RItem), t.itemType(*n.RItem, ts, having)
	} else {
		if n.Val == nil {
			return nil, false, nil // v < NULL is NULL either way
		}
		r, rt = &ExLit{Val: n.Val, Bound: n.Bound}, litStaticType(n.Val, "")
		if _, isParam := n.Val.(Param); isParam {
			rt = tyUnknown
		}
	}
	if !arrayOrdered(n.Op, lt, rt) {
		return nil, false, nil
	}
	ex, _, err := t.expr(&ExCmp{Op: n.Op, L: itemToExpr(n.Item), R: r}, ts)
	if err != nil {
		return nil, true, err
	}
	return &Cond{Ex: ex}, true, nil
}

// foldCastPred turns col <op> 'literal'::type (either way round) into
// a Pred leaf carrying the cast's value, when the cast's type is the
// column's own type and the value can bound a key (litFits). The parser
// lowers only a bare literal to a Pred; a cast stays a Cond the planner
// cannot push, so WHERE id = '…'::uuid — the usual way to write a typed
// literal in Postgres, and what ORMs emit as $1::uuid — was a full scan
// while WHERE id = '…' was a point get (deep-look D-37). The cast is
// evaluated once here; its value is the column's runtime form, which
// both the planner (litFits) and the residual comparison take as is.
// Anything else, including a cast that fails (its error stays with the
// executor, as before), returns nil.
//
// D-37 folded timestamp, date and uuid casts only, so WHERE id = 5::int4,
// name = 'a'::text and price = 9.99::numeric were still full scans
// (NP-44). Every type litFits admits now folds. The fold cannot change
// an answer: the Cond's ExCmp and the Pred both decide through
// checkPred, the column value is the same row value either way, and the
// right operand is the very value the cast evaluates to. Typing runs
// once per execution (typeStatement), so a cast that reads session
// state ('now'::timestamp, 'pg_class'::regclass, a time zone) is
// evaluated in the execution it serves, as the Cond would be.
func (t *typer) foldCastPred(ex Expr, ts *tscope) *Pred {
	cmp, ok := ex.(*ExCmp)
	if !ok || !orderingOp(cmp.Op) {
		return nil
	}
	col, lit, op := cmp.L, cmp.R, cmp.Op
	if _, isCol := col.(*ExCol); !isCol {
		if !flippable(op) {
			return nil
		}
		col, lit, op = cmp.R, cmp.L, flip(op)
	}
	c, ok := col.(*ExCol)
	if !ok {
		return nil
	}
	cast, ok := lit.(*ExCast)
	if !ok {
		return nil
	}
	l, ok := cast.E.(*ExLit)
	if !ok || l.Val == nil {
		return nil
	}
	if _, isParam := l.Val.(Param); isParam {
		return nil
	}
	to := castColType(cast.Type)
	if !foldAllCasts && !bytdb.IsTimestamp(to) && to != bytdb.TDate && to != bytdb.TUUID {
		return nil // the D-37 set only: the reference NP-44's tests compare against
	}
	// The column must be of the cast's type, or of the other timestamp
	// kind: ts < '...'::timestamptz over a timestamp column compares
	// the same microseconds (N-124), as Postgres's cross-type datetime
	// operators let an index serve it.
	if _, ct, err := t.expr(c, ts); err != nil || (ct != to && !(bytdb.IsTimestamp(ct) && bytdb.IsTimestamp(to))) {
		return nil
	}
	v, err := castValFrom(&exEnv{d: t.d}, l.Val, cast.From, cast.Type)
	if err != nil || v == nil || !litFits(v, to) {
		return nil
	}
	return &Pred{Item: SelectItem{Col: c.Col}, Op: op, Val: v}
}

// foldAllCasts lets foldCastPred fold every pushable type. Tests turn it
// off to compare a folded predicate's answers with the Cond's (NP-44).
var foldAllCasts = true

// keyOp reports jsonb's key-existence operators (?, ?|, ?&), whose
// right operand is a key (text) or a key list (text[]), not a jsonb.
func keyOp(op PredOp) bool {
	switch op {
	case OpKeyExists, OpKeyExistsAny, OpKeyExistsAll:
		return true
	}
	return false
}

// patternOp reports whether op is one of the LIKE or regex operators.
func patternOp(op PredOp) bool {
	switch op {
	case OpLike, OpNotLike, OpILike, OpNotILike, OpRegex, OpNotRegex, OpRegexI, OpNotRegexI:
		return true
	}
	return false
}

// patternPair types a pattern match with a bytea operand (N-096).
// Postgres has bytea LIKE and NOT LIKE (bytealike, byteanlike) and no
// bytea ILIKE or regex operator, so those, and a bytea against a typed
// non-bytea operand, are refused at prepare time as Postgres refuses
// them (bytdb failed only once a row reached the match). An untyped
// literal, NULL or placeholder beside a bytea reads as bytea, so
// b LIKE '\x01%' matches bytes, not hex text. Other operand types are
// left alone: text patterns are typed by the evaluator as before.
func (t *typer) patternPair(op PredOp, l Expr, lt bytdb.ColType, r Expr, rt bytdb.ColType) (Expr, Expr, error) {
	if lt != bytdb.TBytes && rt != bytdb.TBytes {
		return l, r, nil
	}
	untyped := func(t bytdb.ColType) bool { return t == tyUnknown || t == tyNull }
	if op != OpLike && op != OpNotLike ||
		(lt != bytdb.TBytes && !untyped(lt) && concrete(lt)) ||
		(rt != bytdb.TBytes && !untyped(rt) && concrete(rt)) {
		return nil, nil, noOperator(opText(op), lt, rt)
	}
	var err error
	if untyped(lt) {
		if l, err = t.byteaOperand(l); err != nil {
			return nil, nil, err
		}
	}
	if untyped(rt) {
		if r, err = t.byteaOperand(r); err != nil {
			return nil, nil, err
		}
	}
	return l, r, nil
}

// bytePatternPred is patternPair for a WHERE leaf: a bytea column
// against a literal or placeholder pattern. The literal is read as
// bytea input once, here; a placeholder is noted as bytea.
func (t *typer) bytePatternPred(n *Pred, ts *tscope, having bool) (BoolExpr, error) {
	lt := t.itemType(n.Item, ts, having)
	if lt != bytdb.TBytes {
		return n, nil
	}
	vt := tyNull
	if n.Val != nil {
		vt = litStaticType(n.Val, "")
	}
	if _, isParam := n.Val.(Param); isParam {
		vt = tyUnknown
	}
	if n.Op != OpLike && n.Op != OpNotLike || (vt != tyUnknown && vt != tyNull && vt != bytdb.TBytes) {
		return nil, noOperator(opText(n.Op), lt, vt)
	}
	switch v := n.Val.(type) {
	case Param:
		if t.note != nil {
			t.note(v, bytdb.TBytes)
		}
	case string:
		cv, err := t.coerceLit(v, bytdb.TBytes)
		if err != nil {
			return nil, err
		}
		c := *n
		c.Val = cv
		return &c, nil
	}
	return n, nil
}

// orderingOp reports whether op is one of the six comparisons.
func orderingOp(op PredOp) bool {
	switch op {
	case OpEQ, OpNE, OpLT, OpLE, OpGT, OpGE:
		return true
	}
	return false
}

// compatible reports whether two concrete types can meet in a
// comparison without a conversion the pass would insert, refusing the
// pairings Postgres has no operator for. A few pairings Postgres
// refuses stay accepted on purpose: an integer against a date or
// timestamp (the runtime value is the day or microsecond count, and
// embedded callers bind those), bytea against uuid (a uuid's runtime
// value is its 16 bytes, and that is how pgx's binary format and Go's
// [16]byte bind one), and jsonb or text[] against text (their runtime
// value is the canonical text; a jsonb's is a bytdb.JSONB since N-099,
// and compareVals reads the text side as jsonb text).
//
// The integer allowance applies only when bound is set, that is when
// the integer is a value a placeholder was bound to (ExLit.Bound,
// Pred.Bound): an embedded caller's day or microsecond count. An integer
// written in the SQL, or any integer expression, is refused as Postgres
// refuses it: now() > 5 is 42883 (N-080; it was true).
func compatible(op string, l, r bytdb.ColType, bound bool) error {
	if l == r || (numericType(l) && numericType(r)) || (temporalType(l) && temporalType(r)) {
		return nil
	}
	if bound && ((l == bytdb.TInt && temporalType(r)) || (r == bytdb.TInt && temporalType(l))) {
		return nil
	}
	if (l == bytdb.TUUID && r == bytdb.TBytes) || (l == bytdb.TBytes && r == bytdb.TUUID) {
		return nil
	}
	if bitType(l) && bitType(r) {
		return nil // bit and bit varying compare (and convert) freely
	}
	textual := func(t bytdb.ColType) bool {
		return t == bytdb.TString || t == bytdb.TJSONB || t == bytdb.TTextArray
	}
	if textual(l) && textual(r) {
		return nil
	}
	return noOperator(op, l, r)
}

// boundLit reports whether e is a value a placeholder was bound to
// (ExLit.Bound).
func boundLit(e Expr) bool {
	l, ok := e.(*ExLit)
	return ok && l.Bound
}

// cmpPair reconciles the two operands of a comparison: an untyped
// literal takes the other side's type, a date facing a timestamp is cast
// to one, and impossible pairings are refused.
func (t *typer) cmpPair(op PredOp, l Expr, lt bytdb.ColType, r Expr, rt bytdb.ColType) (Expr, Expr, error) {
	switch {
	case lt == "" || rt == "" || lt == tyNull || rt == tyNull:
		return l, r, nil
	case lt == tyUnknown && rt == tyUnknown:
		return l, r, nil // two untyped literals compare as text
	case lt == tyUnknown:
		nl, err := t.coerceTo(l, rt)
		return nl, r, err
	case rt == tyUnknown:
		nr, err := t.coerceTo(r, lt)
		return l, nr, err
	}
	if lt == bytdb.TDate && bytdb.IsTimestamp(rt) {
		return dateToTimestamp(l, rt), r, nil
	}
	// citext against text resolves to text = text in Postgres (the
	// citext -> text cast is implicit; there is no citext = text), so the
	// comparison is case-sensitive: cast the citext side to text.
	if lt == bytdb.TCIText && rt == bytdb.TString {
		return &ExCast{E: l, Type: "text", From: lt}, r, nil
	}
	if lt == bytdb.TString && rt == bytdb.TCIText {
		return l, &ExCast{E: r, Type: "text", From: rt}, nil
	}
	if bytdb.IsTimestamp(lt) && rt == bytdb.TDate {
		return l, dateToTimestamp(r, lt), nil
	}
	if err := compatible(opText(op), lt, rt, boundLit(l) || boundLit(r)); err != nil {
		return nil, nil, err
	}
	return l, r, nil
}

// sharedOperand reconciles an operand compared against several others
// — x in x IN (list), x op ANY (ARRAY[...]), a CASE operand against its
// WHEN values — before each comparison is typed. cmpPair may convert
// either side of one comparison, but x is evaluated once and shared, so
// the conversions that touch the left side are decided here, for all
// comparisons at once, and cmpPair then only ever converts the other
// side (NP-25):
//
//   - an untyped x takes the common type of the concrete comparands
//     ('2024-01-02' IN (d) is a date comparison; left as text it met
//     the date's day count and failed with "text = int");
//   - a date x facing any timestamp becomes a timestamp (d IN (ts)
//     compared a day count with microseconds and was always false);
//   - a citext x facing any text becomes text, as cmpPair would cast it
//     for a single comparison (citext = text is text = text).
//
// When the comparands' types cannot be unified, x is left untyped as
// before and each comparison judges it at run time.
func (t *typer) sharedOperand(x Expr, xt bytdb.ColType, ets []bytdb.ColType) (Expr, bytdb.ColType, error) {
	switch xt {
	case tyUnknown:
		ct, err := unifyTypes("IN", ets)
		if err != nil || !concrete(ct) {
			return x, xt, nil
		}
		nx, err := t.coerceTo(x, ct)
		if err != nil {
			return nil, "", err
		}
		return nx, ct, nil
	case bytdb.TDate:
		// The kind follows the comparands: timestamptz if any is one,
		// else timestamp (N-124). Both are the same microseconds.
		if slices.Contains(ets, bytdb.TTimestamp) {
			return dateToTimestamp(x, bytdb.TTimestamp), bytdb.TTimestamp, nil
		}
		if slices.Contains(ets, bytdb.TTimestampNTZ) {
			return dateToTimestamp(x, bytdb.TTimestampNTZ), bytdb.TTimestampNTZ, nil
		}
	case bytdb.TCIText:
		if slices.Contains(ets, bytdb.TString) {
			return &ExCast{E: x, Type: "text", From: xt}, bytdb.TString, nil
		}
	}
	return x, xt, nil
}

// between types E [NOT] BETWEEN [SYMMETRIC] Lo AND Hi as its two
// comparisons, E >= Lo and E <= Hi, each resolved by cmpPair exactly as
// the desugared ExCmp pair would be (SYMMETRIC's reversed pair compares
// the same operands, so it needs nothing more).
//
// cmpPair may convert either side of a comparison. A bound's conversion
// simply replaces the bound. E's cannot replace E, since the two
// comparisons may convert it differently (a date E against a timestamp
// Lo and a date Hi), and wrapping E in a cast per bound would evaluate
// it twice, so each is recorded as a cast template (LoConv/HiConv) that
// evaluation applies to E's one value. An untyped E (a CASE whose
// branches are all literals) takes the first concrete bound type up
// front, once, as the first comparison would have pushed it.
func (t *typer) between(n *ExBetween, ts *tscope) (Expr, bytdb.ColType, error) {
	e, et, err := t.expr(n.E, ts)
	if err != nil {
		return nil, "", err
	}
	lo, lt, err := t.expr(n.Lo, ts)
	if err != nil {
		return nil, "", err
	}
	hi, ht, err := t.expr(n.Hi, ts)
	if err != nil {
		return nil, "", err
	}
	if et == tyUnknown {
		for _, bt := range []bytdb.ColType{lt, ht} {
			if concrete(bt) {
				if e, err = t.coerceTo(e, bt); err != nil {
					return nil, "", err
				}
				et = bt
				break
			}
		}
	}
	eLo, lo, err := t.cmpPair(OpGE, e, et, lo, lt)
	if err != nil {
		return nil, "", err
	}
	eHi, hi, err := t.cmpPair(OpLE, e, et, hi, ht)
	if err != nil {
		return nil, "", err
	}
	loConv, okLo := convTemplate(e, eLo)
	hiConv, okHi := convTemplate(e, eHi)
	if !okLo || !okHi {
		// A conversion other than a cast over E — cmpPair folds a date
		// literal straight into a timestamp literal. E is then a
		// literal, which is free to duplicate, so fall back to the
		// desugared comparisons over the converted forms.
		return betweenDesugared(eLo, eHi, lo, hi, n.Not, n.Sym), bytdb.TBool, nil
	}
	if e == n.E && lo == n.Lo && hi == n.Hi && loConv == nil && hiConv == nil && n.LoConv == nil && n.HiConv == nil {
		return n, bytdb.TBool, nil
	}
	return &ExBetween{E: e, Lo: lo, Hi: hi, Not: n.Not, Sym: n.Sym, LoConv: loConv, HiConv: hiConv}, bytdb.TBool, nil
}

// convTemplate describes how cmpPair converted e into conv: not at all
// (nil), or by a cast wrapped directly around e, returned with its E
// cleared so it can be applied to a value. ok is false for any other
// rewrite.
func convTemplate(e, conv Expr) (*ExCast, bool) {
	if conv == e {
		return nil, true
	}
	if c, ok := conv.(*ExCast); ok && c.E == e {
		tmpl := *c
		tmpl.E = nil
		return &tmpl, true
	}
	return nil, false
}

// betweenDesugared spells a typed BETWEEN as its comparisons, with eLo
// and eHi the operand as converted for each bound (see typer.between).
// Only used when the operand is a literal, so the repetition is cheap.
func betweenDesugared(eLo, eHi, lo, hi Expr, not, sym bool) Expr {
	in := &ExAnd{Exprs: []Expr{&ExCmp{Op: OpGE, L: eLo, R: lo}, &ExCmp{Op: OpLE, L: eHi, R: hi}}}
	var out Expr = in
	if sym {
		out = &ExOr{Exprs: []Expr{in,
			&ExAnd{Exprs: []Expr{&ExCmp{Op: OpGE, L: eHi, R: hi}, &ExCmp{Op: OpLE, L: eLo, R: lo}}}}}
	}
	if not {
		out = &ExNot{E: out}
	}
	return out
}

// dateToTimestamp casts a date-typed expression to timestamp kind kind
// (TTimestamp or TTimestampNTZ), so it compares in microseconds, not
// days. The value is the date's midnight either way; the kind is the
// static type the result carries (N-124). A literal converts here, once.
func dateToTimestamp(e Expr, kind bytdb.ColType) Expr {
	name := "timestamptz"
	if kind == bytdb.TTimestampNTZ {
		name = "timestamp"
	}
	if lit, ok := e.(*ExLit); ok {
		if days, ok := lit.Val.(int64); ok {
			return &ExLit{Val: bytdb.DateToTimestamp(days), Name: lit.Name, Typ: castColType(name)}
		}
	}
	return &ExCast{E: e, Type: name, From: bytdb.TDate}
}

// coerceTo converts an untyped expression to type ct: a string or
// time.Time literal parses as ct's input syntax; a placeholder
// (Describe) records ct as its type; CASE and COALESCE push the type
// into their branches. Anything else is left for the executor.
func (t *typer) coerceTo(e Expr, ct bytdb.ColType) (Expr, error) {
	if !concrete(ct) {
		return e, nil
	}
	switch n := e.(type) {
	case *ExLit:
		if p, ok := n.Val.(Param); ok {
			if t.note != nil {
				t.note(p, ct)
			}
			return e, nil
		}
		if litStaticType(n.Val, n.Typ) != tyUnknown {
			return e, nil
		}
		if ct == bytdb.TString {
			return e, nil
		}
		cv, err := t.coerceLit(n.Val, ct)
		if err != nil {
			return nil, err
		}
		return &ExLit{Val: cv, Name: n.Name, Typ: ct}, nil
	case *ExCase:
		c := *n
		changed := false
		whens := append([]ExWhen(nil), n.Whens...)
		for i, w := range n.Whens {
			th, err := t.coerceTo(w.Then, ct)
			if err != nil {
				return nil, err
			}
			if th != w.Then {
				whens[i].Then, changed = th, true
			}
		}
		if n.Else != nil {
			el, err := t.coerceTo(n.Else, ct)
			if err != nil {
				return nil, err
			}
			if el != n.Else {
				c.Else, changed = el, true
			}
		}
		if !changed {
			return e, nil
		}
		c.Whens = whens
		return &c, nil
	case *ExFunc:
		if n.Name != "coalesce" && n.Name != "greatest" && n.Name != "least" && n.Name != "nullif" {
			return e, nil
		}
		args, changed := n.Args, false
		for i, a := range n.Args {
			na, err := t.coerceTo(a, ct)
			if err != nil {
				return nil, err
			}
			if na != a {
				if !changed {
					args = append([]Expr(nil), n.Args...)
				}
				args[i], changed = na, true
			}
		}
		if !changed {
			return e, nil
		}
		return &ExFunc{Name: n.Name, Args: args}, nil
	}
	return e, nil
}

// litStaticType is a literal value's type for the pass: strings and
// time.Time are untyped (they adapt to context), NULL is tyNull, a
// placeholder is untyped, and a literal the pass already converted
// carries its type in typ.
func litStaticType(v any, typ bytdb.ColType) bytdb.ColType {
	if typ != "" {
		return typ
	}
	switch v.(type) {
	case nil:
		return tyNull
	case string, Param:
		return tyUnknown
	}
	if isTimeValue(v) {
		return tyUnknown
	}
	return litType(v)
}

func isTimeValue(v any) bool {
	_, ok := v.(time.Time)
	return ok
}

// --- expressions ---

// expr types one expression, returning it (rebuilt only if something
// under it changed) and its static type.
func (t *typer) expr(e Expr, ts *tscope) (Expr, bytdb.ColType, error) {
	switch n := e.(type) {
	case nil:
		return nil, "", nil
	case *ExLit:
		return n, litStaticType(n.Val, n.Typ), nil
	case *exRow:
		return nil, "", errRowConstructor()
	case *ExCol:
		if err := t.colRef(n.Col, ts); err != nil {
			return nil, "", err
		}
		return n, ts.colType(n.Col), nil
	case *ExCmp:
		l, lt, err := t.expr(n.L, ts)
		if err != nil {
			return nil, "", err
		}
		r, rt, err := t.expr(n.R, ts)
		if err != nil {
			return nil, "", err
		}
		if orderingOp(n.Op) {
			if l, r, err = t.cmpPair(n.Op, l, lt, r, rt); err != nil {
				return nil, "", err
			}
			// text[] < text[] compares element by element (N-139): both
			// sides become order-preserving keys (array_order.go).
			if arrayOrdered(n.Op, lt, rt) {
				l, r = arrayKeyOf(l), arrayKeyOf(r)
			}
		} else if patternOp(n.Op) {
			if l, r, err = t.patternPair(n.Op, l, lt, r, rt); err != nil {
				return nil, "", err
			}
		} else if keyOp(n.Op) && (rt == tyUnknown || rt == tyNull) {
			// jsonb ? text, ?| text[], ?& text[]: an untyped right side
			// (a placeholder, a quoted literal) takes the key type, so
			// Describe reports it as Postgres does (N-131; the WHERE-leaf
			// form is inferPredParams).
			kt := bytdb.ColType(bytdb.TString)
			if n.Op != OpKeyExists {
				kt = bytdb.TTextArray
			}
			if r, err = t.coerceTo(r, kt); err != nil {
				return nil, "", err
			}
		}
		if l == n.L && r == n.R {
			return n, bytdb.TBool, nil
		}
		return &ExCmp{Op: n.Op, L: l, R: r}, bytdb.TBool, nil
	case *ExBetween:
		return t.between(n, ts)
	case *ExDistinct:
		// Types as the one comparison it makes: the CASE it was lowered
		// to compared its operands with = / <> under the same rules.
		l, lt, err := t.expr(n.L, ts)
		if err != nil {
			return nil, "", err
		}
		r, rt, err := t.expr(n.R, ts)
		if err != nil {
			return nil, "", err
		}
		op := OpNE
		if n.Not {
			op = OpEQ
		}
		if l, r, err = t.cmpPair(op, l, lt, r, rt); err != nil {
			return nil, "", err
		}
		if l == n.L && r == n.R {
			return n, bytdb.TBool, nil
		}
		return &ExDistinct{L: l, R: r, Not: n.Not}, bytdb.TBool, nil
	case *ExAny:
		return t.anyAll(n, ts)
	case *ExIn:
		return t.in(n, ts)
	case *ExIsNull:
		sub, _, err := t.expr(n.E, ts)
		if err != nil {
			return nil, "", err
		}
		if sub == n.E {
			return n, bytdb.TBool, nil
		}
		return &ExIsNull{E: sub, Not: n.Not}, bytdb.TBool, nil
	case *ExAnd:
		exprs, changed, err := t.exprs(n.Exprs, ts)
		if err != nil {
			return nil, "", err
		}
		if !changed {
			return n, bytdb.TBool, nil
		}
		return &ExAnd{Exprs: exprs}, bytdb.TBool, nil
	case *ExOr:
		exprs, changed, err := t.exprs(n.Exprs, ts)
		if err != nil {
			return nil, "", err
		}
		if !changed {
			return n, bytdb.TBool, nil
		}
		return &ExOr{Exprs: exprs}, bytdb.TBool, nil
	case *ExNot:
		sub, _, err := t.expr(n.E, ts)
		if err != nil {
			return nil, "", err
		}
		if sub == n.E {
			return n, bytdb.TBool, nil
		}
		return &ExNot{E: sub}, bytdb.TBool, nil
	case *ExCase:
		return t.caseExpr(n, ts)
	case *ExFunc:
		return t.funcExpr(n, ts)
	case *ExCast:
		sub, st, err := t.expr(n.E, ts)
		if err != nil {
			return nil, "", err
		}
		to := castColType(n.Type)
		// $1::type describes $1 as the cast's type, except under a reg*
		// cast (N-092). A reg* value has two text forms, a name and an
		// oid, and bytdb's reg* types are bigint underneath, so
		// describing $1 as bigint made the server refuse a bound name
		// ($1::regtype with 'integer': 22P02 bad integer parameter).
		// Postgres describes it as the reg* type, which drivers have no
		// codec for, so they send each value's own text form: a string
		// as is, 23 as "23". Leaving $1 untyped (OID 0, deep-look D-25)
		// gets drivers to do the same here, and regIn reads either form.
		if st == tyUnknown && !regTypes[n.Type] {
			if lit, ok := sub.(*ExLit); ok {
				if p, ok := lit.Val.(Param); ok && t.note != nil && !strings.HasSuffix(n.Type, "[]") {
					t.note(p, to)
				}
			}
		}
		from := n.From
		if concrete(st) {
			from = st
		}
		if sub == n.E && from == n.From {
			return n, to, nil
		}
		return &ExCast{E: sub, Type: n.Type, From: from, Func: n.Func, SignFold: n.SignFold}, to, nil
	case *ExArith:
		return t.arith(n, ts)
	case *ExSub:
		t.inSub++
		sel, types, err := t.sel(n.Sel, ts)
		t.inSub--
		if err != nil {
			return nil, "", err
		}
		var typ bytdb.ColType
		if len(types) > 0 {
			typ = outputType(types[0])
		}
		if sel == n.Sel && typ == n.Typ {
			return n, typ, nil
		}
		return &ExSub{Sel: sel, Typ: typ}, typ, nil
	case *ExAgg:
		return t.aggCall(n, ts)
	case *exUpAgg:
		// A typed tree typed again: the stand-in keeps its call's type.
		// Its call's level is not known from here, so a frame around it
		// cannot settle its own call's level (N-164).
		t.noteUnsure()
		return n, n.typ, nil
	case *ExWindow:
		c := *n
		changed := false
		var argT, sepT bytdb.ColType // an aggregate window's argument and delimiter types
		for _, p := range []*Expr{&c.Arg, &c.Offset, &c.Default, &c.Sep, &c.Filter} {
			if *p == nil {
				continue
			}
			ne, ot, err := t.expr(*p, ts)
			if err != nil {
				return nil, "", err
			}
			switch p {
			case &c.Arg:
				argT = ot
			case &c.Sep:
				sepT = ot
			case &c.Filter:
				if concrete(ot) && ot != bytdb.TBool {
					return nil, "", serr.New("argument of FILTER must be type boolean, not type " + pgTypeName(ot))
				}
			}
			// The integer slots — LAG/LEAD's offset, NTH_VALUE's n and
			// ntile's bucket count (N-104) — read an untyped literal as
			// integer, as Postgres does: lag(v, '2') and ntile('3')
			// work there, and pgx's simple protocol sends a bound
			// integer as such a literal.
			if ot == tyUnknown && (p == &c.Offset || (p == &c.Arg && n.Win == WinNtile)) {
				if ne, err = t.coerceTo(ne, bytdb.TInt); err != nil {
					return nil, "", err
				}
			}
			// LAG/LEAD's default meets the value as Postgres's
			// anycompatible pair: an untyped literal takes the value's
			// type (lead(ts, 1, '2000-01-01') is a timestamp), and a date
			// beside a timestamp becomes one. The default used to reach
			// the result as a string or a day count, which the wire
			// refused as not matching the column's type (XX000, found
			// with N-124). c.Arg is typed first, so argT is known here.
			if p == &c.Default && concrete(argT) {
				switch {
				case ot == tyUnknown:
					if ne, err = t.coerceTo(ne, argT); err != nil {
						return nil, "", err
					}
				case ot == bytdb.TDate && bytdb.IsTimestamp(argT):
					ne = dateToTimestamp(ne, argT)
				}
			}
			if ne != *p {
				*p, changed = ne, true
			}
		}
		// An aggregate window takes the arguments its grouped form takes
		// (string_agg(int, ',') does not exist), checked here as the
		// grouped form is, before any row runs (N-104).
		if n.Agg != AggNone && n.Win == WinNone {
			if err := aggArgCheck(n.Agg, argT, sepT); err != nil {
				return nil, "", err
			}
		}
		part, pc, err := t.exprs(n.Partition, ts)
		if err != nil {
			return nil, "", err
		}
		if pc {
			c.Partition, changed = part, true
		}
		// The window's ORDER BY is typed like an aggregate's. It was
		// left out, so its expressions ran without the pass's decisions:
		// array_cat(a, b) there failed as an unknown function (found with
		// N-090), and tags || tags sorted by the arrays' joined text.
		var keyType bytdb.ColType // the first ORDER BY key's, for RANGE offsets
		if len(n.OrderBy) > 0 {
			order := slices.Clone(n.OrderBy)
			orderChanged := false
			for i := range order {
				e, et, err := t.expr(order[i].Ex, ts)
				if err != nil {
					return nil, "", err
				}
				if i == 0 {
					keyType = et
				}
				if e != order[i].Ex {
					order[i].Ex, orderChanged = e, true
				}
			}
			if orderChanged {
				c.OrderBy, changed = order, true
			}
		}
		// Frame offsets: an untyped literal reads as the offset's type,
		// as Postgres reads it: a ROWS or GROUPS count is bigint, a
		// RANGE distance the ORDER BY key's type (an interval for a date
		// or timestamp key). 'x' and '1' there were "frame starting
		// offset must be an integer", which is also what pgx's simple
		// protocol made of a bound integer (it sends '1').
		if n.Frame != nil {
			f := *n.Frame
			frameChanged := false
			for _, b := range []*FrameBound{&f.Start, &f.End} {
				if b.Offset == nil {
					continue
				}
				ne, ot, err := t.expr(b.Offset, ts)
				if err != nil {
					return nil, "", err
				}
				if ot == tyUnknown {
					target := bytdb.TInt
					if f.Mode == FrameRange && concrete(keyType) {
						target = keyType
						if bytdb.IsTimestamp(keyType) || keyType == bytdb.TDate {
							target = bytdb.TInterval
						}
					}
					if ne, err = t.coerceTo(ne, target); err != nil {
						return nil, "", err
					}
				}
				if ne != b.Offset {
					b.Offset, frameChanged = ne, true
				}
			}
			if frameChanged {
				c.Frame, changed = &f, true
			}
		}
		// The result type comes from the typed copy (NP-36): lag, lead
		// and the value functions return their argument's type, and an
		// aggregate window's depends on its argument, which typing may
		// have changed (a coerced literal, a numeric widening). With no
		// FROM there is no innermost scope, but a window over constants
		// still has a type (select lag(1) over () is bigint), so it is
		// typed against an empty scope rather than left unknown.
		sc := ts.innermost()
		if sc == nil {
			sc = &scope{}
		}
		typ := c.resultType(sc)
		if !changed {
			return n, typ, nil
		}
		return &c, typ, nil
	case *ExArray:
		return t.array(n, ts) // arraytype.go
	case *ExIndex:
		return t.subscript(n, ts) // subscript.go (N-097)
	}
	// Executor-internal nodes (group, accumulator and window references)
	// never reach the pass; anything else keeps its exprType typing.
	if sc := ts.innermost(); sc != nil {
		return e, exprType(sc, e), nil
	}
	return e, "", nil
}

// aggCall types an aggregate call: its parts, its result type, and the
// query level it belongs to (LevelsUp, N-105).
//
// A call whose parts hold a subquery opens a levelFrame while they are
// typed (N-164): Postgres counts the columns and calls read inside such a
// subquery toward the call's level, each adjusted by how deep it sits,
// so sum(t.n + (select t.k)) in a subquery over t's group is t's call,
// and sum(t.n + (select t2.y)) in one from t2 is the subquery's own. The
// frame sees every column and call the pass types inside the parts,
// counted from the call's own scope (outer_agg.go).
func (t *typer) aggCall(n *ExAgg, ts *tscope) (Expr, bytdb.ColType, error) {
	var fr *levelFrame
	if aggReadsSubquery(n) {
		fr = &levelFrame{base: ts, minVar: -1, minAgg: -1}
		t.frames = append(t.frames, fr)
		// Closed again before the level is worked out (the frames around
		// see the call, not its parts), and on every error return.
		defer t.dropFrame(fr)
	}
	var arg bytdb.ColType
	c := *n
	changed := false
	if n.Arg != nil {
		a, at, err := t.expr(n.Arg, ts)
		if err != nil {
			return nil, "", err
		}
		arg = at
		if a != n.Arg {
			c.Arg, changed = a, true
		}
	} else if !n.Star {
		if err := t.colRef(n.Col, ts); err != nil {
			return nil, "", err
		}
		arg = ts.colType(n.Col)
	}
	// The D-53 parts type like any expression; the delimiter and the
	// argument must fit the aggregate's one signature, and FILTER's
	// condition must be boolean.
	var sep bytdb.ColType
	if n.Sep != nil {
		e, st, err := t.expr(n.Sep, ts)
		if err != nil {
			return nil, "", err
		}
		sep = st
		if e != n.Sep {
			c.Sep, changed = e, true
		}
	}
	if err := aggArgCheck(n.Fn, arg, sep); err != nil {
		return nil, "", err
	}
	if n.Filter != nil {
		// FILTER is a clause this level may not aggregate in.
		prev, prevAt := t.noAgg, t.noAggAt
		t.noAgg, t.noAggAt = "FILTER", ts
		e, ft, err := t.expr(n.Filter, ts)
		t.noAgg, t.noAggAt = prev, prevAt
		if err != nil {
			return nil, "", err
		}
		if concrete(ft) && ft != bytdb.TBool {
			return nil, "", serr.New("argument of FILTER must be type boolean, not type " + pgTypeName(ft))
		}
		if e != n.Filter {
			c.Filter, changed = e, true
		}
	}
	if len(n.OrderBy) > 0 {
		order := slices.Clone(n.OrderBy)
		orderChanged := false
		for i := range order {
			e, _, err := t.expr(order[i].Ex, ts)
			if err != nil {
				return nil, "", err
			}
			if e != order[i].Ex {
				order[i].Ex, orderChanged = e, true
			}
		}
		if orderChanged {
			c.OrderBy, changed = order, true
		}
	}
	// Known bigint arguments: the typed argument, or the column.
	var int8 bool
	switch {
	case c.Arg != nil:
		int8 = int8Expr(ts.colLookup(), c.Arg)
	case !n.Star:
		int8 = int8Expr(ts.colLookup(), &ExCol{Col: n.Col})
	}
	typ := t.aggType(n.Fn, n.Star, sumArgType(n.Fn, arg, int8), n.Col)
	// The level the call belongs to (N-105, outer_agg.go). Recorded
	// on the node, with the type its stand-in will report, when it
	// is an enclosing query's: the core that owns it moves it there.
	lvl, held := aggLevel(&c, ts), -1
	if fr != nil {
		t.dropFrame(fr)
		lvl, held = fr.level()
		// The level counted what the subqueries in the parts read, which
		// the executor's own check (outerOnly) cannot see, and the hoist
		// must leave the call where it is when the level is in doubt
		// (some part went untyped, N-164).
		c.deepLevel, c.pinned, changed = true, fr.unsure && lvl > 0, true
	}
	if lvl != n.LevelsUp {
		c.LevelsUp, c.upTyp, changed = lvl, typ, true
	}
	// The frames around this call see it by its level, not what it
	// holds (Postgres's min_agglevel).
	t.noteAgg(c.LevelsUp, ts)
	// Where this level may not aggregate (WHERE, ON, FILTER), a call
	// of this level is refused; one of an enclosing level passes, to
	// be moved to its owner. The parser left both to this pass.
	if c.LevelsUp == 0 && t.noAggAt == ts {
		return nil, "", serr.New("aggregate functions are not allowed in " + t.noAgg)
	}
	if err := aggNesting(&c); err != nil {
		return nil, "", err
	}
	// The same refusal for a call of its own level held inside one of
	// its subqueries: sum((select sum(t.n))) over t.
	if held >= 0 && held == c.LevelsUp {
		return nil, "", errAggNested()
	}
	if c.LevelsUp > 0 {
		t.upAggs++
	}
	if !changed {
		return n, typ, nil
	}
	return &c, typ, nil
}

func (t *typer) exprs(in []Expr, ts *tscope) ([]Expr, bool, error) {
	var out []Expr
	for i, e := range in {
		ne, _, err := t.expr(e, ts)
		if err != nil {
			return nil, false, err
		}
		if ne != e {
			if out == nil {
				out = append([]Expr(nil), in...)
			}
			out[i] = ne
		}
	}
	if out == nil {
		return in, false, nil
	}
	return out, true, nil
}

// in types x [NOT] IN (list): x is reconciled with the whole list once
// (sharedOperand), then each element against it as cmpPair would type
// x = element — an untyped element takes x's type, a date element
// facing a timestamp x is cast to one, impossible pairings are refused.
func (t *typer) in(n *ExIn, ts *tscope) (Expr, bytdb.ColType, error) {
	x, xt, err := t.expr(n.E, ts)
	if err != nil {
		return nil, "", err
	}
	elems := make([]Expr, len(n.List))
	ets := make([]bytdb.ColType, len(n.List))
	for i, el := range n.List {
		if elems[i], ets[i], err = t.expr(el, ts); err != nil {
			return nil, "", err
		}
	}
	if x, xt, err = t.sharedOperand(x, xt, ets); err != nil {
		return nil, "", err
	}
	list := n.List
	changed := x != n.E
	listCopied := false
	for i, el := range n.List {
		ne, et := elems[i], ets[i]
		if xt == tyUnknown && concrete(et) {
			// '5' IN (1, 'a'::text): no common type; leave x to the runtime.
		} else if _, ne, err = t.cmpPair(OpEQ, x, xt, ne, et); err != nil {
			return nil, "", err
		}
		if ne != el {
			if !listCopied {
				list, listCopied = append([]Expr(nil), n.List...), true
			}
			list[i], changed = ne, true
		}
	}
	if !changed {
		return n, bytdb.TBool, nil
	}
	return &ExIn{E: x, List: list, Not: n.Not}, bytdb.TBool, nil
}

// anyAll types x op ANY|ALL (right): array elements, a subquery's
// column, or a '{...}' array literal take x's type.
func (t *typer) anyAll(n *ExAny, ts *tscope) (Expr, bytdb.ColType, error) {
	x, xt, err := t.expr(n.L, ts)
	if err != nil {
		return nil, "", err
	}
	r := n.R
	// An array cast (ARRAY[...]::uuid[], '{...}'::int[]) only annotates
	// the right side here; the elements are what get typed, so look
	// through it. (anyElements looks through it the same way.)
	right := n.R
	if c, ok := right.(*ExCast); ok && strings.HasSuffix(c.Type, "[]") {
		right = c.E
	}
	switch rn := right.(type) {
	case *ExArray:
		elems := rn.Elems
		changed := false
		typed := make([]Expr, len(rn.Elems))
		ets := make([]bytdb.ColType, len(rn.Elems))
		for i, el := range rn.Elems {
			if typed[i], ets[i], err = t.expr(el, ts); err != nil {
				return nil, "", err
			}
		}
		// x is shared by every element comparison: reconcile it with the
		// array's elements once (untyped, date vs timestamp, citext vs
		// text), as in IN (NP-25).
		if orderingOp(n.Op) {
			if x, xt, err = t.sharedOperand(x, xt, ets); err != nil {
				return nil, "", err
			}
		}
		for i, el := range rn.Elems {
			ne, et := typed[i], ets[i]
			if orderingOp(n.Op) && et == tyUnknown && concrete(xt) {
				if ne, err = t.coerceTo(ne, xt); err != nil {
					return nil, "", err
				}
			} else if orderingOp(n.Op) && bytdb.IsTimestamp(xt) && et == bytdb.TDate {
				ne = dateToTimestamp(ne, xt)
			}
			if ne != el {
				if !changed {
					elems = append([]Expr(nil), rn.Elems...)
				}
				elems[i], changed = ne, true
			}
		}
		if changed {
			r = &ExArray{Elems: elems}
		}
	case *ExSub:
		sub, _, err := t.expr(rn, ts)
		if err != nil {
			return nil, "", err
		}
		r = sub
		if et := sub.(*ExSub).Typ; orderingOp(n.Op) && xt == tyUnknown && concrete(et) {
			if x, err = t.coerceTo(x, et); err != nil {
				return nil, "", err
			}
		} else if xt == bytdb.TDate && bytdb.IsTimestamp(et) {
			x = dateToTimestamp(x, et)
		}
	default:
		// A '{...}' literal (or a bound string standing for one), with or
		// without an array cast: convert its elements to x's type once.
		inner := right
		ne, _, err := t.expr(inner, ts)
		if err != nil {
			return nil, "", err
		}
		if lit, ok := ne.(*ExLit); ok && orderingOp(n.Op) && concrete(xt) && xt != bytdb.TString {
			if s, ok := lit.Val.(string); ok {
				elems, err := parseArrayLiteral(s)
				if err != nil {
					return nil, "", err
				}
				for i, el := range elems {
					if elems[i], err = t.coerceLit(el, xt); err != nil {
						return nil, "", err
					}
				}
				r = &ExLit{Val: elems, Name: lit.Name}
				break
			}
		}
		if ne != inner {
			r = ne
		}
	}
	if x == n.L && r == n.R {
		return n, bytdb.TBool, nil
	}
	return &ExAny{Op: n.Op, L: x, R: r, All: n.All}, bytdb.TBool, nil
}

// caseExpr types CASE: with an operand, each WHEN value compares to it;
// the result type is the first typed branch's (numeric branches widen to
// float), and untyped branches convert to it.
func (t *typer) caseExpr(n *ExCase, ts *tscope) (Expr, bytdb.ColType, error) {
	c := *n
	changed := false
	var ot bytdb.ColType
	if n.Operand != nil {
		op, opt, err := t.expr(n.Operand, ts)
		if err != nil {
			return nil, "", err
		}
		ot = opt
		if op != n.Operand {
			c.Operand, changed = op, true
		}
	}
	whens := append([]ExWhen(nil), n.Whens...)
	var branchTypes []bytdb.ColType
	// With an operand, every WHEN value is compared to the one operand
	// value: type the WHEN values first so the operand can be
	// reconciled with all of them at once (sharedOperand) — a date
	// operand against a timestamp WHEN compared a day count with
	// microseconds, and an untyped operand never took the WHENs' type.
	whenEx := make([]Expr, len(n.Whens))
	whenTs := make([]bytdb.ColType, len(n.Whens))
	for i, w := range n.Whens {
		var err error
		if whenEx[i], whenTs[i], err = t.expr(w.When, ts); err != nil {
			return nil, "", err
		}
	}
	if n.Operand != nil {
		op, opt, err := t.sharedOperand(c.Operand, ot, whenTs)
		if err != nil {
			return nil, "", err
		}
		if op != c.Operand {
			c.Operand, ot, changed = op, opt, true
		}
	}
	for i, w := range n.Whens {
		wh, wt := whenEx[i], whenTs[i]
		if n.Operand != nil {
			if wt == tyUnknown && concrete(ot) {
				var err error
				if wh, err = t.coerceTo(wh, ot); err != nil {
					return nil, "", err
				}
			} else if concrete(ot) && concrete(wt) {
				if bytdb.IsTimestamp(ot) && wt == bytdb.TDate {
					wh = dateToTimestamp(wh, ot)
				} else if err := compatible("=", ot, wt, boundLit(wh)); err != nil {
					return nil, "", err
				}
			}
		}
		th, tt, err := t.expr(w.Then, ts)
		if err != nil {
			return nil, "", err
		}
		branchTypes = append(branchTypes, tt)
		if wh != w.When || th != w.Then {
			whens[i] = ExWhen{When: wh, Then: th}
			changed = true
		}
	}
	if n.Else != nil {
		el, et, err := t.expr(n.Else, ts)
		if err != nil {
			return nil, "", err
		}
		branchTypes = append(branchTypes, et)
		if el != n.Else {
			c.Else, changed = el, true
		}
	}
	rt, err := unifyTypes("CASE", branchTypes)
	if err != nil {
		return nil, "", err
	}
	// Branches of a compatible but different type are converted to the
	// result type here, so every row's value has the type the column
	// reports (an int branch beside a numeric one yields a numeric, a
	// date beside a timestamp a timestamp). branchTypes holds the WHEN
	// results in order, then ELSE's.
	if concrete(rt) {
		for i := range whens {
			if th := widenBranch(whens[i].Then, branchTypes[i], rt); th != whens[i].Then {
				whens[i].Then, changed = th, true
			}
		}
		if c.Else != nil {
			if el := widenBranch(c.Else, branchTypes[len(branchTypes)-1], rt); el != c.Else {
				c.Else, changed = el, true
			}
		}
	}
	if changed {
		c.Whens = whens
	}
	var out Expr = n
	if changed {
		out = &c
	}
	if concrete(rt) && rt != bytdb.TString {
		ne, err := t.coerceTo(out, rt)
		if err != nil {
			return nil, "", err
		}
		out = ne
	}
	if !concrete(rt) {
		rt = bytdb.TString
	}
	return out, rt, nil
}

// unifyTypes is the result type of branches that must agree (CASE,
// COALESCE, GREATEST, LEAST): the common type of the concrete ones, ""
// when none is concrete, or Postgres's "CASE types interval and text
// cannot be matched" when two have none (see commonType). construct
// names the expression in that message.
//
// It used to take the first concrete branch's type without looking at
// the rest, so COALESCE(NULL::interval, 'x'::text) typed as interval
// while evaluating to the string "x": justify_days over it panicked
// asserting an Interval, and a CASE mixing date and timestamp branches
// returned raw day counts in a timestamp column (NP-17). The caller
// converts the compatible branches with widenBranch.
func unifyTypes(construct string, ts []bytdb.ColType) (bytdb.ColType, error) {
	var out bytdb.ColType
	for _, t := range ts {
		if !concrete(t) {
			continue
		}
		if out == "" {
			out = t
			continue
		}
		u, ok := commonType(out, t)
		if !ok {
			return "", serr.New(construct + " types " + pgTypeName(out) + " and " +
				pgTypeName(t) + " cannot be matched")
		}
		out = u
	}
	return out, nil
}

// commonType is the type two branch types resolve to, Postgres's
// select_common_type over the implicit casts bytdb models: numerics
// widen (int < numeric < float), date widens to timestamp, a timestamp
// without time zone to timestamptz (tsKindOf, N-124), citext meets text
// as text, and bit meets bit varying as bit varying. Two pairs are
// kept as compatible() keeps them for comparisons, since bytdb's
// runtime values cannot tell them apart anyway: uuid with bytea, and
// the text-backed types (text, jsonb, text[]) with each other, which
// take the first branch's type as before. ok is false for every other
// pair.
func commonType(a, b bytdb.ColType) (bytdb.ColType, bool) {
	textual := func(t bytdb.ColType) bool {
		return t == bytdb.TString || t == bytdb.TJSONB || t == bytdb.TTextArray
	}
	switch {
	case a == b:
		return a, true
	case numericType(a) && numericType(b):
		return widerNumeric(a, b), true
	case temporalType(a) && temporalType(b):
		return tsKindOf(a, b), true
	case (a == bytdb.TCIText && b == bytdb.TString) || (a == bytdb.TString && b == bytdb.TCIText):
		return bytdb.TString, true
	case bitType(a) && bitType(b):
		return bytdb.TVarBit, true
	case (a == bytdb.TUUID && b == bytdb.TBytes) || (a == bytdb.TBytes && b == bytdb.TUUID):
		return a, true
	case textual(a) && textual(b):
		return a, true
	}
	return "", false
}

// widenBranch converts a branch of type from to the unified type to, by
// the implicit casts commonType allows: a numeric to a wider numeric,
// a date to a timestamp, citext to text. Anything else (untyped
// branches, which coerceTo handles, and the pairs whose runtime values
// already agree) is returned unchanged.
//
// A timestamp without time zone widening to timestamptz keeps its value
// (the session time zone is UTC) but is still cast, so that the
// branch's static type, which exprType reads back off the tree to
// describe the result, is the unified one (N-124).
func widenBranch(e Expr, from, to bytdb.ColType) Expr {
	if !concrete(from) || from == to {
		return e
	}
	switch {
	case from == bytdb.TDate && bytdb.IsTimestamp(to):
		return dateToTimestamp(e, to)
	case from == bytdb.TTimestampNTZ && to == bytdb.TTimestamp:
		return &ExCast{E: e, Type: "timestamptz", From: from}
	case numericType(from) && numericType(to):
		name := "numeric"
		if to == bytdb.TFloat {
			name = "float8"
		}
		return &ExCast{E: e, Type: name, From: from}
	case from == bytdb.TCIText && to == bytdb.TString:
		return &ExCast{E: e, Type: "text", From: from}
	}
	return e
}

// funcExpr types a function call's arguments and its result.
func (t *typer) funcExpr(n *ExFunc, ts *tscope) (Expr, bytdb.ColType, error) {
	e, typ, err := t.funcExprTyped(n, ts)
	if err != nil && strings.HasPrefix(err.Error(), "function ") && strings.Contains(err.Error(), ") does not exist") {
		// An argument column that does not resolve types as "" (colType
		// leaves the reason to the executor), and the call then failed
		// to match: `split_part('a.b', c.n, n)` with two n in scope was
		// 42883 "function split_part(unknown, text, ) does not exist".
		// Postgres reports the column first (42702 ambiguous, 42703
		// missing), as bytdb does for the same column outside a call
		// (N-136). Only a call already failing is affected.
		if cerr := ts.unresolvedIn(n.Args); cerr != nil {
			return nil, "", cerr
		}
	}
	return e, typ, err
}

// unresolvedInConds is unresolvedIn over a condition's expression leaves
// (Cond).
func (ts *tscope) unresolvedInConds(e BoolExpr) error {
	each := func(subs []BoolExpr) error {
		for _, sub := range subs {
			if err := ts.unresolvedInConds(sub); err != nil {
				return err
			}
		}
		return nil
	}
	switch n := e.(type) {
	case *Cond:
		return ts.unresolvedIn([]Expr{n.Ex})
	case *Not:
		return ts.unresolvedInConds(n.Expr)
	case *And:
		return each(n.Exprs)
	case *Or:
		return each(n.Exprs)
	}
	return nil
}

// unresolvedIn returns the resolution error of the first column in
// args that resolves in no scope, ambiguity included; nil when every
// column resolves. Subqueries are not entered: they type in their own
// scope.
func (ts *tscope) unresolvedIn(args []Expr) error {
	var found error
	for _, a := range args {
		walkExpr(a, func(e Expr) bool {
			c, ok := e.(*ExCol)
			if !ok || found != nil {
				return found == nil
			}
			var first error
			for s := ts; s != nil; s = s.outer {
				if s.sc == nil {
					continue
				}
				_, err := s.sc.resolve(c.Col)
				if err == nil {
					return false
				}
				if first == nil || strings.Contains(err.Error(), "ambiguous") {
					first = err
				}
				if strings.Contains(err.Error(), "ambiguous") {
					break // the innermost claim stands, as in resolveOuter
				}
			}
			found = first
			return false
		})
		if found != nil {
			return found
		}
	}
	return nil
}

// funcExprTyped types a function call (funcExpr without its column
// check).
func (t *typer) funcExprTyped(n *ExFunc, ts *tscope) (Expr, bytdb.ColType, error) {
	args := n.Args
	changed := false
	argTypes := make([]bytdb.ColType, len(n.Args))
	for i, a := range n.Args {
		na, at, err := t.expr(a, ts)
		if err != nil {
			return nil, "", err
		}
		argTypes[i] = at
		if na != a {
			if !changed {
				args = append([]Expr(nil), n.Args...)
			}
			args[i], changed = na, true
		}
	}
	// citext arguments reach functions as text (N-053): Postgres's
	// citext -> text cast is implicit, and every function here takes
	// text, not citext — except the polymorphic forms, which keep the
	// type (coalesce of citexts is citext). The cast is explicit in the
	// tree so evaluation hands the function a plain string.
	// Decided before citext arguments become text below: whether the
	// call resolves to the citext extension's case-insensitive version.
	ci := citextCall(n.Name, argTypes)
	switch n.Name {
	case "coalesce", "greatest", "least", "nullif", "pg_typeof":
	case "array", "exists":
		// ARRAY(SELECT ...) and EXISTS (SELECT ...) parse as calls whose
		// one argument is the subquery, and evaluation finds them by that
		// *ExSub. A citext column made the argument a cast, and the call
		// then failed as "function array does not exist". Neither is a
		// function taking text: ARRAY renders the column's values as
		// they are, and EXISTS ignores them.
	default:
		for i, at := range argTypes {
			if at != bytdb.TCIText {
				continue
			}
			if !changed {
				args = append([]Expr(nil), n.Args...)
			}
			args[i] = &ExCast{E: args[i], Type: "text", From: at}
			argTypes[i], changed = bytdb.TString, true
		}
	}
	if isArrayFunc(n.Name) {
		// array_cat, array_append, array_prepend, array_remove,
		// array_position, cardinality (N-090): polymorphic over the
		// array and element positions, typed in arrayfuncs.go.
		return t.arrayFunc(n, args, argTypes)
	}
	var typ bytdb.ColType
	switch n.Name {
	case "coalesce", "greatest", "least":
		var err error
		if typ, err = unifyTypes(strings.ToUpper(n.Name), argTypes); err != nil {
			return nil, "", err
		}
		// Typed arguments of a compatible but different type convert to
		// the common one (see caseExpr).
		if concrete(typ) {
			for i, a := range args {
				if na := widenBranch(a, argTypes[i], typ); na != a {
					if !changed {
						args = append([]Expr(nil), n.Args...)
					}
					args[i], changed = na, true
				}
			}
		}
		if concrete(typ) && typ != bytdb.TString {
			for i, a := range args {
				if argTypes[i] != tyUnknown {
					continue
				}
				na, err := t.coerceTo(a, typ)
				if err != nil {
					return nil, "", err
				}
				if na != a {
					if !changed {
						args = append([]Expr(nil), n.Args...)
					}
					args[i], changed = na, true
				}
			}
		}
		if !concrete(typ) {
			typ = bytdb.TString
		}
	case "nullif":
		if len(args) == 2 {
			l, r, err := t.cmpPair(OpEQ, args[0], argTypes[0], args[1], argTypes[1])
			if err != nil {
				return nil, "", err
			}
			if l != args[0] || r != args[1] {
				if !changed {
					args = append([]Expr(nil), n.Args...)
				}
				args[0], args[1], changed = l, r, true
			}
			typ = argTypes[0]
		}
		if !concrete(typ) {
			typ = bytdb.TString
		}
	case "exists":
		typ = bytdb.TBool
	case "pg_typeof":
		// The argument's static type is the answer, so the call folds to
		// it here; at run time a date is an int64 and could not tell.
		if len(argTypes) == 1 {
			name := "unknown"
			if concrete(argTypes[0]) {
				name = pgTypeName(argTypes[0])
			}
			if findAgg(args[0]) != AggNone || hasWindowExpr(args[0]) || exprHasSRF(args[0]) {
				// The argument has to stay: it is what makes the query
				// aggregate (or windowed), so pg_typeof(sum(x)) returns
				// one row, not one per input row. A set-returning call
				// is the same in reverse (N-155): it is what expands the
				// row, so pg_typeof(generate_series(1, 3)) returns three
				// rows; folded to a literal, the call vanished and one
				// row came back. The select-list SRF rewrite (srfSet)
				// finds the call inside pg_typeof~static as it would
				// inside any other function and steps it.
				return &ExFunc{Name: "pg_typeof" + staticSuffix, Args: []Expr{&ExLit{Val: name}, args[0]}}, bytdb.TString, nil
			}
			return &ExLit{Val: name, Name: "pg_typeof"}, bytdb.TString, nil
		}
		return nil, "", noFunc(n.Name, argTypes)
	case "to_hex":
		// to_hex(integer) and to_hex(bigint) differ for a negative value,
		// the two's complement at the argument's width: -1 is 'ffffffff'
		// as an integer and 'ffffffffffffffff' as a bigint. Every bytdb
		// integer is an int64 at run time, so the width comes from the
		// argument's form where Postgres would type it integer
		// (int4Shaped, encode.go): the integer variant then answers.
		if len(argTypes) != 1 || (argTypes[0] != bytdb.TInt && argTypes[0] != tyNull) {
			return nil, "", noFunc(n.Name, argTypes)
		}
		if int4Shaped(args[0], ts) {
			return &ExFunc{Name: "to_hex" + int4Suffix, Args: args}, bytdb.TString, nil
		}
		return &ExFunc{Name: "to_hex", Args: args}, bytdb.TString, nil
	case "lower", "upper":
		// Text in, text out: upper(1) is a type error, not NULL.
		if len(argTypes) != 1 || !textOrUnknown(argTypes[0]) {
			return nil, "", noFunc(n.Name, argTypes)
		}
		typ = bytdb.TString
	case "length", "char_length", "character_length":
		// length of a bit string is its bit count, which is the length
		// of its '0'/'1' text (N-053).
		if len(argTypes) != 1 || !(textOrUnknown(argTypes[0]) ||
			(n.Name == "length" && (argTypes[0] == bytdb.TBytes || bitType(argTypes[0])))) {
			return nil, "", noFunc(n.Name, argTypes)
		}
		typ = bytdb.TInt
	case "bit_length", "octet_length":
		// Over a bit string these count bits and bytes of the bits, not
		// of the '0'/'1' text that holds them: bit_length is length, and
		// octet_length is (length + 7) / 8 (N-053). Resolved here to an
		// internal variant (bit_length~bit, octet_length~bit), so no
		// function needs to know its argument's static type and the
		// column keeps the call's name (N-087).
		if len(argTypes) == 1 && bitType(argTypes[0]) {
			return &ExFunc{Name: n.Name + bitSuffix, Args: []Expr{args[0]}}, bytdb.TInt, nil
		}
		fallthrough
	default:
		if f, ok := scalarFuncs[n.Name]; ok {
			if len(args) < f.min || (f.max >= 0 && len(args) > f.max) {
				return nil, "", noFunc(n.Name, argTypes)
			}
			typ = f.ret
			if f.typ != nil {
				fc := &funcCall{name: n.Name, args: append([]Expr(nil), args...), types: append([]bytdb.ColType(nil), argTypes...)}
				var err error
				if typ, err = f.typ(fc); err != nil {
					return nil, "", err
				}
				if fc.changed {
					args, changed = fc.args, true
					// A placeholder the rule cast takes the cast's type, as
					// a placeholder under an explicit cast does: Describe
					// then reports pg_advisory_lock($1)'s $1 as bigint and
					// extract(year from $1)'s as a timestamp, so a client
					// binds a value of that type, not text.
					t.noteCastParams(fc.args, argTypes)
				}
				if fc.variant != "" {
					// The rule resolved the call to an internal overload
					// (extract of a date): the rewritten call names it, and
					// the variant's own rule has already been satisfied by
					// construction. The display name stays the base one.
					return &ExFunc{Name: fc.variant, Args: args}, typ, nil
				}
			}
			break
		}
		if !isKnownFunc(n.Name) {
			// A one-argument call named after a type that no function
			// claims is a cast: int8(x), date(ts), text(b). The cast is
			// typed from the call's own argument, as written, so a
			// placeholder under it is noted with the cast's type.
			if to, ok := funcStyleCast(n.Name, len(n.Args)); ok {
				return t.expr(&ExCast{E: n.Args[0], Type: to, Func: n.Name}, ts)
			}
			// Unknown at prepare time, as in Postgres, rather than at the
			// first row that evaluates the call (deep-look D-53).
			return nil, "", noFunc(n.Name, argTypes)
		}
		typ = funcTypes[n.Name]
	}
	if ci {
		return citextRewrite(n.Name, args), typ, nil
	}
	// greatest/least over text[] pick by element order (N-139): the
	// variant compares as array_cmp does (array_order.go).
	if typ == bytdb.TTextArray && (n.Name == "greatest" || n.Name == "least") {
		return &ExFunc{Name: n.Name + arrSuffix, Args: args}, typ, nil
	}
	if !changed {
		return n, typ, nil
	}
	return &ExFunc{Name: n.Name, Args: args}, typ, nil
}

// citextCall reports whether a call resolves to one of the citext
// extension's case-insensitive versions (N-068): strpos(citext,
// citext), replace(citext, citext, citext), split_part(citext, citext,
// int) and translate(citext, citext, text), and (N-074)
// regexp_match(citext, citext [, text]), regexp_replace(citext, citext,
// text [, text]) and regexp_split_to_array(citext, citext [, text]),
// and (N-077) the set-returning regexp_matches and
// regexp_split_to_table(citext, citext [, text]).
// regexp_replace's integer-start forms have no citext version, so a
// call with a fourth argument that is an integer is the text one.
// Postgres picks the citext
// version when at least one of its citext positions holds a citext and
// the rest hold citext or an untyped literal: text casts to citext only
// by assignment, so strpos(ci_col, text_col) is the text version, while
// strpos(ci_col, 'x') and strpos('x', ci_col) are citext's.
func citextCall(name string, types []bytdb.ColType) bool {
	var ciArgs int // the leading positions that are citext in the citext version
	switch name {
	case "strpos", "position", "translate":
		ciArgs = 2
	case "replace":
		ciArgs = 3
	case "split_part", "regexp_match", "regexp_split_to_array",
		"regexp_matches", "regexp_split_to_table": // the last two since N-077
		ciArgs = 2
	case "regexp_replace":
		if len(types) > 4 || (len(types) == 4 && types[3] == bytdb.TInt) {
			return false
		}
		ciArgs = 2
	default:
		return false
	}
	if len(types) < ciArgs {
		return false
	}
	seen := false
	for _, t := range types[:ciArgs] {
		switch t {
		case bytdb.TCIText:
			seen = true
		case tyUnknown, tyNull:
		default:
			return false
		}
	}
	return seen
}

// citextRewrite builds the citext version of a typed call, after its
// citext arguments were cast to text. strpos is written in plain
// functions, exactly as the extension defines it, so the call keeps its
// own name (and output column name):
//
//	strpos(a, b)        strpos(lower(a), lower(b))
//
// translate, replace and split_part go to their "~ci" evaluators
// (funcs.go), and the regexp functions to theirs (regexp_funcs.go),
// which add the 'i' flag as the extension does. translate is not
// spelled as its extension definition, translate(translate(s, lower(f),
// t), upper(f), t): that tree references s and t twice, so nesting it
// doubles the tree per level (NP-11). Every rewrite here must reference
// each argument exactly once.
func citextRewrite(name string, args []Expr) Expr {
	lower := func(e Expr) Expr { return &ExFunc{Name: "lower", Args: []Expr{e}} }
	switch name {
	case "strpos", "position":
		return &ExFunc{Name: name, Args: []Expr{lower(args[0]), lower(args[1])}}
	}
	return &ExFunc{Name: name + ciSuffix, Args: args}
}

// ciSuffix marks a citext version's internal function name (N-068).
// No identifier can contain '~', so a query cannot call one directly.
const ciSuffix = "~ci"

// bitSuffix marks bit_length's and octet_length's bit-string versions
// (funcs.go), which the typing pass resolves a call over a bit to.
const bitSuffix = "~bit"

// staticSuffix marks pg_typeof's internal version over an aggregate,
// window or set-returning argument (pg_typeof~static, sessinfo.go): the
// name is known statically, and the argument stays only to keep the
// query's shape.
const staticSuffix = "~static"

// byteaOperand types an untyped operand beside a bytea in || as bytea
// (N-095). A literal string is read as bytea input here; a placeholder
// (noted as bytea, so Describe reports it) and a NULL keep no static
// type of their own, so they are cast: the cast converts a text-bound
// placeholder's '\x02' to bytes at run time, and types the column.
func (t *typer) byteaOperand(e Expr) (Expr, error) {
	e, err := t.coerceTo(e, bytdb.TBytes)
	if err != nil {
		return nil, err
	}
	if lit, ok := e.(*ExLit); ok && lit.Typ == "" {
		switch lit.Val.(type) {
		case nil, Param:
			return &ExCast{E: e, Type: "bytea"}, nil
		}
	}
	return e, nil
}

// funcDisplayName is the name a call shows as, in its column name and
// in EXPLAIN: an internal variant's name ("name~suffix" — a citext
// version, replace~ci, or a type overload, extract~date) without its
// suffix, so the column is named as the call was written.
func funcDisplayName(name string) string {
	base, _, _ := strings.Cut(name, "~")
	return base
}

// arith types the binary operators: + - * / % and ||.
func (t *typer) arith(n *ExArith, ts *tscope) (Expr, bytdb.ColType, error) {
	l, lt, err := t.expr(n.L, ts)
	if err != nil {
		return nil, "", err
	}
	r, rt, err := t.expr(n.R, ts)
	if err != nil {
		return nil, "", err
	}
	if n.Fn != "" {
		// array_cat, array_append or array_prepend, typed before into
		// this node (N-090): its arguments follow the function's rules,
		// under which an untyped second argument may be an element.
		return t.arrayConcatCall(n, l, lt, r, rt)
	}
	// The jsonb-or-not decision for || and -, as the evaluator's
	// staticJSONB would make it per row: jsonb when either operand is
	// statically jsonb, plain when both have a concrete other type, and
	// left to run time when an operand's type is not known here.
	kind := n.Kind
	if n.Op == "||" || n.Op == "-" {
		switch {
		case lt == bytdb.TJSONB || rt == bytdb.TJSONB:
			kind = arithJSONB
		case concrete(lt) && concrete(rt):
			kind = arithPlain
		}
	}
	rebuilt := func(typ bytdb.ColType) (Expr, bytdb.ColType, error) {
		if l == n.L && r == n.R && kind == n.Kind {
			return n, typ, nil
		}
		return &ExArith{Op: n.Op, L: l, R: r, Kind: kind}, typ, nil
	}
	switch n.Op {
	case "->", "#>":
		return rebuilt(bytdb.TJSONB)
	case "->>", "#>>":
		return rebuilt(bytdb.TString)
	case "||":
		if lt == bytdb.TJSONB || rt == bytdb.TJSONB {
			return rebuilt(bytdb.TJSONB)
		}
		// bit || bit concatenates the bits (a varbit); an untyped literal
		// beside one is a bit string too (N-053). The runtime values are
		// '0'/'1' strings, so plain concatenation is the operator.
		if bitType(lt) || bitType(rt) {
			if lt == tyUnknown {
				if l, err = t.coerceTo(l, bytdb.TVarBit); err != nil {
					return nil, "", err
				}
				lt = bytdb.TVarBit
			}
			if rt == tyUnknown {
				if r, err = t.coerceTo(r, bytdb.TVarBit); err != nil {
					return nil, "", err
				}
				rt = bytdb.TVarBit
			}
			if bitType(lt) && bitType(rt) {
				kind = arithPlain
				return rebuilt(bytdb.TVarBit)
			}
		}
		// An array on either side makes || an array operator (N-088):
		// array_cat, array_append or array_prepend, never text
		// concatenation of the arrays' text.
		if arrayOperand(l, lt) || arrayOperand(r, rt) {
			return t.arrayConcat(n, l, lt, r, rt)
		}
		// bytea || bytea joins the bytes (byteacat, N-095); an untyped
		// literal (or NULL) beside a bytea reads as bytea input, as Postgres
		// resolves unknown || bytea ('\x01'::bytea || 'a' is \x0161).
		// Beside a typed text operand a bytea renders as its text form
		// instead (anynonarray || text, below), as in Postgres.
		if lt == bytdb.TBytes && (rt == tyUnknown || rt == tyNull) {
			if r, err = t.byteaOperand(r); err != nil {
				return nil, "", err
			}
			rt = bytdb.TBytes
		}
		if rt == bytdb.TBytes && (lt == tyUnknown || lt == tyNull) {
			if l, err = t.byteaOperand(l); err != nil {
				return nil, "", err
			}
			lt = bytdb.TBytes
		}
		if lt == bytdb.TBytes && rt == bytdb.TBytes {
			return rebuilt(bytdb.TBytes)
		}
		// citext concatenates as text, its implicit cast (N-053): the
		// cast below makes its operand a plain string.
		textish := func(t bytdb.ColType) bool { return !concrete(t) || t == bytdb.TString || t == bytdb.TCIText }
		if !textish(lt) && !textish(rt) {
			return nil, "", noOperator("||", lt, rt)
		}
		// A typed non-text operand renders as text by its type: a date
		// as 2024-02-29, not its day number (D-24).
		if concrete(lt) && lt != bytdb.TString {
			l = &ExCast{E: l, Type: "text", From: lt}
		}
		if concrete(rt) && rt != bytdb.TString {
			r = &ExCast{E: r, Type: "text", From: rt}
		}
		return rebuilt(bytdb.TString)
	}
	if n.Op == "-" && (lt == bytdb.TJSONB) {
		return rebuilt(bytdb.TJSONB)
	}
	if n.Op == "^" {
		var typ bytdb.ColType
		if l, r, typ, err = t.powArith(l, lt, r, rt); err != nil {
			return nil, "", err
		}
		return rebuilt(typ)
	}
	// An untyped literal operand takes the type Postgres's operator
	// resolution would give it beside its typed sibling:
	//
	//	sibling     op          literal reads as
	//	date        any         integer (date + '1'; Postgres finds that
	//	                        ambiguous, bytdb has always taken it)
	//	timestamp   +           interval  (now() + '1 day': timestamp +
	//	                        interval is the only + a timestamp has)
	//	timestamp   -           timestamp (now() - '2024-01-01' is an
	//	                        interval; same-type wins in Postgres)
	//	interval    + -         interval  ('1 day' + '1 hour')
	//	interval    * /         float8    (the scale factor)
	//	anything else           the sibling's own type
	if lt == tyUnknown && concrete(rt) {
		target := unknownArithTarget(rt, n.Op)
		if l, err = t.coerceTo(l, target); err != nil {
			return nil, "", err
		}
		lt = target
	}
	if rt == tyUnknown && concrete(lt) {
		target := unknownArithTarget(lt, n.Op)
		if r, err = t.coerceTo(r, target); err != nil {
			return nil, "", err
		}
		rt = target
	}
	// rebuiltKind is rebuilt with an operator kind the typing decided
	// (the interval operators, whose runtime operands are ambiguous; see
	// arithKind).
	rebuiltKind := func(k arithKind, typ bytdb.ColType) (Expr, bytdb.ColType, error) {
		kind = k
		return rebuilt(typ)
	}
	// timestamp - date and date - timestamp: Postgres casts the date to
	// the timestamp's kind (its midnight) and subtracts as timestamp_mi,
	// an interval. bytdb refused the pairing (found with N-124).
	if n.Op == "-" {
		if bytdb.IsTimestamp(lt) && rt == bytdb.TDate {
			r, rt = dateToTimestamp(r, lt), lt
		} else if lt == bytdb.TDate && bytdb.IsTimestamp(rt) {
			l, lt = dateToTimestamp(l, rt), rt
		}
	}
	switch {
	case !concrete(lt) || !concrete(rt):
		return rebuilt("")
	case lt == bytdb.TDate && rt == bytdb.TInt && (n.Op == "+" || n.Op == "-"):
		return rebuilt(bytdb.TDate)
	case lt == bytdb.TInt && rt == bytdb.TDate && n.Op == "+":
		return rebuilt(bytdb.TDate)
	case lt == bytdb.TDate && rt == bytdb.TDate && n.Op == "-":
		return rebuilt(bytdb.TInt)
	case bytdb.IsTimestamp(lt) && bytdb.IsTimestamp(rt) && n.Op == "-":
		// An interval of days and clock time, as Postgres's timestamp_mi
		// (N-053, plan Q8). Before bytdb had intervals this was the
		// difference in microseconds, a bigint. Mixed kinds subtract as
		// timestamptz, the same microseconds (N-124).
		return rebuiltKind(arithTsMinusTs, bytdb.TInterval)
	case lt == bytdb.TInterval || rt == bytdb.TInterval:
		return t.intervalArith(n, l, lt, r, rt, rebuilt, rebuiltKind)
	case lt == bytdb.TMoney || rt == bytdb.TMoney:
		return moneyArith(n.Op, l, lt, r, rt)
	case bitwiseOp(n.Op):
		return bitwiseArith(n, l, lt, r, rt, rebuilt, rebuiltKind)
	case temporalType(lt) || temporalType(rt):
		// timestamp + integer is the plan's decision Q1: refused as in
		// Postgres rather than read as microseconds.
		return nil, "", noOperator(n.Op, lt, rt)
	case numericType(lt) && numericType(rt):
		return rebuilt(widerNumeric(lt, rt))
	}
	return nil, "", noOperator(n.Op, lt, rt)
}

// powArith types the exponentiation operator ^ (N-057) and returns
// its operands, an untyped literal among them converted. Postgres has
// two: numeric ^ numeric and double precision ^ double precision, the
// same pair power() has, and resolves operands the way power's
// pickMathVersion does:
//
//	operands                       operator   result
//	float8 with anything numeric   float8     double precision
//	numeric with integer/numeric   numeric    numeric (2.5 ^ 2 is 6.25)
//	integer ^ integer              float8     double precision (2 ^ 3 is 8)
//
// float8 wins over numeric because numeric casts to float8 implicitly
// but not back; integer ^ integer reaches float8 as the numeric
// category's preferred type. An untyped literal takes the chosen
// operator's type ('2' ^ 3 is float8). An integer beside a numeric
// needs no cast: powerOp, like power(), takes the exact path whenever
// a numeric value is present and no float is. Anything that is not a
// number (money, interval, text) has no ^ and is refused with 42883.
// An operand of a type the pass cannot see is left to run time, where
// powerOp picks the version from the values.
func (t *typer) powArith(l Expr, lt bytdb.ColType, r Expr, rt bytdb.ColType) (Expr, Expr, bytdb.ColType, error) {
	if (concrete(lt) && !numericType(lt) && lt != tyUnknown) ||
		(concrete(rt) && !numericType(rt) && rt != tyUnknown) {
		return nil, nil, "", noOperator("^", outputType(lt), outputType(rt))
	}
	if (lt != tyUnknown && !concrete(lt)) || (rt != tyUnknown && !concrete(rt)) {
		return l, r, "", nil
	}
	res := bytdb.ColType(bytdb.TFloat)
	if lt != bytdb.TFloat && rt != bytdb.TFloat && (lt == bytdb.TNumeric || rt == bytdb.TNumeric) {
		res = bytdb.TNumeric
	}
	var err error
	if lt == tyUnknown {
		if l, err = t.coerceTo(l, res); err != nil {
			return nil, nil, "", err
		}
	}
	if rt == tyUnknown {
		if r, err = t.coerceTo(r, res); err != nil {
			return nil, nil, "", err
		}
	}
	return l, r, res, nil
}

// bitType reports whether t is a bit-string type.
func bitType(t bytdb.ColType) bool { return t == bytdb.TBit || t == bytdb.TVarBit }

// bitwiseOp reports whether op is one of the bitwise operators.
func bitwiseOp(op string) bool {
	switch op {
	case "&", "|", "#", "~", "<<", ">>":
		return true
	}
	return false
}

// bitwiseArith types & | # ~ << >> (N-053): on integers they are
// integer operators; on bit strings & | # take two (of equal length at
// run time), ~ one, and << >> a bit string and an integer count, all
// returning bit (Postgres's result type even for varbit operands). ~ is
// unary, parsed as "~" with a placeholder left operand.
func bitwiseArith(n *ExArith, l Expr, lt bytdb.ColType, r Expr, rt bytdb.ColType,
	rebuilt func(bytdb.ColType) (Expr, bytdb.ColType, error),
	rebuiltKind func(arithKind, bytdb.ColType) (Expr, bytdb.ColType, error)) (Expr, bytdb.ColType, error) {
	op := n.Op
	if op == "~" {
		switch {
		case rt == bytdb.TInt:
			return rebuiltKind(arithPlain, bytdb.TInt)
		case bitType(rt):
			return rebuiltKind(arithBit, bytdb.TBit)
		}
		return nil, "", serr.New("operator does not exist: ~ " + pgTypeName(rt))
	}
	switch {
	case lt == bytdb.TInt && rt == bytdb.TInt:
		return rebuiltKind(arithPlain, bytdb.TInt)
	case (op == "<<" || op == ">>") && bitType(lt) && rt == bytdb.TInt:
		return rebuiltKind(arithBit, bytdb.TBit)
	case op != "<<" && op != ">>" && bitType(lt) && bitType(rt):
		return rebuiltKind(arithBit, bytdb.TBit)
	}
	return nil, "", noOperator(op, lt, rt)
}

// unknownArithTarget is the type an untyped literal takes beside an
// operand of type sib under arithmetic operator op (see arith's table).
func unknownArithTarget(sib bytdb.ColType, op string) bytdb.ColType {
	switch sib {
	case bytdb.TDate:
		return bytdb.TInt
	case bytdb.TTimestamp, bytdb.TTimestampNTZ:
		if op == "+" {
			return bytdb.TInterval
		}
	case bytdb.TInterval:
		if op == "*" || op == "/" {
			return bytdb.TFloat
		}
	case bytdb.TMoney:
		// money * '2' scales (money has no money * money); money / '2'
		// is money / money, the same-type rule.
		if op == "*" {
			return bytdb.TFloat
		}
	}
	return sib
}

// moneyArith types the arithmetic operators with a money operand
// (N-053), as Postgres defines them:
//
//	money ± money                                   money
//	money * integer, integer * money, money / integer   money (exact on cents)
//	money * float8, float8 * money, money / float8  money (rounded to cents)
//	money / money                                   float8
//
// A numeric operand converts to float8 first, as Postgres's implicit
// numeric-to-float8 cast makes money * 1.5 resolve. There is no unary
// minus and nothing else ("operator does not exist").
func moneyArith(op string, l Expr, lt bytdb.ColType, r Expr, rt bytdb.ColType) (Expr, bytdb.ColType, error) {
	toFloat := func(e Expr, t bytdb.ColType) Expr {
		if t == bytdb.TNumeric {
			return &ExCast{E: e, Type: "float8", From: t}
		}
		return e
	}
	fl := func(t bytdb.ColType) bool { return t == bytdb.TFloat || t == bytdb.TNumeric }
	switch {
	case lt == bytdb.TMoney && rt == bytdb.TMoney && (op == "+" || op == "-"):
		return &ExArith{Op: op, L: l, R: r, Kind: arithMoney}, bytdb.TMoney, nil
	case lt == bytdb.TMoney && rt == bytdb.TMoney && op == "/":
		return &ExArith{Op: op, L: l, R: r, Kind: arithMoneyDiv}, bytdb.TFloat, nil
	case lt == bytdb.TMoney && rt == bytdb.TInt && (op == "*" || op == "/"),
		lt == bytdb.TInt && rt == bytdb.TMoney && op == "*":
		return &ExArith{Op: op, L: l, R: r, Kind: arithMoney}, bytdb.TMoney, nil
	case lt == bytdb.TMoney && fl(rt) && (op == "*" || op == "/"),
		fl(lt) && rt == bytdb.TMoney && op == "*":
		return &ExArith{Op: op, L: toFloat(l, lt), R: toFloat(r, rt), Kind: arithMoneyFloat}, bytdb.TMoney, nil
	}
	return nil, "", noOperator(op, lt, rt)
}

// intervalArith types the arithmetic operators with an interval operand
// (N-053), in Postgres's terms:
//
//	timestamp ± interval, interval + timestamp   timestamp
//	date ± interval, interval + date             timestamp (the date at midnight)
//	interval ± interval                          interval
//	-interval                                    interval
//	interval * number, number * interval         interval
//	interval / number                            interval
//
// A number may be an integer, numeric or float; Postgres converts it to
// float8 (interval_mul and interval_div take a float8), and so does
// evaluation. Anything else is "operator does not exist".
func (t *typer) intervalArith(n *ExArith, l Expr, lt bytdb.ColType, r Expr, rt bytdb.ColType,
	rebuilt func(bytdb.ColType) (Expr, bytdb.ColType, error),
	rebuiltKind func(arithKind, bytdb.ColType) (Expr, bytdb.ColType, error)) (Expr, bytdb.ColType, error) {
	op := n.Op
	// The parser reads unary minus as 0 - E. A literal 0 minus an
	// interval is that; Postgres has no integer - interval operator, so
	// nothing else could have meant it.
	if op == "-" && rt == bytdb.TInterval && lt == bytdb.TInt {
		if lit, ok := n.L.(*ExLit); ok && lit.Val == int64(0) {
			return rebuiltKind(arithIntervalNeg, bytdb.TInterval)
		}
	}
	// A date meets an interval as its midnight timestamp, as Postgres's
	// date + interval does (the cast is implicit there). That is a
	// timestamp without time zone: date_pl_interval returns one (N-124).
	if lt == bytdb.TDate && rt == bytdb.TInterval && (op == "+" || op == "-") {
		l, lt = dateToTimestamp(l, bytdb.TTimestampNTZ), bytdb.TTimestampNTZ
		n = &ExArith{Op: op, L: l, R: r, Kind: n.Kind}
	}
	if lt == bytdb.TInterval && rt == bytdb.TDate && op == "+" {
		r, rt = dateToTimestamp(r, bytdb.TTimestampNTZ), bytdb.TTimestampNTZ
		n = &ExArith{Op: op, L: l, R: r, Kind: n.Kind}
	}
	switch {
	case bytdb.IsTimestamp(lt) && rt == bytdb.TInterval && (op == "+" || op == "-"):
		// The calendar arithmetic is the same for both kinds (a UTC
		// clock either way); the result keeps the timestamp's kind.
		return (&ExArith{Op: op, L: l, R: r, Kind: arithTsInterval}), lt, nil
	case lt == bytdb.TInterval && bytdb.IsTimestamp(rt) && op == "+":
		return (&ExArith{Op: op, L: l, R: r, Kind: arithTsInterval}), rt, nil
	case lt == bytdb.TInterval && rt == bytdb.TInterval && (op == "+" || op == "-"):
		return rebuiltKind(arithPlain, bytdb.TInterval)
	case lt == bytdb.TInterval && numericType(rt) && (op == "*" || op == "/"),
		numericType(lt) && rt == bytdb.TInterval && op == "*":
		return rebuiltKind(arithPlain, bytdb.TInterval)
	}
	return nil, "", noOperator(op, lt, rt)
}
