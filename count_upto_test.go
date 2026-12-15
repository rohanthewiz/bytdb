package bytdb

// CountUpTo (NP-44): a capped row count in the transaction's view that
// records no read. The SQL layer uses it to choose a hash join's build
// side, a decision that must never make a serializable transaction
// conflict.

import (
	"errors"
	"path/filepath"
	"testing"

	"github.com/rohanthewiz/btypedb"
)

func TestCountUpTo(t *testing.T) {
	e := openOCCEngine(t, filepath.Join(t.TempDir(), "countupto.db"))
	defer e.Close()
	serialTable(t, e, "c")
	serialTable(t, e, "other")
	mustInsert(t, e, "c", []any{1, 1}, []any{2, 2}, []any{3, 3}, []any{4, 4}, []any{5, 5})
	mustInsert(t, e, "other", []any{1, 1})

	// The cap: min(rows, limit); nothing for a limit of zero or less.
	err := e.ReadTxn(func(tx *Txn) error {
		for _, c := range []struct{ limit, want int }{{3, 3}, {5, 5}, {6, 5}, {1000, 5}, {1, 1}, {0, 0}, {-2, 0}} {
			if n, err := tx.CountUpTo("c", c.limit); err != nil || n != c.want {
				t.Errorf("CountUpTo(c, %d) = %d %v, want %d", c.limit, n, err, c.want)
			}
		}
		// Another table's keys never count: "other" follows "c" in key
		// order, and the walk stops at c's end.
		if n, _ := tx.CountUpTo("other", 10); n != 1 {
			t.Errorf("CountUpTo(other) = %d", n)
		}
		if _, err := tx.CountUpTo("ghost", 1); !errors.Is(err, ErrNoSuchTable) {
			t.Errorf("CountUpTo(ghost): %v", err)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}

	// The transaction's own writes count, as Count's do.
	err = e.WriteTxn(func(tx *Txn) error {
		if err := tx.Insert("c", 6, 6); err != nil {
			return err
		}
		if _, err := tx.Delete("c", 1); err != nil {
			return err
		}
		if n, _ := tx.CountUpTo("c", 100); n != 5 {
			t.Errorf("own writes: CountUpTo = %d, want 5", n)
		}
		return errors.New("roll back")
	})
	if err == nil {
		t.Fatal("rollback expected")
	}

	// No read recorded. A serializable transaction counts c, writes
	// elsewhere, and a concurrent insert into c commits first. With
	// Count, which claims c's range as a scan does, that is a conflict;
	// with CountUpTo it is none.
	for _, capped := range []bool{false, true} {
		tx, err := e.BeginSerializable()
		if err != nil {
			t.Fatal(err)
		}
		if capped {
			_, err = tx.CountUpTo("c", 100)
		} else {
			_, err = tx.Count("c")
		}
		if err != nil {
			t.Fatal(err)
		}
		if _, err := tx.Update("other", []any{1}, map[string]any{"val": 9}); err != nil {
			t.Fatal(err)
		}
		id := 100
		if capped {
			id = 101
		}
		mustInsert(t, e, "c", []any{id, 0})
		err = tx.Commit()
		switch {
		case capped && err != nil:
			t.Errorf("CountUpTo recorded a read: commit %v", err)
		case !capped && !errors.Is(err, btypedb.ErrTxConflict):
			t.Errorf("Count's read did not conflict (the setup proves nothing): commit %v", err)
		}
	}
}
