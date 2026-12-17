package sql

// subquery_names_test.go: a name inside a subquery that resolves in no
// enclosing scope is refused when the statement is typed, whatever the
// data (N-113). Before, a subquery's body was resolved only when a row
// reached it, so these answered NULL, no rows or an empty array while
// the tables involved were empty. The difftest corpus
// (9v_subquery_name_errors.sql) checks the same refusals against
// Postgres; these add the empty-data cases it shares, Describe, and the
// shapes that must keep working.

import (
	"strings"
	"testing"
)

func TestN113SubqueryNamesFailUpFront(t *testing.T) {
	d := openDB(t)
	exec(t, d, `create table ne (id int primary key, n int)`) // stays empty
	exec(t, d, `create table nt (id int primary key, n int)`) // one row
	exec(t, d, `create table nz (id int primary key, m int)`) // stays empty
	exec(t, d, `insert into nt values (1, 1)`)
	cases := []struct{ q, want string }{
		// The outer query has a row; the subquery's table is empty.
		{`select (select nosuch from ne) from nt`, `column "nosuch" does not exist`},
		// Neither has a row: nothing evaluates the subquery at all.
		{`select (select nosuch from ne) from ne`, `column "nosuch" does not exist`},
		{`select id from ne where exists (select nosuch from nz)`, `column "nosuch" does not exist`},
		{`select id from nt where id in (select nosuch from ne)`, `column "nosuch" does not exist`},
		{`select array(select nosuch from ne) from nt`, `column "nosuch" does not exist`},
		{`select (select x.nosuch from ne x) from nt`, `does not exist`},
		{`select (select sum(nosuch) from ne) from nt`, `column "nosuch" does not exist`},
		{`select (select id from ne where nosuch = 1) from nt`, `column "nosuch" does not exist`},
		{`select (select id from ne where ne.n = nt.nosuch) from nt`, `does not exist`},
		// Ambiguous inside the subquery: n is both ne's and nt's.
		{`select (select n from ne, nt) from nt`, `ambiguous`},
		// Two levels down.
		{`select (select 1 from ne where exists (select 1 from nz where nz.m = ne.nosuch)) from nt`, `does not exist`},
		// A derived table inside a subquery (a deferred CTE, N-103).
		{`select (select count(*) from (select nosuch from ne) d) from nt`, `column "nosuch" does not exist`},
		// A LATERAL body (N-110).
		{`select * from ne, lateral (select nosuch from nz) s`, `column "nosuch" does not exist`},
		// DML: UPDATE's SET, DELETE's WHERE, INSERT ... SELECT, DO UPDATE.
		{`update nt set n = (select max(nosuch) from ne where ne.id = nt.id) where false`, `does not exist`},
		{`delete from ne where id = (select max(id) from nz where nz.m = ne.nosuch)`, `does not exist`},
		{`insert into nt select id, (select max(m) from nz where nz.id = ne.nosuch) from ne`, `does not exist`},
		{`insert into nt values (1, 1) on conflict (id) do update set n = (select count(*) from ne where ne.id = excluded.nosuch)`, `does not exist`},
	}
	for _, c := range cases {
		if got := execErr(t, d, c.q); !strings.Contains(got, c.want) {
			t.Errorf("%s\n got %s\nwant %s", c.q, got, c.want)
		}
		// Describe types the statement the same way, so a prepared
		// statement fails at Prepare/Describe rather than at its first
		// row.
		st, err := d.Prepare(c.q)
		if err != nil {
			continue
		}
		if _, err := st.Describe(); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("Describe(%s): %v, want %s", c.q, err, c.want)
		}
	}
}

// TestN113SubqueryNamesStillResolve: references the check must keep
// accepting: correlated names at every level, grouped outer columns,
// ON-clause scope, DML targets and excluded, and catalog queries whose
// subqueries name a column bytdb's catalogs lack (the check stays
// silent whenever a system catalog is in scope).
func TestN113SubqueryNamesStillResolve(t *testing.T) {
	d := openDB(t)
	exec(t, d, `create table ne (id int primary key, n int)`)
	exec(t, d, `create table nt (id int primary key, n int)`)
	exec(t, d, `create table nz (id int primary key, m int)`)
	exec(t, d, `insert into nt values (1, 1)`)
	for _, q := range []string{
		`select (select ne.n from ne where ne.n = nt.n) from nt`,
		`select nt.n, (select count(*) from ne where ne.n = nt.n) from nt group by nt.n`,
		`select n, (select count(*) from ne where ne.n = nt.n) from nt group by n`,
		`select nt.id from nt join nz on nz.m = (select max(ne.n) from ne where ne.n = nt.n)`,
		`select nt.id from nt join ne on ne.n = (select nz.m from nz where nz.id = ne.id)`,
		`select (select count(*) from (select nt.n from ne) d) from nt`,
		`select (select max(m) from nz group by id having id > nt.id) from nt`,
		`select (select m from nz order by m + nt.n limit 1) from nt`,
		`select (select m mm from nz order by mm limit 1) from nt`,
		`select id, (select count(*) from ne where ne.id = x.id) from nt x`,
		`select (select n) from nt`,
		`select * from nt, lateral (select nt.n + ne.n from ne) s`,
		`update nt set n = (select max(n) from ne where ne.id = nt.id)`,
		`update nt set n = s.c from nz, lateral (select count(*) c from ne where ne.id = nz.id) s where nt.id = nz.id`,
		`delete from nt where id = (select max(id) from ne where ne.n = nt.n)`,
		`insert into nt values (1, 1) on conflict (id) do update set n = (select count(*) from ne where ne.id = excluded.id)`,
		`select (select relname from pg_class where nosuchcol = 1) from ne`,
		`select c.relname from pg_class c where c.relname = 'nothing' and exists (select 1 from pg_attribute a where a.attrelid = c.oid and a.nosuchcol)`,
	} {
		exec(t, d, q)
	}
}
