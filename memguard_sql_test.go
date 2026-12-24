package bytdb_test

// memguard_sql_test.go: the memory ceiling crossed part-way through a
// SQL statement or a BEGIN block. It sits here rather than in package
// sql because tripping the ceiling at a chosen row needs the engine's
// fake heap (TripHeap), which only this directory's tests can reach.

import (
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"testing"

	"github.com/rohanthewiz/btypedb"
	"github.com/rohanthewiz/bytdb"
	"github.com/rohanthewiz/bytdb/sql"
)

// eachWriteMode runs fn on a fresh database per write mode, holding
// acct(id, v) with ids 0-39 and an index on v, so that every write also
// moves an index entry.
func eachWriteMode(t *testing.T, fn func(t *testing.T, e *bytdb.Engine, d *sql.DB)) {
	for mode, opts := range map[string][]btypedb.Option{
		"serial": {bytdb.WithSyncNever()},
		"occ":    {bytdb.WithSyncNever(), bytdb.WithConcurrentWrites()},
	} {
		t.Run(mode, func(t *testing.T) {
			e, err := bytdb.Open(filepath.Join(t.TempDir(), "test.db"), opts...)
			if err != nil {
				t.Fatal(err)
			}
			defer e.Close()
			d := sql.New(e)
			for _, q := range []string{
				`create table acct (id int primary key, v int)`,
				`create index acct_v on acct (v)`,
				`insert into acct values ` + acctRows(0, 40),
			} {
				if _, err := d.Exec(q); err != nil {
					t.Fatalf("%s: %v", q, err)
				}
			}
			fn(t, e, d)
		})
	}
}

// acctRows is a VALUES list for ids [from, from+n), each with v = id.
func acctRows(from, n int) string {
	rows := make([]string, n)
	for i := range rows {
		rows[i] = fmt.Sprintf("(%d, %d)", from+i, from+i)
	}
	return strings.Join(rows, ", ")
}

// TestMemoryCeilingMidStatement: a statement that has already written
// ten rows when the heap crosses the ceiling fails as a whole, leaving
// rows and index entries as they were, and succeeds once the heap drops.
func TestMemoryCeilingMidStatement(t *testing.T) {
	eachWriteMode(t, func(t *testing.T, e *bytdb.Engine, d *sql.DB) {
		for _, q := range []string{
			`insert into acct values ` + acctRows(100, 30),
			`insert into acct select id + 200, v from acct where id < 30`,
			`insert into acct values ` + acctRows(20, 30) + ` on conflict (id) do update set v = excluded.v + 1000`,
			`update acct set v = v + 5000`,
		} {
			before := bytdb.StoreImage(t, e)
			h := bytdb.TripHeap(e, 10)
			if _, err := d.Exec(q); !errors.Is(err, bytdb.ErrOutOfMemory) {
				t.Fatalf("%.60s: err = %v, want ErrOutOfMemory", q, err)
			}
			bytdb.RequireSameStore(t, e, fmt.Sprintf("refused %.60s", q), before)

			h.Drop()
			res, err := d.Exec(q)
			if err != nil {
				t.Fatalf("%.60s: after the heap dropped: %v", q, err)
			}
			if res.RowsAffected < 30 {
				t.Errorf("%.60s: %d rows affected, want at least 30", q, res.RowsAffected)
			}
		}
	})
}

// TestMemoryCeilingMidBlock: a refusal inside BEGIN aborts the block
// like any error, and both ways out of it work while the heap is still
// over the ceiling.
func TestMemoryCeilingMidBlock(t *testing.T) {
	eachWriteMode(t, func(t *testing.T, e *bytdb.Engine, d *sql.DB) {
		s := d.NewSession()
		defer s.Close()
		must := func(q string) {
			t.Helper()
			if _, err := s.Exec(q); err != nil {
				t.Fatalf("%.60s: %v", q, err)
			}
		}
		refuse := func(q string) {
			t.Helper()
			if _, err := s.Exec(q); !errors.Is(err, bytdb.ErrOutOfMemory) {
				t.Fatalf("%.60s: err = %v, want ErrOutOfMemory", q, err)
			}
			if _, err := s.Exec(`select 1`); err == nil ||
				!strings.Contains(err.Error(), "current transaction is aborted") {
				t.Fatalf("block not aborted after the refusal: %v", err)
			}
		}

		// ROLLBACK discards the whole block, the statement that had
		// succeeded included.
		before := bytdb.StoreImage(t, e)
		h := bytdb.TripHeap(e, 10)
		must(`begin`)
		must(`insert into acct values ` + acctRows(100, 5))
		refuse(`insert into acct values ` + acctRows(110, 30))
		must(`rollback`)
		bytdb.RequireSameStore(t, e, "rolled back block", before)
		h.Drop()

		// ROLLBACK TO keeps what came before the savepoint. Deleting
		// and committing need no headroom either.
		bytdb.TripHeap(e, 10)
		must(`begin`)
		must(`insert into acct values ` + acctRows(100, 5))
		must(`savepoint s`)
		refuse(`insert into acct values ` + acctRows(110, 30))
		must(`rollback to s`)
		must(`delete from acct where id < 40`)
		must(`commit`)

		// Read once by the primary key and once by the index on v.
		for _, q := range []string{
			`select id from acct order by id`,
			`select id from acct where v >= 0 order by v`,
		} {
			res, err := d.Exec(q)
			if err != nil {
				t.Fatal(err)
			}
			if got := fmt.Sprint(res.Rows); got != "[[100] [101] [102] [103] [104]]" {
				t.Errorf("%s: %s, want ids 100 to 104", q, got)
			}
		}
	})
}
