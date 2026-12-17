package sql

import (
	"reflect"
	"slices"

	"github.com/rohanthewiz/bytdb"
	"github.com/rohanthewiz/serr"
)

// plan is the access strategy for one table read: which path to use,
// the lower bound pushed into the ordered scan, where the scan can
// stop early, and the residual filter. The whole WHERE tree stays in
// the residual filter — pushdown only narrows what is visited, so
// correctness never depends on it.
type plan struct {
	desc *bytdb.TableDesc

	get     []any    // full-PK point lookup (values in key order); nil when scanning
	index   string   // secondary index to scan; "" scans the primary index
	from    []any    // inclusive lower bound pushed into the scan; nil is unbounded
	stops   []stop   // early-termination checks, in key-column order
	reverse bool     // read the path backward (descending key order); from/stops become key bounds via revEnd
	filter  BoolExpr // residual filter: the full condition (nil: all rows)
	binds   binds    // the filter's operand ordinals within this table's rows
	pushed  []*Pred  // the conjuncts behind get/from/stops (EXPLAIN's Index Cond)
	// cols, when non-nil, is the column mask the scan decodes with
	// (bytdb.ScanOptions.Cols; colneed.go). Point gets ignore it.
	cols []bool
	// in, when set, runs the plan once per key of an IN-list conjunct
	// (inlist.go, deep-look D-38): its synthetic equality is in pushed,
	// and scanPlan rebinds it to each key in turn.
	in *inProbe
	// get1 and pushed1 back get and pushed for a point get on a
	// one-column primary key, the commonest plan, which then needs no
	// allocation beyond the plan itself (NP-47). Each is capped at one
	// element, so a later append reallocates rather than overrunning.
	get1    [1]any
	pushed1 [1]*Pred
}

type stopKind int

const (
	stopNE stopKind = iota // stop when col != val (an equality prefix has ended); val nil: col IS NULL, stop at the first non-NULL
	stopGE                 // stop when col >= val (pushed: col < val)
	stopGT                 // stop when col > val  (pushed: col <= val)
	stopLE                 // stop when col <= val (pushed: col > val, descending column)
	stopLT                 // stop when col < val  (pushed: col >= val, descending column)
)

// stop ends a scan at the first row where the column at ordinal ord
// leaves the pushed-down region. NULL column values never trigger an
// ascending range stop: NULL sorts before every value in the key
// encoding, so a NULL there means the scan is still inside (or
// entering) the region's NULL group, which the residual filter
// discards row by row. On a descending column NULLs sort after every
// value, so a NULL does stop the descending kinds.
type stop struct {
	ord  int
	kind stopKind
	val  any
}

// planScan validates the condition's columns against one table
// (qualifiers must match alias — the table's name or its FROM alias)
// and picks the access path: a point Get when every primary-key
// column has an equality predicate, else the primary index or the
// secondary index with the longest equality prefix (plus at most one
// range column), else a full scan. Only predicates that are top-level
// AND conjuncts push down; anything under OR or NOT is residual-only.
//
// probes are extra IN-list conjuncts (col IN (constants), col =
// ANY(constant array)) that may drive key probes without being part of
// the residual filter: a join step's filter holds plain Preds only (its
// scan runs without an evaluation environment), and the WHERE that
// contains the IN is checked after the join anyway. Conjuncts of that
// shape inside where itself are considered too.
func planScan(desc *bytdb.TableDesc, alias string, where BoolExpr, probes ...BoolExpr) (*plan, error) {
	return planScanOrdered(desc, alias, where, nil, probes)
}

// planScanOrdered is planScan with an ORDER BY tie-break: when paths
// tie on predicate score — redundant indexes like (a) and (a, b)
// under WHERE a = 1 — it prefers the one whose scan order also serves
// the sort keys, so the sort can be skipped for free. Order never
// outranks selectivity: a strictly better-scoring path still wins
// even when it forces a sort.
func planScanOrdered(desc *bytdb.TableDesc, alias string, where BoolExpr, keys []sortKey, probes []BoolExpr) (*plan, error) {
	p := &plan{desc: desc, filter: where}

	// Every column referenced anywhere in the tree must exist in this
	// table; record each leaf's operand ordinals for the row filter.
	res := func(c ColRef) (int, error) {
		if c.Table != "" && c.Table != alias {
			return -1, serr.New("no such table in FROM", "table", c.Table)
		}
		ord := desc.ColIndex(c.Name)
		if ord < 0 {
			return -1, noSuchColumn(alias, c.Name)
		}
		return ord, nil
	}
	if err := walkPreds(where, func(pr *Pred) error {
		l, err := res(pr.Item.Col)
		if err != nil {
			return err
		}
		r := -1
		if pr.RItem != nil {
			if r, err = res(pr.RItem.Col); err != nil {
				return err
			}
		}
		p.binds.set(pr, binding{l, r})
		return nil
	}); err != nil {
		return nil, err
	}

	// One usable conjunct per column, by kind. Only literals that fit
	// the column type are pushed; column-to-column comparisons and the
	// rest stay residual-only.
	//
	// An equality keeps the first conjunct: two different equalities on
	// one column match nothing, and the residual filter, which holds
	// both, finds that out. Range bounds keep the tightest (NP-44):
	// WHERE x > 5 AND x > 10 used to scan from 5. Any pushed bound is
	// one of the conjuncts the residual filter re-checks, so the choice
	// only changes how much is read, never which rows match.
	//
	// col IS NULL is an equality on NULL (NP-44): the key encoding sorts
	// a column's NULLs together (first ascending, last descending), so
	// the NULL group of an index column is a key region like any value's.
	// Only a nullable non-key column can hold one: a primary-key column
	// never does, and a point get or primary-key bound refuses NULL.
	eq := map[int]*Pred{}
	lo := map[int]*Pred{}
	hi := map[int]*Pred{}
	var cbuf [8]*Pred // the conjunct list, read twice below and never kept
	conj := appendConjuncts(cbuf[:0], where)
	for _, pr := range conj {
		ord := p.binds.get(pr).l
		if pr.Op == OpIsNull && pr.RItem == nil && nullableKeyCol(desc, ord) {
			if _, ok := eq[ord]; !ok {
				eq[ord] = pr
			}
			continue
		}
		if pr.RItem != nil || pr.Val == nil || !litFits(pr.Val, desc.Columns[ord].Type) {
			continue
		}
		switch pr.Op {
		case OpEQ:
			if _, ok := eq[ord]; !ok {
				eq[ord] = pr
			}
		case OpGT, OpGE:
			if cur, ok := lo[ord]; !ok || tighterBound(pr, cur, true) {
				lo[ord] = pr
			}
		case OpLT, OpLE:
			if cur, ok := hi[ord]; !ok || tighterBound(pr, cur, false) {
				hi[ord] = pr
			}
		}
	}

	// col LIKE 'prefix%' on a text column bounds a scan by its literal
	// prefix: [prefix, successor(prefix)). The LIKE itself stays in the
	// residual filter, which decides each row in range (deep-look D-44).
	// Its bounds compete with the column's other bounds like any other.
	for _, pr := range conj {
		if pr.Op != OpLike || pr.RItem != nil {
			continue
		}
		ord := p.binds.get(pr).l
		pat, ok := pr.Val.(string)
		if !ok || desc.Columns[ord].Type != bytdb.TString {
			continue
		}
		from, to, bounded, ok := likePrefixRange(pat)
		if !ok {
			continue
		}
		l := &Pred{Item: pr.Item, Op: OpGE, Val: from}
		if cur, has := lo[ord]; !has || tighterBound(l, cur, true) {
			lo[ord] = l
		}
		if bounded {
			h := &Pred{Item: pr.Item, Op: OpLT, Val: to}
			if cur, has := hi[ord]; !has || tighterBound(h, cur, false) {
				hi[ord] = h
			}
		}
	}

	// One IN-list (or = ANY constant array) conjunct may act as an
	// equality whose value varies per probe (inlist.go). probeOrd keeps
	// its column out of the "pinned to a constant" set the order checks
	// use: across probes the column takes several values, in order.
	probe := chooseInProbe(desc, alias, where, probes, eq, lo, hi)
	probeOrd := -1
	if probe != nil {
		probeOrd = probe.ord
	}

	// A full-PK equality is a point lookup.
	if k := eqPrefix(desc.PKCols, eq); k == len(desc.PKCols) {
		if k == 1 {
			p.get, p.pushed = p.get1[:1:1], p.pushed1[:0:1]
		} else {
			p.get = make([]any, k)
		}
		for i, ord := range desc.PKCols {
			p.get[i] = eq[ord].Val
			p.pushed = append(p.pushed, eq[ord])
		}
		p.attachProbe(probe)
		return p, nil
	}

	// Otherwise score the primary index and every secondary index;
	// equality columns dominate, a bounded range column breaks ties.
	// The primary index wins ties (no entry -> row indirection) —
	// unless the caller passed sort keys and an equal-scoring path
	// serves their order while the incumbent does not. Zero-score ties
	// are left alone: swapping a full scan for an unbounded index walk
	// is a real cost tradeoff, decided by chooseOrderedPlan's
	// LIMIT-gated override instead.
	serves := func(idx *bytdb.IndexDesc, cols []int) bool {
		if len(keys) == 0 {
			return false
		}
		pinned := map[int]bool{}
		for i, k := 0, eqPrefix(cols, eq); i < k; i++ {
			if cols[i] != probeOrd {
				pinned[cols[i]] = true
			}
		}
		ok, _ := pathOrder(desc, idx, pinned, keys)
		return ok
	}
	var bestIdx *bytdb.IndexDesc // nil: the primary index
	bestCols, bestScore := desc.PKCols, pathScore(desc.PKCols, eq, lo, hi)
	bestServes := serves(nil, desc.PKCols)
	for i := range desc.Indexes {
		idx := &desc.Indexes[i]
		s := pathScore(idx.Cols, eq, lo, hi)
		if s > bestScore || (s == bestScore && s > 0 && !bestServes && serves(idx, idx.Cols)) {
			bestIdx, bestCols, bestScore = idx, idx.Cols, s
			bestServes = serves(idx, idx.Cols)
		}
	}
	if bestScore == 0 {
		return p, nil // full scan of the primary index (a probe cannot score 0)
	}
	if bestIdx != nil {
		p.index = bestIdx.Name
	}
	k := eqPrefix(bestCols, eq)
	for i := 0; i < k; i++ {
		pr := eq[bestCols[i]]
		p.from = append(p.from, pr.Val)
		p.stops = append(p.stops, stop{bestCols[i], stopNE, pr.Val})
		p.pushed = append(p.pushed, pr)
	}
	if k < len(bestCols) {
		if bestIdx != nil && bestIdx.DescAt(k) {
			// A descending key column scans from high to low: the upper
			// bound starts the scan (inclusive; for OpLT the residual
			// filter discards the rows equal to it) and the lower bound
			// stops it.
			if h, ok := hi[bestCols[k]]; ok {
				p.from = append(p.from, h.Val)
				p.pushed = append(p.pushed, h)
			}
			if l, ok := lo[bestCols[k]]; ok {
				kind := stopLE
				if l.Op == OpGE {
					kind = stopLT
				}
				p.stops = append(p.stops, stop{bestCols[k], kind, l.Val})
				p.pushed = append(p.pushed, l)
			}
		} else {
			if l, ok := lo[bestCols[k]]; ok {
				// The bound is inclusive; for OpGT the residual filter
				// discards the rows equal to it.
				p.from = append(p.from, l.Val)
				p.pushed = append(p.pushed, l)
			}
			if h, ok := hi[bestCols[k]]; ok {
				kind := stopGE
				if h.Op == OpLE {
					kind = stopGT
				}
				p.stops = append(p.stops, stop{bestCols[k], kind, h.Val})
				p.pushed = append(p.pushed, h)
			}
		}
	}
	p.attachProbe(probe)
	return p, nil
}

// rebind refreshes the plan's pushed-down values from its pushed
// conjuncts, after the caller mutated those Preds' Vals in place (the
// nested-loop join re-binds its templates per outer row — see
// joinStep.rowPlan). The access path itself cannot have changed: which
// columns carry predicates, and the Go type of each bound value, are
// fixed across rows. The positional mapping below is exact because of
// planScanOrdered's append order: the equality prefix contributes
// matched (from[i], stops[i], pushed[i]) triples, then an optional
// range lower bound appends to from before an optional range stop
// appends to stops — in both the ascending and descending arrangements.
func (p *plan) rebind() {
	if p.get != nil {
		for i := range p.get {
			p.get[i] = p.pushed[i].Val
		}
		return
	}
	eqN := 0
	for eqN < len(p.stops) && p.stops[eqN].kind == stopNE {
		eqN++
	}
	n := 0
	for i := 0; i < eqN; i++ {
		p.from[i] = p.pushed[n].Val
		p.stops[i].val = p.pushed[n].Val
		n++
	}
	if len(p.from) > eqN {
		p.from[eqN] = p.pushed[n].Val
		n++
	}
	if len(p.stops) > eqN {
		p.stops[eqN].val = p.pushed[n].Val
	}
}

// conjuncts flattens the predicates that must hold for every matching
// row: leaves of top-level AND chains. OR and NOT subtrees contribute
// nothing (their predicates are not individually required).
func conjuncts(e BoolExpr) []*Pred {
	return appendConjuncts(nil, e)
}

// appendConjuncts is conjuncts appending to dst, so a caller that only
// reads the list can build it in a stack buffer (NP-47): a lone Pred
// used to cost a one-element slice, and each nested And a slice per
// level, at every planning of every statement.
func appendConjuncts(dst []*Pred, e BoolExpr) []*Pred {
	switch n := e.(type) {
	case *Pred:
		return append(dst, n)
	case *And:
		for _, sub := range n.Exprs {
			dst = appendConjuncts(dst, sub)
		}
	}
	return dst
}

// eqPrefix is the number of leading key columns with an equality
// predicate.
func eqPrefix(cols []int, eq map[int]*Pred) int {
	k := 0
	for k < len(cols) {
		if _, ok := eq[cols[k]]; !ok {
			break
		}
		k++
	}
	return k
}

// tighterBound reports whether cand bounds a column more narrowly than
// cur, both on the same side: lower bounds (> and >=) when lower, upper
// bounds (< and <=) otherwise. A larger lower bound or a smaller upper
// bound is tighter; at the same value the strict operator is, since it
// leaves the value's own rows out (x > 10 inside x >= 10). Values that
// do not compare (kinds compareVals cannot order) keep cur: either bound
// is correct, the residual filter holds both.
//
// Comparing the bounds by compareVals is comparing them in key order:
// litFits admits only values whose key order is their comparison order
// (the property stopped relies on). A descending index column needs no
// special case: lo and hi name value bounds, and the plan maps them
// onto the walk direction afterwards.
func tighterBound(cand, cur *Pred, lower bool) bool {
	c, ok := compareVals(cand.Val, cur.Val)
	if !ok {
		return false
	}
	if !lower {
		c = -c
	}
	if c != 0 {
		return c > 0
	}
	return (cand.Op == OpGT || cand.Op == OpLT) && cur.Op != cand.Op
}

// nullableKeyCol reports whether column ord may hold NULL and is not a
// primary-key column: the columns whose IS NULL can drive an index scan
// (see planScanOrdered). A NOT NULL column has an empty NULL group, and
// a primary-key column is NOT NULL and keys rows by value, which the
// engine refuses to bound by NULL.
func nullableKeyCol(desc *bytdb.TableDesc, ord int) bool {
	return !desc.Columns[ord].NotNull && !slices.Contains(desc.PKCols, ord)
}

// pathScore rates an access path by its equality prefix (4 a column)
// and the range bounds on the next column (1 each).
//
// An IS NULL in the prefix (NP-44) counts 3, one less than a value
// equality, and only beside something else: a path whose pushed
// conditions are all IS NULL scores 0, so the planner keeps the full
// scan. Without statistics no condition's selectivity is known, but a
// NULL group's is the least predictable: a queue's processed_at IS NULL
// picks a few rows, a soft delete's deleted_at IS NULL nearly all of
// them, and an index scan reads a row several times slower than a full
// scan (measured, 100k rows 99% NULL, count(*): index 22 ms, full scan
// 4.7 ms). Beside a value equality or a range on the same index, the
// NULL group only narrows a region the path reads anyway:
//
//	(deleted_at, user_id)  deleted_at IS NULL AND user_id = 5   7: both pushed
//	(user_id, deleted_at)  user_id = 5 AND deleted_at IS NULL   7: the IS NULL narrows user_id = 5
//	(deleted_at, created)  deleted_at IS NULL AND created > $1  4: the NULL group past $1
//	(deleted_at)           deleted_at IS NULL                   0: a full scan, as before NP-44
//
// And with each column indexed alone, WHERE user_id = 5 AND deleted_at
// IS NULL takes the user_id index, whichever index was created first.
func pathScore(cols []int, eq, lo, hi map[int]*Pred) int {
	k := eqPrefix(cols, eq)
	score, values := 0, 0
	for _, ord := range cols[:k] {
		if eq[ord].Op == OpIsNull {
			score += 3
		} else {
			score += 4
			values++
		}
	}
	bounds := 0
	if k < len(cols) {
		if _, ok := lo[cols[k]]; ok {
			bounds++
		}
		if _, ok := hi[cols[k]]; ok {
			bounds++
		}
	}
	if values == 0 && bounds == 0 {
		return 0 // nothing but IS NULL: not worth an index walk on its own
	}
	return score + bounds
}

// litFits reports whether a parsed literal can be pushed into a scan
// bound for a column of type t — i.e. the engine's coercion accepts
// it. Literals that don't fit are still evaluated by the residual
// filter, just without pushdown.
//
// The value must also be in the column's canonical runtime form, not
// just one the engine would coerce: the pushed value doubles as a scan
// stop (stopped compares it with each row's stored value through
// compareVals), and a stop that cannot compare ends the scan. The typed
// bind pass already converts literals that meet these columns —
// '2024-01-01' against a timestamp becomes its microsecond count, a
// uuid string its 16 bytes — so this only has to recognize the result.
//
// Timestamp, date and uuid keys used to fall through to false, so a
// uuid primary-key lookup was a full scan and a join on one a scan per
// outer row (3000 × 3000 rows: 1.75 s against 8 ms for an int key;
// deep-look D-37).
func litFits(v any, t bytdb.ColType) bool {
	switch t {
	case bytdb.TInt:
		_, ok := v.(int64)
		return ok
	case bytdb.TFloat:
		switch v.(type) {
		case int64, float64:
			return true
		}
	case bytdb.TString:
		_, ok := v.(string)
		return ok
	case bytdb.TBool:
		_, ok := v.(bool)
		return ok
	case bytdb.TTimestamp, bytdb.TTimestampNTZ, bytdb.TDate:
		// Microseconds or days since the epoch. A time.Time (a bound Go
		// parameter the pass has not converted) stays residual: it
		// would not compare as a stop.
		_, ok := v.(int64)
		return ok
	case bytdb.TNumeric:
		// A Decimal, or an integer the engine promotes exactly when it
		// encodes the key. A float stays residual: Postgres compares
		// numeric with float8 as float8, and a key holds the exact value.
		switch v.(type) {
		case bytdb.Decimal, int64:
			return true
		}
	case bytdb.TUUID:
		// Exactly 16 bytes: anything else the engine refuses to encode,
		// and the residual comparison rejects every row anyway.
		b, ok := v.([]byte)
		return ok && len(b) == 16
	case bytdb.TBit, bytdb.TVarBit:
		// '0'/'1' text, whose byte order is the bit strings' order.
		_, ok := v.(string)
		return ok
	case bytdb.TCIText:
		// Keys hold the lowercase form, as citext compares.
		_, ok := v.(bytdb.CIText)
		return ok
	case bytdb.TMoney:
		// Cents in an int64: key order is money order.
		_, ok := v.(int64)
		return ok
	case bytdb.TInterval:
		// Keys order by span, as the comparison does (N-053).
		_, ok := v.(bytdb.Interval)
		return ok
	case bytdb.TBytes:
		// Keys hold the bytes escaped so that they sort as bytes.Compare
		// orders them, which is how compareVals and Postgres's byteacmp
		// order bytea. A bytea primary key or index was never used: a
		// lookup by key was a full scan (NP-44).
		_, ok := v.([]byte)
		return ok
	}
	return false // arrays, jsonb: no ordered key pushdown
}

// likePrefixRange derives the key range a LIKE pattern's literal prefix
// confines matches to: every match starts with the bytes before the
// first unescaped % or _, so it lies in [from, to), where to is the
// smallest string above every string with that prefix (the prefix with
// trailing 0xFF bytes dropped and its last byte incremented). bounded
// is false when no such string exists (a prefix of only 0xFF bytes). ok
// is false when the pattern has no literal prefix, or a trailing escape
// (an error the residual LIKE reports). Strings order bytewise, in keys
// and in comparisons alike, so the range is exact for any UTF-8.
func likePrefixRange(pat string) (from, to string, bounded, ok bool) {
	var b []byte
scan:
	for i := 0; i < len(pat); i++ {
		switch c := pat[i]; c {
		case '%', '_':
			break scan
		case '\\':
			if i+1 >= len(pat) {
				return "", "", false, false
			}
			i++
			b = append(b, pat[i])
		default:
			b = append(b, c)
		}
	}
	if len(b) == 0 {
		return "", "", false, false
	}
	from = string(b)
	for len(b) > 0 && b[len(b)-1] == 0xFF {
		b = b[:len(b)-1]
	}
	if len(b) == 0 {
		return from, "", false, true
	}
	b[len(b)-1]++
	return from, string(b), true, true
}

// pushKind classifies a value by what litFits decides on: its Go type
// and, for a byte string, whether it is uuid-sized. A plan built with a
// value pushed (or not) stays right for a later value of the same kind,
// so the plan caches that rebind values in place (join templates,
// correlated-subquery templates) keep a plan only while every value's
// kind is unchanged. The Go type alone is not enough: a bytea column
// joined to a uuid key can bring 16 bytes on one row (pushed) and 5 on
// the next, which the engine refuses to encode as a uuid bound.
type pushKind struct {
	t      reflect.Type
	uuidSz bool
}

func pushKindOf(v any) pushKind {
	b, ok := v.([]byte)
	return pushKind{t: reflect.TypeOf(v), uuidSz: ok && len(b) == 16}
}

// chooseOrderedPlan picks the scan path for a single-table SELECT,
// preferring one that reads rows already in ORDER BY order so the sort
// can be skipped. It starts from the ordinary WHERE-driven plan: if
// that path already serves the order (forward or reversed — bounds
// reverse along with the walk) it uses it. Otherwise, only when the WHERE pushed nothing
// and a LIMIT bounds the result, it looks for a secondary index whose
// order serves the sort, trading a full scan plus sort for a bounded
// ordered index walk. The second result reports whether the sort can
// be skipped.
func chooseOrderedPlan(desc *bytdb.TableDesc, alias string, where BoolExpr, keys []sortKey, limited bool, probes []BoolExpr) (*plan, bool, error) {
	p, err := planScanOrdered(desc, alias, where, keys, probes)
	if err != nil {
		return nil, false, err
	}
	if len(keys) == 0 {
		return p, false, nil
	}
	if ok, rev := p.orderSatisfied(desc, keys); ok {
		p.reverse = rev
		return p, true, nil
	}
	// Override only a plain full scan (WHERE chose no path) and only
	// when a LIMIT makes the ordered index walk clearly worthwhile.
	if !limited || p.get != nil || p.index != "" || p.from != nil || len(p.stops) > 0 {
		return p, false, nil
	}
	for i := range desc.Indexes {
		cand := &plan{desc: desc, index: desc.Indexes[i].Name, filter: p.filter, binds: p.binds}
		if ok, rev := cand.orderSatisfied(desc, keys); ok {
			cand.reverse = rev
			return cand, true, nil
		}
	}
	return p, false, nil
}

// orderSatisfied reports whether scanning this plan's access path
// yields rows already in the order the sort keys request, and if so
// whether the scan must run in reverse (descending key order). keys
// carry combined-row ordinals which, for a single table, are the
// table's column ordinals.
//
// Each key column of the path advances a fixed way as the forward scan
// proceeds — ascending for a primary-key or plain index column,
// descending for a DESC index column. A leading run pinned to a
// constant by an equality predicate carries no order and is skipped in
// both the keys and the path; the remaining sort keys must then match
// the remaining path columns one for one, all demanding the same scan
// direction. NULLs are the catch: the key encoding orders them opposite
// to ORDER BY's NULLS LAST/FIRST, so any column that can hold NULL
// cannot have its order served from the scan — every ordering column
// must be NOT NULL (a primary-key column always is). Bounds are no
// obstacle to reversing: the region a forward scan visits is delimited
// by keys on both edges (from below, the stops above), so the reverse
// walk just enters at the high edge (revEnd) and stops at from.
func (p *plan) orderSatisfied(desc *bytdb.TableDesc, keys []sortKey) (ok, reverse bool) {
	if p.get != nil {
		return false, false
	}
	var idx *bytdb.IndexDesc
	if p.index != "" {
		if idx = desc.Index(p.index); idx == nil {
			return false, false
		}
	}
	pinned := map[int]bool{}
	for _, st := range p.stops {
		if st.kind == stopNE && (p.in == nil || st.ord != p.in.ord) {
			pinned[st.ord] = true
		}
	}
	return pathOrder(desc, idx, pinned, keys)
}

// pathOrder is orderSatisfied's core over a bare path: the primary
// index (idx nil) or a secondary index, with pinned naming the
// columns an equality predicate holds constant.
func pathOrder(desc *bytdb.TableDesc, idx *bytdb.IndexDesc, pinned map[int]bool, keys []sortKey) (ok, reverse bool) {
	cols := desc.PKCols
	asc := func(int) bool { return true } // primary-key columns sort ascending
	if idx != nil {
		cols = idx.Cols
		asc = func(i int) bool { return !idx.DescAt(i) }
	}
	nonNull := func(ord int) bool {
		return slices.Contains(desc.PKCols, ord) || desc.Columns[ord].NotNull
	}
	try := func(rev bool) bool {
		ki := 0
		for _, k := range keys {
			if pinned[k.ord] {
				continue // pinned to a constant: contributes no order
			}
			for ki < len(cols) && pinned[cols[ki]] {
				ki++
			}
			if ki >= len(cols) || cols[ki] != k.ord || !nonNull(k.ord) {
				return false
			}
			colAsc := asc(ki)
			if rev {
				colAsc = !colAsc
			}
			if k.desc == colAsc { // want descending where the column ascends, or vice versa
				return false
			}
			ki++
		}
		return true
	}
	if try(false) {
		return true, false
	}
	if try(true) {
		return true, true
	}
	return false, false
}

// revEnd derives a reverse scan's upper bound from the plan's forward
// stops. The stops describe where a forward walk of the region would
// end; read backward that edge is where the walk begins, so it must
// become a key bound (the stop checks themselves are forward-
// directional and are skipped in reverse — see scanPlan). Each stopNE
// contributes its pinned equality value; the range stop, if any,
// contributes its value with the bound closed or open by kind: a
// forward walk stopping AT the value excludes its group (stopGE/
// stopLE), one stopping only PAST it includes the group (stopGT/
// stopLT). With no range stop the bound stays closed, covering the
// whole equality region. Values sit in path-column order, matching the
// engine's partial-prefix bound encoding (a DESC index column's value
// is byte-inverted there just as it was when pushed forward).
func (p *plan) revEnd() (to []any, toIncl bool) {
	toIncl = true
	for _, st := range p.stops {
		to = append(to, st.val)
		switch st.kind {
		case stopGE, stopLE:
			toIncl = false
		case stopGT, stopLT:
			toIncl = true
		}
	}
	return to, toIncl
}
