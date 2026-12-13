package bytdb

// Regression tests for the engine-level parts of neon-relia-perf Phase
// 3: NP-26 (identity bumps, read-only and closed transactions, OCC
// restart-then-draw in one transaction).

import (
	"errors"
	"path/filepath"
	"testing"

	"github.com/rohanthewiz/btypedb"
)

// np26Engines opens one engine per write mode.
func np26Engines(t *testing.T) map[string]*Engine {
	out := map[string]*Engine{}
	for name, opts := range map[string][]btypedb.Option{
		"serial": {WithSyncNever()},
		"occ":    {WithSyncNever(), WithConcurrentWrites()},
	} {
		e, err := Open(filepath.Join(t.TempDir(), name+".db"), opts...)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { e.Close() })
		out[name] = e
	}
	return out
}

// TestNP26FailedInsertKeepsIdentityCounter: an explicit identity value
// bumped the counter before the row was checked, so one failed insert
// (out of the column's width, or a duplicate key) moved every later
// draw.
func TestNP26FailedInsertKeepsIdentityCounter(t *testing.T) {
	for mode, e := range np26Engines(t) {
		if _, err := e.CreateTable("s", []Column{
			{Name: "id", Type: TInt, Identity: true, IntBytes: 2},
			{Name: "u", Type: TString},
		}, "id"); err != nil {
			t.Fatal(err)
		}
		if _, err := e.CreateIndex("s", "s_u", true, "u"); err != nil {
			t.Fatal(err)
		}
		if err := e.Insert("s", int64(100000), "x"); err == nil {
			t.Fatalf("%s: smallint identity took 100000", mode)
		}
		if err := e.Insert("s", nil, "dup"); err != nil {
			t.Fatal(err)
		}
		if err := e.Insert("s", int64(500), "dup"); err == nil {
			t.Fatalf("%s: duplicate unique value inserted", mode)
		}
		if err := e.Insert("s", nil, "y"); err != nil {
			t.Fatalf("%s: draw after failed inserts: %v", mode, err)
		}
		row, ok, err := e.Get("s", int64(2))
		if err != nil || !ok || row.Vals[1] != "y" {
			t.Fatalf("%s: second draw = %v %v %v; want id 2", mode, row, ok, err)
		}
		// A successful explicit value still moves the counter past it.
		if err := e.Insert("s", int64(10), "z"); err != nil {
			t.Fatal(err)
		}
		if err := e.Insert("s", nil, "w"); err != nil {
			t.Fatal(err)
		}
		if _, ok, _ := e.Get("s", int64(11)); !ok {
			t.Fatalf("%s: draw after explicit 10 is not 11", mode)
		}
	}
}

// TestNP26ReadOnlyAndClosedTxn: read-only Update/Delete of a missing
// row reported (false, nil); sequence methods ignored a finished Txn.
func TestNP26ReadOnlyAndClosedTxn(t *testing.T) {
	for mode, e := range np26Engines(t) {
		if _, err := e.CreateTable("r", []Column{{Name: "id", Type: TInt, Identity: true}, {Name: "v", Type: TInt}}, "id"); err != nil {
			t.Fatal(err)
		}
		if err := e.CreateSequence(&SeqDesc{Name: "q", Increment: 1, Min: 1, Max: 1 << 62, Start: 1, Cache: 1}); err != nil {
			t.Fatal(err)
		}
		tx, err := e.Begin(false)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := tx.Update("r", []any{int64(1)}, map[string]any{"id": int64(50)}); !errors.Is(err, btypedb.ErrTxNotWritable) {
			t.Fatalf("%s: read-only Update of a missing row: %v", mode, err)
		}
		if _, err := tx.Delete("r", int64(1)); !errors.Is(err, btypedb.ErrTxNotWritable) {
			t.Fatalf("%s: read-only Delete of a missing row: %v", mode, err)
		}
		tx.Rollback()

		tx, err = e.Begin(true)
		if err != nil {
			t.Fatal(err)
		}
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
		if _, err := tx.NextVal("q"); !errors.Is(err, ErrTxClosed) {
			t.Fatalf("%s: NextVal on a closed Txn: %v", mode, err)
		}
		if err := tx.SetVal("q", 5, true); !errors.Is(err, ErrTxClosed) {
			t.Fatalf("%s: SetVal on a closed Txn: %v", mode, err)
		}
		if _, err := tx.NextSeq("c"); !errors.Is(err, ErrTxClosed) {
			t.Fatalf("%s: NextSeq on a closed Txn: %v", mode, err)
		}
		if err := tx.SetSeq("c", 3); !errors.Is(err, ErrTxClosed) {
			t.Fatalf("%s: SetSeq on a closed Txn: %v", mode, err)
		}
		if _, _, err := tx.PeekSeq("c"); !errors.Is(err, ErrTxClosed) {
			t.Fatalf("%s: PeekSeq on a closed Txn: %v", mode, err)
		}
		if _, err := tx.DeleteSeq("c"); !errors.Is(err, ErrTxClosed) {
			t.Fatalf("%s: DeleteSeq on a closed Txn: %v", mode, err)
		}
		if tx.Sequence("q") != nil {
			t.Fatalf("%s: Sequence on a closed Txn returned a descriptor", mode)
		}
		// The sequence did not move.
		if v, err := e.NextVal("q"); err != nil || v != 1 {
			t.Fatalf("%s: nextval = %d, %v; want 1", mode, v, err)
		}
	}
}

// TestNP26RestartThenInsertSameTxn: under concurrent writes, a draw
// after a same-transaction restart came from the engine allocator's
// stale position, and the restarted counter later re-issued it.
func TestNP26RestartThenInsertSameTxn(t *testing.T) {
	for mode, e := range np26Engines(t) {
		if _, err := e.CreateTable("q", []Column{{Name: "id", Type: TInt, Identity: true}, {Name: "v", Type: TInt}}, "id"); err != nil {
			t.Fatal(err)
		}
		for range 5 {
			if err := e.Insert("q", nil, int64(0)); err != nil {
				t.Fatal(err)
			}
		}
		check := func(restart func(*Txn) error, wantFirst int64) {
			t.Helper()
			tx, err := e.Begin(true)
			if err != nil {
				t.Fatal(err)
			}
			if err := restart(tx); err != nil {
				t.Fatal(err)
			}
			stored, err := tx.InsertReturning("q", nil, int64(1))
			if err != nil {
				t.Fatal(err)
			}
			if stored.Vals[0] != wantFirst {
				t.Fatalf("%s: first draw after restart = %v; want %d", mode, stored.Vals[0], wantFirst)
			}
			if err := tx.Commit(); err != nil {
				t.Fatal(err)
			}
			// The committed counter continues after the in-txn draw.
			for i := int64(1); i <= 3; i++ {
				if err := e.Insert("q", nil, int64(2)); err != nil {
					t.Fatalf("%s: draw %d after commit: %v", mode, i, err)
				}
			}
			if _, ok, _ := e.Get("q", wantFirst+3); !ok {
				t.Fatalf("%s: post-commit draws did not follow %d", mode, wantFirst)
			}
		}
		check(func(tx *Txn) error { return tx.Truncate("q", true) }, 1)
		check(func(tx *Txn) error { return tx.RestartIdentity("q", "id", 100) }, 100)
	}
}
