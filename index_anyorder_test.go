package bytdb

import (
	"cmp"
	"errors"
	"fmt"
	"math/rand/v2"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/rohanthewiz/btypedb"
	"github.com/rohanthewiz/bytdb/tuple"
)

// setAnyOrderCaps shrinks the any-order scan's lead and batch caps for
// one test, so a few thousand rows exercise many batches, a batch that
// ends mid-range, and a range shorter than the lead. Root tests do not
// run in parallel, so the package variables are safe to change.
// setIndexOnly turns index-only scans (N-158) on or off for one test.
func setIndexOnly(t *testing.T, on bool) {
	t.Helper()
	was := indexOnlyScans
	indexOnlyScans = on
	t.Cleanup(func() { indexOnlyScans = was })
}

func setAnyOrderCaps(t *testing.T, lead, rows, bytes int) {
	t.Helper()
	l, r, b := anyOrderLead, anyOrderBatchRows, anyOrderBatchBytes
	anyOrderLead, anyOrderBatchRows, anyOrderBatchBytes = lead, rows, bytes
	t.Cleanup(func() { anyOrderLead, anyOrderBatchRows, anyOrderBatchBytes = l, r, b })
}

// openAnyOrderTable opens an engine holding n rows of
//
//	t(id int pk, a int, k int, u int unique (NULL on every 7th row), s text, v int)
//
// with an index per shape the any-order scan must resolve:
//
//	by_a   a = 0 on ~90% of rows: an equality whose pks arrive sorted and dense
//	by_k   k a permutation of 0..n-1: a range whose pks arrive scattered
//	by_u   unique; NULLs are stored pk-suffixed, the rest with the pk in the value
//	by_sd  text, descending
func openAnyOrderTable(t testing.TB, n int) *Engine {
	t.Helper()
	e, err := Open(filepath.Join(t.TempDir(), "anyorder.db"), WithSyncNever())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { e.Close() })
	cols := []Column{
		{Name: "id", Type: TInt}, {Name: "a", Type: TInt}, {Name: "k", Type: TInt},
		{Name: "u", Type: TInt}, {Name: "s", Type: TString}, {Name: "v", Type: TInt},
	}
	if _, err := e.CreateTable("t", cols, "id"); err != nil {
		t.Fatal(err)
	}
	r := rand.New(rand.NewPCG(153, 1))
	perm := r.Perm(n)
	if err := e.WriteTxn(func(tx *Txn) error {
		for i := range n {
			a := 0
			if r.IntN(10) == 0 {
				a = 1 + r.IntN(3)
			}
			var u any = n - i
			if i%7 == 0 {
				u = nil
			}
			if err := tx.Insert("t", i, a, perm[i], u, fmt.Sprintf("s-%05d", perm[(i+1)%n]), i*7); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	for _, spec := range []IndexSpec{
		{Name: "by_a", Cols: []IndexCol{{Name: "a"}}},
		{Name: "by_k", Cols: []IndexCol{{Name: "k"}}},
		{Name: "by_u", Cols: []IndexCol{{Name: "u"}}, Unique: true},
		{Name: "by_sd", Cols: []IndexCol{{Name: "s", Desc: true}}},
	} {
		if _, err := e.CreateIndexSpec("t", spec); err != nil {
			t.Fatal(err)
		}
	}
	return e
}

// scanAll runs one ScanWith, or ScanAnyOrder with anyOrder, and returns
// its rows, copied (the scan may lend them).
func scanAll(t *testing.T, e *Engine, o ScanOptions, anyOrder bool) [][]any {
	t.Helper()
	var rows [][]any
	err := e.ReadTxn(func(tx *Txn) error {
		seq := tx.ScanWith("t", o)
		if anyOrder {
			seq = tx.ScanAnyOrder("t", o)
		}
		for row, err := range seq {
			if err != nil {
				return err
			}
			rows = append(rows, slices.Clone(row.Vals))
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return rows
}

// byFirstThenV orders rows by id, or by v when the key is masked off.
func byFirstThenV(a, b []any) int {
	if a[0] != nil && b[0] != nil {
		return cmp.Compare(a[0].(int64), b[0].(int64))
	}
	return cmp.Compare(a[5].(int64), b[5].(int64))
}

// TestN153AnyOrderSameRows: an any-order scan yields exactly the
// ordered scan's rows, each once, for every entry shape and range,
// whether the rows come from the lead, the walk or the lookups, and with
// the narrow, lent reads an aggregate makes. Over a scattered range the
// order really differs: the batches are in pk order.
func TestN153AnyOrderSameRows(t *testing.T) {
	const n = 3000
	e := openAnyOrderTable(t, n)
	ranges := []struct {
		name     string
		index    string
		from, to []any
		toIncl   bool
	}{
		{"a=0 dense", "by_a", []any{0}, []any{0}, true},
		{"a=2 sparse", "by_a", []any{2}, []any{2}, true},
		{"a all", "by_a", nil, nil, false},
		{"k half scattered", "by_k", []any{0}, []any{n / 2}, false},
		{"k all", "by_k", nil, nil, false},
		{"k empty", "by_k", []any{n + 5}, nil, false},
		{"k three rows", "by_k", []any{10}, []any{13}, false},
		{"u mixed forms", "by_u", nil, nil, false},
		{"u range", "by_u", []any{100}, []any{2000}, false},
		{"s desc", "by_sd", nil, nil, false},
	}
	caps := []struct {
		name             string
		lead, rows, size int
	}{
		{"defaults", anyOrderLead, anyOrderBatchRows, anyOrderBatchBytes},
		{"small batches", 5, 64, 1 << 20},
		// The byte cap counts only unique-form pks (copied into the
		// arena): by_u's batches hold about a dozen 9-byte pks.
		{"no lead, byte cap", 0, 1 << 20, 100},
	}
	need := []bool{false, false, false, false, false, true} // v only
	for _, c := range caps {
		t.Run(c.name, func(t *testing.T) {
			setAnyOrderCaps(t, c.lead, c.rows, c.size)
			for _, r := range ranges {
				base := ScanOptions{Index: r.index, From: r.from, To: r.to, ToIncl: r.toIncl}
				want := scanAll(t, e, base, false)
				got := scanAll(t, e, base, true)
				if len(got) != len(want) {
					t.Fatalf("%s: %d rows, ordered scan %d", r.name, len(got), len(want))
				}
				// At the default caps the half range past the lead is one
				// batch, dense in the table (about half its rows), so it is
				// sorted and walked: the rows past the lead come in pk
				// order. (Small scattered batches are sparse and may be
				// fetched in index order; either order is right.)
				if r.name == "k half scattered" && c.name == "defaults" {
					if slices.EqualFunc(got, want, slices.Equal) {
						t.Fatalf("%s: rows came in index order; the batch was not fetched in pk order", r.name)
					}
					if !slices.IsSortedFunc(got[c.lead:], byFirstThenV) {
						t.Fatalf("%s: the rows past the lead are not in pk order", r.name)
					}
				}
				slices.SortFunc(want, byFirstThenV)
				slices.SortFunc(got, byFirstThenV)
				for i := range want {
					if !slices.Equal(got[i], want[i]) {
						t.Fatalf("%s: row %d is %v, ordered scan's %v", r.name, i, got[i], want[i])
					}
				}
				// The aggregate's read: one column, key masked, rows lent.
				narrow := base
				narrow.Cols, narrow.MaskKey, narrow.ReuseVals = need, true, true
				got = scanAll(t, e, narrow, true)
				slices.SortFunc(got, byFirstThenV)
				for i := range want {
					if got[i][0] != nil || got[i][5] != want[i][5] {
						t.Fatalf("%s narrow: row %d is %v, want v %v and no key", r.name, i, got[i], want[i][5])
					}
				}
			}
		})
	}
}

// TestN153AnyOrderIgnored: ScanAnyOrder is ScanWith for a reverse scan,
// which asks for an order, and for a primary-key scan, which walks its
// rows in key order anyway.
func TestN153AnyOrderIgnored(t *testing.T) {
	e := openAnyOrderTable(t, 500)
	setAnyOrderCaps(t, 0, 16, 1<<20)
	for _, o := range []ScanOptions{
		{Index: "by_k", Reverse: true},
		{Index: "by_k", From: []any{100}, To: []any{200}, Reverse: true},
		{},
		{From: []any{100}, To: []any{200}},
	} {
		want := scanAll(t, e, o, false)
		if got := scanAll(t, e, o, true); !slices.EqualFunc(got, want, slices.Equal) {
			t.Fatalf("%+v: ScanAnyOrder changed the rows or their order", o)
		}
	}
}

// TestN153AnyOrderWalkAndLookups drives one batch at a time: a dense
// batch is fetched by the walk alone, a sparse one gives the walk up and
// finishes by lookups, and a pk with no row stops the walk and fails the
// lookup that follows with the ordered scan's error, in the middle of
// the table and past its end.
func TestN153AnyOrderWalkAndLookups(t *testing.T) {
	// 10k rows: a batch of 1% of them (100 pks) is big enough for
	// walkPays to sample (it needs 2*probeSample).
	const n = 10_000
	e := openAnyOrderTable(t, n)
	// Row 1301 goes, so a pk in the middle of the table has no row. The
	// dense batch below (every third id from 1000) does not hold it.
	if _, err := e.Delete("t", 1301); err != nil {
		t.Fatal(err)
	}
	snap, err := e.readSnapshot()
	if err != nil {
		t.Fatal(err)
	}
	defer snap.Rollback()
	desc, err := snap.desc("t")
	if err != nil {
		t.Fatal(err)
	}
	newScan := func() *anyOrderScan {
		return &anyOrderScan{
			v: snap.tx, desc: desc, idx: desc.Index("by_k"),
			rowPrefix: string(appendIndexPrefix(nil, desc.ID, primaryIndexID)),
		}
	}
	pkOf := func(id int) string {
		rk, err := rowKey(desc, []any{int64(id)})
		if err != nil {
			t.Fatal(err)
		}
		return rk[indexPrefixLen:]
	}
	batch := func(ids ...int) []string {
		var pks []string
		for _, id := range ids {
			pks = append(pks, pkOf(id))
		}
		return pks
	}
	collect := func(ids *[]int64) func(Row, error) bool {
		return func(r Row, err error) bool {
			if err != nil {
				t.Fatal(err)
			}
			*ids = append(*ids, r.Vals[0].(int64))
			return true
		}
	}

	// Dense: every third row of 1000..1600. The walk skips two rows per
	// match, well inside its budget, and yields the whole batch.
	var dense []int
	for id := 1000; id < 1600; id += 3 {
		dense = append(dense, id)
	}
	var got []int64
	if i, more := newScan().walk(batch(dense...), collect(&got)); i != len(dense) || !more {
		t.Fatalf("dense batch: walk yielded %d of %d (more %v)", i, len(dense), more)
	}
	if len(got) != len(dense) || got[0] != 1000 || got[len(got)-1] != int64(dense[len(dense)-1]) {
		t.Fatalf("dense batch: walk yielded %v", got)
	}

	// Sparse: every 200th row. The walk gives up after the slack, having
	// yielded only what it reached, and flush fetches the rest by lookups.
	var sparse []int
	for id := 0; id < n; id += 200 {
		sparse = append(sparse, id)
	}
	got = got[:0]
	if i, more := newScan().walk(batch(sparse...), collect(&got)); i >= len(sparse) || !more {
		t.Fatalf("sparse batch: walk yielded %d of %d (more %v); it should have given up", i, len(sparse), more)
	}
	s := newScan()
	for _, id := range sparse {
		s.pks = append(s.pks, pkOf(id))
	}
	got = got[:0]
	if !s.flush(collect(&got)) || len(got) != len(sparse) {
		t.Fatalf("sparse batch: flush yielded %d rows, want %d", len(got), len(sparse))
	}

	// The probe of an unsorted batch: a scattered batch holding half the
	// table's rows pays for its sort; one holding one row in a hundred
	// does not, and flush then fetches it in arrival order, unsorted.
	scattered := func(every int) []int {
		var ids []int
		for id := 0; id < n; id += every {
			if id != 1301 {
				ids = append(ids, id)
			}
		}
		r := rand.New(rand.NewPCG(7, 7))
		r.Shuffle(len(ids), func(i, j int) { ids[i], ids[j] = ids[j], ids[i] })
		return ids
	}
	if !newScan().walkPays(batch(scattered(2)...)) {
		t.Fatal("a batch of half the table's rows: the probe says its walk would not pay")
	}
	if newScan().walkPays(batch(scattered(100)...)) {
		t.Fatal("a batch of 1% of the table's rows: the probe says its walk would pay")
	}
	sparseIDs := scattered(100)
	s = newScan()
	for _, id := range sparseIDs {
		s.pks = append(s.pks, pkOf(id))
	}
	got = got[:0]
	if !s.flush(collect(&got)) || len(got) != len(sparseIDs) {
		t.Fatalf("sparse unsorted batch: flush yielded %d rows, want %d", len(got), len(sparseIDs))
	}
	for i, id := range sparseIDs {
		if got[i] != int64(id) {
			t.Fatalf("sparse unsorted batch: row %d is id %d, want %d (arrival order)", i, got[i], id)
		}
	}

	// A pk with no row, in the middle and past the end of the table.
	for _, missing := range []int{1301, n + 50} {
		s := newScan()
		ids := append(slices.Clone(dense), missing)
		for _, id := range ids {
			s.pks = append(s.pks, pkOf(id))
		}
		var ferr error
		n := 0
		s.flush(func(_ Row, err error) bool {
			if err != nil {
				ferr = err
				return false
			}
			n++
			return true
		})
		if ferr == nil || !strings.Contains(ferr.Error(), "points at a missing row") {
			t.Fatalf("missing pk %d: flush error %v after %d rows", missing, ferr, n)
		}
	}
}

// TestN153AnyOrderCorruptEntries: the corrupt entries of
// TestNP37CorruptIndexEntries fail an any-order scan with the same
// errors, from the batch (no lead) as well as from the lead.
func TestN153AnyOrderCorruptEntries(t *testing.T) {
	for _, lead := range []int{0, 64} {
		t.Run(fmt.Sprintf("lead %d", lead), func(t *testing.T) {
			setAnyOrderCaps(t, lead, 64, 1<<20)
			e := openEngine(t, filepath.Join(t.TempDir(), "db"))
			defer e.Close()
			desc, err := e.CreateTable("t", []Column{{Name: "id", Type: TInt}, {Name: "k", Type: TInt}, {Name: "u", Type: TInt}}, "id")
			if err != nil {
				t.Fatal(err)
			}
			if err := e.Insert("t", int64(1), int64(10), int64(20)); err != nil {
				t.Fatal(err)
			}
			byK, err := e.CreateIndex("t", "by_k", false, "k")
			if err != nil {
				t.Fatal(err)
			}
			byU, err := e.CreateIndex("t", "by_u", true, "u")
			if err != nil {
				t.Fatal(err)
			}
			entry := func(idx *IndexDesc, vals ...any) string {
				rk, err := tuple.Append(indexPrefix(desc.ID, idx.ID), vals...)
				if err != nil {
					t.Fatal(err)
				}
				return string(rk)
			}
			cases := []struct {
				name  string
				index *IndexDesc
				bound int64
				key   string
				val   []byte
				want  string
			}{
				{"pk too long", byK, 11, entry(byK, int64(11), int64(1), int64(99)), []byte{}, "wrong arity"},
				{"unique form, empty pk", byU, 21, entry(byU, int64(21)), []byte{}, "wrong arity"},
				{"malformed pk element", byK, 12, entry(byK, int64(12)) + "\x04\x01", []byte{}, "truncated"},
				{"malformed unique-form pk", byU, 23, entry(byU, int64(23)), []byte{0x07, 'x'}, "unterminated"},
				{"missing row", byK, 13, entry(byK, int64(13), int64(777)), []byte{}, "missing row"},
			}
			for _, c := range cases {
				setRaw(t, e, c.key, c.val)
				var got error
				_ = e.ReadTxn(func(tx *Txn) error {
					for _, err := range tx.ScanAnyOrder("t", ScanOptions{Index: c.index.Name, From: []any{c.bound}, To: []any{c.bound + 1}}) {
						if err != nil {
							got = err
							break
						}
					}
					return nil
				})
				if got == nil || !strings.Contains(got.Error(), c.want) {
					t.Fatalf("%s: scan error %v, want one containing %q", c.name, got, c.want)
				}
			}
		})
	}
}

// TestN153AnyOrderSerializable: rows an any-order scan fetches are read
// marks of their row keys, whether the walk or a lookup fetched them, so
// a concurrent update to a non-indexed column of one conflicts, as it
// does with the ordered scan (TestSerializableIndexScanRowRead).
func TestN153AnyOrderSerializable(t *testing.T) {
	cases := []struct {
		name   string
		team   string // the team scanned
		target int    // the row updated underneath
	}{
		// 300 red rows, contiguous: one dense batch, fetched by the walk.
		{"walk", "red", 150},
		// Every 40th row is blue: the walk gives up, and lookups fetch.
		{"lookup", "blue", 1200},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			setAnyOrderCaps(t, 0, 1<<16, 4<<20)
			e := openOCCEngine(t, filepath.Join(t.TempDir(), "idx.db"))
			defer e.Close()
			if _, err := e.CreateTable("users", []Column{
				{Name: "id", Type: TInt}, {Name: "team", Type: TString}, {Name: "score", Type: TInt},
			}, "id"); err != nil {
				t.Fatal(err)
			}
			if _, err := e.CreateIndex("users", "by_team", false, "team"); err != nil {
				t.Fatal(err)
			}
			if err := e.WriteTxn(func(tx *Txn) error {
				for i := range 2000 {
					team := "green"
					switch {
					case i < 300:
						team = "red"
					case i%40 == 0:
						team = "blue"
					}
					if err := tx.Insert("users", i, team, 0); err != nil {
						return err
					}
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			tx, err := e.BeginSerializable()
			if err != nil {
				t.Fatal(err)
			}
			n := 0
			for _, err := range tx.ScanAnyOrder("users", ScanOptions{Index: "by_team", From: []any{c.team}, To: []any{c.team}, ToIncl: true}) {
				if err != nil {
					t.Fatal(err)
				}
				n++
			}
			if n == 0 {
				t.Fatal("scanned no rows")
			}
			if err := tx.Insert("users", 5000, "green", 0); err != nil {
				t.Fatal(err)
			}
			if _, err := e.Update("users", []any{c.target}, map[string]any{"score": 99}); err != nil {
				t.Fatal(err)
			}
			if err := tx.Commit(); !errors.Is(err, btypedb.ErrTxConflict) {
				t.Fatalf("row fetched by the %s rewritten underneath: %v; want ErrTxConflict", c.name, err)
			}
		})
	}
}

// TestN153AnyOrderStop: a consumer that stops early stops the scan,
// whether it stops in the lead, in the walk or in the lookups (a range
// iterator that kept yielding after false would panic).
func TestN153AnyOrderStop(t *testing.T) {
	e := openAnyOrderTable(t, 3000)
	setAnyOrderCaps(t, 10, 500, 1<<20)
	for _, o := range []ScanOptions{
		{Index: "by_a", From: []any{0}, To: []any{0}, ToIncl: true}, // walk
		{Index: "by_a", From: []any{2}, To: []any{2}, ToIncl: true}, // lookups
	} {
		for _, stopAt := range []int{3, 10, 11, 40, 499, 600} {
			n := 0
			err := e.ReadTxn(func(tx *Txn) error {
				for _, err := range tx.ScanAnyOrder("t", o) {
					if err != nil {
						return err
					}
					if n++; n == stopAt {
						break
					}
				}
				return nil
			})
			if err != nil {
				t.Fatal(err)
			}
			if n > stopAt {
				t.Fatalf("stop at %d: scan went on to %d rows", stopAt, n)
			}
		}
	}
}

// TestN153AnyOrderAllocs: a batch costs allocations per batch, not per
// row: over a dense range an any-order scan allocates what the ordered
// scan does, plus its batch's. Those are the arena and the pk ends
// growing by doubling (about log2 of the batch each: 13 for the ~4.4k
// entries here), the sorted string copy and its slice, and the walk's
// iterator closures: a few dozen for the scan, against ~4.5k rows.
func TestN153AnyOrderAllocs(t *testing.T) {
	e := openAnyOrderTable(t, 5000)
	// by_a covers this mask, which would make the scan index-only
	// (N-158): turned off, so the batch is what is measured.
	setIndexOnly(t, false)
	need := []bool{false, true, false, false, false, false} // a, a small int: no boxing
	run := func(anyOrder bool) float64 {
		o := ScanOptions{Index: "by_a", From: []any{0}, To: []any{0}, ToIncl: true, Cols: need, MaskKey: true, ReuseVals: true}
		return testing.AllocsPerRun(20, func() {
			_ = e.ReadTxn(func(tx *Txn) error {
				seq := tx.ScanWith("t", o)
				if anyOrder {
					seq = tx.ScanAnyOrder("t", o)
				}
				for _, err := range seq {
					if err != nil {
						return err
					}
				}
				return nil
			})
		})
	}
	ordered, anyOrder := run(false), run(true)
	if anyOrder > ordered+64 {
		t.Fatalf("any-order scan: %.0f allocations, ordered scan %.0f; a batch should cost a few dozen", anyOrder, ordered)
	}
	t.Logf("allocations: ordered %.0f, any order %.0f", ordered, anyOrder)
}
