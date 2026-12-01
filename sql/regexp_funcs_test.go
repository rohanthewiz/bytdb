package sql

// N-074: the regexp_* functions. Every expectation is Postgres 16's
// output for the same call (probed 2026-12-01 on postgres:16; the same
// calls are in sql/difftest/corpus/86_regexp.sql, which compares them
// live when a Postgres is reachable).

import (
	"strings"
	"testing"
)

func TestRegexpFuncs(t *testing.T) {
	d := openDB(t)
	exec(t, d, `create table rx (id int primary key, s text, c citext)`)
	exec(t, d, `insert into rx values (1, 'Hello World', 'FooBarBaz')`)
	for _, c := range []struct{ q, want string }{
		// regexp_match: groups, the whole match without them, NULL
		// without a match, NULL for a group that took no part.
		{`select regexp_match('foobarbequebaz', '(bar)(beque)')`, "{bar,beque}"},
		{`select regexp_match('foobarbequebaz', 'barbeque')`, "{barbeque}"},
		{`select regexp_match('abc', 'x')`, "<nil>"},
		{`select regexp_match('ab', '(a)(x)?(b)')`, "{a,NULL,b}"},
		{`select regexp_match('abc', '(?:a)(b)')`, "{b}"},
		{`select regexp_match('abc', '')`, `{""}`},
		// An all-greedy RE is matched leftmost-longest.
		{`select regexp_match('ab', 'a|ab')`, "{ab}"},
		// regexp_replace: first match, 'g', escapes, start and N.
		{`select regexp_replace('foobarbaz', 'b..', 'X')`, "fooXbaz"},
		{`select regexp_replace('foobarbaz', 'b(..)', 'X\1Y', 'g')`, "fooXarYXazY"},
		{`select regexp_replace('foobarbaz', 'b(..)', '[\&] \\ \0 \9 \q', 'g')`, `foo[bar] \ \0  \q[baz] \ \0  \q`},
		{`select regexp_replace('A PostgreSQL function', 'a|e|i|o|u', 'X', 1, 0, 'i')`, "X PXstgrXSQL fXnctXXn"},
		{`select regexp_replace('A PostgreSQL function', 'a|e|i|o|u', 'X', 1, 3, 'i')`, "A PostgrXSQL function"},
		{`select regexp_replace('A PostgreSQL function', 'a|e|i|o|u', 'X', 4)`, "A PXstgreSQL function"},
		{`select regexp_replace('abcabc', 'b', 'X', 3, 1)`, "abcaXc"},
		{`select regexp_replace('abc', 'b', 'x', 1, 1, 'g')`, "axc"},
		{`select regexp_replace('éxé', 'x', 'y', 2)`, "éyé"},
		// Empty matches: one right after a match counts (not in Go's
		// FindAll), and ^ only matches at the real start.
		{`select regexp_replace('baaac', 'a*', 'X', 'g')`, "XbXXcX"},
		{`select regexp_replace('aaa', 'a*', 'X', 'g')`, "XX"},
		{`select regexp_replace('aaa', '^a', 'X', 'g')`, "Xaa"},
		{`select regexp_count('xxyxx', 'x*')`, "4"},
		{`select regexp_count('aaa', '^a', 2)`, "0"},
		{`select regexp_count('abc', '')`, "4"},
		{`select regexp_count('ABCABCAXYaxy', 'A.', 1, 'i')`, "4"},
		{`select regexp_count('ABCABCAXYaxy', 'A.', 4)`, "2"},
		{`select regexp_count('abc', 'b', 9)`, "0"},
		// regexp_split_to_array skips the degenerate empty matches.
		{`select regexp_split_to_array('hello world', '\s*')`, "{h,e,l,l,o,w,o,r,l,d}"},
		{`select regexp_split_to_array(',a,,b,', ',')`, `{"",a,"",b,""}`},
		{`select regexp_split_to_array('baaac', 'a*')`, "{b,c}"},
		{`select regexp_split_to_array('', 'x')`, `{""}`},
		// regexp_instr / regexp_substr.
		{`select regexp_instr('number of your street, town zip, FR', '[^,]+', 1, 2)`, "23"},
		{`select regexp_instr('ABCDEFGHI', '(c..)(...)', 1, 1, 0, 'i', 2)`, "6"},
		{`select regexp_instr('ABCDEF', 'C', 1, 1, 1)`, "4"},
		{`select regexp_instr('aaa', 'a*', 1, 2)`, "4"},
		{`select regexp_instr('ééxx', 'x', 1, 2, 1)`, "5"},
		{`select regexp_substr('number of your street, town zip, FR', '[^,]+', 1, 2)`, " town zip"},
		{`select regexp_substr('ABCDEFGHI', '(c..)(...)', 1, 1, 'i', 2)`, "FGH"},
		{`select regexp_substr('abc', '(b)', 1, 1, '', 5)`, "<nil>"},
		// Flags.
		{`select regexp_like('ABC', 'abc', 'ic'), regexp_like('ABC', 'abc', 'ci')`, "false true"},
		{`select regexp_like(E'a\nb', 'a.b'), regexp_like(E'a\nb', 'a.b', 'n'), regexp_like(E'a\nb', '^b', 'n'), regexp_like(E'a\nb', '^b', 'w'), regexp_like(E'a\nb', 'a.b', 'p')`,
			"true false true true false"},
		{`select regexp_like('a.c', 'a.c', 'q'), regexp_like('abc', 'a.c', 'q')`, "true false"},
		{`select regexp_like('ab', 'a b', 'x'), regexp_like('a b', 'a[ ]b', 'x'), regexp_like('a b', 'a\ b', 'x')`, "true true true"},
		{`select regexp_replace('a b c', ' # comment', 'X', 'x')`, "Xa b c"},
		// The ~ operator's default flags let . match a newline.
		{`select E'a\nb' ~ 'a.b', E'a\nb' ~* 'A.B'`, "true true"},
		// Strict: a NULL argument is a NULL result.
		{`select regexp_count('a', 'a', null), regexp_like('a', null)`, "<nil> <nil>"},
		// citext: case-insensitive unless the flags say c; the text
		// functions without a citext version ignore nothing.
		{`select regexp_match(c, 'b(a)'), regexp_replace(c, 'b', '_', 'g'), regexp_split_to_array(c, 'b') from rx`, "{a} Foo_ar_az {Foo,ar,az}"},
		{`select regexp_match(c, 'B', 'c'), regexp_replace('ABab'::citext, 'a', 'x', 'gc'), regexp_like(c, 'bar') from rx`, "{B} ABxb false"},
	} {
		if got := rowsText(exec(t, d, c.q)); got != c.want {
			t.Errorf("%s\n got %s\nwant %s", c.q, got, c.want)
		}
	}
	for _, c := range []struct{ q, want string }{
		{`select regexp_match('aXbX', 'x', 'g')`, `regexp_match() does not support the "global" option`},
		{`select regexp_split_to_array('abc', 'b', 'g')`, `regexp_split_to_array() does not support the "global" option`},
		{`select regexp_like('a', 'a', 'z')`, `invalid regular expression option: "z"`},
		{`select regexp_like('a', 'a', 'b')`, `regular expression option "b" (basic syntax) is not supported`},
		{`select regexp_count('abc', 'b', 0)`, `invalid value for parameter "start": 0`},
		{`select regexp_instr('abc', 'b', 1, 0)`, `invalid value for parameter "n": 0`},
		{`select regexp_instr('abc', 'b', 1, 1, 2)`, `invalid value for parameter "endoption": 2`},
		{`select regexp_substr('abc', 'b', 1, 1, '', -1)`, `invalid value for parameter "subexpr": -1`},
		{`select regexp_replace('abc', 'b', 'x', 1, -1)`, `invalid value for parameter "n": -1`},
		{`select regexp_like('abc', '(a')`, "invalid regular expression: missing closing )"},
		{`select 'abc' ~ '(a'`, "invalid regular expression: missing closing )"},
		// RE2 has no backreferences or lookaround.
		{`select regexp_like('aa', '(a)\1')`, "backreferences and lookaround are not supported"},
		{`select regexp_like('ab', 'a(?=b)')`, "backreferences and lookaround are not supported"},
		{`select regexp_like(1, 'a')`, "function regexp_like(bigint, unknown) does not exist"},
	} {
		if msg := execErr(t, d, c.q); !strings.Contains(msg, c.want) {
			t.Errorf("%s: %q, want %q", c.q, msg, c.want)
		}
	}
}

// TestRegexpFuncTypes: the result types a client is told (Describe).
func TestRegexpFuncTypes(t *testing.T) {
	d := openDB(t)
	res := exec(t, d, `select regexp_like('a', 'a'), regexp_match('a', 'a'), regexp_split_to_array('a', 'a'),
		regexp_replace('a', 'a', 'b'), regexp_count('a', 'a', null), regexp_instr('a', 'a'), regexp_substr('a', 'a')`)
	want := "bool text_array text_array string int int string"
	var got []string
	for _, ty := range res.Types {
		got = append(got, string(ty))
	}
	if strings.Join(got, " ") != want {
		t.Errorf("types %v, want %s", got, want)
	}
	if got := strings.Join(res.Cols, ","); got != "regexp_like,regexp_match,regexp_split_to_array,regexp_replace,regexp_count,regexp_instr,regexp_substr" {
		t.Errorf("columns %s", got)
	}
}

func TestHasNonGreedy(t *testing.T) {
	for pat, want := range map[string]bool{
		`a*?`: true, `a+?b`: true, `a??`: true, `a{1,2}?`: true, `(.*?)(\d+)`: true,
		`a*`: false, `a|ab`: false, `(?:a)b?`: false, `(?i)a*`: false, `[*?]`: false,
		`\*?`: false, `[]*?]x`: false, `[^]?]*`: false, `a\??`: false,
	} {
		if got := hasNonGreedy(pat); got != want {
			t.Errorf("hasNonGreedy(%q) = %v, want %v", pat, got, want)
		}
	}
}

func TestStripExpanded(t *testing.T) {
	for in, want := range map[string]string{
		"a b":               "ab",
		" # comment":        "",
		"a # c\nb":          "ab",
		"a[ #]b":            "a[ #]b",
		`a\ b\#c`:           `a\ b\#c`,
		"[] ]x y":           "[] ]xy",
		"é\té":              "éé",
		"(?: a | b ) # end": "(?:a|b)",
	} {
		if got := stripExpanded(in); got != want {
			t.Errorf("stripExpanded(%q) = %q, want %q", in, got, want)
		}
	}
}
