package sql

// N-077: set-returning functions. Unless a case says otherwise, every
// expectation is Postgres 17's answer to the same statement (probed
// 2026-12-02 on postgres:17; most are also in
// sql/difftest/corpus/90_srf.sql, which compares them live).

import (
	"strings"
	"testing"

	"github.com/rohanthewiz/bytdb"
)

// srfText renders a result as its rows' output text ("a b | c d"),
// each value through its column type's output function, NULL as <nil>.
func srfText(r *Result) string {
	var b strings.Builder
	for i, row := range r.Rows {
		if i > 0 {
			b.WriteString(" | ")
		}
		for j, v := range row {
			if j > 0 {
				b.WriteByte(' ')
			}
			if v == nil {
				b.WriteString("<nil>")
				continue
			}
			b.WriteString(bytdb.ValueOutText(v, r.Types[j]))
		}
	}
	return b.String()
}

// TestSRFFrom: functions in FROM — column naming (the alias rules, a
// column alias list, WITH ORDINALITY), multi-array unnest, scalar
// functions as one-row tables, joins, and the pg_catalog qualifier.
func TestSRFFrom(t *testing.T) {
	d := openDB(t)
	for _, c := range []struct{ q, cols, want string }{
		{`select * from generate_series(1,2)`, "generate_series", "1 | 2"},
		{`select * from generate_series(1,2) g`, "g", "1 | 2"},
		{`select g, g.g from generate_series(1,2) g`, "g g", "1 1 | 2 2"},
		{`select * from generate_series(1,2) as g(x)`, "x", "1 | 2"},
		{`select * from generate_series(1,2) with ordinality`, "generate_series ordinality", "1 1 | 2 2"},
		{`select * from generate_series(1,2) with ordinality as t`, "t ordinality", "1 1 | 2 2"},
		{`select * from generate_series(1,2) with ordinality as t(a, b)`, "a b", "1 1 | 2 2"},
		{`select * from generate_series(4,5) with ordinality as t(a)`, "a ordinality", "4 1 | 5 2"},
		{`select * from pg_catalog.generate_series(1,2)`, "generate_series", "1 | 2"},
		// unnest(a, b) steps one unnest per array, NULL-padding the
		// shorter; an alias list may name a prefix of the columns.
		{`select * from unnest(array['a','b'], array['x','y','z'])`, "unnest unnest", "a x | b y | <nil> z"},
		{`select * from unnest(array['a'], array['b']) as u(p)`, "p unnest", "a b"},
		// A scalar function is a one-row table, NULL included.
		{`select * from lower('ABC')`, "lower", "abc"},
		{`select * from lower(NULL) as l`, "l", "<nil>"},
		{`select * from upper('x') with ordinality`, "upper ordinality", "X 1"},
		// Joins, filters and the set functions' own rows.
		{`select * from (select 1) s join generate_series(1,2) g on g = 1`, "?column? g", "1 1"},
		{`select * from (values (1),(2)) v(x) left join generate_series(1,1) g on g = x order by x`, "x g", "1 1 | 2 <nil>"},
		{`select g from generate_series(1,3) g where g > 1 order by g desc limit 1`, "g", "3"},
		{`select * from regexp_matches('a1b2', '\d', 'g') with ordinality`, "regexp_matches ordinality", "{1} 1 | {2} 2"},
		{`select * from regexp_split_to_table('a,b', ',') as t(x) where x = 'b'`, "x", "b"},
		{`select count(*) from generate_series(1,100)`, "count", "100"},
		{`select * from generate_series(1, 10, 3) x(n)`, "n", "1 | 4 | 7 | 10"},
		{`select * from generate_series(10, 1, -4)`, "generate_series", "10 | 6 | 2"},
	} {
		res := exec(t, d, c.q)
		if got := strings.Join(res.Cols, " "); got != c.cols {
			t.Errorf("%s: columns %q, want %q", c.q, got, c.cols)
		}
		if got := srfText(res); got != c.want {
			t.Errorf("%s\n got %s\nwant %s", c.q, got, c.want)
		}
	}
}

// TestSRFSelectList: the lock-step expansion — NULL padding, empty and
// NULL-argument sets, expressions over a set function, and the
// clauses that apply to the expanded rows.
func TestSRFSelectList(t *testing.T) {
	d := openDB(t)
	exec(t, d, `create table t (id int primary key, n int, tags text[])`)
	exec(t, d, `insert into t values (1, 2, '{a,b}'), (2, 3, '{c}'), (3, 0, null)`)
	for _, c := range []struct{ q, want string }{
		{`select generate_series(1,3), generate_series(1,2)`, "1 1 | 2 2 | 3 <nil>"},
		{`select generate_series(1,3) + 10 as x, 'k'`, "11 k | 12 k | 13 k"},
		{`select unnest(array['a',null,'c'])`, "a | <nil> | c"},
		{`select generate_series(3,1)`, ""},
		{`select generate_series(1, NULL)`, ""},
		{`select unnest(NULL::text[])`, ""},
		{`select generate_series(1,3) order by 1 desc`, "3 | 2 | 1"},
		{`select distinct unnest(array['a','b','a']) order by 1`, "a | b"},
		{`select generate_series(1,10) limit 3 offset 2`, "3 | 4 | 5"},
		{`select generate_series(1,2) union all select 9`, "1 | 2 | 9"},
		{`select generate_series(1,2) as g, generate_series(1,2) as g2 order by g desc`, "2 2 | 1 1"},
		// A set function in ORDER BY expands too, as Postgres's resjunk
		// column does.
		{`select 1 order by generate_series(1,3)`, "1 | 1 | 1"},
		// Per input row; a row whose sets are all empty yields nothing.
		{`select x, generate_series(1, x) from (values (1),(2),(0)) v(x)`, "1 1 | 2 1 | 2 2"},
		{`select x, unnest(regexp_split_to_array(x, ',')) from (values ('a,b'),(''),(null)) v(x)`, "a,b a | a,b b |  "},
		{`select id, unnest(tags) from t order by 1, 2`, "1 a | 1 b | 2 c"},
		{`select n, generate_series(1, n) as s from t order by n desc, s limit 3`, "3 1 | 3 2 | 3 3"},
		// Subqueries: ARRAY(...), IN, and a scalar one per outer row.
		{`select array(select unnest(array['b','a']) order by 1)`, "{a,b}"},
		{`select 1 where 2 in (select generate_series(1,3))`, "1"},
		{`with s as (select generate_series(1,3) g) select sum(g) from s`, "6"},
	} {
		if got := srfText(exec(t, d, c.q)); got != c.want {
			t.Errorf("%s\n got %s\nwant %s", c.q, got, c.want)
		}
	}
	// More than one row from a scalar subquery is the usual refusal.
	if msg := execErr(t, d, `select (select generate_series(1,2))`); !strings.Contains(msg, "more than one row") {
		t.Errorf("scalar subquery: %q", msg)
	}
}

// TestSRFCorrelated: a FROM function's arguments read the enclosing
// query's row, re-evaluated per outer row (never memoized as an
// uncorrelated subquery), while a reference to an earlier FROM item of
// its own level is Postgres's implicit LATERAL (N-083).
func TestSRFCorrelated(t *testing.T) {
	d := openDB(t)
	exec(t, d, `create table t (id int primary key, n int, tags text[])`)
	exec(t, d, `insert into t values (1, 2, '{a,b}'), (2, 3, '{c}'), (3, 0, null)`)
	for _, c := range []struct{ q, want string }{
		{`select id, (select count(*) from generate_series(1, n)) from t order by id`, "1 2 | 2 3 | 3 0"},
		{`select id, (select string_agg(g::text, ',') from generate_series(1, t.n) g) from t order by id`, "1 1,2 | 2 1,2,3 | 3 <nil>"},
		{`select id from t where exists (select 1 from unnest(tags) u where u = 'c')`, "2"},
		// The function's own column, and later items, are not in its
		// arguments' scope: n here is the outer t.n (Postgres agrees).
		{`select (select count(*) from generate_series(1, n) n) from t order by id`, "2 | 3 | 0"},
		{`select t.id, g from t, generate_series(1,2) g order by 1, 2`, "1 1 | 1 2 | 2 1 | 2 2 | 3 1 | 3 2"},
		{`select t.id, g from t join generate_series(1,3) g on g <= t.n order by 1, 2`, "1 1 | 1 2 | 2 1 | 2 2 | 2 3"},
	} {
		if got := srfText(exec(t, d, c.q)); got != c.want {
			t.Errorf("%s\n got %s\nwant %s", c.q, got, c.want)
		}
	}
	// Implicit LATERAL (N-083; it was refused as unsupported): the
	// function reads each row of the FROM items to its left.
	for _, c := range []struct{ q, want string }{
		{`select x, g from (values (1),(2)) v(x), generate_series(1, x) g order by 1, 2`, "1 1 | 2 1 | 2 2"},
		{`select t.id, u from t, unnest(t.tags) u order by 1, 2`, "1 a | 1 b | 2 c"},
		{`select t.id, g from t left join generate_series(1, t.n) g on true order by 1, 2`, "1 1 | 1 2 | 2 1 | 2 2 | 2 3 | 3 <nil>"},
	} {
		if got := srfText(exec(t, d, c.q)); got != c.want {
			t.Errorf("%s\n got %s\nwant %s", c.q, got, c.want)
		}
	}
	// The workarounds docs/gotchas.md gives for what bytdb refuses.
	for _, c := range []struct{ q, want string }{
		{`select t.id, generate_series(1, t.n) from t order by 1, 2`, "1 1 | 1 2 | 2 1 | 2 2 | 2 3"},
		{`with c as (select n % 2 as x, count(*) as k from t group by 1) select x, generate_series(1, k) from c order by 1, 2`,
			"0 1 | 0 2 | 1 1"},
		{`select unnest(array[1, 2])::int + 1`, "2 | 3"},
	} {
		if got := srfText(exec(t, d, c.q)); got != c.want {
			t.Errorf("%s\n got %s\nwant %s", c.q, got, c.want)
		}
	}
	// A FROM function that cannot be typed raises its error only if the
	// scan is built: psql's catalog queries carry such calls inside
	// subqueries that never run (array_upper here is not a bytdb
	// function). Run, it is the typing error.
	exec(t, d, `select 1 from t where false and exists (select 1 from generate_series(0, array_upper(t.tags, 1)) s)`)
	if msg := execErr(t, d, `select * from generate_series(0, array_upper('{a}'::text[], 1))`); !strings.Contains(msg, "function array_upper") {
		t.Errorf("deferred typing error: %q", msg)
	}
}

// TestGenerateSeries: the overloads, their result types, the numeric
// scales, the integer overflow end, and the argument errors.
func TestGenerateSeries(t *testing.T) {
	d := openDB(t)
	for _, c := range []struct {
		q    string
		typ  bytdb.ColType
		want string
	}{
		{`select generate_series(1, 5, 2)`, bytdb.TInt, "1 | 3 | 5"},
		{`select generate_series(5, 1, -2)`, bytdb.TInt, "5 | 3 | 1"},
		{`select generate_series(1, '3')`, bytdb.TInt, "1 | 2 | 3"},
		// The next value would overflow: the series ends, no error.
		{`select generate_series(9223372036854775806, 9223372036854775807)`, bytdb.TInt, "9223372036854775806 | 9223372036854775807"},
		{`select generate_series(1.0, 2.0, 0.5)`, bytdb.TNumeric, "1.0 | 1.5 | 2.0"},
		{`select generate_series(1, 3, 0.5)`, bytdb.TNumeric, "1 | 1.5 | 2.0 | 2.5 | 3.0"},
		{`select generate_series(0.1, 0.35, 0.1)`, bytdb.TNumeric, "0.1 | 0.2 | 0.3"},
		// A date bound reads as a timestamp (Postgres: timestamptz).
		{`select generate_series('2024-01-01'::date, '2024-01-02'::date, '1 day')`, bytdb.TTimestamp,
			"2024-01-01 00:00:00+00 | 2024-01-02 00:00:00+00"},
		{`select generate_series(timestamptz '2024-01-01 00:00+00', '2024-01-01 01:00+00', '30 min')`, bytdb.TTimestamp,
			"2024-01-01 00:00:00+00 | 2024-01-01 00:30:00+00 | 2024-01-01 01:00:00+00"},
		{`select generate_series('2024-01-01'::timestamp, 'infinity', '1 day') limit 2`, bytdb.TTimestamp,
			"2024-01-01 00:00:00+00 | 2024-01-02 00:00:00+00"},
	} {
		res := exec(t, d, c.q)
		if res.Types[0] != c.typ {
			t.Errorf("%s: type %s, want %s", c.q, res.Types[0], c.typ)
		}
		if got := srfText(res); got != c.want {
			t.Errorf("%s\n got %s\nwant %s", c.q, got, c.want)
		}
	}
	for _, c := range []struct{ q, want string }{
		{`select generate_series(1,3,0)`, "step size cannot equal zero"},
		{`select generate_series(1.0,3,0)`, "step size cannot equal zero"},
		{`select generate_series('NaN'::numeric,3)`, "start value cannot be NaN"},
		{`select generate_series(1,'NaN'::numeric)`, "stop value cannot be NaN"},
		{`select generate_series(1,3,'NaN'::numeric)`, "step size cannot be NaN"},
		{`select generate_series('-infinity'::numeric,3)`, "start value cannot be infinity"},
		{`select generate_series(1,'infinity'::numeric)`, "stop value cannot be infinity"},
		{`select generate_series(1,3,'infinity'::numeric)`, "step size cannot be infinity"},
		{`select generate_series('2024-01-01'::timestamp,'2024-01-02','0 days')`, "step size cannot equal zero"},
		{`select generate_series('2024-01-01'::timestamp,'2024-01-02','infinity'::interval)`, "step size cannot be infinite"},
		{`select generate_series(1.5::float8, 3)`, "function generate_series(double precision, bigint) does not exist"},
		{`select generate_series('1','3')`, "function generate_series(unknown, unknown) is not unique"},
		{`select generate_series('2024-01-01'::date, '2024-01-02'::date)`, "function generate_series(date, date) does not exist"},
	} {
		if msg := execErr(t, d, c.q); !strings.Contains(msg, c.want) {
			t.Errorf("%s: %q, want %q", c.q, msg, c.want)
		}
	}
}

// TestSRFRegexpUnnest: regexp_matches, regexp_split_to_table (and
// their citext versions) and unnest.
func TestSRFRegexpUnnest(t *testing.T) {
	d := openDB(t)
	for _, c := range []struct{ q, want string }{
		{`select regexp_matches('foobarbequebaz', '(bar)(beque)')`, "{bar,beque}"},
		{`select regexp_matches('foobarbequebazilbarfbonk', '(b[^b]+)(b[^b]+)', 'g')`, "{bar,beque} | {bazil,barf}"},
		{`select regexp_matches('abc', 'b')`, "{b}"},
		{`select regexp_matches('abc', 'z')`, ""},
		{`select regexp_matches('abc', '(z)?b')`, "{NULL}"},
		{`select regexp_matches('aBc', 'b', 'gi')`, "{B}"},
		// Empty matches count, one right after a match included.
		{`select regexp_matches('baaac', 'a*', 'g')`, `{""} | {aaa} | {""} | {""}`},
		{`select regexp_split_to_table('the quick brown', '\s+')`, "the | quick | brown"},
		{`select regexp_split_to_table('', ',')`, ""},
		{`select regexp_split_to_table('abc', '')`, "a | b | c"},
		{`select regexp_split_to_table('abc', 'x*')`, "a | b | c"},
		{`select regexp_split_to_table(NULL, ',')`, ""},
		// citext: case-insensitive unless the flags say c.
		{`select regexp_matches('ABab'::citext, 'a', 'g')`, "{A} | {a}"},
		{`select regexp_matches('ABab'::citext, 'a', 'gc')`, "{a}"},
		{`select regexp_split_to_table('aXbxc'::citext, 'x')`, "a | b | c"},
		{`select unnest('{x,"y z",NULL}'::text[])`, "x | y z | <nil>"},
		{`select unnest('{}'::text[])`, ""},
	} {
		if got := srfText(exec(t, d, c.q)); got != c.want {
			t.Errorf("%s\n got %q\nwant %q", c.q, got, c.want)
		}
	}
	res := exec(t, d, `select regexp_matches('a', 'a'), regexp_split_to_table('a', ','), unnest('{a}'::text[])`)
	if want := []bytdb.ColType{bytdb.TTextArray, bytdb.TString, bytdb.TString}; !equalTypes(res.Types, want) {
		t.Errorf("types %v, want %v", res.Types, want)
	}
	for _, c := range []struct{ q, want string }{
		{`select regexp_split_to_table('abc', 'b', 'g')`, `regexp_split_to_table() does not support the "global" option`},
		{`select unnest('{1,2}')`, "function unnest(unknown) is not unique"},
		{`select unnest(1)`, "function unnest(bigint) does not exist"},
	} {
		if msg := execErr(t, d, c.q); !strings.Contains(msg, c.want) {
			t.Errorf("%s: %q, want %q", c.q, msg, c.want)
		}
	}
}

// TestSRFPlacement: where a set function may not appear, with
// Postgres's errors where Postgres refuses too and bytdb's own
// (still 0A000) where only bytdb does.
func TestSRFPlacement(t *testing.T) {
	d := openDB(t)
	exec(t, d, `create table p (id int primary key)`)
	exec(t, d, `insert into p values (1)`)
	for _, c := range []struct{ q, want string }{
		{`select 1 where generate_series(1,2) > 1`, "set-returning functions are not allowed in WHERE"},
		{`select * from p join p q on q.id = generate_series(1,2)`, "set-returning functions are not allowed in JOIN conditions"},
		{`select count(*) from p having count(*) > generate_series(1,2)`, "set-returning functions are not allowed in HAVING"},
		{`select count(generate_series(1,3))`, "aggregate function calls cannot contain set-returning function calls"},
		{`select case when true then generate_series(1,3) end`, "set-returning functions are not allowed in CASE"},
		{`select coalesce(generate_series(1,3), 0)`, "set-returning functions are not allowed in COALESCE"},
		{`select * from generate_series(1, generate_series(1,2))`, "set-returning functions must appear at top level of FROM"},
		{`values (generate_series(1,2))`, "set-returning functions are not allowed in VALUES"},
		{`insert into p values (generate_series(1,2))`, "set-returning functions are not allowed in VALUES"},
		{`update p set id = generate_series(1,2)`, "set-returning functions are not allowed in UPDATE"},
		// The run-time backstop, where no check saw the call first.
		{`insert into p values (1) on conflict (id) do update set id = generate_series(1,2)`, "set-returning function called in context that cannot accept a set"},
		{`select * from count(1)`, "aggregate functions are not allowed in functions in FROM"},
		{`select * from generate_series(1,3) as g(a,b)`, `table "g" has 1 columns available but 2 columns specified`},
		{`select unnest(array['a'], array['b'])`, "function unnest("},
		// Postgres allows these; bytdb does not implement them.
		{`select generate_series(1, generate_series(1,3))`, "nested in another set-returning function's arguments are not supported"},
		{`select 1 group by generate_series(1,3)`, "set-returning functions in GROUP BY are not supported"},
		{`select count(*), generate_series(1,2) from p`, "in the select list of an aggregate or window query are not supported"},
		{`select row_number() over (), generate_series(1,2)`, "in the select list of an aggregate or window query are not supported"},
	} {
		if msg := execErr(t, d, c.q); !strings.Contains(msg, c.want) {
			t.Errorf("%s: %q, want %q", c.q, msg, c.want)
		}
	}
}

// TestSRFStatements: set functions behind prepared parameters and
// Describe, in views and CTEs, as INSERT/UPDATE/DELETE sources, and in
// EXPLAIN.
func TestSRFStatements(t *testing.T) {
	d := openDB(t)
	for _, q := range []string{`select * from generate_series(1, $1) g`, `select generate_series(1, $1)`} {
		st, err := d.Prepare(q)
		if err != nil {
			t.Fatal(err)
		}
		info, err := st.Describe()
		if err != nil {
			t.Fatal(err)
		}
		if len(info.Params) != 1 || info.Params[0] != bytdb.TInt || len(info.Types) != 1 || info.Types[0] != bytdb.TInt {
			t.Errorf("%s: describe %+v", q, info)
		}
		res, err := st.Exec(int64(3))
		if err != nil {
			t.Fatal(err)
		}
		if got := srfText(res); got != "1 | 2 | 3" {
			t.Errorf("%s: %s", q, got)
		}
	}
	exec(t, d, `create view v1 as select * from generate_series(1,3) g`)
	exec(t, d, `create view v2 as select generate_series(1,2) as a, 'x' as b`)
	exec(t, d, `create table dst (x int primary key)`)
	for _, c := range []struct{ q, want string }{
		{`select * from v1`, "1 | 2 | 3"},
		{`select * from v2`, "1 x | 2 x"},
		{`with s as (select * from generate_series(1,3) g) select g * 2 from s order by 1 desc`, "6 | 4 | 2"},
		{`insert into dst select generate_series(1,4)`, ""},
		{`insert into dst select g from generate_series(10,11) g`, ""},
		{`update dst set x = x + 100 from generate_series(1,2) g where dst.x = g`, ""},
		{`delete from dst using generate_series(10,11) g where dst.x = g`, ""},
		{`select * from dst order by x`, "3 | 4 | 101 | 102"},
		// Typed like a SELECT's: the date bounds read as timestamps.
		{`update dst set x = x + 1000 from generate_series('2024-01-01'::date, '2024-01-01', '1 day') g where x = 3 returning x`, "1003"},
		{`explain select * from generate_series(1,3) g where g > 1`, "Function Scan on generate_series g |   Filter: (g > 1)"},
		{`explain select generate_series(1,3)`, "ProjectSet |   ->  Result"},
	} {
		if got := srfText(exec(t, d, c.q)); got != c.want {
			t.Errorf("%s\n got %q\nwant %q", c.q, got, c.want)
		}
	}
	// The target is not in a FROM function's scope (Postgres: 42P10).
	if msg := execErr(t, d, `update dst set x = 1 from generate_series(1, dst.x) g`); !strings.Contains(msg, `invalid reference to FROM-clause entry for table "dst"`) {
		t.Errorf("update target reference: %q", msg)
	}
	if msg := execErr(t, d, `delete from dst using dst d2, generate_series(1, d2.x) g`); !strings.Contains(msg, "LATERAL is not supported") {
		t.Errorf("delete lateral: %q", msg)
	}
	// A view over a function depends on no table of that name.
	exec(t, d, `drop view v1`)
}

// TestSRFRowBudget: the select list's expanded rows and a later FROM
// step's held rows count against the result row cap, while a function
// in the first FROM step streams: a count over more rows than the cap
// still answers, and LIMIT stops the series early. (bytdb-only: the
// cap is bytdb's.)
func TestSRFRowBudget(t *testing.T) {
	d := openDB(t)
	d.e.SetMaxResultRows(1000)
	for _, q := range []string{
		`select generate_series(1, 5000)`,
		`select count(*) from (values (1)) v(x), generate_series(1, 5000)`,
	} {
		if msg := execErr(t, d, q); !strings.Contains(msg, "result row limit") {
			t.Errorf("%s: %q", q, msg)
		}
	}
	for _, c := range []struct{ q, want string }{
		{`select count(*) from generate_series(1, 5000)`, "5000"},
		{`select generate_series(1, 1000000000000) limit 2`, "1 | 2"},
		{`select * from generate_series(1, 5000) g order by g desc limit 2`, "5000 | 4999"},
	} {
		if got := srfText(exec(t, d, c.q)); got != c.want {
			t.Errorf("%s\n got %s\nwant %s", c.q, got, c.want)
		}
	}
}
