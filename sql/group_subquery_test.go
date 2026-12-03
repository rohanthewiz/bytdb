package sql

// N-102: a subquery in an aggregate query's group phase reads the
// enclosing query's grouped columns from the current group's key
// values, and refuses every other column with Postgres's 42803 wording.
// Every expectation is Postgres 17's answer to the same statement
// (probed 2026-12-02 on postgres:17); the shapes are also in
// sql/difftest/corpus/9g_grouped_subquery.sql, which compares them live.

import (
	"strings"
	"testing"
)

// gsDB: gs groups as x=1 (two rows, n 10 and 20), x=2 (n 30) and x=3
// (n NULL); gs2 holds two rows for x=1 and one each for x=2 and x=3.
// n is gs's second column, so a read of it must go through the key map,
// not the column's ordinal.
func gsDB(t *testing.T) *DB {
	t.Helper()
	d := openDB(t)
	exec(t, d, `create table gs (x int, n int, k int primary key)`)
	exec(t, d, `insert into gs values (1, 10, 1), (1, 20, 2), (2, 30, 3), (3, null, 4)`)
	exec(t, d, `create table gs2 (id int primary key, x int, y int)`)
	exec(t, d, `insert into gs2 values (1, 1, 5), (2, 1, 6), (3, 2, 7), (4, 3, 8)`)
	return d
}

func TestGroupedSubqueryValues(t *testing.T) {
	d := gsDB(t)
	for _, c := range []struct{ q, want string }{
		// The item's own case: a per-group lookup.
		{`select x, (select count(*) from gs g2 where g2.x = gs.x) from gs group by x`,
			"1 2 | 2 1 | 3 1"},
		// HAVING and ORDER BY sit in the same group phase.
		{`select x, count(*) from gs group by x having count(*) <= (select count(*) from gs2 where gs2.x = gs.x)`,
			"1 2 | 2 1 | 3 1"},
		{`select x from gs group by x order by (select sum(y) from gs2 where gs2.x = gs.x) desc`,
			"1 | 3 | 2"},
		// EXISTS, IN, two levels down, two keys, a positional key.
		{`select x, exists (select 1 from gs2 where gs2.x = gs.x and gs2.y > 5) from gs group by x`,
			"1 t | 2 t | 3 t"},
		{`select x, x in (select gs2.x from gs2 where gs2.y = gs.x + 4) from gs group by x`,
			"1 t | 2 f | 3 f"},
		{`select x, (select (select gs.x + gs2.y) from gs2 where gs2.x = gs.x limit 1) from gs group by x`,
			"1 6 | 2 9 | 3 11"},
		{`select x, n, (select count(*) from gs2 where gs2.x = gs.x and gs.n is not null) from gs group by x, n`,
			"1 10 2 | 1 20 2 | 2 30 1 | 3 <nil> 0"},
		{`select x, count(*), (select count(*) from gs2 where gs2.x = gs.x) from gs group by 1`,
			"1 2 2 | 2 1 1 | 3 1 1"},
		// A set function expanding each group by the subquery's value.
		{`select x, generate_series(1, (select count(*)::int from gs2 where gs2.x = gs.x)) from gs group by x order by 1, 2`,
			"1 1 | 1 2 | 2 1 | 3 1"},
		// Windows over groups (row mode): the group row is keys then
		// aggregates, so n (gs's second column) is read through key 0.
		// Before N-102 the first of these read the count, and the
		// ungrouped case in TestGroupedSubqueryErrors read the key.
		{`select n, count(*), sum(x), (select gs.n) from gs group by n order by 1`,
			"10 1 1 10 | 20 1 1 20 | 30 1 2 30 | <nil> 1 3 <nil>"},
		{`select n, (select gs.n), row_number() over (order by n) from gs group by n order by 1`,
			"10 10 1 | 20 20 2 | 30 30 3 | <nil> <nil> 4"},
		{`select n, rank() over (order by (select gs.n) desc) from gs group by n order by 1`,
			"10 4 | 20 3 | 30 2 | <nil> 1"},
		// Joins: a key from the second table (its ordinals start past
		// gs's), a USING key, a NULL-extended group.
		{`select gs2.y, (select count(*) from gs g3 where g3.x = gs2.x and g3.n is not null) from gs join gs2 on gs.x = gs2.x group by gs2.y, gs2.x order by 1`,
			"5 2 | 6 2 | 7 1 | 8 0"},
		{`select x, (select gs.x + 0) from gs join gs2 using (x) group by x order by 1`,
			"1 1 | 2 2 | 3 3"},
		// An aggregate subquery in between: the innermost reads the
		// middle query's grouped column and the outermost query's row.
		{`select gs.k, (select (select gs.x * 100 + gs2.x) from gs2 group by gs2.x order by 1 limit 1) from gs order by 1`,
			"1 101 | 2 101 | 3 201 | 4 301"},
	} {
		res, err := d.Exec(c.q)
		if err != nil {
			t.Errorf("%s: %v", c.q, err)
			continue
		}
		if got := srfText(res); got != c.want {
			t.Errorf("%s:\n got  %s\n want %s", c.q, got, c.want)
		}
	}
}

func TestGroupedSubqueryErrors(t *testing.T) {
	d := gsDB(t)
	for _, c := range []struct{ q, col string }{
		// The correlated conjunct is a pushdown template (corrsub.go):
		// its failed bind must fall back and surface the error.
		{`select x, (select count(*) from gs g2 where g2.x = gs.n) from gs group by x`, "gs.n"},
		// Named as Postgres names it, however the query spelled it.
		{`select x, (select n from gs2 limit 1) from gs group by x`, "gs.n"},
		{`select a.x, (select a.n) from gs as a group by a.x`, "a.n"},
		// A key over an expression does not make its column readable.
		{`select x + 1, (select gs.x) from gs group by x + 1`, "gs.x"},
		// No GROUP BY: one group, nothing grouped.
		{`select count(*), (select gs.x) from gs`, "gs.x"},
		// Windows over groups, the ungrouped column first or not.
		{`select x, (select gs.n), row_number() over () from gs group by x`, "gs.n"},
		{`select n, count(*), (select gs.x), row_number() over () from gs group by n`, "gs.x"},
		// Joins: the ungrouped table, and the USING merge's right copy.
		{`select gs2.y, (select gs.k) from gs join gs2 on gs.x = gs2.x group by gs2.y`, "gs.k"},
		{`select x, (select gs2.x + 0) from gs join gs2 using (x) group by x`, "gs2.x"},
		// The middle aggregate subquery's own ungrouped column.
		{`select gs.k, (select (select gs2.y) from gs2 group by gs2.x limit 1) from gs`, "gs2.y"},
	} {
		want := `subquery uses ungrouped column "` + c.col + `" from outer query`
		if _, err := d.Exec(c.q); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: err %v, want %q", c.q, err, want)
		}
	}

	// The top-level form names the column the same way (it said "n").
	want := `column "gs.n" must appear in the GROUP BY clause or be used in an aggregate function`
	if _, err := d.Exec(`select n from gs group by x`); err == nil || !strings.Contains(err.Error(), want) {
		t.Errorf("top-level ungrouped: err %v, want %q", err, want)
	}
}
