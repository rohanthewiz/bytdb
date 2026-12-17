package sql

import (
	"cmp"
	"strings"

	"github.com/rohanthewiz/bytdb"
)

// text[] ordering (N-139).
//
// A text[] value rides on its canonical literal ('{a,"a b",NULL}', see
// bytdb.TTextArray), so equality is text equality, which the canonical
// form makes exact. Order is not: the quotes and braces of the literal
// decide it, so '{"a b"}' sorted before '{a}' where Postgres's
// array_cmp, comparing element by element, puts {a} first ("a" is a
// prefix of "a b").
//
// The runtime value cannot say it is an array (a text '{a}' and a
// text[] {a} are the same Go string), so ordering is chosen from the
// static type wherever one is known:
//
//   - the ordering operators (< <= > >=) on text[] operands: the typer
//     wraps both sides in array_key~text, so the comparison sees
//     textArrayKey's keys. Being a function call, it also keeps the
//     planner from turning arr < '{...}' into an index range, which
//     would follow the stored (text) order;
//   - sort keys (ORDER BY, plain, grouped, set operation, window, and
//     inside an aggregate): sortKey.arr / aggSortKey.arr, compared
//     through compareTextArrays; orderedScan refuses such a key;
//   - min and max (accum.arr), and greatest/least over text[].
//
// = and <> stay text comparisons: canonical text equality is element
// equality, NULL elements included (array_eq treats two NULLs as equal).

// textArrayKey is an order-preserving key for a text[] literal: two
// keys compare bytewise (Go string order) exactly as Postgres's
// array_cmp compares the arrays under the C collation bytdb uses.
//
//	element      key bytes
//	-----------  ------------------------------------------------
//	"ab"         0x01 'a' 'b' 0x00 0x00
//	"a\x00b"     0x01 'a' 0x00 0xFF 'b' 0x00 0x00   (0x00 escaped)
//	NULL         0x02
//	end          (nothing)
//
// Why each choice holds:
//   - 0x01 < 0x02: a non-NULL element sorts before a NULL one, and two
//     NULLs are equal, as array_cmp does.
//   - The terminator 0x00 0x00 is below every content byte and below an
//     escaped 0x00 (0x00 0xFF), so an element that is a prefix of
//     another sorts first ("a" < "a b").
//   - Nothing marks the end: when one array is a prefix of the other,
//     its key is a prefix of the other's key, so the shorter sorts
//     first, as array_cmp orders equal-so-far arrays by length.
//
// Postgres text cannot hold a NUL byte, so the escape is only there to
// keep the encoding total. ok is false when s is not an array literal;
// callers then fall back to comparing the text.
func textArrayKey(s string) (string, bool) {
	var b strings.Builder
	b.Grow(len(s) + 4)
	err := bytdb.EachTextArrayElem(s, func(e bytdb.TextArrayElem) {
		if e.Null {
			b.WriteByte(0x02)
			return
		}
		b.WriteByte(0x01)
		v := e.String()
		for i := 0; i < len(v); i++ {
			if v[i] == 0 {
				b.WriteString("\x00\xff")
				continue
			}
			b.WriteByte(v[i])
		}
		b.WriteString("\x00\x00")
	})
	if err != nil {
		return "", false
	}
	return b.String(), true
}

// compareTextArrays orders two text[] values as array_cmp does (see
// textArrayKey). A value that does not parse as an array literal (it
// cannot, for a stored or cast text[]: every write path canonicalizes)
// falls back to the text comparison rather than failing a sort.
//
// It builds both keys per call: two allocations per comparison, which a
// sort of n rows pays O(n log n) times. text[] sort keys are rare enough
// that precomputing keys per row, which would need a second row layout
// in every sorter, is not worth it.
func compareTextArrays(a, b string) int {
	ka, okA := textArrayKey(a)
	kb, okB := textArrayKey(b)
	if !okA || !okB {
		return cmp.Compare(a, b)
	}
	return cmp.Compare(ka, kb)
}

// compareValsArr is compareVals with text[] ordering when arr is set
// and both values are strings (the text[] runtime form); anything else
// compares as compareVals does.
func compareValsArr(a, b any, arr bool) (int, bool) {
	if arr {
		if as, ok := a.(string); ok {
			if bs, ok := b.(string); ok {
				return compareTextArrays(as, bs), true
			}
		}
	}
	return compareVals(a, b)
}

// arrSuffix marks greatest's and least's text[] variants.
const arrSuffix = "~arr"

// arrayKeyFunc is the internal function the typer wraps a text[]
// operand of an ordering operator in. The "~text" suffix keeps it out
// of the user-visible namespace (funcDisplayName strips it).
const arrayKeyFunc = "array_key~text"

// arrayKeyOf wraps e in arrayKeyFunc.
func arrayKeyOf(e Expr) Expr { return &ExFunc{Name: arrayKeyFunc, Args: []Expr{e}} }

// arrayOrdered reports whether an ordering comparison of operands
// typed lt and rt is a text[] comparison: one side is text[] and the
// other is text[] too, or untyped (a literal or placeholder the
// comparison reads as text[], as Postgres resolves it). Equality is not
// included: see the file comment.
func arrayOrdered(op PredOp, lt, rt bytdb.ColType) bool {
	switch op {
	case OpLT, OpLE, OpGT, OpGE:
	default:
		return false
	}
	isArr := func(t bytdb.ColType) bool { return t == bytdb.TTextArray }
	loose := func(t bytdb.ColType) bool { return t == bytdb.TTextArray || t == tyUnknown || t == tyNull }
	return (isArr(lt) && loose(rt)) || (isArr(rt) && loose(lt))
}
