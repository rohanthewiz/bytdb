package sql

import (
	"fmt"
	"math"
	"slices"
	"strings"

	"github.com/rohanthewiz/bytdb"
	"github.com/rohanthewiz/bytdb/decimal"
	"github.com/rohanthewiz/bytdb/interval"
	"github.com/rohanthewiz/serr"
)

// agg.go: aggregate queries. GROUP BY keys are expressions (a plain
// column is the common case); every select item, HAVING condition,
// and sort key is rewritten against them — a subtree that matches a
// key becomes a reference to the group's key value, an aggregate call
// becomes a reference to an accumulator, and any column left over is
// the classic "must appear in the GROUP BY clause" error. After
// grouping, the rewritten expressions evaluate per group through the
// ordinary evaluator, so functions, CASE, arithmetic, and casts all
// work on top of grouped data.

// isAggregate reports whether the query aggregates rows: any
// aggregate in the select list or ORDER BY (including inside an
// expression), a GROUP BY, or a HAVING.
func (s *Select) isAggregate() bool {
	// OuterAggs: calls in its subqueries that belong to it (N-105), as
	// (select sum(t.n)) does in select (select sum(t.n)) from t.
	if s.GroupBy != nil || s.Having != nil || len(s.OuterAggs) > 0 {
		return true
	}
	for _, it := range s.Items {
		if it.Agg != AggNone || findAgg(it.Ex) != AggNone {
			return true
		}
	}
	for _, o := range s.OrderBy {
		if o.Agg != AggNone || findAgg(o.Ex) != AggNone {
			return true
		}
	}
	return false
}

// accum is one aggregate call's running state within one group.
// The argument is a column ordinal, an expression evaluated per input
// row, or neither for COUNT(*). Aggregates ignore NULL inputs
// (COUNT(*) counts rows); over zero inputs COUNT is 0 and the rest
// are NULL, per SQL. A distinct accumulator consumes each distinct
// value once, deduplicated by the order-preserving tuple encoding
// (the same equivalence GROUP BY uses).
type accum struct {
	fn       AggFunc
	ord      int  // argument column ordinal; -1 when argEx or COUNT(*)
	argEx    Expr // expression argument; nil for a column or COUNT(*)
	distinct bool
	seen     map[string]bool // per group; allocated by newGroup
	intSum   bool
	money    bool // the argument is money: an int64 total of cents, "money out of range" on overflow
	arr      bool // the argument is text[]: min and max order element by element (N-139)
	sawFloat bool // a float value actually arrived at runtime
	// hasDec: sumD holds part of the total — a numeric input arrived,
	// or AVG's integer total outgrew int64 and was folded in (N-048).
	hasDec  bool
	sawDec  bool // a numeric value arrived (not just a fold)
	numArg  bool // the argument is statically numeric: the total is exact even if only integers arrive
	sorted  bool // items are in spec.order's order; collect clears it
	boolVal bool // bool_and / bool_or running result once count > 0
	bits    any  // bit_and / bit_or / bit_xor running result once count > 0: an int64 or a bit string (N-067)
	count   int64
	sumI    int64
	sumF    float64      // the float inputs only; see floatTotal
	sumD    *decimal.Sum // exact part of the total beyond sumI; see exactTotal (nil until needed)
	// sumIv is an interval argument's running total (N-053), and sawIv
	// that one arrived: sum(interval) is an interval, avg(interval) that
	// total / count, as Postgres's interval_avg computes it.
	//
	// The infinities (N-069) stay out of sumIv, as Postgres 17's
	// IntervalAggState keeps them in separate counts: ivPosInf and
	// ivNegInf record that one arrived, the finite values keep summing
	// (and overflowing) on their own, and the result is the infinity if
	// any came. Both signs at once is "interval out of range".
	sumIv    bytdb.Interval
	sawIv    bool
	ivPosInf bool
	ivNegInf bool
	min, max any

	// spec holds the call's static parts, shared by pointer: every
	// group starts from a copy of the template accumulators, so the
	// per-group copy stays small no matter how much a call carries.
	// nil for accumulators built outside accumFor (window frames).
	spec  *accumSpec
	items []aggItem // array_agg inputs, and ordered string_agg's, in arrival order (see text)

	// text is string_agg's result so far when the call has no ORDER BY
	// (streams): each value is appended as it arrives, preceded by its
	// own row's delimiter, instead of being held as an item and joined
	// in value() (NP-42). Arrival order is the result order then, so
	// nothing needs holding: the values cost their bytes once, in the
	// builder, rather than an aggItem each plus the items slice's
	// growth, and value() returns the builder's string without copying
	// it, which also makes a window's running string_agg O(rows) where
	// rebuilding from items per frame row was O(rows²).
	//
	// A strings.Builder may not be copied once written. accum values
	// are only ever copied as templates (newGroup's slices.Clone of
	// q.accums, accumFor's range over them), which are never written;
	// every accumulator that adds is used in place.
	text strings.Builder

	// held is the query-wide count this accumulator charges what it
	// holds to (aggQuery.held); nil outside an aggregate query (window
	// frames, scalar subqueries), where the accumulator's own size is
	// charged as before.
	held *aggHeld
}

// aggHeld is a query-wide count of values held by aggregate
// accumulators. Charging each accumulator's own size, as the budget
// used to, never added the groups up: 50,000 groups of 500 string_agg
// items is 25 million values, yet no single accumulator came near the
// row cap, nor reached the 1024 entries between memory polls (NP-19).
type aggHeld struct{ n int }

// charge records one more held value (local is the accumulator's own
// count) and checks the budget against the query-wide total when there
// is one.
func (a *accum) charge(env *exEnv, local int) error {
	if env == nil {
		return nil
	}
	if a.held != nil {
		a.held.n++
		local = a.held.n
	}
	return env.d.budget().check(local)
}

// emptySpec stands in for a nil spec: a call with no extended parts.
var emptySpec accumSpec

// accumSpec is the per-call, per-query part of an accumulator — the
// same for every group (deep-look D-53).
type accumSpec struct {
	// key identifies the call (function, DISTINCT, argument and every
	// extended part) so identical calls anywhere in the query share one
	// accumulator; see accumFor.
	key string
	// filter gates each input row before anything else, COUNT(*)
	// included.
	filter Expr
	// sepEx is string_agg's delimiter, evaluated per row like Postgres:
	// the delimiter that precedes a value is the one from its row.
	sepEx Expr
	// order sorts the collected items before value() combines them; its
	// expressions evaluate per input row, not per group.
	order []aggSortKey
	// elemType is array_agg's static element type: timestamps and dates
	// are int64 at runtime, so only the type knows how to render one.
	elemType bytdb.ColType
}

// aggItem is one value collected by string_agg or array_agg, with the
// row's delimiter and ORDER BY key values.
//
// A call ordered by one key (the common string_agg(x, ',' ORDER BY y))
// keeps it in key, inline; keys is then nil. Only two or more keys get
// a slice. A one-element slice per item was an allocation per input
// row (NP-42).
type aggItem struct {
	v    any
	sep  string
	key  any
	keys []any
}

// sortKey is the item's ORDER BY value i (see aggItem).
func (it *aggItem) sortKey(i int) any {
	if it.keys == nil {
		return it.key
	}
	return it.keys[i]
}

// streams reports whether the accumulator appends each string_agg
// value to text as it arrives rather than holding it as an item: a
// string_agg with no ORDER BY of its own, whose result is the values
// in arrival order (see accum.text).
func (a *accum) streams() bool {
	return a.fn == AggStringAgg && (a.spec == nil || len(a.spec.order) == 0)
}

func (a *accum) add(env *exEnv, vals []any) error {
	if a.spec != nil && a.spec.filter != nil {
		// FILTER (WHERE cond) admits only rows where cond is true; NULL
		// is not true. Checked first so COUNT(*) FILTER (...) counts
		// only the admitted rows.
		t, err := evalTruth(env, a.spec.filter)
		if err != nil {
			return err
		}
		if t != triTrue {
			return nil
		}
	}
	var v any
	switch {
	case a.argEx != nil:
		var err error
		if v, err = evalEx(env, a.argEx); err != nil {
			return err
		}
	case a.ord >= 0:
		v = vals[a.ord]
	default:
		a.count++ // COUNT(*)
		return nil
	}
	// Aggregates skip NULL inputs — except array_agg, whose result keeps
	// them as NULL elements, as in Postgres.
	if v == nil && a.fn != AggArrayAgg {
		return nil
	}
	if a.distinct {
		// The key is built in a stack buffer (NP-42): a lookup reads it
		// in place, and only a new value's insertion copies it.
		var buf [64]byte
		kb, err := appendHashKey1(buf[:0], v)
		if err != nil {
			return serr.Wrap(err, "op", "encode DISTINCT value")
		}
		if a.seen[string(kb)] {
			return nil
		}
		a.seen[string(kb)] = true
		// The DISTINCT set is an in-memory row set like any other, so it
		// is charged against the row cap and polls the memory ceiling;
		// count(DISTINCT x) over a huge column grew it unbounded before
		// (deep-look D-21).
		if err := a.charge(env, len(a.seen)); err != nil {
			return err
		}
	}
	a.count++
	switch a.fn {
	case AggSum, AggAvg:
		switch n := v.(type) {
		case int64:
			// Integers sum exactly in sumI. SUM over an integer argument
			// returns int64, so its running total is overflow-checked like
			// scalar '+' (Postgres widens SUM(bigint) to numeric; bytdb's
			// sum(int) stays bigint, so a sum that leaves int64's range
			// errors instead of silently wrapping). Every other total
			// (AVG, which is numeric over integers, and a SUM that has
			// already met a numeric) folds sumI into the exact sumD
			// instead, and keeps going.
			if (n > 0 && a.sumI > math.MaxInt64-n) || (n < 0 && a.sumI < math.MinInt64-n) {
				if a.fn == AggSum && a.intSum && !a.sawDec {
					if a.money {
						return serr.New("money out of range")
					}
					return errIntRange()
				}
				if err := a.foldInt(); err != nil {
					return err
				}
			}
			a.sumI += n
		case bytdb.Decimal:
			// Added in place (decimal.Sum): one allocation per group
			// rather than one per row.
			if a.sumD == nil {
				a.sumD = new(decimal.Sum)
			}
			if err := a.sumD.Add(n); err != nil {
				return decimalErr(err)
			}
			a.hasDec, a.sawDec = true, true
		case bytdb.Interval:
			switch {
			case n.IsInf(1):
				a.ivPosInf = true
			case n.IsInf(-1):
				a.ivNegInf = true
			default:
				t, err := a.sumIv.Add(n)
				if err != nil {
					return err // interval out of range
				}
				a.sumIv = t
			}
			// Postgres raises this in the final function; here it is
			// raised as the second sign arrives, which is the same
			// outcome, since every accumulator's value is taken (a
			// window's running frame only grows, so the frame that
			// first holds both signs is one whose value is needed).
			if a.ivPosInf && a.ivNegInf {
				return interval.ErrOutOfRange
			}
			a.sawIv = true
		case float64:
			// intSum is a STATIC property (the argument's declared type is
			// int), but an expression argument can yield a float at runtime
			// — e.g. SUM(CASE WHEN c THEN 1 ELSE 1.5 END), whose type is
			// taken from the first branch. Record that a float arrived so
			// value() returns the float total (which sums both kinds) rather
			// than the int-only sumI, which would silently drop this row.
			a.sawFloat = true
			a.sumF += n
		default:
			return serr.New(a.fn.name()+" requires a numeric argument",
				"got", fmt.Sprintf("%T", v))
		}
	// A later value equal to the current one replaces it, as Postgres's
	// min and max transition functions do (numeric_smaller and the like
	// return the new argument unless the old is strictly smaller). That
	// decides which spelling comes back when equal values differ in it:
	// 1.0 and 1.00, '1 mon' and '30 days'.
	case AggMin:
		if c, ok := compareValsArr(v, a.min, a.arr); a.min == nil || (ok && c <= 0) {
			a.min = v
		}
	case AggMax:
		if c, ok := compareValsArr(v, a.max, a.arr); a.max == nil || (ok && c >= 0) {
			a.max = v
		}
	case AggBoolAnd, AggBoolOr, AggEvery:
		b, ok := v.(bool)
		if !ok {
			return serr.New(a.fn.name()+" requires a boolean argument", "got", fmt.Sprintf("%T", v))
		}
		switch {
		case a.count == 1:
			a.boolVal = b
		case a.fn == AggBoolAnd || a.fn == AggEvery:
			a.boolVal = a.boolVal && b
		default:
			a.boolVal = a.boolVal || b
		}
	case AggBitAnd, AggBitOr, AggBitXor:
		// The first value starts the fold; each later one combines with
		// the running value through the scalar operator, so the rules
		// are the operators' own: integer bits, or bit strings of equal
		// length ("cannot AND bit strings of different sizes", 22026),
		// as Postgres's bit_and(bit) uses bitand.
		switch v.(type) {
		case int64, string:
		default:
			return serr.New(a.fn.name()+" requires an integer or bit string argument", "got", fmt.Sprintf("%T", v))
		}
		if a.count == 1 {
			a.bits = v
			return nil
		}
		op := a.fn.bitOp()
		if x, ok := v.(int64); ok {
			y, ok := a.bits.(int64)
			if !ok {
				return serr.New(a.fn.name() + " got integers and bit strings mixed")
			}
			switch op {
			case "&":
				a.bits = x & y
			case "|":
				a.bits = x | y
			default:
				a.bits = x ^ y
			}
			return nil
		}
		r, err := bitEval(op, a.bits, v)
		if err != nil {
			return err
		}
		a.bits = r
	case AggStringAgg, AggArrayAgg:
		return a.collect(env, v)
	}
	return nil
}

// foldInt moves the integer running total into the exact one, making
// room in sumI (whose next addition would overflow).
func (a *accum) foldInt() error {
	if a.sumD == nil {
		a.sumD = new(decimal.Sum)
	}
	if err := a.sumD.AddInt64(a.sumI); err != nil {
		return decimalErr(err)
	}
	a.sumI, a.hasDec = 0, true
	return nil
}

// exactTotal is the sum of every integer and numeric input.
func (a *accum) exactTotal() bytdb.Decimal {
	t := decimal.FromInt64(a.sumI)
	if a.sumD != nil {
		t, _ = a.sumD.Value().Add(t) // a numeric ± one int64 cannot overflow numeric
	}
	return t
}

// floatTotal is the whole total as a float: the float inputs, plus the
// exact part converted once (not per row).
func (a *accum) floatTotal() float64 {
	t := a.sumF + float64(a.sumI)
	if a.hasDec && a.sumD != nil {
		t += a.sumD.Value().Float64()
	}
	return t
}

// collect keeps one string_agg / array_agg input: its value, its row's
// delimiter and its ORDER BY keys. Ordering needs every input before
// the first output, so these two aggregates hold their inputs, and the
// held items are charged against the row budget like a DISTINCT set.
func (a *accum) collect(env *exEnv, v any) error {
	it := aggItem{v: v}
	spec := a.spec
	if spec == nil {
		spec = &emptySpec
	}
	if a.fn == AggStringAgg {
		if c, ok := v.(bytdb.CIText); ok {
			v, it.v = string(c), string(c) // citext aggregates as text (N-053)
		}
		if _, ok := v.(string); !ok {
			return serr.New("string_agg requires a text argument", "got", fmt.Sprintf("%T", v))
		}
		sep, err := evalEx(env, spec.sepEx)
		if err != nil {
			return err
		}
		switch x := sep.(type) {
		case nil: // a NULL delimiter joins with nothing, as in Postgres
		case string:
			it.sep = x
		case bytdb.CIText:
			// aggArgCheck admits a citext delimiter (citext casts to
			// text implicitly in Postgres); it was refused here (NP-25).
			it.sep = string(x)
		default:
			return serr.New("string_agg requires a text delimiter", "got", fmt.Sprintf("%T", sep))
		}
		if a.streams() {
			// Appended now, in arrival order (see accum.text). The
			// delimiter is still evaluated for every row, the first
			// included, exactly as when items were held: an error or a
			// volatile call in it behaves the same either way. a.count
			// already counts this value, so 1 means it is the first.
			if a.count > 1 {
				a.text.WriteString(it.sep)
			}
			a.text.WriteString(it.v.(string))
			// Charged per value like an item: the budget's count is of
			// values held, and the builder holds every one of them.
			return a.charge(env, int(a.count))
		}
	}
	switch n := len(spec.order); {
	case n == 1:
		var err error
		if it.key, err = evalEx(env, spec.order[0].ex); err != nil {
			return err
		}
	case n > 1:
		it.keys = make([]any, n)
		for i, o := range spec.order {
			var err error
			if it.keys[i], err = evalEx(env, o.ex); err != nil {
				return err
			}
		}
	}
	a.items = append(a.items, it)
	a.sorted = false
	if err := a.charge(env, len(a.items)); err != nil {
		return err
	}
	return nil
}

// sortItems puts the collected items in the call's ORDER BY order,
// stably, so ties keep arrival order (the scan's order — Postgres
// leaves ties unspecified, and this choice is the deterministic one).
func (a *accum) sortItems() {
	if a.sorted || a.spec == nil || len(a.spec.order) == 0 {
		return
	}
	order := a.spec.order
	slices.SortStableFunc(a.items, func(x, y aggItem) int {
		for i, o := range order {
			if c := keyCmpArr(x.sortKey(i), y.sortKey(i), o.desc, o.nulls, o.arr); c != 0 {
				return c
			}
		}
		return 0
	})
	a.sorted = true
}

// elemText renders one array_agg element the way the element type's
// output function does inside an array: booleans as t/f (array_out's
// spelling, not ::text's true/false), temporal and uuid values by
// their static type, the rest as their text form.
func (a *accum) elemText(v any) any {
	switch x := v.(type) {
	case nil:
		return nil
	case bool:
		if x {
			return "t"
		}
		return "f"
	}
	if a.spec == nil {
		return valText(v)
	}
	return typedText(v, a.spec.elemType)
}

// ivInfinity is the infinite result of sum(interval) or avg(interval)
// when an infinity was among the inputs (ok), which add guarantees is of
// one sign only.
func (a *accum) ivInfinity() (bytdb.Interval, bool) {
	switch {
	case a.ivPosInf:
		return interval.Infinity, true
	case a.ivNegInf:
		return interval.NegInfinity, true
	}
	return bytdb.Interval{}, false
}

func (a *accum) value() any {
	switch a.fn {
	case AggCount:
		return a.count
	case AggSum:
		if a.count == 0 {
			return nil
		}
		// The result's kind follows the widest input that arrived
		// (integer < numeric < float), not just the static type: an
		// expression argument such as CASE ... THEN 1 ELSE 1.5 END can
		// yield a wider kind than its first branch suggests, and the
		// narrower total would silently drop those rows.
		switch {
		case a.sawIv:
			if inf, ok := a.ivInfinity(); ok {
				return inf
			}
			return a.sumIv
		case a.sawFloat:
			return a.floatTotal()
		case a.hasDec || a.numArg:
			return a.exactTotal()
		case a.intSum:
			return a.sumI
		}
		return a.floatTotal() // integers under an argument typed float
	case AggAvg:
		if a.count == 0 {
			return nil
		}
		if a.sawIv {
			// An infinity among the inputs is the average (interval_avg);
			// otherwise every input was finite and count is their number.
			if inf, ok := a.ivInfinity(); ok {
				return inf
			}
			avg, err := a.sumIv.Div(float64(a.count))
			if err != nil {
				return nil // count > 0: Div cannot fail by zero, and a quotient never outgrows its dividend
			}
			return avg
		}
		// numeric over integers and numerics (Postgres: avg(bigint) and
		// avg(numeric) are numeric), with numeric division's scale;
		// float when a float arrived or the argument is not exact.
		if a.sawFloat || (!a.intSum && !a.hasDec && !a.numArg) {
			return a.floatTotal() / float64(a.count)
		}
		avg, err := a.exactTotal().Div(decimal.FromInt64(a.count))
		if err != nil {
			return nil // count > 0, so only an overflow; unreachable in practice
		}
		return avg
	case AggMin:
		return a.min
	case AggMax:
		return a.max
	case AggBoolAnd, AggBoolOr, AggEvery:
		if a.count == 0 {
			return nil
		}
		return a.boolVal
	case AggBitAnd, AggBitOr, AggBitXor:
		return a.bits // nil over zero non-NULL inputs
	case AggStringAgg:
		// Over zero non-NULL inputs the result is NULL, not ''. Each
		// value after the first is preceded by its own row's delimiter.
		if a.streams() {
			// Built as the values arrived (see accum.text). count, not
			// the text's length, tells zero inputs from one '' input.
			if a.count == 0 {
				return nil
			}
			return a.text.String()
		}
		if len(a.items) == 0 {
			return nil
		}
		a.sortItems()
		var b strings.Builder
		for i, it := range a.items {
			if i > 0 {
				b.WriteString(it.sep)
			}
			b.WriteString(it.v.(string))
		}
		return b.String()
	case AggArrayAgg:
		// text[] is the one array type, so every element is rendered to
		// text: array_agg(int_col) reads {1,2,3} like Postgres's int[],
		// typed text[] here.
		if len(a.items) == 0 {
			return nil
		}
		a.sortItems()
		elems := make([]any, len(a.items))
		for i, it := range a.items {
			elems[i] = a.elemText(it.v)
		}
		return bytdb.FormatTextArray(elems)
	}
	return nil
}

// aggKey is one resolved GROUP BY key.
type aggKey struct {
	ex  Expr
	ord int // combined-row ordinal when ex is a plain column; else -1
	typ bytdb.ColType
	txt string // canonical text, for matching item subtrees
}

type aggSortKey struct {
	ex    Expr // rewritten: evaluates per group
	desc  bool
	nulls NullsOrder
	arr   bool // the key is text[]: ordered element by element (N-139)
}

// aggQuery is a resolved aggregate SELECT: the group keys, the
// accumulator templates (one per distinct aggregate call anywhere in
// the query), and the rewritten output, HAVING, and sort expressions.
type aggQuery struct {
	// held counts, across every group and call of this query, the
	// values its accumulators hold in memory (DISTINCT sets and
	// string_agg/array_agg items); see accum.charge.
	held aggHeld
	sc   *scope
	keys []aggKey
	// grouping is how many of keys the query wrote (GROUP BY as
	// written): they define the groups. Keys past it are dependent
	// keys: columns the query did not group by but that depend on a
	// grouped primary key (N-106, addDependentKeys). A dependent key
	// reads like any other, but takes no part in the group's identity:
	// its value is copied from the group's first row, and EXPLAIN does
	// not list it. They come last so that the written keys keep their
	// positions in exGroupRef and in the row-mode group row.
	grouping int
	accums   []accum

	outs   []Expr
	having Expr // nil: all groups
	sorts  []aggSortKey

	// upCalls are s.OuterAggs, the calls this query owns in its
	// subqueries (N-105), and upAccs the accumulator each one feeds, by
	// slot. An exUpAgg finds its owner by its call (upAggVal).
	upCalls []*ExAgg
	upAccs  []int

	// rowMode makes rewrite emit positional exOrd reads instead of
	// exGroupRef/exAccRef. The window-over-groups path sets it: groups
	// materialize as synthetic rows (key values then accumulator
	// results), so every group-phase expression — window arguments
	// included — evaluates through env.row like any other row, which
	// is the shape the window machinery expects.
	rowMode bool
}

// exprKey renders an expression canonically for GROUP BY matching:
// columns by resolved ordinal (so city and users.city match),
// literals tagged by type. Aggregates and subqueries render uniquely
// by pointer, so they never match a key.
func exprKey(sc *scope, e Expr) (string, error) {
	var b strings.Builder
	if err := writeExprKey(&b, sc, e); err != nil {
		return "", err
	}
	return b.String(), nil
}

func writeExprKey(b *strings.Builder, sc *scope, e Expr) error {
	list := func(op string, subs ...Expr) error {
		b.WriteString(op)
		b.WriteString("(")
		for _, sub := range subs {
			if err := writeExprKey(b, sc, sub); err != nil {
				return err
			}
			b.WriteByte(',')
		}
		b.WriteByte(')')
		return nil
	}
	switch n := e.(type) {
	case nil:
		b.WriteByte('~')
	case *ExLit:
		fmt.Fprintf(b, "l(%T:%v)", n.Val, n.Val)
	case *ExCol:
		ord, err := sc.resolve(n.Col)
		if err != nil {
			// An enclosing query's column, read by a correlated
			// subquery's aggregate argument (sum(t2.y * t.k)): one value
			// per run of this query, keyed by where it resolves so two
			// spellings of it match, as local columns do.
			if lvl, oord, ok := sc.resolveOuter(n.Col); ok {
				fmt.Fprintf(b, "o%d.%d", lvl, oord)
				return nil
			}
			return err
		}
		fmt.Fprintf(b, "c%d", ord)
	case *ExAgg, *ExSub:
		fmt.Fprintf(b, "!%p", e)
	case *ExAnd:
		return list("and", n.Exprs...)
	case *ExOr:
		return list("or", n.Exprs...)
	case *ExNot:
		return list("not", n.E)
	case *ExCmp:
		return list(fmt.Sprintf("cmp%d", n.Op), n.L, n.R)
	case *ExAny:
		return list(fmt.Sprintf("any%d/%v", n.Op, n.All), n.L, n.R)
	case *ExIsNull:
		return list(fmt.Sprintf("isnull%v", n.Not), n.E)
	case *ExBetween:
		// The conversions follow from the operands' types, so the
		// operands and flags identify the expression.
		return list(fmt.Sprintf("between%v/%v", n.Not, n.Sym), n.E, n.Lo, n.Hi)
	case *ExDistinct:
		return list(fmt.Sprintf("distinct%v", n.Not), n.L, n.R)
	case *ExIn:
		return list(fmt.Sprintf("in%v", n.Not), append([]Expr{n.E}, n.List...)...)
	case *ExCase:
		subs := []Expr{n.Operand}
		for _, w := range n.Whens {
			subs = append(subs, w.When, w.Then)
		}
		return list("case", append(subs, n.Else)...)
	case *ExFunc:
		return list("fn:"+n.Name, n.Args...)
	case *ExCast:
		return list("cast:"+n.Type, n.E)
	case *ExIndex:
		return list("idx", n.E, n.Idx)
	case *ExArray:
		return list("array", n.Elems...)
	case *ExArith:
		return list("op"+n.Op, n.L, n.R)
	default:
		fmt.Fprintf(b, "!%p", e)
	}
	return nil
}

// aggItemExpr renders a select item as an expression, aggregate
// shapes included.
func aggItemExpr(it SelectItem) (Expr, error) {
	if it.Agg != AggNone {
		return &ExAgg{Fn: it.Agg, Col: it.Col, Star: it.Star}, nil
	}
	if it.Star {
		return nil, serr.New("t.* is not allowed in an aggregate query", "table", it.Col.Table)
	}
	return itemToExpr(it), nil
}

// expandAggStars returns s with every star in its select list — SELECT
// * and t.* — expanded into one plain column item per column, in the
// order a non-aggregate SELECT projects them (each FROM table's columns
// in declared order), or s itself when it has none (N-107). count(*)
// is an aggregate, not a star item, and stays.
//
// Postgres expands a star before it checks grouping, so each expanded
// column must be grouped like any named one: select * from users group
// by id works through the primary key (N-106), select * from users group
// by name is 42803 for users.id. GROUP BY and ORDER BY positions count
// the expanded columns (select * ... group by 1 groups by the first).
// Every aggregate entry point (execSelectAgg, execSelectAggWindow,
// describe, EXPLAIN) expands before resolveAgg and resultCols, which
// read s.Items; resolveAgg still refuses a star that reaches it.
//
// Each column is named table-qualified, so it resolves to its own
// table's ordinal whatever else is in FROM; a derived table that
// repeats a column name makes that name ambiguous, as it does when the
// query names it.
func expandAggStars(sc *scope, s *Select) (*Select, error) {
	isStar := func(it SelectItem) bool { return it.Star && it.Agg == AggNone }
	if !s.Star && !slices.ContainsFunc(s.Items, isStar) {
		return s, nil
	}
	cols := func(st scopeTable, out []SelectItem) []SelectItem {
		for _, c := range st.desc.Columns {
			out = append(out, SelectItem{Col: ColRef{Table: st.name, Name: c.Name}})
		}
		return out
	}
	c := *s
	c.Star = false
	c.Items = nil
	if s.Star {
		if len(sc.tables) == 0 {
			return nil, serr.New("SELECT * requires a FROM clause")
		}
		for _, st := range sc.tables {
			c.Items = cols(st, c.Items)
		}
		return &c, nil
	}
	for _, it := range s.Items {
		if !isStar(it) {
			c.Items = append(c.Items, it)
			continue
		}
		sts, err := sc.starTables(it) // t.*, or a bare * (N-108)
		if err != nil {
			return nil, err
		}
		for _, st := range sts {
			c.Items = cols(st, c.Items)
		}
	}
	return &c, nil
}

// resolveAgg validates the aggregate query against the FROM scope and
// rewrites its expressions into group-key and accumulator references
// (positional row reads instead when rowMode is set — see aggQuery).
func resolveAgg(sc *scope, s *Select, rowMode bool) (*aggQuery, error) {
	if s.Star {
		return nil, serr.New("SELECT * is not allowed in an aggregate query")
	}
	q := &aggQuery{sc: sc, rowMode: rowMode}
	var err error
	for _, g := range s.GroupBy {
		var ex Expr
		switch {
		case g.Pos > 0: // GROUP BY n: a select-list position
			if g.Pos > int64(len(s.Items)) {
				return nil, serr.New("GROUP BY position is not in the select list",
					"position", fmt.Sprint(g.Pos))
			}
			var err error
			if ex, err = aggItemExpr(s.Items[g.Pos-1]); err != nil {
				return nil, err
			}
		case g.Ex != nil:
			ex = g.Ex
		default:
			ex = &ExCol{Col: g.Col}
			// GROUP BY may name an output column, as in Postgres —
			// where, unlike ORDER BY, an input column of the same name
			// wins (deep-look D-52). The output's name is its alias or
			// the name it was given (group by upper for an unaliased
			// upper(city), N-085); two different outputs of that name
			// are Postgres's `GROUP BY "upper" is ambiguous`.
			if g.Col.Table == "" {
				if _, err := sc.resolve(g.Col); err != nil {
					i, aerr := outputByName("GROUP BY", aggOutputNames(s), g.Col.Name, func(a, b int) bool {
						return sameAggItem(sc, s.Items[a], s.Items[b])
					})
					if aerr != nil {
						return nil, aerr
					}
					if i >= 0 {
						if ex, err = aggItemExpr(s.Items[i]); err != nil {
							return nil, err
						}
					}
				}
			}
		}
		if findAgg(ex) != AggNone {
			return nil, serr.New("aggregate functions are not allowed in GROUP BY")
		}
		txt, err := exprKey(sc, ex)
		if err != nil {
			return nil, err
		}
		if slices.ContainsFunc(q.keys, func(k aggKey) bool { return k.txt == txt }) {
			return nil, serr.New("duplicate GROUP BY expression")
		}
		ord := -1
		if c, ok := ex.(*ExCol); ok {
			ord, _ = sc.resolve(c.Col) // exprKey above already resolved it
		}
		q.keys = append(q.keys, aggKey{ex: ex, ord: ord, typ: exprType(sc, ex), txt: txt})
	}
	q.grouping = len(q.keys)
	// Before anything rewrites: rewrite matches columns against
	// q.keys, and the accumulator offsets in row mode start after the
	// last key, dependent ones included.
	q.addDependentKeys()

	// The calls this query owns inside its subqueries (N-105) feed
	// accumulators like its own calls do, and share one with an equal
	// call of its own (sum(n), (select sum(t.n)) from t is one sum).
	// The subqueries read them through exUpAgg, so nothing is rewritten.
	if len(s.OuterAggs) > 0 {
		q.upCalls = s.OuterAggs
		q.upAccs = make([]int, len(s.OuterAggs))
		for i, call := range s.OuterAggs {
			if q.upAccs[i], err = q.accumFor(call); err != nil {
				return nil, err
			}
		}
	}

	for _, it := range s.Items {
		ex, err := aggItemExpr(it)
		if err != nil {
			return nil, err
		}
		r, err := q.rewrite(ex)
		if err != nil {
			return nil, err
		}
		q.outs = append(q.outs, r)
	}

	hex, err := havingToExpr(s.Having)
	if err != nil {
		return nil, err
	}
	if q.having, err = q.rewrite(hex); err != nil {
		return nil, err
	}

	for _, o := range s.OrderBy {
		if o.IsLit { // ORDER BY n: a select-list position
			n, ok := o.Lit.(int64)
			if !ok {
				return nil, serr.New("non-integer constant in ORDER BY")
			}
			if n < 1 || int(n) > len(q.outs) {
				return nil, serr.New("ORDER BY position is not in the select list",
					"position", fmt.Sprint(n))
			}
			q.sorts = append(q.sorts, aggSortKey{ex: q.outs[n-1], desc: o.Desc, nulls: o.Nulls,
				arr: aggItemIsArray(sc, s.Items[n-1])})
			continue
		}
		// A bare name matching an output column's name — its alias or
		// the name it was given (count for count(*), N-085) — sorts by
		// that output, ahead of a FROM column of the same name.
		if o.Ex == nil && o.Agg == AggNone && !o.Star && o.Col.Table == "" {
			i, err := outputByName("ORDER BY", aggOutputNames(s), o.Col.Name, func(a, b int) bool {
				return sameAggItem(sc, s.Items[a], s.Items[b])
			})
			if err != nil {
				return nil, err
			}
			if i >= 0 {
				q.sorts = append(q.sorts, aggSortKey{ex: q.outs[i], desc: o.Desc, nulls: o.Nulls,
					arr: aggItemIsArray(sc, s.Items[i])})
				continue
			}
		}
		ex, err := aggItemExpr(o.SelectItem)
		if err != nil {
			return nil, err
		}
		r, err := q.rewrite(ex)
		if err != nil {
			return nil, err
		}
		q.sorts = append(q.sorts, aggSortKey{ex: r, desc: o.Desc, nulls: o.Nulls,
			arr: exprType(sc, ex) == bytdb.TTextArray})
	}
	return q, nil
}

// aggItemIsArray reports whether a grouped query's select item is
// text[], typed before the aggregate rewrite (exprType reads an
// aggregate call as its result type), so an ORDER BY naming it orders
// element by element (N-139). An item that does not convert (a star)
// is not.
func aggItemIsArray(sc *scope, it SelectItem) bool {
	ex, err := aggItemExpr(it)
	return err == nil && exprType(sc, ex) == bytdb.TTextArray
}

// addDependentKeys adds, as dependent keys (see aggQuery.grouping), every column
// of a FROM table whose whole primary key is among the plain-column
// GROUP BY keys (N-106). Postgres allows those columns anywhere a
// grouped column is allowed, because they are functionally dependent
// on the key: every row of the group comes from one row of that table,
// so they have one value per group. The usual shape is
//
//	select u.id, u.name, count(o.id) from users u join orders o on o.uid = u.id group by u.id
//
// Postgres's rule (check_functional_grouping), probed on postgres:17,
// and followed exactly:
//
//   - Only a stored table's PRIMARY KEY counts. A UNIQUE constraint does
//     not (its columns may be NULL), and a view, CTE, derived table, or
//     function in FROM has no key to depend on. Here a stored table is
//     a scope table without materialized rows or a function scan; a
//     vtab's descriptor has no PKCols either.
//   - Each key column must be a GROUP BY key by itself. GROUP BY id+0
//     groups by a value, not by the column, and makes nothing readable.
//   - A key reached through a join counts only for its own table: in
//     u join o on o.uid = u.id, GROUP BY o.uid does not make u's columns
//     readable, even though o.uid = u.id on every row. A USING column
//     resolves to the left table's ordinal (scope.merged), the column
//     Postgres's join-alias flattening reaches too.
//   - The side of an outer join does not matter. A NULL-extended row
//     has a NULL key, and every column of that table is NULL in the
//     same group, so the copied value is still the group's only value.
//
// The added keys never join the group's hash key (aggScanGroups hashes
// only q.keys[:q.grouping]): two rows with equal primary keys are the
// same table row, so the extra values could not split a group, and
// hashing them would only cost time. Their values are copied from the
// group's first row.
func (q *aggQuery) addDependentKeys() {
	if q.grouping == 0 {
		return // no GROUP BY: one group, nothing grouped
	}
	grouped := make([]bool, q.sc.width)
	for _, k := range q.keys {
		if k.ord >= 0 {
			grouped[k.ord] = true
		}
	}
	for _, st := range q.sc.tables {
		if st.rows != nil || st.fn != nil || len(st.desc.PKCols) == 0 {
			continue // not a stored table with a primary key
		}
		if !slices.ContainsFunc(st.desc.PKCols, func(pk int) bool { return !grouped[st.off+pk] }) {
			for i, c := range st.desc.Columns {
				ord := st.off + i
				if grouped[ord] {
					continue // already a key: GROUP BY id, name
				}
				ex := &ExCol{Col: ColRef{Table: st.name, Name: c.Name}}
				// exprKey renders the resolved ordinal, so the key
				// matches the column however a query spells it (name,
				// table.name, or a USING merge). A stored table's
				// column names are unique, so the qualified name always
				// resolves; the guard only keeps a failure harmless.
				txt, err := exprKey(q.sc, ex)
				if err != nil {
					continue
				}
				grouped[ord] = true
				q.keys = append(q.keys, aggKey{ex: ex, ord: ord, typ: c.Type, txt: txt})
			}
		}
	}
}

// rewrite maps an expression onto the group phase: a subtree matching
// a GROUP BY key becomes a key-value reference, an aggregate call an
// accumulator reference, and any other column reference is an error.
// Literals and subqueries pass through; composites rebuild around
// their rewritten children.
func (q *aggQuery) rewrite(e Expr) (Expr, error) {
	if e == nil {
		return nil, nil
	}
	// Unresolvable columns fall through to the per-node handling,
	// which reports the right error.
	if txt, err := exprKey(q.sc, e); err == nil {
		for i, k := range q.keys {
			if k.txt == txt {
				if q.rowMode {
					return &exOrd{ord: i, typ: k.typ}, nil
				}
				return &exGroupRef{idx: i, typ: k.typ}, nil
			}
		}
	}
	sub := func(subs ...*Expr) error {
		for _, s := range subs {
			r, err := q.rewrite(*s)
			if err != nil {
				return err
			}
			*s = r
		}
		return nil
	}
	switch n := e.(type) {
	case *ExLit, *ExSub:
		// A subquery evaluates per group with only the enclosing
		// scopes' columns; references to this query's ungrouped
		// columns fail at evaluation.
		return e, nil
	case *ExCol:
		ord, err := q.sc.resolve(n.Col)
		if err != nil {
			if q.sc.correlated {
				// An outer reference: one value per evaluation of the
				// subquery, so a constant within every group (as in
				// Postgres). Evaluation resolves it through the outer row.
				return e, nil
			}
			return nil, err
		}
		// Named as Postgres names it, table-qualified ("users.age")
		// however the query spelled it — the same form as the
		// subquery variant in groupColVal.
		return nil, serr.New(`column "` + q.sc.qualName(ord) +
			`" must appear in the GROUP BY clause or be used in an aggregate function`)
	case *ExAgg:
		i, err := q.accumFor(n)
		if err != nil {
			return nil, err
		}
		if q.rowMode {
			// Accumulator results sit after the group keys in the
			// synthetic row; len(q.keys) is final by the time items
			// rewrite, so the offset is stable.
			return &exOrd{ord: len(q.keys) + i, typ: q.accumType(n, i)}, nil
		}
		return &exAccRef{idx: i, typ: q.accumType(n, i)}, nil
	case *ExAnd:
		c := &ExAnd{Exprs: slices.Clone(n.Exprs)}
		for i := range c.Exprs {
			if err := sub(&c.Exprs[i]); err != nil {
				return nil, err
			}
		}
		return c, nil
	case *ExOr:
		c := &ExOr{Exprs: slices.Clone(n.Exprs)}
		for i := range c.Exprs {
			if err := sub(&c.Exprs[i]); err != nil {
				return nil, err
			}
		}
		return c, nil
	case *ExNot:
		c := *n
		return &c, sub(&c.E)
	case *ExCmp:
		c := *n
		return &c, sub(&c.L, &c.R)
	case *ExAny:
		c := *n
		return &c, sub(&c.L, &c.R)
	case *ExIsNull:
		c := *n
		return &c, sub(&c.E)
	case *ExBetween:
		c := *n
		return &c, sub(&c.E, &c.Lo, &c.Hi)
	case *ExDistinct:
		c := *n
		return &c, sub(&c.L, &c.R)
	case *ExIn:
		c := *n
		c.List = slices.Clone(n.List)
		if err := sub(&c.E); err != nil {
			return nil, err
		}
		for i := range c.List {
			if err := sub(&c.List[i]); err != nil {
				return nil, err
			}
		}
		return &c, nil
	case *ExCase:
		c := *n
		c.Whens = slices.Clone(n.Whens)
		if err := sub(&c.Operand, &c.Else); err != nil {
			return nil, err
		}
		for i := range c.Whens {
			if err := sub(&c.Whens[i].When, &c.Whens[i].Then); err != nil {
				return nil, err
			}
		}
		return &c, nil
	case *ExFunc:
		c := *n
		c.Args = slices.Clone(n.Args)
		for i := range c.Args {
			if err := sub(&c.Args[i]); err != nil {
				return nil, err
			}
		}
		return &c, nil
	case *ExCast:
		c := *n
		return &c, sub(&c.E)
	case *ExIndex:
		c := *n
		return &c, sub(&c.E, &c.Idx)
	case *ExArray:
		c := *n
		c.Elems = slices.Clone(n.Elems)
		for i := range c.Elems {
			if err := sub(&c.Elems[i]); err != nil {
				return nil, err
			}
		}
		return &c, nil
	case *ExArith:
		c := *n
		return &c, sub(&c.L, &c.R)
	}
	return e, nil
}

// outerOnlyAggErr is the refusal of an aggregate that belongs to an
// enclosing query (see outerOnly); pgwire sends it as 0A000.
func outerOnlyAggErr() error {
	return serr.New("an aggregate whose arguments are all outer-query columns is not supported")
}

// outerOnly reports whether an aggregate call reads columns, all of
// them an enclosing query's: Postgres's rule for which query level an
// aggregate belongs to (check_agg_arguments) is the innermost level
// among the columns its arguments, ORDER BY and FILTER read, and the
// call's own level when it reads none (count(*), sum(1)).
//
//	(select sum(t2.y * t.k) from t2)   t2.y is local: this query's aggregate,
//	                                   t.k a constant per run (works)
//	(select sum(t.n) from t2)          only t.n: the enclosing query's
//
// A subquery's own columns resolve in its scope, so the walk stops at
// one.
func (q *aggQuery) outerOnly(n *ExAgg) bool {
	local, outer := false, false
	col := func(c ColRef) {
		if _, err := q.sc.resolve(c); err == nil {
			local = true
		} else if _, _, ok := q.sc.resolveOuter(c); ok {
			outer = true
		}
	}
	if n.Arg == nil && !n.Star {
		col(n.Col)
	}
	walkExpr(n, func(sub Expr) bool {
		switch c := sub.(type) {
		case *ExSub:
			return false
		case *ExCol:
			col(c.Col)
		}
		return true
	})
	return outer && !local
}

// accumFor finds or creates the accumulator for one aggregate call;
// identical calls share one. SUM and AVG over a column require a
// numeric column; expression arguments are checked at evaluation.
func (q *aggQuery) accumFor(n *ExAgg) (int, error) {
	// LevelsUp is the typing pass's verdict, outerOnly the same rule
	// checked against this scope for a tree the pass did not type. A
	// call the pass moved to its owner (OuterAggs) arrives with
	// LevelsUp 0; one that reaches here with more stayed where the move
	// does not reach (outer_agg.go). outerOnly does not look inside the
	// subqueries of the call's parts, which the pass counted for a
	// deepLevel call: sum(t.n + (select t2.y)) in a subquery from t2
	// is that subquery's (N-164).
	if n.LevelsUp > 0 || (!n.deepLevel && q.outerOnly(n)) {
		// Postgres gives such a call to the enclosing query, which
		// computes it per group (N-105); bytdb has no way to hand it
		// there, and folding it here would aggregate a constant over
		// this query's rows: a wrong answer, so refuse it instead.
		return 0, outerOnlyAggErr()
	}
	a := accum{fn: n.Fn, ord: -1, distinct: n.Distinct, spec: &accumSpec{}, held: &q.held}
	key := "*"
	var argType bytdb.ColType
	switch {
	case n.Arg != nil:
		if findAgg(n.Arg) != AggNone {
			return 0, serr.New("aggregate function calls cannot be nested")
		}
		// An aggregate's input rows predate window assignment, so a
		// window result cannot feed one — Postgres' rule and wording.
		if hasWindowExpr(n.Arg) {
			return 0, serr.New("aggregate function calls cannot contain window function calls")
		}
		txt, err := exprKey(q.sc, n.Arg)
		if err != nil {
			return 0, err
		}
		argType = exprType(q.sc, n.Arg)
		// sum over a known bigint totals as numeric (N-094): the
		// accumulator then folds into its exact total on overflow.
		tot := sumArgType(n.Fn, argType, int8Expr(q.sc.colLookup(), n.Arg))
		a.argEx, a.intSum, a.numArg = n.Arg, intSumType(tot), tot == bytdb.TNumeric
		a.money = argType == bytdb.TMoney
		a.arr = argType == bytdb.TTextArray
		key = "e:" + txt
	case !n.Star:
		ord, err := q.sc.resolve(n.Col)
		if err != nil {
			return 0, err
		}
		t := q.sc.column(ord).Type
		if err := aggArgCheck(n.Fn, t, ""); err != nil {
			return 0, err // avg(money), as Postgres words it
		}
		if (n.Fn == AggSum || n.Fn == AggAvg) && !numericType(t) && t != bytdb.TInterval && t != bytdb.TMoney {
			return 0, serr.New(n.Fn.name()+" requires a numeric column",
				"column", n.Col.String(), "type", string(t))
		}
		tot := sumArgType(n.Fn, t, int8Col(q.sc.column(ord), q.sc.storedOrd(ord))) // N-094
		a.ord, a.intSum, a.numArg = ord, intSumType(tot), tot == bytdb.TNumeric
		a.money = t == bytdb.TMoney
		a.arr = t == bytdb.TTextArray
		argType = t
		key = fmt.Sprintf("c%d", ord)
	}
	argKey := key
	key = fmt.Sprintf("%d|%v|%s", n.Fn, n.Distinct, key)
	ext, err := q.extendAccum(a.spec, n, argType, argKey)
	if err != nil {
		return 0, err
	}
	a.spec.key = key + ext
	// The key is built once per accumulator, so matching a call against
	// the existing ones is a string compare per accumulator.
	for i, ex := range q.accums {
		if ex.spec.key == a.spec.key {
			return i, nil
		}
	}
	q.accums = append(q.accums, a)
	return len(q.accums) - 1, nil
}

// extendAccum fills the deep-look D-53 parts of a call — FILTER,
// string_agg's delimiter, ORDER BY inside the call — into a, checks
// them, and returns their contribution to the call's identity key:
// count(*) and count(*) FILTER (WHERE x) are different accumulators.
// argKey is the argument's key ("*", "cN" for a column, "e:<expr>"),
// used to hold DISTINCT's ORDER BY to the argument as Postgres does.
func (q *aggQuery) extendAccum(a *accumSpec, n *ExAgg, argType bytdb.ColType, argKey string) (string, error) {
	var b strings.Builder
	// part renders one sub-expression into the key after checking that
	// it holds neither an aggregate nor a window function.
	part := func(tag string, e Expr) (string, error) {
		if findAgg(e) != AggNone {
			return "", serr.New("aggregate function calls cannot be nested")
		}
		if hasWindowExpr(e) {
			return "", serr.New("aggregate function calls cannot contain window function calls")
		}
		txt, err := exprKey(q.sc, e)
		if err != nil {
			return "", err
		}
		b.WriteString("|" + tag + txt)
		return txt, nil
	}
	var sepType bytdb.ColType
	if n.Sep != nil {
		if _, err := part("s:", n.Sep); err != nil {
			return "", err
		}
		a.sepEx, sepType = n.Sep, exprType(q.sc, n.Sep)
	}
	if err := aggArgCheck(n.Fn, argType, sepType); err != nil {
		return "", err
	}
	if n.Fn == AggArrayAgg {
		a.elemType = argType
	}
	if n.Filter != nil {
		if _, err := part("f:", n.Filter); err != nil {
			return "", err
		}
		a.filter = n.Filter
	}
	for _, o := range n.OrderBy {
		txt, err := part(fmt.Sprintf("o%v%d:", o.Desc, o.Nulls), o.Ex)
		if err != nil {
			return "", err
		}
		// DISTINCT dedups on the argument alone, so an ORDER BY key that
		// is not the argument would have no single value per kept item.
		// exprKey renders a plain column as "cN" — the column argument's
		// own key — and any other expression as the text after "e:".
		if n.Distinct && txt != argKey && "e:"+txt != argKey {
			return "", serr.New("in an aggregate with DISTINCT, ORDER BY expressions must appear in argument list")
		}
		// Only the collecting aggregates observe input order; for the
		// rest (count, sum, min, ...) the clause is accepted and has no
		// effect, so it costs nothing per row.
		if n.Fn == AggStringAgg || n.Fn == AggArrayAgg {
			a.order = append(a.order, aggSortKey{ex: o.Ex, desc: o.Desc, nulls: o.Nulls,
				arr: exprType(q.sc, o.Ex) == bytdb.TTextArray})
		}
	}
	return b.String(), nil
}

// aggArgCheck refuses argument types an aggregate has no form for, in
// Postgres's words (42883, "function string_agg(bigint, text) does not
// exist"). An unknown type passes: the value is checked per row.
// intSumType reports whether SUM over type t totals in int64: integers,
// and money, whose runtime value is int64 cents (N-053).
func intSumType(t bytdb.ColType) bool { return t == bytdb.TInt || t == bytdb.TMoney }

func aggArgCheck(fn AggFunc, arg, sep bytdb.ColType) error {
	switch fn {
	case AggAvg:
		if arg == bytdb.TMoney {
			return noFunc(fn.name(), []bytdb.ColType{arg}) // as in Postgres
		}
	case AggMin, AggMax:
		if bitType(arg) {
			return noFunc(fn.name(), []bytdb.ColType{arg}) // Postgres has no min/max(bit)
		}
	case AggStringAgg:
		// citext aggregates as text, its implicit cast (N-053).
		textual := func(t bytdb.ColType) bool { return !concrete(t) || t == bytdb.TString || t == bytdb.TCIText }
		if !textual(arg) || !textual(sep) {
			return noFunc(fn.name(), []bytdb.ColType{arg, sep})
		}
	case AggBoolAnd, AggBoolOr, AggEvery:
		if concrete(arg) && arg != bytdb.TBool {
			return noFunc(fn.name(), []bytdb.ColType{arg})
		}
	case AggBitAnd, AggBitOr, AggBitXor:
		// Postgres has them for the integer types and bit (N-067);
		// bit varying reaches bit's version through its implicit cast.
		if concrete(arg) && arg != bytdb.TInt && !bitType(arg) {
			return noFunc(fn.name(), []bytdb.ColType{arg})
		}
	case AggArrayAgg:
		if arg == bytdb.TTextArray {
			// array_agg over an array builds a two-dimensional array in
			// Postgres; text[] here is one-dimensional.
			return serr.New("array_agg over an array is not supported: arrays are one-dimensional")
		}
	}
	return nil
}

// accumType is the result type of accumulator i for call n: COUNT ->
// int, AVG -> float, SUM/MIN/MAX -> the argument's type (float for
// SUM over an expression that is not statically integer).
func (q *aggQuery) accumType(n *ExAgg, i int) bytdb.ColType {
	if t, ok := n.Fn.fixedType(); ok { // count and the D-53 aggregates
		return t
	}
	a := q.accums[i]
	switch {
	case a.argEx != nil:
		return sumAvgType(n.Fn, sumArgType(n.Fn, exprType(q.sc, a.argEx), int8Expr(q.sc.colLookup(), a.argEx)))
	case a.ord >= 0:
		c := q.sc.column(a.ord)
		return sumAvgType(n.Fn, sumArgType(n.Fn, c.Type, int8Col(c, q.sc.storedOrd(a.ord))))
	}
	return bytdb.TInt
}

// havingToExpr renders a HAVING tree as one expression; Pred leaves
// may carry aggregate items.
func havingToExpr(b BoolExpr) (Expr, error) {
	rebuild := func(subs []BoolExpr) ([]Expr, error) {
		out := make([]Expr, len(subs))
		for i, s := range subs {
			var err error
			if out[i], err = havingToExpr(s); err != nil {
				return nil, err
			}
		}
		return out, nil
	}
	switch n := b.(type) {
	case nil:
		return nil, nil
	case *Pred:
		l, err := aggItemExpr(n.Item)
		if err != nil {
			return nil, err
		}
		switch n.Op {
		case OpIsNull:
			return &ExIsNull{E: l}, nil
		case OpIsNotNull:
			return &ExIsNull{E: l, Not: true}, nil
		}
		var r Expr
		if n.RItem != nil {
			if r, err = aggItemExpr(*n.RItem); err != nil {
				return nil, err
			}
		} else {
			r = &ExLit{Val: n.Val}
		}
		return &ExCmp{Op: n.Op, L: l, R: r}, nil
	case *Cond:
		return n.Ex, nil
	case *Not:
		sub, err := havingToExpr(n.Expr)
		if err != nil {
			return nil, err
		}
		return &ExNot{E: sub}, nil
	case *And:
		subs, err := rebuild(n.Exprs)
		if err != nil {
			return nil, err
		}
		return &ExAnd{Exprs: subs}, nil
	case *Or:
		subs, err := rebuild(n.Exprs)
		if err != nil {
			return nil, err
		}
		return &ExOr{Exprs: subs}, nil
	}
	return nil, serr.New("unhandled HAVING shape")
}

// resultCols names and types the output columns: group columns keep
// their name, an aggregate item is named after its function alone,
// expression items name like their non-aggregate counterparts; [AS]
// wins.
//
// The bare function name is Postgres's rule (FigureColname): count(*)
// is "count", sum(id) is "sum", whatever the argument. It also keeps
// the three aggregate paths agreeing — an aggregate over an
// expression (exprName) and a window aggregate (fnName) were already
// named this way, so sum(id) and sum(id+0) used to come back under
// different names. Two aggregates of one function share a name
// (min(a), min(b) -> min, min), as they do in Postgres; [AS] is the
// way to tell them apart. Until N-075 this rendered fn(arg)
// ("count(*)", "sum(id)"); callers that read those names now read the
// bare function name.
func (q *aggQuery) resultCols(s *Select, res *Result) {
	for i, it := range s.Items {
		res.Cols = append(res.Cols, aggOutputName(it))
		res.Types = append(res.Types, exprType(q.sc, q.outs[i]))
	}
}

// aggOutputName is the name an aggregate query's select item gives its
// output column (see resultCols for the rule). ORDER BY and GROUP BY
// resolve bare names against it in resolveAgg — before resultCols has
// run — so the rule lives in one place and the name a client sees is
// the name those clauses match.
func aggOutputName(it SelectItem) string {
	if it.As != "" {
		return it.As
	}
	switch {
	case it.Agg != AggNone:
		return it.Agg.name()
	case it.IsLit:
		return it.LitName
	case it.Ex != nil:
		return exprName(it.Ex)
	}
	return it.Col.Name
}

// aggOutputNames lists aggOutputName for every select item, aligned
// with s.Items (an aggregate query has no * expansion).
func aggOutputNames(s *Select) []string {
	names := make([]string, len(s.Items))
	for i, it := range s.Items {
		names[i] = aggOutputName(it)
	}
	return names
}

// sameAggItem reports whether two select items of an aggregate query
// are the same expression, for outputByName's ambiguity test: by
// canonical key first (city and users.city agree), then structurally,
// since exprKey renders every aggregate uniquely and two count(*)
// items would otherwise look different.
func sameAggItem(sc *scope, a, b SelectItem) bool {
	ea, errA := aggItemExpr(a)
	eb, errB := aggItemExpr(b)
	if errA != nil || errB != nil {
		return false
	}
	ka, errA := exprKey(sc, ea)
	kb, errB := exprKey(sc, eb)
	if errA == nil && errB == nil && ka == kb {
		return true
	}
	return sameItemExpr(ea, eb)
}

// groupSRFs prepares the group phase's expressions for expansion when
// the select list or ORDER BY holds a set-returning call (N-083): the
// outputs, then each sort key that is not an output itself, with the
// calls rewritten out into one srfSet. A sort key resolved to an output
// (ORDER BY 1, ORDER BY its name) shares the output's expression, so it
// reads that column rather than stepping a second copy of its calls.
// set is nil, and exprs unused, when there are no calls.
func (q *aggQuery) groupSRFs() (exprs []Expr, set *srfSet) {
	has := false
	for _, ex := range q.outs {
		has = has || exprHasSRF(ex)
	}
	for _, sk := range q.sorts {
		has = has || exprHasSRF(sk.ex)
	}
	if !has {
		return nil, nil
	}
	exprs = slices.Clone(q.outs)
	for i := range q.sorts {
		if q.sortOutput(i) < 0 {
			exprs = append(exprs, q.sorts[i].ex)
		}
	}
	return exprs, selectSRFs(exprs)
}

// srfLevels is the ProjectSet depth of the group phase's expansion:
// the select list's and ORDER BY's set functions, after resolveAgg has
// turned the ones that are GROUP BY expressions into key reads.
func (q *aggQuery) srfLevels() int {
	exprs := slices.Clone(q.outs)
	for _, sk := range q.sorts {
		exprs = append(exprs, sk.ex)
	}
	return srfLevels(exprs)
}

// sortOutput is the output column sort key i reads, or -1 when it is
// an expression of its own. Every Expr is a pointer, so == is identity.
func (q *aggQuery) sortOutput(i int) int {
	for j, ex := range q.outs {
		if ex == q.sorts[i].ex {
			return j
		}
	}
	return -1
}

// expandedLayout maps groupSRFs's expression list for sortOffsetProject:
// the sort keys (an output's column, or the next hidden column) and the
// projection of the leading output columns.
func (q *aggQuery) expandedLayout() ([]sortKey, []projEntry) {
	keys := make([]sortKey, len(q.sorts))
	hidden := len(q.outs)
	for i, sk := range q.sorts {
		ord := q.sortOutput(i)
		if ord < 0 {
			ord = hidden
			hidden++
		}
		keys[i] = sortKey{ord: ord, desc: sk.desc, nulls: sk.nulls, arr: sk.arr}
	}
	proj := make([]projEntry, len(q.outs))
	for j := range proj {
		proj[j] = projEntry{ord: j}
	}
	return keys, proj
}

// group is one group's key values and accumulator states.
type group struct {
	keyVals []any
	accs    []accum
}

func (q *aggQuery) newGroup(keyVals []any) *group {
	g := &group{keyVals: keyVals, accs: slices.Clone(q.accums)}
	for i := range g.accs {
		if g.accs[i].distinct { // dedup state is per group, not shared
			g.accs[i].seen = map[string]bool{}
		}
	}
	return g
}

// aggScanGroups runs the FROM/WHERE scan and builds the groups,
// feeding every accumulator along the way. Groups return in key-byte
// order — ascending group columns, the order the group phase emits
// before any ORDER BY. Without GROUP BY the whole input is one group,
// present even over zero rows. env.row is left nil for the group
// phase that follows.
//
// A set-returning call in a GROUP BY expression expands each joined row
// before it is grouped (N-083), Postgres's ProjectSet below the Agg:
//
//	joined row ──▶ srfSet steps (GROUP BY's calls) ──▶ key values ──▶ group, accumulate
//
// so every step is an input row of its own, and the aggregates see the
// joined row once per step.
func aggScanGroups(tx *bytdb.Txn, fp *fromPlan, q *aggQuery, env *exEnv) ([]*group, error) {
	if len(q.keys) == 0 {
		return aggScanOneGroup(tx, fp, q, env)
	}
	gr := newGrouper(q)
	// The key expressions as evaluated: the calls of a GROUP BY set
	// function rewritten out into keySet's placeholders. q.keys keep
	// the expressions as written, which the group phase matches select
	// items against and EXPLAIN prints.
	keyExprs := make([]Expr, len(q.keys))
	for i, k := range q.keys {
		keyExprs[i] = k.ex
	}
	keySet := selectSRFs(keyExprs)
	var scanErr error
	// Groups are what an aggregate query holds in memory — its input
	// rows stream through the accumulators — so the budget charges
	// distinct groups, not scanned rows: COUNT(*) over a billion rows
	// is one group and never trips the cap; GROUP BY a unique column
	// over the same table does. See rowbudget.go.
	budget := env.d.budget()
	// add groups one input row (a joined row, or one step of its
	// expansion) and feeds it to the group's accumulators.
	add := func(vals []any) bool {
		// The key values go into the grouper's scratch slice, which is
		// copied only when the row opens a new group (NP-42).
		keyVals := gr.keyVals
		for i, k := range q.keys[:q.grouping] {
			if k.ord >= 0 {
				keyVals[i] = vals[k.ord]
				continue
			}
			if keyVals[i], scanErr = evalEx(env, keyExprs[i]); scanErr != nil {
				return false
			}
		}
		g, isNew, err := gr.find(vals)
		if err != nil {
			scanErr = err
			return false
		}
		if isNew {
			if scanErr = budget.check(gr.n); scanErr != nil {
				return false
			}
		}
		for i := range g.accs {
			if scanErr = g.accs[i].add(env, vals); scanErr != nil {
				return false
			}
		}
		return true
	}
	// The joined rows are lent (NP-39): add reads each one — key values,
	// accumulator inputs, both copied out as values — and keeps nothing
	// of the slice, so a single-table aggregate decodes every row into
	// one reused slice instead of allocating one per row. The groups
	// come out sorted by key (gr.sorted), so their order does not depend
	// on the rows' either: with order-insensitive calls the scan may
	// fetch the rows in any order (N-153).
	err := q.runJoin(tx, fp, env, func(vals []any) bool {
		env.row = vals
		if keySet == nil {
			return add(vals)
		}
		more := true
		if err := keySet.run(env, func() bool {
			more = add(vals)
			return more
		}); err != nil {
			scanErr = err
			return false
		}
		return more
	})
	if err != nil {
		return nil, err
	}
	if scanErr != nil {
		return nil, scanErr
	}
	// The group phase that follows has no input row, only groups: a
	// subquery's outer reference to this query's columns reads the
	// current group's key values through gkeys instead (N-102). Both
	// group phases (execSelectAgg, execSelectAggWindow) start here, so
	// both get it; neither evaluates the scan's own expressions again.
	env.row = nil
	env.gkeys, env.gq = q.colKeys(), q
	return gr.sorted(), nil
}

// anyOrder reports whether the query's result is the same whatever
// order its input rows arrive in, so its scan may fetch them in any
// order (N-153). It holds unless a call keeps its inputs in arrival
// order: array_agg, and string_agg. Both are out even with an ORDER BY
// of their own, since rows that tie on it keep their arrival order.
//
// The rest only fold their inputs: count, sum, avg, min, max, the
// boolean and bitwise aggregates, with DISTINCT or FILTER or not. Two
// results can still differ in what no order promises, as in Postgres,
// where a parallel or a different plan changes the order too: a float
// sum's last digits (addition rounds in arrival order), which of two
// equal values min or max returns (numeric 1.0 and 1.00), and which
// row's error a failing argument reports first.
//
// Groups do not need it: aggScanGroups emits them sorted by key, and a
// dependent key (N-106) is the same on every row of its group.
func (q *aggQuery) anyOrder() bool {
	for i := range q.accums {
		if !q.accums[i].fn.orderFree() {
			return false
		}
	}
	return true
}

// orderFree reports whether the aggregate's result is the same for
// every order of its inputs: all but array_agg and string_agg, which
// keep theirs. See aggQuery.anyOrder, and runScalarSub, which folds a
// lone aggregate itself.
//
// It lists the order-free calls rather than the others, so that an
// aggregate added later (json_agg keeps its order too) reads its rows
// in order until it is added here.
func (f AggFunc) orderFree() bool {
	switch f {
	case AggCount, AggSum, AggAvg, AggMin, AggMax,
		AggBoolAnd, AggBoolOr, AggEvery, AggBitAnd, AggBitOr, AggBitXor:
		return true
	}
	return false
}

// runJoin runs the aggregate's input join with rows lent, and in any
// order when the calls allow it (anyOrder).
func (q *aggQuery) runJoin(tx *bytdb.Txn, fp *fromPlan, env *exEnv, yield func([]any) bool) error {
	if q.anyOrder() {
		return runJoinAnyOrder(tx, fp, env, yield)
	}
	return runJoinLent(tx, fp, env, yield)
}

// aggScanOneGroup is aggScanGroups for a query without GROUP BY: the
// whole input is one group, present even over zero rows. Every row
// feeds the same accumulators, so there is no key to build and no map
// to look one up in: the generic path encoded an empty key and looked
// it up once per row (NP-42).
func aggScanOneGroup(tx *bytdb.Txn, fp *fromPlan, q *aggQuery, env *exEnv) ([]*group, error) {
	g := q.newGroup(nil)
	var scanErr error
	// The joined rows are lent, as in aggScanGroups: the accumulators
	// read each one and keep only values read out of it. With
	// order-insensitive calls the scan may fetch them in any order.
	err := q.runJoin(tx, fp, env, func(vals []any) bool {
		env.row = vals
		for i := range g.accs {
			if scanErr = g.accs[i].add(env, vals); scanErr != nil {
				return false
			}
		}
		return true
	})
	if err != nil {
		return nil, err
	}
	if scanErr != nil {
		return nil, scanErr
	}
	// The group phase reads no input row (see aggScanGroups); with no
	// GROUP BY every column maps to no key, so a subquery's outer
	// reference to one is the ungrouped-column error.
	env.row = nil
	env.gkeys, env.gq = q.colKeys(), q
	return []*group{g}, nil
}

// grouper finds each input row's group for aggScanGroups (NP-42).
//
// A group's identity is its key values' hashKey bytes: the
// order-preserving tuple encoding under SQL equality, so NULLs group
// together, 1 and 1.0 are one group, and the bytes' order is the
// groups' order. Only the keys the query wrote (q.grouping) form it;
// the dependent keys past them are fixed by them (N-106).
//
// Building the key used to cost each row a fresh key-value slice, the
// encode buffer and its growth (hashKey). The grouper keeps one
// scratch slice (keyVals, which the caller fills) and one scratch
// buffer (kb), looks the group up with m[string(kb)] (which reads kb
// in place, no allocation), and copies both only when the row opens a
// new group. A row of an existing group costs no allocation.
//
// One written key — GROUP BY cust, GROUP BY status — is the common
// shape, and there the key need not be encoded at all. The grouper
// starts in groupFirst and lets the first non-NULL value pick a map
// keyed by the value itself:
//
//	groupFirst ──int64──► groupInts  (map[int64]*group)
//	     │     ──string─► groupStrs  (map[string]*group)
//	     │                    │
//	     └──any other type────┴──any other type──► groupGeneric (hashKey bytes)
//
// NULL's group is held aside (null) until the grouper goes generic.
// The specialized modes are exact: hashKey leaves an int64 or a string
// as it is, so distinct values are distinct groups either way, and
// sorted() reproduces the byte order (NULL's tag sorts below int's and
// string's; a string's escaped encoding sorts as its bytes do). A value
// of any other type — a float or numeric, which hashKey may fold onto
// an int; a jsonb document, which shares the string tag — moves every
// group to the generic map first (toGeneric), so how values meet never
// depends on which mode was running. The mode is chosen at run time,
// not from the key's static type, for the same reason: a key
// expression's values are whatever it yields.
type grouper struct {
	q       *aggQuery
	keyVals []any // scratch: the current row's key values, filled by the caller
	kb      []byte
	n       int // distinct groups so far, for the row budget

	mode   groupMode
	groups map[string]*group // groupGeneric: hashKey bytes → group
	ints   map[int64]*group  // groupInts
	strs   map[string]*group // groupStrs
	null   *group            // the NULL key's group, outside groupGeneric
}

// groupMode is how a grouper keys its groups; see grouper.
type groupMode uint8

const (
	groupGeneric groupMode = iota // hashKey bytes: any number of keys, any types
	groupFirst                    // one key, no non-NULL value yet
	groupInts                     // one key, every value so far an int64 or NULL
	groupStrs                     // one key, every value so far a string or NULL
)

// specializeGroups switches the one-key modes on. Tests turn it off to
// check that the generic map groups and orders exactly as they do.
var specializeGroups = true

func newGrouper(q *aggQuery) *grouper {
	gr := &grouper{q: q, keyVals: make([]any, len(q.keys))}
	if q.grouping == 1 && specializeGroups {
		gr.mode = groupFirst
	} else {
		gr.groups = map[string]*group{}
	}
	return gr
}

// find returns the group of the row whose key values are in
// gr.keyVals, creating it (isNew) when this is its first row. vals is
// the input row, read for the dependent keys of a new group.
func (gr *grouper) find(vals []any) (g *group, isNew bool, err error) {
	if gr.mode != groupGeneric {
		switch v := gr.keyVals[0].(type) {
		case nil:
			if gr.null == nil {
				gr.null = gr.open(vals)
				return gr.null, true, nil
			}
			return gr.null, false, nil
		case int64:
			if gr.mode == groupFirst {
				gr.mode, gr.ints = groupInts, map[int64]*group{}
			}
			if gr.mode == groupInts {
				if g, ok := gr.ints[v]; ok {
					return g, false, nil
				}
				g = gr.open(vals)
				gr.ints[v] = g
				return g, true, nil
			}
		case string:
			if gr.mode == groupFirst {
				gr.mode, gr.strs = groupStrs, map[string]*group{}
			}
			if gr.mode == groupStrs {
				if g, ok := gr.strs[v]; ok {
					return g, false, nil
				}
				// The map keeps v's string header: v is the row's own
				// value, fresh per row (lent rows lend the slice, not the
				// values in it), so keeping it copies no bytes.
				g = gr.open(vals)
				gr.strs[v] = g
				return g, true, nil
			}
		}
		gr.toGeneric() // a value this mode cannot key
	}
	gr.kb, err = appendHashKey(gr.kb[:0], gr.keyVals[:gr.q.grouping])
	if err != nil {
		return nil, false, serr.Wrap(err, "op", "encode group key")
	}
	if g, ok := gr.groups[string(gr.kb)]; ok {
		return g, false, nil
	}
	g = gr.open(vals)
	gr.groups[string(gr.kb)] = g
	return g, true, nil
}

// toGeneric moves every group of a one-key mode into the generic map
// under its hashKey bytes, as if the grouper had been generic from the
// start: each group's key value is an int64, a string or NULL, which
// hashKey encodes as is, so each lands under the key a generic run
// would have given it, and the value that forced the switch then meets
// them exactly as it would have there.
func (gr *grouper) toGeneric() {
	gr.groups = make(map[string]*group, gr.n)
	file := func(g *group) {
		kb, _ := appendHashKey(gr.kb[:0], g.keyVals[:1]) // nil, int64 and string always encode
		gr.groups[string(kb)] = g
		gr.kb = kb
	}
	if gr.null != nil {
		file(gr.null)
	}
	for _, g := range gr.ints {
		file(g)
	}
	for _, g := range gr.strs {
		file(g)
	}
	gr.mode, gr.ints, gr.strs, gr.null = groupGeneric, nil, nil, nil
}

// open creates the group of the row in gr.keyVals. The group keeps a
// copy of the key values: the scratch slice is refilled by the next
// row. The caller files it.
func (gr *grouper) open(vals []any) *group {
	q := gr.q
	kv := make([]any, len(q.keys))
	copy(kv, gr.keyVals[:q.grouping])
	// A dependent key (N-106) is a plain column of a table whose
	// primary key is grouped, so the group's first row holds the value
	// every later row shares.
	for i := q.grouping; i < len(q.keys); i++ {
		kv[i] = vals[q.keys[i].ord]
	}
	gr.n++
	return q.newGroup(kv)
}

// sorted returns the groups in key-byte order: ascending group
// columns, the order the group phase emits before any ORDER BY. The
// one-key modes give the same order without encoding: NULL's group
// first (its tag sorts lowest), then the values ascending — numerically
// for ints, bytewise for strings, as their encodings sort.
//
// Key-byte order is not quite ascending for floats and numerics:
// integral values fold to int keys (hashKey), whose tag sorts below
// the float and numeric tags, so GROUP BY over 1.5, 2, 3 emits 2, 3,
// 1.5. That predates NP-42; SQL leaves the order of a GROUP BY without
// ORDER BY unspecified, and TestNP42GroupByAndJoinSQL pins it.
func (gr *grouper) sorted() []*group {
	out := make([]*group, 0, gr.n)
	if gr.null != nil {
		out = append(out, gr.null)
	}
	switch gr.mode {
	case groupInts:
		keys := make([]int64, 0, len(gr.ints))
		for k := range gr.ints {
			keys = append(keys, k)
		}
		slices.Sort(keys)
		for _, k := range keys {
			out = append(out, gr.ints[k])
		}
	case groupStrs:
		keys := make([]string, 0, len(gr.strs))
		for k := range gr.strs {
			keys = append(keys, k)
		}
		slices.Sort(keys)
		for _, k := range keys {
			out = append(out, gr.strs[k])
		}
	case groupGeneric:
		keys := make([]string, 0, len(gr.groups))
		for k := range gr.groups {
			keys = append(keys, k)
		}
		slices.Sort(keys)
		for _, k := range keys {
			out = append(out, gr.groups[k])
		}
	}
	return out
}

// colKeys maps each ordinal of the FROM scope to the GROUP BY key that
// is exactly that column (aggKey.ord), or -1 for a column no key names
// by itself; exEnv.gkeys holds it for the group phase. A key that is
// an expression over a column (GROUP BY x+1, lower(name)) does not make
// the column readable: the group has one value of x+1, not of x. A
// dependent key (a column of a table whose primary key is grouped,
// N-106) is a plain column too, so it maps like any other.
func (q *aggQuery) colKeys() []int {
	m := make([]int, q.sc.width)
	for i := range m {
		m[i] = -1
	}
	for i, k := range q.keys {
		// resolveAgg refuses a duplicate key, so no ordinal repeats;
		// the guard keeps the first key regardless.
		if k.ord >= 0 && m[k.ord] < 0 {
			m[k.ord] = i
		}
	}
	return m
}

// groupColVal reads column ord of the aggregate query whose group phase
// env is in. Only a subquery's outer reference gets here (see
// exEnv.gkeys), and Postgres allows it exactly when the column is
// grouped — named by itself in GROUP BY, or dependent on a grouped
// primary key (N-106), so every row of the group shares one value.
// Any other column has no single value per group and
// is Postgres's 42803 (N-102):
//
//	select x, (select count(*) from t t2 where t2.x = t.x) from t group by x  -- t.x: key 0
//	select x, (select t.n) from t group by x   -- subquery uses ungrouped column "t.n" ...
//	select count(*), (select t.x) from t       -- the same: no GROUP BY groups nothing
//
// Postgres raises the error while parsing; here it is raised when the
// reference evaluates, so a reference that never evaluates (a subquery
// whose WHERE drops every row, or zero groups) does not fail — the
// lazy resolution the rest of evaluation already has.
//
// The current group's key values live in one of two places. The plain
// group phase (execSelectAgg) sets env.grp. The window-over-groups
// phase (aggQuery.rowMode) leaves env.grp nil and sets env.row to the
// group row, which starts with the key values in key order:
//
//	group row: [ key0 key1 … | acc0 acc1 … | window SRF inputs … ]
//	             ▲ gkeys[ord] indexes this prefix
func (env *exEnv) groupColVal(ord int) (any, error) {
	k := env.gkeys[ord]
	if k < 0 {
		return nil, serr.New(`subquery uses ungrouped column "` + env.sc.qualName(ord) +
			`" from outer query`)
	}
	if env.grp != nil {
		return env.grp.keyVals[k], nil
	}
	if k < len(env.row) {
		return env.row[k], nil
	}
	// Between groups (no group or group row installed): nothing to read.
	return nil, serr.New("column is not yet available here", "column", env.sc.qualName(ord))
}

// sortGroups orders the kept groups by ORDER BY (q.sorts), as a stable
// sort: ties keep group order. Each group's sort values are evaluated
// once, into one flat slice (NP-47); they used to be a slice per group
// in a map keyed by the group, read back through two map lookups per
// comparison.
//
// Under a LIMIT only the best OFFSET+LIMIT groups can be returned, so a
// bounded heap keeps those (topN, which breaks ties by arrival as the
// stable sort does) instead of sorting every group: ORDER BY count(*)
// DESC LIMIT 10 over 10k groups keeps ten. Each group is offered as a
// row of its sort values followed by its position in kept, which the
// heap ignores. The groups past the limit are dropped here; the caller's
// OFFSET/LIMIT then trims what is left as before.
func sortGroups(env *exEnv, q *aggQuery, kept []*group, offset, limit int64) ([]*group, error) {
	ns := len(q.sorts)
	keys := make([]sortKey, ns)
	for i, sk := range q.sorts {
		keys[i] = sortKey{ord: i, desc: sk.desc, nulls: sk.nulls, arr: sk.arr}
	}
	eval := func(g *group, vs []any) error {
		env.grp = g
		for i, sk := range q.sorts {
			var err error
			if vs[i], err = evalEx(env, sk.ex); err != nil {
				return err
			}
		}
		return nil
	}
	if limit >= 0 {
		top := newTopN(keys, satAdd(offset, limit))
		row := make([]any, ns+1) // lent to the heap, which copies the rows it keeps
		for i, g := range kept {
			if err := eval(g, row[:ns]); err != nil {
				return nil, err
			}
			row[ns] = int64(i)
			top.offer(row)
		}
		best := top.sorted()
		out := make([]*group, len(best))
		for i, r := range best {
			out[i] = kept[r[ns].(int64)]
		}
		return out, nil
	}
	type sorted struct {
		g  *group
		vs []any
	}
	flat := make([]any, len(kept)*ns)
	order := make([]sorted, len(kept))
	for i, g := range kept {
		vs := flat[i*ns : (i+1)*ns : (i+1)*ns]
		if err := eval(g, vs); err != nil {
			return nil, err
		}
		order[i] = sorted{g, vs}
	}
	slices.SortStableFunc(order, func(a, b sorted) int {
		for i, k := range keys {
			if c := k.cmp(a.vs[i], b.vs[i]); c != 0 {
				return c
			}
		}
		return 0
	})
	for i := range order {
		kept[i] = order[i].g
	}
	return kept, nil
}

func (d *DB) execSelectAgg(s *Select) (*Result, error) {
	res := &Result{}
	err := d.read(func(tx *bytdb.Txn) error {
		fp, err := prepareFrom(d.lookup(tx.TableShared), s.From, s.Where)
		if err != nil {
			return err
		}
		fp.flip = true                                     // groups and accumulators take rows in any order (NP-44)
		if s, err = expandAggStars(fp.sc, s); err != nil { // N-107
			return err
		}
		fp.readColumnsOf(s, d, tx) // scans decode only what s can read (D-39, N-117)
		fp.sc.setOuter(d.outer)
		q, err := resolveAgg(fp.sc, s, false)
		if err != nil {
			return err
		}
		q.resultCols(s, res)
		env := &exEnv{d: d, tx: tx, sc: fp.sc, subs: newSubMemo(), outer: d.outer}
		groups, err := aggScanGroups(tx, fp, q, env)
		if err != nil {
			return err
		}

		// Group phase: rewritten expressions read the current group
		// through env.grp. Groups arrive in key-byte order (ascending
		// group columns); ORDER BY applies on top.
		kept := make([]*group, 0, len(groups))
		for _, g := range groups {
			env.grp = g
			if q.having != nil {
				t, err := evalTruth(env, q.having)
				if err != nil {
					return err
				}
				if t != triTrue {
					continue
				}
			}
			kept = append(kept, g)
		}
		// Set functions in the select list or ORDER BY expand each kept
		// group, and the sort and OFFSET/LIMIT apply to the expanded
		// rows (N-083): Postgres's ProjectSet sits above the Agg.
		if exprs, set := q.groupSRFs(); set != nil {
			rows, err := srfExpand(env, set, len(kept), func(i int) []any {
				env.grp = kept[i]
				return nil
			}, exprs)
			if err != nil {
				return err
			}
			keys, proj := q.expandedLayout()
			sortOffsetProject(res, rows, keys, proj, s.Offset, s.Limit)
			return nil
		}
		if len(q.sorts) > 0 {
			var err error
			if kept, err = sortGroups(env, q, kept, s.Offset, s.Limit); err != nil {
				return err
			}
		}
		if s.Offset > 0 {
			if s.Offset >= int64(len(kept)) {
				kept = nil
			} else {
				kept = kept[s.Offset:]
			}
		}
		if s.Limit >= 0 && int64(len(kept)) > s.Limit {
			kept = kept[:s.Limit]
		}
		res.Rows = make([][]any, len(kept))
		for i, g := range kept {
			env.grp = g
			out := make([]any, len(q.outs))
			for j, ex := range q.outs {
				var err error
				if out[j], err = evalEx(env, ex); err != nil {
					return err
				}
			}
			res.Rows[i] = out
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return res, nil
}
