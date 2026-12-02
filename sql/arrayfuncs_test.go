package sql

// N-090: array_cat, array_append, array_prepend, array_remove,
// array_position and cardinality. See arrayfuncs.go. Every expected
// value and refusal here was checked against Postgres 17 (bytdb names
// an integer literal's type bigint where Postgres says integer).

import (
	"reflect"
	"strings"
	"testing"

	"github.com/rohanthewiz/bytdb"
)

// TestArrayFuncsColumn runs each call over seedArrayConcat's rows: ids
// 1, 2, 3 with tags {a,b} / NULL / {}, s x / NULL / y, c Ci / NULL /
// NULL.
func TestArrayFuncsColumn(t *testing.T) {
	d := openDB(t)
	seedArrayConcat(t, d)
	cases := []struct {
		expr string
		want []any
	}{
		// array_cat: a NULL side returns the other; an untyped argument
		// is an array literal (NULL a NULL array).
		{`array_cat(tags, tags)`, []any{"{a,b,a,b}", nil, "{}"}},
		{`array_cat(tags, '{c}')`, []any{"{a,b,c}", "{c}", "{c}"}},
		{`array_cat(tags, null)`, []any{"{a,b}", nil, "{}"}},
		{`array_cat(null, tags)`, []any{"{a,b}", nil, "{}"}},
		// array_append / array_prepend: the untyped argument in the
		// element position is an element — where tags || 'c' would read
		// it as a malformed array literal and tags || NULL as a NULL
		// array.
		{`array_append(tags, 'c')`, []any{"{a,b,c}", "{c}", "{c}"}},
		{`array_append(tags, null)`, []any{"{a,b,NULL}", "{NULL}", "{NULL}"}},
		{`array_append(tags, s)`, []any{"{a,b,x}", "{NULL}", "{y}"}},
		{`array_append(tags, c)`, []any{"{a,b,Ci}", "{NULL}", "{NULL}"}},
		{`array_prepend('c', tags)`, []any{"{c,a,b}", "{c}", "{c}"}},
		{`array_prepend(null, tags)`, []any{"{NULL,a,b}", "{NULL}", "{NULL}"}},
		{`array_prepend(s, tags)`, []any{"{x,a,b}", "{NULL}", "{y}"}},
		// Schema-qualified, as psql writes it.
		{`pg_catalog.array_append(tags, 'c')`, []any{"{a,b,c}", "{c}", "{c}"}},
		// array_remove: every match goes; NULL removes the NULLs; a NULL
		// array is NULL. citext beside text is text, so case matters.
		{`array_remove(tags, 'a')`, []any{"{b}", nil, "{}"}},
		{`array_remove(tags, s)`, []any{"{a,b}", nil, "{}"}},
		{`array_remove(array_append(tags, null), null)`, []any{"{a,b}", "{}", "{}"}},
		{`array_remove(tags, 'A'::citext)`, []any{"{a,b}", nil, "{}"}},
		// array_position: 1-based, from an optional start; NULL finds the
		// first NULL.
		{`array_position(tags, 'b')`, []any{int64(2), nil, nil}},
		{`array_position(array_cat(tags, tags), 'a', 2)`, []any{int64(3), nil, nil}},
		{`array_position(array_append(tags, null), null)`, []any{int64(3), int64(1), int64(1)}},
		{`array_position(tags, c)`, []any{nil, nil, nil}},
		// cardinality: NULLs count, an empty array is 0, a NULL one NULL.
		{`cardinality(tags)`, []any{int64(2), nil, int64(0)}},
		{`cardinality(array_append(tags, s))`, []any{int64(3), int64(1), int64(1)}},
	}
	for _, c := range cases {
		got := colValues(t, d, `select `+c.expr+` from ac order by id`)
		if !reflect.DeepEqual(got, c.want) {
			t.Errorf("%s: got %#v, want %#v", c.expr, got, c.want)
		}
	}
}

// TestArrayFuncsTyped: element types other than text. One element type
// is resolved across the arguments, widening as || does, and
// array_remove and array_position compare with that type's equality,
// not the elements' text: 1.50 is 1.5, 1 day is 24 hours.
func TestArrayFuncsTyped(t *testing.T) {
	d := openDB(t)
	cases := []struct {
		expr string
		want any
	}{
		{`array_append(array[1, 2], '3')`, "{1,2,3}"},
		{`array_append(array[1, 2], 2.5)`, "{1,2,2.5}"},
		{`array_prepend(1.5, array[1, 2])`, "{1.5,1,2}"},
		{`array_append(array[1.50], 2::float8)`, "{1.5,2}"},
		{`array_cat(array[1], array[2.5])`, "{1,2.5}"},
		{`array_cat(array[1, 2], array[3])`, "{1,2,3}"},
		{`array_cat(array[1], '{2,3}')`, "{1,2,3}"},
		{`array_append(array[date '2024-01-01'], timestamptz '2024-01-02 00:00:00+00')`,
			`{"2024-01-01 00:00:00+00","2024-01-02 00:00:00+00"}`},
		// Two untyped arguments resolve to text, as Postgres resolves
		// two unknowns of the anycompatible family.
		{`array_cat('{a}', '{b}')`, "{a,b}"},
		{`array_append('{a}', 'x')`, "{a,x}"},
		{`array_append(null, 'x')`, "{x}"},
		{`array_cat(null, null)`, nil},
		{`array_remove('{a,b}', 'a')`, "{b}"},
		{`array_remove(null, null)`, nil},
		// Typed comparison.
		{`array_remove(array[1.50, 2.5, 1.5], 1.5)`, "{2.5}"},
		{`array_remove(array[1, 2, 1], 1)`, "{2}"},
		{`array_remove(array[1, 2, 3], 2.0)`, "{1,3}"},
		{`array_remove(array[1, 2], 1::numeric)`, "{2}"},
		{`array_remove(array[0.0::float8, 'NaN'::float8], 'NaN')`, "{0}"},
		{`array_remove(array[true, null, false], null)`, "{t,f}"},
		{`array_remove(array['A'::citext, 'b'], 'a')`, "{b}"},
		{`array_position(array[interval '1 day', interval '2 hours'], interval '24 hours')`, int64(1)},
		{`array_position(array['2020-01-01'::date], '2020-01-01'::timestamptz)`, int64(1)},
		{`array_position(array[1.5, 2], 2)`, int64(2)},
		// Where the search starts: below 1 is the first element, past the
		// end finds nothing; a NULL array is NULL even with a NULL start.
		{`array_position(array[1, 2], 2, -3)`, int64(2)},
		{`array_position(array[1, 2], 2, 0)`, int64(2)},
		{`array_position(array[1, 2], 2, 5)`, nil},
		{`array_position(array[1, 2, 3], 3, '2')`, int64(3)},
		{`array_position(array['a', null], null)`, int64(2)},
		{`array_position(null::text[], 'a', null)`, nil},
		{`array_position(null, null)`, nil},
		{`cardinality(array[]::text[])`, int64(0)},
		{`cardinality('{a,b}'::text[])`, int64(2)},
		{`cardinality(array_remove(array['a', null], null))`, int64(1)},
		// Nesting: each call's result is a text[] for the next.
		{`array_append(array_remove(array['a', 'b'], 'a'), 'z')`, "{b,z}"},
		{`array_length(array_remove(array['a', 'b', 'a'], 'a'), 1)`, int64(1)},
		{`array_to_string(array_prepend('z', array['a', 'b']), '-')`, "z-a-b"},
	}
	for _, c := range cases {
		if got := oneRow(t, d, `select `+c.expr)[0]; !reflect.DeepEqual(got, c.want) {
			t.Errorf("%s: got %#v, want %#v", c.expr, got, c.want)
		}
	}
}

// TestArrayFuncsRefusals: Postgres's 42883 for an argument of the wrong
// shape or an element type the array cannot take, its parse-time
// errors for a malformed literal, and its two errors particular to
// these functions.
func TestArrayFuncsRefusals(t *testing.T) {
	d := openDB(t)
	seedArrayConcat(t, d)
	cases := []struct{ q, want string }{
		{`select array_cat(tags, 'c') from ac`, `malformed array literal: "c"`},
		{`select array_append(tags, tags) from ac`, `function array_append(text[], text[]) does not exist`},
		{`select array_prepend(tags, tags) from ac`, `function array_prepend(text[], text[]) does not exist`},
		{`select array_cat(tags, s) from ac`, `function array_cat(text[], text) does not exist`},
		{`select array_append(tags, 1) from ac`, `function array_append(text[], bigint) does not exist`},
		{`select array_append(s, 'x') from ac`, `function array_append(text, unknown) does not exist`},
		{`select array_append(1, 2)`, `function array_append(bigint, bigint) does not exist`},
		{`select array_prepend(array[1], 2)`, `function array_prepend(bigint[], bigint) does not exist`},
		{`select array_cat(array[1], 2)`, `function array_cat(bigint[], bigint) does not exist`},
		{`select array_cat(array[1], array['a'])`, `function array_cat(bigint[], text[]) does not exist`},
		{`select array_cat(array[1], tags) from ac`, `function array_cat(bigint[], text[]) does not exist`},
		{`select array_remove(tags, 1) from ac`, `function array_remove(text[], bigint) does not exist`},
		{`select array_position(tags, 1) from ac`, `function array_position(text[], bigint) does not exist`},
		{`select array_position(array[1, 2, 3], 3, 2.5)`, `function array_position(bigint[], bigint, numeric) does not exist`},
		{`select cardinality(s) from ac`, `function cardinality(text) does not exist`},
		{`select array_cat()`, `function array_cat() does not exist`},
		{`select array_append(tags) from ac`, `function array_append(text[]) does not exist`},
		{`select array_remove(tags, 'a', 'b') from ac`, `function array_remove(text[], unknown, unknown) does not exist`},
		{`select cardinality(tags, tags) from ac`, `function cardinality(text[], text[]) does not exist`},
		// An untyped element converts to the array's element type at
		// typing, so a bad one is refused before any row is read.
		{`select array_append(array[1, 2], 'x')`, `invalid input syntax for type int`},
		{`select array_remove(array[1, 2], 'x')`, `invalid input syntax for type int`},
		{`select array_position(array[1, 2, 3], 3, 'x')`, `invalid input syntax for type int`},
		// anyarray has no text default for an unknown: Postgres's 42804.
		{`select cardinality('{a,b}')`, `could not determine polymorphic type because input has type unknown`},
		{`select cardinality(null)`, `could not determine polymorphic type because input has type unknown`},
		// 22004.
		{`select array_position(array['a'], 'a', null)`, `initial position must not be null`},
	}
	for _, c := range cases {
		_, err := d.Exec(c.q)
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: err = %v, want %q", c.q, err, c.want)
		}
	}
}

// TestArrayFuncsStatements: the calls in DML and views, with bound
// parameters and as prepared statements run again; their column
// names, result types, placeholder types and EXPLAIN text.
func TestArrayFuncsStatements(t *testing.T) {
	d := openDB(t)
	seedArrayConcat(t, d)

	// A call names its column, as in Postgres; the concatenating three
	// are typed as || but keep the name they were written with.
	res, err := d.Exec(`select array_append(tags, 'c'), array_cat(tags, tags), array_prepend('z', tags),
		array_remove(tags, 'a'), array_position(array[1.5], 1.50), cardinality(tags) from ac where id = 1`)
	if err != nil {
		t.Fatal(err)
	}
	wantCols := []string{"array_append", "array_cat", "array_prepend", "array_remove", "array_position", "cardinality"}
	if !reflect.DeepEqual(res.Cols, wantCols) {
		t.Errorf("cols %v, want %v", res.Cols, wantCols)
	}
	wantTypes := []bytdb.ColType{bytdb.TTextArray, bytdb.TTextArray, bytdb.TTextArray, bytdb.TTextArray, bytdb.TInt, bytdb.TInt}
	if !reflect.DeepEqual(res.Types, wantTypes) {
		t.Errorf("types %v, want %v", res.Types, wantTypes)
	}
	wantRow := []any{"{a,b,c}", "{a,b,a,b}", "{z,a,b}", "{b}", int64(1), int64(2)}
	if !reflect.DeepEqual(res.Rows, [][]any{wantRow}) {
		t.Errorf("rows %#v, want %#v", res.Rows, wantRow)
	}

	// DML and a view body.
	if got := oneRow(t, d, `update ac set tags = array_append(tags, s) where id = 1 returning tags`)[0]; got != "{a,b,x}" {
		t.Errorf("update append: %#v", got)
	}
	if got := oneRow(t, d, `update ac set tags = array_remove(tags, 'a') where id = 1 returning tags`)[0]; got != "{b,x}" {
		t.Errorf("update remove: %#v", got)
	}
	exec(t, d, `create view acv as select id, array_prepend(s, tags) as p, cardinality(tags) as n from ac`)
	if got := oneRow(t, d, `select p, n from acv where id = 3`); !reflect.DeepEqual(got, []any{"{y}", int64(0)}) {
		t.Errorf("view: %#v", got)
	}

	// A bound parameter in an element position is an element: a string
	// appends, NULL appends a NULL (tags || $1 would read both as
	// arrays); in an array position it is an array.
	for _, c := range []struct {
		q    string
		args []any
		want any
	}{
		{`select array_append(tags, $1) from ac where id = 3`, []any{"c"}, "{c}"},
		{`select array_append(tags, $1) from ac where id = 3`, []any{nil}, "{NULL}"},
		{`select array_prepend($1, tags) from ac where id = 3`, []any{"c"}, "{c}"},
		{`select array_cat(tags, $1) from ac where id = 3`, []any{"{p,q}"}, "{p,q}"},
		{`select array_remove(tags, $1) from ac where id = 1`, []any{"b"}, "{x}"},
		{`select array_position(tags, $1, $2) from ac where id = 1`, []any{"x", int64(1)}, int64(2)},
		{`select array_remove($1, 'a')`, []any{"{a,b}"}, "{b}"},
	} {
		if got := oneRow(t, d, c.q, c.args...)[0]; got != c.want {
			t.Errorf("%s %#v: %#v, want %#v", c.q, c.args, got, c.want)
		}
	}

	// Placeholders are described with the type they take: the array
	// position text[], an element the array's element type, a start
	// position an integer.
	st, err := d.Prepare(`select array_append(tags, $1), array_cat(tags, $2), array_position(array[1, 2], $3, $4) from ac`)
	if err != nil {
		t.Fatal(err)
	}
	info, err := st.DescribeParams(nil)
	if err != nil {
		t.Fatal(err)
	}
	wantParams := []bytdb.ColType{bytdb.TString, bytdb.TTextArray, bytdb.TInt, bytdb.TInt}
	if !reflect.DeepEqual(info.Params, wantParams) {
		t.Errorf("params %v, want %v", info.Params, wantParams)
	}

	// A prepared statement types its tree again at each execution; the
	// second run must read every argument as the first did (an untyped
	// pair is text, a NULL element an element).
	st, err = d.Prepare(`select array_cat('{a}', '{b}'), array_cat(null, null), array_append(tags, null), array_append(null, 'x') from ac where id = 3`)
	if err != nil {
		t.Fatal(err)
	}
	for run := 1; run <= 2; run++ {
		res, err := st.Exec()
		if err != nil {
			t.Fatalf("run %d: %v", run, err)
		}
		if want := []any{"{a,b}", nil, "{NULL}", "{x}"}; !reflect.DeepEqual(res.Rows, [][]any{want}) {
			t.Errorf("run %d: %#v, want %#v", run, res.Rows, want)
		}
	}

	// EXPLAIN shows each call as written: a concatenating one is not
	// shown as its ||, and a comparison variant (array_position~numeric)
	// under its own name.
	plan := strings.Join(explainLines(t, d, `explain select id from ac where cardinality(array_append(tags, 'c')) > 2
		and array_position(array[1.5], 1.50) = 1 and array_remove(tags, s) is not null`), "\n")
	for _, want := range []string{"cardinality(array_append(tags, 'c'))", "array_position(ARRAY[1.5], 1.50)", "array_remove(tags, s)"} {
		if !strings.Contains(plan, want) {
			t.Errorf("EXPLAIN lacks %q:\n%s", want, plan)
		}
	}
}

// TestWindowOrderByTyped: a window's ORDER BY goes through the typing
// pass. It did not, so array_cat there was an unknown function at run
// time, and || over arrays fell back to joining their text. Checked
// against Postgres 17.
func TestWindowOrderByTyped(t *testing.T) {
	d := openDB(t)
	exec(t, d, `create table wo (id int primary key, tags text[], s text)`)
	exec(t, d, `insert into wo values (1, '{a}', 'x'), (2, '{a}', 'x'), (3, '{b,c}', null)`)
	res := exec(t, d, `select id, row_number() over (order by cardinality(array_cat(tags, tags)) desc, id),
		rank() over (order by array_append(tags, s)), rank() over (order by tags || tags desc) from wo order by id`)
	want := [][]any{
		{int64(1), int64(2), int64(1), int64(2)},
		{int64(2), int64(3), int64(1), int64(2)},
		{int64(3), int64(1), int64(3), int64(1)},
	}
	if !reflect.DeepEqual(res.Rows, want) {
		t.Fatalf("got %v, want %v", res.Rows, want)
	}
}
