package sql

import (
	"fmt"
	"testing"
)

// TestPsql18Describe runs the queries psql 18's \d TABLE and \d+ TABLE
// send that psql 17's do not (N-180), verbatim. The first needs
// pg_partition_ancestors, the second pg_constraint's inheritance columns.
func TestPsql18Describe(t *testing.T) {
	d := openDB(t)
	exec(t, d, `create table p (id int primary key)`)
	exec(t, d, `create table k (id int primary key, pid int references p(id) on delete cascade, check (id > 0))`)
	exec(t, d, `create table lone (id int primary key)`)
	oid := func(name string) string {
		return fmt.Sprint(exec(t, d, `select oid from pg_class where relname = '`+name+`'`).Rows[0][0])
	}

	referenced := `SELECT conname, conrelid::pg_catalog.regclass AS ontable,
       pg_catalog.pg_get_constraintdef(oid, true) AS condef
  FROM pg_catalog.pg_constraint c
 WHERE confrelid IN (SELECT pg_catalog.pg_partition_ancestors('%[1]s')
                     UNION ALL VALUES ('%[1]s'::pg_catalog.regclass))
       AND contype = 'f' AND conparentid = 0
ORDER BY conname`
	if got, want := srfText(exec(t, d, fmt.Sprintf(referenced, oid("p")))),
		"k_pid_fkey k FOREIGN KEY (pid) REFERENCES p(id) ON DELETE CASCADE"; got != want {
		t.Errorf("Referenced by of p: got %q, want %q", got, want)
	}
	if got := srfText(exec(t, d, fmt.Sprintf(referenced, oid("k")))); got != "" {
		t.Errorf("Referenced by of k: got %q, want nothing", got)
	}

	// The NOT NULL constraints Postgres 18 keeps in pg_constraint; bytdb
	// follows 17, which has none.
	notNull := `SELECT c.conname, a.attname, c.connoinherit,
  c.conislocal, c.coninhcount <> 0,
  c.convalidated
FROM pg_catalog.pg_constraint c JOIN
  pg_catalog.pg_attribute a ON
    (a.attrelid = c.conrelid AND a.attnum = c.conkey[1])
WHERE c.contype = 'n' AND
  c.conrelid = '` + oid("k") + `'::pg_catalog.regclass
ORDER BY a.attnum`
	if got := srfText(exec(t, d, notNull)); got != "" {
		t.Errorf("Not-null constraints of k: got %q, want nothing", got)
	}

	// psql up to 17 lists foreign keys only for a table with triggers,
	// which in Postgres both ends of a foreign key have.
	for _, q := range []string{
		`select relname, relhastriggers from pg_class where relkind = 'r' order by 1`,
		`select tablename, hastriggers from pg_tables where schemaname = 'public' order by 1`,
	} {
		if got, want := srfText(exec(t, d, q)), "k t | lone f | p t"; got != want {
			t.Errorf("%s: got %q, want %q", q, got, want)
		}
	}
	exec(t, d, `drop table k`)
	if got, want := srfText(exec(t, d, `select relhastriggers from pg_class where relname = 'p'`)), "f"; got != want {
		t.Errorf("p without its foreign key: got %q, want %q", got, want)
	}
}
