package bytdb

import (
	"fmt"
	"path/filepath"
	"testing"
)

// indexBenchRows is the table size behind BenchmarkDLIndexScan: big
// enough that one scan's per-entry cost dwarfs opening the read
// transaction, small enough that setup stays well under a second.
const indexBenchRows = 10_000

// openIndexBench opens a sync-never engine holding n rows with one
// secondary index per entry shape that rowFromIndexEntry resolves:
//
//	by_k   non-unique int        key = prefix | k  | id   value = {}
//	by_kd  non-unique int DESC   key = prefix | ^k | id   value = {}
//	by_u   unique int            key = prefix | u         value = id
//	by_s   non-unique text       key = prefix | s  | id   value = {}
//
// (^k is k's descending encoding: every byte inverted.) k repeats 100
// times per value, so the non-unique entries really do lean on the
// primary-key suffix to stay distinct.
func openIndexBench(b *testing.B, n int) *Engine {
	b.Helper()
	e, err := Open(filepath.Join(b.TempDir(), "ix.db"), WithSyncNever())
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(func() { e.Close() })
	cols := []Column{
		{Name: "id", Type: TInt},
		{Name: "k", Type: TInt},
		{Name: "u", Type: TInt},
		{Name: "s", Type: TString},
		{Name: "v", Type: TInt},
	}
	if _, err := e.CreateTable("t", cols, "id"); err != nil {
		b.Fatal(err)
	}
	if err := e.WriteTxn(func(tx *Txn) error {
		for i := range n {
			if err := tx.Insert("t", i, i%(n/100), n-i, fmt.Sprintf("user-%06d", i), i*7); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		b.Fatal(err)
	}
	if _, err := e.CreateIndex("t", "by_k", false, "k"); err != nil {
		b.Fatal(err)
	}
	if _, err := e.CreateIndexCols("t", "by_kd", false, []IndexCol{{Name: "k", Desc: true}}); err != nil {
		b.Fatal(err)
	}
	if _, err := e.CreateIndex("t", "by_u", true, "u"); err != nil {
		b.Fatal(err)
	}
	if _, err := e.CreateIndex("t", "by_s", false, "s"); err != nil {
		b.Fatal(err)
	}
	return e
}

// BenchmarkDLIndexScan is a full scan of each secondary index, reading
// one non-key column (v) the way a SQL scan with a narrow select list
// does. Per entry the scan resolves the entry to its row key, fetches
// the row and decodes the primary key plus v, so the entry -> row key
// step (NP-37) is a visible share of the time and nearly all of the
// allocations that are not the row's own.
func BenchmarkDLIndexScan(b *testing.B) {
	e := openIndexBench(b, indexBenchRows)
	need := []bool{false, false, false, false, true} // v only
	for _, index := range []string{"by_k", "by_kd", "by_u", "by_s"} {
		b.Run(index, func(b *testing.B) {
			b.ReportAllocs()
			b.ResetTimer()
			for range b.N {
				n := 0
				err := e.ReadTxn(func(tx *Txn) error {
					for _, err := range tx.ScanWith("t", ScanOptions{Index: index, Cols: need}) {
						if err != nil {
							return err
						}
						n++
					}
					return nil
				})
				if err != nil {
					b.Fatal(err)
				}
				if n != indexBenchRows {
					b.Fatalf("scanned %d rows, want %d", n, indexBenchRows)
				}
			}
		})
	}
}
