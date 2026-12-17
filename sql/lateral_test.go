package sql

// lateral_test.go: LATERAL subqueries in FROM (N-110). A lateral
// subquery is a function item whose one argument is the subquery
// (FromItem.Lateral), run per combined row of the FROM items to its
// left through runSubSelect. The difftest corpus
// (9u_lateral_subqueries.sql) checks the same shapes against Postgres;
// these pin the parts it cannot reach: Describe, bound parameters,
// view dependencies, EXPLAIN and the parser's handling of a table
// named lateral.

import (
	"fmt"
	"reflect"
	"strings"
	"testing"

	"github.com/rohanthewiz/bytdb"
)

// latRows renders a result's rows as "a|b" lines joined by ";", NULL
// as <nil>, for compact expectations.
func latRows(res *Result) string {
	lines := make([]string, len(res.Rows))
	for i, r := range res.Rows {
		cells := make([]string, len(r))
		for j, v := range r {
			cells[j] = fmt.Sprint(v)
		}
		lines[i] = strings.Join(cells, "|")
	}
	return strings.Join(lines, ";")
}

func seedLateral(t *testing.T, d *DB) {
	t.Helper()
	exec(t, d, `create table lt (k int primary key, a int)`)
	exec(t, d, `create table lu (id int primary key, k int, v text)`)
	exec(t, d, `insert into lt values (1, 10), (2, 20), (3, 30)`)
	exec(t, d, `insert into lu values (1, 1, 'x'), (2, 1, 'y'), (3, 2, 'z'), (4, 1, 'w')`)
}

func TestN110LateralSubqueries(t *testing.T) {
	d := openDB(t)
	seedLateral(t, d)
	cases := []struct{ q, want string }{
		// Top-N per group: the body's ORDER BY and LIMIT run per row of lt.
		{`select lt.k, s.v from lt, lateral (select lu.v from lu where lu.k = lt.k order by lu.v limit 2) s order by 1, 2`,
			`1|w;1|x;2|z`},
		// An aggregate body always has one row; LEFT JOIN keeps lt's rows.
		{`select lt.k, s.n, s.m from lt left join lateral (select count(*) n, max(v) m from lu where lu.k = lt.k) s on true order by 1`,
			`1|3|y;2|1|z;3|0|<nil>`},
		// An empty body NULL-extends under LEFT JOIN and drops the row under JOIN.
		{`select lt.k, s.v from lt left join lateral (select v from lu where lu.k = lt.k and v > 'x') s on true order by 1`,
			`1|y;2|z;3|<nil>`},
		{`select lt.k, s.v from lt join lateral (select v from lu where lu.k = lt.k) s on s.v > 'w' order by 1, 2`,
			`1|x;1|y;2|z`},
		// A star body takes its own FROM's columns.
		{`select lt.k, s.* from lt, lateral (select lu.* from lu where lu.k = lt.k and lu.id > 1) s order by 1, s.id`,
			`1|2|1|y;1|4|1|w;2|3|2|z`},
		// Column aliases rename a prefix of the body's columns.
		{`select x.* from lt cross join lateral (select lt.a * 2 as d, lt.k + 1) x(dd) order by 1`,
			`20|2;40|3;60|4`},
		// A second lateral item reads the first.
		{`select lt.k, s.v, r.x from lt, lateral (select v from lu where lu.k = lt.k order by v limit 1) s, lateral (select s.v || '!' x) r order by 1`,
			`1|w|w!;2|z|z!`},
		// VALUES and a set operation as the body.
		{`select k, x from lt, lateral (values (lt.a), (lt.a + 1)) v(x) where k < 3 order by 1, 2`,
			`1|10;1|11;2|20;2|21`},
		{`select k, x from lt, lateral (select a x union all select -a) v where k = 1 order by 2`,
			`1|-10;1|10`},
		// A derived table inside the body reads the item's left (it is
		// hoisted as an InSub CTE and materialized per run, N-103).
		{`select * from lt, lateral (select * from (select lt.k * 100 z) d) s order by 1`,
			`1|10|100;2|20|200;3|30|300`},
		// A grouped body with HAVING.
		{`select lt.k, s.c from lt, lateral (select count(*) c from lu where lu.k = lt.k group by lu.k having count(*) > 1) s`,
			`1|3`},
		// A first item has nothing to its left and runs once.
		{`select * from lateral (select 1 a, 'q' b) s`, `1|q`},
		// Inside a scalar subquery, the body reads the subquery's own
		// FROM and the outer query's row.
		{`select lt.k, (select count(*) from lu, lateral (select lu.v || lt.k::text w) z where z.w like '%1') from lt order by 1`,
			`1|4;2|0;3|0`},
		// Inside EXISTS.
		{`select lt.k from lt where exists (select 1 from lu, lateral (select lu.v where lu.k = lt.k) s) order by 1`,
			`1;2`},
		// The only column the outer query reads from lt is the one the
		// body names: the column mask (colneed) must still decode it.
		{`select s.d from lt, lateral (select lt.a * 2 d) s order by 1`, `20;40;60`},
		// A CTE on the left, and an aggregate over the lateral rows.
		{`with c as (select k from lt where k > 1) select c.k, count(s.v) from c left join lateral (select v from lu where lu.k = c.k) s on true group by c.k order by 1`,
			`2|1;3|0`},
		// LATERAL before a function call is the implicit lateral (N-083).
		{`select lt.k, g from lt, lateral generate_series(1, lt.k) g where lt.k < 3 order by 1, 2`,
			`1|1;2|1;2|2`},
		{`select lt.k, g from lt, lateral pg_catalog.generate_series(1, 1) g order by 1`,
			`1|1;2|1;3|1`},
		// Without an alias (N-152): two unnamed lateral items, read by
		// unqualified names.
		{`select lt.k, x, y from lt, lateral (select lt.a + 1 x), lateral (select x * 2 y) order by 1`,
			`1|11|22;2|21|42;3|31|62`},
		// A nested lateral, inside another lateral's body.
		{`select lt.k, s.x from lt, lateral (select r.x from lu, lateral (select lu.v || lt.a::text x) r where lu.k = lt.k order by 1 limit 1) s order by 1`,
			`1|w10;2|z20`},
	}
	for _, c := range cases {
		if got := latRows(exec(t, d, c.q)); got != c.want {
			t.Errorf("%s\n got %s\nwant %s", c.q, got, c.want)
		}
	}
}

// TestN110LateralErrors: the refusals Postgres gives, in bytdb's words
// where they differ.
func TestN110LateralErrors(t *testing.T) {
	d := openDB(t)
	seedLateral(t, d)
	cases := []struct{ q, want string }{
		{`select * from lt, lateral (select 1 a) s(b, c)`, `table "s" has 1 columns available but 2 columns specified`},
		// Items to the right are not in scope.
		{`select * from lateral (select lt.k) s, lt`, `no such table in FROM`},
		{`select * from lt, lateral (select nosuch) s`, `nosuch`},
		// UPDATE ... FROM: the target is never in a FROM item's scope.
		{`update lt set a = s.c from lu, lateral (select lt.a c) s where lt.k = lu.k`, `no such table in FROM`},
		// An error inside the body surfaces when it runs.
		{`select * from lt, lateral (select 1 / (lt.k - 2) x) s`, `division by zero`},
	}
	for _, c := range cases {
		if got := execErr(t, d, c.q); !strings.Contains(got, c.want) {
			t.Errorf("%s\n got %s\nwant %s", c.q, got, c.want)
		}
	}
}

// TestN110LateralDescribeAndParams: Describe gives the body's columns
// and types, and placeholders inside the body bind, LIMIT's as bigint.
func TestN110LateralDescribeAndParams(t *testing.T) {
	d := openDB(t)
	seedLateral(t, d)
	q := `select lt.k, s.v, s.n from lt, lateral (select v, lu.id + 0.5 n from lu where lu.k = lt.k and v > $1 order by v limit $2) s order by 1, 2`
	info := describe(t, d, q)
	if want := []string{"k", "v", "n"}; !reflect.DeepEqual(info.Cols, want) {
		t.Errorf("cols %q, want %q", info.Cols, want)
	}
	if want := []bytdb.ColType{bytdb.TInt, bytdb.TString, bytdb.TNumeric}; !reflect.DeepEqual(info.Types, want) {
		t.Errorf("types %q, want %q", info.Types, want)
	}
	if want := []bytdb.ColType{bytdb.TString, bytdb.TInt}; !reflect.DeepEqual(info.Params, want) {
		t.Errorf("params %q, want %q", info.Params, want)
	}
	st, err := d.Prepare(q)
	if err != nil {
		t.Fatal(err)
	}
	res, err := st.Exec("w", int64(1))
	if err != nil {
		t.Fatal(err)
	}
	if got, want := latRows(res), `1|x|1.5;2|z|3.5`; got != want {
		t.Errorf("got %s, want %s", got, want)
	}
}

// TestN110LateralDML: UPDATE ... FROM and DELETE ... USING read a
// lateral item's rows per combined row of the FROM items before it.
func TestN110LateralDML(t *testing.T) {
	d := openDB(t)
	seedLateral(t, d)
	exec(t, d, `create table lw (id int primary key, n int)`)
	exec(t, d, `insert into lw values (1, 0), (2, 0), (3, 0)`)
	res := exec(t, d, `update lw set n = s.c from lt, lateral (select count(*) c from lu where lu.k = lt.k) s where lw.id = lt.k returning lw.*`)
	if got, want := latRows(res), `1|3;2|1;3|0`; got != want {
		t.Errorf("update returned %s, want %s", got, want)
	}
	res = exec(t, d, `delete from lw using lt, lateral (select lu.id from lu where lu.k = lt.k and lu.v = 'z') s where lw.id = lt.k returning lw.id, s.id`)
	if got, want := latRows(res), `2|3`; got != want {
		t.Errorf("delete returned %s, want %s", got, want)
	}
	// A lateral item first in UPDATE's FROM sees nothing but constants.
	res = exec(t, d, `update lw set n = s.c from lateral (select 7 c) s where lw.id = 1 returning lw.n`)
	if got, want := latRows(res), `7`; got != want {
		t.Errorf("update returned %s, want %s", got, want)
	}
}

// TestN110LateralViewAndExplain: a view over a lateral subquery reads
// it per row, depends on the body's tables, and EXPLAIN names the item.
func TestN110LateralViewAndExplain(t *testing.T) {
	d := openDB(t)
	seedLateral(t, d)
	exec(t, d, `create view lv as select lt.k, s.v from lt, lateral (select v from lu where lu.k = lt.k order by v limit 1) s`)
	if got, want := latRows(exec(t, d, `select * from lv order by 1`)), `1|w;2|z`; got != want {
		t.Errorf("view rows %s, want %s", got, want)
	}
	if msg := execErr(t, d, `drop table lu`); !strings.Contains(msg, "depend") {
		t.Errorf("drop table lu: %s; want a dependency refusal", msg)
	}
	plan := latRows(exec(t, d, `explain select * from lt, lateral (select v from lu where lu.k = lt.k) s`))
	if !strings.Contains(plan, "Subquery Scan on s") || strings.Contains(plan, "*lateral*") {
		t.Errorf("plan %s; want a Subquery Scan on s", plan)
	}
	plan = latRows(exec(t, d, `explain select * from lt, lateral (select lt.k)`))
	if !strings.Contains(plan, "Subquery Scan on unnamed_subquery") {
		t.Errorf("plan %s; want a Subquery Scan on unnamed_subquery", plan)
	}
}

// TestN110TableNamedLateral: LATERAL is only a keyword before "(" or a
// function call, so a table called lateral keeps working.
func TestN110TableNamedLateral(t *testing.T) {
	d := openDB(t)
	exec(t, d, `create table lateral (id int primary key)`)
	exec(t, d, `insert into lateral values (1), (2)`)
	if got := latRows(exec(t, d, `select count(*) from lateral`)); got != "2" {
		t.Errorf("count %s", got)
	}
	if got := latRows(exec(t, d, `select l.id from lateral l order by 1`)); got != "1;2" {
		t.Errorf("rows %s", got)
	}
}
