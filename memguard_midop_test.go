package bytdb

// memguard_midop_test.go: the memory ceiling crossed part-way through
// an operation, rather than before it starts (memguard_test.go covers
// that). An operation refused at its start has staged nothing, so only
// a mid-operation refusal can show whether the undo is complete.
//
// "Nothing left behind" is checked against the whole key-value store,
// not the table's rows: a half-built index or an orphaned entry is
// invisible to a table scan but shows up as a changed store image.

import (
	"errors"
	"maps"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/rohanthewiz/btypedb"
)

// HeapTrip is a fake heap that goes over the ceiling after a set number
// of readings. It is exported (from a _test file, so only to tests) for
// the SQL half of these tests, which must live in package bytdb_test:
// package bytdb cannot import sql without a cycle.
type HeapTrip struct {
	e       *Engine
	reads   atomic.Int64
	dropped atomic.Bool
}

// TripHeap makes the next `after` memory checks pass and every later
// one fail, until Drop.
//
// Counting checks only works if every check takes a reading, but the
// guard reuses one for memSampleInterval. The fake therefore sleeps out
// that interval. resample stamps a verdict with the time from before
// the reading, so the verdict has already expired when it is published
// and the next check has to read again:
//
//	check ─▶ now = T ─▶ sample() sleeps 2ms ─▶ verdict{at: T} stored at T+2ms
//	check ─▶ now ≥ T+2ms: expired ─▶ sample() again
//
// That holds for the reading the forced-GC goroutine publishes too, so
// a late one cannot leave a stale "over" verdict behind after Drop.
func TripHeap(e *Engine, after int64) *HeapTrip {
	// A collection forced by an earlier trip publishes a reading when it
	// ends; taken from the new fake, it would use up one of the passes.
	for e.mem.gcRunning.Load() {
		time.Sleep(time.Millisecond)
	}
	h := &HeapTrip{e: e}
	f := sampleFunc(func() (live, gomemlimit uint64) {
		if h.dropped.Load() {
			return 0, 0
		}
		n := h.reads.Add(1)
		time.Sleep(memSampleInterval)
		if n > after {
			return 1000, 0
		}
		return 100, 0
	})
	e.mem.sample.Store(&f)
	e.SetMemoryCeiling(500) // also drops the cached verdict
	return h
}

// Drop brings the fake heap back under the ceiling, as a collection
// after a cleanup would.
func (h *HeapTrip) Drop() {
	h.dropped.Store(true)
	h.e.mem.verdict.Store(nil)
}

// StoreImage copies every key and value in the store: rows, index
// entries, descriptors and counters.
func StoreImage(t *testing.T, e *Engine) map[string]string {
	t.Helper()
	img := map[string]string{}
	if err := e.kv.View(func(tx *btypedb.Tx[string, []byte]) error {
		for k, v := range tx.Ascend("") {
			img[k] = string(v)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	return img
}

// RequireSameStore fails unless the store still holds exactly before.
func RequireSameStore(t *testing.T, e *Engine, what string, before map[string]string) {
	t.Helper()
	after := StoreImage(t, e)
	if maps.Equal(before, after) {
		return
	}
	var added, removed, changed int
	for k, v := range after {
		if old, ok := before[k]; !ok {
			added++
		} else if old != v {
			changed++
		}
	}
	for k := range before {
		if _, ok := after[k]; !ok {
			removed++
		}
	}
	t.Fatalf("%s: store changed: %d keys added, %d removed, %d values changed",
		what, added, removed, changed)
}

// midOpRows is enough rows for two polls during a build that polls
// every ddlMemCheckEvery, so a refusal can come at the second, with
// more than a thousand entries already collected.
const midOpRows = 2*ddlMemCheckEvery + 100

// seedUsers inserts ids [0, n) in one transaction.
func seedUsers(t *testing.T, e *Engine, n int) {
	t.Helper()
	if err := e.WriteTxn(func(tx *Txn) error {
		for i := range n {
			if err := insertUser(tx, int64(i)); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func requireOOM(t *testing.T, what string, err error) {
	t.Helper()
	if !errors.Is(err, ErrOutOfMemory) {
		t.Fatalf("%s: err = %v, want ErrOutOfMemory", what, err)
	}
}

// TestMemoryCeilingMidIndexBuild: CREATE INDEX refused part-way leaves
// no index and no entries, on disk included, and does not stand in the
// way of building it later.
func TestMemoryCeilingMidIndexBuild(t *testing.T) {
	path := filepath.Join(t.TempDir(), "test.db")
	e, err := Open(path, WithSyncNever())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { e.Close() }()
	usersTable(t, e)
	seedUsers(t, e, midOpRows)
	before := StoreImage(t, e)

	// Readings: 1 is the check before the build, 2 the poll at ~1K
	// entries, 3 the poll at ~2K. The third is the one refused, so an
	// error here can only have come from inside the build.
	TripHeap(e, 2)
	_, err = e.CreateIndex("users", "users_name", false, "name")
	requireOOM(t, "create index", err)
	RequireSameStore(t, e, "refused create index", before)
	if e.Table("users").Index("users_name") != nil {
		t.Fatal("refused index is in the descriptor")
	}

	// The refusal must not have reached the log either.
	if err := e.Close(); err != nil {
		t.Fatal(err)
	}
	if e, err = Open(path, WithSyncNever()); err != nil {
		t.Fatalf("reopen: %v", err)
	}
	RequireSameStore(t, e, "reopen after refused create index", before)

	// The same build with memory to spare (the reopened engine has the
	// real heap reading): the name is free and every row is in.
	if _, err := e.CreateIndex("users", "users_name", false, "name"); err != nil {
		t.Fatalf("create index after the refusal: %v", err)
	}
	if n := len(collect(t, e.ScanIndex("users", "users_name", nil, nil))); n != midOpRows {
		t.Fatalf("index holds %d rows, want %d", n, midOpRows)
	}
}

// TestMemoryCeilingMidForeignKey: ADD FOREIGN KEY refused while it
// collects the parent's keys records no constraint.
func TestMemoryCeilingMidForeignKey(t *testing.T) {
	e, err := Open(filepath.Join(t.TempDir(), "test.db"), WithSyncNever())
	if err != nil {
		t.Fatal(err)
	}
	defer e.Close()
	usersTable(t, e)
	seedUsers(t, e, midOpRows)
	if _, err := e.CreateTable("orders", []Column{
		{Name: "id", Type: TInt}, {Name: "user_id", Type: TInt},
	}, "id"); err != nil {
		t.Fatal(err)
	}
	mustInsert(t, e, "orders", []any{int64(1), int64(5)})
	before := StoreImage(t, e)

	fk := FKDesc{Name: "orders_user", Cols: []int{1}, RefTable: "users", RefCols: []string{"id"}}
	h := TripHeap(e, 1) // the poll at 1K parent keys passes, at 2K it does not
	requireOOM(t, "add foreign key", e.AddForeignKey("orders", fk, true))
	RequireSameStore(t, e, "refused add foreign key", before)

	if n := len(e.Table("orders").ForeignKeys); n != 0 {
		t.Fatalf("descriptor lists %d foreign keys after the refusal, want 0", n)
	}

	h.Drop()
	if err := e.AddForeignKey("orders", fk, true); err != nil {
		t.Fatalf("add foreign key after the heap dropped: %v", err)
	}
	if n := len(e.Table("orders").ForeignKeys); n != 1 {
		t.Fatalf("descriptor lists %d foreign keys, want 1", n)
	}
}

// TestMemoryCeilingMidTxn: the ceiling crossed between two writes of
// one transaction, in both write modes.
func TestMemoryCeilingMidTxn(t *testing.T) {
	for mode, e := range np26Engines(t) {
		t.Run(mode, func(t *testing.T) {
			usersTable(t, e)
			if _, err := e.CreateIndex("users", "users_name", false, "name"); err != nil {
				t.Fatal(err)
			}
			seedUsers(t, e, 5)
			before := StoreImage(t, e)

			// WriteTxn: the closure returns the refusal, so the ten
			// writes that passed are rolled back with the one refused.
			h := TripHeap(e, 10)
			staged := 0
			err := e.WriteTxn(func(tx *Txn) error {
				for i := range 20 {
					if err := insertUser(tx, int64(100+i)); err != nil {
						return err
					}
					staged++
				}
				return nil
			})
			requireOOM(t, "WriteTxn", err)
			if staged != 10 {
				t.Fatalf("staged %d writes before the refusal, want 10", staged)
			}
			RequireSameStore(t, e, "refused WriteTxn", before)
			h.Drop()

			// Begin/Commit: a refused write stages nothing, so a caller
			// may commit what it has. Commit itself is never refused:
			// the memory is already in use, and committing releases the
			// transaction's private copy.
			tx, err := e.Begin(true)
			if err != nil {
				t.Fatal(err)
			}
			defer tx.Rollback()
			TripHeap(e, 3)
			for i := range 3 {
				if err := insertUser(tx, int64(200+i)); err != nil {
					t.Fatalf("insert %d under the ceiling: %v", i, err)
				}
			}
			requireOOM(t, "Txn insert", insertUser(tx, 203))
			_, err = tx.Update("users", []any{int64(0)}, map[string]any{"name": "changed"})
			requireOOM(t, "Txn update", err)
			if ok, err := tx.Delete("users", int64(4)); err != nil || !ok {
				t.Fatalf("Txn delete over the ceiling: ok=%v err=%v", ok, err)
			}
			if err := tx.Commit(); err != nil {
				t.Fatalf("commit over the ceiling: %v", err)
			}

			var ids []int64
			for _, r := range collect(t, e.Scan("users")) {
				ids = append(ids, r.Vals[0].(int64))
				if r.Vals[1] == "changed" {
					t.Errorf("row %v kept a refused update", r.Vals[0])
				}
			}
			want := []int64{0, 1, 2, 3, 200, 201, 202}
			if len(ids) != len(want) {
				t.Fatalf("ids = %v, want %v", ids, want)
			}
			for i := range want {
				if ids[i] != want[i] {
					t.Fatalf("ids = %v, want %v", ids, want)
				}
			}
			if n := len(collect(t, e.ScanIndex("users", "users_name", nil, nil))); n != len(want) {
				t.Errorf("index holds %d rows, table %d", n, len(want))
			}
		})
	}
}

// TestMemoryCeilingMidRewrite: a statement that rewrites every row,
// refused part-way, leaves rows, indexes, counters and descriptor as
// they were, and runs once the heap has dropped.
//
// `after` places the refusal. Every rewrite checks once before it
// starts, then at rows 1024 and 2048 of each loop that polls:
//
//	rebuildTable   1 start │ 2, 3 reading │ 4, 5 writing
//	backfills      1 start │ 2, 3 writing
//
// Refusing the fifth of rebuildTable's is the hardest case to undo: the
// table's key space has been cleared and most of it written again.
func TestMemoryCeilingMidRewrite(t *testing.T) {
	alterType := func(e *Engine) error {
		return e.AlterColumnType("users", "score", ColumnTypeChange{Type: TString,
			Using: func(old Row) (any, error) { return "x", nil }})
	}
	for _, tc := range []struct {
		name  string
		after int64
		run   func(e *Engine) error
	}{
		{"alter type, reading", 2, alterType},
		{"alter type, writing", 4, alterType},
		{"set primary key, writing", 4, func(e *Engine) error {
			return e.SetPrimaryKey("users", "id", "name")
		}},
		{"add column default", 2, func(e *Engine) error {
			return e.AddColumn("users", Column{Name: "d", Type: TInt, Default: "7"})
		}},
		{"add identity column", 2, func(e *Engine) error {
			return e.AddColumn("users", Column{Name: "n", Type: TInt, Identity: true})
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for mode, e := range np26Engines(t) {
				usersTable(t, e)
				if _, err := e.CreateIndex("users", "users_name", false, "name"); err != nil {
					t.Fatal(err)
				}
				seedUsers(t, e, midOpRows)
				before := StoreImage(t, e)

				h := TripHeap(e, tc.after)
				requireOOM(t, mode, tc.run(e))
				RequireSameStore(t, e, mode+": refused rewrite", before)

				h.Drop()
				if err := tc.run(e); err != nil {
					t.Fatalf("%s: after the heap dropped: %v", mode, err)
				}
				if n := len(collect(t, e.Scan("users"))); n != midOpRows {
					t.Errorf("%s: table holds %d rows, want %d", mode, n, midOpRows)
				}
				if n := len(collect(t, e.ScanIndex("users", "users_name", nil, nil))); n != midOpRows {
					t.Errorf("%s: index holds %d rows, want %d", mode, n, midOpRows)
				}
			}
		})
	}
}

// TestMemoryCeilingRefusesRewrites: the two whole-table rewrites are
// refused before they start when the heap is already over, on a table
// too small to reach a poll.
func TestMemoryCeilingRefusesRewrites(t *testing.T) {
	e := openEngine(t, filepath.Join(t.TempDir(), "test.db"))
	defer e.Close()
	usersTable(t, e)
	seedUsers(t, e, 5)
	before := StoreImage(t, e)

	h := TripHeap(e, 0)
	toText := ColumnTypeChange{Type: TString, Using: func(old Row) (any, error) { return "x", nil }}
	requireOOM(t, "alter column type", e.AlterColumnType("users", "score", toText))
	RequireSameStore(t, e, "refused alter column type", before)
	requireOOM(t, "set primary key", e.SetPrimaryKey("users", "id", "name"))
	RequireSameStore(t, e, "refused set primary key", before)

	h.Drop()
	if err := e.AlterColumnType("users", "score", toText); err != nil {
		t.Errorf("alter column type after the heap dropped: %v", err)
	}
	if err := e.SetPrimaryKey("users", "id", "name"); err != nil {
		t.Errorf("set primary key after the heap dropped: %v", err)
	}
}

// TestMemoryCeilingAllowsFreeing: every operation that gives memory
// back works over the ceiling, and does give it back. This is the
// documented way out, so a refusal here would leave an operator with
// no move but a restart. (Cascades are the SQL layer's; package sql's
// TestMemoryCeilingSQLFreeing covers them.)
func TestMemoryCeilingAllowsFreeing(t *testing.T) {
	for mode, e := range np26Engines(t) {
		t.Run(mode, func(t *testing.T) {
			usersTable(t, e)
			seedUsers(t, e, 50)
			if _, err := e.CreateIndex("users", "users_name", false, "name"); err != nil {
				t.Fatal(err)
			}
			if _, err := e.CreateTable("orders", []Column{
				{Name: "id", Type: TInt}, {Name: "user_id", Type: TInt}, {Name: "note", Type: TString},
			}, "id"); err != nil {
				t.Fatal(err)
			}
			for i := range 50 {
				mustInsert(t, e, "orders", []any{int64(i), int64(i), "n"})
			}
			if err := e.AddForeignKey("orders", FKDesc{Name: "orders_user", Cols: []int{1},
				RefTable: "users", RefCols: []string{"id"}}, true); err != nil {
				t.Fatal(err)
			}

			TripHeap(e, 0) // over from the first check on
			requireOOM(t, "insert", e.Insert("orders", int64(1000), int64(1), "n"))

			// step runs one operation and checks how many keys it freed.
			// The descriptor-only ones (freed 0) must still go through.
			step := func(what string, freed int, fn func() error) {
				t.Helper()
				keys := e.Stats().Keys
				if err := fn(); err != nil {
					t.Fatalf("%s over the ceiling: %v", what, err)
				}
				if got := keys - e.Stats().Keys; got != freed {
					t.Errorf("%s freed %d keys, want %d", what, got, freed)
				}
			}
			step("delete", 2, func() error { // the row and its index entry
				_, err := e.Delete("users", int64(7))
				return err
			})
			step("drop column", 0, func() error { return e.DropColumn("orders", "note") })
			step("drop index", 49, func() error { return e.DropIndex("users", "users_name") })
			step("truncate", 50, func() error { return e.Truncate("orders", true) })
			step("drop foreign key", 0, func() error {
				_, err := e.DropForeignKey("orders", "orders_user")
				return err
			})
			// 49 rows plus the catalog's keys for the table; the exact
			// catalog share is not this test's business.
			keys := e.Stats().Keys
			if err := e.DropTable("users"); err != nil {
				t.Fatalf("drop table over the ceiling: %v", err)
			}
			if got := keys - e.Stats().Keys; got < 49 {
				t.Errorf("drop table freed %d keys, want at least its 49 rows", got)
			}
		})
	}
}
