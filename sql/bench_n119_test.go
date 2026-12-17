package sql

// bench_n119_test.go: the prepared point select from 8 goroutines
// (N-119). Every statement resolves its table through
// Engine.TableShared, whose per-catalog-version memo takes an RWMutex
// read lock per call; under parallel load that lock's cache line is
// shared by every core. This benchmark is the measurement N-119 asked
// for before changing the memo.

import (
	"sync/atomic"
	"testing"
)

func BenchmarkDLPointSelectPreparedParallel(b *testing.B) {
	d := sharedBenchDB(b)
	st, err := d.Prepare(`SELECT amount FROM orders WHERE id = $1`)
	if err != nil {
		b.Fatal(err)
	}
	b.ReportAllocs()
	b.ResetTimer()
	var seq atomic.Int64
	b.RunParallel(func(pb *testing.PB) {
		i := seq.Add(1_000_003)
		for pb.Next() {
			i++
			if _, err := st.Exec(i % 100_000); err != nil {
				b.Fatal(err)
			}
		}
	})
}
