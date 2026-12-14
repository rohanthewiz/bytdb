package bytdb

// Benchmarks for the paths neon-relia-perf NP-41 changed that no
// earlier benchmark measured: the DDL backfills and validation scans
// over an existing table, Engine.NextVal under concurrent writes, an
// update of a table with no secondary index, timestamp text input, and
// the memory guard's check under parallel load. (FormatJSONB's deep
// document is BenchmarkAppendJSONB/deep.)

import (
	"fmt"
	"path/filepath"
	"testing"
)

// ddlBenchRows is the table size the DDL benchmarks rewrite or scan.
const ddlBenchRows = 10_000

// fillDDLBench creates table name with ddlBenchRows rows: an int key, a
// small int k (0..6), text, a float, and a text column late that every
// row holds, so SET NOT NULL over it succeeds.
func fillDDLBench(b *testing.B, e *Engine, name string) {
	b.Helper()
	if _, err := e.CreateTable(name, []Column{{Name: "id", Type: TInt}, {Name: "k", Type: TInt},
		{Name: "s", Type: TString}, {Name: "f", Type: TFloat}, {Name: "late", Type: TString}}, "id"); err != nil {
		b.Fatal(err)
	}
	if err := e.WriteTxn(func(tx *Txn) error {
		for i := range ddlBenchRows {
			if err := tx.Insert(name, int64(i), int64(i%7), fmt.Sprint("row-", i), float64(i)/3, "late"); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		b.Fatal(err)
	}
}

// benchDDL times op once per iteration against a freshly filled table;
// building and dropping the table are outside the timer (and outside
// the allocation counts, which pause with it).
func benchDDL(b *testing.B, prep func(e *Engine), op func(e *Engine, table string) error) {
	e, err := Open(filepath.Join(b.TempDir(), "ddl.db"), WithSyncNever())
	if err != nil {
		b.Fatal(err)
	}
	defer e.Close()
	if prep != nil {
		prep(e)
	}
	b.ReportAllocs()
	b.ResetTimer()
	for i := range b.N {
		b.StopTimer()
		name := fmt.Sprint("t", i)
		fillDDLBench(b, e, name)
		b.StartTimer()
		if err := op(e, name); err != nil {
			b.Fatal(err)
		}
		b.StopTimer()
		if err := e.DropTable(name); err != nil {
			b.Fatal(err)
		}
		b.StartTimer()
	}
}

// BenchmarkDLAddColumnDefault10k: ALTER TABLE ADD COLUMN ... DEFAULT
// over 10k rows, which appends the default's pair to every row.
func BenchmarkDLAddColumnDefault10k(b *testing.B) {
	benchDDL(b, nil, func(e *Engine, t string) error {
		return e.AddColumn(t, Column{Name: "c", Type: TInt, Default: "300"})
	})
}

// BenchmarkDLAddIdentity10k: ADD COLUMN ... GENERATED AS IDENTITY over
// 10k rows, which numbers every row.
func BenchmarkDLAddIdentity10k(b *testing.B) {
	benchDDL(b, nil, func(e *Engine, t string) error {
		return e.AddColumn(t, Column{Name: "c", Type: TInt, Identity: true})
	})
}

// BenchmarkDLSetNotNull10k: ALTER COLUMN SET NOT NULL's validation scan
// over 10k rows.
func BenchmarkDLSetNotNull10k(b *testing.B) {
	benchDDL(b, nil, func(e *Engine, t string) error { return e.SetColumnNotNull(t, "late") })
}

// BenchmarkDLCreateIndex10k: CREATE INDEX on one int column over 10k
// rows of five columns.
func BenchmarkDLCreateIndex10k(b *testing.B) {
	benchDDL(b, nil, func(e *Engine, t string) error {
		_, err := e.CreateIndex(t, t+"_k", false, "k")
		return err
	})
}

// BenchmarkDLAddForeignKey10k: ADD FOREIGN KEY with validation, a 10k-
// row child (k) against a 10k-row parent's key.
func BenchmarkDLAddForeignKey10k(b *testing.B) {
	benchDDL(b, func(e *Engine) { fillDDLBench(b, e, "parent") }, func(e *Engine, t string) error {
		return e.AddForeignKey(t, FKDesc{Name: t + "_k_fk", Cols: []int{1}, RefTable: "parent"}, true)
	})
}

// BenchmarkDLNextValOCC: Engine.NextVal under concurrent writes, drawn
// from the allocator's reserved range (CACHE 1000), so the cost is the
// draw and whatever wraps it.
func BenchmarkDLNextValOCC(b *testing.B) {
	e, err := Open(filepath.Join(b.TempDir(), "s.db"), WithConcurrentWrites(), WithSyncNever())
	if err != nil {
		b.Fatal(err)
	}
	defer e.Close()
	if err := e.CreateSequence(&SeqDesc{Name: "s", Start: 1, Increment: 1, Min: 1, Max: 1 << 62, Cache: 1000}); err != nil {
		b.Fatal(err)
	}
	b.ReportAllocs()
	for b.Loop() {
		if _, err := e.NextVal("s"); err != nil {
			b.Fatal(err)
		}
	}
}

// BenchmarkDLUpdateNoIndex: an update of one column of a table with no
// secondary index, where updateRow no longer copies the decoded row.
func BenchmarkDLUpdateNoIndex(b *testing.B) {
	e, err := Open(filepath.Join(b.TempDir(), "u.db"), WithSyncNever())
	if err != nil {
		b.Fatal(err)
	}
	defer e.Close()
	if _, err := e.CreateTable("t", []Column{{Name: "id", Type: TInt}, {Name: "a", Type: TInt},
		{Name: "s", Type: TString}, {Name: "v", Type: TInt}}, "id"); err != nil {
		b.Fatal(err)
	}
	for i := range 1000 {
		if err := e.Insert("t", i, i, "name", 0); err != nil {
			b.Fatal(err)
		}
	}
	b.ReportAllocs()
	b.ResetTimer()
	for i := range b.N {
		if err := e.WriteTxn(func(tx *Txn) error {
			_, err := tx.Update("t", []any{i % 1000}, map[string]any{"v": i})
			return err
		}); err != nil {
			b.Fatal(err)
		}
	}
}

// BenchmarkDLParseTimestamp: timestamp text input in the forms clients
// send: space- and T-separated, with and without a zone, and a bare
// date.
func BenchmarkDLParseTimestamp(b *testing.B) {
	for _, c := range []struct{ name, in string }{
		{"space", "2024-01-02 03:04:05.123456"},
		{"T", "2024-01-02T03:04:05"},
		{"zoneZ", "2024-01-02T03:04:05.123Z"},
		{"offset", "2024-01-02 03:04:05+05:30"},
		{"date", "2024-01-02"},
	} {
		b.Run(c.name, func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				if _, err := ParseTimestamp(c.in); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

// BenchmarkDLCheckMemoryParallel: the memory guard's per-row check from
// every core at once, as parallel inserts make it; each expiry of the
// cached reading (every 2 ms) used to send every checker to read the
// runtime's metrics.
func BenchmarkDLCheckMemoryParallel(b *testing.B) {
	e, err := Open(filepath.Join(b.TempDir(), "m.db"), WithSyncNever())
	if err != nil {
		b.Fatal(err)
	}
	defer e.Close()
	e.SetMemoryCeiling(1 << 50) // active, never over
	b.ReportAllocs()
	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			if err := e.CheckMemory(); err != nil {
				b.Error(err)
				return
			}
		}
	})
}
