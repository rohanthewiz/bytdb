package stdlib

// Tests behind NP-50's driver pieces: opening and closing engines under
// per-path locks instead of the registry's global one, the ';' guard in
// front of SplitScript, and rows.Next dropping the rows it has handed
// out.

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"testing"
	"time"
)

// TestNP50PathLocks: while one path's open or close is in progress (its
// lock held), another path opens at once; the same path waits for it.
// The lock entries go away once nobody holds or waits for them.
func TestNP50PathLocks(t *testing.T) {
	slow, other := tempDSN(t, ""), tempDSN(t, "")
	slowAbs := mustResolve(t, slow)
	pl := lockPath(slowAbs) // stands in for a long Open or Close of slow

	done := make(chan error, 1)
	go func() {
		db, err := sql.Open(DriverName, other)
		if err == nil {
			err = db.Ping()
			db.Close()
		}
		done <- err
	}()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("opening one path waited on another path's lock")
	}

	sameDone := make(chan error, 1)
	go func() {
		db, err := sql.Open(DriverName, slow)
		if err == nil {
			err = db.Ping()
			db.Close()
		}
		sameDone <- err
	}()
	select {
	case <-sameDone:
		t.Fatal("an open of a path did not wait for that path's lock")
	case <-time.After(200 * time.Millisecond):
	}
	unlockPath(slowAbs, pl)
	if err := <-sameDone; err != nil {
		t.Fatal(err)
	}

	enginesMu.Lock()
	n, open := len(pathLocks), len(engines)
	enginesMu.Unlock()
	if n != 0 || open != 0 {
		t.Fatalf("%d path locks and %d engines left after every connector closed", n, open)
	}
}

// TestNP50PathLocksConcurrent: many goroutines opening, using and
// closing a few paths at once end with every reference released (run
// under -race).
func TestNP50PathLocksConcurrent(t *testing.T) {
	paths := []string{tempDSN(t, ""), tempDSN(t, ""), tempDSN(t, "")}
	errs := make(chan error, 24)
	for i := range 24 {
		go func() {
			db, err := sql.Open(DriverName, paths[i%len(paths)])
			if err == nil {
				// A query, not DDL: concurrent CREATE TABLE IF NOT EXISTS
				// from separate sessions can race on the catalog.
				_, err = db.Exec(`SELECT 1`)
				db.Close()
			}
			errs <- err
		}()
	}
	for range 24 {
		if err := <-errs; err != nil {
			t.Fatal(err)
		}
	}
	for _, p := range paths {
		if n := refs(t, p); n != 0 {
			t.Fatalf("%s: %d references left", p, n)
		}
	}
	enginesMu.Lock()
	n := len(pathLocks)
	enginesMu.Unlock()
	if n != 0 {
		t.Fatalf("%d path locks left", n)
	}
}

// TestNP50IsScript: the ';' guard changes no answer.
func TestNP50IsScript(t *testing.T) {
	for _, tc := range []struct {
		q    string
		want bool
	}{
		{"select 1", false},
		{"select 1;", false},
		{"select ';'", false},
		{"select 1; select 2", true},
		{"create table t (id int primary key); insert into t values (1)", true},
		{"select $$a;b$$", false},
		{"-- c; d\nselect 1", false},
		{"", false},
	} {
		if got := isScript(tc.q); got != tc.want {
			t.Errorf("isScript(%q) = %v, want %v", tc.q, got, tc.want)
		}
	}
}

// TestNP50RowsDropConsumed: each row's slot is cleared once Next has
// converted it, and the values still arrive intact.
func TestNP50RowsDropConsumed(t *testing.T) {
	db := open(t, tempDSN(t, ""))
	exec(t, db, `CREATE TABLE t (id int PRIMARY KEY, s text)`, `INSERT INTO t VALUES (1, 'a'), (2, 'b')`)
	conn, err := db.Conn(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	err = conn.Raw(func(dc any) error {
		q := dc.(driver.QueryerContext)
		r, err := q.QueryContext(context.Background(), `SELECT id, s FROM t ORDER BY id`, nil)
		if err != nil {
			return err
		}
		defer r.Close()
		rr := r.(*rows)
		dest := make([]driver.Value, 2)
		for i := range 2 {
			if err := rr.Next(dest); err != nil {
				return err
			}
			if rr.vals[i] != nil {
				t.Errorf("row %d still held after Next", i)
			}
			if dest[0] != int64(i+1) {
				t.Errorf("row %d: id %v", i, dest[0])
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}
