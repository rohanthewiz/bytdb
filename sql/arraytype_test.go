package sql

// N-079: ARRAY[...] and ARRAY(SELECT ...) render each element through
// its type's text output (array_out), after resolving the elements to
// one common type. See arraytype.go.

import (
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/rohanthewiz/bytdb"
)

func seedArrayTypes(t *testing.T, d *DB) {
	t.Helper()
	exec(t, d, `create table arr (id int primary key, ts timestamptz, d date, u uuid, b bool,
		iv interval, m money, by bytea, f float8, n numeric, c citext, tags text[])`)
	exec(t, d, `insert into arr values
		(1, '2024-03-05 10:30:00+00', '2024-03-05', 'a0eebc99-9c0b-4ef8-bb6d-6bb9bd380a11', true,
		 '1 day 2 hours', 1.5, '\x0102', 1e20, 1.50, 'Ci', null),
		(2, '2024-03-06 00:00:00+00', '2024-03-06', null, false,
		 '-3 mons', 0, '\x', 0.5, 2, null, null)`)
}

// oneRow runs q and returns its single row, failing otherwise.
func oneRow(t *testing.T, d *DB, q string, args ...any) []any {
	t.Helper()
	res, err := d.Exec(q, args...)
	if err != nil {
		t.Fatalf("%s: %v", q, err)
	}
	if len(res.Rows) != 1 {
		t.Fatalf("%s: %d rows, want 1: %v", q, len(res.Rows), res.Rows)
	}
	return res.Rows[0]
}

func TestArrayCtorTypedElements(t *testing.T) {
	d := openDB(t)
	seedArrayTypes(t, d)
	cases := []struct{ q, want string }{
		// Columns: the runtime int64/[]byte would print as a number or
		// as bytea text without the element's static type.
		{`select array[ts, ts] from arr where id = 1`, `{"2024-03-05 10:30:00+00","2024-03-05 10:30:00+00"}`},
		{`select array[d] from arr where id = 1`, `{2024-03-05}`},
		{`select array[u] from arr where id = 1`, `{a0eebc99-9c0b-4ef8-bb6d-6bb9bd380a11}`},
		{`select array[u] from arr where id = 2`, `{NULL}`},
		{`select array[m] from arr where id = 1`, `{$1.50}`},
		{`select array[b] from arr where id = 1`, `{t}`},
		{`select array[iv] from arr where id = 1`, `{"1 day 02:00:00"}`},
		{`select array[by] from arr where id = 1`, `{"\\x0102"}`},
		{`select array[f, f] from arr where id = 1`, `{1e+20,1e+20}`},
		{`select array[n] from arr where id = 1`, `{1.50}`},
		{`select array[c] from arr where id = 1`, `{Ci}`},
		// Literals and functions.
		{`select array[timestamptz '2024-03-05 10:30:00+00']`, `{"2024-03-05 10:30:00+00"}`},
		{`select array[date '2024-03-05', null]`, `{2024-03-05,NULL}`},
		{`select array['a0eebc99-9c0b-4ef8-bb6d-6bb9bd380a11'::uuid]`, `{a0eebc99-9c0b-4ef8-bb6d-6bb9bd380a11}`},
		{`select array[true, false]`, `{t,f}`},
		{`select array[money '1.5']`, `{$1.50}`},
		{`select array[current_date - current_date]`, `{0}`},
		// Untyped literals take the typed element's type and input form.
		{`select array[date '2024-03-05', '2024-3-6']`, `{2024-03-05,2024-03-06}`},
		{`select array[1, '5']`, `{1,5}`},
		// Narrower elements widen: date to timestamp, integer to numeric,
		// numeric to float8 (so 1.50 loses its scale, as in Postgres).
		{`select array[date '2024-03-05', timestamptz '2024-03-05 10:00+00']`, `{"2024-03-05 00:00:00+00","2024-03-05 10:00:00+00"}`},
		{`select array[d, ts] from arr where id = 1`, `{"2024-03-05 00:00:00+00","2024-03-05 10:30:00+00"}`},
		{`select array[1, 2.5]`, `{1,2.5}`},
		{`select array[1.50::numeric, 2::float8]`, `{1.5,2}`},
		// No typed element: text, as before.
		{`select array[null, null]`, `{NULL,NULL}`},
		{`select array['a b', 'c']`, `{"a b",c}`},
		// A real text element is left as it is beside a typed one (the
		// set-operation leniency; Postgres refuses text against integer).
		{`select array['x'::text, 1]`, `{x,1}`},
		// Functions over the constructed array see the element text.
		{`select array_to_string(array[d, d], ',') from arr where id = 1`, `2024-03-05,2024-03-05`},
		{`select unnest(array[date '2024-03-05'])`, `2024-03-05`},
	}
	for _, c := range cases {
		if got := oneRow(t, d, c.q)[0]; got != c.want {
			t.Errorf("%s = %v, want %s", c.q, got, c.want)
		}
	}
	// now() renders as a timestamp, not microseconds (the item's probe).
	got, _ := oneRow(t, d, `select array[now()]`)[0].(string)
	if !strings.HasPrefix(got, `{"`) || !strings.HasSuffix(got, `+00"}`) {
		t.Errorf("array[now()] = %q, want a quoted timestamptz", got)
	}
}

func TestArrayCtorNoCommonType(t *testing.T) {
	d := openDB(t)
	for _, c := range []struct{ q, want string }{
		{`select array[1, true]`, "ARRAY types bigint and boolean cannot be matched"},
		{`select array[date '2024-03-05', 1]`, "ARRAY types date and bigint cannot be matched"},
		{`select array['a0eebc99-9c0b-4ef8-bb6d-6bb9bd380a11'::uuid, date '2024-03-05']`, "ARRAY types uuid and date cannot be matched"},
		{`select array[money '1', 2]`, "ARRAY types money and bigint cannot be matched"},
		// A bad untyped literal fails as that type's input would.
		{`select array[1, 'a']`, "invalid input syntax"},
	} {
		_, err := d.Exec(c.q)
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: err %v, want %q", c.q, err, c.want)
		}
	}
	// op ANY(ARRAY[...]) types its elements against the left operand
	// instead, and compares values, never the array's text.
	d2 := openDB(t)
	seedArrayTypes(t, d2)
	res := exec(t, d2, `select id from arr where d = any(array[date '2024-03-06', '2024-03-05']) order by id`)
	if len(res.Rows) != 2 {
		t.Errorf("d = any(array[...]): %v", res.Rows)
	}
}

func TestArraySubqueryTypedElements(t *testing.T) {
	d := openDB(t)
	seedArrayTypes(t, d)
	cases := []struct{ q, want string }{
		// Inline path (no executor): the column's static type.
		{`select array(select d from arr)`, `{2024-03-05,2024-03-06}`},
		{`select array(select b from arr)`, `{t,f}`},
		{`select array(select u from arr where u is not null)`, `{a0eebc99-9c0b-4ef8-bb6d-6bb9bd380a11}`},
		{`select array(select date '2024-03-05')`, `{2024-03-05}`},
		// Executor path (ORDER BY ... LIMIT): the executed column's type.
		{`select array(select ts from arr order by id limit 1)`, `{"2024-03-05 10:30:00+00"}`},
		{`select array(select m from arr order by id desc)`, `{$0.00,$1.50}`},
		// A citext column used to turn the subquery argument into a cast,
		// and the call failed as "function array does not exist".
		{`select array(select c from arr where c is not null)`, `{Ci}`},
	}
	for _, c := range cases {
		if got := oneRow(t, d, c.q)[0]; got != c.want {
			t.Errorf("%s = %v, want %s", c.q, got, c.want)
		}
	}
	if got := oneRow(t, d, `select exists (select c from arr)`)[0]; got != true {
		t.Errorf("exists over a citext column = %v", got)
	}
}

// The window, set-returning and view rewrites copy the tree after the
// typed bind pass; ExArray.Types has to survive each copy.
func TestArrayCtorTypesSurviveRewrites(t *testing.T) {
	d := openDB(t)
	seedArrayTypes(t, d)
	exec(t, d, `create view av as select id, array[d, d + 1] a from arr`)
	for _, c := range []struct{ q, want string }{
		{`select array[d], row_number() over (order by id) from arr where id = 1`, `{2024-03-05}`},
		// The set-returning rewrite copies an ARRAY[...] only when a
		// set-returning call sits inside it.
		{`select array[d, unnest(array[1, 2])::text] from arr where id = 1 limit 1`, `{2024-03-05,1}`},
		{`select a from av where id = 1`, `{2024-03-05,2024-03-06}`},
		{`with c as (select array[u] a from arr where id = 1) select a from c`, `{a0eebc99-9c0b-4ef8-bb6d-6bb9bd380a11}`},
		{`select (select array[b] from arr where id = 2)`, `{f}`},
		{`select array[d] from arr where id = 1 group by d`, `{2024-03-05}`},
	} {
		if got := oneRow(t, d, c.q)[0]; got != c.want {
			t.Errorf("%s = %v, want %s", c.q, got, c.want)
		}
	}
	// Written into a text[] column, the text is what is stored.
	got := oneRow(t, d, `update arr set tags = array[d, ts] where id = 1 returning tags`)[0]
	if got != `{"2024-03-05 00:00:00+00","2024-03-05 10:30:00+00"}` {
		t.Errorf("update ... returning tags = %v", got)
	}
}

func TestArrayCtorParams(t *testing.T) {
	d := openDB(t)
	ts := time.Date(2024, 3, 5, 10, 30, 0, 0, time.UTC)
	for _, c := range []struct {
		q    string
		args []any
		want string
	}{
		// N-078's probe: a bound timestamp, untyped and typed.
		{`select array[$1]`, []any{ts}, `{"2024-03-05 10:30:00+00"}`},
		{`select array[$1]`, []any{TypedArg{Type: bytdb.TTimestamp, Val: ts.UnixMicro()}}, `{"2024-03-05 10:30:00+00"}`},
		// An untyped value beside a date takes the date type.
		{`select array[$1, date '2024-01-01']`, []any{ts}, `{2024-03-05,2024-01-01}`},
		{`select array[$1, date '2024-01-01']`, []any{"2024-02-02"}, `{2024-02-02,2024-01-01}`},
	} {
		if got := oneRow(t, d, c.q, c.args...)[0]; got != c.want {
			t.Errorf("%s %v = %v, want %s", c.q, c.args, got, c.want)
		}
	}
	// Describe infers the placeholder's type from its typed neighbour.
	st, err := d.Prepare(`select array[date '2024-01-01', $1]`)
	if err != nil {
		t.Fatal(err)
	}
	info, err := st.DescribeParams(nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(info.Params) != 1 || info.Params[0] != bytdb.TDate {
		t.Errorf("params = %v, want [date]", info.Params)
	}
}

func TestArrayCtorIntervalStyle(t *testing.T) {
	d := openDB(t)
	seedArrayTypes(t, d)
	s := d.NewSession()
	defer s.Close()
	if _, err := s.Exec(`set intervalstyle = iso_8601`); err != nil {
		t.Fatal(err)
	}
	res, err := s.Exec(`select array[interval '1 day 2 hours'], array(select iv from arr order by id)`)
	if err != nil {
		t.Fatal(err)
	}
	if row := res.Rows[0]; row[0] != `{P1DT2H}` || row[1] != `{P1DT2H,P-3M}` {
		t.Errorf("iso_8601 elements = %v", row)
	}
}

// array_length was described as text even over a text[] column.
func TestArrayLengthType(t *testing.T) {
	d := openDB(t)
	res := exec(t, d, `select array_length(array['a', 'b'], 1)`)
	if res.Types[0] != bytdb.TInt || res.Rows[0][0] != int64(2) {
		t.Errorf("array_length: %v %v", res.Types, res.Rows)
	}
}

// TestArrayConstructorType: ARRAY[...] and ARRAY(SELECT ...) type as
// text[], bytdb's one array type (N-084). ARRAY(SELECT ...) was
// described as text, and ARRAY[...] had no static type, so a call
// printed an empty type in its error: function unnest(, ) does not
// exist.
func TestArrayConstructorType(t *testing.T) {
	d := openDB(t)
	exec(t, d, `create table at (id int primary key, s text)`)
	exec(t, d, `insert into at values (1, 'a')`)
	for _, q := range []string{
		`select array[1, 2]`, `select array['a']`, `select array[null]`,
		`select array(select s from at)`, `select array(select id from at)`,
		`select array[1] || 2`, `select case when true then array[1] else '{2}' end`,
	} {
		res := exec(t, d, q)
		if res.Types[0] != bytdb.TTextArray {
			t.Errorf("%s: Exec type %s, want text[]", q, res.Types[0])
		}
		st, err := d.Prepare(q)
		if err != nil {
			t.Fatal(err)
		}
		info, err := st.Describe()
		if err != nil {
			t.Fatal(err)
		}
		if info.Types[0] != bytdb.TTextArray {
			t.Errorf("%s: Describe type %s, want text[]", q, info.Types[0])
		}
	}
	res := exec(t, d, `select pg_typeof(array[1]), pg_typeof(array(select s from at))`)
	if !reflect.DeepEqual(res.Rows, [][]any{{"text[]", "text[]"}}) {
		t.Errorf("pg_typeof: %v", res.Rows)
	}
	for q, want := range map[string]string{
		`select unnest(array[1], array[2])`: "function unnest(text[], text[]) does not exist",
		`select length(array['a'])`:         "function length(text[]) does not exist",
	} {
		if _, err := d.Exec(q); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: %v, want %q", q, err, want)
		}
	}
}
