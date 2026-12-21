package sql

// N-105: an aggregate written in a subquery whose columns are all an
// enclosing query's belongs to that query (outer_agg.go). It is computed
// per group of the enclosing query, and the subquery reads the result as
// a constant. Every expectation is Postgres 17's answer (probed
// 2026-12-20 on the same rows, gsDB); the shapes Postgres and bytdb both
// accept are also in sql/difftest/corpus/9zb_outer_level_aggregates.sql.

import (
	"strings"
	"testing"
)

func TestOuterLevelAggregates(t *testing.T) {
	d := gsDB(t)
	for _, c := range []struct{ q, want string }{
		// The item's own shapes: per group, and making an ungrouped
		// query an aggregate one (one row).
		{`select x, (select sum(gs.n)) from gs group by x order by 1`, "1 30 | 2 30 | 3 <nil>"},
		{`select (select sum(gs.n)) from gs`, "60"},
		{`select (select sum(gs.n)) from gs where false`, "<nil>"},
		{`select x, (select sum(gs.n) from gs2 where gs2.id = 1) from gs group by x order by 1`,
			"1 30 | 2 30 | 3 <nil>"},
		// Beside the subquery's own aggregate, which folds its own rows.
		{`select x, (select max(gs.n) + min(gs2.y) from gs2 where gs2.x = gs.x) from gs group by x order by 1`,
			"1 25 | 2 37 | 3 <nil>"},
		// The call's FILTER, ORDER BY, DISTINCT and delimiter are the
		// enclosing query's too.
		{`select (select sum(gs.n) filter (where gs.x = 1)) from gs`, "30"},
		{`select x, (select string_agg(gs.n::text, ',' order by gs.n)) from gs group by x order by 1`,
			"1 10,20 | 2 30 | 3 <nil>"},
		{`select x, (select count(distinct gs.n)) from gs group by x order by 1`, "1 2 | 2 1 | 3 0"},
		{`select x, (select bool_and(gs.n > 15)) from gs group by x order by 1`, "1 f | 2 t | 3 <nil>"},
		{`select x, (select avg(gs.n)::int) from gs group by x order by 1`, "1 15 | 2 30 | 3 <nil>"},
		// The enclosing query's HAVING and ORDER BY.
		{`select x from gs group by x having (select sum(gs.n)) > 15 order by 1`, "1 | 2"},
		{`select x from gs group by x order by (select sum(gs.n)) desc nulls last, 1`, "1 | 2 | 3"},
		{`select (select sum(gs.n)) from gs group by x having count(*) > 1`, "30"},
		// Anywhere in the subquery: its WHERE (a Cond, never a Pred),
		// FILTER, ORDER BY, GROUP BY, HAVING, a window beside it, and
		// another aggregate's argument.
		{`select x, (select count(*) from gs2 where gs2.y * 3 < sum(gs.n)) from gs group by x order by 1`,
			"1 4 | 2 4 | 3 0"},
		{`select x, avg(n), (select count(*) from gs2 where gs2.y * 4 < avg(gs.n)) from gs group by x order by 1`,
			"1 15.0000000000000000 0 | 2 30.0000000000000000 3 | 3 <nil> 0"},
		{`select x, (select count(*) from gs2 where gs2.x = gs.x and gs2.y > min(gs.k)) from gs group by x order by 1`,
			"1 2 | 2 1 | 3 1"},
		{`select x, (select sum(gs.n) where sum(gs.n) > 25) from gs group by x order by 1`,
			"1 30 | 2 30 | 3 <nil>"},
		{`select (select max(gs2.y) filter (where gs2.y < sum(gs.n) / 5) from gs2) from gs`, "8"},
		{`select x, (select count(*) filter (where gs2.y < max(gs.n)) from gs2) from gs group by x order by 1`,
			"1 4 | 2 4 | 3 0"},
		{`select x, (select gs2.y from gs2 order by abs(gs2.y - avg(gs.n) / 3) limit 1) from gs group by x order by 1`,
			"1 5 | 2 8 | 3 5"},
		{`select x, (select count(*) from gs2 group by sum(gs.n)) from gs group by x order by 1`,
			"1 4 | 2 4 | 3 4"},
		{`select x, (select 1 from gs2 having sum(gs.n) > 0 limit 1) from gs group by x order by 1`,
			"1 1 | 2 1 | 3 <nil>"},
		{`select x, (select max(gs.n) + row_number() over () from gs2 limit 1) from gs group by x order by 1`,
			"1 21 | 2 31 | 3 <nil>"},
		{`select x, (select sum(gs2.y + max(gs.n)) from gs2) from gs group by x order by 1`,
			"1 106 | 2 146 | 3 <nil>"},
		{`select x, (select sum(gs2.y + (select max(gs.n))) from gs2) from gs group by x order by 1`,
			"1 106 | 2 146 | 3 <nil>"},
		// Every subquery kind, and two levels down.
		{`select x, exists (select 1 from gs2 where gs2.y > avg(gs.n)) from gs group by x order by 1`,
			"1 f | 2 f | 3 f"},
		{`select x, 30 in (select sum(gs.n)) from gs group by x order by 1`, "1 t | 2 t | 3 <nil>"},
		{`select x, array(select sum(gs.n) from gs2 where gs2.x = gs.x) from gs group by x order by 1`,
			"1 {30,30} | 2 {30} | 3 {NULL}"},
		{`select x, (select (select sum(gs.n))) from gs group by x order by 1`, "1 30 | 2 30 | 3 <nil>"},
		{`select x, case when (select count(gs.n)) > 1 then 'many' else 'few' end from gs group by x order by 1`,
			"1 many | 2 few | 3 few"},
		// The owner is itself a correlated subquery: its group is per
		// outer row.
		{`select k, (select (select sum(g.n)) from gs g where g.x = gs.x) from gs order by 1`,
			"1 30 | 2 30 | 3 30 | 4 <nil>"},
		{`select k, (select (select count(g.k)) from gs g where g.x = gs.x) from gs order by 1`,
			"1 2 | 2 2 | 3 1 | 4 1"},
		{`select k, (select (select max(g.n) + gs.k) from gs g where g.x = gs.x) from gs order by 1`,
			"1 21 | 2 22 | 3 33 | 4 <nil>"},
		// One accumulator for two equal calls; windows over the groups.
		{`select sum(n), (select sum(gs.n)) from gs`, "60 60"},
		{`select x, sum((select sum(gs.n))) over () from gs group by x order by 1`, "1 60 | 2 60 | 3 60"},
		{`select x, (select sum(gs.n)), rank() over (order by x desc) from gs group by x order by 1`,
			"1 30 3 | 2 30 2 | 3 <nil> 1"},
		{`select (select sum(gs.n)) from gs union all select (select max(gs2.y)) from gs2`, "60 | 8"},
		// count(*) reads no column: the subquery's own, one row each.
		{`select (select count(*)) from gs`, "1 | 1 | 1 | 1"},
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

// The column a scalar subquery over an outer call names is the call's
// name, as Postgres names it, and it types as the call does.
func TestOuterLevelAggregateNames(t *testing.T) {
	d := gsDB(t)
	res, err := d.Exec(`select (select sum(gs.n)), (select sum(gs.n) as s2), (select count(gs.n)) from gs`)
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(res.Cols, ","); got != "sum,s2,count" {
		t.Errorf("names: got %s", got)
	}
	if got := srfText(res); got != "60 60 3" {
		t.Errorf("rows: got %s", got)
	}
	if res.Types[2] != "int" {
		t.Errorf("count's type: got %q", res.Types[2])
	}
}

// Where Postgres refuses the call, with its words (42803 on the wire).
// Each fails before a row is read, as the typing pass decides it.
func TestOuterLevelAggregateErrors(t *testing.T) {
	d := gsDB(t)
	for _, c := range []struct{ q, want string }{
		{`select x from gs where (select sum(gs.n)) > 0`, "aggregate functions are not allowed in WHERE"},
		{`select count(*) from gs group by (select sum(gs.n))`, "aggregate functions are not allowed in GROUP BY"},
		{`select sum((select sum(gs.n))) from gs`, "aggregate function calls cannot be nested"},
		{`select (select sum(max(gs.n))) from gs`, "aggregate function calls cannot be nested"},
		{`select count(*) from gs join gs2 on gs2.y < (select sum(gs.n))`,
			"aggregate functions are not allowed in JOIN conditions"},
		{`select * from gs, lateral (select sum(gs.n)) s`,
			"aggregate functions are not allowed in FROM clause of their own query level"},
		{`update gs set n = (select sum(gs.n))`, "aggregate functions are not allowed in UPDATE"},
		{`update gs set n = 1 from gs2 where gs2.x = (select max(gs.n))`, "aggregate functions are not allowed in WHERE"},
		{`delete from gs where n = (select max(gs.n))`, "aggregate functions are not allowed in WHERE"},
		{`delete from gs using gs2 where gs2.x = gs.x returning (select sum(gs2.y))`,
			"aggregate functions are not allowed in RETURNING"},
		{`insert into gs values (9, 9, 9) returning (select sum(gs.n))`,
			"aggregate functions are not allowed in RETURNING"},
		{`insert into gs values (1, 5, 1) on conflict (k) do update set n = (select sum(gs.n))`,
			"aggregate functions are not allowed in UPDATE"},
		{`insert into gs values (1, 5, 1) on conflict (k) do update set n = 1 where (select sum(gs.n)) > 0`,
			"aggregate functions are not allowed in WHERE"},
		// The call makes the enclosing query an aggregate one, so its
		// other columns must be grouped.
		{`select k, (select count(gs.k) from gs2 group by x limit 1) from gs`,
			`column "gs.k" must appear in the GROUP BY clause or be used in an aggregate function`},
		// The subquery is no aggregate query any more: one row per row
		// of its FROM.
		{`select x, (select sum(gs.n) from gs2) from gs group by x`, "more than one row returned"},
		// A column beside the call is still an ungrouped outer reference.
		{`select x, (select sum(gs.n) + gs.k) from gs group by x`, `subquery uses ungrouped column "gs.k" from outer query`},
		{`select x, (select sum(gs.n * gs2.y) from gs2 where gs2.id = 1) from gs group by x`,
			`subquery uses ungrouped column "gs.n" from outer query`},
	} {
		_, err := d.Exec(c.q)
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: got %v, want %q", c.q, err, c.want)
		}
	}
	// Nothing was written by the refused statements.
	res, err := d.Exec(`select count(*), sum(n) from gs`)
	if err != nil {
		t.Fatal(err)
	}
	if got := srfText(res); got != "4 60" {
		t.Errorf("rows after refusals: got %s", got)
	}
}

// N-164: the move reaches into the subquery's FROM, its derived tables
// (lifted to deferred WITH entries), FROM functions and LATERAL bodies.
// Every expectation is Postgres 17's (probed 2026-12-21 on gsDB's rows).
func TestOuterAggsInSubqueryFrom(t *testing.T) {
	d := gsDB(t)
	for _, c := range []struct{ q, want string }{
		// The item's derived-table shape: per group, and making an
		// ungrouped query an aggregate one (one row).
		{`select x, (select s from (select sum(gs.n) s) dt) from gs group by x order by 1`, "1 30 | 2 30 | 3 <nil>"},
		{`select (select s from (select sum(gs.n) s) dt) from gs`, "60"},
		{`select x, (select s + 1 from (select sum(gs.n) s, 1 z) dt) from gs group by x order by 1`,
			"1 31 | 2 31 | 3 <nil>"},
		// The derived table's own WHERE, GROUP BY and UNION arms.
		{`select x, (select s from (select sum(gs.n) s) dt where s > 25) from gs group by x order by 1`,
			"1 30 | 2 30 | 3 <nil>"},
		{`select x, (select count(*) from (select gs2.x, sum(gs.n) s from gs2 group by gs2.x) dt) from gs group by x order by 1`,
			"1 3 | 2 3 | 3 3"},
		{`select x, (select s from (select sum(gs.n) s union all select 0) dt order by 1 desc limit 1) from gs group by x order by 1`,
			"1 30 | 2 30 | 3 <nil>"},
		// A derived table in a derived table, one two levels down, and
		// one under EXISTS.
		{`select x, (select s from (select s from (select sum(gs.n) s) d1) d2) from gs group by x order by 1`,
			"1 30 | 2 30 | 3 <nil>"},
		{`select x, (select (select s from (select sum(gs.n) s) d2)) from gs group by x order by 1`,
			"1 30 | 2 30 | 3 <nil>"},
		{`select x, exists (select 1 from (select sum(gs.n) s) d where s > 25) from gs group by x order by 1`,
			"1 t | 2 t | 3 f"},
		// From the owner's HAVING and ORDER BY, and the subquery's WHERE.
		{`select x from gs group by x having (select s from (select sum(gs.n) s) d) > 15 order by 1`, "1 | 2"},
		{`select x from gs group by x order by (select s from (select sum(gs.n) s) d) desc nulls last, 1`, "1 | 2 | 3"},
		{`select x, (select count(*) from gs2 where gs2.y < (select s from (select sum(gs.n) s) d)) from gs group by x order by 1`,
			"1 4 | 2 4 | 3 0"},
		// The derived table is no aggregate query once its call has moved
		// out: no row stays no row. It runs per run of its subquery, never
		// once at statement start, where the body as written could
		// succeed when its outer column sits in a subquery no row reaches.
		{`select x, (select count(*) from (select sum(gs.n) s where false) d) from gs group by x order by 1`,
			"1 0 | 2 0 | 3 0"},
		{`select x, (select count(*) from (select sum((select gs.n)) s where false) d) from gs group by x order by 1`,
			"1 0 | 2 0 | 3 0"},
		{`select (select s from (select sum((select gs.n)) s) d) from gs`, "60"},
		{`select x, (select count(*) from (select sum(gs.n) s having false) d) from gs group by x order by 1`,
			"1 0 | 2 0 | 3 0"},
		// A star body.
		{`select x, (select max(s) from (select gs2.*, sum(gs.n) s from gs2) d) from gs group by x order by 1`,
			"1 30 | 2 30 | 3 <nil>"},
		// count(*) reads no column: the derived table's own, one row.
		{`select x, (select c from (select count(*) c) d) from gs group by x order by 1`, "1 1 | 2 1 | 3 1"},
		// A FROM function's argument and a LATERAL body in the subquery.
		{`select x, (select g from generate_series(1, sum(gs.n)::int) g order by g desc limit 1) from gs group by x order by 1`,
			"1 30 | 2 30 | 3 <nil>"},
		{`select x, (select l.s from gs2, lateral (select sum(gs.n) s) l limit 1) from gs group by x order by 1`,
			"1 30 | 2 30 | 3 <nil>"},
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
	// Where the owner may not aggregate, with Postgres's words.
	for _, c := range []struct{ q, want string }{
		{`select x from gs where (select s from (select sum(gs.n) s) d) > 0`, "aggregate functions are not allowed in WHERE"},
		{`select count(*) from gs group by (select s from (select sum(gs.n) s) d)`,
			"aggregate functions are not allowed in GROUP BY"},
		{`select sum((select s from (select sum(gs.n) s) d)) from gs`, "aggregate function calls cannot be nested"},
		{`select * from gs, lateral (select s from (select sum(gs.n) s) d) l`,
			"aggregate functions are not allowed in FROM clause of their own query level"},
		// One row per row of gs2 once the call has moved out.
		{`select x, (select s from (select sum(gs.n) s from gs2) dt) from gs group by x`, "more than one row returned"},
	} {
		_, err := d.Exec(c.q)
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: got %v, want %q", c.q, err, c.want)
		}
	}
}

// N-164: a call whose argument, FILTER or ORDER BY holds a subquery
// counts the columns that subquery reads toward its level, each by how
// far out of the call it reaches (Postgres's check_agg_arguments).
// Expectations are Postgres 17's (probed 2026-12-21).
func TestOuterAggsOverSubqueryArgs(t *testing.T) {
	d := gsDB(t)
	exec(t, d, `create table gs3 (z int primary key)`)
	exec(t, d, `insert into gs3 values (100), (200)`)
	for _, c := range []struct{ q, want string }{
		// The subquery reads nothing, or the owner's columns: the call is
		// the owner's.
		{`select x, (select sum(gs.n + (select 0))) from gs group by x order by 1`, "1 30 | 2 30 | 3 <nil>"},
		{`select x, (select sum(gs.n + (select gs.k))) from gs group by x order by 1`, "1 33 | 2 33 | 3 <nil>"},
		{`select x, (select sum((select gs.n))) from gs group by x order by 1`, "1 30 | 2 30 | 3 <nil>"},
		{`select (select sum(gs.n + (select 1))) from gs`, "63"},
		{`select x, (select (select sum(gs.n + (select 0)))) from gs group by x order by 1`, "1 30 | 2 30 | 3 <nil>"},
		// A subquery with an aggregate or a correlated WHERE of its own.
		{`select x, (select sum(gs.n + (select max(gs3.z) from gs3))) from gs group by x order by 1`,
			"1 430 | 2 230 | 3 <nil>"},
		{`select x, (select sum(gs.n * (select count(*) from gs2 where gs2.x = gs.x))) from gs group by x order by 1`,
			"1 60 | 2 30 | 3 <nil>"},
		// In the call's FILTER and ORDER BY.
		{`select x, (select count(*) filter (where gs.n > (select 15))) from gs group by x order by 1`, "1 1 | 2 1 | 3 0"},
		{`select x, (select count(*) filter (where exists (select 1 from gs3 where gs3.z > gs.n * 9))) from gs group by x order by 1`,
			"1 2 | 2 0 | 3 0"},
		{`select x, (select string_agg(gs.n::text, ',' order by (select -gs.n))) from gs group by x order by 1`,
			"1 20,10 | 2 30 | 3 <nil>"},
		// In the subquery's WHERE; a derived table and an ORDER BY alias
		// inside the argument's subquery.
		{`select x, (select count(*) from gs2 where gs2.y * 3 < sum(gs.n + (select 0))) from gs group by x order by 1`,
			"1 4 | 2 4 | 3 0"},
		{`select x, (select sum(gs.n + (select v from (select 1 as v) d))) from gs group by x order by 1`,
			"1 32 | 2 31 | 3 <nil>"},
		{`select x, (select sum(gs.n + (select gs3.z as w from gs3 order by w limit 1))) from gs group by x order by 1`,
			"1 230 | 2 130 | 3 <nil>"},
		// The subquery reads the call's own level: the call stays there,
		// over that level's rows (an ungrouped owner, so gs.n is a
		// constant per row).
		{`select k, (select sum(gs.n + (select gs2.y)) from gs2) from gs order by 1`, "1 66 | 2 106 | 3 146 | 4 <nil>"},
		{`select k, (select sum(gs.n + (select 1 from gs3 where gs3.z > gs2.y limit 1)) from gs2) from gs order by 1`,
			"1 44 | 2 84 | 3 124 | 4 <nil>"},
		// The top level is unchanged.
		{`select sum(n + (select 1)) from gs`, "63"},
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
		// The call stays the subquery's, over a grouped owner's column.
		{`select x, (select sum(gs.n + (select gs2.y)) from gs2) from gs group by x`,
			`subquery uses ungrouped column "gs.n" from outer query`},
		// The subquery holds a call of the outer call's own level.
		{`select (select sum(gs.n + (select max(gs.k)))) from gs`, "aggregate function calls cannot be nested"},
		{`select x from gs where (select sum(gs.n + (select 0))) > 0`, "aggregate functions are not allowed in WHERE"},
	} {
		_, err := d.Exec(c.q)
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: got %v, want %q", c.q, err, c.want)
		}
	}
	// Names and types, as Postgres gives them.
	res, err := d.Exec(`select (select s from (select sum(gs.n) s) dt), (select sum(gs.n + (select 0))), ` +
		`(select avg(gs.n + (select 0))), (select g from generate_series(1, sum(gs.n)::int) g order by g desc limit 1) from gs`)
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(res.Cols, ","); got != "s,sum,avg,g" {
		t.Errorf("names: got %s", got)
	}
	if got := srfText(res); got != "60 60 20.0000000000000000 60" {
		t.Errorf("rows: got %s", got)
	}
	if res.Types[0] != "int" || res.Types[1] != "int" || res.Types[2] != "numeric" {
		t.Errorf("types: got %v", res.Types)
	}
}

// What the move still does not reach stays refused (0A000), never folded
// over the subquery's rows: a call that holds, directly or through a
// subquery, a call of a level further out than its own. Postgres runs
// both (106 | 146 | NULL); docs/gotchas.md lists them.
func TestOuterLevelAggregatesStillRefused(t *testing.T) {
	d := gsDB(t)
	for _, q := range []string{
		`select x, (select (select sum(gs2.y + max(gs.n))) from gs2 limit 1) from gs group by x`,
		`select x, (select (select sum(gs2.y + (select max(gs.n)))) from gs2 limit 1) from gs group by x`,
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
