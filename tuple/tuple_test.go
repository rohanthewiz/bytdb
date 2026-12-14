package tuple

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"math"
	"math/rand"
	"reflect"
	"strings"
	"testing"

	"github.com/rohanthewiz/bytdb/citext"
	"github.com/rohanthewiz/bytdb/decimal"
	"github.com/rohanthewiz/bytdb/interval"
	"github.com/rohanthewiz/bytdb/jsonb"
)

func TestRoundTrip(t *testing.T) {
	cases := [][]any{
		{nil},
		{true}, {false},
		{int64(0)}, {int64(1)}, {int64(-1)}, {int64(math.MaxInt64)}, {int64(math.MinInt64)},
		{0.0}, {1.5}, {-1.5}, {math.Inf(1)}, {math.Inf(-1)}, {math.SmallestNonzeroFloat64},
		{""}, {"a"}, {"a\x00b"}, {"a\x00"}, {strings.Repeat("\x00", 3)},
		{[]byte{}}, {[]byte{0x00, 0xFF, 0x00}},
		{nil, false, int64(-7), 2.5, "k\x00ey", []byte{0}, true},
	}
	for _, in := range cases {
		enc, err := Encode(in...)
		if err != nil {
			t.Fatalf("Encode(%v): %v", in, err)
		}
		out, err := Decode(enc)
		if err != nil {
			t.Fatalf("Decode(Encode(%v)): %v", in, err)
		}
		want := normalizeAll(t, in)
		if !reflect.DeepEqual(out, want) {
			t.Fatalf("round trip %#v -> %#v", want, out)
		}
	}

	// Empty []byte decodes as non-nil empty; normalize widths.
	enc, _ := Encode(int32(5), uint8(7), float32(1.5))
	out, _ := Decode(enc)
	if !reflect.DeepEqual(out, []any{int64(5), int64(7), 1.5}) {
		t.Fatalf("width normalization: %#v", out)
	}
}

func normalizeAll(t *testing.T, in []any) []any {
	t.Helper()
	out := make([]any, len(in))
	for i, v := range in {
		n, err := normalize(v)
		if err != nil {
			t.Fatal(err)
		}
		out[i] = n
	}
	return out
}

// TestNaNOrdersLast (deep-look D-36): NaN encodes (it was refused), every
// NaN bit pattern encodes alike, and NaN sorts above +Inf in both byte
// order and Compare, as Postgres orders it; descending reverses it.
func TestNaNOrdersLast(t *testing.T) {
	nan, err := Encode(math.NaN())
	if err != nil {
		t.Fatal(err)
	}
	negNaN, _ := Encode(math.Float64frombits(0xFFF8000000000001))
	if !bytes.Equal(nan, negNaN) {
		t.Fatal("two NaN bit patterns encode differently")
	}
	inf, _ := Encode(math.Inf(1))
	if bytes.Compare(inf, nan) >= 0 || Compare([]any{math.Inf(1)}, []any{math.NaN()}) >= 0 {
		t.Fatal("NaN does not sort above +Inf")
	}
	if Compare([]any{math.NaN()}, []any{math.NaN()}) != 0 {
		t.Fatal("NaN does not compare equal to itself")
	}
	dnan, _ := AppendDesc(nil, math.NaN())
	dinf, _ := AppendDesc(nil, math.Inf(1))
	if bytes.Compare(dnan, dinf) >= 0 {
		t.Fatal("descending NaN does not sort before +Inf")
	}
	vals, err := Decode(nan)
	if err != nil || len(vals) != 1 || !math.IsNaN(vals[0].(float64)) {
		t.Fatalf("NaN round trip: %v %v", vals, err)
	}
}

// TestAppendValueKeepsNegativeZero (D-36): stored values keep -0's sign;
// keys still collapse it.
func TestAppendValueKeepsNegativeZero(t *testing.T) {
	enc, err := AppendValue(nil, math.Copysign(0, -1))
	if err != nil {
		t.Fatal(err)
	}
	vals, err := Decode(enc)
	if err != nil || !math.Signbit(vals[0].(float64)) {
		t.Fatalf("AppendValue lost -0's sign: %v %v", vals, err)
	}
	key, _ := Append(nil, math.Copysign(0, -1))
	if vals, _ := Decode(key); math.Signbit(vals[0].(float64)) {
		t.Fatal("a key kept -0's sign")
	}
}

func TestRejects(t *testing.T) {
	if _, err := Encode(uint64(math.MaxUint64)); err == nil {
		t.Fatal("overflowing uint64 encoded")
	}
	if _, err := Encode(struct{}{}); err == nil {
		t.Fatal("struct encoded")
	}
}

func TestNegativeZero(t *testing.T) {
	a, _ := Encode(math.Copysign(0, -1))
	b, _ := Encode(0.0)
	if !bytes.Equal(a, b) {
		t.Fatal("-0.0 and +0.0 encode differently")
	}
}

// TestKnownOrder pins tricky orderings that random generation might
// miss: string prefixes, embedded zero bytes, tuple prefixes, and the
// int/float boundaries.
func TestKnownOrder(t *testing.T) {
	ordered := [][]any{
		{nil},
		{false},
		{true},
		{int64(math.MinInt64)},
		{int64(-1)},
		{int64(0)},
		{int64(1)},
		{int64(math.MaxInt64)},
		{math.Inf(-1)},
		{-2.0},
		{-1.5},
		{0.0},
		{1.5},
		{math.Inf(1)},
		{[]byte{}},
		{[]byte{0x00}},
		{[]byte{0x01}},
		{""},
		{"a"},
		{"a", int64(1)}, // tuple prefix sorts first
		{"a", int64(2)},
		{"a\x00"},
		{"a\x00b"},
		{"a\x01"},
		{"ab"},
		{"b"},
	}
	for i := range len(ordered) - 1 {
		a, err := Encode(ordered[i]...)
		if err != nil {
			t.Fatal(err)
		}
		b, err := Encode(ordered[i+1]...)
		if err != nil {
			t.Fatal(err)
		}
		if bytes.Compare(a, b) >= 0 {
			t.Fatalf("encoding order violated: %v !< %v", ordered[i], ordered[i+1])
		}
		if Compare(ordered[i], ordered[i+1]) >= 0 {
			t.Fatalf("semantic order violated: %v !< %v", ordered[i], ordered[i+1])
		}
	}
}

// TestOrderProperty is the core invariant: for random tuples,
// bytes.Compare on encodings must equal Compare on the tuples.
func TestOrderProperty(t *testing.T) {
	rng := rand.New(rand.NewSource(7))
	tuples := make([][]any, 400)
	encs := make([][]byte, len(tuples))
	for i := range tuples {
		tuples[i] = randTuple(rng)
		enc, err := Encode(tuples[i]...)
		if err != nil {
			t.Fatalf("Encode(%v): %v", tuples[i], err)
		}
		encs[i] = enc

		out, err := Decode(enc)
		if err != nil {
			t.Fatalf("Decode(%v): %v", tuples[i], err)
		}
		if Compare(out, tuples[i]) != 0 {
			t.Fatalf("round trip changed order identity: %v vs %v", tuples[i], out)
		}
	}
	for i := range tuples {
		for j := range tuples {
			want := Compare(tuples[i], tuples[j])
			got := bytes.Compare(encs[i], encs[j])
			if sign(got) != sign(want) {
				t.Fatalf("order mismatch: Compare(%v, %v)=%d but bytes=%d",
					tuples[i], tuples[j], want, got)
			}
		}
	}
}

func sign(n int) int {
	switch {
	case n < 0:
		return -1
	case n > 0:
		return 1
	}
	return 0
}

func randTuple(rng *rand.Rand) []any {
	vals := make([]any, 1+rng.Intn(4))
	for i := range vals {
		vals[i] = randValue(rng)
	}
	return vals
}

func randValue(rng *rand.Rand) any {
	switch rng.Intn(6) {
	case 0:
		return nil
	case 1:
		return rng.Intn(2) == 0
	case 2:
		switch rng.Intn(4) {
		case 0:
			return int64(math.MinInt64)
		case 1:
			return int64(math.MaxInt64)
		default:
			return rng.Int63() - rng.Int63()
		}
	case 3:
		switch rng.Intn(5) {
		case 0:
			return math.Inf(1)
		case 1:
			return math.Inf(-1)
		case 2:
			return 0.0
		default:
			return (rng.Float64() - 0.5) * math.Pow(10, float64(rng.Intn(40)-20))
		}
	case 4:
		return string(randBytes(rng))
	default:
		return randBytes(rng)
	}
}

// randBytes skews toward 0x00, 0x01, and 0xFF — the bytes the escape
// scheme and PrefixEnd care about.
func randBytes(rng *rand.Rand) []byte {
	b := make([]byte, rng.Intn(6))
	for i := range b {
		switch rng.Intn(4) {
		case 0:
			b[i] = 0x00
		case 1:
			b[i] = 0x01
		case 2:
			b[i] = 0xFF
		default:
			b[i] = byte(rng.Intn(256))
		}
	}
	return b
}

// TestDescOrderProperty: descending encodings reverse byte order and
// round-trip through DecodeOne.
func TestDescOrderProperty(t *testing.T) {
	rng := rand.New(rand.NewSource(11))
	vals := make([]any, 300)
	encs := make([][]byte, len(vals))
	for i := range vals {
		vals[i] = randValue(rng)
		enc, err := AppendDesc(nil, vals[i])
		if err != nil {
			t.Fatalf("AppendDesc(%v): %v", vals[i], err)
		}
		encs[i] = enc

		out, rest, err := DecodeOne(enc, true)
		if err != nil {
			t.Fatalf("DecodeOne(desc %v): %v", vals[i], err)
		}
		if len(rest) != 0 {
			t.Fatalf("DecodeOne(desc %v) left %d bytes", vals[i], len(rest))
		}
		if Compare([]any{out}, []any{vals[i]}) != 0 {
			t.Fatalf("desc round trip changed value: %v vs %v", vals[i], out)
		}
	}
	for i := range vals {
		for j := range vals {
			want := Compare([]any{vals[i]}, []any{vals[j]})
			got := bytes.Compare(encs[i], encs[j])
			if sign(got) != -sign(want) {
				t.Fatalf("desc order not reversed: Compare(%v, %v)=%d but bytes=%d",
					vals[i], vals[j], want, got)
			}
		}
	}
}

// TestMixedDirections: ascending and descending elements interleave in
// one key; each element decodes with its own direction, and the key
// orders by the leading element's direction.
func TestMixedDirections(t *testing.T) {
	key := func(a string, b int64) []byte {
		buf, err := Append(nil, a)
		if err != nil {
			t.Fatal(err)
		}
		if buf, err = AppendDesc(buf, b); err != nil {
			t.Fatal(err)
		}
		return buf
	}
	k1 := key("acme", 10)
	k2 := key("acme", 2)
	k3 := key("beta", 1)
	if !(bytes.Compare(k1, k2) < 0 && bytes.Compare(k2, k3) < 0) {
		t.Fatalf("mixed-direction order wrong: % x, % x, % x", k1, k2, k3)
	}
	a, rest, err := DecodeOne(k1, false)
	if err != nil {
		t.Fatal(err)
	}
	b, rest, err := DecodeOne(rest, true)
	if err != nil {
		t.Fatal(err)
	}
	if a != "acme" || b != int64(10) || len(rest) != 0 {
		t.Fatalf("mixed decode: %v %v rest=%d", a, b, len(rest))
	}
}

func TestDescNullsLast(t *testing.T) {
	null, _ := AppendDesc(nil, nil)
	max, _ := AppendDesc(nil, "zzz")
	if bytes.Compare(null, max) <= 0 {
		t.Fatal("descending NULL does not sort after values")
	}
}

func TestDecodeOneEmpty(t *testing.T) {
	if _, _, err := DecodeOne(nil, false); err == nil {
		t.Fatal("DecodeOne on empty input succeeded")
	}
}

func TestDecodeCorrupt(t *testing.T) {
	for _, data := range [][]byte{
		{tagInt, 0x01},               // truncated int
		{tagFloat},                   // truncated float
		{tagString, 'a'},             // unterminated string
		{tagString, 'a', 0x00},       // dangling escape
		{tagString, 'a', 0x00, 0x77}, // invalid escape
		{0x7F},                       // unknown tag
	} {
		if _, err := Decode(data); err == nil {
			t.Fatalf("Decode(% x) succeeded on corrupt input", data)
		}
	}
}

func TestPrefixEnd(t *testing.T) {
	cases := []struct{ in, want []byte }{
		{[]byte{0x01}, []byte{0x02}},
		{[]byte{0x01, 0xFF}, []byte{0x02}},
		{[]byte{0xFF, 0xFF}, nil},
		{[]byte{0x0A, 0x00}, []byte{0x0A, 0x01}},
	}
	for _, c := range cases {
		if got := PrefixEnd(c.in); !bytes.Equal(got, c.want) {
			t.Fatalf("PrefixEnd(% x) = % x; want % x", c.in, got, c.want)
		}
	}
	// Every string with the prefix is < PrefixEnd(prefix).
	p := []byte{0x03, 0xFF}
	end := PrefixEnd(p)
	for _, ext := range [][]byte{{}, {0x00}, {0xFF, 0xFF}} {
		k := append(bytes.Clone(p), ext...)
		if bytes.Compare(k, end) >= 0 {
			t.Fatalf("key % x not below prefix end % x", k, end)
		}
	}
}

// Skip passes over one element of every kind without decoding it, and
// strings decode the same with and without escapes and in both
// directions (deep-look D-39's one-allocation string path).
func TestSkipAndStrings(t *testing.T) {
	vals := []any{nil, true, false, int64(-9), 3.5, "", "plain", "esc\x00aped\x00", []byte{0, 1, 0}}
	enc, err := Encode(vals...)
	if err != nil {
		t.Fatal(err)
	}
	rest := enc
	for i := range vals {
		if rest, err = Skip(rest); err != nil {
			t.Fatalf("skip %d: %v", i, err)
		}
	}
	if len(rest) != 0 {
		t.Fatalf("%d bytes left after skipping every element", len(rest))
	}
	if _, err := Skip(nil); err == nil {
		t.Fatal("Skip of empty input succeeded")
	}
	for _, s := range []string{"", "plain", "esc\x00aped\x00", "\x00\x00"} {
		for _, desc := range []bool{false, true} {
			var b []byte
			if desc {
				b, err = AppendDesc(nil, s)
			} else {
				b, err = Append(nil, s)
			}
			if err != nil {
				t.Fatal(err)
			}
			v, rest, err := DecodeOne(b, desc)
			if err != nil || v != s || len(rest) != 0 {
				t.Fatalf("DecodeOne(%q, desc=%v) = %q, %d left, %v", s, desc, v, len(rest), err)
			}
		}
	}
	plain, _ := Encode("a plain string value")
	if n := testing.AllocsPerRun(100, func() { DecodeOne(plain, false) }); n > 2 { //nolint:errcheck
		t.Fatalf("string decode allocates %v times, want <= 2 (string + interface box)", n)
	}
}

// TestDecimalForms pins the two decimal forms: keys collapse the scale
// (1.0 and 1.00 are one key, as a unique index needs), stored values
// keep it, and both order numerically in either direction.
func TestDecimalForms(t *testing.T) {
	m := decimal.MustParse
	k1, _ := Encode(m("1.0"))
	k2, _ := Encode(m("1.00"))
	k3, _ := Encode(m("1"))
	if !bytes.Equal(k1, k2) || !bytes.Equal(k1, k3) {
		t.Fatalf("equal decimals must share a key: % x / % x / % x", k1, k2, k3)
	}
	for _, in := range []string{"1.50", "0.00", "-0.050", "123456789012345678901234567890.123400", "1e3", "-7"} {
		enc, err := AppendValue(nil, int64(3), m(in))
		if err != nil {
			t.Fatal(err)
		}
		vals, err := Decode(enc)
		if err != nil {
			t.Fatal(err)
		}
		if got := vals[1].(decimal.Decimal).String(); got != m(in).String() {
			t.Errorf("stored %s read back as %s", m(in), got)
		}
		if rest, err := Skip(enc[9:]); err != nil || len(rest) != 0 {
			t.Errorf("Skip over %s: rest %d, err %v", in, len(rest), err)
		}
		// Key decode is the normalized value.
		key, _ := Encode(m(in))
		kv, _ := Decode(key)
		if got, want := kv[0].(decimal.Decimal).String(), m(in).Normalize().String(); got != want {
			t.Errorf("key of %s decodes as %s, want %s", in, got, want)
		}
	}
	sorted := []string{"-1e40", "-100", "-99.99", "-1.1", "-1", "-0.5", "-0.05", "-0.0005", "0",
		"0.0005", "0.05", "0.5", "0.51", "1", "1.000001", "1.1", "9", "10", "99.99", "100", "1e40"}
	for i := 1; i < len(sorted); i++ {
		a, _ := Encode(m(sorted[i-1]))
		b, _ := Encode(m(sorted[i]))
		if bytes.Compare(a, b) >= 0 {
			t.Errorf("key(%s) should sort below key(%s)", sorted[i-1], sorted[i])
		}
		da, _ := AppendDesc(nil, m(sorted[i-1]))
		db, _ := AppendDesc(nil, m(sorted[i]))
		if bytes.Compare(da, db) <= 0 {
			t.Errorf("desc key(%s) should sort above desc key(%s)", sorted[i-1], sorted[i])
		}
		if v, _, err := DecodeOne(db, true); err != nil || v.(decimal.Decimal).Cmp(m(sorted[i])) != 0 {
			t.Errorf("desc round trip of %s: %v, %v", sorted[i], v, err)
		}
	}
}

// TestDecimalSpecials (N-051): NaN and ±Infinity encode as their class
// byte alone, in Postgres's order (-Infinity < numbers < +Infinity <
// NaN) ascending and descending, one key per value, and both the key
// and the stored form read back as the same value.
func TestDecimalSpecials(t *testing.T) {
	m := decimal.MustParse
	nan, pinf, ninf := decimal.NaN(), decimal.Inf(1), decimal.Inf(-1)
	sorted := []decimal.Decimal{ninf, m("-1e40"), m("-1"), m("0"), m("0.5"), m("1e40"), pinf, nan}
	for i := 1; i < len(sorted); i++ {
		a, _ := Encode(sorted[i-1])
		b, _ := Encode(sorted[i])
		if bytes.Compare(a, b) >= 0 {
			t.Errorf("key(%s) should sort below key(%s)", sorted[i-1], sorted[i])
		}
		if Compare([]any{sorted[i-1]}, []any{sorted[i]}) >= 0 {
			t.Errorf("Compare(%s, %s) should be < 0", sorted[i-1], sorted[i])
		}
		da, _ := AppendDesc(nil, sorted[i-1])
		db, _ := AppendDesc(nil, sorted[i])
		if bytes.Compare(da, db) <= 0 {
			t.Errorf("desc key(%s) should sort above desc key(%s)", sorted[i-1], sorted[i])
		}
	}
	for _, d := range []decimal.Decimal{nan, pinf, ninf} {
		key, err := Encode(d)
		if err != nil || len(key) != 2 {
			t.Fatalf("key of %s = % x, %v (want tag + class)", d, key, err)
		}
		// Every special value is one key: a unique index holds one NaN.
		again, _ := Encode(m(d.String()))
		if !bytes.Equal(key, again) {
			t.Errorf("%s encodes two ways: % x / % x", d, key, again)
		}
		for _, enc := range [][]byte{key, mustAppendValue(t, d)} {
			vals, err := Decode(append(enc, 0x01)) // a NULL after it: the element must end where it should
			if err != nil || len(vals) != 2 || vals[0].(decimal.Decimal) != d || vals[1] != nil {
				t.Errorf("decode of %s (% x): %v, %v", d, enc, vals, err)
			}
			if rest, err := Skip(enc); err != nil || len(rest) != 0 {
				t.Errorf("Skip over %s: rest %d, err %v", d, len(rest), err)
			}
		}
		desc, _ := AppendDesc(nil, d)
		if v, rest, err := DecodeOne(desc, true); err != nil || len(rest) != 0 || v.(decimal.Decimal) != d {
			t.Errorf("desc round trip of %s: %v, %v", d, v, err)
		}
	}
	// A special value's stored form carries scale 0, like any value's.
	if enc := mustAppendValue(t, nan); !bytes.Equal(enc, []byte{tagDecimalScaled, decNaN, 0, 0}) {
		t.Errorf("stored NaN = % x", enc)
	}
	// Class bytes past NaN are still refused.
	if _, err := Decode([]byte{tagDecimal, decNaN + 1}); err == nil {
		t.Error("class 0x06 must be refused")
	}
}

func mustAppendValue(t *testing.T, v any) []byte {
	t.Helper()
	enc, err := AppendValue(nil, v)
	if err != nil {
		t.Fatal(err)
	}
	return enc
}

// TestIntervalForms pins N-053's two interval forms: a key encodes the
// span, so equal spans written with different fields are one key and
// keys order by span; a stored value keeps the fields; both decode to
// interval.Interval, and a key re-encodes to itself.
func TestIntervalForms(t *testing.T) {
	mon := interval.Interval{Months: 1}
	days := interval.Interval{Days: 30}
	hours := interval.Interval{Micros: 720 * 3_600_000_000}
	k1, _ := Encode(mon)
	k2, _ := Encode(days)
	k3, _ := Encode(hours)
	if !bytes.Equal(k1, k2) || !bytes.Equal(k2, k3) {
		t.Fatalf("equal spans encode differently:\n% x\n% x\n% x", k1, k2, k3)
	}
	v1, _ := AppendValue(nil, mon)
	v2, _ := AppendValue(nil, days)
	if bytes.Equal(v1, v2) {
		t.Fatal("stored forms of 1 mon and 30 days are identical")
	}
	got, err := Decode(v1)
	if err != nil || got[0] != mon {
		t.Fatalf("stored form round trip: %v %v", got, err)
	}
	// A key decodes to the justified fields of its span.
	got, err = Decode(k3)
	if err != nil || got[0] != mon {
		t.Fatalf("key decode: %#v %v, want %#v", got, err, mon)
	}
	// Span order: -1 day < -1 µs < 0 < 23:59:59 < 1 day < 1 mon - 1 µs < 1 mon.
	ordered := []interval.Interval{
		{Days: -1}, {Micros: -1}, {}, {Micros: 86_399_000_000}, {Days: 1},
		{Months: 1, Micros: -1}, {Months: 1},
	}
	for i := 1; i < len(ordered); i++ {
		a, _ := Encode(ordered[i-1])
		b, _ := Encode(ordered[i])
		if bytes.Compare(a, b) >= 0 {
			t.Errorf("%v does not sort before %v", ordered[i-1], ordered[i])
		}
		da, _ := AppendDesc(nil, ordered[i-1])
		db, _ := AppendDesc(nil, ordered[i])
		if bytes.Compare(da, db) <= 0 {
			t.Errorf("desc: %v does not sort after %v", ordered[i-1], ordered[i])
		}
	}
	// Skip walks both forms.
	both := append(append([]byte(nil), k1...), v1...)
	rest, err := Skip(both)
	if err != nil || !bytes.Equal(rest, v1) {
		t.Fatalf("skip key form: %v", err)
	}
	if rest, err = Skip(rest); err != nil || len(rest) != 0 {
		t.Fatalf("skip value form: %v", err)
	}
}

// TestIntervalInfinityKeys pins N-069: the infinite intervals need no
// key form of their own. Their spans are the two extremes, so their keys
// sort below and above every finite interval (and the other way round
// in a DESC index), and a key decodes back to the infinity field for
// field — an index entry's primary key is decoded and re-encoded to
// find its row, so anything else would lose the row.
func TestIntervalInfinityKeys(t *testing.T) {
	ordered := []interval.Interval{
		interval.NegInfinity,
		{Months: math.MinInt32, Days: math.MinInt32, Micros: math.MinInt64 + 1}, // the most negative finite interval
		{Days: -1}, {}, {Months: 1},
		{Months: math.MaxInt32, Days: math.MaxInt32, Micros: math.MaxInt64 - 1}, // the largest finite one
		interval.Infinity,
	}
	for i := 1; i < len(ordered); i++ {
		a, _ := Encode(ordered[i-1])
		b, _ := Encode(ordered[i])
		if bytes.Compare(a, b) >= 0 {
			t.Errorf("key of %#v does not sort before %#v", ordered[i-1], ordered[i])
		}
		da, _ := AppendDesc(nil, ordered[i-1])
		db, _ := AppendDesc(nil, ordered[i])
		if bytes.Compare(da, db) <= 0 {
			t.Errorf("desc key of %#v does not sort after %#v", ordered[i-1], ordered[i])
		}
	}
	for _, inf := range []interval.Interval{interval.Infinity, interval.NegInfinity} {
		k, err := Encode(inf)
		if err != nil {
			t.Fatal(err)
		}
		got, err := Decode(k)
		if err != nil || got[0] != inf {
			t.Errorf("key round trip of %v: %#v %v", inf, got, err)
		}
		v, _ := AppendValue(nil, inf)
		if got, err = Decode(v); err != nil || got[0] != inf {
			t.Errorf("stored round trip of %v: %#v %v", inf, got, err)
		}
	}
}

// TestCITextForms pins N-053's citext forms: a key holds the lowercase
// text, so values equal ignoring case are one key and keys order as the
// values compare; a stored value keeps the case; both decode to
// citext.Text.
func TestCITextForms(t *testing.T) {
	k1, _ := Encode(citext.Text("Hello"))
	k2, _ := Encode(citext.Text("hELLO"))
	if !bytes.Equal(k1, k2) {
		t.Fatalf("equal citexts encode differently:\n% x\n% x", k1, k2)
	}
	v, _ := AppendValue(nil, citext.Text("Hello"))
	got, err := Decode(v)
	if err != nil || got[0] != citext.Text("Hello") {
		t.Fatalf("stored form round trip: %v %v", got, err)
	}
	if got, err = Decode(k1); err != nil || got[0] != citext.Text("hello") {
		t.Fatalf("key decode: %v %v", got, err)
	}
	ordered := []citext.Text{"", "a", "B", "c", "D\x00", "d\x01"}
	for i := 1; i < len(ordered); i++ {
		a, _ := Encode(ordered[i-1])
		b, _ := Encode(ordered[i])
		if bytes.Compare(a, b) >= 0 {
			t.Errorf("%q does not sort before %q", ordered[i-1], ordered[i])
		}
	}
	rest, err := Skip(append(k1, v...))
	if err != nil || !bytes.Equal(rest, v) {
		t.Fatalf("skip key form: %v", err)
	}
}

// TestJSONBForms pins N-099's jsonb forms: a key holds the document
// with its numbers in one spelling per value, so documents equal as
// jsonb are one key and keys order as Doc.Cmp does; a stored value
// keeps the numbers as written. Both are tagString, byte for byte what
// a plain string of the same text encodes to, which is what keeps jsonb
// written before N-099 readable. DecodeOneJSONB reads either as a Doc.
func TestJSONBForms(t *testing.T) {
	k1, _ := Encode(jsonb.Doc(`{"a":[1.50,1e3]}`))
	k2, _ := Encode(jsonb.Doc(`{"a":[1.5,1000]}`))
	if !bytes.Equal(k1, k2) {
		t.Fatalf("equal jsonb documents encode differently:\n% x\n% x", k1, k2)
	}
	if ks, _ := Encode(`{"a":[1.5,1000]}`); !bytes.Equal(k1, ks) {
		t.Fatalf("a jsonb key is not the string encoding of its Key:\n% x\n% x", k1, ks)
	}
	v, _ := AppendValue(nil, jsonb.Doc(`{"a":[1.50,1e3]}`))
	if vs, _ := AppendValue(nil, `{"a":[1.50,1e3]}`); !bytes.Equal(v, vs) {
		t.Fatalf("a stored jsonb is not the string encoding of its text:\n% x\n% x", v, vs)
	}
	got, rest, err := DecodeOneJSONB(v, false)
	if err != nil || len(rest) != 0 || got != jsonb.Doc(`{"a":[1.50,1e3]}`) {
		t.Fatalf("stored form round trip: %#v %v", got, err)
	}
	if got, _, err = DecodeOneJSONB(k1, false); err != nil || got != jsonb.Doc(`{"a":[1.5,1000]}`) {
		t.Fatalf("key decode: %#v %v", got, err)
	}
	d, _ := AppendDesc(nil, jsonb.Doc(`1.0`))
	if got, _, err = DecodeOneJSONB(d, true); err != nil || got != jsonb.Doc(`1`) {
		t.Fatalf("descending key decode: %#v %v", got, err)
	}
	null, _ := Encode(nil)
	if got, _, err = DecodeOneJSONB(null, false); err != nil || got != nil {
		t.Fatalf("NULL decode: %#v %v", got, err)
	}
	ordered := []jsonb.Doc{`"a"`, `-1`, `0`, `1.5`, `10`, `2`, `[1]`, `{"a":1}`}
	for i := 1; i < len(ordered); i++ {
		a, _ := Encode(ordered[i-1])
		b, _ := Encode(ordered[i])
		if bytes.Compare(a, b) >= 0 || Compare([]any{ordered[i-1]}, []any{ordered[i]}) >= 0 {
			t.Errorf("%s does not sort before %s", ordered[i-1], ordered[i])
		}
	}
	if Compare([]any{jsonb.Doc(`1.0`)}, []any{jsonb.Doc(`1`)}) != 0 {
		t.Error("1.0 and 1 compare unequal")
	}
}

// TestDecimalEncodeNoAlloc (N-059): encoding a small-form decimal, as a
// key or a stored value, allocates nothing beyond the caller's buffer.
// Its mantissa digits used to be a string per value, which every GROUP
// BY, DISTINCT and hash-join key on a numeric column paid for.
func TestDecimalEncodeNoAlloc(t *testing.T) {
	vals := []any{decimal.MustParse("900.47"), decimal.MustParse("-0.05"), decimal.MustParse("-922337203685477580.7")}
	buf := make([]byte, 0, 128)
	for name, enc := range map[string]func([]byte, ...any) ([]byte, error){
		"Append": Append, "AppendValue": AppendValue, "AppendDesc": AppendDesc,
	} {
		if n := testing.AllocsPerRun(100, func() { buf, _ = enc(buf[:0], vals...) }); n != 0 {
			t.Errorf("%s allocated %v times per run", name, n)
		}
	}
}

// TestDecimalMaxScaleOddDigits (NP-01): valid decimals at MaxScale (16383)
// with an odd mantissa length carry a trailing zero pad digit in their final
// base-100 pair. scanDecimal must subtract that pad digit instead of rejecting
// them as out of range on Decode or Skip.
func TestDecimalMaxScaleOddDigits(t *testing.T) {
	cases := []string{
		"1e-16383",
		"-1e-16383",
		"5e-16383",
		"123e-16383",
		"-123e-16383",
		"12e-16383",
	}
	for _, s := range cases {
		d := decimal.MustParse(s)

		enc, err := Encode(d)
		if err != nil {
			t.Fatalf("Encode(%s): %v", s, err)
		}
		got, err := Decode(enc)
		if err != nil {
			t.Fatalf("Decode(Encode(%s)): %v", s, err)
		}
		if len(got) != 1 || got[0].(decimal.Decimal).Cmp(d) != 0 {
			t.Fatalf("key round-trip %s: got %v", s, got)
		}
		if rest, err := Skip(enc); err != nil || len(rest) != 0 {
			t.Fatalf("Skip(Encode(%s)): rest=%d err=%v", s, len(rest), err)
		}

		val, err := AppendValue(nil, d)
		if err != nil {
			t.Fatalf("AppendValue(%s): %v", s, err)
		}
		gotV, err := Decode(val)
		if err != nil {
			t.Fatalf("Decode(AppendValue(%s)): %v", s, err)
		}
		if len(gotV) != 1 || gotV[0].(decimal.Decimal).String() != d.String() {
			t.Fatalf("value round-trip %s: got %v", s, gotV)
		}
		if rest, err := Skip(val); err != nil || len(rest) != 0 {
			t.Fatalf("Skip(AppendValue(%s)): rest=%d err=%v", s, len(rest), err)
		}

		desc, err := AppendDesc(nil, d)
		if err != nil {
			t.Fatalf("AppendDesc(%s): %v", s, err)
		}
		gotD, restD, err := DecodeOne(desc, true)
		if err != nil || len(restD) != 0 || gotD.(decimal.Decimal).Cmp(d) != 0 {
			t.Fatalf("desc round-trip %s: got=%v rest=%d err=%v", s, gotD, len(restD), err)
		}
	}
}

// TestSkipOneMatchesDecodeOne (NP-37): SkipOne passes over exactly the
// element DecodeOne decodes, in either direction, for every type and
// both forms (key and stored), and allocates nothing doing it. Index
// entry resolution relies on both: it skips the indexed columns with
// SkipOne and then copies the remaining bytes as the row's primary key,
// so stopping one byte early or late would build the wrong row key.
//
// AppendDesc only writes key forms; the stored forms (scaled decimal,
// interval fields, citext as written) are inverted by hand to cover the
// masked branches of every body scanner too.
func TestSkipOneMatchesDecodeOne(t *testing.T) {
	vals := []any{
		nil, true, false,
		int64(0), int64(-1), int64(math.MaxInt64), int64(math.MinInt64),
		0.0, -1.5, math.Inf(1), math.Inf(-1), math.NaN(),
		"", "plain", "esc\x00aped\x00", "\x00\x00",
		[]byte{}, []byte{0x00, 0xFF, 0x00}, []byte{0xFF},
		decimal.MustParse("0"), decimal.MustParse("-12.50"), decimal.MustParse("1e30"),
		decimal.MustParse("0.000123"), decimal.NaN(), decimal.Inf(1), decimal.Inf(-1),
		interval.Interval{Months: 1}, interval.Interval{Months: -1, Days: 2, Micros: -3},
		citext.Text("ABC"), citext.Text("a\x00B"), citext.Text(""),
		jsonb.Doc(`{"a":1.50}`), jsonb.Doc(`[1e3,-0]`),
	}
	// A trailing sentinel element proves the skip stops at the element's
	// end and not at the end of the buffer.
	sentinel, err := Encode(int64(42))
	if err != nil {
		t.Fatal(err)
	}
	invert := func(b []byte) []byte {
		out := make([]byte, len(b))
		for i, c := range b {
			out[i] = c ^ 0xFF
		}
		return out
	}
	for _, v := range vals {
		key, err := Append(nil, v)
		if err != nil {
			t.Fatalf("Append(%#v): %v", v, err)
		}
		keyDesc, err := AppendDesc(nil, v)
		if err != nil {
			t.Fatalf("AppendDesc(%#v): %v", v, err)
		}
		stored, err := AppendValue(nil, v)
		if err != nil {
			t.Fatalf("AppendValue(%#v): %v", v, err)
		}
		for _, c := range []struct {
			form string
			enc  []byte
			desc bool
		}{
			{"key", key, false},
			{"key desc", keyDesc, true},
			{"stored", stored, false},
			{"stored inverted", invert(stored), true},
		} {
			data := append(bytes.Clone(c.enc), sentinel...)
			_, wantRest, err := DecodeOne(data, c.desc)
			if err != nil {
				t.Fatalf("DecodeOne(%s %#v): %v", c.form, v, err)
			}
			gotRest, err := SkipOne(data, c.desc)
			if err != nil {
				t.Fatalf("SkipOne(%s %#v): %v", c.form, v, err)
			}
			if len(gotRest) != len(wantRest) || !bytes.Equal(gotRest, sentinel) {
				t.Fatalf("SkipOne(%s %#v) left %d bytes, DecodeOne %d (want the %d-byte sentinel)",
					c.form, v, len(gotRest), len(wantRest), len(sentinel))
			}
			if !c.desc {
				// Skip is SkipOne ascending.
				if r, err := Skip(data); err != nil || len(r) != len(gotRest) {
					t.Fatalf("Skip(%s %#v) left %d bytes (err %v), SkipOne %d", c.form, v, len(r), err, len(gotRest))
				}
			}
			if n := testing.AllocsPerRun(20, func() { SkipOne(data, c.desc) }); n != 0 { //nolint:errcheck
				t.Fatalf("SkipOne(%s %#v) allocated %v times per run", c.form, v, n)
			}
		}
	}
	// Malformed input is an error in both directions, never a panic.
	for _, bad := range [][]byte{nil, {tagInt, 0x01}, {tagString, 'a'}, {tagString, 'a', 0x00, 0x77}, {0x7F}, {tagDecimal}} {
		for _, desc := range []bool{false, true} {
			in := bad
			if desc {
				in = invert(bad)
			}
			if _, err := SkipOne(in, desc); err == nil {
				t.Fatalf("SkipOne(% x, desc=%v) accepted malformed input", in, desc)
			}
		}
	}
}

// oldAppendCanonical is the encoder for the canonical element types as it
// was before NP-38 — normalize's boxing detour, the float rules, and the
// byte-at-a-time escaping, copied as they were — kept as the reference
// the rewritten fast paths must match byte for byte. Persistent keys
// depend on it: an index or primary key written by an earlier version
// must be found by the same bytes now.
func oldAppendCanonical(buf []byte, mask byte, v any, keepNegZero bool) []byte {
	esc := func(buf []byte, s []byte) []byte {
		for _, c := range s {
			if c == escByte {
				buf = append(buf, escByte^mask, escaped00^mask)
			} else {
				buf = append(buf, c^mask)
			}
		}
		return append(buf, escByte^mask, terminator^mask)
	}
	u64 := func(buf []byte, u uint64) []byte {
		if mask != 0 {
			u = ^u
		}
		return binary.BigEndian.AppendUint64(buf, u)
	}
	if f, ok := v.(float64); ok {
		switch {
		case keepNegZero && f == 0:
		case math.IsNaN(f):
			f = math.Float64frombits(0x7FF8000000000000)
		case f == 0:
			f = 0.0
		}
		v = f
	}
	switch t := v.(type) {
	case nil:
		return append(buf, tagNull^mask)
	case bool:
		if t {
			return append(buf, tagTrue^mask)
		}
		return append(buf, tagFalse^mask)
	case int64:
		return u64(append(buf, tagInt^mask), uint64(t)^(1<<63))
	case float64:
		bits := math.Float64bits(t)
		if bits&(1<<63) != 0 {
			bits = ^bits
		} else {
			bits |= 1 << 63
		}
		return u64(append(buf, tagFloat^mask), bits)
	case []byte:
		return esc(append(buf, tagBytes^mask), t)
	case string:
		return esc(append(buf, tagString^mask), []byte(t))
	}
	panic(fmt.Sprintf("oldAppendCanonical: %T", v))
}

// TestNP38AppendMatchesOldEncoding: the type-switch fast path in
// appendVals, canonFloat, and the split escaping (fast copy, string
// variant, generic slow loop) write exactly the bytes the old encoder
// did, for every canonical type in all three modes (key, stored value,
// descending key) — including -0, NaNs of any sign and payload, and
// strings with escapes in every position.
func TestNP38AppendMatchesOldEncoding(t *testing.T) {
	rng := rand.New(rand.NewSource(38))
	vals := []any{
		nil, true, false,
		int64(0), int64(255), int64(256), int64(-1), int64(math.MaxInt64), int64(math.MinInt64),
		0.0, math.Copysign(0, -1), 1.5, -1.5, math.Inf(1), math.Inf(-1), math.SmallestNonzeroFloat64,
		math.NaN(), math.Float64frombits(0xFFF8000000000001), math.Float64frombits(0x7FF0000000000001),
		"", "plain", "\x00", "\x00\x00", "a\x00b\x00", "\xff\x01\x00", strings.Repeat("long text ", 10),
		[]byte{}, []byte{0}, []byte{0xFF, 0x00, 0x01}, []byte(strings.Repeat("\x00z", 40)),
	}
	for range 200 {
		b := make([]byte, rng.Intn(40))
		for i := range b {
			b[i] = []byte{0x00, 0x01, 0xFF, 'a'}[rng.Intn(4)]
		}
		vals = append(vals, b, string(b), rng.Int63()-rng.Int63(), rng.NormFloat64())
	}
	modes := []struct {
		name string
		enc  func([]byte, ...any) ([]byte, error)
		mask byte
		keep bool
	}{
		{"Append", Append, 0x00, false},
		{"AppendValue", AppendValue, 0x00, true},
		{"AppendDesc", AppendDesc, 0xFF, false},
	}
	for _, m := range modes {
		for _, v := range vals {
			got, err := m.enc([]byte("prefix"), v)
			if err != nil {
				t.Fatalf("%s(%#v): %v", m.name, v, err)
			}
			want := oldAppendCanonical([]byte("prefix"), m.mask, v, m.keep)
			if !bytes.Equal(got, want) {
				t.Fatalf("%s(%#v):\n got % x\nwant % x", m.name, v, got, want)
			}
		}
	}
	// The non-canonical inputs still normalize (they take the default
	// arm): an int32 is the int64 key, a float32 the float64 one.
	for _, pair := range [][2]any{{int32(-7), int64(-7)}, {uint16(9), int64(9)}, {float32(2.5), 2.5}} {
		a, _ := Append(nil, pair[0])
		b, _ := Append(nil, pair[1])
		if !bytes.Equal(a, b) {
			t.Fatalf("Append(%T %v) = % x, Append(%T %v) = % x", pair[0], pair[0], a, pair[1], pair[1], b)
		}
	}
}

// TestNP38EncodeNoAlloc: encoding canonical values into a buffer with
// room allocates nothing — no float boxing (normalizeFloat's old
// interface result) and no copy of a long string (a []byte(str)
// conversion the compiler could not elide once escaping called an
// assembly routine; appendEscapedString takes the string itself).
func TestNP38EncodeNoAlloc(t *testing.T) {
	long := strings.Repeat("a string well over thirty-two bytes ", 3)
	vals := []any{nil, true, int64(123456), 3.25, math.Copysign(0, -1), math.NaN(), long, []byte(long),
		"with\x00escape", citext.Text("already lower"), jsonb.Doc(`{"a":1}`)}
	buf := make([]byte, 0, 4096)
	for name, enc := range map[string]func([]byte, ...any) ([]byte, error){
		"Append": Append, "AppendValue": AppendValue, "AppendDesc": AppendDesc,
	} {
		if n := testing.AllocsPerRun(100, func() { buf, _ = enc(buf[:0], vals...) }); n != 0 {
			t.Errorf("%s allocated %v times per run", name, n)
		}
	}
}

// scanEscapedRef is scanEscaped as it was before NP-38: one byte at a
// time. The vectorized rewrite must agree with it on every input.
func scanEscapedRef(data []byte, mask byte) (n, escapes, end int, ok bool) {
	esc := escByte ^ mask
	end = -1
scan:
	for i := 0; i < len(data); i++ {
		if data[i] != esc {
			n++
			continue
		}
		if i+1 >= len(data) {
			break
		}
		switch data[i+1] ^ mask {
		case escaped00:
			n++
			escapes++
			i++
		case terminator:
			end = i
			break scan
		default:
			return 0, 0, 0, false
		}
	}
	if end < 0 {
		return 0, 0, 0, false
	}
	return n, escapes, end, true
}

// TestNP38ScanEscapedMatchesReference: random inputs dense in the bytes
// that matter (0x00, 0x01, 0xFF), both directions — terminated,
// unterminated, dangling escape, invalid escape pair, and escapes at
// the edges all occur.
func TestNP38ScanEscapedMatchesReference(t *testing.T) {
	rng := rand.New(rand.NewSource(3838))
	alphabet := []byte{0x00, 0x01, 0xFF, 0xFE, 'x'}
	for range 20000 {
		data := make([]byte, rng.Intn(24))
		for i := range data {
			data[i] = alphabet[rng.Intn(len(alphabet))]
		}
		for _, mask := range []byte{0x00, 0xFF} {
			n, esc, end, err := scanEscaped(data, mask)
			rn, resc, rend, rok := scanEscapedRef(data, mask)
			if (err == nil) != rok || n != rn || esc != resc || end != rend {
				t.Fatalf("scanEscaped(% x, mask %#x) = (%d, %d, %d, %v), reference (%d, %d, %d, ok=%v)",
					data, mask, n, esc, end, err, rn, resc, rend, rok)
			}
		}
	}
}

// TestNP38DecodeInt: DecodeInt reads exactly the ascending int element
// Append writes, and refuses anything else — another type, a
// descending int, a truncated body, empty input.
func TestNP38DecodeInt(t *testing.T) {
	for _, n := range []int64{0, 1, -1, 255, 256, math.MaxInt64, math.MinInt64} {
		enc, _ := Append(nil, n, "next")
		got, rest, err := DecodeInt(enc)
		if err != nil || got != n {
			t.Fatalf("DecodeInt(Append(%d)) = %d, %v", n, got, err)
		}
		if v, _, err := DecodeOne(rest, false); err != nil || v != "next" {
			t.Fatalf("DecodeInt(Append(%d)) left the wrong remainder: %v, %v", n, v, err)
		}
		if n := testing.AllocsPerRun(20, func() { DecodeInt(enc) }); n != 0 { //nolint:errcheck
			t.Fatalf("DecodeInt allocated %v times per run", n)
		}
	}
	descInt, _ := AppendDesc(nil, int64(5))
	str, _ := Append(nil, "5")
	for _, bad := range [][]byte{nil, {tagInt, 0x80}, descInt, str} {
		if _, _, err := DecodeInt(bad); err == nil {
			t.Fatalf("DecodeInt(% x) accepted a non-int element", bad)
		}
	}
}

// TestNP40AppendString: AppendString writes exactly what Append writes
// for a string, onto any existing buffer, without allocating when the
// buffer has room. The engine builds descriptor keys with it in a stack
// buffer, which relies on both.
func TestNP40AppendString(t *testing.T) {
	prefix := AppendInt(nil, 7)
	for _, s := range []string{"", "t", "with\x00nul", "\x00\x00", "\x01\xff", "ünï", strings.Repeat("x", 300)} {
		want, err := Append(bytes.Clone(prefix), s)
		if err != nil {
			t.Fatal(err)
		}
		if got := AppendString(bytes.Clone(prefix), s); !bytes.Equal(got, want) {
			t.Errorf("AppendString(%q) = %x, want %x", s, got, want)
		}
		vals, err := Decode(AppendString(nil, s))
		if err != nil || len(vals) != 1 || vals[0] != s {
			t.Errorf("Decode(AppendString(%q)) = %v, %v", s, vals, err)
		}
	}
	buf := make([]byte, 0, 64)
	if a := testing.AllocsPerRun(100, func() { buf = AppendString(buf[:0], "orders\x00x") }); a != 0 {
		t.Errorf("AppendString into a buffer with room: %v allocations, want 0", a)
	}
}

// TestNP42AppendFloat: AppendFloat writes exactly what Append writes for
// a float64 key (−0 collapsed, every NaN canonical), onto any existing
// buffer, without allocating when the buffer has room. Hash-join keys
// rely on both: a probe key must equal the build key Append would have
// produced, and the probe runs once per outer row.
func TestNP42AppendFloat(t *testing.T) {
	prefix := AppendInt(nil, 7)
	negNaN := math.Float64frombits(math.Float64bits(math.NaN()) | 1<<63)
	for _, f := range []float64{0, math.Copysign(0, -1), 1, -1, 1.5, -2.25, 1e300, -1e-300,
		math.MaxFloat64, math.SmallestNonzeroFloat64, math.Inf(1), math.Inf(-1), math.NaN(), negNaN, 1 << 53, -(1 << 63)} {
		want, err := Append(bytes.Clone(prefix), f)
		if err != nil {
			t.Fatal(err)
		}
		if got := AppendFloat(bytes.Clone(prefix), f); !bytes.Equal(got, want) {
			t.Errorf("AppendFloat(%v) = %x, want %x", f, got, want)
		}
	}
	// -0 and 0 are one key; so are two differently signed NaNs.
	if !bytes.Equal(AppendFloat(nil, math.Copysign(0, -1)), AppendFloat(nil, 0)) {
		t.Error("AppendFloat(-0) differs from AppendFloat(0)")
	}
	if !bytes.Equal(AppendFloat(nil, negNaN), AppendFloat(nil, math.NaN())) {
		t.Error("AppendFloat(-NaN) differs from AppendFloat(NaN)")
	}
	buf := make([]byte, 0, 64)
	f := 2.5
	if a := testing.AllocsPerRun(100, func() { buf = AppendFloat(buf[:0], f) }); a != 0 {
		t.Errorf("AppendFloat into a buffer with room: %v allocations, want 0", a)
	}
}
