package sql

import (
	"errors"
	"strings"
	"testing"

	"github.com/rohanthewiz/bytdb"
)

// A comma, and an UPDATE or DELETE target, are not part of the joins
// that follow (N-183): JOIN binds tighter than the comma, and the target
// is in none of its FROM's joins. bytdb read both as the left side of
// the next join. Corpus file 9zc compares the same shapes with Postgres.

func TestCommaJoinScope(t *testing.T) {
	d := njDB(t)
	for _, c := range []struct{ q, want string }{
		// USING joins c and d alone, though a has an x and an id too.
		{`select a.id, c.id, d.id from a, c join d using (x) where a.id < 3 order by 1, 2`, "1 1 1 | 2 1 1"},
		{`select a.id, c.id, d.id from a, c left join d using (id) where a.id = c.id order by 1`, "1 1 1 | 2 2 2 | 3 3 3 | 4 4 <nil>"},
		{`select a.id, c.id from a, (c join d using (x)) join b using (x) where a.id = 1`, "1 1"},
		// Each operand has joins of its own.
		{`select a.id, b.id, c.id, d.id from a join b using (id), c join d using (id) where a.x = c.x order by 1, 3`,
			"1 1 1 1 | 2 2 2 2"},
		// A bare name in ON is the join's own; a has an x and a y as well.
		{`select a.id, c.id, d.id from a, c join d on abs(z) = 10 and w = 5 where a.id = 2`, "2 1 1"},
		{`select d.id, b.id, c.id from d, b join c on abs(y) = c.id and b.id = 3 where d.id = 1`, "1 3 3"},
		// LATERAL and function arguments do read across the comma.
		{`select a.id, s.v, d.id from a, c join lateral (select a.id + c.id v) s on true join d on d.id = s.v where c.id = 1 order by 1`,
			"1 2 2 | 2 3 3"},
		{`select a.id, g from a, c join generate_series(1, a.id) g on g = c.id where a.id < 3 order by 1, 2`, "1 1 | 2 1 | 2 2"},
		// A name that is not the join's may still be an enclosing query's,
		// even beside an item of that name here.
		{`select a.id, (select count(*) from a a2, c join d on d.id = a.id and c.id = d.id) from a order by 1`, "1 4 | 2 4 | 3 4 | 4 0"},
		{`select a.id, (select count(*) from b, c join d on c.id = d.id and d.x = a.x where b.x = a.x) from a order by 1`, "1 1 | 2 0 | 3 0 | 4 0"},
	} {
		if got := srfText(exec(t, d, c.q)); got != c.want {
			t.Errorf("%s:\n got %s\nwant %s", c.q, got, c.want)
		}
	}
}

func TestTargetJoinScope(t *testing.T) {
	d := njDB(t)
	exec(t, d, `create table e (id int primary key, ts timestamptz, u uuid)`)
	exec(t, d, `insert into e values (1, '2020-01-01 00:00:00Z', 'a0eebc99-9c0b-4ef8-bb6d-6bb9bd380a11')`)
	for _, c := range []struct{ q, want string }{
		// The target's own x and id are not the join's.
		{`update a set y = 50 from c join d using (x) where a.id = c.id returning a.id, a.y`, "1 50"},
		{`update a set y = 51 from c join d using (id) where a.id = c.id returning a.id, a.y`, "1 51 | 2 51 | 3 51"},
		{`update a set y = 52 from b, c join d using (id) where a.id = b.id and b.id = c.id and c.z > 10 returning a.id, a.y`, "2 52 | 3 52"},
		{`update a set y = c.z from c left join d on abs(w) = 6 and c.id = d.id where a.id = c.id and d.id is not null returning a.id, a.y`, "2 20"},
		// Their ON conditions are typed as a SELECT's are: a literal takes
		// the column's type, in a comparison and in an expression.
		{`update a set y = 53 from c join e on e.ts = '2020-01-01 00:00:00Z' and e.id = c.id where a.id = c.id returning a.id, a.y`, "1 53"},
		{`update a set y = 54 from c join e on e.ts + interval '1 day' = '2020-01-02 00:00:00Z' where a.id = c.id and c.id = 2 returning a.id, a.y`, "2 54"},
		{`update a set y = 55 from c join e on e.u = 'A0EEBC99-9C0B-4EF8-BB6D-6BB9BD380A11' where a.id = c.id and c.id = 3 returning a.id, a.y`, "3 55"},
		{`delete from a using c join d using (x) where a.id = c.id returning a.id`, "1"},
		{`delete from a using (c join d using (id)) where a.id = c.id and c.z = 20 returning a.id`, "2"},
	} {
		if got := srfText(exec(t, d, c.q)); got != c.want {
			t.Errorf("%s:\n got %s\nwant %s", c.q, got, c.want)
		}
	}

	// So are their placeholders.
	st, err := d.Prepare(`delete from a using c join d on c.id = d.id and c.z = $1 where a.id = c.id returning a.id`)
	if err != nil {
		t.Fatal(err)
	}
	info, err := st.Describe()
	if err != nil {
		t.Fatal(err)
	}
	if len(info.Params) != 1 || info.Params[0] != bytdb.TInt {
		t.Errorf("params %v, want one int", info.Params)
	}
	res, err := st.Exec(30)
	if err != nil {
		t.Fatal(err)
	}
	if got := srfText(res); got != "3" {
		t.Errorf("deleted %s, want 3", got)
	}
}

// TestJoinScopeErrors: what is refused is refused before any row, so an
// empty table does not let it pass, and says that the table is there but
// out of reach.
func TestJoinScopeErrors(t *testing.T) {
	full, empty := njDB(t), njDB(t)
	for _, s := range []string{"a", "b", "c", "d"} {
		exec(t, empty, "delete from "+s)
	}
	outside := func(table string) string { return `invalid reference to FROM-clause entry for table "` + table + `"` }
	for _, c := range []struct{ q, want string }{
		{`select 1 from a, c join d on d.id = a.id`, outside("a")},
		{`select 1 from a, c join d on abs(a.id) = d.id`, outside("a")},
		{`select 1 from a, c join d on a.id in (1, 2)`, outside("a")},
		{`select 1 from a, c join d on case when a.id = 1 then true end`, outside("a")},
		{`select 1 from a, c join d on c.id = d.id or not (abs(a.id) = 1 and d.id = 2)`, outside("a")},
		{`select 1 from a, c join d on exists (select 1 from b where b.id = a.id)`, outside("a")},
		{`select 1 from a join b on a.id = b.id, c join d on d.id = b.id`, outside("b")},
		{`select (select count(*) from b, c join d on d.id = b.id) from a`, outside("b")},
		{`select 1 from a join b on b.id = c.id join c on true`, outside("c")},
		{`select 1 from a left join (b join c on b.id = a.id) on true`, outside("a")},
		{`update a set y = 1 from c join d on d.id = a.id`, outside("a")},
		{`update a set y = 1 from b, c join d on d.id = b.id`, outside("b")},
		{`delete from a using c join d on abs(a.id) = 1`, outside("a")},
		{`delete from a t using c join d on t.id in (1, 2)`, outside("t")},
		{`delete from a using c join d on exists (select 1 from b where b.id = a.id)`, outside("a")},
		{`explain delete from a using c join d on d.id = a.id`, outside("a")},
		// A table that is nowhere is still said to be missing.
		{`select 1 from a, c join d on d.id = q.id`, "no such table in FROM"},
		{`delete from a using c join d on abs(q.id) = 1`, "no such table in FROM"},
		// Only the comma's or the target's table has the column.
		{`select 1 from a, c join d using (y)`, `column "y" specified in USING clause does not exist in left table`},
		{`delete from a using c join d using (y)`, `column "y" specified in USING clause does not exist in left table`},
		{`select 1 from a, c join d on abs(y) = 1`, `column "y" does not exist`},
		{`select 1 from a, c join d on y in (1, 2)`, `column "y" does not exist`},
		{`update a set y = 1 from c join d on y = 1`, `column "y" does not exist`},
		// Both sides of the join have it.
		{`select 1 from a, c join d on x in (1, 2)`, `"x" is ambiguous`},
		{`select x from a, c join d using (x)`, `"x" is ambiguous`},
		{`update a set y = 1 from c join d using (x) where x = 1`, `"x" is ambiguous`},
		// An UPDATE aggregates nothing, in its conditions either.
		{`update a set y = 1 from c join d on sum(c.id) = 1`, "aggregate functions are not allowed in JOIN conditions"},
		{`delete from a using c join d on (select sum(c.id)) = 1`, "aggregate functions are not allowed in JOIN conditions"},
	} {
		for _, db := range []*DB{full, empty} {
			_, err := db.Exec(c.q)
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Errorf("%s: %v, want %s", c.q, err, c.want)
			}
			if strings.HasPrefix(c.want, "invalid reference") && !errors.Is(err, bytdb.ErrNoSuchTable) {
				t.Errorf("%s: %v is not ErrNoSuchTable", c.q, err)
			}
		}
	}
}

// TestCommaJoinPlan: a comma's operand and an UPDATE's FROM add no step
// and no check to the run, so EXPLAIN draws the plain chain it always
// did, and WHERE conditions across the comma still choose the scans.
func TestCommaJoinPlan(t *testing.T) {
	d := njDB(t)
	for _, c := range []struct{ q, want string }{
		{`select a.id from a, b join c on b.x = c.x where a.id = b.x`, `Nested Loop
  ->  Nested Loop
        ->  Seq Scan on a
        ->  Index Scan using b_x on b
              Index Cond: (b.x = a.id)
  ->  Index Scan using c_x on c
        Index Cond: (c.x = b.x)
`},
		{`update a set y = 1 from b join c on b.x = c.x where a.id = b.x`, `Update on a
  ->  Nested Loop
        ->  Nested Loop
              ->  Seq Scan on a
              ->  Index Scan using b_x on b
                    Index Cond: (b.x = a.id)
        ->  Index Scan using c_x on c
              Index Cond: (c.x = b.x)
`},
	} {
		if got := explainText(t, d, c.q); got != c.want {
			t.Errorf("%s:\n%s\nwant:\n%s", c.q, got, c.want)
		}
	}
}

// TestStoredViewWithCommaJoin: a view is stored as its text, so an older
// database may hold one whose ON names a table across a comma. Reading
// it fails and says why; replacing it with the condition in WHERE
// repairs it, and nothing else is affected.
func TestStoredViewWithCommaJoin(t *testing.T) {
	d := njDB(t)
	// Straight into the engine, as CREATE VIEW refuses it now.
	if err := d.e.CreateView("old_v", `select a.id, d.w from a, c join d on d.id = a.id and c.id = 1`, false); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Exec(`select * from old_v`); err == nil || !strings.Contains(err.Error(), `invalid reference to FROM-clause entry for table "a"`) {
		t.Errorf("reading the view: %v", err)
	}
	if got, want := srfText(exec(t, d, `select viewname from pg_views`)), "old_v"; got != want {
		t.Errorf("pg_views: %s", got)
	}
	exec(t, d, `create or replace view old_v as select a.id, d.w from a, c join d on c.id = 1 where d.id = a.id`)
	if got, want := srfText(exec(t, d, `select * from old_v order by 1`)), "1 5 | 2 6 | 3 7"; got != want {
		t.Errorf("replaced view: got %s, want %s", got, want)
	}
}
