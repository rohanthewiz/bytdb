package sql

// N-173 to N-175, found while probing derived tables against Postgres 17
// (2026-12-22); also in sql/difftest/corpus/9m and 10.

import (
	"strings"
	"testing"
)

// N-173: a derived table whose column is only an enclosing query's keeps
// that column's type when it runs. The run's own rows report none, which
// read as text, and sum and avg refused it.
func TestDeferredDerivedColumnTypes(t *testing.T) {
	d := gsDB(t)
	for _, c := range []struct{ q, want string }{
		{`select k, (select sum(e.k) from (select gs.k from gs2) e) from gs order by 1`, "1 4 | 2 8 | 3 12 | 4 16"},
		{`select k, (select avg(e.k)::int from (select gs.k) e) from gs order by 1`, "1 1 | 2 2 | 3 3 | 4 4"},
		{`select k, (select sum(e.n) from (select gs.n where false) e) from gs order by 1`, "1 <nil> | 2 <nil> | 3 <nil> | 4 <nil>"},
		{`select k, (select sum(e.n) from (select gs.*) e) from gs order by 1`, "1 10 | 2 20 | 3 30 | 4 <nil>"},
		{`select k, (select sum(m) from (select e.k m from (select gs.k) e) f) from gs order by 1`, "1 1 | 2 2 | 3 3 | 4 4"},
		{`select x, (select sum(e.x) from (select gs.x from gs2) e) from gs group by x order by 1`, "1 4 | 2 8 | 3 12"},
	} {
		res, err := d.Exec(c.q)
		if err != nil {
			t.Errorf("%s: %v", c.q, err)
			continue
		}
		if got := srfText(res); got != c.want {
			t.Errorf("%s:\n got %s\nwant %s", c.q, got, c.want)
		}
		if got := string(res.Types[1]); got != "int" {
			t.Errorf("%s: type %s, want int", c.q, got)
		}
	}
}

// N-174: a column list shorter than the columns renames the first of
// them, for a derived table and a WITH entry alike, at the statement's
// level and in a subquery.
func TestPartialColumnList(t *testing.T) {
	d := gsDB(t)
	for _, c := range []struct{ q, cols, want string }{
		{`select * from (select 1 x, 2 y, 3 z) e(a, b)`, "a,b,z", "1 2 3"},
		{`with c(a) as (select 1 x, 2 y) select * from c`, "a,y", "1 2"},
		{`select * from (values (1, 2), (3, 4)) v(a) order by 1`, "a,column2", "1 2 | 3 4"},
		{`with c(a) as (select k, n from gs), d(p) as (select a, n from c) select sum(p) p, sum(n) n from d`, "p,n", "10 60"},
		{`select k, (select e.a + e.n from (select gs.k, gs.n from gs2 limit 1) e(a)) s from gs order by 1`, "k,s",
			"1 11 | 2 22 | 3 33 | 4 <nil>"},
		{`select k, (select sum(e.a + e.y) from (select gs2.*, gs.k from gs2) e(a)) s from gs where k = 1`, "k,s", "1 36"},
	} {
		res, err := d.Exec(c.q)
		if err != nil {
			t.Errorf("%s: %v", c.q, err)
			continue
		}
		if got := srfText(res); got != c.want {
			t.Errorf("%s:\n got %s\nwant %s", c.q, got, c.want)
		}
		if got := strings.Join(res.Cols, ","); got != c.cols {
			t.Errorf("%s: columns %s, want %s", c.q, got, c.cols)
		}
	}
	for _, c := range []struct{ q, want string }{
		{`select * from (select 1 x) e(a, b)`, `table "e" has 1 columns available but 2 columns specified`},
		{`with c(a, b) as (select 1 x) select * from c`, `WITH query "c" has 1 columns available but 2 columns specified`},
		{`select k, (select count(*) from (select gs.k) e(a, b)) from gs`, `table "e" has 1 columns available but 2 columns specified`},
	} {
		if _, err := d.Exec(c.q); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: got %v, want %q", c.q, err, c.want)
		}
	}
}

// N-175: a subquery's columns are counted as its table has them, so one
// written as a star works over a one-column table; more than one is
// refused in Postgres's words, whichever way the subquery runs.
func TestSubqueryColumnCount(t *testing.T) {
	d := gsDB(t)
	exec(t, d, `create table ids (id int primary key)`)
	exec(t, d, `insert into ids values (1), (3)`)
	for _, c := range []struct{ q, want string }{
		{`select k from gs where k in (select * from ids) order by 1`, "1 | 3"},
		{`select k from gs where k not in (select ids.* from ids) order by 1`, "2 | 4"},
		{`select (select * from ids where id > 1)`, "3"},
		{`select k from gs where exists (select * from gs2 where gs2.id = gs.k and y > 6) order by 1`, "3 | 4"},
	} {
		if got := srfText(exec(t, d, c.q)); got != c.want {
			t.Errorf("%s: got %s, want %s", c.q, got, c.want)
		}
	}
	const one, many = "subquery must return only one column", "subquery has too many columns"
	for _, c := range []struct{ q, want string }{
		{`select (select 1, 2)`, one},
		{`select (select x, y from gs2 order by 1 limit 1)`, one},
		{`select (select gs2.* from gs2)`, one},
		{`select (select * from gs2)`, one},
		{`select array(select x, y from gs2)`, one},
		{`select array(select x, y from gs2 order by 1)`, one},
		{`select 1 in (select x, y from gs2)`, many},
		{`select 1 = any (select x, y from gs2 order by 1)`, many},
		{`select k from gs where k in (select * from gs2)`, many},
	} {
		if _, err := d.Exec(c.q); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: got %v, want %q", c.q, err, c.want)
		}
	}
}
