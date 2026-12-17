package sql

// statement_snapshot_test.go: the subqueries of a DML statement's
// per-row clauses (VALUES rows, ON CONFLICT DO UPDATE, RETURNING) read
// the database as of the statement's start and never the rows the
// statement writes, as under Postgres's statement snapshot (N-127). The
// difftest corpus (9x_statement_snapshot.sql) checks the same answers
// against Postgres; these add transaction blocks, sequences, the
// serializable read set and the hash tables NP-44 now keeps.

import (
	"errors"
	"fmt"
	"testing"

	"github.com/rohanthewiz/btypedb"
	"github.com/rohanthewiz/bytdb"
)

// snapRows renders a result's rows as one comparable string.
func snapRows(res *Result) string {
	return fmt.Sprint(res.Rows)
}

func TestN127StatementSnapshot(t *testing.T) {
	for _, keep := range []bool{true, false} {
		t.Run(fmt.Sprintf("keepHashTables=%v", keep), func(t *testing.T) {
			prev := keepHashTables
			keepHashTables = keep
			defer func() { keepHashTables = prev }()

			d := openDB(t)
			exec(t, d, `create table ss (id int primary key, k int, v int)`)
			exec(t, d, `create table su (id int primary key, k int)`)
			exec(t, d, `insert into su values (1, 1), (2, 1), (3, 1)`)
			exec(t, d, `insert into ss values (1, 1, 0), (2, 1, 0)`)

			// The item's case: row 3 is inserted between the two
			// conflicts, and row 2's DO UPDATE must not count it.
			exec(t, d, `insert into ss values (1, 1, 0), (3, 1, 0), (2, 1, 0)
				on conflict (id) do update set v = (select count(*) from su join ss s2 on s2.k = su.k where su.id = excluded.id)`)
			if got := snapRows(exec(t, d, `select id, v from ss order by id`)); got != "[[1 2] [2 2] [3 0]]" {
				t.Fatalf("DO UPDATE counted the statement's own insert: %s; want [[1 2] [2 2] [3 0]]", got)
			}

			// DO UPDATE ... WHERE reads the snapshot too.
			exec(t, d, `insert into ss values (4, 1, 0), (1, 1, 0) on conflict (id) do update
				set v = 9 where (select count(*) from ss s2) = 3`)
			if got := snapRows(exec(t, d, `select v from ss where id = 1`)); got != "[[9]]" {
				t.Fatalf("DO UPDATE WHERE saw row 4: v = %s; want [[9]]", got)
			}

			// RETURNING, for INSERT, UPDATE and DELETE: every row sees
			// the count before the statement (4 rows).
			res := exec(t, d, `insert into ss values (10, 5, 0), (11, 5, 0) returning id, (select count(*) from ss)`)
			if got := snapRows(res); got != "[[10 4] [11 4]]" {
				t.Fatalf("INSERT RETURNING: %s; want [[10 4] [11 4]]", got)
			}
			res = exec(t, d, `update ss set v = v + 1 where k = 5 returning id, (select sum(v) from ss where k = 5)`)
			if got := snapRows(res); got != "[[10 0] [11 0]]" {
				t.Fatalf("UPDATE RETURNING: %s; want [[10 0] [11 0]]", got)
			}
			res = exec(t, d, `delete from ss where k = 5 returning id, (select count(*) from ss)`)
			if got := snapRows(res); got != "[[10 6] [11 6]]" {
				t.Fatalf("DELETE RETURNING: %s; want [[10 6] [11 6]]", got)
			}
			// A correlated RETURNING subquery: the row's own id is not
			// in the snapshot for an insert...
			res = exec(t, d, `insert into ss values (12, 6, 0), (13, 6, 0) returning id, (select count(*) from ss s2 where s2.id = ss.id)`)
			if got := snapRows(res); got != "[[12 0] [13 0]]" {
				t.Fatalf("correlated INSERT RETURNING: %s; want [[12 0] [13 0]]", got)
			}
			// ...and still is for a delete.
			res = exec(t, d, `delete from ss where k = 6 returning id, (select count(*) from ss s2 where s2.id = ss.id)`)
			if got := snapRows(res); got != "[[12 1] [13 1]]" {
				t.Fatalf("correlated DELETE RETURNING: %s; want [[12 1] [13 1]]", got)
			}

			// VALUES: the second row's subquery runs after the first
			// row's write and must not see it.
			exec(t, d, `insert into ss values (20, 7, (select count(*) from ss where k = 7)), (21, 7, (select count(*) from ss where k = 7))`)
			if got := snapRows(exec(t, d, `select id, v from ss where k = 7 order by id`)); got != "[[20 0] [21 0]]" {
				t.Fatalf("VALUES subqueries saw the statement's rows: %s", got)
			}

			// UPDATE ... FROM and DELETE ... USING RETURNING.
			exec(t, d, `create table sw (id int primary key, w int)`)
			exec(t, d, `insert into sw values (20, 100), (21, 200)`)
			res = exec(t, d, `update ss set v = sw.w from sw where sw.id = ss.id returning ss.id, (select sum(v) from ss where k = 7)`)
			if got := snapRows(res); got != "[[20 0] [21 0]]" {
				t.Fatalf("UPDATE ... FROM RETURNING: %s; want [[20 0] [21 0]]", got)
			}
			res = exec(t, d, `delete from ss using sw where sw.id = ss.id returning ss.id, (select count(*) from ss where k = 7)`)
			if got := snapRows(res); got != "[[20 2] [21 2]]" {
				t.Fatalf("DELETE ... USING RETURNING: %s; want [[20 2] [21 2]]", got)
			}
		})
	}
}

// TestN127SnapshotInBlock: inside a transaction block the snapshot holds
// the block's earlier statements and not the current one's writes, and a
// sequence drawn in DO UPDATE beside a subquery still draws (the view
// hands it to the block's transaction).
func TestN127SnapshotInBlock(t *testing.T) {
	d := openDB(t)
	exec(t, d, `create table sb (id int primary key, v int)`)
	exec(t, d, `create sequence sbs`)
	s := d.NewSession()
	sexec := func(q string) *Result {
		t.Helper()
		res, err := s.Exec(q)
		if err != nil {
			t.Fatalf("Exec(%q): %v", q, err)
		}
		return res
	}
	sexec(`begin`)
	sexec(`insert into sb values (1, 0)`) // the block's earlier write
	res := sexec(`insert into sb values (2, 0), (3, 0) returning id, (select count(*) from sb)`)
	if got := snapRows(res); got != "[[2 1] [3 1]]" {
		t.Fatalf("RETURNING in a block: %s; want [[2 1] [3 1]] (the earlier statement, not this one)", got)
	}
	sexec(`insert into sb values (1, 0), (2, 0) on conflict (id) do update
		set v = nextval('sbs') * 100 + (select count(*) from sb)`)
	if got := snapRows(sexec(`select id, v from sb order by id`)); got != "[[1 103] [2 203] [3 0]]" {
		t.Fatalf("nextval beside a subquery in DO UPDATE: %s; want [[1 103] [2 203] [3 0]]", got)
	}
	sexec(`rollback`)
	if got := snapRows(exec(t, d, `select count(*) from sb`)); got != "[[0]]" {
		t.Fatalf("rolled-back block left rows: %s", got)
	}
}

// TestN127SnapshotSerializable: under SERIALIZABLE the view's reads join
// the transaction's read set, so a commit that changes what a RETURNING
// subquery read fails the transaction, as a read through the live
// transaction would.
func TestN127SnapshotSerializable(t *testing.T) {
	e, err := bytdb.Open(t.TempDir()+"/s.db", bytdb.WithConcurrentWrites())
	if err != nil {
		t.Fatal(err)
	}
	defer e.Close()
	d := New(e)
	exec(t, d, `create table sr (id int primary key, v int)`)
	exec(t, d, `create table sq (id int primary key, n int)`)
	exec(t, d, `insert into sq values (1, 10)`)

	s := d.NewSession()
	for _, q := range []string{
		`begin isolation level serializable`,
		`insert into sr values (1, 0) returning (select n from sq where id = 1)`,
	} {
		if _, err := s.Exec(q); err != nil {
			t.Fatalf("Exec(%q): %v", q, err)
		}
	}
	// Another session changes the row the subquery read.
	exec(t, d, `update sq set n = 11 where id = 1`)
	_, err = s.Exec(`commit`)
	if err == nil || !errors.Is(err, btypedb.ErrTxConflict) {
		t.Fatalf("commit = %v; want a serialization conflict for the RETURNING subquery's read", err)
	}
}

// TestN127ReadViewEngine pins bytdb.Txn.ReadView's contract directly:
// frozen at the call, read-only for rows, sequence draws forwarded,
// usable after the transaction ends, and closed by Rollback.
func TestN127ReadViewEngine(t *testing.T) {
	e, err := bytdb.Open(t.TempDir() + "/v.db")
	if err != nil {
		t.Fatal(err)
	}
	defer e.Close()
	if _, err := e.CreateTable("t", []bytdb.Column{{Name: "id", Type: bytdb.TInt}, {Name: "v", Type: bytdb.TInt}}, "id"); err != nil {
		t.Fatal(err)
	}
	d := New(e)
	exec(t, d, `create sequence vs`)

	tx, err := e.Begin(true)
	if err != nil {
		t.Fatal(err)
	}
	if err := tx.Insert("t", int64(1), int64(10)); err != nil {
		t.Fatal(err)
	}
	view, err := tx.ReadView()
	if err != nil {
		t.Fatal(err)
	}
	if err := tx.Insert("t", int64(2), int64(20)); err != nil {
		t.Fatal(err)
	}
	if _, ok, _ := view.Get("t", int64(1)); !ok {
		t.Fatal("view misses the write made before it")
	}
	if _, ok, _ := view.Get("t", int64(2)); ok {
		t.Fatal("view sees the write made after it")
	}
	if err := view.Insert("t", int64(3), int64(30)); !errors.Is(err, btypedb.ErrTxNotWritable) {
		t.Fatalf("view.Insert = %v; want ErrTxNotWritable", err)
	}
	if v, err := view.NextVal("vs"); err != nil || v != 1 {
		t.Fatalf("view.NextVal = %d, %v; want 1 drawn on the transaction", v, err)
	}
	if v, err := tx.NextVal("vs"); err != nil || v != 2 {
		t.Fatalf("tx.NextVal after the view's draw = %d, %v; want 2", v, err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if _, ok, _ := view.Get("t", int64(1)); !ok {
		t.Fatal("view stopped reading after the transaction committed")
	}
	if _, err := view.NextVal("vs"); !errors.Is(err, bytdb.ErrTxClosed) {
		t.Fatalf("view.NextVal after commit = %v; want ErrTxClosed", err)
	}
	if err := view.Rollback(); err != nil {
		t.Fatal(err)
	}
	if _, _, err := view.Get("t", int64(1)); !errors.Is(err, bytdb.ErrTxClosed) {
		t.Fatalf("Get on a released view = %v; want ErrTxClosed", err)
	}
}
