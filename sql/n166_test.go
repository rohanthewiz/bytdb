package sql

// N-166: a function in FROM whose argument holds a subquery reads the
// FROM items to its left from inside it, as Postgres's implicit LATERAL
// does. Expectations are Postgres 17's (probed 2026-12-22; also in
// sql/difftest/corpus/9b_lateral.sql).

import (
	"strings"
	"testing"
)

func TestFromFuncSubqueryArgReadsLeft(t *testing.T) {
	d := gsDB(t)
	for _, c := range []struct{ q, want string }{
		{`select k, g from gs, generate_series(1, (select gs.k)) g where k < 4 order by 1, 2`,
			"1 1 | 2 1 | 2 2 | 3 1 | 3 2 | 3 3"},
		{`select k, g from gs, generate_series(1, (select k)) g where k < 3 order by 1, 2`, "1 1 | 2 1 | 2 2"},
		{`select k, g from gs left join generate_series(3, (select gs.k)) g on true order by 1, 2`,
			"1 <nil> | 2 <nil> | 3 3 | 4 3 | 4 4"},
		// Correlated in the subquery's WHERE, nested two deep, through a
		// derived table, a FROM function and a LATERAL body.
		{`select k, g from gs, generate_series(1, (select count(*) from gs2 where gs2.x = gs.x)) g order by 1, 2`,
			"1 1 | 1 2 | 2 1 | 2 2 | 3 1 | 4 1"},
		{`select k, g from gs, generate_series(3, (select (select gs.k))) g order by 1, 2`, "3 3 | 4 3 | 4 4"},
		{`select k, g from gs, generate_series(3, (select m from (select gs.k m) d)) g order by 1, 2`, "3 3 | 4 3 | 4 4"},
		{`select k, g from gs, generate_series(3, (select h from generate_series(1, gs.k) h order by h desc limit 1)) g order by 1, 2`,
			"3 3 | 4 3 | 4 4"},
		{`select k, g from gs, generate_series(5, (select l.m from gs2, lateral (select gs.k + gs2.id m) l where gs2.id = 1)) g order by 1, 2`,
			"4 5"},
		// Two functions in a row, the second reading the first; several
		// calls in one item.
		{`select g, h from generate_series(1, 3) g, generate_series(2, (select g)) h order by 1, 2`, "2 2 | 3 2 | 3 3"},
		{`select k, a, b from gs, unnest(array(select gs2.y::text from gs2 where gs2.x = gs.x order by 1), array(select 'z' from gs2 where gs2.id < gs.k)) q(a, b) where k < 3 order by 1, 2`,
			"1 5 <nil> | 1 6 <nil> | 2 5 z | 2 6 <nil>"},
		// Inside a correlated subquery, reading both the enclosing row and
		// an item to its left; under a group's aggregate.
		{`select k, (select count(*) from gs2, generate_series(1, (select gs.k + gs2.id)) g where gs2.x = gs.x) from gs order by 1`,
			"1 5 | 2 7 | 3 6 | 4 8"},
		{`select x, (select count(*) from gs2, generate_series(1, (select max(gs.k) + gs2.id)) g) from gs group by x order by 1`,
			"1 18 | 2 22 | 3 26"},
		// Reading nothing to the left.
		{`select count(*) from gs, generate_series(1, (select max(y) from gs2)) g`, "32"},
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
	for _, c := range []struct{ q, want string }{
		// The function's own columns, and items to its right, are not in
		// scope; a name in none is an error whatever the data.
		{`select k, g from gs, generate_series(1, (select g)) g`, `column "g" does not exist`},
		{`select k, g from gs, generate_series(1, (select nosuch)) g`, `column "nosuch" does not exist`},
		{`select * from gs, generate_series(1, (select sum(gs.k)::int)) g`,
			"aggregate functions are not allowed in functions in FROM"},
	} {
		_, err := d.Exec(c.q)
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: got %v, want %q", c.q, err, c.want)
		}
	}
}

// Only a function that reads its left runs per row of it: one whose
// subquery reads its own tables or an enclosing query alone is still
// run once, as a table is.
func TestFromFuncSubqueryArgLateral(t *testing.T) {
	d := gsDB(t)
	for _, c := range []struct {
		q    string
		want bool
	}{
		{`select 1 from gs, generate_series(1, (select gs.k)) g`, true},
		{`select 1 from gs, generate_series(1, (select m from (select gs.k m) d)) g`, true},
		{`select 1 from gs, generate_series(1, (select max(y) from gs2)) g`, false},
		{`select 1 from gs, generate_series(1, (select max(x) from gs2)) g`, false}, // gs has an x too: the subquery's own wins
		{`select 1 from gs, generate_series(1, (select count(*) from gs2 where gs2.x = gs.x)) g`, true},
		{`select 1 from gs, generate_series(1, 3) g`, false},
	} {
		st, err := Parse(c.q)
		if err != nil {
			t.Fatal(err)
		}
		typed, err := d.typeStatement(st, nil)
		if err != nil {
			t.Fatalf("%s: %v", c.q, err)
		}
		if got := typed.(*Select).From[1].fn.lateral; got != c.want {
			t.Errorf("%s: lateral %v, want %v", c.q, got, c.want)
		}
	}
}
