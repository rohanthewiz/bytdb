package sql

// N-105 (part): an aggregate in a correlated subquery whose arguments
// read the enclosing query's columns beside its own, as in
// (select sum(t2.y * t.k) from t2). The aggregate is the subquery's
// (Postgres's rule: the innermost level among the columns it reads),
// and the outer column is a constant per run. These failed with "no
// such table in FROM": the aggregate rewriter keyed and typed the
// argument against the subquery's scope alone. An aggregate that reads
// only outer columns belongs to the enclosing query in Postgres, which
// bytdb does not implement; it is refused rather than folded here.
// Every expectation is Postgres 17's answer (probed 2026-12-02); the
// shapes are also in sql/difftest/corpus/9i_correlated_aggregate_args.sql.

import (
	"strings"
	"testing"
)

func TestCorrelatedAggregateArgs(t *testing.T) {
	d := gsDB(t)
	for _, c := range []struct{ q, want string }{
		{`select k, (select sum(gs2.y * gs.k) from gs2) from gs order by 1`,
			"1 26 | 2 52 | 3 78 | 4 104"},
		{`select k, (select sum(gs2.y) filter (where gs2.x = gs.x) from gs2) from gs order by 1`,
			"1 11 | 2 11 | 3 7 | 4 8"},
		{`select k, (select max(gs2.y + gs.n) from gs2 where gs2.x = gs.x) from gs order by 1`,
			"1 16 | 2 26 | 3 37 | 4 <nil>"},
		{`select k, (select string_agg(gs2.y::text, gs.k::text) from gs2) from gs order by 1`,
			"1 5161718 | 2 5262728 | 3 5363738 | 4 5464748"},
		{`select k, (select count(distinct gs2.y % gs.k) from gs2) from gs order by 1`,
			"1 1 | 2 2 | 3 3 | 4 4"},
		{`select k, (select array_agg(gs2.y order by gs2.y * gs.k desc) from gs2) from gs order by 1`,
			"1 {8,7,6,5} | 2 {8,7,6,5} | 3 {8,7,6,5} | 4 {8,7,6,5}"},
		// Unqualified: y is the subquery's, k only the outer query's.
		{`select k, (select avg(y + k) from gs2) from gs order by 1`,
			"1 7.5000000000000000 | 2 8.5000000000000000 | 3 9.5000000000000000 | 4 10.5000000000000000"},
		{`select k, (select sum(gs2.y * gs.k)::text || 'x' from gs2) from gs order by 1`,
			"1 26x | 2 52x | 3 78x | 4 104x"},
		// Grouped subqueries: an outer column in an aggregate, in a key,
		// beside a window (the window-over-groups path), in HAVING.
		{`select k, (select sum(y * gs.k) from gs2 group by x order by 1 desc limit 1) from gs order by 1`,
			"1 11 | 2 22 | 3 33 | 4 44"},
		{`select k, (select x + gs.k from gs2 group by x order by 1 limit 1) from gs order by 1`,
			"1 2 | 2 3 | 3 4 | 4 5"},
		{`select k, (select count(*) over () + gs.k from gs2 group by x limit 1) from gs order by 1`,
			"1 4 | 2 5 | 3 6 | 4 7"},
		{`select k, (select max(y) from gs2 group by x having sum(y) > gs.k * 3 order by 1 limit 1) from gs order by 1`,
			"1 6 | 2 6 | 3 6 | 4 <nil>"},
		{`select k, (select x from gs2 group by x, gs.k order by 1 limit 1) from gs order by 1`,
			"1 1 | 2 1 | 3 1 | 4 1"},
		// Two levels down, and in an aggregate query's subquery.
		{`select k, (select count(*) from gs2 where gs2.y > (select sum(g3.n * gs.k) from gs g3)) from gs order by 1`,
			"1 0 | 2 0 | 3 0 | 4 0"},
		{`select x, (select sum(gs2.y * gs.x) from gs2) from gs group by x order by 1`,
			"1 26 | 2 52 | 3 78"},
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

// An aggregate reading only the enclosing query's columns is that
// query's in Postgres (N-105, not implemented): refused, through both
// the reduced scalar runner (a plain aggregate item) and the full
// executor, never folded over the subquery's rows.
func TestOuterOnlyAggregateRefused(t *testing.T) {
	d := gsDB(t)
	for _, q := range []string{
		`select x, (select sum(gs.n)) from gs group by x`,
		`select (select sum(gs.n)) from gs`,
		`select x, (select sum(gs.n) from gs2) from gs group by x`,
		`select x, (select max(gs.n) + min(gs2.y) from gs2 where gs2.x = gs.x) from gs group by x`,
		`select (select sum(gs.n) filter (where gs.x = 1)) from gs`,
		`select x, (select string_agg(gs.n::text, ',' order by gs.n)) from gs group by x`,
		`select k, (select count(gs.k) from gs2 group by x limit 1) from gs`,
	} {
		_, err := d.Exec(q)
		if err == nil || !strings.Contains(err.Error(), "all outer-query columns is not supported") {
			t.Errorf("%s: got %v", q, err)
		}
	}
	// An ambiguous or missing local name is still that error, not an
	// outer reference.
	_, err := d.Exec(`select k, (select sum(x) from gs2, gs g3) from gs`)
	if err == nil || !strings.Contains(err.Error(), "ambiguous") {
		t.Errorf("ambiguous: got %v", err)
	}
}
