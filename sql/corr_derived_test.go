package sql

// N-103: a derived table inside a subquery may read the enclosing
// query's row, as in Postgres. Derived tables hoist to statement-level
// CTEs at parse; one hoisted from an expression subquery (CTE.InSub)
// that cannot materialize with the statement's others is deferred and
// materialized per run of its subquery, typed and decorrelated against
// that run's enclosing scopes. Expectations are Postgres 17's (probed
// 2026-12-02); the shapes are also in
// sql/difftest/corpus/9m_correlated_derived_tables.sql.

import (
	"strings"
	"testing"

	"github.com/rohanthewiz/bytdb"
)

func cdDB(t *testing.T) *DB {
	t.Helper()
	d := openDB(t)
	exec(t, d, `create table cd (x int, n int, k int primary key)`)
	exec(t, d, `insert into cd values (1, 10, 1), (1, 20, 2), (2, 30, 3), (3, null, 4)`)
	exec(t, d, `create table cd3 (id int primary key, y int)`)
	exec(t, d, `insert into cd3 values (1, 10), (2, 20), (3, 30)`)
	return d
}

func TestCorrelatedDerivedTables(t *testing.T) {
	d := cdDB(t)
	for _, c := range []struct{ q, want string }{
		// The item's shape, and every subquery kind.
		{`select x, (select count(*) from (select c2.n from cd c2 where c2.x = cd.x) s) from cd order by k`,
			"1 2 | 1 2 | 2 1 | 3 1"},
		{`select k, (select max(s.n) from (select c2.n from cd c2 where c2.x = cd.x and c2.k <> cd.k) s) from cd order by k`,
			"1 20 | 2 10 | 3 <nil> | 4 <nil>"},
		{`select k, exists (select 1 from (select cd3.y from cd3 where cd3.y = cd.n) s) from cd order by k`,
			"1 t | 2 t | 3 t | 4 f"},
		{`select k, cd.n in (select s.y from (select cd3.y from cd3 where cd3.y >= cd.n) s) from cd order by k`,
			"1 t | 2 t | 3 t | 4 f"},
		{`select k, array(select s.y from (select cd3.y from cd3 where cd3.y > coalesce(cd.n, 0)) s order by 1) from cd order by k`,
			"1 {20,30} | 2 {30} | 3 {} | 4 {10,20,30}"},
		// A derived table over a correlated derived table; a UNION arm
		// reading the outer row; a nested subquery's own derived table
		// reading two levels out.
		{`select k, (select count(*) from (select * from (select cd3.y from cd3 where cd3.y > cd.n) a) b) from cd order by k`,
			"1 2 | 2 1 | 3 0 | 4 0"},
		{`select k, (select sum(s.y) from (select cd3.y from cd3 where cd3.y > cd.n union all select cd.n) s) from cd order by k`,
			"1 60 | 2 50 | 3 30 | 4 <nil>"},
		{`select k, (select count(*) from (select cd3.y, (select count(*) from (select 1 from cd c4 where c4.n = cd3.y and c4.x = cd.x) z) c from cd3) s where s.c > 0) from cd order by k`,
			"1 2 | 2 2 | 3 1 | 4 0"},
		// Typed against the outer scope: abs over an outer column.
		{`select k, (select s.y from (select cd3.y from cd3 order by abs(cd3.y - cd.n) limit 1) s) from cd order by k`,
			"1 10 | 2 20 | 3 30 | 4 10"},
		// Joined, in an aggregate query's group phase, under WHERE false.
		{`select k, (select count(*) from (select c2.n from cd c2 where c2.x = cd.x) s join cd3 on cd3.y = s.n) from cd order by k`,
			"1 2 | 2 2 | 3 1 | 4 0"},
		{`select x, (select count(*) from (select c2.n from cd c2 where c2.x = cd.x) s) from cd group by x order by x`,
			"1 2 | 2 1 | 3 1"},
		{`select x, (select count(*) from (select c2.n from cd c2 where c2.x = cd.x) s) from cd where false`, ""},
		// Uncorrelated: still materialized once with the statement.
		{`select k, (select count(*) from (select 1 from cd3) s) from cd order by k`, "1 3 | 2 3 | 3 3 | 4 3"},
		// A subquery that never runs for the bad row never fails.
		{`select k, (select count(*) from (select cd3.y / 0 from cd3 where cd3.y > cd.n) s) from cd where k = 4`, "4 0"},
	} {
		res, err := d.Exec(c.q)
		if err != nil {
			t.Errorf("%s: %v", c.q, err)
			continue
		}
		if got := srfText(res); got != c.want {
			t.Errorf("%s:\n got %s\nwant %s", c.q, got, c.want)
		}
	}
	// A real error in a deferred body surfaces when it runs.
	if _, err := d.Exec(`select k, (select count(*) from (select nope from cd3 where cd3.y > cd.n) s) from cd`); err == nil ||
		!strings.Contains(err.Error(), `column "nope" does not exist`) {
		t.Errorf("missing column: %v", err)
	}
	// Views, INSERT ... SELECT and prepared statements take the same path.
	exec(t, d, `create view cdv as select k, (select max(s.y) from (select cd3.y from cd3 where cd3.y > cd.n) s) as m from cd`)
	if got := srfText(exec(t, d, `select * from cdv order by k`)); got != "1 30 | 2 30 | 3 <nil> | 4 <nil>" {
		t.Errorf("view: %s", got)
	}
	exec(t, d, `create table cdi (k int primary key, c int)`)
	exec(t, d, `insert into cdi select k, (select count(*) from (select cd3.y from cd3 where cd3.y > cd.n) s) from cd`)
	if got := srfText(exec(t, d, `select * from cdi order by k`)); got != "1 2 | 2 1 | 3 0 | 4 0" {
		t.Errorf("insert select: %s", got)
	}
	st, err := d.Prepare(`select k, (select s.n from (select c2.n from cd c2 where c2.x = cd.x and c2.n > $1 order by 1 limit 1) s) from cd order by k`)
	if err != nil {
		t.Fatal(err)
	}
	res, err := st.Exec(int64(10))
	if err != nil {
		t.Fatal(err)
	}
	if got := srfText(res); got != "1 20 | 2 20 | 3 30 | 4 <nil>" {
		t.Errorf("prepared: %s", got)
	}
	info, err := st.Describe()
	if err != nil {
		t.Fatal(err)
	}
	if len(info.Types) != 2 || info.Types[0] != bytdb.TInt || info.Params[0] != bytdb.TInt {
		t.Errorf("describe: types %v params %v", info.Types, info.Params)
	}
	// A body projecting the outer column has no static shape for
	// Describe's or EXPLAIN's CTE pass (staticWith), which skip it; the
	// typing pass still types the subquery's sum as bigint.
	union := `select k, (select sum(s.y) from (select cd3.y from cd3 where cd3.y > cd.n union all select cd.n) s) from cd`
	st2, err := d.Prepare(union)
	if err != nil {
		t.Fatal(err)
	}
	info, err = st2.Describe()
	if err != nil {
		t.Fatal(err)
	}
	if len(info.Types) != 2 || info.Types[1] != bytdb.TInt {
		t.Errorf("describe union: %v", info.Types)
	}
	if lines := explainLines(t, d, `explain `+union); len(lines) == 0 {
		t.Error("explain: no plan")
	}
}

// A derived table in a derived table inside a subquery is typed from the
// FROM that names it, against the scopes it runs with, the inner one
// first (N-164: the With pass no longer types the inner one with no
// scope on the outer one's behalf). A star over it takes its shape from
// a description of the typed body, so the subquery reading it types as
// Postgres types it: max(five) is an integer, not text. Postgres 17
// gives integer, integer and bigint for the first three.
func TestDerivedInDerivedShapes(t *testing.T) {
	d := gsDB(t)
	for _, c := range []struct {
		q, want string
		typ     bytdb.ColType
	}{
		{`select (select max(five) from (select * from (select gs.n, 5 as five) d1) d2) from gs order by 1 limit 1`, "5", bytdb.TInt},
		{`select (select n from (select * from (select gs.n, 5 as five) d1) d2) from gs order by 1`, "10 | 20 | 30 | <nil>", bytdb.TInt},
		{`select (select count(*) from (select * from (select gs.n) d1) d2) from gs limit 1`, "1", bytdb.TInt},
		{`select (select s from (select s from (select gs.n * 2 as s) d1) d2) from gs order by 1`, "20 | 40 | 60 | <nil>", bytdb.TInt},
		{`select (select y from (select * from (select gs2.y from gs2 where gs2.x = gs.x) d1) d2 order by y limit 1) from gs order by 1`,
			"5 | 5 | 7 | 8", bytdb.TInt},
	} {
		res, err := d.Exec(c.q)
		if err != nil {
			t.Errorf("%s: %v", c.q, err)
			continue
		}
		if got := srfText(res); got != c.want {
			t.Errorf("%s:\n got %s\nwant %s", c.q, got, c.want)
		}
		if res.Types[0] != c.typ {
			t.Errorf("%s: type %q, want %q", c.q, res.Types[0], c.typ)
		}
	}
}

// A bare ORDER BY name a subquery's own item is aliased to is that
// output column, as Postgres reads ORDER BY (output names first); the
// subquery's decorrelation took it for an enclosing query's column,
// which failed with column "w" does not exist (found under N-164).
// Expectations are Postgres 17's.
func TestSubqueryOrderByAlias(t *testing.T) {
	d := gsDB(t)
	exec(t, d, `create table gs3 (z int primary key)`)
	exec(t, d, `insert into gs3 values (100), (200)`)
	for _, c := range []struct{ q, want string }{
		{`select (select gs3.z as w from gs3 order by w desc limit 1) from gs limit 1`, "200"},
		// The alias shadows the enclosing query's column of that name.
		{`select (select gs3.z as k from gs3 order by k desc limit 1) from gs limit 1`, "200"},
		// An enclosing query's column, aliased or under its own name.
		{`select (select gs.k as kk from gs3 order by kk limit 1) from gs order by 1`, "1 | 2 | 3 | 4"},
		{`select (select gs.k from gs3 order by k limit 1) from gs order by 1`, "1 | 2 | 3 | 4"},
		{`select (select gs3.z from gs3 order by gs.k, z desc limit 1) from gs limit 1`, "200"},
	} {
		res, err := d.Exec(c.q)
		if err != nil {
			t.Errorf("%s: %v", c.q, err)
			continue
		}
		if got := srfText(res); got != c.want {
			t.Errorf("%s:\n got %s\nwant %s", c.q, got, c.want)
		}
	}
}
