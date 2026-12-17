package bytdb

// Fuzz targets for the value text codecs that sit on the write path of
// every array / jsonb / temporal / uuid column. Two properties matter
// in production:
//
//  1. The hand-rolled parsers never panic on hostile input — they run
//     on user-supplied literals and wire parameters, so an out-of-bounds
//     read here would be a query-triggered crash.
//  2. Canonicalization is idempotent and the parse/format pairs are
//     lossless. Canonical text IS the stored form, so a value that does
//     not survive a round trip is silent data corruption: two equal
//     documents could compare unequal, or a stored value read back
//     changed.
//
// Run e.g. with: go test -fuzz=FuzzTextArrayCanon .

import "testing"

// FuzzTextArrayCanon feeds arbitrary bytes to the text[] literal parser.
// The parser must never panic; when a literal is well-formed, its
// canonical spelling must be a fixed point (canon(canon(x)) == canon(x))
// — the invariant that lets '=' on text[] reduce to string equality.
func FuzzTextArrayCanon(f *testing.F) {
	for _, s := range []string{
		`{}`, `{a}`, `{a,b,c}`, `{ a , b }`, `{"a b",c}`,
		`{"he said \"hi\""}`, `{"back\\slash"}`, `{NULL,a}`, `{null}`,
		`{"null"}`, `{""}`, `{"{brace}"}`, `  {a,b}  `,
		// malformed / hostile fragments the parser must reject cleanly
		``, `a,b`, `{a`, `a}`, `{a,}`, `{,a}`, `{"a}`, `{"a" b}`,
		`{a"b"}`, `{{a},{b}}`, `{"\`, `{`, `}`, `{"`,
		"{\x00}", "{a\x00b}", `{"\\"}`,
		// whitespace-alphabet edges: \v and \f are array whitespace (must
		// be quoted to survive as content), while Unicode spaces like
		// U+00A0 are ordinary content — trimming them was the corruption
		// found by this fuzzer (corpus a539fd920997b53c).
		"{\"\f0\"}", "{\"\v0\"}", "{\f}", "{\va,b\f}", "{ }", "{a b}", "{\" \"}",
	} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, s string) {
		canon, err := CanonTextArray(s)
		if err != nil {
			return // rejected garbage is fine; a panic is not
		}
		// Canonical output must itself parse, and to the same text.
		again, err := CanonTextArray(canon)
		if err != nil {
			t.Fatalf("canonical %q failed to re-parse: %v", canon, err)
		}
		if again != canon {
			t.Fatalf("canon not idempotent: %q -> %q -> %q", s, canon, again)
		}
		// The element list itself must also round-trip stably.
		elems, err := ParseTextArray(canon)
		if err != nil {
			t.Fatalf("ParseTextArray(%q): %v", canon, err)
		}
		if FormatTextArray(elems) != canon {
			t.Fatalf("format∘parse changed %q -> %q", canon, FormatTextArray(elems))
		}
	})
}

// FuzzJSONBCanon asserts jsonb canonicalization never panics and is a
// fixed point on anything it accepts — the basis of document equality
// via string comparison.
func FuzzJSONBCanon(f *testing.F) {
	for _, s := range []string{
		`{}`, `[]`, `null`, `true`, `"s"`, `{"a":1}`, `{"b":2,"a":1}`,
		`{"a":1,"a":2}`, `[1,2,3]`, `12345678901234567890`, `1.50`,
		`"a<b>&c"`, `{"k":[{"z":1,"a":null}]}`,
		// malformed
		``, `{`, `}`, `{"a":}`, `nul`, `{"a":1} x`, `[1,`, "\x00",
	} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, s string) {
		canon, err := CanonJSONB(s)
		if err != nil {
			return
		}
		again, err := CanonJSONB(canon)
		if err != nil {
			t.Fatalf("canonical jsonb %q failed to re-parse: %v", canon, err)
		}
		if again != canon {
			t.Fatalf("jsonb canon not idempotent: %q -> %q -> %q", s, canon, again)
		}
	})
}

// FuzzTimestampRoundTrip checks micros -> text -> micros is exact over
// the range temporal columns actually hold. Bounded to Postgres's
// earliest instant, 4714-11-24 BC (BC text round-trips since N-115),
// through 9999-12-31, so the property is about codec fidelity, not Go's
// 5-digit-year formatting at the int64 extremes (a separate, documented
// concern).
func FuzzTimestampRoundTrip(f *testing.F) {
	for _, m := range []int64{0, -1, 1, 1_500_000, -2_000_000, 1_704_164_645_123456,
		-62_135_596_800_000_001, -62_167_219_200_000_000, -63_745_056_000_000_000, minDateDays * 86_400_000_000} {
		f.Add(m)
	}
	const ( // microsecond bounds for 4714-11-24 BC .. 9999-12-31
		loMicros = minDateDays * 86_400_000_000
		hiMicros = 253_402_300_799_999_999
	)
	f.Fuzz(func(t *testing.T, micros int64) {
		if micros < loMicros || micros > hiMicros {
			return
		}
		got, err := ParseTimestamp(FormatTimestamp(micros))
		if err != nil {
			t.Fatalf("ParseTimestamp(FormatTimestamp(%d)) = err %v", micros, err)
		}
		if got != micros {
			t.Fatalf("timestamp round trip: %d -> %q -> %d", micros, FormatTimestamp(micros), got)
		}
	})
}

// FuzzDateRoundTrip checks days -> text -> days is exact from
// Postgres's earliest date, 4714-11-24 BC, through 9999-12-31, BC dates
// included (N-115).
func FuzzDateRoundTrip(f *testing.F) {
	for _, d := range []int64{0, -1, 1, 19_723, -719_163, -719_162, -719_528, -737_790, minDateDays} {
		f.Add(d)
	}
	const hiDays = 2_932_896 // 9999-12-31
	f.Fuzz(func(t *testing.T, days int64) {
		if days < minDateDays || days > hiDays {
			return
		}
		got, err := ParseDate(FormatDate(days))
		if err != nil {
			t.Fatalf("ParseDate(FormatDate(%d)) = err %v", days, err)
		}
		if got != days {
			t.Fatalf("date round trip: %d -> %q -> %d", days, FormatDate(days), got)
		}
	})
}

// FuzzUUIDRoundTrip checks that any 16 bytes render and parse back
// unchanged, and that the parser tolerates arbitrary-length text without
// panicking (36-char and 32-char paths plus everything that misses both).
func FuzzUUIDRoundTrip(f *testing.F) {
	f.Add([]byte("0123456789abcdef"))
	f.Add(make([]byte, 16))
	f.Add([]byte{})
	f.Fuzz(func(t *testing.T, b []byte) {
		// Arbitrary text must never panic the parser.
		_, _ = ParseUUID(string(b))
		if len(b) != 16 {
			return
		}
		got, err := ParseUUID(FormatUUID(b))
		if err != nil {
			t.Fatalf("ParseUUID(FormatUUID(% x)) = err %v", b, err)
		}
		if string(got) != string(b) {
			t.Fatalf("uuid round trip: % x -> %q -> % x", b, FormatUUID(b), got)
		}
	})
}
