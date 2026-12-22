package sql

// N-077: set-returning functions. Unless a case says otherwise, every
// expectation is Postgres 17's answer to the same statement (probed
// 2026-12-02 on postgres:17; most are also in
// sql/difftest/corpus/90_srf.sql, which compares them live).

import (
	"slices"
	"strings"
	"testing"

	"github.com/rohanthewiz/bytdb"
	"github.com/rohanthewiz/serr"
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
		// A timestamp bound picks the timestamp overload, which returns
		// timestamps without time zone (N-124).
		{`select generate_series('2024-01-01'::timestamp, 'infinity', '1 day') limit 2`, bytdb.TTimestampNTZ,
			"2024-01-01 00:00:00 | 2024-01-02 00:00:00"},
		// A timestamptz on either side picks timestamptz.
		{`select generate_series('2024-01-01'::timestamp, '2024-01-01 01:00+00'::timestamptz, '1 hour')`, bytdb.TTimestamp,
			"2024-01-01 00:00:00+00 | 2024-01-01 01:00:00+00"},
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
		// Under CASE in GROUP BY too (N-083).
		{`select 1 from p group by case when true then generate_series(1,2) end`, "set-returning functions are not allowed in CASE"},
		// A window's own arguments, as Postgres refuses them.
		{`select lag(id, generate_series(1,2)) over () from p`, "window function calls cannot contain set-returning function calls"},
		// A frame offset, as Postgres refuses it; PARTITION BY and the
		// window's ORDER BY are allowed (N-101, TestSRFWindowDefinition).
		{`select count(*) over (order by id rows between generate_series(1,2) preceding and current row) from p`, "set-returning functions are not allowed in window definitions"},
		{`select count(*) over (order by id rows between current row and generate_series(1,2) following) from p`, "set-returning functions are not allowed in window definitions"},
		// A window call whose definition holds a set function does not
		// make the CASE around it take a set, but one in a branch does.
		{`select case when row_number() over (order by generate_series(1,2)) > 1 then generate_series(1,2) end from p`, "set-returning functions are not allowed in CASE"},
		{`select count(*) over (partition by case when true then generate_series(1,2) end) from p`, "set-returning functions are not allowed in CASE"},
	} {
		if msg := execErr(t, d, c.q); !strings.Contains(msg, c.want) {
			t.Errorf("%s: %q, want %q", c.q, msg, c.want)
		}
	}
}

// TestSRFGroupedNested: N-083's placements — the select list and ORDER
// BY of aggregate and window queries (expanded after grouping, HAVING
// and windows, before DISTINCT, ORDER BY and LIMIT), GROUP BY (expanded
// before grouping), and set functions nested in another's arguments
// (stacked levels, each depth in lock-step). Every expectation is
// Postgres 17's answer (probed 2026-12-02; also in
// sql/difftest/corpus/9e_srf_grouped_nested.sql).
func TestSRFGroupedNested(t *testing.T) {
	d := openDB(t)
	exec(t, d, `create table t (id int primary key, x int, n int)`)
	exec(t, d, `insert into t values (1, 1, 2), (2, 1, 3), (3, 2, 1), (4, 3, 0)`)
	for _, c := range []struct{ q, want string }{
		// Aggregate select list: per group, after HAVING.
		{`select x, generate_series(1, count(*)::int) from t group by x order by x`, "1 1 | 1 2 | 2 1 | 3 1"},
		{`select unnest(array_agg(x order by x)) from t`, "1 | 1 | 2 | 3"},
		{`select generate_series(1,3), count(*) from t`, "1 4 | 2 4 | 3 4"},
		{`select x, generate_series(1,2) from t group by x having count(*) > 1`, "1 1 | 1 2"},
		{`select x, generate_series(1, 0) from t group by x`, ""},
		{`select unnest(array_agg(x)) from t where false`, ""},
		{`select generate_series(1, count(*)::int)`, "1"},
		{`select unnest(array[1,2]), count(*)`, "1 1 | 2 1"},
		// ORDER BY, OFFSET and LIMIT see the expanded rows.
		{`select x, generate_series(1, sum(n)::int) g from t group by x order by g desc, x limit 4`, "1 5 | 1 4 | 1 3 | 1 2"},
		{`select x, generate_series(1,3) from t group by x order by x limit 4 offset 1`, "1 2 | 1 3 | 2 1 | 2 2"},
		{`select x from t group by x order by generate_series(1,2), x`, "1 | 2 | 3 | 1 | 2 | 3"},
		{`select x, generate_series(1,2) g from t group by x order by 2 desc, 1`, "1 2 | 2 2 | 3 2 | 1 1 | 2 1 | 3 1"},
		{`select distinct generate_series(1, count(*)::int) from t group by x order by 1`, "1 | 2"},
		{`select distinct x, generate_series(1,2) from t group by x order by 1, 2`, "1 1 | 1 2 | 2 1 | 2 2 | 3 1 | 3 2"},
		// Windows see the unexpanded rows.
		{`select x, n, generate_series(1,2) g, count(*) over () c, row_number() over (order by x, n) r from t order by r, g`,
			"1 2 1 4 1 | 1 2 2 4 1 | 1 3 1 4 2 | 1 3 2 4 2 | 2 1 1 4 3 | 2 1 2 4 3 | 3 0 1 4 4 | 3 0 2 4 4"},
		{`select x, generate_series(1,2) g, rank() over (order by x) r from t group by x order by x, g`, "1 1 1 | 1 2 1 | 2 1 2 | 2 2 2 | 3 1 3 | 3 2 3"},
		// GROUP BY: each row expands before it is grouped; the select
		// item that is the key reads it rather than expanding again.
		{`select generate_series(1, n) g, count(*) from t group by g order by g`, "1 3 | 2 2 | 3 1"},
		{`select generate_series(1, n) g, count(*), sum(x) from t group by 1 order by 1`, "1 3 4 | 2 2 2 | 3 1 1"},
		{`select generate_series(1, n) + 10 g, count(*) from t group by generate_series(1, n) + 10 order by 1`, "11 3 | 12 2 | 13 1"},
		{`select count(*) from t group by generate_series(1,2)`, "4 | 4"},
		{`select generate_series(1,2) g from t group by g order by g`, "1 | 2"},
		{`select generate_series(1,2), count(*) from t where false group by 1`, ""},
		{`select generate_series(1,2) a, generate_series(1,3) b, count(*) from t group by 1, 2 order by 1, 2`, "1 1 4 | 2 2 4 | <nil> 3 4"},
		{`select generate_series(1,3) a, count(*) from t group by generate_series(1,3), generate_series(1,2) order by 1`, "1 4 | 2 4 | 3 4"},
		{`select generate_series(1, n) g, count(*) from t group by g having count(*) > 1 order by g`, "1 3 | 2 2"},
		{`select generate_series(1, n) g, count(*), rank() over (order by count(*) desc) from t group by g order by g`, "1 3 1 | 2 2 2 | 3 1 3"},
		// A GROUP BY set function below the aggregation and another
		// above it.
		{`select generate_series(1, n) g, generate_series(1,2) h, count(*) from t group by g order by g, h`, "1 1 3 | 1 2 3 | 2 1 2 | 2 2 2 | 3 1 1 | 3 2 1"},
		{`select generate_series(1,2) g, count(*), generate_series(1, count(*)::int) h from t group by g order by g, h`,
			"1 4 1 | 1 4 2 | 1 4 3 | 1 4 4 | 2 4 1 | 2 4 2 | 2 4 3 | 2 4 4"},
		// Nesting: the inner level steps first, each depth in lock-step.
		{`select generate_series(1, generate_series(1,3))`, "1 | 1 | 2 | 1 | 2 | 3"},
		{`select generate_series(1,2) a, generate_series(1, generate_series(1,3)) b`, "1 1 | 2 1 | 2 2 | <nil> 1 | <nil> 2 | <nil> 3"},
		{`select generate_series(1,3) a, unnest(array[generate_series(1,2)]) b`, "1 1 | 2 2 | 3 <nil>"},
		{`select generate_series(1, generate_series(1, generate_series(1,2)))`, "1 | 1 | 1 | 2"},
		{`select 1 order by generate_series(1, generate_series(1,2))`, "1 | 1 | 1"},
		{`select x, generate_series(x, generate_series(1, n)) from t order by 1`, "1 1 | 1 1 | 1 2 | 1 1 | 1 1 | 1 2 | 1 1 | 1 2 | 1 3"},
		{`select generate_series(1, generate_series(1,3)) limit 4`, "1 | 1 | 2 | 1"},
		{`select generate_series(1, generate_series(1, count(*)::int)) from t`, "1 | 1 | 2 | 1 | 2 | 3 | 1 | 2 | 3 | 4"},
		{`select generate_series(1, generate_series(1,2)) g, count(*) from t group by 1 order by 1`, "1 8 | 2 4"},
		// A correlated subquery that aggregates and expands, per outer row.
		{`select x, array(select generate_series(1, count(*)::int) from t t2 where t2.x = t.x) from t order by id`, "1 {1,2} | 1 {1,2} | 2 {1} | 3 {1}"},
		// EXPLAIN: ProjectSet above the aggregation and windows, below
		// the aggregation for GROUP BY, one per nesting level.
		{`explain select x, generate_series(1, count(*)::int) from t group by x`, "ProjectSet |   ->  HashAggregate |         Group Key: x |         ->  Seq Scan on t"},
		{`explain select generate_series(1, n) g, count(*) from t group by g`, "HashAggregate |   Group Key: generate_series(1, n) |   ->  ProjectSet |         ->  Seq Scan on t"},
		{`explain select generate_series(1, generate_series(1,3))`, "ProjectSet |   ->  ProjectSet |         ->  Result"},
		{`explain select x, generate_series(1,2) g, count(*) over () c from t`, "ProjectSet |   ->  WindowAgg |         Window: count(*) OVER () |         ->  Seq Scan on t"},
	} {
		if got := srfText(exec(t, d, c.q)); got != c.want {
			t.Errorf("%s\n got %s\nwant %s", c.q, got, c.want)
		}
	}
	// Behind a parameter, and in a view.
	st, err := d.Prepare(`select x, generate_series(1, $1) from t group by x order by x`)
	if err != nil {
		t.Fatal(err)
	}
	res, err := st.Exec(int64(2))
	if err != nil {
		t.Fatal(err)
	}
	if got := srfText(res); got != "1 1 | 1 2 | 2 1 | 2 2 | 3 1 | 3 2" {
		t.Errorf("prepared: %s", got)
	}
	exec(t, d, `create view vg as select x, generate_series(1, count(*)::int) g from t group by x`)
	if got := srfText(exec(t, d, `select * from vg order by x, g`)); got != "1 1 | 1 2 | 2 1 | 3 1" {
		t.Errorf("view: %s", got)
	}
	// The refusals under CASE, COALESCE, an aggregate and a window's
	// arguments carry Postgres's hint, which LATERAL now makes good.
	_, err = d.Exec(`select case when count(*) > 0 then generate_series(1,2) end from t`)
	if err == nil {
		t.Fatal("srf under CASE: no error")
	}
	if flds := serr.SErrFromErr(err).UserFields(); !slices.Contains(flds, srfLateralHint) {
		t.Errorf("hint missing: %q", flds)
	}
}

// TestSRFWindowDefinition: set functions in a window's PARTITION BY or
// ORDER BY (N-101) expand the rows before any window runs, Postgres's
// ProjectSet below the WindowAgg, and a select-list or ORDER BY
// subexpression equal to a whole definition expression reads its
// column rather than expanding again. Every expectation is Postgres
// 17's answer (probed 2026-12-02; the corpus has them too, in
// sql/difftest/corpus/9f_srf_window_definition.sql).
func TestSRFWindowDefinition(t *testing.T) {
	d := openDB(t)
	exec(t, d, `create table w (id int primary key, x int, n int)`)
	exec(t, d, `insert into w values (1, 1, 10), (2, 1, 20), (3, 2, 30), (4, 3, 40)`)
	for _, c := range []struct{ q, want string }{
		// Every window sees the expanded rows, the one whose definition
		// holds the call or not; PARTITION BY a column and a call.
		{`select count(*) over (partition by generate_series(1, 2)) c from w`, "4 | 4 | 4 | 4 | 4 | 4 | 4 | 4"},
		{`select count(*) over () a, count(*) over (partition by generate_series(1, 2)) b from w`, "8 4 | 8 4 | 8 4 | 8 4 | 8 4 | 8 4 | 8 4 | 8 4"},
		{`select x, n, count(*) over (partition by x, generate_series(1, 2)) c from w order by x, n, c`, "1 10 2 | 1 10 2 | 1 20 2 | 1 20 2 | 2 30 1 | 2 30 1 | 3 40 1 | 3 40 1"},
		// A select item, or a subexpression of one, that equals a whole
		// window-definition expression reads its column; a call of its
		// own expands again, above the windows. The wrapped counts sum
		// every column so Postgres cannot prune the window.
		{`select generate_series(1, 2) g, count(*) over (partition by generate_series(1, 2)) c from w order by 1, 2`, "1 4 | 1 4 | 1 4 | 1 4 | 2 4 | 2 4 | 2 4 | 2 4"},
		{`select count(*), sum(c), sum(g) from (select generate_series(1, 3) g, count(*) over (partition by generate_series(1, 2)) c from w) s`, "24 96 48"},
		{`select generate_series(1, 2) + 1 g, count(*) over (partition by generate_series(1, 2)) c from w order by 1, 2`, "2 4 | 2 4 | 2 4 | 2 4 | 3 4 | 3 4 | 3 4 | 3 4"},
		{`select generate_series(1, 2)::text g, count(*) over (partition by generate_series(1, 2)) c from w order by 1, 2`, "1 4 | 1 4 | 1 4 | 1 4 | 2 4 | 2 4 | 2 4 | 2 4"},
		{`select x, generate_series(1, 2) g, count(*) over (partition by generate_series(1, 2) + x) c from w order by 1, 2, 3`, "1 1 2 | 1 1 2 | 1 1 3 | 1 1 3 | 1 2 2 | 1 2 2 | 1 2 3 | 1 2 3 | 2 1 2 | 2 1 3 | 2 2 2 | 2 2 3 | 3 1 1 | 3 1 2 | 3 2 1 | 3 2 2"},
		{`select count(*), sum(c), sum(g) from (select generate_series(1, 2) g, count(*) over (partition by generate_series(1, 2) + 1) c from w) s`, "16 64 24"},
		{`select count(*), sum(c), sum(g) from (select (generate_series(1, 2) + x) * 2 g, count(*) over (partition by generate_series(1, 2) + x) c from w) s`, "8 18 52"},
		{`select generate_series(1, generate_series(1, 2)) g, count(*) over (partition by generate_series(1, 2)) c from w order by 1, 2`, "1 4 | 1 4 | 1 4 | 1 4 | 1 4 | 1 4 | 1 4 | 1 4 | 2 4 | 2 4 | 2 4 | 2 4"},
		{`select generate_series(1, 2) + count(*) over (partition by generate_series(1, 2)) v from w order by 1`, "5 | 5 | 5 | 5 | 6 | 6 | 6 | 6"},
		// The window's ORDER BY; two definitions' calls in lock-step;
		// a partition and an order expression holding one call; nested.
		{`select x, n, row_number() over (order by generate_series(1, 2), n) r from w order by r`, "1 10 1 | 1 20 2 | 2 30 3 | 3 40 4 | 1 10 5 | 1 20 6 | 2 30 7 | 3 40 8"},
		{`select x, n, row_number() over (order by generate_series(1, 2) desc, n) r from w order by r limit 3`, "1 10 1 | 1 20 2 | 2 30 3"},
		{`select x, count(*) over (partition by generate_series(1, 2)) a, row_number() over (order by generate_series(1, 3), n) b from w order by 1, 2, 3`, "1 4 1 | 1 4 2 | 1 4 5 | 1 4 6 | 1 4 9 | 1 4 10 | 2 4 3 | 2 4 7 | 2 4 11 | 3 4 4 | 3 4 8 | 3 4 12"},
		{`select x, n, count(*) over (partition by generate_series(1, 2) order by generate_series(1, 2) + 1, n) c from w order by 1, 2, 3`, "1 10 1 | 1 10 1 | 1 20 2 | 1 20 2 | 2 30 3 | 2 30 3 | 3 40 4 | 3 40 4"},
		{`select count(*) over (partition by generate_series(1, generate_series(1, 2))) c from w order by 1`, "4 | 4 | 4 | 4 | 8 | 8 | 8 | 8 | 8 | 8 | 8 | 8"},
		// The query's ORDER BY reads the column too; empty and NULL
		// sets; a named window; DISTINCT; under COALESCE and CASE.
		{`select x, count(*) over (partition by generate_series(1, 2)) c from w order by generate_series(1, 2), x`, "1 4 | 1 4 | 2 4 | 3 4 | 1 4 | 1 4 | 2 4 | 3 4"},
		{`select id from w order by count(*) over (partition by generate_series(1, x)), id`, "4 | 3 | 4 | 1 | 2 | 3 | 4"},
		{`select count(*) over (partition by generate_series(1, 0)) from w`, ""},
		{`select x, count(*) over (partition by generate_series(1, case when x = 1 then null else 2 end)) c from w order by 1, 2`, "2 2 | 2 2 | 3 2 | 3 2"},
		{`select count(*) over v from w window v as (partition by generate_series(1, 2))`, "4 | 4 | 4 | 4 | 4 | 4 | 4 | 4"},
		{`select distinct count(*) over (partition by generate_series(1, x)) from w order by 1`, "1 | 2 | 4"},
		{`select coalesce(count(*) over (partition by generate_series(1, 2)), 0) c from w`, "4 | 4 | 4 | 4 | 4 | 4 | 4 | 4"},
		{`select case when row_number() over (order by generate_series(1, 2), id) > 4 then 'b' else 'a' end k from w order by 1`, "a | a | a | a | b | b | b | b"},
		// Typed sets, and a RANGE offset over a call's key.
		{`select unnest(array['a', 'b']) u, count(*) over (partition by unnest(array['a', 'b'])) c from w order by 1, 2`, "a 4 | a 4 | a 4 | a 4 | b 4 | b 4 | b 4 | b 4"},
		{`select x, n, sum(n) over (order by generate_series(1, 2) range between 1 preceding and current row) s from w order by 1, 2, 3`, "1 10 100 | 1 10 200 | 1 20 100 | 1 20 200 | 2 30 100 | 2 30 200 | 3 40 100 | 3 40 200"},
		// Aggregate + window: the groups HAVING kept expand between the
		// aggregation and the windows.
		{`select x, sum(x) over (partition by generate_series(1, 2)) s from w group by x order by 1, 2`, "1 6 | 1 6 | 2 6 | 2 6 | 3 6 | 3 6"},
		{`select x, generate_series(1, 2) g, sum(x) over (partition by generate_series(1, 2)) s from w group by x order by 1, 2, 3`, "1 1 6 | 1 2 6 | 2 1 6 | 2 2 6 | 3 1 6 | 3 2 6"},
		{`select x, rank() over (order by generate_series(1, 2), x) r from w group by x order by 2`, "1 1 | 2 2 | 3 3 | 1 4 | 2 5 | 3 6"},
		{`select x, count(*) over (partition by generate_series(1, x)) c from w group by x having x > 1 order by 1, 2`, "2 2 | 2 2 | 3 1 | 3 2 | 3 2"},
		{`select x, count(*) over (partition by generate_series(1, count(*)::int)) c from w group by x order by 1, 2`, "1 1 | 1 3 | 2 3 | 3 3"},
		{`select x, generate_series(1, count(*)::int) g, count(*) over (partition by generate_series(1, count(*)::int)) c from w group by x order by 1, 2, 3`, "1 1 3 | 1 2 1 | 2 1 3 | 3 1 3"},
		// In a correlated subquery.
		{`select x, (select count(*) over (partition by generate_series(1, 2)) from w w2 where w2.n = w.n limit 1) c from w order by 1, 2`, "1 1 | 1 1 | 2 1 | 3 1"},
		// EXPLAIN: the definitions' ProjectSet sits below the WindowAgg
		// (above the aggregation), one per nesting level; a select item
		// that reads its column adds none above.
		{`explain select count(*) over (partition by generate_series(1, 2)) from w`,
			"WindowAgg |   Window: count(*) OVER (PARTITION BY generate_series(1, 2)) |   ->  ProjectSet |         ->  Seq Scan on w"},
		{`explain select generate_series(1, 2) g, count(*) over (partition by generate_series(1, 2)) from w`,
			"WindowAgg |   Window: count(*) OVER (PARTITION BY generate_series(1, 2)) |   ->  ProjectSet |         ->  Seq Scan on w"},
		{`explain select generate_series(1, 3) g, count(*) over (partition by generate_series(1, 2)) from w`,
			"ProjectSet |   ->  WindowAgg |         Window: count(*) OVER (PARTITION BY generate_series(1, 2)) |         ->  ProjectSet |               ->  Seq Scan on w"},
		{`explain select count(*) over (partition by generate_series(1, generate_series(1, 2))) from w`,
			"WindowAgg |   Window: count(*) OVER (PARTITION BY generate_series(1, generate_series(1, 2))) |   ->  ProjectSet |         ->  ProjectSet |               ->  Seq Scan on w"},
		{`explain select x, sum(x) over (partition by generate_series(1, 2)), generate_series(1, 3) from w group by x`,
			"ProjectSet |   ->  WindowAgg |         Window: sum(x) OVER (PARTITION BY generate_series(1, 2)) |         ->  ProjectSet |               ->  HashAggregate |                     Group Key: x |                     ->  Seq Scan on w"},
		{`explain select x, generate_series(1, 2), sum(x) over (partition by generate_series(1, 2)) from w group by x`,
			"WindowAgg |   Window: sum(x) OVER (PARTITION BY generate_series(1, 2)) |   ->  ProjectSet |         ->  HashAggregate |               Group Key: x |               ->  Seq Scan on w"},
	} {
		if got := srfText(exec(t, d, c.q)); got != c.want {
			t.Errorf("%s\n got %s\nwant %s", c.q, got, c.want)
		}
	}
	// Behind a parameter, run twice: the expansion is per execution.
	st, err := d.Prepare(`select count(*) over (partition by generate_series(1, $1::int)) from w`)
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		arg  int64
		want string
	}{{1, "4 | 4 | 4 | 4"}, {2, "4 | 4 | 4 | 4 | 4 | 4 | 4 | 4"}, {0, ""}} {
		res, err := st.Exec(c.arg)
		if err != nil {
			t.Fatal(err)
		}
		if got := srfText(res); got != c.want {
			t.Errorf("prepared(%d): %s", c.arg, got)
		}
	}
	// In a view, read through with a filter and an order.
	exec(t, d, `create view vw as select x, generate_series(1, 2) g, count(*) over (partition by generate_series(1, 2)) c from w`)
	if got := srfText(exec(t, d, `select * from vw where x = 1 order by g`)); got != "1 1 4 | 1 1 4 | 1 2 4 | 1 2 4" {
		t.Errorf("view: %s", got)
	}
	// The column types are the written expressions', untouched by the
	// rewrite into column reads.
	res := exec(t, d, `select generate_series(1, 2) g, generate_series(1, 2)::text t, count(*) over (partition by generate_series(1, 2)) c from w limit 1`)
	if !slices.Equal(res.Types, []bytdb.ColType{bytdb.TInt, bytdb.TString, bytdb.TInt}) || !slices.Equal(res.Cols, []string{"g", "t", "c"}) {
		t.Errorf("columns: %v %v", res.Cols, res.Types)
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
	// An item to its left is (N-169): row x = 4 is the one whose d2.x a
	// series up to 50 reaches.
	if got := srfText(exec(t, d, `delete from dst using dst d2, generate_series(1, d2.x) g where d2.x = dst.x and d2.x < 50 and g = d2.x returning dst.x, g`)); got != "4 4" {
		t.Errorf("delete lateral: %s", got)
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
		// An aggregate's expansion is a row set of its own (N-083).
		`select count(*), generate_series(1, 5000) from (values (1)) v(x)`,
		`select x, row_number() over (), generate_series(1, 5000) from (values (1)) v(x)`,
		// So is a window definition's (N-101), over rows or groups.
		`select count(*) over (partition by generate_series(1, 5000)) from (values (1)) v(x)`,
		`select x, count(*) over (order by generate_series(1, 5000)) from (values (1)) v(x) group by x`,
	} {
		if msg := execErr(t, d, q); !strings.Contains(msg, "result row limit") {
			t.Errorf("%s: %q", q, msg)
		}
	}
	for _, c := range []struct{ q, want string }{
		{`select count(*) from generate_series(1, 5000)`, "5000"},
		{`select generate_series(1, 1000000000000) limit 2`, "1 | 2"},
		{`select * from generate_series(1, 5000) g order by g desc limit 2`, "5000 | 4999"},
		// A GROUP BY expansion streams into the groups; only they count.
		{`select generate_series(1, 5000) % 2 as k, count(*) from (values (1)) v(x) group by 1 order by 1`, "0 2500 | 1 2500"},
	} {
		if got := srfText(exec(t, d, c.q)); got != c.want {
			t.Errorf("%s\n got %s\nwant %s", c.q, got, c.want)
		}
	}
}
