package sql

import (
	"cmp"
	"fmt"
	"math/rand"
	"strings"
	"testing"

	"github.com/rohanthewiz/bytdb"
)

// refArrayCmp is Postgres's array_cmp for one-dimensional text arrays
// under the C collation, written directly over the elements: element by
// element, a NULL after every value and equal to another NULL, and a
// shorter array first when it is a prefix of the other.
func refArrayCmp(a, b []any) int {
	for i := 0; i < len(a) && i < len(b); i++ {
		x, y := a[i], b[i]
		switch {
		case x == nil && y == nil:
			continue
		case x == nil:
			return 1
		case y == nil:
			return -1
		}
		if c := cmp.Compare(x.(string), y.(string)); c != 0 {
			return c
		}
	}
	return cmp.Compare(len(a), len(b))
}

// TestN139KeyMatchesArrayCmp: textArrayKey's bytewise order is
// refArrayCmp's, over random arrays built from a small alphabet that
// makes prefixes, NULLs, empty strings, quotes, backslashes and the
// characters that force quoting (space, comma, braces) common.
func TestN139KeyMatchesArrayCmp(t *testing.T) {
	rng := rand.New(rand.NewSource(139))
	alphabet := []string{"a", "b", "a b", " ", ",", "{", "}", `"`, `\`, "", "ab", "NULL", "é", "\x01"}
	gen := func() []any {
		n := rng.Intn(4)
		out := make([]any, n)
		for i := range out {
			if rng.Intn(6) == 0 {
				continue // nil: a NULL element
			}
			var b strings.Builder
			for k := rng.Intn(3); k >= 0; k-- {
				b.WriteString(alphabet[rng.Intn(len(alphabet))])
			}
			out[i] = b.String()
		}
		return out
	}
	for i := 0; i < 20000; i++ {
		a, b := gen(), gen()
		la, lb := bytdb.FormatTextArray(a), bytdb.FormatTextArray(b)
		want := refArrayCmp(a, b)
		if got := compareTextArrays(la, lb); got != want {
			t.Fatalf("compare(%s, %s) = %d, want %d", la, lb, got, want)
		}
	}
	// A value that is not an array literal falls back to its text.
	if got := compareTextArrays("x", "y"); got != -1 {
		t.Errorf("fallback compare = %d", got)
	}
}

// TestN139Queries: the ordering operators, every sort path, min/max and
// greatest/least order text[] element by element, as PG17 does (each
// expectation was checked against it).
func TestN139Queries(t *testing.T) {
	d := openDB(t)
	exec(t, d, `create table ta (id int primary key, v text[], g int)`)
	exec(t, d, `create index ta_v on ta (v)`)
	exec(t, d, `insert into ta values (1, '{"a b"}', 1), (2, '{a}', 1), (3, '{ac}', 2), (4, '{"i "}', 2),
		(5, '{NULL,a}', 1), (6, '{a,NULL}', 2), (7, '{}', 1), (8, null, 2)`)
	ids := func(r *Result) string {
		var out []string
		for _, row := range r.Rows {
			out = append(out, fmt.Sprint(row[0]))
		}
		return strings.Join(out, " ")
	}
	cases := []struct{ q, want string }{
		// The operators, on constructors, literals and a column.
		{`select array['a b'] < array['a']`, "false"},
		{`select array['a', null] > array['a', 'b']`, "true"},
		{`select array[]::text[] < array['a']`, "true"},
		{`select array[null]::text[] < array['z']`, "false"},
		{`select array['a'] >= array['a']`, "true"},
		// Sorts: plain, the ordered-scan guard (an index on v), top-N,
		// DISTINCT, set operation, grouped, window, in an aggregate.
		{`select id from ta order by v, id`, "7 2 6 1 3 4 5 8"},
		{`select id from ta order by v limit 4`, "7 2 6 1"},
		{`select id from ta order by v desc nulls last, id limit 3`, "5 4 3"},
		{`select distinct v from ta order by v limit 3`, "{} {a} {a,NULL}"},
		{`select v from ta union select '{b}'::text[] order by 1 limit 6`, `{} {a} {a,NULL} {"a b"} {ac} {b}`},
		{`select max(v) m from ta group by g order by m`, `{"i "} {NULL,a}`},
		{`select string_agg(id::text, ',' order by v) from ta`, "7,2,6,1,3,4,5,8"},
		{`select row_number() over (order by v) from ta order by id`, "4 2 5 6 7 3 1 8"},
		// min/max, plain and over a sliding window frame.
		{`select max(v) from ta`, "{NULL,a}"},
		{`select min(v) from ta where id < 7`, "{a}"},
		{`select max(v) over (order by id rows between 1 preceding and 1 following) from ta order by id`,
			`{"a b"} {ac} {"i "} {NULL,a} {NULL,a} {NULL,a} {a,NULL} {}`},
		{`select greatest(array['a b'], array['a'], array['ac'])`, "{ac}"},
		{`select least(array['a b'], array['a'])`, "{a}"},
		// WHERE leaves, either way round, BETWEEN and a join condition.
		{`select id from ta where v < '{b}' order by id`, "1 2 3 6 7"},
		{`select id from ta where '{b}' > v order by id`, "1 2 3 6 7"},
		{`select id from ta where v between '{a}' and '{ac}' order by id`, "1 2 3 6"},
		{`select b.id from ta a join ta b on a.v < b.v where a.id = 2 order by 1`, "1 3 4 5 6"},
	}
	for _, c := range cases {
		if got := ids(exec(t, d, c.q)); got != c.want {
			t.Errorf("%s\n got  %s\n want %s", c.q, got, c.want)
		}
	}
	// A placeholder compared with a text[] column takes its type.
	if got := ids(execArgs(t, d, `select id from ta where v < $1 order by id`, "{b}")); got != "1 2 3 6 7" {
		t.Errorf("v < $1: %s", got)
	}
	// = and <> are unchanged: canonical text equality is element equality.
	if got := ids(exec(t, d, `select id from ta where v = '{ a , NULL }' order by id`)); got != "6" {
		t.Errorf("v = literal: %s", got)
	}
	// EXPLAIN shows the comparison as written, not the internal key.
	plan := fmt.Sprint(exec(t, d, `explain select id from ta where v < '{b}'`).Rows)
	if strings.Contains(plan, "array_key") || !strings.Contains(plan, "v < '{b}'") {
		t.Errorf("explain: %s", plan)
	}
}
