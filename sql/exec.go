package sql

import (
	"bytes"
	"cmp"
	"context"
	"fmt"
	"iter"
	"math"
	"reflect"
	"slices"
	"strings"
	"time"

	"github.com/rohanthewiz/bytdb"
	"github.com/rohanthewiz/bytdb/decimal"
	"github.com/rohanthewiz/serr"
)

// cancelEvery is how many scanned rows pass between cancellation
// polls. Polling costs a mutex under the hood, so per-row would tax
// the in-memory scan rate for nothing; at this stride even a
// million-row-per-second scan notices a cancel within a millisecond.
const cancelEvery = 256

// pollCancel is the cancellation poll for executor loops that are not
// table scans (joins over materialized rows, window frames, bulk DML,
// dedup passes): each call counts one iteration in *n, and every
// cancelEvery-th checks ctx (nil: uncancellable). Those loops do their
// work between scans, so the scan-side polls in scanPlanOne never see
// them, and a long one ran past statement_timeout and CancelRequest —
// holding the writer lock, in single-writer mode (NP-19).
func pollCancel(ctx context.Context, n *int) error {
	if ctx == nil {
		return nil
	}
	if *n++; *n%cancelEvery != 0 {
		return nil
	}
	if err := ctx.Err(); err != nil {
		return serr.Wrap(err, "state", "statement canceled")
	}
	return nil
}

// scanPlan yields the rows a plan matches, in the chosen path's key
// order, within tx's snapshot. env supplies the evaluation
// environment for any Cond leaves in the residual filter (nil when
// the filter is known to hold none). yield returning false stops the
// scan.
//
// ctx (nil for uncancellable execution) is the statement's
// cancellation scope: it is polled at scan start — which alone bounds
// correlated-subquery and inner-join-loop storms, since those re-enter
// here per outer row — and every cancelEvery rows within one scan.
//
// scratch chooses who owns the yielded rows (NP-39). nil hands each row
// over: its Vals is a fresh slice the consumer may keep. Non-nil lends
// them: rows are decoded into one slice carried in *scratch
// (bytdb.ScanOptions.ReuseVals and Scratch), valid only until yield
// returns, so a consumer that keeps a row must copy it. Rows the
// residual filter or the stop checks reject then cost no slice at all,
// and a caller scanning repeatedly — a join step per outer row, an
// IN-list per key — reuses the one slice across its scans. A point get
// (p.get) is not a scan and always hands its row over, which is a lent
// row's contract too: only reading it is promised.
func scanPlan(ctx context.Context, tx *bytdb.Txn, table string, p *plan, env *exEnv, scratch *[]any, yield func(bytdb.Row) bool) error {
	if p.in != nil {
		return scanProbes(ctx, tx, table, p, env, scratch, yield)
	}
	return scanPlanOne(ctx, tx, table, p, env, scratch, yield)
}

// scanProbes runs an IN-list plan once per key (inlist.go): each probe
// rebinds the synthetic equality and scans its region. Keys are in the
// probed column's scan direction, so walking them forward — or backward
// for a reverse plan — visits rows in the order one scan of the path
// would.
func scanProbes(ctx context.Context, tx *bytdb.Txn, table string, p *plan, env *exEnv, scratch *[]any, yield func(bytdb.Row) bool) error {
	keys := p.in.keys
	stopped := false
	each := func(r bytdb.Row) bool {
		if !yield(r) {
			stopped = true
			return false
		}
		return true
	}
	for i := range keys {
		k := keys[i]
		if p.reverse {
			k = keys[len(keys)-1-i]
		}
		p.in.pred.Val = k
		p.rebind()
		// The probes run one after another, so they share scratch.
		if err := scanPlanOne(ctx, tx, table, p, env, scratch, each); err != nil {
			return err
		}
		if stopped {
			return nil
		}
	}
	return nil
}

// scanPlanOne runs a plan's single access path. scratch is scanPlan's.
func scanPlanOne(ctx context.Context, tx *bytdb.Txn, table string, p *plan, env *exEnv, scratch *[]any, yield func(bytdb.Row) bool) error {
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return serr.Wrap(err, "state", "statement canceled")
		}
	}
	if p.get != nil {
		// A point get takes the plan's mask and the caller's slot as a
		// scan does (N-146): it decodes only the columns the statement
		// reads, and with a slot it decodes into it, so its row is lent
		// like a scan's.
		gopts := bytdb.GetOptions{Cols: p.cols, MaskKey: p.cols != nil}
		if scratch != nil {
			gopts.ReuseVals, gopts.Scratch = true, scratch
		}
		row, ok, err := tx.GetWith(table, gopts, p.get...)
		if err != nil {
			return err
		}
		if ok {
			hit, err := p.matches(env, row)
			if err != nil {
				return err
			}
			if hit {
				yield(row)
			}
		}
		return nil
	}
	// A reverse scan swaps the roles of the plan's edges: the stops mark
	// where a forward walk would end, so they become the reverse walk's
	// entry bound (revEnd), and from — the forward entry — becomes where
	// the engine stops descending. Both edges are then key bounds, so no
	// stop checks run per row.
	//
	// A forward scan takes the same key bound (NP-27). Without it the
	// engine walked, and in SERIALIZABLE mode claimed, everything from
	// the entry key to the end of the table or index: WHERE user_id = 1
	// read-conflicted with a concurrent write of user_id = 999999 (a
	// false 40001), and every bounded probe decoded one row past its
	// region for stopped() to reject — once per outer row of an index
	// nested-loop join. The stop checks stay as a cheap backstop; with
	// the key bound in place they never fire before the scan ends.
	// MaskKey: a plan's mask names every column the statement can read,
	// key columns included, so an unnamed key column is skipped too
	// (NP-38; see colneed.go for why nothing reads it unnamed).
	opts := bytdb.ScanOptions{Index: p.index, From: p.from, Reverse: p.reverse, Cols: p.cols, MaskKey: p.cols != nil}
	if scratch != nil {
		opts.ReuseVals, opts.Scratch = true, scratch
	}
	if p.reverse || len(p.stops) > 0 {
		opts.To, opts.ToIncl = p.revEnd()
	}
	if testScanHook != nil {
		testScanHook(table, p.index, scanOrdered)
	}
	seq := tx.ScanWith(table, opts)
	n := 0
	for row, err := range seq {
		if err != nil {
			return err
		}
		if n++; ctx != nil && n%cancelEvery == 0 {
			if err := ctx.Err(); err != nil {
				return serr.Wrap(err, "state", "statement canceled")
			}
		}
		if !p.reverse && stopped(p.stops, row) {
			return nil
		}
		hit, err := p.matches(env, row)
		if err != nil {
			return err
		}
		if !hit {
			continue
		}
		if !yield(row) {
			return nil
		}
	}
	return nil
}

// scanPlanAnyOrder is scanPlan for a consumer that takes the rows in any
// order and reads them all: an order-insensitive aggregate over the
// first step of its join (runJoinAnyOrder). A secondary-index scan then
// fetches a long range's rows in primary-key batches, in whatever order
// that gives (bytdb.Txn.ScanAnyOrder, N-153): about half the time over a
// range holding most of a table. The rows no longer come in the path's
// key order, and nothing reads them in it: the plan has no stop checks
// to run (see scanApartOne). An IN-list's probes each read their
// region so.
//
// The caller only passes a forward secondary-index plan that is not a
// point get (anyOrderPlan); every other plan reads in key order anyway.
//
// It is a function of its own, not a flag of scanPlan's: the any-order
// scan's loop body escapes to the heap (the engine's batch fetch is too
// large to inline, and it calls the loop body), and so does any yield
// it captures. A flag would make scanPlan's yield escape too, for every
// scan: escape analysis does not look at which branch runs. Kept apart,
// only the any-order scan's callers pay, once per scan.
func scanPlanAnyOrder(ctx context.Context, tx *bytdb.Txn, table string, p *plan, env *exEnv, scratch *[]any, yield func(bytdb.Row) bool) error {
	return scanPlanApart(ctx, tx, table, p, env, scratch, scanAnyOrder, yield)
}

// scanPlanCovered is scanPlan for a plan whose index's entries hold
// every column its scan decodes (coveredPlan; N-160): the same rows, in
// the same order, each decoded from its index entry and none fetched
// (bytdb.Txn.ScanCovered). A first step of a SELECT runs it
// (runJoinCovered), forward or reverse, an IN-list's probes included.
//
// It is apart from scanPlan for scanPlanAnyOrder's reason: the engine's
// index-only scan is too large to inline and calls the loop body, which
// therefore escapes, and so would scanPlan's yield for every scan, the
// inner side of every nested-loop join included, if scanPlan held the
// branch. The caller chooses before it builds its loop instead.
func scanPlanCovered(ctx context.Context, tx *bytdb.Txn, table string, p *plan, env *exEnv, scratch *[]any, yield func(bytdb.Row) bool) error {
	return scanPlanApart(ctx, tx, table, p, env, scratch, scanIndexOnly, yield)
}

// scanMode names the scans testScanHook reports, and picks the engine
// scan scanPlanApart runs.
type scanMode string

const (
	scanOrdered   scanMode = "ord"  // scanPlanOne: bytdb.Txn.ScanWith, the plan's key order
	scanAnyOrder  scanMode = "any"  // scanPlanAnyOrder: bytdb.Txn.ScanAnyOrder, any order
	scanIndexOnly scanMode = "only" // scanPlanCovered: bytdb.Txn.ScanCovered, key order, no row fetched
)

// scanPlanApart runs the scans kept apart from scanPlan because their
// loop body escapes (scanPlanAnyOrder, scanPlanCovered): mode is which.
// Both escape anyway, so sharing this code costs neither anything.
func scanPlanApart(ctx context.Context, tx *bytdb.Txn, table string, p *plan, env *exEnv, scratch *[]any, mode scanMode, yield func(bytdb.Row) bool) error {
	if p.in == nil {
		return scanApartOne(ctx, tx, table, p, env, scratch, mode, yield)
	}
	// The probes of an IN-list, one region each, as scanProbes runs
	// them: backward for a reverse plan, so that a covered scan's rows
	// keep the plan's order. An any-order plan is never reverse
	// (anyOrderPlan), and its order would not matter anyway.
	stopped := false
	each := func(r bytdb.Row) bool {
		if !yield(r) {
			stopped = true
			return false
		}
		return true
	}
	keys := p.in.keys
	for i := range keys {
		k := keys[i]
		if p.reverse {
			k = keys[len(keys)-1-i]
		}
		p.in.pred.Val = k
		p.rebind()
		if err := scanApartOne(ctx, tx, table, p, env, scratch, mode, each); err != nil {
			return err
		}
		if stopped {
			return nil
		}
	}
	return nil
}

// scanApartOne is scanPlanOne for scanPlanApart: the same scan options,
// cancellation polls, filter and yield, over bytdb.Txn.ScanAnyOrder or
// bytdb.Txn.ScanCovered as mode says.
//
// An any-order scan runs no stop checks. They assume key order: the
// first row past the region ends the scan. They are not needed either:
// a plan with stops gets the key bound To (as in scanPlanOne), so the
// engine yields only rows of the region, and the stops would never
// fire. A covered scan reads in key order and keeps them, as scanPlanOne
// does, a backstop that costs a comparison or two per row; every
// column they test is one the plan's WHERE names, so the mask decodes
// it.
func scanApartOne(ctx context.Context, tx *bytdb.Txn, table string, p *plan, env *exEnv, scratch *[]any, mode scanMode, yield func(bytdb.Row) bool) error {
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return serr.Wrap(err, "state", "statement canceled")
		}
	}
	// scanPlanOne's options; see there. An any-order plan is forward
	// (anyOrderPlan), so Reverse and its To bound apply to covered
	// scans only.
	opts := bytdb.ScanOptions{Index: p.index, From: p.from, Reverse: p.reverse, Cols: p.cols, MaskKey: p.cols != nil}
	if scratch != nil {
		opts.ReuseVals, opts.Scratch = true, scratch
	}
	if p.reverse || len(p.stops) > 0 {
		opts.To, opts.ToIncl = p.revEnd()
	}
	if testScanHook != nil {
		testScanHook(table, p.index, mode)
	}
	var seq iter.Seq2[bytdb.Row, error]
	if mode == scanIndexOnly {
		seq = tx.ScanCovered(table, opts)
	} else {
		seq = tx.ScanAnyOrder(table, opts)
	}
	stops := mode == scanIndexOnly && !p.reverse
	n := 0
	for row, err := range seq {
		if err != nil {
			return err
		}
		if n++; ctx != nil && n%cancelEvery == 0 {
			if err := ctx.Err(); err != nil {
				return serr.Wrap(err, "state", "statement canceled")
			}
		}
		if stops && stopped(p.stops, row) {
			return nil
		}
		hit, err := p.matches(env, row)
		if err != nil {
			return err
		}
		if hit && !yield(row) {
			return nil
		}
	}
	return nil
}

// anyOrderPlan reports whether scanPlanAnyOrder may run p: a forward
// scan of a secondary index, not a point get. A primary-key scan walks
// its rows in key order already, and a reverse plan was chosen for an
// order.
func anyOrderPlan(p *plan) bool {
	return p != nil && p.get == nil && p.index != "" && !p.reverse
}

// coveredPlan reports whether scanPlanCovered should run p: a scan of a
// secondary index (either direction, an IN-list's probes too, not a
// point get) whose entries hold every column it decodes, p.cols or
// every column (bytdb.TableDesc.CoversScan), and that may read more
// than one row (uniqueLookup).
func coveredPlan(p *plan) bool {
	return p != nil && p.get == nil && p.index != "" && !uniqueLookup(p) && planCovers(p)
}

// planCovers reports whether p's index entries hold every column its
// scan decodes (bytdb.TableDesc.CoversScan): the question
// bytdb.Txn.ScanCovered and ScanAnyOrder ask per scan, from the options
// scanApartOne passes them, minus the bounds, which coverage does not
// depend on. False for a primary-key plan, which has no entries apart
// from its rows.
func planCovers(p *plan) bool {
	return p.desc.CoversScan(bytdb.ScanOptions{Index: p.index, Cols: p.cols, MaskKey: p.cols != nil})
}

// uniqueLookup reports whether p reads one row at most: an equality on
// every column of a unique index, none of them IS NULL (NULLs are not
// unique), with no IN-list (whose probes read one row each, but many
// in all). select id from users where email = $1 is the common case.
//
// Such a scan stays on the ordered path though its index covers it. The
// covered path costs a run a dozen allocations the inlined ordered scan
// does not make (its own joinRun, the escaping loop bodies, the
// engine's iterators), and one row fetched is all it saves: a one-row
// covered range measured 4-6% slower (BenchmarkDLIndexOnlySelectOne,
// 2.16 -> 2.28 us). From two rows on the covered path wins (select k
// over 100k rows, k a permutation of the ids: 2 rows -4%, 5 rows
// -16%, 10 rows -27%). A non-unique index's equality may hold one row
// or a million, so it is covered.
func uniqueLookup(p *plan) bool {
	if p.in != nil {
		return false
	}
	idx := p.desc.Index(p.index)
	if idx == nil || !idx.Unique {
		return false
	}
	// The equality prefix's stops come first, one per leading key
	// column (stopNE; a nil val is IS NULL), as rebind reads them.
	n := 0
	for n < len(p.stops) && p.stops[n].kind == stopNE {
		if p.stops[n].val == nil {
			return false
		}
		n++
	}
	return n >= len(idx.Cols)
}

// testScanHook, when set (tests only), is told of every scan scanPlanOne
// and scanApartOne start: the table, the index ("" for the primary
// key) and which scan it is (scanMode). nil in production, one nil
// check per scan. It takes strings only, so that nothing a scan holds
// on the stack escapes through it.
var testScanHook func(table, index string, mode scanMode)

// stopped reports whether the scan has left the pushed-down region.
// Checks run in key-column order, so a range check on column k is only
// reached while the equality prefix before it still holds.
func stopped(stops []stop, row bytdb.Row) bool {
	for _, st := range stops {
		if st.kind == stopNE && st.val == nil {
			// A pushed col IS NULL (planScanOrdered, NP-44): the region is
			// the column's NULL group, and the first non-NULL value has
			// left it. compareVals cannot decide NULL against NULL, so
			// this is the one equality it does not handle.
			if row.Vals[st.ord] != nil {
				return true
			}
			continue
		}
		c, ok := compareVals(row.Vals[st.ord], st.val)
		if !ok {
			switch st.kind {
			case stopNE:
				return true // the equality region cannot contain NULL
			case stopLE, stopLT:
				return true // descending column: NULLs sort after every value
			}
			continue // an ascending range column's NULL group sorts before its values
		}
		switch st.kind {
		case stopNE:
			if c != 0 {
				return true
			}
		case stopGE:
			if c >= 0 {
				return true
			}
		case stopGT:
			if c > 0 {
				return true
			}
		case stopLE:
			if c <= 0 {
				return true
			}
		case stopLT:
			if c < 0 {
				return true
			}
		}
	}
	return false
}

// tri is a three-valued SQL truth value: a comparison against NULL
// (or between incomparable kinds) is unknown, NOT preserves unknown,
// and AND/OR treat it per Kleene logic. A row or group matches a
// condition only when it evaluates to definitely true.
type tri int8

const (
	triFalse tri = iota
	triTrue
	triUnknown
)

func (t tri) not() tri {
	switch t {
	case triTrue:
		return triFalse
	case triFalse:
		return triTrue
	}
	return triUnknown
}

// notIf negates t when neg is set: the NOT of a [NOT] form.
func (t tri) notIf(neg bool) tri {
	if neg {
		return t.not()
	}
	return t
}

// and is Kleene AND: false wins, then unknown.
func (t tri) and(u tri) tri {
	switch {
	case t == triFalse || u == triFalse:
		return triFalse
	case t == triUnknown || u == triUnknown:
		return triUnknown
	}
	return triTrue
}

// or is Kleene OR: true wins, then unknown.
func (t tri) or(u tri) tri {
	switch {
	case t == triTrue || u == triTrue:
		return triTrue
	case t == triUnknown || u == triUnknown:
		return triUnknown
	}
	return triFalse
}

// evalBool evaluates a boolean expression; leaf values each Pred or
// Cond leaf. A nil expression is true (no WHERE / no HAVING).
func evalBool(e BoolExpr, leaf func(BoolExpr) (tri, error)) (tri, error) {
	switch n := e.(type) {
	case nil:
		return triTrue, nil
	case *Pred, *Cond:
		return leaf(e)
	case *Not:
		t, err := evalBool(n.Expr, leaf)
		return t.not(), err
	case *And:
		out := triTrue
		for _, sub := range n.Exprs {
			t, err := evalBool(sub, leaf)
			if err != nil {
				return triUnknown, err
			}
			switch t {
			case triFalse:
				return triFalse, nil
			case triUnknown:
				out = triUnknown
			}
		}
		return out, nil
	case *Or:
		out := triFalse
		for _, sub := range n.Exprs {
			t, err := evalBool(sub, leaf)
			if err != nil {
				return triUnknown, err
			}
			switch t {
			case triTrue:
				return triTrue, nil
			case triUnknown:
				out = triUnknown
			}
		}
		return out, nil
	}
	return triUnknown, serr.New("unhandled condition kind")
}

// latin1 spells bytes as the string whose runes are those byte values
// (U+0000..U+00FF), for matching bytea against a LIKE pattern.
func latin1(b []byte) string {
	r := make([]rune, len(b))
	for i, c := range b {
		r[i] = rune(c)
	}
	return string(r)
}

// checkPred applies one predicate to the item's value. IS [NOT] NULL
// is always definite; a comparison involving NULL or incomparable
// kinds is unknown — except that a string operand facing a number or
// boolean re-reads as that type first, Postgres-style ('16384' = oid
// 16384), which covers positions the static coercion pass cannot see
// (subqueries, expression internals).
func checkPred(v any, op PredOp, lit any) (tri, error) {
	switch op {
	case OpIsNull:
		if v == nil {
			return triTrue, nil
		}
		return triFalse, nil
	case OpIsNotNull:
		if v != nil {
			return triTrue, nil
		}
		return triFalse, nil
	case OpRegex, OpNotRegex, OpRegexI, OpNotRegexI,
		OpLike, OpNotLike, OpILike, OpNotILike:
		if v == nil || lit == nil {
			return triUnknown, nil
		}
		// A citext operand matches without regard to case, as the citext
		// extension's LIKE and regex operators do (N-053): citext LIKE
		// 'a%' finds 'Abc'.
		ci := false
		if c, ok := v.(bytdb.CIText); ok {
			v, ci = string(c), true
		}
		if c, ok := lit.(bytdb.CIText); ok {
			lit, ci = string(c), true
		}
		// bytea LIKE bytea matches byte by byte (Postgres's bytealike;
		// it has no bytea ILIKE or regex). Each byte becomes the rune
		// of the same value, so _ consumes one byte and a byte >= 0x80
		// is one character rather than part of a UTF-8 sequence; the
		// pattern's \ escape is byte 0x5c either way.
		if vb, ok := v.([]byte); ok && (op == OpLike || op == OpNotLike) {
			if pb, ok := lit.([]byte); ok {
				v, lit = latin1(vb), latin1(pb)
			}
		}
		s, okS := v.(string)
		pat, okP := lit.(string)
		if !okS || !okP {
			return triUnknown, serr.New("pattern match requires text operands")
		}
		// Patterns compile once per distinct pattern, in the compile
		// cache: a LIKE pattern to a likeMatcher, which matches the
		// everyday shapes ('abc%', '%abc%') without a regex (NP-45),
		// and a ~ pattern to a regex. Case-insensitivity is a compile
		// flag, not a pattern rewrite.
		insensitive := ci || op == OpRegexI || op == OpNotRegexI || op == OpILike || op == OpNotILike
		var hit bool
		if op == OpLike || op == OpNotLike || op == OpILike || op == OpNotILike {
			m, err := compileLike(pat, insensitive)
			if err != nil {
				return triUnknown, err
			}
			hit = m.match(s)
		} else {
			re, err := compileRegexOp(pat, insensitive)
			if err != nil {
				return triUnknown, err
			}
			hit = re.MatchString(s)
		}
		switch op {
		case OpNotRegex, OpNotRegexI, OpNotLike, OpNotILike:
			hit = !hit
		}
		if hit {
			return triTrue, nil
		}
		return triFalse, nil
	case OpContains, OpContainedBy, OpKeyExists, OpKeyExistsAny, OpKeyExistsAll:
		if v == nil || lit == nil {
			return triUnknown, nil
		}
		// Both sides are text at runtime: the left a jsonb document's
		// canonical form (a JSONB, or a plain string where the typing
		// pass left it untyped), the right a jsonb document (@> <@), a
		// key (?), or a '{...}' key list (?| ?&). jsonbPredicate parses
		// and reports malformed operands in Postgres's words.
		doc, okD := jsonbText(v)
		arg, okA := jsonbText(lit)
		if !okD || !okA {
			return triUnknown, serr.New("jsonb operator requires text operands",
				"op", opText(op))
		}
		_, canonical := v.(bytdb.JSONB)
		hit, err := jsonbPredicate(op, doc, canonical, arg)
		if err != nil {
			return triUnknown, err
		}
		if hit {
			return triTrue, nil
		}
		return triFalse, nil
	}
	// A bound time.Time compares as timestamp micros — the dynamic
	// mirror of coerceLit's conversion, for placeholders that end up in
	// expression leaves the static pass never types.
	if tv, ok := lit.(time.Time); ok {
		lit = tv.UnixMicro()
	}
	if tv, ok := v.(time.Time); ok {
		v = tv.UnixMicro()
	}
	if v != nil && lit != nil {
		if _, ok := compareVals(v, lit); !ok {
			if _, isS := v.(string); isS {
				// A text column (or text expression) against a typed
				// non-string value. Postgres refuses this outright
				// ("operator does not exist: text < integer") and so do
				// we: silently parsing the *stored* text per row would
				// make `text_col < 5` match or skip rows by whether each
				// value happens to parse — data-dependent semantics, not
				// a type rule. Note the asymmetry with the branch below:
				// a string *literal* is untyped and adapts to the column
				// (Postgres quoted-literal semantics), but a string
				// *column value* is typed text and never converts.
				return triUnknown, serr.New(fmt.Sprintf(
					"operator does not exist: text %s %s", opText(op), kindOf(lit)))
			} else if s, isS := lit.(string); isS {
				// The typed bind pass converts literals by their context
				// before execution; what reaches here is a string the pass
				// could not place (a bound value inside an untyped
				// construct). It adapts to the value it meets, and a string
				// that cannot is "invalid input syntax" (22P02). The error
				// used to be swallowed and the comparison read as unknown,
				// so the row silently dropped out (deep-look D-23).
				cl, err := coerceLit(s, kindOf(v))
				if err != nil {
					return triUnknown, err
				}
				lit = cl
			}
		}
	}
	c, ok := compareVals(v, lit)
	if !ok {
		return triUnknown, nil
	}
	hit := false
	switch op {
	case OpEQ:
		hit = c == 0
	case OpNE:
		hit = c != 0
	case OpLT:
		hit = c < 0
	case OpLE:
		hit = c <= 0
	case OpGT:
		hit = c > 0
	case OpGE:
		hit = c >= 0
	}
	if hit {
		return triTrue, nil
	}
	return triFalse, nil
}

// kindOf is the column type a runtime value reads as.
func kindOf(v any) bytdb.ColType {
	switch v.(type) {
	case int64:
		return bytdb.TInt
	case float64:
		return bytdb.TFloat
	case bytdb.Decimal:
		return bytdb.TNumeric
	case bytdb.Interval:
		return bytdb.TInterval
	case bytdb.CIText:
		return bytdb.TCIText
	case bytdb.JSONB:
		return bytdb.TJSONB
	case bool:
		return bytdb.TBool
	case []byte:
		return bytdb.TBytes
	}
	return bytdb.TString
}

// matches reports whether a row definitely satisfies the plan's
// residual filter.
func (p *plan) matches(env *exEnv, row bytdb.Row) (bool, error) {
	t, err := evalPreds(p.filter, &p.binds, env, row.Vals)
	return t == triTrue, err
}

// compareVals orders two non-NULL values. ok is false for NULLs and
// for incomparable kinds; int64 and float64 compare numerically, with
// NaN handled per Postgres (see cmpFloat).
func compareVals(a, b any) (int, bool) {
	if a == nil || b == nil {
		return 0, false
	}
	switch av := a.(type) {
	case int64:
		switch bv := b.(type) {
		case int64:
			return cmp.Compare(av, bv), true
		case float64:
			return cmpFloat(float64(av), bv), true
		case bytdb.Decimal:
			return decimal.FromInt64(av).Cmp(bv), true
		}
	case float64:
		switch bv := b.(type) {
		case float64:
			return cmpFloat(av, bv), true
		case int64:
			return cmpFloat(av, float64(bv)), true
		case bytdb.Decimal:
			// numeric meets float8 as float8, Postgres's implicit cast.
			return cmpFloat(av, bv.Float64()), true
		}
	case bytdb.Decimal:
		switch bv := b.(type) {
		case bytdb.Decimal:
			return av.Cmp(bv), true // by value: 1.0 = 1.00
		case int64:
			return av.Cmp(decimal.FromInt64(bv)), true
		case float64:
			return cmpFloat(av.Float64(), bv), true
		}
	case bytdb.Interval:
		// By span, as Postgres compares intervals: '1 mon' = '30 days'.
		if bv, ok := b.(bytdb.Interval); ok {
			return av.Cmp(bv), true
		}
	case bytdb.CIText:
		// Ignoring case, as citext compares: 'ABC' = 'abc' (N-053).
		switch bv := b.(type) {
		case bytdb.CIText:
			return av.Cmp(bv), true
		case string:
			// citext against text is text = text in Postgres: case
			// matters. Typing casts the citext side where it can see
			// both types; this covers the shapes it cannot (an ANY over
			// a text[]).
			return cmp.Compare(string(av), bv), true
		}
	case bytdb.JSONB:
		// As Postgres compares jsonb: numbers by value, so 1.0 = 1 and
		// [1e3] = [1000] (N-099); bytewise on the key text otherwise
		// (see package jsonb for the order).
		switch bv := b.(type) {
		case bytdb.JSONB:
			return av.Cmp(bv), true
		case string:
			// jsonb against text: the typing pass lets them meet (their
			// runtime values were both text before N-099). The text is
			// read as jsonb text, compared the same way.
			return av.Cmp(bytdb.JSONB(bv)), true
		}
	case string:
		switch bv := b.(type) {
		case string:
			return cmp.Compare(av, bv), true
		case bytdb.CIText:
			return cmp.Compare(av, string(bv)), true // text = text, as above
		case bytdb.JSONB:
			return bytdb.JSONB(av).Cmp(bv), true // the mirror of jsonb against text
		}
	case bool:
		if bv, ok := b.(bool); ok {
			return cmp.Compare(btoi(av), btoi(bv)), true
		}
	case []byte:
		if bv, ok := b.([]byte); ok {
			return bytes.Compare(av, bv), true
		}
	}
	return 0, false
}

// cmpFloat compares floats with Postgres's NaN convention: NaN is
// greater than every non-NaN value and equal to itself, so it sorts
// last ascending and groups deterministically. Go's cmp.Compare does
// the opposite (NaN smallest), which would silently diverge in ORDER
// BY, MIN/MAX, and range comparisons. Stored NaNs (keys included,
// since deep-look D-36) encode to sort in the same place, so a scan's
// order and this comparison agree.
func cmpFloat(a, b float64) int {
	an, bn := math.IsNaN(a), math.IsNaN(b)
	switch {
	case an && bn:
		return 0
	case an:
		return 1
	case bn:
		return -1
	}
	return cmp.Compare(a, b)
}

func btoi(b bool) int {
	if b {
		return 1
	}
	return 0
}

// --- statement executors ---

func (d *DB) execSelect(s *Select) (*Result, error) {
	return d.execSelectMode(s, selectMode{cutoff: -1})
}

// selectMode changes how execSelectMode collects. execSelect's mode
// collects every row the join yields, up to OFFSET+LIMIT when no sort
// has to see them all.
type selectMode struct {
	// distinct drops an output row equal to one already collected, as
	// the join yields it: SELECT DISTINCT's plain shape (no aggregate,
	// no window), from execSelectDistinct, which has stripped ORDER BY,
	// OFFSET and LIMIT from the statement. Only distinct rows are held,
	// in first-arrival order, which is the order dedupRows keeps (NP-47).
	distinct bool
	// cutoff, with distinct, stops the join once that many distinct rows
	// are held (the outer OFFSET+LIMIT when nothing re-sorts them); -1
	// reads every row.
	cutoff int64
	// sink, when set, takes the rows as the join yields them instead of
	// a collected Result (stream.go, NP-49), provided nothing has to see
	// them all first: no sort left after orderedScan, no set-returning
	// select list. Otherwise it is ignored and the rows materialize.
	sink *RowSink
}

// selectRun is one execSelectMode's mutable state. The row callbacks
// are closures handed to the join, which keeps them (joinRun.yield), so
// each variable they captured and assigned used to move to the heap on
// its own: the collected rows, the sort keys, the top-N collector, the
// evaluation env and its per-row copy, the error slot, and the project
// closure itself, seven allocations every SELECT paid, a point select
// included. Gathered here and reached through one pointer, they are
// one (NP-47).
type selectRun struct {
	s    *Select
	mode selectMode

	rows  [][]any     // full combined rows; projected after sort/limit
	proj  []projEntry // projected column ordinals and literals
	keys  []sortKey
	exprs []Expr // evaluated per row, appended after the combined columns
	top   *topN  // set when ORDER BY ... LIMIT collects through a bounded heap

	env exEnv // the join's
	// rowEnv is the expression items' env, its .row swapped per row. A
	// fresh copy per expression per row escaped to the heap (evalEx
	// takes a pointer): millions of allocations on large scans for no
	// benefit, since evaluation never retains the env past the call
	// (subqueries build their own, linking outer only for the call's
	// duration). runJoin mutates env.row for join predicates, so the
	// items get their own env rather than sharing.
	rowEnv exEnv
	budget rowBudget
	err    error

	// distinct mode: seen holds the hash key of every output row
	// collected; kb and out are the scratch one key is built in. ext
	// extends a lent row with the expression values before it is judged
	// (a top-N collector keeps its own, topN.ext).
	seen map[string]bool
	kb   []byte
	out  []any
	ext  []any

	// streaming (emit): skip counts the OFFSET rows still to drop, sent
	// the rows delivered to mode.sink.
	skip int64
	sent int64
}

func (d *DB) execSelectMode(s *Select, mode selectMode) (*Result, error) {
	res := &Result{}
	r := &selectRun{s: s, mode: mode}
	err := d.read(func(tx *bytdb.Txn) error {
		fp, err := prepareFrom(d.lookup(tx.TableShared), s.From, s.Where)
		if err != nil {
			return err
		}
		fp.flip = true             // rows are unordered until sorted: either hash build will do (NP-44)
		fp.readColumnsOf(s, d, tx) // scans decode only what s can read (D-39, N-117)
		sc := fp.sc
		var exprs []Expr
		if r.proj, exprs, err = projectSelect(sc, s, res); err != nil {
			return err
		}
		if r.keys, exprs, err = buildSortKeys(sc, s, res.Cols, r.proj, exprs); err != nil {
			return err
		}
		r.exprs = exprs
		// LIMIT 0 returns no row whatever the join would yield, so the
		// join does not run (NP-47); the statement still resolves and
		// types everything above. Postgres's Limit node does not pull
		// from its input either. A UNION ALL ... LIMIT runs the arms
		// past its limit this way (execUnion), for their column types.
		if s.Limit == 0 {
			return nil
		}
		// Set-returning calls in the select list or ORDER BY become
		// placeholders, and each joined row expands into one row per
		// lock-step step, level by level when calls nest (srf.go). nil,
		// the usual case, leaves the row path below exactly as it was.
		srf := selectSRFs(exprs)
		// When the sole table's scan can yield rows already in ORDER BY
		// order, plan it that way and drop the sort keys: collection then
		// stops at OFFSET+LIMIT and sortOffsetProject skips the sort.
		if p, elim, err := orderedScan(fp, s, r.keys); err != nil {
			return err
		} else if elim {
			fp.steps[0].plan = p
			r.keys = nil
		}
		r.env = exEnv{d: d, tx: tx, sc: sc, subs: newSubMemo(), outer: d.outer}
		r.rowEnv = r.env
		// The collected rows are this SELECT's whole materialization
		// (ORDER BY sorts them in place), so they are what the result
		// row cap and the memory ceiling police. See rowbudget.go.
		r.budget = d.budget()
		// A sort under a LIMIT needs only the best OFFSET+LIMIT rows: a
		// bounded heap keeps those and the budget sees only them (topn.go,
		// deep-look D-43).
		if len(r.keys) > 0 && s.Limit >= 0 {
			r.top = newTopN(r.keys, satAdd(s.Offset, s.Limit))
		}
		if mode.distinct {
			r.seen = map[string]bool{}
		}
		// The joined rows are lent (NP-39) whenever nothing keeps them
		// as they come: top-N copies only the rows that make its heap
		// (for ORDER BY x LIMIT 10 over 100k rows, a few dozen), DISTINCT
		// only the rows it has not seen, and a set-returning select list
		// copies every row it expands. Every other row is kept as is in
		// rows, so it is handed over (runJoin), which copies a lent scan
		// row once the WHERE has passed it.
		join := runJoin
		if r.top != nil || r.seen != nil || srf != nil {
			join = runJoinLent
		}
		lent := (r.top != nil || r.seen != nil) && srf == nil && lendRows
		// Streaming (NP-49): the rows already come in result order, so
		// each goes to the sink as the join yields it, OFFSET skipped and
		// LIMIT counted here. Nothing is kept, so rows are lent and the
		// row budget is never charged (stream.go says why).
		if mode.sink != nil && len(r.keys) == 0 && srf == nil && !mode.distinct {
			if err := mode.sink.header(res.Cols, res.Types); err != nil {
				return err
			}
			r.skip = max(s.Offset, 0)
			r.out = make([]any, len(r.proj))
			err = runJoinLent(tx, fp, &r.env, func(vals []any) bool {
				r.rowEnv.row = vals[:sc.width]
				return r.emit(vals)
			})
			if err != nil {
				return err
			}
			return r.err
		}
		// With no ORDER BY the join order is the result order, so
		// collection can end at OFFSET+LIMIT rows.
		err = join(tx, fp, &r.env, func(vals []any) bool {
			r.rowEnv.row = vals[:sc.width]
			if srf == nil {
				return r.project(vals, lent)
			}
			// Each step of the set functions is its own output row: a
			// fresh copy of the joined columns, since the steps' rows are
			// all kept. An input row whose sets are all empty yields
			// nothing, as in Postgres.
			more := true
			if e := srf.run(&r.rowEnv, func() bool {
				row := make([]any, sc.width, sc.width+len(r.exprs))
				copy(row, vals[:sc.width])
				more = r.project(row, false)
				return more
			}); e != nil {
				r.err = e
				return false
			}
			return more
		})
		if err != nil {
			return err
		}
		return r.err
	})
	if err != nil {
		return nil, err
	}
	if mode.sink.streaming() {
		return res, nil // the rows went to the sink: Cols and Types only
	}
	rows, keys := r.rows, r.keys
	if r.top != nil {
		rows, keys = r.top.sorted(), nil // already in order
	}
	sortOffsetProject(res, rows, keys, r.proj, s.Offset, s.Limit)
	return res, nil
}

// project appends the evaluated expressions to one combined row and
// collects it; false stops the join (an error, or the collection's end
// reached with no sort to wait for). lent says vals is not this
// SELECT's to keep (runJoinLent): it is then never appended to — a lent
// row may be a shared slice with spare capacity, which append would
// write into — and is copied only if it is kept. The extended row is
// built in a scratch slice reused row to row (topN.ext, or r.ext).
func (r *selectRun) project(vals []any, lent bool) bool {
	extend := lent && len(r.exprs) > 0
	if extend {
		if r.top != nil {
			vals = append(r.top.ext[:0], vals...)
		} else {
			vals = append(r.ext[:0], vals...)
		}
	}
	for _, ex := range r.exprs {
		v, e := evalEx(&r.rowEnv, ex)
		if e != nil {
			r.err = e
			return false
		}
		vals = append(vals, v)
	}
	if extend { // keep any capacity the appends grew
		if r.top != nil {
			r.top.ext = vals
		} else {
			r.ext = vals
		}
	}
	if r.top != nil {
		var grew bool
		if lent {
			grew = r.top.offer(vals)
		} else {
			grew = r.top.add(vals)
		}
		// Charged only when the heap grew: its size is otherwise the
		// one already charged (topN.put, NP-47).
		if grew {
			r.err = r.budget.check(r.top.held())
		}
		return r.err == nil
	}
	if r.seen != nil {
		fresh, err := r.firstSeen(vals)
		if err != nil {
			r.err = err
			return false
		}
		if !fresh {
			return true // a repeat: dropped, and the join goes on
		}
		if lent {
			vals = slices.Clone(vals)
		}
	}
	r.rows = append(r.rows, vals)
	if r.err = r.budget.check(len(r.rows)); r.err != nil {
		return false
	}
	if r.seen != nil {
		return r.mode.cutoff < 0 || int64(len(r.rows)) < r.mode.cutoff
	}
	return len(r.keys) > 0 || r.s.Limit < 0 || int64(len(r.rows)) < satAdd(r.s.Offset, r.s.Limit)
}

// emit evaluates one lent combined row's expressions and hands its
// projection to the sink; false stops the join (an error, or LIMIT
// reached). OFFSET rows are evaluated before they are dropped, as the
// materialized path evaluates every collected row: an error in a
// skipped row still fails the statement, as it does in Postgres. The
// extended row and the projected row are scratch slices reused row to
// row (r.ext, r.out); the sink is told the projected one is lent.
func (r *selectRun) emit(vals []any) bool {
	if len(r.exprs) > 0 {
		vals = append(r.ext[:0], vals...)
		for _, ex := range r.exprs {
			v, e := evalEx(&r.rowEnv, ex)
			if e != nil {
				r.err = e
				return false
			}
			vals = append(vals, v)
		}
		r.ext = vals
	}
	if r.skip > 0 {
		r.skip--
		return true
	}
	out := r.out
	for j, pe := range r.proj {
		if pe.ord < 0 {
			out[j] = pe.lit
		} else {
			out[j] = vals[pe.ord]
		}
	}
	if r.err = r.mode.sink.Row(out); r.err != nil {
		return false
	}
	r.sent++
	return r.s.Limit < 0 || r.sent < r.s.Limit
}

// firstSeen reports whether the output row a combined row projects to
// is new, recording it if so. The key is the projected row's hash key,
// the one dedupRows computes over the finished result's rows, so the
// rows kept and their order are dedupRows' exactly.
func (r *selectRun) firstSeen(vals []any) (bool, error) {
	out := r.out[:0]
	for _, pe := range r.proj {
		if pe.ord < 0 {
			out = append(out, pe.lit)
		} else {
			out = append(out, vals[pe.ord])
		}
	}
	r.out = out
	kb, err := appendHashKey(r.kb[:0], out)
	r.kb = kb
	if err != nil {
		return false, serr.Wrap(err, "op", "encode row for dedup")
	}
	if r.seen[string(kb)] {
		return false, nil
	}
	r.seen[string(kb)] = true
	return true, nil
}

// sortOffsetProject finishes a non-grouped result: a stable multi-key
// sort (skipped when there are no keys), then OFFSET/LIMIT, then
// projection of each combined row down to the output columns. It fills
// res.Rows. Shared by the plain and window SELECT paths.
func sortOffsetProject(res *Result, rows [][]any, keys []sortKey, proj []projEntry, offset, limit int64) {
	if len(keys) > 0 {
		slices.SortStableFunc(rows, func(a, b []any) int {
			for _, k := range keys {
				c := k.cmp(a[k.ord], b[k.ord])
				if c != 0 {
					return c
				}
			}
			return 0
		})
	}
	if offset > 0 {
		if offset >= int64(len(rows)) {
			rows = nil
		} else {
			rows = rows[offset:]
		}
	}
	if limit >= 0 && int64(len(rows)) > limit {
		rows = rows[:limit]
	}
	res.Rows = make([][]any, len(rows))
	for i, r := range rows {
		out := make([]any, len(proj))
		for j, pe := range proj {
			if pe.ord < 0 {
				out[j] = pe.lit
			} else {
				out[j] = r[pe.ord]
			}
		}
		res.Rows[i] = out
	}
}

// satAdd is a + b clamped to the int64 range instead of wrapping. The
// collection cutoff above is OFFSET+LIMIT; huge (but individually
// valid) values would wrap that sum negative and silently truncate
// the result after the first row. substring and overlay use it for
// position arithmetic on user-supplied counts, which may be negative
// (NP-25).
func satAdd(a, b int64) int64 {
	c := a + b
	switch {
	case b > 0 && c < a:
		return math.MaxInt64
	case b < 0 && c > a:
		return math.MinInt64
	}
	return c
}

type sortKey struct {
	ord   int
	desc  bool
	nulls NullsOrder
	// arr: the key is text[], ordered element by element rather than by
	// its literal's text (array_order.go, N-139).
	arr bool
}

// cmp orders two values of this key (see keyCmpArr).
func (k sortKey) cmp(a, b any) int { return keyCmpArr(a, b, k.desc, k.nulls, k.arr) }

// keyCmpArr orders two values of one ORDER BY key: orderCmp (NULLs
// last), reversed for DESC, with an explicit NULLS FIRST/LAST placing a
// NULL against a value whatever the direction, and arr ordering a text[]
// key element by element (N-139). Every sort — plain, DISTINCT, top-N,
// aggregate, window — compares through it.
func keyCmpArr(a, b any, desc bool, nulls NullsOrder, arr bool) int {
	if nulls != NullsDefault && (a == nil) != (b == nil) {
		if (a == nil) == (nulls == NullsFirst) {
			return -1
		}
		return 1
	}
	c := orderCmpArr(a, b, arr)
	if desc {
		c = -c
	}
	return c
}

// buildSortKeys resolves a SELECT's ORDER BY into combined-row sort
// keys: select-list ordinals (ORDER BY n), output column names, hidden
// sort expressions (appended to exprs, evaluated per row like select
// items), or FROM columns. It returns the keys and the possibly-extended
// exprs. cols are the output names projectSelect gave res, one per proj
// entry.
func buildSortKeys(sc *scope, s *Select, cols []string, proj []projEntry, exprs []Expr) ([]sortKey, []Expr, error) {
	var keys []sortKey
	for _, o := range s.OrderBy {
		if o.IsLit { // ORDER BY n: a select-list position
			pe, err := ordinalEntry(o.Lit, proj)
			if err != nil {
				return nil, nil, err
			}
			if pe.ord >= 0 {
				keys = append(keys, sortKey{pe.ord, o.Desc, o.Nulls, false})
			}
			continue // a literal output is a constant key: no effect
		}
		if o.Ex != nil { // a hidden sort expression, appended like an item
			keys = append(keys, sortKey{sc.width + len(exprs), o.Desc, o.Nulls, false})
			exprs = append(exprs, o.Ex)
			continue
		}
		// A bare name matching an output column's name sorts by that
		// output, ahead of any FROM column of the same name — whether
		// the name was written (AS) or derived (count, upper,
		// ?column?). See outputByName for the rule (N-085). The length
		// guard is defensive: projectSelect appends one name per entry.
		if o.Col.Table == "" && len(cols) == len(proj) {
			i, err := outputByName("ORDER BY", cols, o.Col.Name, func(a, b int) bool {
				return sameProjEntry(sc, proj, exprs, a, b)
			})
			if err != nil {
				return nil, nil, err
			}
			if i >= 0 {
				if pe := proj[i]; pe.ord >= 0 {
					keys = append(keys, sortKey{pe.ord, o.Desc, o.Nulls, false})
				}
				continue // a literal output is a constant key: no effect
			}
		}
		ord, err := sc.resolve(o.Col)
		if err != nil {
			return nil, nil, err
		}
		keys = append(keys, sortKey{ord, o.Desc, o.Nulls, false})
	}
	// A text[] key orders element by element (N-139): its type is the
	// FROM column's, or the select item's or hidden expression's that
	// the ordinal points at past the FROM columns.
	for i, k := range keys {
		var t bytdb.ColType
		if k.ord < sc.width {
			t = sc.column(k.ord).Type
		} else if j := k.ord - sc.width; j < len(exprs) {
			t = exprType(sc, exprs[j])
		}
		keys[i].arr = t == bytdb.TTextArray
	}
	return keys, exprs, nil
}

// orderedScan decides, for a single-table non-aggregate, non-window
// SELECT, whether the table's scan can yield rows already in ORDER BY
// order. It returns the order-aware plan for the sole table and whether
// the sort (and, under a LIMIT, the tail rows) can be skipped. Not
// eligible -> (nil, false): the caller keeps the ordinary plan and
// sorts. Every sort key must be a base column of the table; an ORDER BY
// expression (ord past the table's width) forces the sort.
func orderedScan(fp *fromPlan, s *Select, keys []sortKey) (*plan, bool, error) {
	if len(keys) == 0 || len(fp.steps) != 1 {
		return nil, false, nil
	}
	step := &fp.steps[0]
	if step.st.rows != nil || len(step.tmpls) != 0 {
		return nil, false, nil
	}
	width := len(step.st.desc.Columns)
	for _, k := range keys {
		// A text[] key orders element by element, which the stored
		// (literal text) order of an index or primary key does not
		// follow (N-139), so it is always sorted.
		if k.ord < 0 || k.ord >= width || k.arr {
			return nil, false, nil
		}
	}
	p, elim, err := chooseOrderedPlan(step.st.desc, step.st.name, combineStatic(step.static), keys, s.Limit >= 0, step.probes)
	// A point get here reads one row once per statement, so its mask
	// would cost more to compute (a walk of the statement's names) than
	// skipping a few columns of one row saves; see the inner-step case
	// in joinRun.rec, which does mask gets (N-146).
	if err == nil && p.get == nil {
		p.cols = step.needCols()
	}
	return p, elim, err
}

// combineStatic folds a step's static conjuncts into one condition, as
// rec does before planning a scan.
func combineStatic(static []BoolExpr) BoolExpr {
	switch len(static) {
	case 0:
		return nil
	case 1:
		return static[0]
	default:
		return &And{Exprs: static}
	}
}

// projEntry is one projected output: a combined-row ordinal, or a
// literal (ord < 0).
type projEntry struct {
	ord int
	lit any
}

// projectSelect resolves a non-aggregate select list against the FROM
// scope: the projection entries, with the column names and types
// appended to res. Expression items come back in exprs; they are
// evaluated per row and appended to the combined row, and their
// projection ordinals point past sc.width accordingly.
func projectSelect(sc *scope, s *Select, res *Result) (proj []projEntry, exprs []Expr, err error) {
	project := func(st scopeTable) {
		for i, c := range st.desc.Columns {
			proj = append(proj, projEntry{ord: st.off + i})
			res.Cols = append(res.Cols, c.Name)
			res.Types = append(res.Types, c.Type)
		}
	}
	name := func(it SelectItem, def string) string {
		if it.As != "" {
			return it.As
		}
		return def
	}
	if s.Star {
		if len(sc.tables) == 0 {
			return nil, nil, serr.New("SELECT * requires a FROM clause")
		}
		for _, st := range sc.tables {
			project(st)
		}
		return proj, nil, nil
	}
	for _, it := range s.Items {
		switch {
		case it.Ex != nil:
			proj = append(proj, projEntry{ord: sc.width + len(exprs)})
			res.Cols = append(res.Cols, name(it, exprName(it.Ex)))
			res.Types = append(res.Types, exprType(sc, it.Ex))
			exprs = append(exprs, it.Ex)
			continue
		case it.IsLit:
			proj = append(proj, projEntry{ord: -1, lit: it.Lit})
			res.Cols = append(res.Cols, name(it, it.LitName))
			res.Types = append(res.Types, litType(it.Lit))
			continue
		case it.Star: // t.*, or a bare * beside other items (N-108)
			sts, err := sc.starTables(it)
			if err != nil {
				return nil, nil, err
			}
			for _, st := range sts {
				project(st)
			}
			continue
		}
		ord, err := sc.resolve(it.Col)
		if err != nil {
			return nil, nil, err
		}
		proj = append(proj, projEntry{ord: ord})
		c := sc.column(ord)
		res.Cols = append(res.Cols, name(it, c.Name))
		res.Types = append(res.Types, c.Type)
	}
	return proj, exprs, nil
}

// outputByName finds the output column a bare name in ORDER BY or
// GROUP BY (clause) denotes, by Postgres's SQL92 rule
// (findTargetlistEntrySQL92): the name is compared with every output
// column's name — the AS alias when there is one, otherwise the name
// the column was given (count for count(*), upper for upper(x),
// ?column? for x+1, a column's own name). It returns the first match's
// index, or -1 when nothing matches and the caller falls back to FROM
// columns.
//
// Several outputs may carry the name. That is only an error when they
// are different expressions — 42702 `ORDER BY "min" is ambiguous` for
// min(a), min(b) — while `select a, a ... order by a` and two identical
// count(*) items are fine. same(i, j) decides "different" for the
// caller, which knows how its outputs are represented.
//
// Until N-085 only an AS alias matched here, so ORDER BY count after
// an unaliased count(*) reported `column "count" does not exist`, and
// an implicit name that shadows a FROM column (select age::text ...
// order by age) sorted by the FROM column instead of the output.
func outputByName(clause string, cols []string, name string, same func(i, j int) bool) (int, error) {
	found := -1
	for i, c := range cols {
		if c != name {
			continue
		}
		if found < 0 {
			found = i
			continue // keep scanning: a later match may make it ambiguous
		}
		if !same(found, i) {
			return -1, serr.New(clause+` "`+name+`" is ambiguous`, "column", name)
		}
	}
	return found, nil
}

// sameProjEntry reports whether two projected outputs of a plain
// SELECT are the same expression, for outputByName's ambiguity test.
// A FROM column is its ordinal, a literal its typed value, and an
// expression item its canonical key (exprKey, under which city and
// users.city agree). Mixed kinds compare by key too, so `age` and an
// expression that is just a column agree.
func sameProjEntry(sc *scope, proj []projEntry, exprs []Expr, i, j int) bool {
	// key renders entry n canonically; ok=false when it cannot (an
	// expression exprKey refuses).
	key := func(n int) (string, bool) {
		pe := proj[n]
		switch {
		case pe.ord < 0: // literal output; the format matches writeExprKey's ExLit
			return fmt.Sprintf("l(%T:%v)", pe.lit, pe.lit), true
		case pe.ord < sc.width: // a FROM column
			return fmt.Sprintf("c%d", pe.ord), true
		}
		k, err := exprKey(sc, exprs[pe.ord-sc.width])
		return k, err == nil
	}
	ki, oki := key(i)
	kj, okj := key(j)
	if oki && okj && ki == kj {
		return true
	}
	var ei, ej Expr
	if pe := proj[i]; pe.ord >= sc.width {
		ei = exprs[pe.ord-sc.width]
	}
	if pe := proj[j]; pe.ord >= sc.width {
		ej = exprs[pe.ord-sc.width]
	}
	return sameItemExpr(ei, ej)
}

// sameItemExpr is the structural fallback when exprKey cannot decide:
// exprKey renders aggregates and subqueries by pointer (so they never
// match a GROUP BY key), which would make two identical count(*) items
// look different. Two such expressions written the same way are equal
// trees. A miss here only costs a spurious "ambiguous" error on two
// differently-spelled equal expressions (count(age) beside
// count(u.age)), never a wrong sort.
func sameItemExpr(a, b Expr) bool {
	return a != nil && b != nil && reflect.DeepEqual(a, b)
}

// litType is the column type a literal select item reports.
func litType(v any) bytdb.ColType {
	switch v.(type) {
	case int64:
		return bytdb.TInt
	case float64:
		return bytdb.TFloat
	case bytdb.Decimal:
		return bytdb.TNumeric
	case bytdb.Interval:
		return bytdb.TInterval
	case bytdb.CIText:
		return bytdb.TCIText
	case bytdb.JSONB:
		return bytdb.TJSONB
	case bool:
		return bytdb.TBool
	case []byte:
		return bytdb.TBytes
	}
	return bytdb.TString // strings and NULL
}

// ordinalEntry resolves ORDER BY n to the n-th projection entry.
func ordinalEntry(lit any, proj []projEntry) (projEntry, error) {
	n, ok := lit.(int64)
	if !ok {
		return projEntry{}, serr.New("non-integer constant in ORDER BY")
	}
	if n < 1 || int(n) > len(proj) {
		return projEntry{}, serr.New("ORDER BY position is not in the select list",
			"position", fmt.Sprint(n))
	}
	return proj[n-1], nil
}

// orderCmp is compareVals for sorting: NULLs order last ascending
// (and so first descending), per Postgres defaults.
func orderCmp(a, b any) int { return orderCmpArr(a, b, false) }

// orderCmpArr is orderCmp with text[] ordering when arr is set.
func orderCmpArr(a, b any, arr bool) int {
	switch {
	case a == nil && b == nil:
		return 0
	case a == nil:
		return 1
	case b == nil:
		return -1
	}
	c, _ := compareValsArr(a, b, arr)
	return c
}

// retProj is a resolved RETURNING clause: the projection over the
// target table's row shape, ready to map each affected row to an
// output row. Built inside the statement's transaction so the column
// set matches the descriptor the writes run against.
type retProj struct {
	env   *exEnv
	proj  []projEntry
	exprs []Expr
}

// prepareReturning resolves a DML statement's RETURNING clause against
// its target table, filling res.Cols and res.Types. A statement
// without the clause resolves to nil — the executor's signal to skip
// row collection entirely.
//
// RETURNING runs per affected row, after that row's write, so a
// subquery in it reads through the statement's view (sv, N-127): the
// state before the statement's first write, as under Postgres's
// statement snapshot.
func (d *DB) prepareReturning(sv *stmtView, table string, desc *bytdb.TableDesc, r *Returning, res *Result) (*retProj, error) {
	if !r.hasReturning() {
		return nil, nil
	}
	rtx, err := sv.readTx(returningHasSub(r))
	if err != nil {
		return nil, err
	}
	env := d.tableEnv(rtx, table, desc)
	// Writes land between runs only if the subqueries read the live
	// transaction, and they never do: readTx gave them the view, which
	// no write of the statement reaches (keepHashes).
	env.subs.writesBetween = rtx == sv.tx
	proj, exprs, err := projectSelect(env.sc, r.retSelect(), res)
	if err != nil {
		return nil, err
	}
	return &retProj{env: env, proj: proj, exprs: exprs}, nil
}

// prepareReturningJoined resolves RETURNING for UPDATE ... FROM and
// DELETE ... USING against the joined scope the statement matched rows
// in (joinEnv.sc: the target under its alias, then the FROM / USING
// items), as Postgres scopes it: RETURNING p.id, b.w reads the joined
// table's column, and RETURNING * lists the target's columns and then
// every FROM item's. It used to resolve against the target alone, so
// any reference to a FROM table failed with 42P01 (N-138).
//
// Each output row is then the target's row (post-update for UPDATE,
// pre-delete for DELETE) followed by the FROM items' values of the
// combination that matched it, the same layout as joinEnv's rows. The
// env is a copy with its own subquery memo, flagged as RETURNING's
// (writesBetween), so it shares no row or memo with the join's env.
//
// Its subqueries read through the statement's view, as prepareReturning's
// do; the join's own env keeps the live transaction.
func (d *DB) prepareReturningJoined(joinEnv *exEnv, sv *stmtView, r *Returning, res *Result) (*retProj, error) {
	if !r.hasReturning() {
		return nil, nil
	}
	rtx, err := sv.readTx(returningHasSub(r))
	if err != nil {
		return nil, err
	}
	env := *joinEnv
	env.tx = rtx
	env.row = nil
	env.subs = newSubMemo()
	env.subs.writesBetween = rtx == sv.tx // see prepareReturning
	proj, exprs, err := projectSelect(env.sc, r.retSelect(), res)
	if err != nil {
		return nil, err
	}
	return &retProj{env: &env, proj: proj, exprs: exprs}, nil
}

// row projects one affected row (full values in declared column order)
// to a RETURNING output row, evaluating expression items against it —
// the same combined-row convention as execSelect: expression results
// append past the table's width, where the projection ordinals expect
// them.
func (rp *retProj) row(vals []any) ([]any, error) {
	combined := vals
	if len(rp.exprs) > 0 {
		combined = slices.Clone(vals)
		rowEnv := *rp.env // one copy per row, not per expression
		rowEnv.row = vals
		for _, ex := range rp.exprs {
			v, err := evalEx(&rowEnv, ex)
			if err != nil {
				return nil, err
			}
			combined = append(combined, v)
		}
	}
	out := make([]any, len(rp.proj))
	for j, pe := range rp.proj {
		if pe.ord < 0 {
			out[j] = pe.lit
		} else {
			out[j] = combined[pe.ord]
		}
	}
	return out, nil
}

// columnDefaults parses each column's stored DEFAULT into its
// insert-ready value, coerced to the column type; nil entries mean
// no default (insert NULL). ExprDefault markers evaluate here, which
// is once per INSERT statement — every row of a multi-row insert
// (and every now() column) shares the one instant, the statement-
// granular cousin of Postgres freezing now() per transaction. The
// stored marker text is unquoted, so it can never collide with a
// constant string default (renderLit quotes those).
//
// DML reads them through cachedDefaults (desccache.go), which keeps the
// literal ones per descriptor and calls columnDefault for the rest.
func columnDefaults(desc *bytdb.TableDesc) ([]any, error) {
	out := make([]any, len(desc.Columns))
	now := time.Now().UTC()
	for i := range desc.Columns {
		c := &desc.Columns[i]
		if c.Default == "" {
			continue
		}
		v, err := columnDefault(c, now)
		if err != nil {
			return nil, err
		}
		out[i] = v
	}
	return out, nil
}

// columnDefault is one column's insert-ready default (c.Default is
// set), with now the statement's clock for now() and current_date.
func columnDefault(c *bytdb.Column, now time.Time) (any, error) {
	var v any
	var err error
	switch c.Default {
	case string(DefaultRandomUUID):
		// Per row, not per statement: the insert path evaluates an
		// expression value for each row it fills (resolveExprValues),
		// so every row draws its own uuid.
		return &ExFunc{Name: "gen_random_uuid"}, nil
	case string(DefaultNow):
		v = now
	case string(DefaultCurrentDate):
		// Truncate before coercing: on a timestamp column the date
		// must land as midnight UTC, not the current instant.
		v = time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, time.UTC)
	default:
		if v, err = parseStoredLiteral(c.Default); err != nil {
			return nil, serr.Wrap(err, "op", "parse column default", "column", c.Name)
		}
	}
	out, err := coerceLitCol(v, c)
	if err != nil {
		return nil, serr.Wrap(err, "op", "parse column default", "column", c.Name)
	}
	return out, nil
}

// resolveDefaultMarkers replaces DEFAULT-keyword values with the
// column's default (NULL without one). Full-arity rows alias the
// statement's parsed AST, so a row carrying a marker is cloned before
// the write — prepared statements re-execute against the original.
func resolveDefaultMarkers(vals, defaults []any) []any {
	cloned := false
	for i, v := range vals {
		if _, ok := v.(defaultMarker); !ok {
			continue
		}
		if !cloned {
			vals, cloned = slices.Clone(vals), true
		}
		if i < len(defaults) { // arity mismatches error at the engine
			vals[i] = defaults[i]
		} else {
			vals[i] = nil
		}
	}
	return vals
}

// resolveExprValues evaluates each expression value in an INSERT row
// (nextval('s'), 1+2, a scalar subquery) down to a plain value the
// engine can store. VALUES has no input row, so env carries an empty
// scope: a column reference fails as an undefined column, as it should.
// Like resolveDefaultMarkers, the slice may alias the parsed AST, so
// it is cloned before the first in-place write — prepared statements
// re-execute (and re-evaluate volatile calls like nextval) against
// the original tree.
func resolveExprValues(env *exEnv, vals []any) ([]any, error) {
	cloned := false
	for i, v := range vals {
		ex, ok := v.(Expr)
		if !ok {
			continue
		}
		out, err := evalEx(env, ex)
		if err != nil {
			return nil, err
		}
		if !cloned {
			vals, cloned = slices.Clone(vals), true
		}
		vals[i] = out
	}
	return vals, nil
}

func (d *DB) execInsert(s *Insert) (*Result, error) {
	res := &Result{}
	affected := 0
	err := d.write(func(tx *bytdb.Txn) error {
		desc := tx.TableShared(s.Table)
		if desc == nil {
			return noSuchTable(s.Table)
		}
		// The statement snapshot for the clauses evaluated in between
		// its writes: VALUES rows, DO UPDATE, RETURNING (N-127).
		sv := &stmtView{tx: tx}
		defer sv.close()
		// The clauses that read the target's row know it by this name.
		// Everything else here (CHECK, foreign keys, errors) is about the
		// table, and keeps its own.
		name := targetName(s.Table, s.Alias)
		ret, err := d.prepareReturning(sv, name, desc, &s.Returning, res)
		if err != nil {
			return err
		}
		// RETURNING accumulates one output row per affected row; it is
		// a result set like any SELECT's and held to the same budget.
		retBudget := d.budget()
		// With a column list, unnamed columns insert as NULL.
		var ords []int
		if s.Cols != nil {
			for _, name := range s.Cols {
				ord := desc.ColIndex(name)
				if ord < 0 {
					return noSuchColumn(s.Table, name)
				}
				ords = append(ords, ord)
			}
		}
		checks, err := cachedChecks(desc) // per descriptor (desccache.go)
		if err != nil {
			return err
		}
		defaults, err := cachedDefaults(desc)
		if err != nil {
			return err
		}
		up, err := d.prepareUpsert(sv, s.Table, name, desc, s.Conflict, checks)
		if err != nil {
			return err
		}
		recheck := newParentKeyRecheck(s.Table, desc) // used by DO UPDATE only
		// Child-side foreign keys are checked at end of statement (D-31):
		// INSERT INTO node VALUES (1, 2), (2, NULL) must not depend on
		// which row comes first.
		childFKs := d.newChildFKQueue(desc)
		var env *exEnv
		if len(checks) > 0 {
			env = d.tableEnv(tx, s.Table, desc)
		}
		// The environment expression values evaluate in: transaction and
		// DB for nextval/subqueries, an empty scope so column references
		// fail. Built once; VALUES expressions never read a row.
		// Seeding the subquery memo here gives uncorrelated subqueries in
		// VALUES statement-snapshot semantics (evaluated once), matching
		// Postgres rather than re-running per VALUES row. Each row is
		// evaluated just before its write, so a subquery in a later row
		// reads through the statement's view, not past the rows written
		// before it (N-127).
		vtx, err := sv.readTx(valuesHaveSub(s.Rows))
		if err != nil {
			return err
		}
		venv := &exEnv{d: d, tx: vtx, sc: &scope{}, subs: newSubMemo()}
		// Without ON CONFLICT every row is exactly one write, so a batch
		// that cannot fit under the transaction write cap is refused
		// whole, before the first row is staged. With ON CONFLICT the
		// row count is only an upper bound (DO NOTHING writes nothing),
		// so the per-row charge in Txn.InsertReturning decides instead.
		rows := s.Rows
		if s.Query != nil {
			// INSERT ... SELECT: the query runs inside this write
			// transaction, so it reads the snapshot the inserts land in
			// (and never the rows it is inserting), and its rows are the
			// values (deep-look D-52).
			dq := *d
			dq.tx = tx
			qres, err := dq.execSelectWith(s.Query)
			if err != nil {
				return err
			}
			width := len(desc.Columns)
			if s.Cols != nil {
				width = len(s.Cols)
			}
			switch {
			case len(qres.Cols) > width:
				return serr.New("INSERT has more expressions than target columns", "table", s.Table)
			case len(qres.Cols) < width && s.Cols != nil:
				return serr.New("INSERT has more target columns than expressions", "table", s.Table)
			}
			rows = make([][]any, len(qres.Rows))
			for i, r := range qres.Rows {
				row := make([]any, len(r))
				copy(row, r)
				rows[i] = row
			}
			// A query column landing in a money column is converted as
			// Postgres's assignment cast does (N-053): an integer or
			// numeric is whole units, the runtime value is cents. One
			// landing in a text column of another type is its text
			// output, the assignment cast to text (N-080).
			for j, qt := range qres.Types {
				ord := j
				if ords != nil {
					ord = ords[j]
				}
				if ord < len(desc.Columns) && desc.Columns[ord].Type == bytdb.TString && textAssignable(qt) {
					for _, row := range rows {
						if j < len(row) && row[j] != nil {
							if row[j], err = castValFrom(venv, row[j], qt, "text"); err != nil {
								return err
							}
						}
					}
					continue
				}
				if ord >= len(desc.Columns) || desc.Columns[ord].Type != bytdb.TMoney || qt == bytdb.TMoney {
					continue
				}
				if qt == bytdb.TFloat {
					return serr.New(`column "`+desc.Columns[ord].Name+`" is of type money but expression is of type double precision`,
						"hint", "You will need to rewrite or cast the expression.")
				}
				for _, row := range rows {
					if j < len(row) && row[j] != nil {
						if row[j], err = moneyAssign(row[j]); err != nil {
							return err
						}
					}
				}
			}
		}
		// Without a column list, rows shorter than the table fill its
		// first columns and the rest take their defaults — Postgres's
		// rule for both VALUES and a query (deep-look D-52). Longer rows
		// fall through to the engine's arity error.
		colList := s.Cols != nil
		if !colList && len(rows) > 0 && len(rows[0]) < len(desc.Columns) {
			colList = true
			ords = make([]int, len(rows[0]))
			for i := range ords {
				ords[i] = i
			}
		}
		if up == nil {
			if err := tx.CheckWrites(int64(len(rows))); err != nil {
				return serr.Wrap(err, "op", "insert", "table", s.Table)
			}
		}
		polls := 0
		for _, row := range rows {
			// A bulk INSERT ... SELECT or a huge VALUES list writes from
			// memory, with no scan to poll (NP-19).
			if err := pollCancel(d.ctx, &polls); err != nil {
				return err
			}
			vals := row
			// s.Cols (not ords) is the column-list signal: DEFAULT VALUES
			// parses as an empty list, where ords stays nil too.
			if colList {
				if len(row) != len(ords) {
					return serr.New("INSERT row has wrong number of values", "table", s.Table)
				}
				// Unnamed columns take their defaults (nil entries are the
				// old insert-as-NULL behavior).
				vals = slices.Clone(defaults)
				for i, ord := range ords {
					vals[ord] = row[i]
				}
			}
			vals = resolveDefaultMarkers(vals, defaults)
			if vals, err = resolveExprValues(venv, vals); err != nil {
				return err
			}
			// CHECK constraints and the ON CONFLICT probe must see the row
			// as it will be stored: numeric(5,2) rounds 1.004 to 1.00,
			// varchar(n) trims pad spaces, citext compares caselessly. Run
			// on the raw values, CHECK (n = 1.004) passed a row stored as
			// 1.00 and a citext conflict was missed, ending in a duplicate-
			// key error (NP-23). Only tables that need it pay for the
			// extra pass; the engine's own coercion is idempotent on it.
			if (up != nil || env != nil) && len(vals) == len(desc.Columns) {
				if vals, err = bytdb.CoerceValues(desc, vals); err != nil {
					return err
				}
			}
			// Arity mismatches skip the conflict probe too and fall
			// through to the engine's error.
			if up != nil && len(vals) == len(desc.Columns) {
				existing, hit, err := up.conflict(tx, vals)
				if err != nil {
					return err
				}
				if hit {
					if !s.Conflict.Update {
						continue // DO NOTHING: not counted, not returned
					}
					stored, updated, err := up.resolve(tx, existing, vals)
					if err != nil {
						return err
					}
					if !updated { // DO UPDATE ... WHERE filtered the pair out
						continue
					}
					if err := childFKs.add(stored.Vals); err != nil {
						return err
					}
					// Parent side: DO UPDATE may change a key other rows
					// reference, exactly like UPDATE (deep-look D-10).
					if err := recheck.note(tx, existing.Vals, stored.Vals); err != nil {
						return err
					}
					affected++
					if ret != nil {
						out, err := ret.row(stored.Vals)
						if err != nil {
							return err
						}
						res.Rows = append(res.Rows, out)
						if err := retBudget.check(len(res.Rows)); err != nil {
							return err
						}
					}
					continue
				}
			}
			// A NULL identity value is drawn by the engine, so a CHECK
			// over that column can only judge the row as stored: checked
			// before the insert it saw NULL, which a CHECK passes, and
			// id serial CHECK (id > 5) stored 1 (deep-look D-21). Such
			// rows are checked after the insert instead — the statement's
			// transaction discards the row if the check fails. Every other
			// row is checked first, so a failing row writes nothing.
			drawsIdentity := false
			for i := range desc.Columns {
				if desc.Columns[i].Identity && i < len(vals) && vals[i] == nil {
					drawsIdentity = true
				}
			}
			if env != nil && len(vals) == len(desc.Columns) && !drawsIdentity {
				if err := checkRow(env, desc, checks, vals); err != nil {
					return err
				}
			}
			// The engine hands back the row as stored — identity columns
			// filled, values coerced — which is the only correct input for
			// RETURNING: the SQL layer never sees a drawn identity value
			// otherwise.
			stored, err := tx.InsertReturning(s.Table, vals...)
			if err != nil {
				return err
			}
			if env != nil && drawsIdentity {
				if err := checkRow(env, desc, checks, stored.Vals); err != nil {
					return err
				}
			}
			// Foreign keys check the row as stored, after the statement's
			// last write (childFKs.verify): the transaction discards the
			// rows on error, and checking late is what lets a
			// self-referencing row (a node that is its own parent) go in.
			if err := childFKs.add(stored.Vals); err != nil {
				return err
			}
			affected++
			// A NULL in an identity column meant a draw: record it for
			// lastval()/currval(). An explicit value is not a draw.
			for i := range desc.Columns {
				if c := &desc.Columns[i]; c.Identity && i < len(vals) && vals[i] == nil {
					if v, ok := stored.Vals[i].(int64); ok {
						d.seq.record(identitySeqName(desc.Name, c.Name), v)
					}
				}
			}
			if up != nil {
				if err := up.markInserted(stored.Vals); err != nil {
					return err
				}
			}
			if ret != nil {
				out, err := ret.row(stored.Vals)
				if err != nil {
					return err
				}
				res.Rows = append(res.Rows, out)
				if err := retBudget.check(len(res.Rows)); err != nil {
					return err
				}
			}
		}
		if err := childFKs.verify(d, tx); err != nil {
			return err
		}
		return recheck.verify(d, tx)
	})
	if err != nil {
		return nil, err
	}
	res.RowsAffected = affected
	return res, nil
}

func (d *DB) execUpdate(s *Update) (*Result, error) {
	res := &Result{}
	affected := 0
	err := d.write(func(tx *bytdb.Txn) error {
		desc := tx.TableShared(s.Table)
		if desc == nil {
			return noSuchTable(s.Table)
		}
		name := targetName(s.Table, s.Alias)
		// RETURNING's statement snapshot (N-127). SET and WHERE need
		// none: every row is materialized and every SET value computed
		// before the first write (D-29).
		sv := &stmtView{tx: tx}
		defer sv.close()
		// UPDATE ... FROM resolves RETURNING once the join's scope
		// exists (prepareReturningJoined, below); before any write, so
		// a bad RETURNING still fails with nothing staged.
		var ret *retProj
		var err error
		if len(s.From) == 0 {
			if ret, err = d.prepareReturning(sv, name, desc, &s.Returning, res); err != nil {
				return err
			}
		}
		// RETURNING accumulates one output row per affected row; it is
		// a result set like any SELECT's and held to the same budget.
		retBudget := d.budget()
		checks, err := cachedChecks(desc) // per descriptor (desccache.go)
		if err != nil {
			return err
		}
		// SET col = DEFAULT resolves to the column's default here: a
		// constant joins the literal assignments, a per-row default
		// (gen_random_uuid()) the expression ones (deep-look D-52).
		set, setEx, err := resolveSetDefaults(desc, s.Set, s.SetEx)
		if err != nil {
			return err
		}
		setOrds := map[string]int{}
		for col := range set {
			ord := desc.ColIndex(col)
			if ord < 0 {
				return noSuchColumn(s.Table, col)
			}
			setOrds[col] = ord
		}
		for col := range setEx {
			ord := desc.ColIndex(col)
			if ord < 0 {
				return noSuchColumn(s.Table, col)
			}
			setOrds[col] = ord
		}
		// CHECK expressions must judge the row tx.Update will actually
		// store, so the SET values coerce to their column types before
		// the check row is built — a quoted '5' into an int column has
		// to check as the integer 5, not the string "5". run() already
		// literal-coerced s.Set against the engine's current catalog,
		// but this executor resolves the transaction's catalog; coercing
		// here (a no-op on already-coerced values) removes that hidden
		// coupling instead of trusting it.
		setVals := set
		if len(checks) > 0 {
			setVals = make(map[string]any, len(set))
			for col, v := range set {
				cv, err := coerceLitStyle(v, desc.Columns[setOrds[col]].Type, d.intervalStyle())
				if err != nil {
					return serr.Wrap(err, "table", s.Table, "column", col)
				}
				setVals[col] = cv
			}
		}
		// Materialize matching rows before writing: updates move rows
		// and index entries under a live scan.
		//
		// Every materialized row becomes exactly one write, so the
		// transaction write cap (Engine.SetMaxTxnWrites) is charged as
		// the set grows: an UPDATE that would go over it fails during
		// the scan, before it has staged a single write or finished
		// materializing a table it could never commit.
		env := d.tableEnv(tx, name, desc)
		var rows [][]any
		var capErr error
		// The materialized rows are an in-memory row set like any other,
		// so besides the write cap they are held to the row cap and the
		// memory-ceiling poll (next-list N-029).
		budget := d.budget()
		charge := func(n int) error {
			if err := tx.CheckWrites(int64(n)); err != nil {
				return err
			}
			return budget.check(n)
		}
		// SET expressions evaluate in setEnv: the target's own row, or
		// for UPDATE ... FROM the combined row of the match (combined).
		setEnv := env
		var combined [][]any
		if len(s.From) > 0 {
			rows, combined, setEnv, err = d.targetJoinRows(tx, s.Table, s.Alias, desc, s.From, s.Where, charge)
			if err != nil {
				return err
			}
			if ret, err = d.prepareReturningJoined(setEnv, sv, &s.Returning, res); err != nil {
				return err
			}
		} else {
			pl, err := planScan(desc, name, s.Where)
			if err != nil {
				return err
			}
			// A scan lends its rows and the matches are copied into
			// shared chunks (rowArena, NP-47): one allocation per chunk
			// instead of one per row, and a row the WHERE rejects costs
			// none. A point get hands its one row over already, so it is
			// kept as is.
			var scratch []any
			var slot *[]any
			var arena rowArena
			if pl.get == nil && lendRows {
				slot = &scratch
			}
			err = scanPlan(d.ctx, tx, s.Table, pl, env, slot, func(r bytdb.Row) bool {
				vals := r.Vals
				if slot != nil {
					vals = arena.copy(vals)
				}
				rows = append(rows, vals)
				capErr = charge(len(rows))
				return capErr == nil
			})
			if err != nil {
				return err
			}
		}
		if capErr != nil {
			return serr.Wrap(capErr, "op", "update", "table", s.Table)
		}
		// Inbound foreign keys: if any other table references this one,
		// old row images whose referenced columns change must be
		// re-checked once the statement's writes are in (NO ACTION is an
		// end-of-statement check, so intra-statement key shuffles work).
		recheck := newParentKeyRecheck(s.Table, desc)
		// Child side, also at end of statement (D-31) — and only when SET
		// touches a foreign-key column: the row's references cannot have
		// changed otherwise (D-45's rider: no per-row parent probe for an
		// UPDATE of unrelated columns).
		var childFKs *childFKQueue
		if setTouchesFK(desc, setOrds) {
			childFKs = d.newChildFKQueue(desc)
		}
		// Pass 1 evaluates every row's SET expressions and CHECKs before
		// anything is written, so every row sees the statement's starting
		// state (deep-look D-29). Interleaved, a subquery in SET read the
		// rows this statement had already updated: SET x = (SELECT
		// max(x) ...) + 1 produced 31, 32, 33 where Postgres gives 31,
		// 31, 31.
		//
		// Without SET expressions every row's SET map is the one literal
		// map, so no per-row slice of them is kept (NP-47).
		var sets []map[string]any
		if len(setEx) > 0 {
			sets = make([]map[string]any, len(rows))
		}
		var nv []any // the check row, rebuilt in place row to row
		// Both passes run from memory, so each polls for cancellation;
		// pass 1 also charges its per-row SET maps to a budget, whose
		// periodic memory-ceiling poll is the only check on them: the
		// rows were charged as they were collected, but a wide SET
		// list's maps can outweigh the rows themselves (NP-19).
		polls, setBudget := 0, d.budget()
		for i, rv := range rows {
			if err := pollCancel(d.ctx, &polls); err != nil {
				return err
			}
			if err := setBudget.check(i + 1); err != nil {
				return serr.Wrap(err, "op", "update", "table", s.Table)
			}
			// SET expressions evaluate against the pre-update row (SET age
			// = age + 1 reads the old age; Postgres semantics), then coerce
			// string results to the column type exactly like a quoted
			// literal would. The merged map starts from the uncoerced
			// literal Set — tx.Update applies its own coercion to those,
			// preserving the literal-only path's behavior byte for byte.
			set := set
			if len(setEx) > 0 {
				merged := make(map[string]any, len(set)+len(setEx))
				for col, v := range set {
					merged[col] = v
				}
				set = merged
				setEnv.row = rv
				if combined != nil {
					setEnv.row = combined[i]
				}
				for col, ex := range setEx {
					v, err := evalEx(setEnv, ex)
					if err != nil {
						return err
					}
					cv, err := coerceLitStyle(v, desc.Columns[setOrds[col]].Type, d.intervalStyle())
					if err != nil {
						return serr.Wrap(err, "table", s.Table, "column", col)
					}
					set[col] = cv
				}
			}
			if len(checks) > 0 {
				nv = append(nv[:0], rv...)
				for col, v := range setVals {
					nv[setOrds[col]] = v
				}
				// Expression results are already evaluated and coerced in
				// the merged map; the check row must judge those values,
				// not the expressions' raw text.
				for col := range setEx {
					nv[setOrds[col]] = set[col]
				}
				// Judge the row as stored (typmod rounding, length trim),
				// not as assigned — see the insert path (NP-23).
				// CoerceValues returns a new slice, so nv stays the
				// scratch it was.
				cv, err := bytdb.CoerceValues(desc, nv)
				if err != nil {
					return err
				}
				if err := checkRow(env, desc, checks, cv); err != nil {
					return err
				}
			}
			if sets != nil {
				sets[i] = set
			}
		}
		// Pass 2 writes. The key is built in one slice for every row:
		// the engine encodes it and keeps nothing of it (NP-47).
		pk := make([]any, len(desc.PKCols))
		var joined []any // RETURNING's row under UPDATE ... FROM, reused
		for i, rv := range rows {
			if err := pollCancel(d.ctx, &polls); err != nil {
				return err
			}
			for j, ord := range desc.PKCols {
				pk[j] = rv[ord]
			}
			rowSet := set
			if sets != nil {
				rowSet = sets[i]
			}
			// RETURNING reports the engine's post-update row rather than a
			// SQL-layer reconstruction: the engine applies its own coercion
			// (e.g. an int assigned to a float column stores as float), and
			// only its output is guaranteed to match what a later read sees.
			stored, ok, err := tx.UpdateReturning(s.Table, pk, rowSet)
			if err != nil {
				return err
			}
			if ok {
				if err := childFKs.add(stored.Vals); err != nil {
					return err
				}
				if err := recheck.note(tx, rv, stored.Vals); err != nil {
					return err
				}
				affected++
				if ret != nil {
					retVals := stored.Vals
					if combined != nil {
						// The updated target row, then the FROM items'
						// values of its match (prepareReturningJoined's
						// layout). ret.row copies what it keeps, so one
						// scratch slice serves every row.
						joined = append(append(joined[:0], stored.Vals...), combined[i][len(desc.Columns):]...)
						retVals = joined
					}
					out, err := ret.row(retVals)
					if err != nil {
						return err
					}
					res.Rows = append(res.Rows, out)
					if err := retBudget.check(len(res.Rows)); err != nil {
						return err
					}
				}
			}
		}
		if err := childFKs.verify(d, tx); err != nil {
			return err
		}
		return recheck.verify(d, tx)
	})
	if err != nil {
		return nil, err
	}
	res.RowsAffected = affected
	return res, nil
}

// setTouchesFK reports whether an UPDATE's SET names a column of any
// of the table's own foreign keys.
func setTouchesFK(desc *bytdb.TableDesc, setOrds map[string]int) bool {
	for _, fk := range desc.ForeignKeys {
		for _, ord := range fk.Cols {
			for _, so := range setOrds {
				if so == ord {
					return true
				}
			}
		}
	}
	return false
}

func (d *DB) execDelete(s *Delete) (*Result, error) {
	res := &Result{}
	affected := 0
	err := d.write(func(tx *bytdb.Txn) error {
		desc := tx.TableShared(s.Table)
		if desc == nil {
			return noSuchTable(s.Table)
		}
		name := targetName(s.Table, s.Alias)
		// RETURNING's statement snapshot (N-127); WHERE is evaluated
		// before the first delete.
		sv := &stmtView{tx: tx}
		defer sv.close()
		// DELETE ... USING resolves RETURNING against the joined scope
		// once the join has run (prepareReturningJoined, below).
		var ret *retProj
		var err error
		if len(s.Using) == 0 {
			if ret, err = d.prepareReturning(sv, name, desc, &s.Returning, res); err != nil {
				return err
			}
		}
		// RETURNING's rows are held to the row cap; the memory ceiling
		// is skipped for the whole DELETE (DB.freeing, set by dispatch).
		retBudget := d.budget()
		// Shared, not copied: foreign-key enforcement only reads the
		// referencing descriptors (planning probes and naming errors),
		// as it reads TableShared's (NP-40). The same holds for every
		// ReferencingFKsShared call in this package.
		refs, err := tx.ReferencingFKsShared(s.Table)
		if err != nil {
			return err
		}
		// RETURNING reports each row as it was before its delete, so the
		// scan keeps the full rows alongside the keys (they are decoded
		// already; keeping them costs only the reference). Inbound
		// foreign keys need the old images too: cascades and the
		// referenced check both run after all deletes (fkAfterDelete),
		// so deleting a parent together with its children (or a
		// self-referencing row) in one statement is legal.
		keepRows := s.Returning.hasReturning() || len(refs) > 0
		var rows [][]any
		var pks [][]any
		// retRows are the rows RETURNING projects: the target's rows,
		// or under USING the joined combinations that matched them.
		var retRows [][]any
		if len(s.Using) > 0 {
			// DELETE ... USING: a target row goes if any combination with
			// the USING tables matches WHERE (deep-look D-52).
			matched, combined, joinEnv, err := d.targetJoinRows(tx, s.Table, s.Alias, desc, s.Using, s.Where,
				d.budget().check)
			if err != nil {
				return err
			}
			if ret, err = d.prepareReturningJoined(joinEnv, sv, &s.Returning, res); err != nil {
				return err
			}
			retRows = combined
			for _, vals := range matched {
				pk := make([]any, len(desc.PKCols))
				for i, ord := range desc.PKCols {
					pk[i] = vals[ord]
				}
				pks = append(pks, pk)
				if keepRows {
					rows = append(rows, vals)
				}
			}
		} else {
			pl, err := planScan(desc, name, s.Where)
			if err != nil {
				return err
			}
			pks, err = collectPKs(d.ctx, tx, s.Table, desc, pl, d.tableEnv(tx, name, desc), d.budget(), func(vals []any) {
				if keepRows {
					rows = append(rows, vals)
				}
			})
			if err != nil {
				return err
			}
			retRows = rows
		}
		// RETURNING is computed for every row before the first delete, so
		// a subquery in it sees the statement's starting state: DELETE ...
		// RETURNING (SELECT count(*) FROM t) reported the count after
		// earlier rows were already gone (deep-look D-29).
		// Both loops below run from memory, so they poll for
		// cancellation themselves (NP-19). outs is as long as pks, which
		// the budget has already admitted.
		polls := 0
		var outs [][]any
		if ret != nil {
			outs = make([][]any, len(pks))
			for i := range pks {
				if err := pollCancel(d.ctx, &polls); err != nil {
					return err
				}
				if outs[i], err = ret.row(retRows[i]); err != nil {
					return err
				}
			}
		}
		for i, pk := range pks {
			if err := pollCancel(d.ctx, &polls); err != nil {
				return err
			}
			ok, err := tx.Delete(s.Table, pk...)
			if err != nil {
				return err
			}
			if ok {
				affected++
				if ret != nil {
					res.Rows = append(res.Rows, outs[i])
					if err := retBudget.check(len(res.Rows)); err != nil {
						return err
					}
				}
			}
		}
		if len(refs) > 0 {
			if err := d.fkAfterDelete(tx, desc, refs, rows); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	res.RowsAffected = affected
	return res, nil
}

// tableEnv is the evaluation environment for a single-table scan
// (UPDATE/DELETE), whose plan binds are table-local ordinals.
func (d *DB) tableEnv(tx *bytdb.Txn, table string, desc *bytdb.TableDesc) *exEnv {
	sc := &scope{
		tables: []scopeTable{{name: table, desc: desc}},
		width:  len(desc.Columns),
	}
	return &exEnv{d: d, tx: tx, sc: sc, subs: newSubMemo()}
}

// collectPKs materializes the primary keys of every row the plan
// matches, calling keep with each full row along the way (DELETE ...
// RETURNING retains them; a plain DELETE's keep is a no-op). The keys
// are a row set held in memory until the deletes run, so they are
// charged to budget like any other (NP-19); DELETE's budget skips the
// memory-ceiling poll (DB.freeing), but the row cap still applies, as
// it already did to DELETE ... USING's matched rows.
func collectPKs(ctx context.Context, tx *bytdb.Txn, table string, desc *bytdb.TableDesc, pl *plan, env *exEnv, budget rowBudget, keep func([]any)) ([][]any, error) {
	var pks [][]any
	var capErr error
	err := scanPlan(ctx, tx, table, pl, env, nil, func(r bytdb.Row) bool {
		pk := make([]any, len(desc.PKCols))
		for i, ord := range desc.PKCols {
			pk[i] = r.Vals[ord]
		}
		pks = append(pks, pk)
		keep(r.Vals)
		capErr = budget.check(len(pks))
		return capErr == nil
	})
	if err == nil {
		err = capErr
	}
	return pks, err
}

// rowArena copies rows into shared backing chunks, for a statement that
// keeps the rows a lent scan yields (NP-47): one allocation per chunk
// instead of one per row. Chunks double from one row's worth up to
// arenaChunkVals values (16 KiB), so a one-row statement allocates
// exactly the row, as it did when it kept the scan's own slice.
//
// Each copy is capped at its own length (a full slice expression), so an
// append to one row reallocates instead of writing into the next. A
// chunk lives as long as any row in it; the rows are kept for the whole
// statement anyway.
type rowArena struct {
	buf  []any
	next int // the next chunk's size in values; 0 before the first
}

const arenaChunkVals = 1024

func (a *rowArena) copy(row []any) []any {
	n := len(row)
	if len(a.buf)+n > cap(a.buf) {
		size := max(a.next, n)
		a.next = min(size*2, max(arenaChunkVals, n))
		a.buf = make([]any, 0, size)
	}
	start := len(a.buf)
	a.buf = append(a.buf, row...)
	return a.buf[start : start+n : start+n]
}

// runSelectCore executes one UNION arm (or a whole plain SELECT).
func (d *DB) runSelectCore(s *Select) (*Result, error) {
	if s.Distinct {
		return d.execSelectDistinct(s)
	}
	if s.isAggregate() {
		if hasWindow(s) {
			return d.execSelectAggWindow(s)
		}
		return d.execSelectAgg(s)
	}
	if hasWindow(s) {
		return d.execSelectWindow(s)
	}
	return d.execSelect(s)
}

// execUnion executes a UNION chain left to right: arms concatenate,
// and each distinct arm dedups everything accumulated so far. ORDER
// BY applies to the combined output and takes select-list positions
// or output column names.
//
// Every arm runs before any combining, because the output column
// types depend on all of them (N-070): SELECT 1 UNION SELECT 2.5 is
// numeric, so the first arm's 1 must become a numeric before dedup
// compares it, and before the combined rows reach a wire encoder that
// was told "numeric". setOpTypes picks the types and convertSetOpArm
// casts each arm to them (setoptype.go).
//
//	run head, arm1..armN ──▶ setOpTypes ──▶ convert each ──▶ combine in order
//
// Peak memory is unchanged in kind: the arms' rows were all held by
// the accumulation before too, only deduped as they arrived.
//
// A chain of UNION ALL arms under a LIMIT, with no ORDER BY, needs only
// its first OFFSET+LIMIT rows, in arm order (NP-47). Each arm then runs
// with a LIMIT of what is still missing (its own LIMIT if smaller), and
// an arm past the limit runs with LIMIT 0, which skips its join
// (execSelectMode) but still gives its column types. Postgres's Append
// under a Limit likewise stops pulling once the limit is met, so a
// volatile select list (nextval) is evaluated only for the rows
// returned there too.
func (d *DB) execUnion(s *Select) (*Result, error) {
	need := int64(-1) // rows the chain can return; -1: every arm runs whole
	if unionArmLimits && s.Limit >= 0 && len(s.OrderBy) == 0 && allUnionAll(s.Union) {
		need = satAdd(s.Offset, s.Limit)
	}
	head := *s
	head.Union, head.OrderBy = nil, nil
	head.Limit, head.Offset = need, 0
	res, err := d.runSelectCore(&head)
	if err != nil {
		return nil, err
	}
	have := int64(len(res.Rows))
	armRes := make([]*Result, len(s.Union))
	armTypes := make([][]bytdb.ColType, 1, len(s.Union)+1)
	armTypes[0] = res.Types
	for i, arm := range s.Union {
		sel := arm.Sel
		if need >= 0 {
			// The arm's own OFFSET still applies first; only its LIMIT
			// shrinks. The tree may be the parse cache's, so the change
			// goes on a copy.
			if left := max(need-have, 0); sel.Limit < 0 || sel.Limit > left {
				c := *sel
				c.Limit = left
				sel = &c
			}
		}
		r, err := d.runSelectCore(sel)
		if err != nil {
			return nil, err
		}
		have += int64(len(r.Rows))
		if len(r.Cols) != len(res.Cols) {
			return nil, serr.New("each " + arm.Op.String() + " query must have the same number of columns")
		}
		armRes[i] = r
		armTypes = append(armTypes, r.Types)
	}
	types, err := setOpTypes(armTypes, chainOps(s.Union), true)
	if err != nil {
		return nil, err
	}
	if err := convertSetOpArm(types, res); err != nil {
		return nil, err
	}
	rows := res.Rows
	for i, arm := range s.Union {
		armRes := armRes[i]
		if err := convertSetOpArm(types, armRes); err != nil {
			return nil, err
		}
		switch arm.Op {
		case SetIntersect, SetExcept:
			// Set operations on whole rows, NULLs equal to NULLs as a
			// set operation treats them (deep-look D-52).
			if rows, err = intersectExcept(d.ctx, rows, armRes.Rows, arm.Op == SetIntersect, arm.All); err != nil {
				return nil, err
			}
			continue
		}
		rows = append(rows, armRes.Rows...)
		// Each arm was charged as it ran; the concatenation is a new,
		// larger row set and is held to the cap as a whole (see
		// rowbudget.go). One check per arm is enough: arms arrive whole.
		if err := d.budget().check(len(rows)); err != nil {
			return nil, err
		}
		if !arm.All {
			if rows, err = dedupRows(d.ctx, rows); err != nil {
				return nil, err
			}
		}
	}
	// Each output of a set operation is a column of its own, so two of
	// one name are always ambiguous to ORDER BY — even 1 AS a, 1 AS a,
	// as Postgres reports it.
	keys, err := outputSortKeys(s.OrderBy, res.Cols,
		"ORDER BY on a UNION must name an output column",
		"ORDER BY on a UNION takes output columns or positions",
		func(int, int) bool { return false })
	if err != nil {
		return nil, err
	}
	markArrayKeys(keys, res.Types)
	res.Rows = sortLimitRows(rows, keys, s.Offset, s.Limit)
	res.RowsAffected = 0
	return res, nil
}

// streamDistinct and unionArmLimits switch NP-47's early exits on:
// SELECT DISTINCT deduping as rows arrive (execSelectDistinct) and
// UNION ALL arms run under the chain's LIMIT (execUnion). Tests turn
// them off to compare with the paths they replaced (np47_test.go).
var (
	streamDistinct = true
	unionArmLimits = true
)

// allUnionAll reports whether every arm of a chain is UNION ALL: arms
// that only concatenate, so the chain's first n rows are the arms' first
// rows in order.
func allUnionAll(arms []UnionArm) bool {
	for _, a := range arms {
		if a.Op != SetUnion || !a.All {
			return false
		}
	}
	return true
}

// execSelectDistinct runs a SELECT DISTINCT of any shape (plain,
// aggregate, windowed): the core executes with ORDER BY / OFFSET /
// LIMIT stripped, the projected rows dedup, and the trimmings apply to
// the deduped set — the same post-materialization treatment a UNION
// gets, because both operate on output rows, not table rows.
//
//	core rows ──dedup──▶ distinct rows ──sort──▶ OFFSET/LIMIT
//
// ORDER BY is therefore restricted to output columns and positions
// (Postgres's rule, for the same reason: a sort key the projection
// dropped would decide which duplicate survives, invisibly). A
// qualified name (ORDER BY n.updated_at) is still fine when it
// denotes a selected column — Postgres resolves it to the same
// column reference — so those rewrite to positions up front rather
// than being rejected for carrying a qualifier.
//
// The plain shape (no aggregate, no window) dedups as the join yields
// rows instead (selectMode.distinct, NP-47): only distinct rows are
// held, so the row cap and the memory a DISTINCT over many repeats
// needs follow the distinct count, not the input's. With no ORDER BY
// the first OFFSET+LIMIT distinct rows are the answer, so the join
// stops there. The rows and their order are what dedupRows would keep.
func (d *DB) execSelectDistinct(s *Select) (*Result, error) {
	core := *s
	core.Distinct = false
	core.OrderBy, core.Limit, core.Offset = nil, -1, 0
	var res *Result
	var rows [][]any
	var err error
	if streamDistinct && !core.isAggregate() && !hasWindow(&core) {
		mode := selectMode{distinct: true, cutoff: -1}
		if len(s.OrderBy) == 0 && s.Limit >= 0 {
			mode.cutoff = satAdd(s.Offset, s.Limit)
		}
		if res, err = d.execSelectMode(&core, mode); err != nil {
			return nil, err
		}
		rows = res.Rows
	} else {
		if res, err = d.runSelectCore(&core); err != nil {
			return nil, err
		}
		if rows, err = dedupRows(d.ctx, res.Rows); err != nil {
			return nil, err
		}
	}
	notInList := "for SELECT DISTINCT, ORDER BY expressions must appear in select list"
	keys, err := outputSortKeys(resolveQualifiedOrder(s, res.Cols), res.Cols, notInList, notInList,
		distinctOutputsSame(s, res.Cols))
	if err != nil {
		return nil, err
	}
	markArrayKeys(keys, res.Types)
	res.Rows = sortLimitRows(rows, keys, s.Offset, s.Limit)
	return res, nil
}

// resolveQualifiedOrder rewrites qualified ORDER BY columns (ORDER BY
// n.updated_at) into select-list positions when the reference provably
// denotes a selected column, leaving every other item untouched. Two
// proofs are attempted, in order:
//
//  1. When select items map 1:1 onto output columns (no star
//     expansion), a qualified name matches a plain-column item that is
//     either the identical reference, or the same bare name in a
//     query whose single FROM binding is the qualifier (a bare name
//     can only have bound to that table).
//  2. Otherwise (SELECT * / t.* shapes, where item info is absent or
//     misaligned), the qualifier must be the query's single FROM
//     binding, and the name matches output columns directly — safe
//     because every output column then comes from that one table.
//
// Anything unproven passes through unchanged for outputSortKeys to
// reject, keeping Postgres's error for genuinely unselected columns.
// Multi-table star shapes (SELECT DISTINCT * FROM a, b ORDER BY a.x)
// stay unresolved: without per-column provenance the qualifier cannot
// be validated, so bytdb errs on the strict side there.
func resolveQualifiedOrder(s *Select, cols []string) []OrderItem {
	// Binding name of a sole FROM table; "" disables the single-table
	// shortcuts.
	singleFrom := soleFromBinding(s)
	itemsAligned := !s.Star && len(s.Items) == len(cols)
	order := slices.Clone(s.OrderBy)
	for idx, o := range order {
		if o.Ex != nil || o.Agg != AggNone || o.IsLit || o.Col.Table == "" {
			continue
		}
		pos := -1
		if itemsAligned {
			for i, it := range s.Items {
				if it.Ex != nil || it.IsLit || it.Star || it.Agg != AggNone {
					continue
				}
				if it.Col == o.Col ||
					(it.Col.Table == "" && it.Col.Name == o.Col.Name && o.Col.Table == singleFrom) {
					pos = i
					break
				}
			}
		} else if o.Col.Table == singleFrom {
			for i, c := range cols {
				if c == o.Col.Name {
					pos = i
					break
				}
			}
		}
		if pos >= 0 {
			order[idx] = OrderItem{
				SelectItem: SelectItem{IsLit: true, Lit: int64(pos + 1)},
				Desc:       o.Desc,
				Nulls:      o.Nulls, // NULLS FIRST/LAST survives the rewrite (NP-24)
			}
		}
	}
	return order
}

// soleFromBinding is the binding name of a query's only FROM table —
// its alias when present, else the table name — or "" when FROM is not
// exactly one table.
func soleFromBinding(s *Select) string {
	if len(s.From) != 1 || s.From[0].FuncArgs != nil {
		return ""
	}
	if s.From[0].Alias != "" {
		return s.From[0].Alias
	}
	return s.From[0].Table
}

// distinctOutputsSame is outputSortKeys' ambiguity test for SELECT
// DISTINCT, which sorts already-projected rows and so has no scope to
// resolve columns with. Outputs are compared through their select
// items: two plain columns of one name are the same column when their
// qualifiers agree or can only mean the sole FROM table (age and u.age
// over FROM users u); anything else compares structurally
// (sameItemExpr). Star shapes (SELECT DISTINCT *, t.*) have no item per
// output, and two outputs of one name there are different columns —
// a join's two id columns — so they never agree.
func distinctOutputsSame(s *Select, cols []string) func(i, j int) bool {
	aligned := !s.Star && len(s.Items) == len(cols) &&
		!slices.ContainsFunc(s.Items, func(it SelectItem) bool { return it.Star })
	if !aligned {
		return func(int, int) bool { return false }
	}
	single := soleFromBinding(s)
	plain := func(it SelectItem) bool { return it.Ex == nil && !it.IsLit && it.Agg == AggNone }
	// binds reports whether a qualifier can denote the sole FROM table.
	binds := func(table string) bool { return table == "" || (single != "" && table == single) }
	return func(i, j int) bool {
		a, b := s.Items[i], s.Items[j]
		if plain(a) && plain(b) && a.Col.Name == b.Col.Name &&
			(a.Col.Table == b.Col.Table || (binds(a.Col.Table) && binds(b.Col.Table))) {
			return true
		}
		ea, errA := aggItemExpr(a)
		eb, errB := aggItemExpr(b)
		return errA == nil && errB == nil && sameItemExpr(ea, eb)
	}
}

// outputSortKeys resolves ORDER BY items against a materialized
// result's output columns: select-list positions (ORDER BY n) or bare
// output column names. Anything richer — expressions, aggregates,
// qualified names — has nothing to resolve against once rows are
// projected, and errors with the caller's wording (errName for an
// unmatched bare name, errShape for the rest). A name several outputs
// carry is resolved by outputByName, with same as its ambiguity test.
func outputSortKeys(order []OrderItem, cols []string, errName, errShape string, same func(i, j int) bool) ([]sortKey, error) {
	var keys []sortKey
	for _, o := range order {
		switch {
		case o.IsLit:
			n, ok := o.Lit.(int64)
			if !ok {
				return nil, serr.New("non-integer constant in ORDER BY")
			}
			if n < 1 || int(n) > len(cols) {
				return nil, serr.New("ORDER BY position is not in the select list",
					"position", fmt.Sprint(n))
			}
			keys = append(keys, sortKey{int(n - 1), o.Desc, o.Nulls, false})
		case o.Ex == nil && o.Agg == AggNone && o.Col.Table == "":
			found, err := outputByName("ORDER BY", cols, o.Col.Name, same)
			if err != nil {
				return nil, err
			}
			if found < 0 {
				return nil, serr.New(errName, "column", o.Col.Name)
			}
			keys = append(keys, sortKey{found, o.Desc, o.Nulls, false})
		default:
			return nil, serr.New(errShape)
		}
	}
	return keys, nil
}

// markArrayKeys flags the keys whose output column is text[] (types is
// the result's column types), so they order element by element (N-139).
func markArrayKeys(keys []sortKey, types []bytdb.ColType) {
	for i, k := range keys {
		keys[i].arr = k.ord < len(types) && types[k.ord] == bytdb.TTextArray
	}
}

// sortLimitRows finishes a materialized (already projected) result:
// stable sort by the output-column keys, then OFFSET, then LIMIT.
func sortLimitRows(rows [][]any, keys []sortKey, offset, limit int64) [][]any {
	if len(keys) > 0 {
		slices.SortStableFunc(rows, func(a, b []any) int {
			for _, k := range keys {
				c := k.cmp(a[k.ord], b[k.ord])
				if c != 0 {
					return c
				}
			}
			return 0
		})
	}
	if offset > 0 {
		if offset >= int64(len(rows)) {
			rows = nil
		} else {
			rows = rows[offset:]
		}
	}
	if limit >= 0 && int64(len(rows)) > limit {
		rows = rows[:limit]
	}
	return rows
}

// dedupRows keeps each distinct row's first occurrence, compared by
// the order-preserving tuple encoding (NULLs equal NULLs, as UNION
// and SELECT DISTINCT both require).
// intersectExcept combines the accumulated rows with an INTERSECT or
// EXCEPT arm, keeping the accumulated order:
//
//	INTERSECT      distinct left rows that also occur on the right
//	INTERSECT ALL  each left row while the right still has a copy (min of the counts)
//	EXCEPT         distinct left rows that do not occur on the right
//	EXCEPT ALL     each left row once the right's copies are used up (count difference)
//
// Like dedupRows it hashes every row of materialized inputs with no
// scan underneath, so it polls ctx for cancellation (NP-19).
func intersectExcept(ctx context.Context, left, right [][]any, intersect, all bool) ([][]any, error) {
	polls := 0
	counts := make(map[string]int, len(right))
	// Every row's key is built in kb, reused (NP-42); a map lookup reads
	// it in place, and only an insertion or a kept key copies it.
	var kb []byte
	for _, r := range right {
		if err := pollCancel(ctx, &polls); err != nil {
			return nil, err
		}
		k, err := appendHashKey(kb[:0], r)
		kb = k
		if err != nil {
			return nil, serr.Wrap(err, "op", "encode row for set operation")
		}
		counts[string(k)]++
	}
	var out [][]any
	emitted := map[string]bool{}
	for _, r := range left {
		if err := pollCancel(ctx, &polls); err != nil {
			return nil, err
		}
		var err error
		if kb, err = appendHashKey(kb[:0], r); err != nil {
			return nil, serr.Wrap(err, "op", "encode row for set operation")
		}
		k := string(kb)
		if !all {
			if emitted[k] {
				continue
			}
			if (counts[k] > 0) == intersect {
				emitted[k] = true
				out = append(out, r)
			}
			continue
		}
		switch {
		case counts[k] > 0 && intersect:
			counts[k]--
			out = append(out, r)
		case counts[k] > 0:
			counts[k]-- // EXCEPT ALL: this copy cancels one on the right
		case !intersect:
			out = append(out, r)
		}
	}
	return out, nil
}

// dedupRows drops repeated rows in place (UNION, SELECT DISTINCT),
// polling ctx as it goes: the rows are already materialized, so no scan
// underneath would notice a cancel (NP-19).
func dedupRows(ctx context.Context, rows [][]any) ([][]any, error) {
	polls := 0
	seen := make(map[string]bool, len(rows))
	out := rows[:0]
	var kb []byte // every row's key, reused (NP-42); only a new key is copied, into seen
	for _, r := range rows {
		if err := pollCancel(ctx, &polls); err != nil {
			return nil, err
		}
		var err error
		if kb, err = appendHashKey(kb[:0], r); err != nil {
			return nil, serr.Wrap(err, "op", "encode row for dedup")
		}
		if seen[string(kb)] {
			continue
		}
		seen[string(kb)] = true
		out = append(out, r)
	}
	return out, nil
}

// execTruncate deletes every row of each named table — one atomic
// write transaction for the whole statement, so a failure on the
// third table leaves the first two intact.
func (d *DB) execTruncate(s *Truncate) (*Result, error) {
	for _, t := range s.Tables {
		// run()'s single-target guard can't cover a table list, so the
		// system-catalog check runs here, per table.
		if err := sysWriteGuard(t); err != nil {
			return nil, err
		}
	}
	err := d.write(func(tx *bytdb.Txn) error {
		inList := map[string]bool{}
		for _, t := range s.Tables {
			inList[t] = true
		}
		for _, t := range s.Tables {
			// A referenced table can only truncate together with every
			// table referencing it — otherwise child rows would dangle.
			// Postgres's rule and wording (it demands CASCADE or listing
			// the children; bytdb has no cascades, so: list them).
			refs, err := tx.ReferencingFKsShared(t)
			if err != nil {
				return err
			}
			for _, r := range refs {
				if !inList[r.Child.Name] {
					return serr.New(`cannot truncate a table referenced in a foreign key constraint`,
						"table", t, "referencing_table", r.Child.Name, "constraint", r.FK.Name,
						"hint", `TRUNCATE `+t+`, `+r.Child.Name)
				}
			}
		}
		for _, t := range s.Tables {
			if err := tx.Truncate(t, s.RestartIdentity); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return &Result{}, nil
}

// execVacuum compacts the storage log. Named relations are resolved
// first, with Postgres's outcomes: a table (user or system catalog) is
// vacuumable, a view or sequence draws a "skipping" warning, and an
// unknown name fails the whole statement before any work is done.
// Compaction is whole-file (see Vacuum), so the table list decides only
// whether to compact at all — a list of nothing but skipped relations
// compacts nothing, as it vacuums nothing in Postgres.
//
// VERBOSE adds one more notice line after any skip warnings, with the
// log's size before and after (see vacuumReport).
// CheckViolation is one stored row that fails one of its table's CHECK
// constraints, as VerifyChecks reports it.
type CheckViolation struct {
	Table      string
	Constraint string
	Key        []any // the row's primary-key values
}

// maxVerifyNotices caps how many violations VACUUM (VERIFY) lists; the
// final notice gives the total.
const maxVerifyNotices = 100

// VerifyChecks re-evaluates every CHECK constraint against every stored
// row of the named tables (all tables when none are named), in one read
// snapshot, and returns the rows that fail. Writes enforce checks, so
// this finds only rows admitted when a check could not be enforced:
// before the typed bind pass (deep-look D-23), a CHECK comparing a date
// or timestamp column with a literal never failed. Nothing is changed;
// a NULL result passes, as on insert. The SQL form is VACUUM (VERIFY).
func (d *DB) VerifyChecks(tables ...string) ([]CheckViolation, error) {
	if len(tables) == 0 {
		tables = d.e.Tables()
	}
	var out []CheckViolation
	vb := d.budget()
	err := d.read(func(tx *bytdb.Txn) error {
		for _, name := range tables {
			desc := tx.TableShared(name)
			if desc == nil {
				return noSuchTable(name)
			}
			checks, err := tableChecks(desc)
			if err != nil || len(checks) == 0 {
				if err != nil {
					return err
				}
				continue
			}
			env := d.tableEnv(tx, name, desc)
			polls := 0
			for row, err := range tx.Scan(name) {
				if err != nil {
					return err
				}
				// A raw engine scan, not scanPlan, so it polls for
				// cancellation itself: VACUUM (VERIFY) over a large table
				// ignored statement_timeout and CancelRequest (NP-19).
				if err := pollCancel(d.ctx, &polls); err != nil {
					return err
				}
				rowEnv := *env
				rowEnv.row = row.Vals
				for _, ck := range checks {
					t, err := evalTruth(&rowEnv, ck.ex)
					if err != nil {
						return serr.Wrap(err, "table", name, "constraint", ck.name)
					}
					if t == triFalse {
						key := make([]any, len(desc.PKCols))
						for i, ord := range desc.PKCols {
							key[i] = row.Vals[ord]
						}
						out = append(out, CheckViolation{Table: name, Constraint: ck.name, Key: key})
						// The findings are a row set held in memory too.
						if err := vb.check(len(out)); err != nil {
							return err
						}
					}
				}
			}
		}
		return nil
	})
	return out, err
}

// execVerifyChecks is VACUUM (VERIFY): VerifyChecks with its findings as
// notices (the statement itself succeeds, so a script can run it and
// read the report).
func (d *DB) execVerifyChecks(tables []string) (*Result, error) {
	found, err := d.VerifyChecks(tables...)
	if err != nil {
		return nil, err
	}
	var lines []string
	for i, v := range found {
		if i == maxVerifyNotices {
			break
		}
		lines = append(lines, fmt.Sprintf(`row %v of relation "%s" violates check constraint "%s"`,
			v.Key, v.Table, v.Constraint))
	}
	lines = append(lines, fmt.Sprintf("VERIFY found %d check constraint violation(s)", len(found)))
	return &Result{Notice: strings.Join(lines, "\n")}, nil
}

func (d *DB) execVacuum(s *Vacuum) (*Result, error) {
	// Sessions refuse VACUUM inside a block before it gets here; this
	// guards a DB bound to a transaction by any other route, since
	// compacting under an open write transaction would not be undone by
	// its rollback.
	if d.tx != nil {
		return nil, serr.New("VACUUM cannot run inside a transaction block")
	}
	if s.Verify {
		return d.execVerifyChecks(s.Tables)
	}
	var notices []string
	vacuumable := len(s.Tables) == 0
	for _, t := range s.Tables {
		switch {
		case d.e.TableShared(t) != nil, sysLookup(t) != nil:
			vacuumable = true
		case d.e.View(t) != nil, d.e.Sequence(t) != nil:
			notices = append(notices, `skipping "`+t+`" --- cannot vacuum non-tables or special system tables`)
		default:
			return nil, noSuchTable(t)
		}
	}
	if !vacuumable {
		return &Result{Notice: strings.Join(notices, "\n")}, nil
	}
	// Compaction cannot be interrupted once started, so a statement the
	// client already canceled (or whose timeout already fired) should
	// not begin one.
	if d.ctx != nil {
		if err := d.ctx.Err(); err != nil {
			return nil, serr.Wrap(err, "state", "statement canceled")
		}
	}
	// The sizes are read on either side of the compaction rather than
	// returned by it: Engine.Compact returns only an error. Writes from
	// other sessions can land in between, which only ever adds to
	// "after", so the reported saving can understate but never inflate.
	var before int64
	if s.Verbose {
		var err error
		if _, before, err = d.e.LogState(); err != nil {
			return nil, err
		}
	}
	if err := d.e.Compact(); err != nil {
		return nil, err
	}
	if s.Verbose {
		_, after, err := d.e.LogState()
		if err != nil {
			return nil, err
		}
		notices = append(notices, vacuumReport(before, after))
	}
	return &Result{Notice: strings.Join(notices, "\n")}, nil
}

// vacuumReportPrefix starts the VACUUM VERBOSE notice. pgwire matches it
// to send the line at INFO severity, as Postgres sends VERBOSE output.
const vacuumReportPrefix = "compacted the storage log: "

// vacuumReport renders VACUUM VERBOSE's one line, for example
//
//	compacted the storage log: 1048576 bytes before, 262144 after (786432 reclaimed)
//
// bytdb compacts one file for the whole database, so this replaces
// Postgres's per-table page and tuple counts. "reclaimed" is left out
// when concurrent writes made the log end up no smaller.
func vacuumReport(before, after int64) string {
	msg := fmt.Sprintf("%s%d bytes before, %d after", vacuumReportPrefix, before, after)
	if before > after {
		msg += fmt.Sprintf(" (%d reclaimed)", before-after)
	}
	return msg
}

func (d *DB) execDropIndex(s *DropIndex) (*Result, error) {
	// IF EXISTS resolves here, like DROP TABLE's: a missing index (or,
	// with an ON clause, a missing table) becomes a notice; anything
	// else — including an ambiguous name, which is a real conflict the
	// clause cannot paper over — still errors below.
	notFound := &Result{Notice: `index "` + s.Name + `" does not exist, skipping`}
	table := s.Table
	if table == "" {
		var err error
		if table, err = d.indexTable(s.Name, "DROP INDEX"); err != nil {
			return nil, err
		}
		if table == "" {
			if s.IfExists {
				return notFound, nil
			}
			// Postgres's wording and class (42704 undefined_object), so a
			// client that branches on the code sees what it would there.
			return nil, serr.New(`index "`+s.Name+`" does not exist`, "index", s.Name)
		}
	} else if s.IfExists {
		if t := d.e.TableShared(table); t == nil || t.Index(s.Name) == nil {
			return notFound, nil
		}
	}
	deps, err := d.e.DropIndexWith(table, s.Name, dropOpts(s.Cascade))
	if err != nil {
		return nil, err
	}
	return &Result{Notice: strings.Join(cascadeNotices(deps), "\n")}, nil
}

// indexTable finds the one table holding a secondary index called name,
// for DROP INDEX and ALTER INDEX without an ON clause. It returns "" when
// no table has one. A name on several tables is an error, because bytdb
// names indexes per table and has no basis for picking one. stmt names
// the statement for the hint.
func (d *DB) indexTable(name, stmt string) (string, error) {
	var found []string
	for _, tn := range d.e.Tables() {
		if d.e.TableShared(tn).Index(name) != nil {
			found = append(found, tn)
		}
	}
	switch len(found) {
	case 0:
		return "", nil
	case 1:
		return found[0], nil
	}
	return "", serr.New("index name is ambiguous; use "+stmt+" name ON table", "index", name)
}

// execRenameIndex runs ALTER INDEX ... RENAME TO. A missing index is
// Postgres's `relation "x" does not exist` (42P01), not DROP INDEX's
// 42704, because ALTER INDEX resolves its target as a relation. With IF
// EXISTS it becomes the matching "skipping" notice.
//
// A table's primary-key index (t_pkey) is listed in pg_indexes but has
// no IndexDesc. Its name is derived from the table's name
// (bytdb.PKConstraintName), so it can't be renamed. Saying so is clearer
// than the "does not exist" that the lookup alone would report for an
// index the catalog shows.
func (d *DB) execRenameIndex(s *RenameIndex) (*Result, error) {
	table := s.Table
	if table == "" {
		var err error
		if table, err = d.indexTable(s.Name, "ALTER INDEX"); err != nil {
			return nil, err
		}
	}
	if table == "" || d.e.TableShared(table) == nil || d.e.TableShared(table).Index(s.Name) == nil {
		for _, tn := range d.e.Tables() {
			if (table == "" || tn == table) && s.Name == bytdb.PKConstraintName(tn) {
				return nil, serr.New("a primary key index cannot be renamed; its name follows the table's",
					"index", s.Name, "table", tn)
			}
		}
		if s.IfExists {
			return &Result{Notice: `relation "` + s.Name + `" does not exist, skipping`}, nil
		}
		return nil, serr.New(`relation "`+s.Name+`" does not exist`, "index", s.Name)
	}
	if err := d.e.RenameIndex(table, s.Name, s.To); err != nil {
		return nil, err
	}
	return &Result{}, nil
}

// resolveSetDefaults replaces SET col = DEFAULT markers with the
// column's default (NULL without one): a constant joins the literal
// assignments; a per-row default (DEFAULT gen_random_uuid()) becomes an
// expression assignment, evaluated per row. The maps are copied only
// when a marker is present — they belong to a parsed tree that may be
// shared.
func resolveSetDefaults(desc *bytdb.TableDesc, set map[string]any, setEx map[string]Expr) (map[string]any, map[string]Expr, error) {
	if !hasDefaultMarker(set) {
		return set, setEx, nil
	}
	defaults, err := cachedDefaults(desc) // read only below
	if err != nil {
		return nil, nil, err
	}
	outSet := make(map[string]any, len(set))
	outEx := make(map[string]Expr, len(setEx)+1)
	for col, ex := range setEx {
		outEx[col] = ex
	}
	for col, v := range set {
		if _, ok := v.(defaultMarker); !ok {
			outSet[col] = v
			continue
		}
		ord := desc.ColIndex(col)
		if ord < 0 {
			return nil, nil, noSuchColumn(desc.Name, col)
		}
		if ex, isEx := defaults[ord].(Expr); isEx {
			outEx[col] = ex
		} else {
			outSet[col] = defaults[ord]
		}
	}
	return outSet, outEx, nil
}

// targetJoinRows finds the target rows of UPDATE ... FROM or DELETE ...
// USING: the target (first, under its alias) joined with the extra
// tables under WHERE. Each target row is returned once, with the
// combined row of its first match and an environment over the combined
// scope for evaluating SET (deep-look D-52). charge is called with the
// running count, for the write cap and row budget.
func (d *DB) targetJoinRows(tx *bytdb.Txn, table, alias string, desc *bytdb.TableDesc,
	more []FromItem, where BoolExpr, charge func(int) error) (rows, combined [][]any, env *exEnv, err error) {
	items := targetFrom(table, alias, more)
	fp, err := prepareFrom(d.lookup(tx.TableShared), items, where)
	if err != nil {
		return nil, nil, nil, err
	}
	env = &exEnv{d: d, tx: tx, sc: fp.sc, subs: newSubMemo(), outer: d.outer}
	width := len(desc.Columns)
	seen := map[string]bool{}
	pk := make([]any, len(desc.PKCols))
	var cbErr error
	var kb []byte // every row's key, reused (NP-42); only a new key is copied, into seen
	err = runJoin(tx, fp, env, func(vals []any) bool {
		for i, ord := range desc.PKCols {
			pk[i] = vals[ord]
		}
		k, kerr := appendHashKey(kb[:0], pk)
		if kerr != nil {
			cbErr = kerr
			return false
		}
		kb = k
		if seen[string(k)] {
			return true // already matched: the first match decides
		}
		seen[string(k)] = true
		rows = append(rows, vals[:width:width])
		combined = append(combined, vals)
		cbErr = charge(len(rows))
		return cbErr == nil
	})
	if err == nil {
		err = cbErr
	}
	if err != nil {
		return nil, nil, nil, err
	}
	return rows, combined, env, nil
}

// hasDefaultMarker reports whether a SET map assigns DEFAULT anywhere.
func hasDefaultMarker(set map[string]any) bool {
	for _, v := range set {
		if _, ok := v.(defaultMarker); ok {
			return true
		}
	}
	return false
}
