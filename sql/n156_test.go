package sql

// N-156: regexp_replace parses its replacement once (pgRepl) and sizes
// its output before writing it. The expander it replaced wrote the
// replacement a byte per call and checked the size only after each
// match, so TestNP16StringBombs's regexp_replace built 256 MiB, one
// WriteByte at a time, before refusing: ~9 s under -race on an M1 Pro
// and past the test's 20 s bound on CI's macOS runner.

import (
	"strings"
	"testing"
)

// expandPGRepl is the expander pgRepl replaced, kept as the oracle: it
// reads repl afresh at every match and writes it byte by byte.
func expandPGRepl(b *strings.Builder, repl, s string, m []int) {
	for i := 0; i < len(repl); i++ {
		c := repl[i]
		if c != '\\' || i+1 == len(repl) {
			b.WriteByte(c)
			continue
		}
		i++
		switch d := repl[i]; {
		case d == '&':
			b.WriteString(s[m[0]:m[1]])
		case d == '\\':
			b.WriteByte('\\')
		case d >= '1' && d <= '9':
			if g := int(d - '0'); 2*g+1 < len(m) && m[2*g] >= 0 {
				b.WriteString(s[m[2*g]:m[2*g+1]])
			}
		default:
			b.WriteByte('\\')
			b.WriteByte(d)
		}
	}
}

// TestN156ReplMatchesOracle: every replacement string up to five symbols
// over an alphabet that reaches each case (a literal, a multi-byte
// literal, the backslash, '&', a present group, an unmatched group, a
// group the pattern lacks, and '0', which is no reference) expands as
// the old expander did, and size counts exactly what expand writes.
func TestN156ReplMatchesOracle(t *testing.T) {
	s := "xabcdefx"
	// The match is "abcd" (1..5); group 1 is "b", group 2 did not take
	// part, group 3 is "d"; groups 4..9 do not exist.
	matches := [][]int{
		{1, 5, 2, 3, -1, -1, 4, 5},
		{1, 5}, // a pattern with no groups
		{3, 3}, // an empty match
	}
	alphabet := []string{"a", "é", `\`, "&", "1", "2", "4", "0"}
	var repls []string
	var gen func(prefix string, depth int)
	gen = func(prefix string, depth int) {
		repls = append(repls, prefix)
		if depth == 0 {
			return
		}
		for _, c := range alphabet {
			gen(prefix+c, depth-1)
		}
	}
	gen("", 5)
	checked := 0
	for _, repl := range repls {
		r := parsePGRepl(repl)
		for _, m := range matches {
			var want, got strings.Builder
			expandPGRepl(&want, repl, s, m)
			r.expand(&got, s, m)
			if got.String() != want.String() {
				t.Fatalf("repl %q, match %v: got %q, want %q", repl, m, got.String(), want.String())
			}
			if n := r.size(s, m); n != want.Len() {
				t.Fatalf("repl %q, match %v: size %d, wrote %d", repl, m, n, want.Len())
			}
			checked++
		}
	}
	if checked < 100000 {
		t.Fatalf("only %d cases checked", checked)
	}
	// Adjacent literal text is one piece: a plain replacement expands
	// with one write.
	if p := parsePGRepl(`ab\\c\qd`); len(p) != 1 || p[0].lit != `ab\c\qd` {
		t.Errorf("literal run: %+v", p)
	}
	if p := parsePGRepl(`<\1>\&`); len(p) != 4 || p[1].ref != 1 || p[3].ref != 0 {
		t.Errorf("references: %+v", p)
	}
}

// TestN156RegexpReplaceResults: the rewritten loop keeps the N'th-match
// form, the refusal and ordinary results.
func TestN156RegexpReplaceResults(t *testing.T) {
	d := openDB(t)
	wantRows(t, d, `select regexp_replace('abcabc', '(b)(x)?', '<\1\2\&>', 'g'), regexp_replace('aaa', 'a', 'x', 1, 2),
		regexp_replace('aaa', 'a', 'x', 1, 5), regexp_replace('aaa', 'a', 'x', 2), regexp_replace('aaa', 'a', 'x', 2, 0),
		regexp_replace('héllo', 'é', 'e\\'), regexp_replace('abc', 'z', 'y', 'g'), regexp_replace('', '^', 'x')`,
		[][]any{{"a<bb>ca<bb>c", "axa", "aaa", "axa", "axx", `he\llo`, "abc", "x"}})
	// Just under the cap is built; one replacement byte more per match
	// is refused, as before (2^28 bytes: 2^14 matches of 2^14 bytes).
	wantRows(t, d, `select length(regexp_replace(repeat('a', 16384), 'a', repeat('b', 16384), 'g'))`,
		[][]any{{int64(1 << 28)}})
	wantErrNP(t, d, `select regexp_replace(repeat('a', 16384), 'a', repeat('b', 16385), 'g')`, "requested length too large")
}
