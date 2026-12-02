package sql

import (
	"reflect"
	"testing"
)

// TestImplicitColumnNames: an output column with no AS takes the name
// Postgres gives it (N-087; colnames.go), through Exec and Describe
// alike. Expectations are Postgres 17's.
func TestImplicitColumnNames(t *testing.T) {
	d := openDB(t)
	exec(t, d, `create table nm (id int primary key, n int, s text, b bool, amt int)`)
	exec(t, d, `insert into nm values (1, 5, 'x', true, 10)`)
	cases := []struct {
		q    string
		want []string
	}{
		// A cast falls back to its type's grammar name...
		{`select 1::bool, true::int, 1::bigint, 1::smallint, 1::real, 1::double precision`,
			[]string{"bool", "int4", "int8", "int2", "float4", "float8"}},
		{`select 'x'::text, 'x'::character varying(3), 1::numeric(5,2), '1'::decimal, '{a}'::text[]`,
			[]string{"text", "varchar", "numeric", "numeric", "text"}},
		{`select interval '1 day', '1'::interval hour, cast('1' as interval), date '2024-01-01', money '1'`,
			[]string{"interval", "interval", "interval", "date", "money"}},
		{`select '2024-01-01'::timestamp, '2024-01-01'::timestamp without time zone, '2024-01-01'::timestamp with time zone, timestamp with time zone '2024-01-01'`,
			[]string{"timestamp", "timestamp", "timestamptz", "timestamptz"}},
		{`select '01'::bit(4), '01'::bit varying, 1::bool::int, 1000000.0::float8::text`,
			[]string{"bit", "varbit", "int4", "text"}},
		// ... unless its operand has a name of its own.
		{`select n::text, (b)::int, now()::date, count(*)::int from nm group by n, b`,
			[]string{"n", "b", "now", "count"}},
		{`select int8(n), -1::int, (-1)::int from nm`, []string{"int8", "?column?", "int4"}},
		// CASE takes a real ELSE name, else "case"; the operators that
		// lower to CASE are unnamed.
		{`select case when b then 1 else n end, case when b then n else 0 end, case when b then 1 end from nm`,
			[]string{"n", "case", "case"}},
		{`select n is distinct from 1, b is true, b is not false, n is null from nm`,
			[]string{"?column?", "?column?", "?column?", "?column?"}},
		// A scalar subquery takes its output's name.
		{`select (select amt from nm), (select count(*) from nm), (select s as label from nm), (select 1)`,
			[]string{"amt", "count", "label", "?column?"}},
		{`select (select n from nm union select 2 order by 1 limit 1), exists (select 1), array[1], array(select 1)`,
			[]string{"n", "exists", "array", "array"}},
		// Functions keep the name they were written with.
		{`select position('o' in 'foo'), octet_length(B'101'), bit_length(B'101'), bit_length('ab') from nm`,
			[]string{"position", "octet_length", "bit_length", "bit_length"}},
		{`select every(b), bool_and(b) from nm`, []string{"every", "bool_and"}},
		{`select n + 1, -n, 'lit', null from nm`, []string{"?column?", "?column?", "?column?", "?column?"}},
	}
	for _, c := range cases {
		res, err := d.Exec(c.q)
		if err != nil {
			t.Errorf("%s: %v", c.q, err)
			continue
		}
		if !reflect.DeepEqual(res.Cols, c.want) {
			t.Errorf("%s\n  Exec cols %q\n  want      %q", c.q, res.Cols, c.want)
		}
		st, err := d.Prepare(c.q)
		if err != nil {
			t.Fatalf("Prepare(%q): %v", c.q, err)
		}
		info, err := st.Describe()
		if err != nil {
			t.Fatalf("Describe(%q): %v", c.q, err)
		}
		if !reflect.DeepEqual(info.Cols, c.want) {
			t.Errorf("%s\n  Describe cols %q\n  want          %q", c.q, info.Cols, c.want)
		}
	}

	// The values are unchanged by the renaming: every is bool_and, and
	// position is strpos.
	res := exec(t, d, `select every(b), position('o' in 'foo'), octet_length(B'101010101') from nm`)
	if !reflect.DeepEqual(res.Rows, [][]any{{true, int64(2), int64(2)}}) {
		t.Errorf("values: %v", res.Rows)
	}
	// A name resolves in ORDER BY (N-085) and names RETURNING and view
	// columns the same way.
	if res := exec(t, d, `select 1::int order by int4`); !reflect.DeepEqual(res.Cols, []string{"int4"}) {
		t.Errorf("order by int4: %v", res.Cols)
	}
	if res := exec(t, d, `update nm set n = 6 where id = 1 returning n::text, 1::bool`); !reflect.DeepEqual(res.Cols, []string{"n", "bool"}) {
		t.Errorf("returning: %v", res.Cols)
	}
	exec(t, d, `create view vn as select n::text, 2::int from nm`)
	if res := exec(t, d, `select n, int4 from vn`); !reflect.DeepEqual(res.Cols, []string{"n", "int4"}) {
		t.Errorf("view columns: %v", res.Cols)
	}
}
