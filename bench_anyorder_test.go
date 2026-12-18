package bytdb

import (
	"math/rand/v2"
	"path/filepath"
	"testing"
)

// anyOrderBenchRows is the table size behind BenchmarkN153AnyOrder: big
// enough that the primary tree is several levels deep and a lookup
// that misses the cache costs what it does in a real table.
const anyOrderBenchRows = 100_000

// anyOrderDensities are the shares of the table the benchmark's ranges
// hold, in percent.
var anyOrderDensities = []int{99, 50, 10, 1}

// openAnyOrderBench opens a sync-never engine holding anyOrderBenchRows
// rows of t(id int pk, a99 a50 a10 a1 int, k int, v int):
//
//	aNN  0 on NN% of the rows, picked at random, 1 elsewhere; indexed
//	     alone (by_aNN). An equality aNN = 0 holds NN% of the rows,
//	     and its entries arrive in pk order.
//	k    a random permutation of the ids; indexed (by_k). A range
//	     k < NN% of the rows holds NN% of them, its pks scattered.
func openAnyOrderBench(b *testing.B) *Engine {
	b.Helper()
	e, err := Open(filepath.Join(b.TempDir(), "anyorder.db"), WithSyncNever())
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(func() { e.Close() })
	cols := []Column{{Name: "id", Type: TInt}}
	for _, d := range anyOrderDensities {
		cols = append(cols, Column{Name: "a" + itoa(d), Type: TInt})
	}
	cols = append(cols, Column{Name: "k", Type: TInt}, Column{Name: "v", Type: TInt})
	if _, err := e.CreateTable("t", cols, "id"); err != nil {
		b.Fatal(err)
	}
	r := rand.New(rand.NewPCG(1, 2))
	perm := r.Perm(anyOrderBenchRows)
	if err := e.WriteTxn(func(tx *Txn) error {
		for i := range anyOrderBenchRows {
			vals := []any{i}
			for _, d := range anyOrderDensities {
				a := 1
				if r.IntN(100) < d {
					a = 0
				}
				vals = append(vals, a)
			}
			vals = append(vals, perm[i], i*7)
			if err := tx.Insert("t", vals...); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		b.Fatal(err)
	}
	for _, d := range anyOrderDensities {
		if _, err := e.CreateIndex("t", "by_a"+itoa(d), false, "a"+itoa(d)); err != nil {
			b.Fatal(err)
		}
	}
	if _, err := e.CreateIndex("t", "by_k", false, "k"); err != nil {
		b.Fatal(err)
	}
	return e
}

func itoa(n int) string {
	if n < 10 {
		return string(rune('0' + n))
	}
	return itoa(n/10) + string(rune('0'+n%10))
}

// BenchmarkN153AnyOrder reads one column (v) of every row in an index
// range, as an aggregate's scan does (Cols, MaskKey, ReuseVals), three
// ways: ordered (a lookup per entry, the scan before N-153), anyorder
// (Txn.ScanAnyOrder: pk batches, one primary walk each), and full
// (every row of the table, filtered by the indexed column: what the
// planner would pick if it knew the range's size). Shapes: eq_dNN, an
// equality holding NN% of the rows, pks in order; rng_dNN, a range
// holding NN%, pks scattered.
func BenchmarkN153AnyOrder(b *testing.B) {
	e := openAnyOrderBench(b)
	desc := e.Table("t")
	ncol := len(desc.Columns)
	vOrd, kOrd := ncol-1, ncol-2
	type shape struct {
		name     string
		index    string
		col      int
		from, to []any
		toIncl   bool
		in       func(int64) bool
	}
	var shapes []shape
	for i, d := range anyOrderDensities {
		shapes = append(shapes, shape{"eq_d" + itoa(d), "by_a" + itoa(d), 1 + i, []any{0}, []any{0}, true,
			func(x int64) bool { return x == 0 }})
	}
	for _, d := range anyOrderDensities {
		lim := int64(anyOrderBenchRows * d / 100)
		shapes = append(shapes, shape{"rng_d" + itoa(d), "by_k", kOrd, []any{0}, []any{lim}, false,
			func(x int64) bool { return x < lim }})
	}
	count := func(b *testing.B, o ScanOptions, anyOrder bool, filter int, in func(int64) bool) int {
		n := 0
		err := e.ReadTxn(func(tx *Txn) error {
			seq := tx.ScanWith("t", o)
			if anyOrder {
				seq = tx.ScanAnyOrder("t", o)
			}
			for row, err := range seq {
				if err != nil {
					return err
				}
				if filter < 0 || in(row.Vals[filter].(int64)) {
					n++
				}
			}
			return nil
		})
		if err != nil {
			b.Fatal(err)
		}
		return n
	}
	for _, s := range shapes {
		vOnly := make([]bool, ncol)
		vOnly[vOrd] = true
		withCol := make([]bool, ncol)
		withCol[vOrd], withCol[s.col] = true, true
		idx := ScanOptions{Index: s.index, From: s.from, To: s.to, ToIncl: s.toIncl, Cols: vOnly, MaskKey: true, ReuseVals: true}
		want := count(b, idx, false, -1, nil)
		for _, m := range []string{"ordered", "anyorder", "full"} {
			o, filter := idx, -1
			if m == "full" {
				o, filter = ScanOptions{Cols: withCol, MaskKey: true, ReuseVals: true}, s.col
			}
			b.Run(s.name+"/"+m, func(b *testing.B) {
				b.ReportAllocs()
				for range b.N {
					if n := count(b, o, m == "anyorder", filter, s.in); n != want {
						b.Fatalf("%d rows, want %d", n, want)
					}
				}
			})
		}
	}
}
