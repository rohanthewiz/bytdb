package bytdb

// n122_test.go: a table whose column IDs passed the direct-index cap
// (4096, after thousands of ADD/DROP COLUMN cycles) resolves each
// stored value's ID through a map, not by scanning its columns (N-122).

import (
	"fmt"
	"testing"
)

// highIDDesc is a table of n int columns whose IDs start at base, the
// first one the primary key.
func highIDDesc(n int, base uint32) *TableDesc {
	d := &TableDesc{Name: "t", PKCols: []int{0}}
	for i := range n {
		d.Columns = append(d.Columns, Column{Name: fmt.Sprint("c", i), Type: TInt, ID: base + uint32(i)})
	}
	d.buildOrdByID()
	return d
}

func TestN122SparseColumnIDs(t *testing.T) {
	wide := highIDDesc(40, 5000)
	if wide.ordByID != nil || wide.ordBySparseID == nil {
		t.Fatalf("wide table past the cap: ordByID %v, sparse %v", wide.ordByID != nil, wide.ordBySparseID != nil)
	}
	narrow := highIDDesc(5, 5000)
	if narrow.ordByID != nil || narrow.ordBySparseID != nil {
		t.Fatal("a narrow table past the cap should keep the scan")
	}
	below := highIDDesc(40, 100)
	if below.ordByID == nil || below.ordBySparseID != nil {
		t.Fatal("a table under the cap should index IDs directly")
	}
	for _, d := range []*TableDesc{wide, narrow, below} {
		base := d.Columns[0].ID
		for i := range d.Columns {
			if got := d.colOrdinalByID(base + uint32(i)); got != i {
				t.Fatalf("colOrdinalByID(%d) = %d, want %d", base+uint32(i), got, i)
			}
		}
		// A dropped column's ID (or one never used) is not found.
		for _, id := range []uint32{base - 1, base + uint32(len(d.Columns)), 1} {
			if got := d.colOrdinalByID(id); got != -1 {
				t.Fatalf("colOrdinalByID(%d) = %d, want -1", id, got)
			}
		}
	}
	// clone drops it with the other lookups: the clone is mutated.
	if c := wide.clone(); c.ordBySparseID != nil {
		t.Fatal("clone kept the sparse ID map")
	}
	// And a row decodes the same through it.
	row := make([]any, 40)
	for i := range row {
		row[i] = int64(i * 3)
	}
	val, err := encodeRowValue(wide, row)
	if err != nil {
		t.Fatal(err)
	}
	key, err := rowKey(wide, []any{int64(0)})
	if err != nil {
		t.Fatal(err)
	}
	r, err := decodeRow(wide, key, val)
	if err != nil {
		t.Fatal(err)
	}
	for i := 1; i < 40; i++ {
		if r.Vals[i] != int64(i*3) {
			t.Fatalf("column %d decoded %v", i, r.Vals[i])
		}
	}
}

// BenchmarkN122DecodeHighIDs decodes a row of a 40- and a 200-column
// table whose IDs passed the cap, through the sparse map and through the
// scan it replaced, with the direct table (IDs under the cap) for
// reference.
func BenchmarkN122DecodeHighIDs(b *testing.B) {
	for _, n := range []int{40, 200} {
		for _, mode := range []string{"direct", "map", "scan"} {
			b.Run(fmt.Sprint(n, "cols/", mode), func(b *testing.B) {
				benchDecodeHighIDs(b, n, mode)
			})
		}
	}
}

func benchDecodeHighIDs(b *testing.B, n int, mode string) {
	{
		{
			base := uint32(5000)
			if mode == "direct" {
				base = 100
			}
			d := highIDDesc(n, base)
			if mode == "scan" {
				d.ordBySparseID = nil
			}
			row := make([]any, n)
			for i := range row {
				row[i] = int64(i)
			}
			val, err := encodeRowValue(d, row)
			if err != nil {
				b.Fatal(err)
			}
			key, err := rowKey(d, []any{int64(0)})
			if err != nil {
				b.Fatal(err)
			}
			dst := make([]any, n)
			b.ReportAllocs()
			for b.Loop() {
				if _, err := decodeRowInto(d, key, val, nil, dst); err != nil {
					b.Fatal(err)
				}
			}
		}
	}
}
