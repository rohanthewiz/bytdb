package sql

// window_agg.go: aggregate windows — sum(x) OVER (...) and the rest of
// the aggregates over each row's frame (NP-43).
//
// A partition is assigned by one of four strategies, picked from the
// frame and the call:
//
//	frame / call                      strategy                       cost
//	────────────────────────────────  ─────────────────────────────  ───────────────
//	UNBOUNDED PRECEDING start,        anchored: one accumulator      O(rows)
//	no EXCLUDE                        that only grows
//	moving start, invertible          moving: retract the rows       O(rows)
//	aggregate                         leaving the head, add the
//	                                  rows entering the tail
//	moving start, min / max           monotonic deque                O(rows)
//	anything else: float sums,        recompute each distinct        O(rows × width)
//	string_agg, array_agg, DISTINCT,  frame afresh
//	volatile arguments
//
// EXCLUDE takes the moving strategy too when the aggregate is
// invertible: the excluded rows are retracted, the value read, and the
// rows added back (O(1) a row for EXCLUDE CURRENT ROW, O(peers) for
// GROUP and TIES); otherwise each distinct segment list is recomputed.
//
// Every strategy gives the value a fresh accumulation of the frame would
// give, bit for bit: the moving state is used only where retracting an
// input restores exactly the state its absence would have built, and
// any step that cannot promise that (see mover.pull) falls back to
// rebuilding the frame from scratch, which is the recompute strategy's
// own computation. That is also Postgres's rule: its moving-aggregate
// mode runs only for aggregates with an exact inverse transition (none
// for float sums), and restarts the aggregate whenever the inverse
// declines, as numeric's does when the input that set the result's
// scale leaves. The one difference is an error that depends on the
// order of additions: an int (or money) total whose running sum leaves
// int64 part-way through a fresh accumulation, though the frame's total
// fits, errors when recomputed but not when moved, since the mover never
// adds the frame in that order. Postgres's own moving mode has the same
// property (money's cash_pl/cash_mi), and it takes values near 2^63.
//
// Inputs are memoized: each partition position's FILTER verdict and
// argument value are evaluated the first time a frame needs them and
// kept for the partition, so a row shared by many frames is evaluated
// once. The first evaluation happens in the order the recompute
// strategy would have reached the row, so an argument that errors on
// some row errors at the same point. A call whose argument or FILTER is
// volatile (random(), nextval(), ...) is not memoized and never moves:
// it evaluates per frame row as before, which is also what Postgres does
// with a volatile window aggregate (no moving mode, arguments evaluated
// per aggregation).

import (
	"context"
	"slices"
	"sync"

	"github.com/rohanthewiz/bytdb"
)

// aggWin is an aggregate window call's setup, the same for every
// partition: the accumulator each frame starts from and how the call
// may be computed.
type aggWin struct {
	// tmpl is the accumulator every frame starts from: copied, never
	// written. Under memo its FILTER is cleared and its argument is
	// column 0 of the one-value row aggFrame.add hands it, because the
	// memo evaluates both; otherwise it evaluates them itself.
	tmpl accum
	memo bool
	star bool // count(*): no argument
	kind moveKind
}

// moveKind is how an aggregate window may slide.
type moveKind uint8

const (
	moveNone    moveKind = iota // recompute each distinct frame
	moveRetract                 // mover: exact inverse transitions
	moveDeque                   // min / max: monotonic deque
)

// inState is a memoized input's state at one partition position.
type inState uint8

const (
	inUnseen inState = iota // not evaluated yet
	inOut                   // FILTER rejected the row
	inIn                    // admitted; the argument value is in aggFrame.vals
)

// newAggWin builds the call's setup. The accumulator's typing follows
// the GROUP BY path's: sum over a known bigint totals as numeric
// (N-094), FILTER gates each frame row, string_agg's delimiter
// evaluates per row, and array_agg renders its elements by the
// argument's type, as in a group (N-104).
func (wx *winExec) newAggWin() *aggWin {
	w, sc := wx.w, wx.sc
	var argType bytdb.ColType
	if w.Arg != nil {
		argType = exprType(sc, w.Arg)
	}
	tot := argType
	if w.Arg != nil {
		tot = sumArgType(w.Agg, argType, int8Expr(sc.colLookup(), w.Arg))
	}
	intSum, numArg := intSumType(tot), tot == bytdb.TNumeric
	aw := &aggWin{
		memo: windowStrategies && !exprVolatile(w.Arg) && !exprVolatile(w.Filter),
		star: w.Arg == nil,
	}
	spec := &accumSpec{filter: w.Filter, sepEx: w.Sep, elemType: argType}
	aw.tmpl = accum{fn: w.Agg, ord: -1, argEx: w.Arg, intSum: intSum, numArg: numArg, distinct: w.Distinct,
		money: argType == bytdb.TMoney, arr: argType == bytdb.TTextArray, spec: spec}
	if aw.memo {
		aw.tmpl.spec = &accumSpec{sepEx: w.Sep, elemType: argType}
		aw.tmpl.argEx = nil
		if !aw.star {
			aw.tmpl.ord = 0
		}
	}
	if aw.memo && !w.Distinct {
		switch w.Agg {
		case AggCount, AggBoolAnd, AggBoolOr, AggEvery:
			aw.kind = moveRetract
		case AggSum, AggAvg:
			// Only an exact total can retract: integers (and money) and
			// numerics. A float total has no exact inverse — removing a
			// value does not undo the rounding adding it did — and an
			// interval total is left to recompute.
			if intSum || numArg {
				aw.kind = moveRetract
			}
		case AggBitXor:
			// xor is its own inverse on integers; bit strings recompute.
			if argType == bytdb.TInt || !concrete(argType) {
				aw.kind = moveRetract
			}
		case AggMin, AggMax:
			aw.kind = moveDeque
		}
	}
	return aw
}

// windowStrategies switches on the memoized inputs and the moving and
// deque strategies. Tests turn it off to compare every frame with the
// plain recompute (an unmemoized fresh accumulation per distinct frame),
// which is the reference the strategies must reproduce.
var windowStrategies = true

// aggFrame computes one aggregate window over one sorted partition.
type aggFrame struct {
	wx   *winExec
	aw   *aggWin
	fr   *framer
	idxs []int

	// The memoized inputs, by partition position (see inState).
	state []inState
	vals  []any
	one   [1]any // the one-column row a memoized input reaches accum.add in

	// scratch is the accumulator the recompute and anchored strategies
	// start over in; seen is its DISTINCT set, cleared per frame.
	scratch accum
	seen    map[string]bool

	// Frame evaluation has no scan underneath to notice a cancel, so
	// every accumulation step polls (NP-19).
	ctx   context.Context
	polls int
}

// assignAggFrame fills an aggregate window for one sorted partition; see
// the strategy table at the top of the file.
func (wx *winExec) assignAggFrame(fr *framer, idxs []int) error {
	if wx.agg == nil {
		wx.agg = wx.newAggWin()
	}
	af := &aggFrame{wx: wx, aw: wx.agg, fr: fr, idxs: idxs, ctx: wx.env.ctx()}
	if af.aw.memo {
		af.state = make([]inState, len(idxs))
		af.vals = make([]any, len(idxs))
	}
	switch {
	case fr.fs.exclude != ExcludeNoOthers:
		return af.excluding()
	case fr.fs.start == BoundUnboundedPreceding:
		return af.anchored()
	case af.aw.kind == moveRetract:
		return af.moving()
	case af.aw.kind == moveDeque:
		return af.minMax()
	}
	return af.recompute()
}

// set writes partition position n's window value.
func (af *aggFrame) set(n int, v any) {
	af.wx.winvals[af.idxs[n]][af.wx.wi] = v
}

// start resets the scratch accumulator to the call's template and
// returns it.
func (af *aggFrame) start() *accum {
	af.scratch = af.aw.tmpl
	if af.scratch.distinct {
		// Dedup state is per accumulation: the anchored strategy keeps
		// one accumulator over a growing frame (its seen set grows with
		// it), while recomputing starts fresh per frame, exactly matching
		// each frame's distinct value set.
		if af.seen == nil {
			af.seen = map[string]bool{}
		}
		clear(af.seen)
		af.scratch.seen = af.seen
	}
	return &af.scratch
}

// need evaluates position k's input if it has not been yet: the FILTER
// first, then the argument for an admitted row, as accum.add orders
// them.
func (af *aggFrame) need(k int) error {
	if af.state[k] != inUnseen {
		return nil
	}
	env := af.wx.env
	env.row = af.wx.base[af.idxs[k]]
	if f := af.wx.w.Filter; f != nil {
		t, err := evalTruth(env, f)
		if err != nil {
			return err
		}
		if t != triTrue {
			af.state[k] = inOut
			return nil
		}
	}
	if !af.aw.star {
		v, err := evalEx(env, af.wx.w.Arg)
		if err != nil {
			return err
		}
		af.vals[k] = v
	}
	af.state[k] = inIn
	return nil
}

// add accumulates partition position k into acc.
func (af *aggFrame) add(acc *accum, k int) error {
	if err := pollCancel(af.ctx, &af.polls); err != nil {
		return err
	}
	env, row := af.wx.env, af.wx.base[af.idxs[k]]
	if !af.aw.memo {
		env.row = row
		return acc.add(env, row)
	}
	if err := af.need(k); err != nil {
		return err
	}
	if af.state[k] != inIn {
		return nil
	}
	af.one[0] = af.vals[k]
	env.row = row // string_agg's delimiter reads the row
	return acc.add(env, af.one[:])
}

// fresh accumulates the frame segs afresh and returns its value: the
// recompute strategy's step, and every other strategy's fallback.
func (af *aggFrame) fresh(segs ...seg) (any, error) {
	acc := af.start()
	for _, s := range segs {
		for k := s.lo; k < s.hi; k++ {
			if err := af.add(acc, k); err != nil {
				return nil, err
			}
		}
	}
	return acc.value(), nil
}

// anchored assigns a frame anchored at the partition start (UNBOUNDED
// PRECEDING), which only ever grows — every end-bound type is
// nondecreasing in the row position (RANGE offset ends included:
// rangeEdges keeps them as running maxima, as Postgres does) — so one
// accumulator extends forward and the common default frame stays
// O(rows).
func (af *aggFrame) anchored() error {
	acc := af.start()
	done := 0 // rows accumulated so far: the frame is positions [0, done)
	for n := range af.idxs {
		_, hi := af.fr.bounds(n)
		// hi is non-decreasing, which makes this loop O(rows) overall.
		// Calendar arithmetic once broke that: under RANGE ... 1 mon
		// PRECEDING over timestamps, 2024-03-30 12:00 - 1 mon =
		// 02-29 12:00 but the next row's 2024-03-31 00:00 - 1 mon =
		// 02-29 00:00, so the exact frame end moves back, and NP-24
		// started over here to drop the rows past it. Since N-125 the
		// end stays put instead, as Postgres's does (rangeEdges), so
		// this never fires. It stays as a guard: should a bound ever
		// move back, aggregates cannot remove rows, and starting over
		// keeps the value the exact frame's rather than leaking rows.
		if hi < done {
			acc, done = af.start(), 0
		}
		for ; done < hi; done++ {
			if err := af.add(acc, done); err != nil {
				return err
			}
		}
		af.set(n, acc.value())
	}
	return nil
}

// recompute assigns each distinct frame [lo, hi) by accumulating it
// afresh, memoizing the last range since consecutive rows often share a
// frame (always, for RANGE/GROUPS peers). O(rows × frame width): the
// strategy for aggregates with no exact inverse.
func (af *aggFrame) recompute() error {
	lastLo, lastHi := -1, -1
	var lastV any
	for n := range af.idxs {
		lo, hi := af.fr.bounds(n)
		if lo != lastLo || hi != lastHi {
			v, err := af.fresh(seg{lo, hi})
			if err != nil {
				return err
			}
			lastV, lastLo, lastHi = v, lo, hi
		}
		af.set(n, lastV)
	}
	return nil
}

// moving assigns a sliding frame through a mover: each step retracts
// the rows that left the head and adds the rows that entered the tail.
func (af *aggFrame) moving() error {
	m := &mover{af: af}
	lastLo, lastHi := -1, -1
	var lastV any
	for n := range af.idxs {
		lo, hi := af.fr.bounds(n)
		if lo != lastLo || hi != lastHi {
			// A failed slide was a fresh accumulation of [lo, hi) — the
			// recompute strategy's own step — so its error is the one
			// recomputing would have raised.
			if err := m.slide(lo, hi); err != nil {
				return err
			}
			lastV, lastLo, lastHi = m.acc.value(), lo, hi
		}
		af.set(n, lastV)
	}
	return nil
}

// excluding assigns a frame with an EXCLUDE clause, which hollows a
// hole that moves with the current row. Whole peer groups share segment
// lists under RANGE/GROUPS frames with EXCLUDE GROUP, so the last
// segment list's value is memoized. An invertible aggregate keeps a
// mover over the frame's bounds and retracts the hole from it; anything
// else, or a mover that declines, accumulates the segments afresh.
func (af *aggFrame) excluding() error {
	var m *mover
	if af.aw.kind == moveRetract {
		m = &mover{af: af}
	}
	var lastSegs, segbuf []seg
	var lastV any
	have := false // guards the first row: empty segs == empty memo otherwise
	for n := range af.idxs {
		segbuf = af.fr.segs(n, segbuf[:0])
		if !have || !slices.Equal(segbuf, lastSegs) {
			var v any
			ok := false
			if m != nil {
				lo, hi := af.fr.bounds(n)
				v, ok = m.hollow(lo, hi, segbuf)
			}
			if !ok {
				var err error
				if v, err = af.fresh(segbuf...); err != nil {
					return err
				}
			}
			lastV, have = v, true
			lastSegs = append(lastSegs[:0], segbuf...)
		}
		af.set(n, lastV)
	}
	return nil
}

// mover is an accumulator over a frame [lo, hi) of partition positions
// that slides forward. Like Postgres's moving-aggregate mode, a step
// first retracts the rows that left the head (inverse transitions) and
// then adds the rows that entered the tail:
//
//	before  [lo ............ hi)
//	after         [lo' ............ hi')
//	        pull ─┘          └─ push
//
// valid is false before the first frame and after a step that could not
// keep the state exact; the next frame then rebuilds from scratch.
type mover struct {
	af     *aggFrame
	acc    accum
	lo, hi int
	valid  bool

	// What retracting needs that the accumulator does not keep. A
	// numeric total's scale is the largest scale among its inputs, so
	// the inputs at that scale are counted: the last of them cannot
	// leave without leaving the total at a stale scale (Postgres's
	// do_numeric_discard declines in that case too). nDec counts the
	// finite numeric inputs. Booleans are counted by value: bool_and is
	// "no false", bool_or "some true".
	nDec          int
	maxScale      int32
	nMax          int
	nTrue, nFalse int64
}

// reset rebuilds the state for [lo, hi) from scratch: exactly the
// recompute strategy's fresh accumulation.
func (m *mover) reset(lo, hi int) error {
	m.acc = m.af.aw.tmpl
	m.nDec, m.maxScale, m.nMax, m.nTrue, m.nFalse = 0, 0, 0, 0, 0
	m.valid = false
	for k := lo; k < hi; k++ {
		if err := m.push(k); err != nil {
			return err
		}
	}
	m.lo, m.hi, m.valid = lo, hi, true
	return nil
}

// slide moves the state to the frame [lo, hi). A frame that moved back
// (calendar RANGE arithmetic can) or past the old one entirely is
// rebuilt; so is one whose step could not stay exact.
func (m *mover) slide(lo, hi int) error {
	if !m.valid || lo < m.lo || hi < m.hi || lo >= m.hi {
		return m.reset(lo, hi)
	}
	for ; m.lo < lo; m.lo++ {
		if !m.pull(m.lo) {
			return m.reset(lo, hi)
		}
	}
	for ; m.hi < hi; m.hi++ {
		if err := m.push(m.hi); err != nil {
			// An add that fails mid-slide (an int total overflowing in
			// an order a fresh accumulation does not take, say) defers
			// to the fresh accumulation, which fails only if it would
			// have failed anyway.
			return m.reset(lo, hi)
		}
	}
	return nil
}

// hollow returns the value of the frame [lo, hi) with the excluded
// positions — those segs, the frame's surviving pieces, leave out —
// taken out: it slides to [lo, hi), retracts the hole, reads the value
// and adds the hole back. ok is false when that could not stay exact
// (or the slide failed), leaving the row to a fresh accumulation of
// segs, which also raises any error the row's frame really has: an
// error rebuilding [lo, hi) may be in the hole, which the row's own
// frame does not evaluate.
func (m *mover) hollow(lo, hi int, segs []seg) (v any, ok bool) {
	if m.slide(lo, hi) != nil {
		m.valid = false
		return nil, false
	}
	// The hole is [lo, hi) minus segs: at most two runs, since segs
	// are at most three ordered pieces inside [lo, hi).
	var holes [3]seg
	nh, p := 0, lo
	for _, s := range segs {
		if p < s.lo {
			holes[nh], nh = seg{p, s.lo}, nh+1
		}
		p = s.hi
	}
	if p < hi {
		holes[nh], nh = seg{p, hi}, nh+1
	}
	for _, h := range holes[:nh] {
		for k := h.lo; k < h.hi; k++ {
			if !m.pull(k) {
				m.valid = false
				return nil, false
			}
		}
	}
	v = m.acc.value()
	for _, h := range holes[:nh] {
		for k := h.lo; k < h.hi; k++ {
			if m.push(k) != nil {
				m.valid = false // v is right; the state is not
				return v, true
			}
		}
	}
	return v, true
}

// push adds position k and does mover's own bookkeeping for it.
func (m *mover) push(k int) error {
	af := m.af
	if err := af.add(&m.acc, k); err != nil {
		return err
	}
	if af.state[k] != inIn {
		return nil
	}
	switch v := af.vals[k].(type) {
	case bytdb.Decimal:
		if v.IsNaN() || v.IsInf(0) {
			return nil // not part of the finite total; pull declines it
		}
		switch s := v.Scale(); {
		case m.nDec == 0 || s > m.maxScale:
			m.maxScale, m.nMax = s, 1
		case s == m.maxScale:
			m.nMax++
		}
		m.nDec++
	case bool:
		if v {
			m.nTrue++
		} else {
			m.nFalse++
		}
	}
	return nil
}

// pull retracts position k, which the state holds, reporting false —
// the state possibly half-changed, so the caller rebuilds — when the
// retraction would not leave exactly the state accumulating the other
// inputs afresh builds:
//
//   - an integer whose removal overflows the int64 total
//   - a numeric NaN or infinity (the total only notes that one arrived)
//   - the last numeric input at the total's scale (the scale would stay)
//   - a float, an interval, or anything else a total reads inexactly
//     or flags for good
//   - a bit string, or a mix of bit strings and integers, under bit_xor
//
// An exact total stays exact either way, so every case that returns
// true is the fresh state, field for field that value() reads: count,
// sumI and sumD summing to the same total at the same scale, boolVal
// from the counts, bits by xor.
func (m *mover) pull(k int) bool {
	af := m.af
	if af.state[k] != inIn {
		return true // FILTER kept it out: nothing was added
	}
	a := &m.acc
	if af.aw.star {
		a.count--
		return true
	}
	v := af.vals[k]
	if v == nil {
		return true // NULLs are skipped (array_agg, which keeps them, never moves)
	}
	switch a.fn {
	case AggCount:
	case AggSum, AggAvg:
		switch x := v.(type) {
		case int64:
			d := a.sumI - x
			if (x > 0 && d > a.sumI) || (x < 0 && d < a.sumI) {
				return false
			}
			a.sumI = d
		case bytdb.Decimal:
			if x.IsNaN() || x.IsInf(0) || a.sumD == nil {
				return false
			}
			s := x.Scale()
			if s == m.maxScale && m.nMax == 1 {
				return false
			}
			if a.sumD.Add(x.Neg()) != nil {
				return false
			}
			if s == m.maxScale {
				m.nMax--
			}
			m.nDec--
		default:
			return false
		}
	case AggBoolAnd, AggBoolOr, AggEvery:
		b, ok := v.(bool)
		if !ok {
			return false
		}
		if b {
			m.nTrue--
		} else {
			m.nFalse--
		}
	case AggBitXor:
		x, ok := v.(int64)
		bits, ok2 := a.bits.(int64)
		if !ok || !ok2 {
			return false
		}
		a.bits = bits ^ x
	default:
		return false
	}
	a.count--
	switch a.fn {
	case AggBoolAnd, AggEvery:
		a.boolVal = m.nFalse == 0
	case AggBoolOr:
		a.boolVal = m.nTrue > 0
	case AggBitXor:
		if a.count == 0 {
			a.bits = nil // over zero inputs bit_xor is NULL, and add restarts from the next value
		}
	}
	return true
}

// minMax assigns min or max over a sliding frame with a monotonic
// deque: positions in frame order whose values strictly increase (min)
// or decrease (max) from the front, so the front is the frame's
// extreme. Adding a value first drops every back entry it beats or
// ties, which leaves the front at the last occurrence of the extreme —
// the one accum.add keeps, since there a later equal value replaces the
// current one (see AggMin in accum.add; it decides which spelling
// survives, 1.0 or 1.00). A position leaving the head leaves the front
// if it is there. Each position enters and leaves once: O(rows).
//
//	frame values  3 1 4 1 5 9 2   (min)
//	deque         ─ ─ ─ 1 ─ ─ 2   front = the second 1, at position 3
//
// Values compareVals cannot order (none should reach a typed min/max)
// send the partition back to recomputing.
func (af *aggFrame) minMax() error {
	isMin := af.aw.tmpl.fn == AggMin
	var q []int // the deque's positions; q[head:] is live
	head, curLo, curHi, valid := 0, 0, 0, false
	for n := range af.idxs {
		lo, hi := af.fr.bounds(n)
		if !valid || lo < curLo || hi < curHi || lo >= curHi {
			q, head, curHi, valid = q[:0], 0, lo, true
		}
		for ; curHi < hi; curHi++ {
			if err := pollCancel(af.ctx, &af.polls); err != nil {
				return err
			}
			if err := af.need(curHi); err != nil {
				return err
			}
			v := af.vals[curHi]
			if af.state[curHi] != inIn || v == nil {
				continue
			}
			for len(q) > head {
				c, ok := compareValsArr(v, af.vals[q[len(q)-1]], af.aw.tmpl.arr)
				if !ok {
					return af.recompute()
				}
				if (isMin && c > 0) || (!isMin && c < 0) {
					break
				}
				q = q[:len(q)-1]
			}
			q = append(q, curHi)
		}
		curLo = lo
		for head < len(q) && q[head] < lo {
			head++
		}
		if head == len(q) {
			af.set(n, nil)
		} else {
			af.set(n, af.vals[q[head]])
		}
		// Reclaim the dead front now and then, so a long partition's
		// deque does not keep every position it ever held.
		if head > 64 && head*2 > len(q) {
			q, head = q[:copy(q, q[head:])], 0
		}
	}
	return nil
}

// volatileFuncs is every function whose value may change between calls
// with the same arguments: pg_proc's provolatile 'v', plus the few that
// bytdb implements without a catalog row of that name.
var volatileFuncs = sync.OnceValue(func() map[string]bool {
	m := map[string]bool{"random": true, "setseed": true, "gen_random_uuid": true,
		"nextval": true, "setval": true, "clock_timestamp": true, "timeofday": true}
	for i := range builtinProcs {
		if builtinProcs[i].volatile == "v" {
			m[builtinProcs[i].name] = true
		}
	}
	return m
})

// exprVolatile reports whether e calls a volatile function anywhere,
// subqueries included.
func exprVolatile(e Expr) bool {
	if e == nil {
		return false
	}
	vf := volatileFuncs()
	return exprCalls(e, func(name string) bool { return vf[name] })
}
