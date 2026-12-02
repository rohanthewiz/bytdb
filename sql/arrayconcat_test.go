package sql

// N-088: || over arrays is array_cat, array_append or array_prepend, as
// in Postgres, not concatenation of the arrays' text. See
// arrayconcat.go. Every expected value here was checked against
// Postgres 17.

import (
	"strings"
	"testing"

	"github.com/rohanthewiz/bytdb"
)

func seedArrayConcat(t *testing.T, d *DB) {
	t.Helper()
	exec(t, d, `create table ac (id int primary key, tags text[], s text, c citext)`)
	exec(t, d, `insert into ac values (1, '{a,b}', 'x', 'Ci'), (2, null, null, null), (3, '{}', 'y', null)`)
}

// colValues runs q and returns its first column, row by row.
func colValues(t *testing.T, d *DB, q string, args ...any) []any {
	t.Helper()
	res, err := d.Exec(q, args...)
	if err != nil {
		t.Fatalf("%s: %v", q, err)
	}
	out := make([]any, len(res.Rows))
	for i, r := range res.Rows {
		out[i] = r[0]
	}
	return out
}

func TestArrayConcatColumn(t *testing.T) {
	d := openDB(t)
	seedArrayConcat(t, d)
	// Rows are ids 1, 2, 3: tags {a,b} / NULL / {}, s x / NULL / y.
	cases := []struct {
		expr string
		want []any
	}{
		// array || array: array_cat. A NULL side returns the other side;
		// two NULLs are NULL.
		{`tags || tags`, []any{"{a,b,a,b}", nil, "{}"}},
		{`tags || array['c']`, []any{"{a,b,c}", "{c}", "{c}"}},
		{`array['c'] || tags`, []any{"{c,a,b}", "{c}", "{c}"}},
		{`tags || null::text[]`, []any{"{a,b}", nil, "{}"}},
		{`tags || array[null]`, []any{"{a,b,NULL}", "{NULL}", "{NULL}"}},
		// An untyped literal beside an array is an array: NULL is a NULL
		// array, '{c,d}' an array literal.
		{`tags || null`, []any{"{a,b}", nil, "{}"}},
		{`null || tags`, []any{"{a,b}", nil, "{}"}},
		{`tags || '{c,d}'`, []any{"{a,b,c,d}", "{c,d}", "{c,d}"}},
		{`tags || '{"a b",c}'`, []any{`{a,b,"a b",c}`, `{"a b",c}`, `{"a b",c}`}},
		{`tags || '{}'`, []any{"{a,b}", "{}", "{}"}},
		// array || element: array_append; element || array:
		// array_prepend. A NULL array takes the element alone; a NULL
		// element is a NULL entry.
		{`tags || s`, []any{"{a,b,x}", "{NULL}", "{y}"}},
		{`s || tags`, []any{"{x,a,b}", "{NULL}", "{y}"}},
		{`tags || null::text`, []any{"{a,b,NULL}", "{NULL}", "{NULL}"}},
		{`null::text || tags`, []any{"{NULL,a,b}", "{NULL}", "{NULL}"}},
		{`tags || 'c'::text`, []any{"{a,b,c}", "{c}", "{c}"}},
		{`tags || 'a'::varchar`, []any{"{a,b,a}", "{a}", "{a}"}},
		// An element's text is quoted as array_out quotes it.
		{`tags || 'null'::text`, []any{`{a,b,"null"}`, `{"null"}`, `{"null"}`}},
		{`tags || '"q"'::text`, []any{`{a,b,"\"q\""}`, `{"\"q\""}`, `{"\"q\""}`}},
		// citext is text here (its implicit cast); CASE and coalesce over
		// untyped literals are text, so they append.
		{`tags || c`, []any{"{a,b,Ci}", "{NULL}", "{NULL}"}},
		{`tags || case when true then 'a' else 'b' end`, []any{"{a,b,a}", "{a}", "{a}"}},
		{`tags || coalesce(null, 'q')`, []any{"{a,b,q}", "{q}", "{q}"}},
		// Chains: each || decides from its own operands. 'z' || 'q' is
		// text first, then prepended.
		{`'z' || 'q' || tags`, []any{"{zq,a,b}", "{zq}", "{zq}"}},
		{`tags || (s || 'q')`, []any{"{a,b,xq}", "{NULL}", "{yq}"}},
		{`tags || tags || s || tags`, []any{"{a,b,a,b,x,a,b}", "{NULL}", "{y}"}},
		// The result is a real text[]: comparable, and functions see
		// its elements.
		{`tags = tags || '{}'`, []any{true, nil, true}},
		{`array_length(tags || s, 1)`, []any{int64(3), int64(1), int64(1)}},
		{`array_to_string(s || tags, '-')`, []any{"x-a-b", "", "y"}},
	}
	for _, c := range cases {
		q := `select ` + c.expr + ` from ac order by id`
		got := colValues(t, d, q)
		if len(got) != len(c.want) {
			t.Fatalf("%s: %d rows, want %d", q, len(got), len(c.want))
		}
		for i := range got {
			if got[i] != c.want[i] {
				t.Errorf("%s: row %d = %#v, want %#v", q, i+1, got[i], c.want[i])
			}
		}
	}
}

func TestArrayConcatConstructors(t *testing.T) {
	d := openDB(t)
	cases := []struct{ q, want string }{
		{`select array['a'] || array['b']`, `{a,b}`},
		{`select array['a'] || null`, `{a}`},
		{`select array[null] || 'x'::text`, `{NULL,x}`},
		{`select null::text[] || null::text`, `{NULL}`},
		// ARRAY(SELECT ...) is an array operand too.
		{`select array(select 'q') || array['a']`, `{q,a}`},
		// Non-text elements: the element joins the array's element type
		// and renders through it, as array_out does.
		{`select array[1, 2] || 3`, `{1,2,3}`},
		{`select array[1, 2] || array[3]`, `{1,2,3}`},
		{`select 1 || (2 || array[3])`, `{1,2,3}`},
		{`select array[1] || 2 || 3`, `{1,2,3}`},
		{`select array[true] || false`, `{t,f}`},
		{`select array[1] || null`, `{1}`},
		{`select array[1] || null::int`, `{1,NULL}`},
		{`select null::int || array[1]`, `{NULL,1}`},
		{`select array[1] || '{2}'`, `{1,2}`},
		// Widening: integer -> numeric -> float8, date -> timestamp. A
		// constructor's own elements widen too (1.50 as float8 is 1.5).
		{`select array[1] || 2.5`, `{1,2.5}`},
		{`select array[2.5] || 1`, `{2.5,1}`},
		{`select array[1] || array[2.5]`, `{1,2.5}`},
		{`select array[1.50] || 2::float8`, `{1.5,2}`},
		{`select array[date '2024-03-05'] || timestamptz '2024-03-06 10:00+00'`,
			`{"2024-03-05 00:00:00+00","2024-03-06 10:00:00+00"}`},
		{`select array[timestamptz '2024-03-06 10:00+00'] || date '2024-03-05'`,
			`{"2024-03-06 10:00:00+00","2024-03-05 00:00:00+00"}`},
	}
	for _, c := range cases {
		row := oneRow(t, d, c.q)
		if row[0] != c.want {
			t.Errorf("%s = %#v, want %q", c.q, row[0], c.want)
		}
	}
}

// TestArrayConcatRefusals: an untyped literal that is no array literal
// is malformed (Postgres reads it as an array, not an element), and a
// typed element of another type has no operator (42883).
func TestArrayConcatRefusals(t *testing.T) {
	d := openDB(t)
	seedArrayConcat(t, d)
	cases := []struct{ q, want string }{
		{`select tags || 'c' from ac`, `malformed array literal: "c"`},
		{`select 'c' || tags from ac`, `malformed array literal: "c"`},
		{`select tags || tags || 'z' from ac`, `malformed array literal: "z"`},
		{`select array['a'] || 'b'`, `malformed array literal: "b"`},
		{`select array[1, 2] || '3'`, `malformed array literal: "3"`},
		{`select tags || 1 from ac`, `operator does not exist: text[] || bigint`},
		{`select 1 || tags from ac`, `operator does not exist: bigint || text[]`},
		{`select tags || now() from ac`, `operator does not exist: text[] || timestamp with time zone`},
		{`select tags || array[1] from ac`, `operator does not exist: text[] || bigint[]`},
		{`select array['x'] || 1`, `operator does not exist: text[] || bigint`},
		{`select array[1] || 'x'::text`, `operator does not exist: bigint[] || text`},
	}
	for _, c := range cases {
		_, err := d.Exec(c.q)
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: err = %v, want %q", c.q, err, c.want)
		}
	}
}

// TestArrayConcatStatements: the operator in DML, views, aggregates,
// windows and with bound parameters, and the result described as
// text[].
func TestArrayConcatStatements(t *testing.T) {
	d := openDB(t)
	seedArrayConcat(t, d)

	// UPDATE ... SET tags = tags || ... is the everyday use.
	if got := oneRow(t, d, `update ac set tags = tags || s where id = 1 returning tags`)[0]; got != "{a,b,x}" {
		t.Errorf("update append: %#v", got)
	}
	if got := oneRow(t, d, `update ac set tags = tags || '{q}' where id = 2 returning tags`)[0]; got != "{q}" {
		t.Errorf("update NULL || array: %#v", got)
	}
	if got := oneRow(t, d, `insert into ac (id, tags) values (4, array['n'] || 'm'::text) returning tags`)[0]; got != "{n,m}" {
		t.Errorf("insert: %#v", got)
	}
	if got := colValues(t, d, `select id from ac where tags || 'w'::text = '{a,b,x,w}'`); len(got) != 1 || got[0] != int64(1) {
		t.Errorf("where: %v", got)
	}

	// A view body, an aggregate's result, a window query's select list.
	exec(t, d, `create view acv as select id, tags || s as ts from ac`)
	if got := oneRow(t, d, `select ts from acv where id = 3`)[0]; got != "{y}" {
		t.Errorf("view: %#v", got)
	}
	if got := oneRow(t, d, `select array_agg(s order by id) || 'k'::text from ac where id <> 2`)[0]; got != "{x,y,NULL,k}" {
		t.Errorf("array_agg || element: %#v", got)
	}
	if got := colValues(t, d, `select tags || s from (select id, tags, s, row_number() over (order by id) rn from ac) w where rn = 1`); len(got) != 1 || got[0] != "{a,b,x,x}" {
		t.Errorf("window: %v", got)
	}
	if got := colValues(t, d, `select tags || s, row_number() over (order by id) from ac where id = 3`); len(got) != 1 || got[0] != "{y}" {
		t.Errorf("window select list: %v", got)
	}

	// A bound parameter beside an array is an array: a []string, a
	// '{...}' string, or NULL; a bare string is malformed.
	for _, c := range []struct {
		arg  any
		want any
	}{
		{[]string{"c", "d e"}, `{c,"d e"}`},
		{"{p1,p2}", "{p1,p2}"},
		{nil, "{}"},
	} {
		if got := oneRow(t, d, `select tags || $1 from ac where id = 3`, c.arg)[0]; got != c.want {
			t.Errorf("param %#v: %#v, want %#v", c.arg, got, c.want)
		}
	}
	if _, err := d.Exec(`select tags || $1 from ac where id = 3`, "c"); err == nil ||
		!strings.Contains(err.Error(), "malformed array literal") {
		t.Errorf("param 'c': err = %v", err)
	}

	// Described as text[]: it used to be text.
	res, err := d.Exec(`select tags || s, array[1] || 2 from ac where id = 1`)
	if err != nil {
		t.Fatal(err)
	}
	for i, typ := range res.Types {
		if typ != bytdb.TTextArray {
			t.Errorf("column %d described as %q, want text[]", i+1, typ)
		}
	}
}
