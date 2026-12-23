package sql

import (
	"strings"
	"testing"

	"errors"
	"github.com/rohanthewiz/bytdb"
)

// A name inside an expression that does not resolve is refused when the
// statement is typed, whatever the data (N-184). It was looked up only
// when a row reached the expression, so on an empty table, behind a
// filter that kept no row or in a branch not taken, the statement
// succeeded. Corpus file 9zf compares the same shapes with Postgres;
// these add Describe, EXPLAIN and what bytdb lets pass on purpose.

func n184DB(t *testing.T) *DB {
	t.Helper()
	d := openDB(t)
	exec(t, d, `create table n0 (id int primary key, x int, y int)`) // stays empty
	exec(t, d, `create table m0 (id int primary key, x int, z int)`) // stays empty
	exec(t, d, `create table n1 (id int primary key, x int, y int)`)
	exec(t, d, `insert into n1 values (1, 1, 10), (2, null, 20)`)
	return d
}

func TestExpressionNamesFailUpFront(t *testing.T) {
	d := n184DB(t)
	const missing, ambiguous, noTable = `column "nosuch" does not exist`, "ambiguous", "no such table in FROM"
	for _, c := range []struct{ q, want string }{
		// Every clause of a SELECT.
		{`select case when nosuch = 1 then 1 end from n0`, missing},
		{`select n0.nosuch + 1 from n0`, `column "nosuch" of relation "n0" does not exist`},
		{`select q.id + 1 from n0`, noTable},
		{`select 1 from n0, m0 where id in (1, 2)`, ambiguous},
		{`select count(*) from n0 group by nosuch + 1`, missing},
		{`select x, count(*) from n0 group by x having nosuch in (1)`, missing},
		{`select sum(nosuch + 1) from n0`, missing},
		{`select sum(x) filter (where nosuch in (1)) from n0`, missing},
		{`select id as q from n0 order by q + 1`, `column "q" does not exist`}, // an alias is no name inside an expression
		{`select row_number() over (order by nosuch) from n0`, missing},
		{`select 1 from n0 join m0 on nosuch in (1)`, missing},
		// Rows there are, but nothing evaluates the name.
		{`select coalesce(1, nosuch) from n1`, missing},
		{`select 1 from n1 where true or nosuch in (1)`, missing},
		// No FROM at all, so no scope either.
		{`select case when true then 1 else nosuch end`, missing},
		{`select nosuch + 1 where false`, missing},
		{`select q.id + 1 where false`, noTable},
		// WITH entries and derived tables, read or not.
		{`with w as (select nosuch + 1 as k from n0) select 1`, missing},
		{`select s.nosuch + 1 from (select id from n0) s`, `does not exist`},
		// DML: SET, WHERE, RETURNING, the FROM, INSERT's query, DO UPDATE.
		{`update n0 set y = nosuch`, missing},
		{`update n1 set y = nosuch + 1 where false`, missing},
		{`update n0 set y = id from m0`, ambiguous},
		{`delete from n0 where nosuch in (1, 2)`, missing},
		{`delete from n0 returning nosuch + 1`, missing},
		{`insert into n0 (id, x) select id, nosuch + 1 from m0`, missing},
		{`insert into n0 (id) values (1) on conflict (id) do update set y = nosuch + 1`, `column "nosuch" of relation "n0" does not exist`},
		// The extension for bare names in DO UPDATE stops at a subquery.
		{`insert into n0 (id) values (1) on conflict (id) do update set y = (select y + 1)`, ambiguous},
		// VALUES has no FROM: the target's columns are not its to read.
		{`insert into n0 (id, x) values (1, case when true then 1 else id end)`, `column "id" does not exist`},
		{`insert into n0 (id, x) values (1, case when true then 1 else n0.id end)`, noTable},
		// A function or LATERAL item in FROM. In a subquery its scan, which
		// used to carry the error, is built only when a row gets there.
		{`select * from n0, generate_series(1, nosuch) g`, missing},
		{`select * from n0, m0, generate_series(1, id) g`, ambiguous},
		{`select * from n0, generate_series(1, n0.nosuch) g`, `does not exist`},
		{`select (select g from generate_series(1, nosuch) g limit 1) from n0`, missing},
		{`select (select v from lateral (select nosuch + 1 as v from m0) s) from n0`, missing},
		// A derived table's star body, in a subquery.
		{`select (select count(*) from (select * from m0 where nosuch in (1)) d) from n0`, missing},
		{`select (select count(*) from (select * from (select * from m0 where nosuch in (1)) e) d) from n0`, missing},
	} {
		if got := execErr(t, d, c.q); !strings.Contains(got, c.want) {
			t.Errorf("%s\n got %s\nwant %s", c.q, got, c.want)
		}
		if got := execErr(t, d, "explain "+c.q); !strings.Contains(got, c.want) {
			t.Errorf("explain %s\n got %s\nwant %s", c.q, got, c.want)
		}
		// A prepared statement fails at Describe, before it is run.
		st, err := d.Prepare(c.q)
		if err != nil {
			t.Errorf("Prepare(%s): %v", c.q, err)
			continue
		}
		if _, err := st.Describe(); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("Describe(%s): %v, want %s", c.q, err, c.want)
		}
	}
	// The error keeps its kind for callers that branch on it.
	if _, err := d.Exec(`update n0 set y = nosuch`); !errors.Is(err, bytdb.ErrNoSuchColumn) {
		t.Errorf("update: %v is not ErrNoSuchColumn", err)
	}
}

func TestExpressionNamesStillResolve(t *testing.T) {
	d := n184DB(t)
	for _, c := range []struct{ q, want string }{
		{`select id + 1 as x from n1 order by x + 1`, "2 | 3"}, // n1.x, not the alias
		{`select (select n1.id + 1) from n1 order by 1`, "2 | 3"},
		{`select (select case when n1.id = 1 then n1.y end) from n1 order by n1.id`, "10 | <nil>"},
		// A derived table in a subquery that reads the query around it, with
		// and without a FROM or a star of its own.
		{`select (select sum(k) from (select 1 + n1.id as k) d) from n1 order by 1`, "2 | 3"},
		{`select (select count(*) from (select i.*, n1.x + 1 as q from n1 i where n1.y in (10)) d) from n1 order by 1`, "0 | 2"},
		// Its column's type is the one its real scopes give. Typed first with
		// no scope, this passed as text, and d.k + 1 was refused (42883).
		{`select (select d.k + 1 from (select coalesce(n1.x, i.y) as k from n1 i where i.id = 1) d) from n1 order by 1`, "2 | 11"},
		{`select n1.id, g from n1, generate_series(1, n1.id) g order by 1, 2`, "1 1 | 2 1 | 2 2"},
		{`select (select count(*) from n1 i, generate_series(1, n1.id) g) from n1 order by 1`, "2 | 4"},
		// A bare name in DO UPDATE's SET or WHERE is the target row's, which
		// Postgres finds ambiguous: a bytdb extension (N-185).
		{`insert into n1 values (1, 5, 5) on conflict (id) do update set y = y + excluded.y returning y`, "15"},
		{`insert into n1 values (1, 5, 5) on conflict (id) do update set y = n1.y + 1 where x in (1) returning y`, "16"},
		{`insert into n1 values (1, 5, 5) on conflict (id) do update set y = n1.y + 1 where x = 5 returning y`, ""},
		// A catalog query may name a column bytdb's catalogs lack, as long
		// as nothing evaluates it.
		{`select c.nosuch + 1 from pg_class c where false`, ""},
		{`select 1 from pg_class c, n1 where false and c.nosuch in (1)`, ""},
	} {
		if got := srfText(exec(t, d, c.q)); got != c.want {
			t.Errorf("%s:\n got %s\nwant %s", c.q, got, c.want)
		}
	}
}
