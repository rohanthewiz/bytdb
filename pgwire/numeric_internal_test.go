package pgwire

import (
	"bytes"
	"encoding/binary"
	"encoding/hex"
	"math/big"
	"math/rand"
	"strings"
	"testing"

	"github.com/rohanthewiz/bytdb"
	"github.com/rohanthewiz/bytdb/decimal"
)

// TestNumericBinaryMatchesPostgres pins appendNumericBinary to Postgres
// 16's own numeric_send output (encode(numeric_send(v), 'hex')) and the
// decoder to reading it back with the scale intact.
func TestNumericBinaryMatchesPostgres(t *testing.T) {
	for in, want := range map[string]string{
		"1234567.89":                      "0003000100000002007b11d722c4",
		"0.0001":                          "0001ffff000000040001",
		"-0.5":                            "0001ffff400000011388",
		"10000":                           "00010001000000000001",
		"0":                               "0000000000000000",
		"0.00":                            "0000000000000002",
		"100000000000000000000":           "00010005000000000001",
		"1.50":                            "000200000000000200011388",
		"-12345678901234567890.123456789": "000800044000000904d2162e23340d801ed204d2162e2328",
		"0.000012340":                     "0001fffe0000000904d2",
		"9999.9999":                       "0002000000000004270f270f",
		"0.0000000001":                    "0001fffd0000000a0064",
	} {
		d, err := bytdb.ParseDecimal(in)
		if err != nil {
			t.Fatal(err)
		}
		if got := hex.EncodeToString(mustNumericBinary(nil, d)); got != want {
			t.Errorf("encode %s = %s, want %s", in, got, want)
		}
		if got := hex.EncodeToString(appendNumericBinaryRef(nil, d)); got != want {
			t.Errorf("reference encode %s = %s, want %s", in, got, want)
		}
		raw, _ := hex.DecodeString(want)
		back, err := decodeNumericBinary(raw)
		if err != nil || back.String() != d.String() {
			t.Errorf("decode %s = %v, %v", want, back, err)
		}
	}
}

// TestNumericBinaryRefusals: forged headers fail the parameter instead
// of allocating or panicking.
func TestNumericBinaryRefusals(t *testing.T) {
	for name, h := range map[string]string{
		"short":           "000100",
		"count mismatch":  "0002000000000000270f",
		"digit too big":   "0001000000000000ffff",
		"bad sign":        "0000000012340000",
		"scale too big":   "0000000000007fff",
		"negative ndigit": "ffff000000000000",
		// N-051: a special value's digits are ignored but still
		// checked, as numeric_recv checks them.
		"NaN, count mismatch": "00010000c0000000",
		"-Inf, digit too big": "00010000f0000000ffff",
		"+Inf, short":         "00000000d000",
	} {
		raw, _ := hex.DecodeString(h)
		if _, err := decodeNumericBinary(raw); err == nil {
			t.Errorf("%s: accepted % x", name, raw)
		}
	}
}

// TestNumericBinarySpecials (N-051): NaN and ±Infinity travel as a bare
// header with numeric_send's sign words, and read back from it, with or
// without (ignored) digits.
func TestNumericBinarySpecials(t *testing.T) {
	for _, c := range []struct {
		d    bytdb.Decimal
		wire string
	}{
		// Postgres 16's numeric_send bytes, dscale 32 on the infinities
		// included (encode(numeric_send('Infinity'::numeric), 'hex')).
		{decimal.NaN(), "00000000c0000000"},
		{decimal.Inf(1), "00000000d0000020"},
		{decimal.Inf(-1), "00000000f0000020"},
	} {
		if got := hex.EncodeToString(mustNumericBinary(nil, c.d)); got != c.wire {
			t.Errorf("%s encodes as %s, want %s", c.d, got, c.wire)
		}
		raw, _ := hex.DecodeString(c.wire)
		if d, err := decodeNumericBinary(raw); err != nil || d != c.d {
			t.Errorf("%s decodes as %s, %v", c.wire, d, err)
		}
		// Digits, weight and dscale are ignored for a special value.
		raw, _ = hex.DecodeString("0001" + "0003" + c.wire[8:12] + "0005" + "0007")
		if d, err := decodeNumericBinary(raw); err != nil || d != c.d {
			t.Errorf("%s with digits decodes as %s, %v", c.d, d, err)
		}
	}
}

// numericBenchValues are the values the encoder micro-benchmarks cycle
// through: numeric(15,2) amounts in the small form, a value below 1, an
// integer with trailing zero groups, and one wide coefficient.
var numericBenchValues = func() []bytdb.Decimal {
	var out []bytdb.Decimal
	for _, s := range []string{"1234567.89", "17.00", "0.05", "900.47", "10000", "0.0001", "-42.10", "12345678901234567890.123456789"} {
		out = append(out, decimal.MustParse(s))
	}
	return out
}()

// BenchmarkAppendNumericBinary is the per-value cost of numeric's binary
// result format (N-059), with the text form beside it.
func BenchmarkAppendNumericBinary(b *testing.B) {
	b.ReportAllocs()
	buf := make([]byte, 0, 64)
	for i := 0; b.Loop(); i++ {
		buf = mustNumericBinary(buf[:0], numericBenchValues[i%len(numericBenchValues)])
	}
}

func BenchmarkAppendNumericText(b *testing.B) {
	b.ReportAllocs()
	buf := make([]byte, 0, 64)
	for i := 0; b.Loop(); i++ {
		buf = numericBenchValues[i%len(numericBenchValues)].AppendText(buf[:0])
	}
}

// appendNumericBinaryRef is appendNumericBinary as it stood before
// N-059, kept as the oracle the rewrite is checked against: it builds
// the same groups from Coef's digit string with string padding, a
// different enough route that agreeing byte for byte means something.
// TestNumericBinaryMatchesPostgres pins both to Postgres's own bytes.
func appendNumericBinaryRef(dst []byte, d bytdb.Decimal) []byte {
	switch {
	case d.IsNaN():
		return appendNumericHeader(dst, 0, 0, numericNaN, 0)
	case d.IsInf(1):
		return appendNumericHeader(dst, 0, 0, numericPInf, infDscale)
	case d.IsInf(-1):
		return appendNumericHeader(dst, 0, 0, numericNInf, infDscale)
	}
	sign := uint16(numericPos)
	if d.Sign() < 0 {
		sign = numericNeg
	}
	scale := int(d.Scale())
	c := d.Coef()
	digits := c.Abs(c).Text(10)
	if d.IsZero() {
		return appendNumericHeader(dst, 0, 0, numericPos, uint16(scale))
	}
	// Split at the decimal point, then pad each side to whole groups:
	// the integer part on the left, the fraction on the right.
	intPart, frac := "", digits
	if len(digits) > scale {
		intPart, frac = digits[:len(digits)-scale], digits[len(digits)-scale:]
	} else {
		frac = strings.Repeat("0", scale-len(digits)) + digits
	}
	if r := len(intPart) % nbaseDigits; r != 0 {
		intPart = strings.Repeat("0", nbaseDigits-r) + intPart
	}
	if r := len(frac) % nbaseDigits; r != 0 {
		frac += strings.Repeat("0", nbaseDigits-r)
	}
	all := intPart + frac
	groups := make([]uint16, 0, len(all)/nbaseDigits)
	for i := 0; i < len(all); i += nbaseDigits {
		g := uint16(0)
		for _, c := range all[i : i+nbaseDigits] {
			g = g*10 + uint16(c-'0')
		}
		groups = append(groups, g)
	}
	weight := len(intPart)/nbaseDigits - 1
	// Drop leading zero groups (each moves the weight down one) and
	// trailing zero groups (dscale still says how many decimals show).
	for len(groups) > 0 && groups[0] == 0 {
		groups = groups[1:]
		weight--
	}
	for len(groups) > 0 && groups[len(groups)-1] == 0 {
		groups = groups[:len(groups)-1]
	}
	dst = appendNumericHeader(dst, len(groups), weight, sign, uint16(scale))
	for _, g := range groups {
		dst = binary.BigEndian.AppendUint16(dst, g)
	}
	return dst
}

// checkNumericBinary compares appendNumericBinary with the reference
// for d, appending after a prefix so the header patch's offset is
// exercised too, and checks the bytes decode back to d.
func checkNumericBinary(t *testing.T, d bytdb.Decimal) {
	t.Helper()
	prefix := []byte{0xAA, 0xBB, 0xCC}
	got := mustNumericBinary(append([]byte(nil), prefix...), d)
	want := appendNumericBinaryRef(append([]byte(nil), prefix...), d)
	if !bytes.Equal(got, want) {
		t.Fatalf("%s encodes as % x, reference % x", d, got, want)
	}
	back, err := decodeNumericBinary(got[len(prefix):])
	if err != nil || back.String() != d.String() {
		t.Fatalf("%s reads back as %s, %v", d, back, err)
	}
}

// TestNumericBinaryMatchesReference (N-059): the stack-buffer encoder
// against the original one, byte for byte. The values cover the group
// boundaries on both sides of the point (1 to 9 digits each side, so
// every padding remainder), interior and trailing zero groups, values
// below 1 with zero groups between the point and the first digit, the
// int64 edge where the coefficient goes wide, wide values of up to 60
// digits, and random coefficients at random scales.
func TestNumericBinaryMatchesReference(t *testing.T) {
	var cases []string
	for i := 1; i <= 9; i++ {
		for f := 0; f <= 9; f++ {
			s := strings.Repeat("7", i)
			if f > 0 {
				s += "." + strings.Repeat("3", f)
			}
			cases = append(cases, s, "-"+s, "0."+strings.Repeat("0", i)+strings.Repeat("5", f+1))
		}
	}
	cases = append(cases,
		"1", "10000", "100000000", "1.0000", "10000.0001", "100000000.00000001", "0.00010000",
		"9999.9999", "10000.00", "50000000.000000005", "0.000000000000000000000001",
		"9223372036854775807", "-9223372036854775808", "9223372036854775808", "922337203685477580.7",
		"123456789012345678901234567890.123456789012345678901234567890",
		"-100000000000000000000000000000000000000000000000000000000000",
		"0.000000000000000000000000000000000000000000000000000000000001")
	for _, s := range cases {
		checkNumericBinary(t, decimal.MustParse(s))
	}
	rng := rand.New(rand.NewSource(59))
	for range 20000 {
		coef := new(big.Int).Rand(rng, new(big.Int).Lsh(big.NewInt(1), uint(1+rng.Intn(200))))
		if rng.Intn(2) == 0 {
			coef.Neg(coef)
		}
		checkNumericBinary(t, decimal.New(coef, int32(rng.Intn(40))))
	}
}

// FuzzNumericBinaryMatchesReference is the same comparison over
// arbitrary coefficients (as big-endian magnitude bytes) and scales.
func FuzzNumericBinaryMatchesReference(f *testing.F) {
	f.Add([]byte{0x01}, uint16(0), false)
	f.Add([]byte{0x12, 0xd6, 0x87}, uint16(2), true)
	f.Add([]byte{0x7f, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff}, uint16(19), false)
	f.Fuzz(func(t *testing.T, mag []byte, scale uint16, neg bool) {
		if len(mag) > 64 {
			mag = mag[:64]
		}
		coef := new(big.Int).SetBytes(mag)
		if neg {
			coef.Neg(coef)
		}
		checkNumericBinary(t, decimal.New(coef, int32(scale%(decimal.MaxScale+1))))
	})
}

// TestNumericBinaryNoAlloc pins N-059's point: a small-form numeric's
// binary encoding allocates nothing beyond dst.
func TestNumericBinaryNoAlloc(t *testing.T) {
	vals := []bytdb.Decimal{decimal.MustParse("1234567.89"), decimal.MustParse("-0.05"),
		decimal.MustParse("10000"), decimal.MustParse("922337203685477580.7")}
	dst := make([]byte, 0, 256)
	if n := testing.AllocsPerRun(100, func() {
		dst = dst[:0]
		for _, d := range vals {
			dst = mustNumericBinary(dst, d)
		}
	}); n != 0 {
		t.Fatalf("appendNumericBinary allocated %v times per run", n)
	}
}

// mustNumericBinary is appendNumericBinary for values that are known to
// fit the binary format: a failure is a test bug.
func mustNumericBinary(dst []byte, d bytdb.Decimal) []byte {
	out, err := appendNumericBinary(dst, d)
	if err != nil {
		panic(err)
	}
	return out
}
