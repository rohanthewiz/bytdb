package sql

// N-068: the citext extension's case-insensitive strpos, replace,
// split_part and translate, chosen by Postgres's resolution rule, and
// the plain translate() they build on.

import (
	"fmt"
	"strings"
	"testing"
)

func TestCITextFunctions(t *testing.T) {
	d := openDB(t)
	exec(t, d, `create table c (id int primary key, s citext, t text)`)
	exec(t, d, `insert into c values (1, 'Hello World', 'hello'), (2, 'aXbxC', 'x'), (3, null, null)`)
	cases := []struct {
		q    string
		want string // fmt of the first row
	}{
		{`select strpos(s, 'WORLD'), strpos(s, 'zz'), strpos('xHELLO', s) from c where id = 1`, "[7 0 0]"},
		{`select strpos('ABC'::citext, 'b'), strpos('ABC', 'b'::citext)`, "[2 2]"},
		{`select replace(s, 'O', '0'), replace(s, 'world', 'There') from c where id = 1`, "[Hell0 W0rld Hello There]"},
		{`select replace(s, 'x', '-') from c where id = 2`, "[a-b-C]"},
		// regexp_replace's replacement escapes: \& is the match.
		{`select replace(s, 'B', '[\&]') from c where id = 2`, "[aX[b]xC]"},
		// The needle is literal: regex metacharacters match themselves.
		{`select replace('a.B.c'::citext, '.b', '!')`, "[a!.c]"},
		{`select split_part(s, 'X', 1), split_part(s, 'X', 2), split_part(s, 'X', 3) from c where id = 2`, "[a b C]"},
		// An array subscript, as the extension reads it: out of range,
		// zero or negative is NULL.
		{`select split_part(s, 'x', 4), split_part(s, 'x', 0), split_part(s, 'x', -1) from c where id = 2`, "[<nil> <nil> <nil>]"},
		{`select split_part(s, ' w', 2) from c where id = 1`, "[orld]"},
		{`select translate(s, 'LO', '10') from c where id = 1`, "[He110 W0r1d]"},
		// NULL in, NULL out.
		{`select strpos(s, 'a'), replace(s, 'a', 'b'), split_part(s, 'a', 1), translate(s, 'a', 'b') from c where id = 3`,
			"[<nil> <nil> <nil> <nil>]"},
		// Against a text argument the text versions apply: case matters,
		// as in Postgres (text does not cast to citext implicitly).
		{`select strpos(s, t), replace(s, t, '-') from c where id = 1`, "[0 Hello World]"},
		{`select replace(s, t, '-'), split_part(s, t, 2) from c where id = 2`, "[aXb-C C]"},
		{`select strpos('ABC'::text, 'b'), replace('ABC', 'b', 'x')`, "[0 ABC]"},
		// translate itself, for text.
		{`select translate('abcabc', 'ab', 'X'), translate('12345', '143', 'ax'), translate('héllo', 'é', 'e')`, "[XcXc a2x5 hello]"},
	}
	for _, c := range cases {
		res := exec(t, d, c.q)
		if got := fmt.Sprint(res.Rows[0]); got != c.want {
			t.Errorf("%s: %s, want %s", c.q, got, c.want)
		}
	}
	// The column keeps the function's name; the internal citext version
	// cannot be called by name.
	res := exec(t, d, `select replace(s, 'o', '0'), split_part(s, 'o', 1) from c where id = 1`)
	if strings.Join(res.Cols, ",") != "replace,split_part" {
		t.Errorf("columns: %v", res.Cols)
	}
	if _, err := d.Exec(`select replace~ci('a', 'b', 'c')`); err == nil {
		t.Error("replace~ci must not be callable")
	}
	if _, err := d.Exec(`select translate('a', 'b')`); err == nil || !strings.Contains(err.Error(), "does not exist") {
		t.Errorf("translate arity: %v", err)
	}
}
