package sql

// N-169: a function in UPDATE ... FROM or DELETE ... USING reads the FROM
// items to its left, as in a SELECT (N-083, N-166), and never the target
// table. Expectations are Postgres 17's (probed 2026-12-22; also in
// sql/difftest/corpus/9b_lateral.sql).

import (
	"strings"
	"testing"
)

func TestTargetFromFuncReadsLeft(t *testing.T) {
	d := gsDB(t)
	for _, c := range []struct{ q, want string }{
		{`update gs set n = g from gs2, generate_series(gs2.y, gs2.y) g where gs2.id = gs.k returning gs.k, gs.n`,
			"1 5 | 2 6 | 3 7 | 4 8"},
		// From a subquery in the argument, at any depth.
		{`update gs set n = g * 10 from gs2, generate_series((select gs2.y), (select (select gs2.y))) g where gs2.id = gs.k returning gs.k, gs.n`,
			"1 50 | 2 60 | 3 70 | 4 80"},
		// From another function; with an ordinality column; under an alias
		// of the target.
		{`update gs as t set n = o from generate_series(1, 4) i, generate_series(i, i) with ordinality q(g, o) where g = t.k returning t.k, t.n`,
			"1 1 | 2 1 | 3 1 | 4 1"},
		// Reading nothing to the left.
		{`update gs set n = g from generate_series(1, (select max(y) from gs2)) g where g = gs.k returning gs.k, gs.n`,
			"1 1 | 2 2 | 3 3 | 4 4"},
		{`delete from gs using gs2, generate_series(1, (select gs2.y - 6)) g where gs2.id = gs.k returning gs.k, g`, "3 1 | 4 1"},
		{`select k, n from gs order by k`, "1 1 | 2 2"},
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
	const invalid = `invalid reference to FROM-clause entry for table "gs"`
	for _, c := range []struct{ q, want string }{
		// The target, first in FROM or not, by a bare name it shares with
		// an item to the left too.
		{`update gs set n = g from generate_series(1, gs.k) g`, invalid},
		{`update gs set n = g from gs2, generate_series(1, gs.k) g`, invalid},
		{`update gs set n = g from gs2, generate_series(1, x) g`, invalid},
		{`delete from gs using gs2, generate_series(1, k) g`, invalid},
		{`update gs set n = g from generate_series(1, (select gs.k)) g`, `no such table in FROM`},
		{`update gs set n = g from gs2, generate_series(1, (select gs.k)) g`, `no such table in FROM`},
		{`update gs set n = g from gs2, generate_series(1, (select sum(gs2.y)::int)) g`,
			"aggregate functions are not allowed in functions in FROM"},
		{`update gs set n = l.s from gs2, lateral (select sum(gs2.y) s) l`,
			"aggregate functions are not allowed in FROM clause of their own query level"},
	} {
		_, err := d.Exec(c.q)
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: got %v, want %q", c.q, err, c.want)
		}
	}
}
