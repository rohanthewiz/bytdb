package sql

// N-063 at the SQL layer: every name bytdb generates for a table with a
// long name is the one Postgres generates, at most 63 bytes. Expected
// names are worked out by hand from makeObjectName.

import (
	"strings"
	"testing"
)

func TestGeneratedNamesFitPostgres(t *testing.T) {
	d := openDB(t)
	tn := strings.Repeat("a", 60)
	a := func(n int) string { return strings.Repeat("a", n) }
	exec(t, d, `create table `+tn+` (id serial primary key, c int unique check (c > 0), p int, check (p <> 0))`)
	exec(t, d, `create table par (id int primary key)`)
	exec(t, d, `alter table `+tn+` add foreign key (p) references par(id)`)
	exec(t, d, `create index on `+tn+` (c)`)
	exec(t, d, `create index on `+tn+` (c)`)
	exec(t, d, `alter table `+tn+` add check (id > 0)`)
	exec(t, d, `alter table `+tn+` add check (id > p)`) // two columns: named after neither
	exec(t, d, `alter table `+tn+` add check (id >= c)`)

	desc := d.e.TableShared(tn)
	var idx []string
	for _, ix := range desc.Indexes {
		idx = append(idx, ix.Name)
	}
	var checks []string
	for _, ck := range desc.Checks {
		checks = append(checks, ck.Name)
	}
	wantIdx := []string{a(57) + "_c_key", a(57) + "_c_idx", a(56) + "_c_idx1"}
	wantChecks := []string{a(55) + "_c_check", a(55) + "_p_check", a(54) + "_id_check", a(57) + "_check", a(56) + "_check1"}
	if strings.Join(idx, ",") != strings.Join(wantIdx, ",") {
		t.Errorf("indexes:\n got %v\nwant %v", idx, wantIdx)
	}
	if strings.Join(checks, ",") != strings.Join(wantChecks, ",") {
		t.Errorf("checks:\n got %v\nwant %v", checks, wantChecks)
	}
	if fk := desc.ForeignKeys[0].Name; fk != a(56)+"_p_fkey" { // "fkey" is 4 bytes: overhead 6
		t.Errorf("fk: %q", fk)
	}
	res := exec(t, d, `select conname from pg_constraint where contype = 'p' and conrelid = '`+tn+`'::regclass`)
	if len(res.Rows) != 1 || res.Rows[0][0] != a(58)+"_pkey" {
		t.Errorf("pkey: %v", res.Rows)
	}
	res = exec(t, d, `select pg_get_serial_sequence('`+tn+`', 'id')`)
	if len(res.Rows) != 1 || res.Rows[0][0] != "public."+a(56)+"_id_seq" {
		t.Errorf("serial sequence: %v", res.Rows)
	}
	// The generated sequence name works with the sequence functions.
	exec(t, d, `insert into `+tn+` (c, p) values (1, null)`)
	res = exec(t, d, `select currval('`+a(56)+`_id_seq')`)
	if len(res.Rows) != 1 || res.Rows[0][0] != int64(1) {
		t.Errorf("currval: %v", res.Rows)
	}
	// And the constraint names are what DDL takes.
	exec(t, d, `alter table `+tn+` drop constraint `+a(55)+`_c_check`)
	exec(t, d, `drop index `+a(56)+`_c_idx1`)
	for _, n := range append(idx, checks...) {
		if len(n) > 63 {
			t.Errorf("%q is %d bytes", n, len(n))
		}
	}
}
