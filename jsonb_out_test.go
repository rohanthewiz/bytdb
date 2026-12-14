package bytdb

// Tests for AppendJSONB, Postgres's jsonb output form (N-098). The
// expected texts in TestFormatJSONB were printed by Postgres 17
// (bytdb-pg17, 2026-12-02) for the same input. FuzzFormatJSONB checks
// the single-pass scanner against a slow reference that decodes the
// document into Go values and re-renders it, so the two must agree on
// every document CanonJSONB accepts.

import (
	"bytes"
	"encoding/json"
	"math"
	"math/rand/v2"
	"slices"
	"strings"
	"testing"

	"github.com/rohanthewiz/bytdb/decimal"
)

func TestFormatJSONB(t *testing.T) {
	cases := []struct {
		in, want string
	}{
		// Spacing, and keys by length then bytes.
		{`{"bb":1,"a":2,"c":{"aa":[1,2,{}],"b":[]}}`, `{"a": 2, "c": {"b": [], "aa": [1, 2, {}]}, "bb": 1}`},
		{`{"é":1,"z":2,"ab":3}`, `{"z": 2, "ab": 3, "é": 1}`}, // é is 2 bytes
		{`{"x":1,"bb":2}`, `{"x": 1, "bb": 2}`},
		{`{}`, `{}`},
		{`[]`, `[]`},
		{`[1,2]`, `[1, 2]`},
		{`[[],{}]`, `[[], {}]`},
		{`"str"`, `"str"`},
		{`null`, `null`},
		{`true`, `true`},
		{`false`, `false`},
		// Numbers as numeric prints them.
		{`[-0, -0.0, -0.00e1, 1e3, 1.50, 1.50e1, 2E-3, 1E+2, 0e5, -1.5e-2]`,
			`[0, 0.0, 0.0, 1000, 1.50, 15.0, 0.002, 100, 0, -0.015]`},
		{`-0.5`, `-0.5`},
		{`12345678901234567890`, `12345678901234567890`},
		// Strings: escape_json's escapes only; U+2028 and DEL raw.
		{`["a\u2028b", "\u001f\b\f\n\r\t\\\"\/", "\u00e9\u007f"]`,
			"[\"a\u2028b\", \"\\u001f\\b\\f\\n\\r\\t\\\\\\\"/\", \"\u00e9\x7f\"]"},
		{`"a<b>&c"`, `"a<b>&c"`},
		{`"\ud83d\ude00"`, "\"\U0001F600\""},   // a surrogate pair is one character
		{`"\ud83d x"`, `"` + "\uFFFD" + ` x"`}, // a lone surrogate, as encoding/json reads it
		// Whitespace around and inside is ignored.
		{"  { \"b\" : [ 1 , 2 ] , \"a\" : null }  ", `{"a": null, "b": [1, 2]}`},
	}
	for _, c := range cases {
		if got := FormatJSONB(c.in); got != c.want {
			t.Errorf("FormatJSONB(%s)\n got %s\nwant %s", c.in, got, c.want)
		}
		// The canonical text renders the same as the raw input, except
		// that CanonJSONB keeps the raw spelling of numbers, which the
		// renderer normalizes either way.
		canon, err := CanonJSONB(c.in)
		if err != nil {
			t.Fatalf("CanonJSONB(%s): %v", c.in, err)
		}
		if got := FormatJSONB(canon); got != c.want {
			t.Errorf("FormatJSONB(canon %s)\n got %s\nwant %s", canon, got, c.want)
		}
	}
}

// TestFormatJSONBNotJSON: text that is not one JSON value is appended
// unchanged, after whatever dst already held.
func TestFormatJSONBNotJSON(t *testing.T) {
	for _, in := range []string{``, `{`, `[1,]`, `{"a"}`, `{"a":1,}`, `01`, `-`, `1.`, `1e`, `.5`, `nul`,
		`"a` + "\n" + `"`, `"\x"`, `"\u12"`, `1 2`, `{"a":1}x`, `+1`} {
		got := string(AppendJSONB([]byte("p:"), in))
		if got != "p:"+in {
			t.Errorf("AppendJSONB(p:, %q) = %q, want it unchanged", in, got)
		}
	}
}

// TestFormatJSONBExponentBound: past jsonbOutMaxExp a number prints as
// written rather than expanding to a thousand-odd digits.
func TestFormatJSONBExponentBound(t *testing.T) {
	if got := FormatJSONB(`1e1000`); got != "1"+strings.Repeat("0", 1000) {
		t.Errorf("1e1000 expanded to %d bytes, want 1001", len(got))
	}
	for _, in := range []string{`1e1001`, `1E-1001`, `[2e99999999999999999999]`, `1e+0001001`} {
		if got := FormatJSONB(in); got != in {
			t.Errorf("FormatJSONB(%s) = %.40s..., want it as written", in, got)
		}
	}
	if got := FormatJSONB(`1e+0003`); got != `1000` {
		t.Errorf("FormatJSONB(1e+0003) = %s, want 1000", got)
	}
}

// TestFormatJSONBReorderNested: reordering an inner object must not
// disturb the spans its parent recorded, at any depth.
func TestFormatJSONBReorderNested(t *testing.T) {
	in := `{"aa":{"aa":{"aa":1,"b":2},"b":3},"b":{"aa":4,"b":5}}`
	want := `{"b": {"b": 5, "aa": 4}, "aa": {"b": 3, "aa": {"b": 2, "aa": 1}}}`
	if got := FormatJSONB(in); got != want {
		t.Errorf("got  %s\nwant %s", got, want)
	}
}

func FuzzFormatJSONB(f *testing.F) {
	for _, s := range []string{
		`{"bb":1,"a":2,"c":{"aa":[1,2,{}],"b":[]}}`, `[-0,1e3,1.50e1,2E-3]`, `"\u2028\u0001"`,
		`{"é":1,"z":2,"ab":3}`, `{"a":{"b":{"c":[{"dd":1,"e":2}]}}}`, `"\ud83d\ude00"`, `1e1001`,
		`{"aa":{"aa":{"aa":1,"b":[{"cc":1,"d":2},{"ee":{"ff":1,"g":2},"h":3}]},"b":3},"b":{"aa":4,"b":5}}`,
	} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, s string) {
		canon, err := CanonJSONB(s)
		if err != nil {
			return
		}
		got := FormatJSONB(canon)
		// The deferred reorder path (NP-41) renders the same text: a
		// budget of 0 defers every out-of-order object, and 64 switches
		// paths part-way through most documents with several.
		for _, budget := range []int{0, 64} {
			if alt, _ := renderJSONBBudget(canon, budget); alt != got {
				t.Fatalf("FormatJSONB(%s) with budget %d\n got %s\nwant %s", canon, budget, alt, got)
			}
		}
		want, ok := refFormatJSONB(t, canon)
		if !ok {
			return
		}
		if got != want {
			t.Fatalf("FormatJSONB(%s)\n got %s\nwant %s", canon, got, want)
		}
		// The output is itself JSON, and reads back as the same document
		// apart from number spelling.
		if !json.Valid([]byte(got)) {
			t.Fatalf("FormatJSONB(%s) = %s, not valid JSON", canon, got)
		}
	})
}

// refFormatJSONB is the obvious, slow implementation: decode into Go
// values, then render with jsonb's key order, numeric's number text and
// escape_json's escaping. ok is false for a document the reference
// cannot speak for (a number past the exponent bound, which the scanner
// leaves as written by design and TestFormatJSONBExponentBound covers).
func refFormatJSONB(t *testing.T, canon string) (string, bool) {
	dec := json.NewDecoder(strings.NewReader(canon))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		t.Fatalf("reference decode of canonical %s: %v", canon, err)
	}
	var b bytes.Buffer
	ok := true
	var render func(v any)
	render = func(v any) {
		switch x := v.(type) {
		case nil:
			b.WriteString("null")
		case bool:
			if x {
				b.WriteString("true")
			} else {
				b.WriteString("false")
			}
		case json.Number:
			s := string(x)
			if strings.ContainsAny(s, "eE") {
				exp := s[strings.IndexAny(s, "eE")+1:]
				mag := strings.TrimLeft(strings.TrimLeft(exp, "+-"), "0")
				if len(mag) > 4 || (len(mag) == 4 && mag > "1000") {
					ok = false
					b.WriteString(s)
					return
				}
			}
			d, err := decimal.Parse(s)
			if err != nil {
				ok = false
				b.WriteString(s)
				return
			}
			b.WriteString(d.String())
		case string:
			b.Write(appendJSONBString(nil, []byte(x)))
		case []any:
			b.WriteByte('[')
			for i, e := range x {
				if i > 0 {
					b.WriteString(", ")
				}
				render(e)
			}
			b.WriteByte(']')
		case map[string]any:
			keys := make([]string, 0, len(x))
			for k := range x {
				keys = append(keys, k)
			}
			slices.SortFunc(keys, func(a, b string) int {
				if len(a) != len(b) {
					return len(a) - len(b)
				}
				return strings.Compare(a, b)
			})
			b.WriteByte('{')
			for i, k := range keys {
				if i > 0 {
					b.WriteString(", ")
				}
				b.Write(appendJSONBString(nil, []byte(k)))
				b.WriteString(": ")
				render(x[k])
			}
			b.WriteByte('}')
		default:
			t.Fatalf("reference: unexpected %T", v)
		}
	}
	render(v)
	return b.String(), ok
}

// BenchmarkAppendJSONB measures the per-document output cost the wire
// pays for each jsonb cell (N-098), on a typical small record whose
// keys need reordering, against a plain copy of the same bytes. The
// buffer is reused across iterations, as the wire's row buffer is.
func BenchmarkAppendJSONB(b *testing.B) {
	doc, err := CanonJSONB(`{"id": 42, "name": "grace hopper", "email": "grace@example.com",
		"tags": ["navy", "cobol", "compilers"], "addr": {"city": "Arlington", "zip": "22201", "geo": {"lat": 38.88, "lon": -77.1}},
		"active": true, "score": 150.25, "notes": null}`)
	if err != nil {
		b.Fatal(err)
	}
	dst := make([]byte, 0, 512)
	b.Run("render", func(b *testing.B) {
		b.SetBytes(int64(len(doc)))
		b.ReportAllocs()
		for b.Loop() {
			dst = AppendJSONB(dst[:0], doc)
		}
	})
	b.Run("copy", func(b *testing.B) {
		b.SetBytes(int64(len(doc)))
		b.ReportAllocs()
		for b.Loop() {
			dst = append(dst[:0], doc...)
		}
	})
	// The deepest document encoding/json accepts with every level out
	// of jsonb order (117 KB): quadratic before NP-41.
	deep, err := CanonJSONB(strings.Repeat(`{"aa":`, 9000) + `0` + strings.Repeat(`,"b":0}`, 9000))
	if err != nil {
		b.Fatal(err)
	}
	b.Run("deep", func(b *testing.B) {
		b.SetBytes(int64(len(deep)))
		b.ReportAllocs()
		for b.Loop() {
			dst = AppendJSONB(dst[:0], deep)
		}
	})
}

// renderJSONBBudget renders doc as AppendJSONB does but with the given
// move budget, and reports the bytes the reorders moved.
func renderJSONBBudget(doc string, budget int) (string, int) {
	w := jsonbOut{src: doc, moveBudget: budget}
	out := w.render()
	return string(out), w.moved
}

// TestNP41JSONBDeferredMatchesInPlace: the deferred reorder path, and a
// switch to it at any point, render exactly what the in-place path
// does. Generated documents nest objects with keys of mixed lengths in
// random order (so most objects need reordering), inside and around
// arrays, with escapes in keys; each is rendered with a budget of 0
// (all deferred), its total move cost (all in place), and budgets
// between, which switch paths at different points.
func TestNP41JSONBDeferredMatchesInPlace(t *testing.T) {
	rng := rand.New(rand.NewPCG(41, 41))
	keys := []string{"a", "b", "zz", "aa", "ccc", "é", `q\"`, "dddd", "ab", "\u00e9x"}
	var gen func(sb *strings.Builder, depth int)
	gen = func(sb *strings.Builder, depth int) {
		switch r := rng.IntN(10); {
		case depth > 4 || r < 3:
			sb.WriteString([]string{`1`, `-0`, `2e3`, `"s"`, `null`, `true`, `"\u2028"`}[rng.IntN(7)])
		case r < 5:
			sb.WriteByte('[')
			for i := range rng.IntN(4) {
				if i > 0 {
					sb.WriteByte(',')
				}
				gen(sb, depth+1)
			}
			sb.WriteByte(']')
		default:
			sb.WriteByte('{')
			for i, k := range rng.Perm(len(keys))[:rng.IntN(5)] {
				if i > 0 {
					sb.WriteByte(',')
				}
				sb.WriteString(`"` + keys[k] + `":`)
				gen(sb, depth+1)
			}
			sb.WriteByte('}')
		}
	}
	for range 2000 {
		var sb strings.Builder
		gen(&sb, 0)
		canon, err := CanonJSONB(sb.String())
		if err != nil {
			t.Fatalf("CanonJSONB(%s): %v", sb.String(), err)
		}
		want, moved := renderJSONBBudget(canon, math.MaxInt)
		if ref, ok := refFormatJSONB(t, canon); ok && ref != want {
			t.Fatalf("in-place render of %s\n got %s\nwant %s", canon, want, ref)
		}
		budgets := []int{0, moved}
		for range min(moved, 40) {
			budgets = append(budgets, rng.IntN(moved))
		}
		for _, budget := range budgets {
			if got, _ := renderJSONBBudget(canon, budget); got != want {
				t.Fatalf("budget %d of %d, %s\n got %s\nwant %s", budget, moved, canon, got, want)
			}
		}
		// After whatever the caller's buffer holds, deferred or not.
		w := jsonbOut{src: canon, dst: []byte("prefix:"), moveBudget: 0}
		if got := string(w.render()); got != "prefix:"+want {
			t.Fatalf("deferred render after a prefix\n got %s\nwant prefix:%s", got, want)
		}
	}
}

// TestNP41JSONBDeepIsLinear: a chain of out-of-order objects as deep as
// encoding/json accepts used to move each level's bytes once per level
// above it, 1.3 GB for this 117 KB document (NP-41). The renderer now
// moves at most its budget in place plus the output once.
func TestNP41JSONBDeepIsLinear(t *testing.T) {
	for _, shape := range []struct{ open, close string }{
		{`{"aa":`, `,"b":0}`},              // every level out of order
		{`{"aa":[`, `],"b":0}`},            // with an array at each level
		{`[{"aa":`, `,"b":0},{"b":1}]`},    // objects inside arrays
		{`{"a":0,"bb":`, `}`},              // already in order: nothing moves
		{`{"aa":{"b":1,"cc":`, `},"b":0}`}, // in-order objects between
	} {
		depth := 9000
		if strings.Count(shape.open, "{")+strings.Count(shape.open, "[") > 1 {
			depth = 4500 // two levels per step; encoding/json stops at 10000
		}
		canon, err := CanonJSONB(strings.Repeat(shape.open, depth) + `0` + strings.Repeat(shape.close, depth))
		if err != nil {
			t.Fatal(err)
		}
		got, moved := renderJSONBBudget(canon, jsonbMoveBudget(len(canon)))
		if bound := jsonbMoveBudget(len(canon)) + len(got); moved > bound {
			t.Errorf("%s…: moved %d bytes rendering %d, want at most %d", shape.open, moved, len(got), bound)
		}
		want, ok := refFormatJSONB(t, canon)
		if !ok || got != want {
			t.Fatalf("%s…: render differs from the reference", shape.open)
		}
	}
}
