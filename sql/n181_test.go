package sql

import (
	"strings"
	"testing"
)

// TestUsingColumnBesideSameName (N-181): USING merges the columns of the
// two sides it joins, and nothing more. When another table of the FROM
// has a column of that name, a bare reference is ambiguous, as in
// Postgres. It used to mean the merged column wherever the statement
// read it, with no sign that there was a second candidate. Corpus file
// 9zc compares the same shapes with Postgres.
func TestUsingColumnBesideSameName(t *testing.T) {
	d := njDB(t)
	exec(t, d, `create table t (k int primary key, v int)`)
	exec(t, d, `insert into t values (1, 0), (2, 0)`)

	const want = `column reference "x" is ambiguous`
	for _, q := range []string{
		// However the third table joins, and on either side of the USING.
		`select x from a join b using (x) join c on c.id = a.id`,
		`select x from a join b using (x) left join c on c.id = a.id`,
		`select x from a join b using (x) cross join c`,
		`select x from a join b using (x), c`,
		`select x from c join (a join b using (x)) on c.id = a.id`,
		// Merged twice, with an unmerged x still beside it.
		`select x from a join b using (x) join d using (x) join c on c.id = a.id`,
		// Wherever the name is read.
		`select a.id from a join b using (x) join c on c.id = a.id where x = 1`,
		`select a.id from a join b using (x) join c on x = 1`,
		`select count(*) from a join b using (x) join c on c.id = a.id group by x`,
		`select a.id from a join b using (x) join c on c.id = a.id order by x`,
		`select max(x) from a join b using (x) join c on c.id = a.id`,
		`select s.v from a join b using (x) join c on c.id = a.id, lateral (select x + 1 as v) s`,
		// From a subquery, it is that level's error and not a reason to
		// look further out.
		`select (select x + 0) from a join b using (x) join c on c.id = a.id`,
		`select d.id from d where exists (select 1 from a join b using (x) join c on c.id = a.id where x = d.w)`,
		// In the other statements that have a FROM.
		`update t set v = x from a join b using (x) join c on c.id = a.id where t.k = a.id`,
		`delete from t using a join b using (x) join c on c.id = a.id where t.k = x`,
		`create view v as select x from a join b using (x) join c on c.id = a.id`,
	} {
		if _, err := d.Exec(q); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: %v, want %s", q, err, want)
		}
	}

	// What still has one meaning.
	for _, c := range []struct{ q, want string }{
		// The third table is merged too, or has no such column.
		{`select x, c.id from a join b using (x) join c using (x) where b.id = 1`, "1 1"},
		{`select x, t.k from a join b using (x) join t on t.k = a.id order by 1, b.id`, "1 1 | 2 2 | 2 2"},
		// Qualified, by either copy or the third table's own.
		{`select a.x, b.x, c.x from a join b using (x) join c on c.id = a.id where b.id = 1`, "1 1 1"},
		// ORDER BY takes an output column's name before a FROM column's.
		{`select a.x from a join b using (x) join c on c.id = a.id order by x desc`, "2 | 2 | 1"},
		// A lateral item sees only the tables before it, and an inner
		// join's condition only that join's.
		{`select s.v, c.id from a join b using (x) cross join lateral (select x + 1 as v) s join c on c.id = a.id order by 1, b.id`,
			"2 1 | 3 2 | 3 2"},
		{`select a.id, t.k from c join (a join b using (x) join t on x = t.k) on c.id = a.id order by 1, 2`, "1 1 | 2 2 | 2 2"},
	} {
		if got := srfText(exec(t, d, c.q)); got != c.want {
			t.Errorf("%s:\n got %s\nwant %s", c.q, got, c.want)
		}
	}
}

// TestStoredViewWithAmbiguousUsing: a view is stored as its text, so a
// database written before N-181 may hold one that no longer resolves.
// Only reading that view fails, with an error that says what to do; the
// catalog, its tables and the other views are unaffected, and it can be
// replaced or dropped.
func TestStoredViewWithAmbiguousUsing(t *testing.T) {
	d := njDB(t)
	// Straight into the engine, as CREATE VIEW now refuses it.
	if err := d.e.CreateView("old_v", `select x from a join b using (x) join c on c.id = a.id`, false); err != nil {
		t.Fatal(err)
	}
	exec(t, d, `create view good_v as select id from a`)

	if _, err := d.Exec(`select * from old_v`); err == nil || !strings.Contains(err.Error(), `"x" is ambiguous; qualify it`) {
		t.Errorf("reading the view: %v", err)
	}
	for _, c := range []struct{ q, want string }{
		{`select count(*) from good_v`, "4"},
		{`select viewname from pg_views order by 1`, "good_v | old_v"},
		{`select table_name, column_name from information_schema.columns where table_name in ('good_v', 'old_v')`, "good_v id"},
	} {
		if got := srfText(exec(t, d, c.q)); got != c.want {
			t.Errorf("%s: got %s, want %s", c.q, got, c.want)
		}
	}
	exec(t, d, `alter table a add column extra int`)
	exec(t, d, `create or replace view old_v as select a.x from a join b using (x) join c on c.id = a.id`)
	if got, want := srfText(exec(t, d, `select * from old_v order by 1`)), "1 | 2 | 2"; got != want {
		t.Errorf("replaced view: got %s, want %s", got, want)
	}
	exec(t, d, `drop view old_v`)
}
