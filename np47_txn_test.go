package bytdb

import (
	"path/filepath"
	"testing"
)

// TestNP47TxnDescriptorSlot: the transaction's descriptor memo keeps its
// first resolution in a single slot and the rest in the map (NP-47).
// Every name answers as it did when everything went in the map: the
// same descriptor each time, whichever store holds it, and a missing
// table stays missing, in the slot or out of it.
func TestNP47TxnDescriptorSlot(t *testing.T) {
	e := openEngine(t, filepath.Join(t.TempDir(), "slot.db"))
	defer e.Close()
	for _, name := range []string{"a", "b", "c"} {
		if _, err := e.CreateTable(name, []Column{{Name: "id", Type: TInt}}, "id"); err != nil {
			t.Fatal(err)
		}
	}
	for _, order := range [][]string{
		{"a", "b", "a", "c", "b", "a"},
		{"nosuch", "a", "nosuch", "a"}, // a miss in the slot
		{"a", "nosuch", "a", "nosuch"}, // a miss in the map
		{"c"},
	} {
		err := e.ReadTxn(func(tx *Txn) error {
			first := map[string]*TableDesc{}
			for _, name := range order {
				d := tx.TableShared(name)
				if name == "nosuch" {
					if d != nil {
						t.Errorf("%v: %s resolved", order, name)
					}
					continue
				}
				if d == nil || d.Name != name {
					t.Fatalf("%v: %s resolved to %v", order, name, d)
				}
				if prev, ok := first[name]; ok && prev != d {
					t.Errorf("%v: %s resolved to two descriptors", order, name)
				}
				first[name] = d
			}
			if !tx.oneSet || tx.oneName != order[0] {
				t.Errorf("%v: slot holds %q (set %v)", order, tx.oneName, tx.oneSet)
			}
			distinct := map[string]bool{}
			for _, n := range order {
				distinct[n] = true
			}
			if len(tx.descs) != len(distinct)-1 {
				t.Errorf("%v: map holds %d names, want %d", order, len(tx.descs), len(distinct)-1)
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
}
