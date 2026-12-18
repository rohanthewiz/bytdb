package sql

// N-153 benchmarks: aggregates over a secondary-index range, which now
// read the range in any order (bytdb.Txn.ScanAnyOrder): a long
// range's rows come in primary-key batches, one walk of the primary
// tree each, instead of one lookup from the root per index entry.
//
//	AnyOrderSumDense      sum(v) where a = 0: 90% of 100k rows, pks in order
//	AnyOrderCountDense    count(*) over the same range
//	AnyOrderSumScattered  sum(v) where k < 50000: 50%, pks scattered
//	AnyOrderGroupScatter  the same range, grouped by a
//	AnyOrderSumSelective  sum(v) where k < 1000: 1%, pks scattered
//	AnyOrderSumFull       sum(v) where a + 0 = 0: the dense range by full scan

import (
	"fmt"
	"math/rand/v2"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/rohanthewiz/bytdb"
)

var (
	n153Once sync.Once
	n153BDB  *DB
	n153Err  error
)

// n153BenchDB builds ao: 100,000 rows of id int pk, a int (0 on 90% of
// rows, at random), k int (a random permutation of the ids), v int;
// indexes on a and on k.
func n153BenchDB(b *testing.B) *DB {
	n153Once.Do(func() {
		dir, err := os.MkdirTemp("", "bytdb-n153bench-")
		if err != nil {
			n153Err = err
			return
		}
		e, err := bytdb.Open(filepath.Join(dir, "n153.db"), bytdb.WithSyncNever())
		if err != nil {
			n153Err = err
			return
		}
		d := New(e)
		for _, q := range []string{
			`CREATE TABLE ao (id int primary key, a int, k int, v int)`,
			`CREATE INDEX ao_a ON ao (a)`,
			`CREATE INDEX ao_k ON ao (k)`,
		} {
			if _, err := d.Exec(q); err != nil {
				n153Err = err
				return
			}
		}
		r := rand.New(rand.NewPCG(153, 153))
		perm := r.Perm(100_000)
		if n153Err = benchLoad(d, "ao", 100_000, func(i int) string {
			a := 0
			if r.IntN(10) == 0 {
				a = 1 + r.IntN(3)
			}
			return fmt.Sprintf("(%d, %d, %d, %d)", i, a, perm[i], i*7)
		}); n153Err != nil {
			return
		}
		n153BDB = d
	})
	if n153Err != nil {
		b.Fatal(n153Err)
	}
	return n153BDB
}

func n153Query(b *testing.B, q string) {
	d := n153BenchDB(b)
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		if _, err := d.Exec(q); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkDLAnyOrderSumDense(b *testing.B) {
	n153Query(b, `SELECT sum(v) FROM ao WHERE a = 0`)
}

func BenchmarkDLAnyOrderCountDense(b *testing.B) {
	n153Query(b, `SELECT count(*) FROM ao WHERE a = 0`)
}

func BenchmarkDLAnyOrderSumScattered(b *testing.B) {
	n153Query(b, `SELECT sum(v) FROM ao WHERE k < 50000`)
}

func BenchmarkDLAnyOrderGroupScatter(b *testing.B) {
	n153Query(b, `SELECT a, count(*), max(v) FROM ao WHERE k < 50000 GROUP BY a`)
}

func BenchmarkDLAnyOrderSumSelective(b *testing.B) {
	n153Query(b, `SELECT sum(v) FROM ao WHERE k < 1000`)
}

func BenchmarkDLAnyOrderSumFull(b *testing.B) {
	n153Query(b, `SELECT sum(v) FROM ao WHERE a + 0 = 0`)
}
