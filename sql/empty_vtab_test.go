package sql

import (
	"fmt"
	"testing"
)

// TestN145EmptySetOpTables: a CTE, a view or a derived arm of a UNION
// chain whose body is a set operation that keeps nothing reads as an
// empty table. Its nil rows made the scope treat it as a stored table,
// so the scan went to the engine: relation "*derived*1" (or the CTE's,
// the view's name) does not exist. Results checked against PG17.
func TestN145EmptySetOpTables(t *testing.T) {
	d := openDB(t)
	exec(t, d, `create table se (id int primary key, a int)`)
	exec(t, d, `create table sd (id int primary key, a int)`)
	exec(t, d, `insert into se values (1, 1), (2, 2)`)
	exec(t, d, `insert into sd values (1, 2), (2, 3)`)
	exec(t, d, `create view ev as select a from sd intersect select 1`)
	cases := []struct{ q, want string }{
		{`select a from se union all select a from sd where id < 0 intersect all select count(*) from sd order by 1`, "[[1] [2]]"},
		{`select a from sd union all select null::int intersect all (select 2 limit 1) order by 1`, "[[2] [3]]"},
		{`select * from (select a from se union all select a from sd where id < 0 intersect all select count(*) from sd) x order by 1`, "[[1] [2]]"},
		{`with x as (select a from sd except select a from sd) select count(*) from x`, "[[0]]"},
		{`with x as (select a from sd where id < 0 intersect all select 1) select * from x`, "[]"},
		{`select count(*) from ev`, "[[0]]"},
		{`select a from se where exists (select from sd where id < 0 intersect select from sd)`, "[]"},
	}
	for _, c := range cases {
		if got := fmt.Sprint(exec(t, d, c.q).Rows); got != c.want {
			t.Errorf("%s\n got  %s\n want %s", c.q, got, c.want)
		}
	}
}
