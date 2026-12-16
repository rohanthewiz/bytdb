package bytdb

// Tests behind NP-48's two root-package pieces: AppendFloat formatting
// the shortest digits once, and the text-array element walker that
// ParseTextArray and pgwire's binary text[] encoder now share. Each
// checks the new code against the code it replaced, kept below as the
// oracle, over fixed cases, random inputs and a fuzz target.

import (
	"bytes"
	"math"
	"math/rand/v2"
	"reflect"
	"strconv"
	"strings"
	"testing"

	"github.com/rohanthewiz/serr"
)

// oldAppendFloat is AppendFloat before NP-48: the shortest digits
// formatted in 'e' form, then again in 'f' form when the exponent is in
// the positional range.
func oldAppendFloat(dst []byte, f float64) []byte {
	switch {
	case math.IsNaN(f):
		return append(dst, "NaN"...)
	case math.IsInf(f, 1):
		return append(dst, "Infinity"...)
	case math.IsInf(f, -1):
		return append(dst, "-Infinity"...)
	}
	start := len(dst)
	dst = strconv.AppendFloat(dst, f, 'e', -1, 64)
	if f == 0 {
		return bytes.TrimSuffix(dst, []byte("e+00"))
	}
	e, neg := 0, false
	for i := len(dst) - 1; i > start; i-- {
		if dst[i] == 'e' {
			neg = dst[i+1] == '-'
			for _, c := range dst[i+2:] {
				e = e*10 + int(c-'0')
			}
			break
		}
	}
	if neg {
		e = -e
	}
	if e < -4 || e >= 15 {
		return dst
	}
	return strconv.AppendFloat(dst[:start], f, 'f', -1, 64)
}

// np48FloatCases are the shapes the positional rewrite branches on:
// every exponent from -6 to 16 with fewer, as many, and more digits
// than the integer part holds, both signs, the range edges, and the
// specials.
func np48FloatCases() []float64 {
	fs := []float64{0, math.Copysign(0, -1), 1, -1, 0.5, 1.5, 10, 100, 123.456,
		1e-4, 1e-5, 9.99e-5, 1.0001e-4, 1e14, 1e15, 999999999999999, 99999999999999.9,
		123456789012345.6, 0.1, 0.2, 0.30000000000000004, math.Pi, math.E,
		math.MaxFloat64, math.SmallestNonzeroFloat64, -math.MaxFloat64,
		math.NaN(), math.Inf(1), math.Inf(-1), 2.5e-4, 12345678901234567890,
		0.000123456789012345}
	for e := -6; e <= 16; e++ {
		p := math.Pow(10, float64(e))
		for _, m := range []float64{1, 1.5, 1.23456789, 9.87654321012345, 3} {
			fs = append(fs, m*p, -m*p)
		}
	}
	return fs
}

// TestNP48AppendFloat: the one-pass rendering equals the two-pass one,
// byte for byte, on the fixed cases, on random bit patterns, and on
// random values in the positional range, each appended after a prefix
// (the rewrite works at an offset into dst).
func TestNP48AppendFloat(t *testing.T) {
	check := func(f float64) {
		t.Helper()
		got := string(AppendFloat([]byte("x:"), f))
		want := string(oldAppendFloat([]byte("x:"), f))
		if got != want {
			t.Fatalf("AppendFloat(%v [%#x]) = %q, want %q", f, math.Float64bits(f), got, want)
		}
	}
	for _, f := range np48FloatCases() {
		check(f)
	}
	r := rand.New(rand.NewPCG(48, 48))
	for range 200_000 {
		check(math.Float64frombits(r.Uint64()))
		// Uniform bit patterns are mostly huge or tiny; these land in
		// the positional range.
		check((r.Float64()*2 - 1) * math.Pow(10, float64(r.IntN(20)-5)))
		check(float64(r.Int64N(1 << 53)))
	}
}

func FuzzNP48AppendFloat(f *testing.F) {
	for _, v := range np48FloatCases() {
		f.Add(math.Float64bits(v))
	}
	f.Fuzz(func(t *testing.T, bits uint64) {
		v := math.Float64frombits(bits)
		got := string(AppendFloat(nil, v))
		if want := string(oldAppendFloat(nil, v)); got != want {
			t.Fatalf("AppendFloat(%v) = %q, want %q", v, got, want)
		}
	})
}

// BenchmarkNP48AppendFloat renders a mix of positional-range floats,
// with the one-pass and the old two-pass renderer side by side.
func BenchmarkNP48AppendFloat(b *testing.B) {
	fs := []float64{1.37, 1234.5678, 0.000123, 99999999.25, 42, 3.14159265358979}
	for _, tc := range []struct {
		name string
		fn   func([]byte, float64) []byte
	}{{"onepass", AppendFloat}, {"twopass", oldAppendFloat}} {
		b.Run(tc.name, func(b *testing.B) {
			buf := make([]byte, 0, 64)
			b.ReportAllocs()
			for i := 0; b.Loop(); i++ {
				buf = tc.fn(buf[:0], fs[i%len(fs)])
			}
		})
	}
}

// BenchmarkNP48ParseTextArray parses a canonical literal with quoted
// elements, new and old parser side by side.
func BenchmarkNP48ParseTextArray(b *testing.B) {
	s := `{alpha,"b c",NULL,delta,"e \"f\""}`
	for _, tc := range []struct {
		name string
		fn   func(string) ([]any, error)
	}{{"walk", ParseTextArray}, {"old", oldParseTextArray}} {
		b.Run(tc.name, func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				tc.fn(s)
			}
		})
	}
}

// oldParseTextArray is ParseTextArray before NP-48 built it on
// EachTextArrayElem.
func oldParseTextArray(s string) ([]any, error) {
	malformed := func() error {
		return serr.New(`malformed array literal: "` + s + `"`)
	}
	t := strings.Trim(s, arraySpace)
	if len(t) < 2 || t[0] != '{' || t[len(t)-1] != '}' {
		return nil, malformed()
	}
	body := t[1 : len(t)-1]
	if strings.Trim(body, arraySpace) == "" {
		return []any{}, nil
	}
	var elems []any
	i := 0
	for {
		for i < len(body) && isArraySpace(body[i]) {
			i++
		}
		if i < len(body) && body[i] == '{' {
			return nil, serr.New("multidimensional arrays are not supported", "value", s)
		}
		if i < len(body) && body[i] == '"' {
			var b strings.Builder
			i++
			closed := false
			for i < len(body) {
				c := body[i]
				if c == '\\' && i+1 < len(body) {
					b.WriteByte(body[i+1])
					i += 2
					continue
				}
				if c == '"' {
					closed = true
					i++
					break
				}
				b.WriteByte(c)
				i++
			}
			if !closed {
				return nil, malformed()
			}
			elems = append(elems, b.String())
		} else {
			start := i
			for i < len(body) && body[i] != ',' {
				if body[i] == '{' || body[i] == '}' || body[i] == '"' {
					return nil, malformed()
				}
				i++
			}
			tok := strings.Trim(body[start:i], arraySpace)
			if tok == "" {
				return nil, malformed()
			}
			if strings.EqualFold(tok, "null") {
				elems = append(elems, nil)
			} else {
				elems = append(elems, tok)
			}
		}
		for i < len(body) && isArraySpace(body[i]) {
			i++
		}
		if i >= len(body) {
			return elems, nil
		}
		if body[i] != ',' {
			return nil, malformed()
		}
		i++
	}
}

// np48ArrayCases are literals for the walker: canonical and not,
// quoting and escapes, whitespace, NULL spellings, and the malformed
// shapes each refusal covers.
var np48ArrayCases = []string{
	`{}`, ` { } `, `{a}`, `{a,b,c}`, `{ a , b }`, `{"a b",c}`, `{""}`, `{"",""}`,
	`{NULL}`, `{null,NuLl,"NULL"}`, `{"a\"b"}`, `{"a\\b"}`, `{"\x\y"}`,
	`{"a\"}`, `{"a`, `{a,}`, `{,a}`, `{a b}`, `{a"b}`, `{{a}}`, `{a,{b}}`,
	"{\ta\n,\fb}", `{"a",b`, `a`, ``, `{`, `}`, `{"x"y}`, `{"x" , "y" }`,
	`{é,"日本"}`, `{"\\"}`, `{"a\,b"}`, `{abc\d}`, `{"a\`, `{"\"}`,
}

// TestNP48ParseTextArray: ParseTextArray, now built on
// EachTextArrayElem, returns what it returned before, elements and
// refusals (by message), on the fixed cases and random literals.
func TestNP48ParseTextArray(t *testing.T) {
	for _, s := range np48ArrayCases {
		np48CheckParse(t, s)
	}
	r := rand.New(rand.NewPCG(4, 8))
	alpha := []byte("{},\" \\ab\tNUL")
	for range 100_000 {
		b := make([]byte, r.IntN(14))
		for i := range b {
			b[i] = alpha[r.IntN(len(alpha))]
		}
		np48CheckParse(t, "{"+string(b)+"}")
		np48CheckParse(t, string(b))
	}
}

func np48CheckParse(t *testing.T, s string) {
	t.Helper()
	got, gerr := ParseTextArray(s)
	want, werr := oldParseTextArray(s)
	if (gerr == nil) != (werr == nil) {
		t.Fatalf("ParseTextArray(%q) error %v, want %v", s, gerr, werr)
	}
	if gerr != nil {
		if gerr.Error() != werr.Error() {
			t.Fatalf("ParseTextArray(%q) error %q, want %q", s, gerr, werr)
		}
		return
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("ParseTextArray(%q) = %#v, want %#v", s, got, want)
	}
	// Len and AppendTo agree with the collected element.
	EachTextArrayElem(s, func(e TextArrayElem) {
		if e.Null {
			return
		}
		v := e.String()
		if e.Len() != len(v) || string(e.AppendTo([]byte("p"))) != "p"+v {
			t.Fatalf("%q: element %q: Len %d, AppendTo %q", s, v, e.Len(), e.AppendTo(nil))
		}
	})
}

func FuzzNP48ParseTextArray(f *testing.F) {
	for _, s := range np48ArrayCases {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, s string) {
		np48CheckParse(t, s)
	})
}

// TestNP48ParseTextArrayAllocs: an element needing no unescaping is a
// substring of the literal, so quoted elements no longer cost a
// strings.Builder each, and the walk itself allocates nothing.
func TestNP48ParseTextArrayAllocs(t *testing.T) {
	quoted := `{"a b","c d","e f","g h"}`
	got := testing.AllocsPerRun(100, func() { ParseTextArray(quoted) })
	old := testing.AllocsPerRun(100, func() { oldParseTextArray(quoted) })
	if got >= old {
		t.Fatalf("ParseTextArray(%q): %v allocations, the old parser %v", quoted, got, old)
	}
	if n := testing.AllocsPerRun(100, func() {
		EachTextArrayElem(quoted, func(TextArrayElem) {})
	}); n != 0 {
		t.Fatalf("EachTextArrayElem allocates %v times", n)
	}
}
