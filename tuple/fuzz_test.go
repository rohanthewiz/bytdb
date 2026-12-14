package tuple

import (
	"bytes"
	"encoding/binary"
	"math"
	"math/big"
	"testing"

	"github.com/rohanthewiz/bytdb/citext"
	"github.com/rohanthewiz/bytdb/decimal"
	"github.com/rohanthewiz/bytdb/interval"
	"github.com/rohanthewiz/bytdb/jsonb"
)

// Fuzz targets for the codec — the correctness foundation of the whole
// store. Two invariants are checked:
//
//  1. Decode of arbitrary bytes never panics (error-or-values, always),
//     and any successfully decoded value re-encodes to a stable
//     canonical form.
//  2. Byte order of encodings equals semantic order of tuples, in both
//     ascending and descending encodings.
//
// Run with: go test -fuzz=FuzzTupleRoundTrip ./tuple (and FuzzTupleOrder).
// Without -fuzz these run the seed corpus as regular tests.

// FuzzTupleRoundTrip feeds arbitrary bytes to the decoders. The
// decoders must never panic or read out of bounds. When arbitrary
// bytes happen to decode, re-encoding must be canonical: a second
// decode+encode round trip reproduces the same bytes and the same
// semantic value.
func FuzzTupleRoundTrip(f *testing.F) {
	// Seed with valid encodings of the tricky fixtures...
	seeds := [][]any{
		{nil},
		{true}, {false},
		{int64(0)}, {int64(-1)}, {int64(math.MaxInt64)}, {int64(math.MinInt64)},
		{0.0}, {-1.5}, {math.Inf(1)}, {math.Inf(-1)}, {math.SmallestNonzeroFloat64},
		{""}, {"a\x00b"}, {"a\x00"}, {[]byte{}}, {[]byte{0x00, 0xFF, 0x00}},
		{nil, false, int64(-7), 2.5, "k\x00ey", []byte{0}, true},
		{decimal.MustParse("0")}, {decimal.MustParse("-12.50")}, {decimal.MustParse("1e30")},
		{decimal.MustParse("0.000123"), int64(1), decimal.MustParse("-7")},
		{decimal.NaN()}, {decimal.Inf(1)}, {decimal.Inf(-1)}, // N-051
		{decimal.Inf(-1), decimal.MustParse("-7"), decimal.NaN()},
		// N-053: interval key (span) and stored (fields) forms, the
		// extremes included.
		{interval.Interval{Months: 1}}, {interval.Interval{Days: 30}},
		{interval.Interval{Months: -1, Days: 2, Micros: -3}},
		{interval.Interval{Months: math.MaxInt32, Days: math.MaxInt32, Micros: math.MaxInt64}},
		{interval.Interval{Months: math.MinInt32, Days: math.MinInt32, Micros: math.MinInt64}},
		{int64(1), interval.Interval{Micros: 1}, "x"},
		// N-053: citext key (folded) and stored (as written) forms.
		{citext.Text("ABC")}, {citext.Text("a\x00B")}, {citext.Text("")},
		{citext.Text("Straße"), "x", citext.Text("ÄÖÜ")},
		// N-099: jsonb key (numbers in one spelling) and stored (as
		// written) forms, both under tagString.
		{jsonb.Doc(`{"a":1.50}`)}, {jsonb.Doc(`[1e3,-0]`), "x"},
	}
	for _, vals := range seeds {
		enc, err := Encode(vals...)
		if err != nil {
			f.Fatal(err)
		}
		f.Add(enc)
		// The stored-value form too: decimals then carry their scale
		// (tagDecimalScaled), a form keys never use.
		if enc, err = AppendValue(nil, vals...); err != nil {
			f.Fatal(err)
		}
		f.Add(enc)
	}
	// ...and with known-corrupt inputs so the fuzzer starts at the
	// error paths too.
	for _, corrupt := range [][]byte{
		{tagInt, 0x01},
		{tagFloat},
		{tagString, 'a'},
		{tagString, 'a', 0x00},
		{tagString, 'a', 0x00, 0x77},
		{0x7F},
		{},
		{tagDecimal},
		{tagDecimal, decPos, 0x80, 0, 0, 1},
		{tagDecimal, decPos, 0x80, 0, 0, 1, 0xC8, decEnd},
		{tagDecimal, decNeg, 0x7F, 0xFF, 0xFF, 0xFE, 0xFE},
		{tagDecimal, 0x09},
		{tagDecimalScaled, decZero, 0x00},
		{tagDecimalScaled, decNaN, 0x00},    // N-051: special value, truncated scale
		{tagDecimalScaled, decNegInf, 0, 7}, // a crafted nonzero scale on a special value
		{tagDecimal, decNaN + 1},            // first class past NaN
		{tagInterval, 0x80, 0, 0},           // N-053: truncated span
		{tagIntervalFields, 0, 0, 0, 0, 0},  // truncated fields
		{tagInterval, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF, 0, 0, 0, 0, 0, 0, 0, 0}, // span beyond any interval
		{tagCIText, 'A', 0x00},          // unterminated citext
		{tagCITextAsIs, 'a', 0x00, 0x7}, // bad escape
	} {
		f.Add(corrupt)
	}

	f.Fuzz(func(t *testing.T, data []byte) {
		// Descending decode must be panic-free on hostile bytes too;
		// its result is checked separately in FuzzTupleOrder.
		DecodeOne(data, true) //nolint:errcheck

		// SkipOne must agree with DecodeOne on the first element in both
		// directions: the same accept/reject decision and the same
		// remainder (NP-37 builds a row key from the bytes SkipOne
		// leaves, so a disagreement would silently resolve an index
		// entry to the wrong row).
		for _, desc := range []bool{false, true} {
			_, decRest, decErr := DecodeOne(data, desc)
			skipRest, skipErr := SkipOne(data, desc)
			if (decErr == nil) != (skipErr == nil) {
				t.Fatalf("desc=%v: DecodeOne err %v but SkipOne err %v", desc, decErr, skipErr)
			}
			if decErr == nil && len(decRest) != len(skipRest) {
				t.Fatalf("desc=%v: DecodeOne left %d bytes, SkipOne %d", desc, len(decRest), len(skipRest))
			}
		}

		// Skip must walk exactly the elements Decode decodes (row
		// decoding skips unread columns with it), and agree on where
		// the input is malformed.
		skipped, skipErr := 0, error(nil)
		for rest := data; len(rest) > 0 && skipErr == nil; skipped++ {
			rest, skipErr = Skip(rest)
		}

		vals, err := Decode(data)
		if (err == nil) != (skipErr == nil) {
			t.Fatalf("Decode err %v but Skip err %v", err, skipErr)
		}
		if err != nil {
			return // rejected garbage is fine; a panic is a fuzz failure
		}
		if skipped != len(vals) {
			t.Fatalf("Skip walked %d elements, Decode %d", skipped, len(vals))
		}
		// Crafted bytes can decode to a NaN other than the canonical one
		// Encode writes, so re-encoding would not reproduce them; such
		// input is not canonical and has nothing more to check.
		for _, v := range vals {
			if fv, ok := v.(float64); ok && math.IsNaN(fv) {
				return
			}
		}
		enc, err := Encode(vals...)
		if err != nil {
			t.Fatalf("decoded values %#v failed to re-encode: %v", vals, err)
		}

		// From here on we are on canonical bytes: the round trip must
		// be exact and byte-stable.
		vals2, err := Decode(enc)
		if err != nil {
			t.Fatalf("re-decode of canonical encoding failed: %v", err)
		}
		if Compare(vals, vals2) != 0 {
			t.Fatalf("round trip changed value: %#v vs %#v", vals, vals2)
		}
		enc2, err := Encode(vals2...)
		if err != nil {
			t.Fatalf("re-encode failed: %v", err)
		}
		if !bytes.Equal(enc, enc2) {
			t.Fatalf("canonical encoding not byte-stable: % x vs % x", enc, enc2)
		}
	})
}

// FuzzTupleOrder derives two tuples from raw fuzz bytes and checks the
// core invariant: bytes.Compare on encodings orders exactly like
// Compare on the tuples — ascending, and reversed for descending.
func FuzzTupleOrder(f *testing.F) {
	f.Add([]byte{6, 0}, []byte{6, 1})       // boundary table entries
	f.Add([]byte{2, 0xFF}, []byte{3, 0x40}) // int vs float
	f.Add([]byte{4, 2, 'a', 0x00}, []byte{4, 1, 'a'})
	f.Add([]byte{0, 1, 1}, []byte{0}) // tuple-prefix case
	f.Add([]byte{5, 3, 0x00, 0x01, 0xFF}, []byte{5, 1, 0x00})

	f.Fuzz(func(t *testing.T, rawA, rawB []byte) {
		a := genTuple(rawA)
		b := genTuple(rawB)

		encA, err := Encode(a...)
		if err != nil {
			t.Fatalf("Encode(%#v): %v", a, err) // generator only emits encodable values
		}
		encB, err := Encode(b...)
		if err != nil {
			t.Fatalf("Encode(%#v): %v", b, err)
		}
		want := sign(Compare(a, b))
		if got := sign(bytes.Compare(encA, encB)); got != want {
			t.Fatalf("order mismatch: Compare(%#v, %#v)=%d but bytes.Compare=%d", a, b, want, got)
		}

		// Descending single-element encodings must reverse the order.
		// Whole-tuple desc comparison is only meaningful per element
		// (a shorter tuple's terminator-free end breaks the analogy),
		// so compare leading elements.
		if len(a) > 0 && len(b) > 0 {
			descA, err := AppendDesc(nil, a[0])
			if err != nil {
				t.Fatal(err)
			}
			descB, err := AppendDesc(nil, b[0])
			if err != nil {
				t.Fatal(err)
			}
			want := sign(Compare(a[:1], b[:1]))
			if got := sign(bytes.Compare(descA, descB)); got != -want {
				t.Fatalf("desc order not reversed for %#v vs %#v: want %d got %d", a[0], b[0], -want, got)
			}
			// Desc must round-trip through DecodeOne.
			v, rest, err := DecodeOne(descA, true)
			if err != nil || len(rest) != 0 {
				t.Fatalf("desc decode of %#v: v=%v rest=%d err=%v", a[0], v, len(rest), err)
			}
			if Compare([]any{v}, a[:1]) != 0 {
				t.Fatalf("desc round trip changed value: %#v vs %#v", a[0], v)
			}
		}
	})
}

// boundaryVals are the values most likely to break ordering: type-tag
// borders, integer extremes, float specials, and strings built from the
// escape-scheme bytes. genTuple reaches them with a two-byte sequence
// so the fuzzer finds cross-boundary comparisons quickly.
var boundaryVals = []any{
	nil, false, true,
	int64(math.MinInt64), int64(-1), int64(0), int64(1), int64(math.MaxInt64),
	math.Inf(-1), -math.MaxFloat64, -0.5, 0.0, math.SmallestNonzeroFloat64, 0.5, math.MaxFloat64, math.Inf(1),
	"", "\x00", "\x00\x01", "\x01", "\xff", "a", "a\x00", "a\x00b", "a\x01", "ab",
	[]byte{}, []byte{0x00}, []byte{0x00, 0xFF}, []byte{0x01}, []byte{0xFF},
	decimal.MustParse("-1e40"), decimal.MustParse("-100"), decimal.MustParse("-1"), decimal.MustParse("-0.5"),
	decimal.MustParse("-0.05"), decimal.MustParse("0.00"), decimal.MustParse("0.05"), decimal.MustParse("0.5"),
	decimal.MustParse("1"), decimal.MustParse("1.000"), decimal.MustParse("1.1"), decimal.MustParse("10"),
	decimal.MustParse("99.99"), decimal.MustParse("100"), decimal.MustParse("1e40"),
	decimal.Inf(-1), decimal.Inf(1), decimal.NaN(), // N-051
	// N-053: equal spans with different fields, and the extremes.
	interval.Interval{Months: math.MinInt32, Days: math.MinInt32, Micros: math.MinInt64},
	interval.Interval{Days: -1}, interval.Interval{Micros: -1}, interval.Interval{},
	interval.Interval{Micros: 1}, interval.Interval{Days: 1}, interval.Interval{Micros: 86_400_000_000},
	interval.Interval{Months: 1}, interval.Interval{Days: 30}, interval.Interval{Days: 29, Micros: 86_400_000_000},
	interval.Interval{Months: 1, Micros: -1}, interval.Interval{Months: math.MaxInt32},
	interval.Interval{Months: math.MaxInt32, Days: math.MaxInt32, Micros: math.MaxInt64},
	// N-053: citexts equal under case folding, and around the escape bytes.
	citext.Text(""), citext.Text("\x00"), citext.Text("A"), citext.Text("a"), citext.Text("B"),
	citext.Text("ab"), citext.Text("AB"), citext.Text("a\x00"), citext.Text("_"), citext.Text("ä"), citext.Text("Ä"),
	// N-099: jsonb documents equal by number value, beside the plain
	// strings above (a jsonb ranks as a string and compares with one).
	jsonb.Doc(`1`), jsonb.Doc(`1.0`), jsonb.Doc(`1e3`), jsonb.Doc(`1000`), jsonb.Doc(`-0`),
	jsonb.Doc(`{"a":1.50}`), jsonb.Doc(`{"a":1.5}`), jsonb.Doc(`"a\u0000"`), jsonb.Doc("a"),
}

// genTuple deterministically maps raw fuzz bytes onto a tuple of
// encodable values. The mapping is a tiny bytecode: one selector byte
// picks the element type, subsequent bytes supply the payload. Every
// output is encodable by construction (NaN included), so the fuzz
// body can treat Encode errors as failures.
func genTuple(data []byte) []any {
	var vals []any
	for len(data) > 0 && len(vals) < 6 {
		sel := data[0] % 10
		data = data[1:]
		switch sel {
		case 0:
			vals = append(vals, nil)
		case 1:
			v := len(data) > 0 && data[0]&1 == 1
			data = consume(data, 1)
			vals = append(vals, v)
		case 2: // int64 from up to 8 payload bytes
			var u uint64
			n := min(len(data), 8)
			for _, c := range data[:n] {
				u = u<<8 | uint64(c)
			}
			data = consume(data, n)
			vals = append(vals, int64(u))
		case 3: // float64 from 8 payload bytes, NaN included (it sorts last)
			var u uint64
			n := min(len(data), 8)
			for _, c := range data[:n] {
				u = u<<8 | uint64(c)
			}
			data = consume(data, n)
			vals = append(vals, math.Float64frombits(u))
		case 4: // string with explicit length byte
			var n int
			if len(data) > 0 {
				n = int(data[0] % 9)
				data = data[1:]
			}
			n = min(n, len(data))
			vals = append(vals, string(data[:n]))
			data = consume(data, n)
		case 5: // []byte with explicit length byte
			var n int
			if len(data) > 0 {
				n = int(data[0] % 9)
				data = data[1:]
			}
			n = min(n, len(data))
			vals = append(vals, bytes.Clone(data[:n]))
			data = consume(data, n)
		case 6: // pick from the boundary table
			var idx int
			if len(data) > 0 {
				idx = int(data[0]) % len(boundaryVals)
				data = data[1:]
			}
			vals = append(vals, boundaryVals[idx])
		case 7: // decimal: sign+scale byte, digit count, digits (trailing
			// zeros included, so equal values at different scales occur)
			var flags, n int
			if len(data) > 0 {
				flags = int(data[0])
				data = data[1:]
			}
			if len(data) > 0 {
				n = int(data[0] % 13)
				data = data[1:]
			}
			n = min(n, len(data))
			coef := new(big.Int)
			for _, c := range data[:n] {
				coef.Mul(coef, big.NewInt(10)).Add(coef, big.NewInt(int64(c%10)))
			}
			data = consume(data, n)
			if flags&1 == 1 {
				coef.Neg(coef)
			}
			vals = append(vals, decimal.New(coef, int32(flags>>1%8)))
		case 8: // interval: a small-magnitude form byte, then raw fields
			// from up to 16 payload bytes. The form byte keeps fields
			// small often, so equal spans built from different fields
			// (1 mon vs 30 days) actually meet.
			var form byte
			if len(data) > 0 {
				form = data[0]
				data = data[1:]
			}
			var raw [16]byte
			n := copy(raw[:], data)
			data = consume(data, n)
			iv := interval.Interval{
				Months: int32(binary.BigEndian.Uint32(raw[0:])),
				Days:   int32(binary.BigEndian.Uint32(raw[4:])),
				Micros: int64(binary.BigEndian.Uint64(raw[8:])),
			}
			if form&1 == 1 {
				iv = interval.Interval{
					Months: int32(int8(raw[0])) % 3,
					Days:   int32(int8(raw[1])) % 61,
					Micros: int64(int8(raw[2])) % 3 * 86_400_000_000,
				}
			}
			vals = append(vals, iv)
		case 9: // citext: a length byte, then bytes; case varies with them
			var n int
			if len(data) > 0 {
				n = int(data[0] % 9)
				data = data[1:]
			}
			n = min(n, len(data))
			vals = append(vals, citext.Text(data[:n]))
			data = consume(data, n)
		}
	}
	return vals
}

func consume(data []byte, n int) []byte {
	if n > len(data) {
		return nil
	}
	return data[n:]
}
