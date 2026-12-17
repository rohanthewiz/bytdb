package bytdb

// N-146: Txn.GetWith decodes only the masked columns of a point get,
// and with ReuseVals into the caller's scratch slice.

import (
	"path/filepath"
	"reflect"
	"testing"
)

func TestTxnGetWith(t *testing.T) {
	e, err := Open(filepath.Join(t.TempDir(), "g.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer e.Close()
	if _, err := e.CreateTable("t", []Column{
		{Name: "id", Type: TInt}, {Name: "a", Type: TString}, {Name: "b", Type: TInt},
	}, "id"); err != nil {
		t.Fatal(err)
	}
	if err := e.Insert("t", int64(7), "seven", int64(70)); err != nil {
		t.Fatal(err)
	}
	err = e.ReadTxn(func(tx *Txn) error {
		// Zero options: the same row as Get.
		full, ok, err := tx.GetWith("t", GetOptions{}, int64(7))
		if err != nil || !ok || !reflect.DeepEqual(full.Vals, []any{int64(7), "seven", int64(70)}) {
			t.Fatalf("zero options: %v %v %v", full.Vals, ok, err)
		}
		// Cols masks the non-key columns; the key is still decoded.
		row, _, _ := tx.GetWith("t", GetOptions{Cols: []bool{false, false, true}}, int64(7))
		if !reflect.DeepEqual(row.Vals, []any{int64(7), nil, int64(70)}) {
			t.Errorf("Cols: %v", row.Vals)
		}
		// MaskKey applies the mask to the key too.
		row, _, _ = tx.GetWith("t", GetOptions{Cols: []bool{false, true, false}, MaskKey: true}, int64(7))
		if !reflect.DeepEqual(row.Vals, []any{nil, "seven", nil}) {
			t.Errorf("MaskKey: %v", row.Vals)
		}
		// A mask of the wrong length is ignored.
		row, _, _ = tx.GetWith("t", GetOptions{Cols: []bool{true}, MaskKey: true}, int64(7))
		if !reflect.DeepEqual(row.Vals, full.Vals) {
			t.Errorf("stale mask: %v", row.Vals)
		}
		// ReuseVals decodes into the scratch slice, and reuses it.
		var scratch []any
		r1, _, _ := tx.GetWith("t", GetOptions{ReuseVals: true, Scratch: &scratch}, int64(7))
		if len(scratch) != 3 || &r1.Vals[0] != &scratch[0] {
			t.Fatalf("ReuseVals did not decode into the scratch slice")
		}
		r2, _, _ := tx.GetWith("t", GetOptions{ReuseVals: true, Scratch: &scratch,
			Cols: []bool{false, true, false}, MaskKey: true}, int64(7))
		if &r2.Vals[0] != &r1.Vals[0] || !reflect.DeepEqual(r2.Vals, []any{nil, "seven", nil}) {
			t.Errorf("reused get: %v (slot cleared of the previous row's values?)", r2.Vals)
		}
		// A miss leaves the scratch alone.
		scratch[1] = "kept"
		if _, ok, err := tx.GetWith("t", GetOptions{ReuseVals: true, Scratch: &scratch}, int64(8)); ok || err != nil {
			t.Errorf("miss: %v %v", ok, err)
		}
		if scratch[1] != "kept" {
			t.Errorf("a miss wrote the scratch slice")
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}
