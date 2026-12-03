package sql

// N-106: GROUP BY a table's whole primary key makes that table's other
// columns readable, as Postgres allows (functional dependency). Every
// expectation is Postgres 17's answer to the same statement (probed
// 2026-12-02 on postgres:17); the shapes are also in
// sql/difftest/corpus/9h_group_by_primary_key.sql, which compares them
// live.

import (
	"slices"
	"strings"
	"testing"
)

// pkDB: pku holds three users, pko three orders (two for user 1, one
// for user 2, none for user 3); pkc has a composite key and pkn a
// UNIQUE column beside its key.
func pkDB(t *testing.T) *DB {
	t.Helper()
	d := openDB(t)
	exec(t, d, `create table pku (id int primary key, name text, age int)`)
	exec(t, d, `create table pko (oid int primary key, uid int, amt int)`)
	exec(t, d, `create table pkc (a int, b int, v text, primary key (a, b))`)
	exec(t, d, `create table pkn (k int primary key, u int unique, v text)`)
	exec(t, d, `insert into pku values (1, 'ann', 30), (2, 'bob', 40), (3, 'cy', 50)`)
	exec(t, d, `insert into pko values (10, 1, 5), (11, 1, 7), (12, 2, 9)`)
	exec(t, d, `insert into pkc values (1, 1, 'x'), (1, 2, 'y'), (2, 1, 'z')`)
	exec(t, d, `insert into pkn values (1, 10, 'p'), (2, 20, 'q')`)
	return d
}

func TestGroupByPrimaryKeyValues(t *testing.T) {
	d := pkDB(t)
	for _, c := range []struct{ q, want string }{
		// The item's shape, inner and outer join (a NULL-extended
		// group counts zero and still reads its own columns).
		{`select pku.id, pku.name, count(pko.oid) from pku join pko on pko.uid = pku.id group by pku.id order by 1`,
			"1 ann 2 | 2 bob 1"},
		{`select pku.id, pku.name, pku.age, count(pko.oid) from pku left join pko on pko.uid = pku.id group by pku.id order by 1`,
			"1 ann 30 2 | 2 bob 40 1 | 3 cy 50 0"},
		{`select id, name from pku group by id order by 1`, "1 ann | 2 bob | 3 cy"},
		{`select name, sum(amt) from pku join pko on pko.uid = pku.id group by pku.id order by 1`,
			"ann 12 | bob 9"},
		// The key named by position, and the USING merge of the key.
		{`select id, name from pku group by 1 order by 1`, "1 ann | 2 bob | 3 cy"},
		{`select id, name, count(*) from pku join (select id, amt from pko join pku p2 on p2.id = pko.uid) j using (id) group by id order by 1`,
			"1 ann 2 | 2 bob 1"},
		// A composite key.
		{`select a, b, v from pkc group by a, b order by 1, 2`, "1 1 x | 1 2 y | 2 1 z"},
		// HAVING, ORDER BY, expressions, a subquery's outer reference
		// (N-102's reader, through colKeys).
		{`select id, name from pku group by id having age > 35 order by 1`, "2 bob | 3 cy"},
		{`select id from pku group by id order by name desc`, "3 | 2 | 1"},
		{`select id, upper(name), age * 2 from pku group by id order by 1`,
			"1 ANN 60 | 2 BOB 80 | 3 CY 100"},
		{`select id, (select pku.name) from pku group by id order by 1`, "1 ann | 2 bob | 3 cy"},
		// Windows over groups (row mode): the group row is the written
		// keys, the dependent keys, then the accumulators, so the
		// accumulator reads must land past the dependent columns.
		{`select name, count(*) over () from pku group by id order by 1`, "ann 3 | bob 3 | cy 3"},
		{`select id, name, row_number() over (order by name desc) from pku group by id order by 1`,
			"1 ann 3 | 2 bob 2 | 3 cy 1"},
		{`select pku.id, name, sum(amt), rank() over (order by sum(amt) desc) from pku join pko on pko.uid = pku.id group by pku.id order by 1`,
			"1 ann 12 1 | 2 bob 9 2"},
		// Both keys grouped: both tables readable.
		{`select pku.id, pko.amt from pku join pko on pko.uid = pku.id group by pku.id, pko.oid order by 1, 2`,
			"1 5 | 1 7 | 2 9"},
		{`select pku.name, pko.amt from pku left join pko on pko.uid = pku.id group by pko.oid, pku.id order by 1, 2`,
			"ann 5 | ann 7 | bob 9 | cy <nil>"},
		// A column also in GROUP BY stays an ordinary key.
		{`select id, name from pku group by id, name order by 1`, "1 ann | 2 bob | 3 cy"},
		// Two rows of one user joined: one group, not two.
		{`select count(*) from (select pku.id from pku join pko on pko.uid = pku.id group by pku.id) s`, "2"},
		// SET-returning call over a dependent column, per group.
		{`select id, generate_series(1, age / 20) from pku group by id order by 1, 2`,
			"1 1 | 2 1 | 2 2 | 3 1 | 3 2"},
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

func TestGroupByPrimaryKeyErrors(t *testing.T) {
	d := pkDB(t)
	for _, c := range []struct{ q, want string }{
		// Part of a composite key.
		{`select a, v from pkc group by a`, `column "pkc.v" must appear in the GROUP BY clause`},
		// A UNIQUE column is not the primary key.
		{`select u, v from pkn group by u`, `column "pkn.v" must appear in the GROUP BY clause`},
		// A derived table has no key.
		{`select x.id, x.name from (select * from pku) x group by x.id`,
			`column "x.name" must appear in the GROUP BY clause`},
		// A join's equal column counts only for its own table.
		{`select pko.uid, pku.name from pku join pko on pko.uid = pku.id group by pko.uid`,
			`column "pku.name" must appear in the GROUP BY clause`},
		{`select pku.id, pko.amt from pku join pko on pko.uid = pku.id group by pku.id`,
			`column "pko.amt" must appear in the GROUP BY clause`},
		// An expression over the key.
		{`select id + 0, name from pku group by id + 0`, `column "pku.name" must appear in the GROUP BY clause`},
		// A view has no key either.
		{`select v.id, v.name from pkv v group by v.id`, `column "v.name" must appear in the GROUP BY clause`},
	} {
		if strings.Contains(c.q, "pkv") {
			exec(t, d, `create view pkv as select * from pku`)
		}
		_, err := d.Exec(c.q)
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: got %v, want %q", c.q, err, c.want)
		}
	}
}

// EXPLAIN lists the keys the query wrote, as Postgres does; the
// dependent columns are not group keys.
func TestGroupByPrimaryKeyExplain(t *testing.T) {
	d := pkDB(t)
	got := explainLines(t, d, `explain select id, name, age from pku group by id`)
	if !slices.Contains(got, "  Group Key: id") {
		t.Fatalf("plan:\n%s", strings.Join(got, "\n"))
	}
}
