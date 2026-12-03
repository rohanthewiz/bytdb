package bytdb

// N-100: jsonb refuses a number numeric cannot hold, as Postgres's
// jsonb_in (numeric_in underneath) does: "value overflows numeric
// format", 22003 on the wire. Every case is Postgres 17's verdict on
// '<text>'::jsonb, probed 2026-12-02.

import (
	"errors"
	"strconv"
	"strings"
	"testing"

	"github.com/rohanthewiz/bytdb/decimal"
)

// jsonbRangeCases pairs a JSON number with whether Postgres 17 accepts
// it; decimal.Parse gives the same verdicts (TestParseZeroExponent and
// TestJSONBRangeMatchesDecimal).
var jsonbRangeCases = []struct {
	num string
	ok  bool
}{
	{"1e131071", true}, {"1e131072", false}, {"9.99e131071", true}, {"10e131071", false},
	{"0.1e131072", true}, {"-1e131072", false},
	{"1e-16383", true}, {"1e-16384", false}, {"1.5e-16383", false}, {"1.0e-16383", false},
	{"123e-16381", true}, {"100e-16385", false},
	// Zeros: no integer digits, but the scale as written and the
	// exponent bound still apply.
	{"0e131072", true}, {"0e131073", true}, {"0.000e500000", true}, {"-0e200000", true},
	{"0e1073741823", true}, {"0e1073741824", false}, {"0e-16384", false}, {"0e-20000", false},
	{"0.000e-16381", false}, {"0e-1073741823", false},
	{"0e99999999999", false}, {"1e99999999999", false}, {"1e-99999999999", false},
	{"1e2147483647", false}, {"1e2147483648", false},
	{"1e400", true}, {"12345678901234567890123", true}, {"-0.5", true},
}

func TestJSONBNumberRange(t *testing.T) {
	for _, c := range jsonbRangeCases {
		// Alone, and nested in an object inside an array.
		for _, doc := range []string{c.num, `[1, {"a": ` + c.num + `}]`} {
			_, err := CanonJSONB(doc)
			if c.ok && err != nil {
				t.Errorf("%s: %v", doc, err)
			}
			if !c.ok && (err == nil || !strings.Contains(err.Error(), "value overflows numeric format")) {
				t.Errorf("%s: got %v, want overflow", doc, err)
			}
		}
	}
}

// The text check and decimal.Parse must agree: one reads the limits off
// the text, the other builds the value.
func TestJSONBRangeMatchesDecimal(t *testing.T) {
	for _, c := range jsonbRangeCases {
		_, err := decimal.Parse(c.num)
		if got := err == nil; got != c.ok || jsonNumberOverflows(c.num) == c.ok {
			t.Errorf("%s: decimal ok %v, text overflow %v, want ok %v", c.num, got, jsonNumberOverflows(c.num), c.ok)
		}
	}
}

// A zero with a positive exponent prints as numeric zero whatever the
// exponent (no digits to expand), as Postgres prints it.
func TestFormatJSONBZeroExponent(t *testing.T) {
	for in, want := range map[string]string{
		`[0e131073, -0e5, 0.0e2000, 0.000e500000]`: `[0, 0, 0, 0]`,
		`[0e-3, 1e2, -0.00e+3]`:                    `[0.000, 100, 0]`,
	} {
		canon, err := CanonJSONB(in)
		if err != nil {
			t.Fatal(err)
		}
		if got := FormatJSONB(canon); got != want {
			t.Errorf("%s: got %s, want %s", in, got, want)
		}
	}
}

// FuzzJSONNumberRange checks the text-only range check against
// decimal.Parse, which builds the value, on JSON number tokens near the
// limits: a mantissa of intDigits integer digits (a leading zero when
// 0) and fracDigits fraction digits, its first nonzero digit placed by
// lead, and an exponent near ±MaxIntDigits, ±MaxScale or 0.
func FuzzJSONNumberRange(f *testing.F) {
	f.Add(uint8(1), uint8(0), uint8(0), int32(131071), false)
	f.Add(uint8(0), uint8(3), uint8(3), int32(-16381), true)
	f.Add(uint8(2), uint8(2), uint8(0), int32(-16383), false)
	f.Fuzz(func(t *testing.T, intDigits, fracDigits, lead uint8, exp int32, zero bool) {
		intDigits, fracDigits = intDigits%12, fracDigits%12
		n := int(intDigits) + int(fracDigits)
		if n == 0 {
			intDigits, n = 1, 1
		}
		digits := []byte(strings.Repeat("0", n))
		if !zero {
			digits[int(lead)%n] = '7'
		}
		if intDigits > 1 && digits[0] == '0' {
			digits[0] = '1' // JSON allows no leading zero
		}
		num := string(digits[:intDigits])
		if intDigits == 0 {
			num = "0"
		}
		if fracDigits > 0 {
			num += "." + string(digits[intDigits:])
		}
		// Exponents cluster where the limits are.
		var e int64
		switch uint32(exp) % 4 {
		case 0:
			e = decimal.MaxIntDigits + int64(exp%16)
		case 1:
			e = -decimal.MaxScale + int64(exp%16)
		case 2:
			e = int64(exp % 40)
		default:
			e = decimal.MaxExponent + int64(exp%4)
		}
		num += "e" + strconv.FormatInt(e, 10)
		_, err := decimal.Parse(num)
		if over := errors.Is(err, decimal.ErrOverflow); over != jsonNumberOverflows(num) {
			t.Fatalf("%s: decimal overflow %v (%v), text check %v", num, over, err, jsonNumberOverflows(num))
		}
	})
}
