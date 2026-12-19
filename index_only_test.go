package bytdb

// N-158: index-only scans. A ScanAnyOrder whose columns an index's
// entries hold reads them from the entries and fetches no row. These
// tests pin that its rows are the ordered scan's (each entry shape, both
// directions of a key column, NULLs, a pk that is also indexed), that it
// really skips the rows, that every lossy key type and every uncovered
// mask still fetches, its serializable reads, corrupt entries, an early
// stop, and its allocations.

import (
	"errors"
	"fmt"
	"math"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/rohanthewiz/btypedb"
	"github.com/rohanthewiz/bytdb/decimal"
	"github.com/rohanthewiz/bytdb/tuple"
)

// mask builds a need mask for openAnyOrderTable's t(id, a, k, u, s, v)
// from column names.
func mask(names ...string) []bool {
	ords := map[string]int{"id": 0, "a": 1, "k": 2, "u": 3, "s": 4, "v": 5}
	m := make([]bool, 6)
	for _, n := range names {
		m[ords[n]] = true
	}
	return m
}

// TestN158IndexOnlySameRows: a covered scan yields the ordered scan's
// rows, in its order, with exactly the masked columns set, for a
// pk-suffixed index (by_a, by_k), a unique one holding both entry forms
// (by_u: NULLs pk-suffixed, the rest unique-form), and a descending text
// one (by_sd); with the key masked off or not, rows lent or not.
func TestN158IndexOnlySameRows(t *testing.T) {
	const n = 3000
	e := openAnyOrderTable(t, n)
	cases := []struct {
		name     string
		index    string
		from, to []any
		toIncl   bool
		cols     []string
		maskKey  bool
	}{
		{"a=0 count", "by_a", []any{0}, []any{0}, true, []string{"a"}, true},
		{"a all, with key", "by_a", nil, nil, false, []string{"a"}, false},
		{"a=2 key only", "by_a", []any{2}, []any{2}, true, []string{"id"}, true},
		{"k half", "by_k", []any{0}, []any{n / 2}, false, []string{"k", "id"}, true},
		{"k empty", "by_k", []any{n + 5}, nil, false, []string{"k"}, true},
		{"u mixed forms", "by_u", nil, nil, false, []string{"u"}, false},
		{"u range", "by_u", []any{100}, []any{2000}, false, []string{"u", "id"}, true},
		{"s desc", "by_sd", nil, nil, false, []string{"s"}, false},
		{"s desc range", "by_sd", []any{"s-02000"}, []any{"s-01000"}, false, []string{"s"}, true},
		{"nothing read", "by_k", []any{10}, []any{20}, false, nil, true},
	}
	for _, c := range cases {
		for _, reuse := range []bool{false, true} {
			need := mask(c.cols...)
			o := ScanOptions{Index: c.index, From: c.from, To: c.to, ToIncl: c.toIncl,
				Cols: need, MaskKey: c.maskKey, ReuseVals: reuse}
			// The ordered scan fetches every row: what the entries must
			// reproduce, column for column.
			want := scanAll(t, e, o, false)
			got := scanAll(t, e, o, true)
			if !slices.EqualFunc(got, want, slices.Equal) {
				t.Fatalf("%s (reuse %v): %d rows %v..., ordered scan %d rows %v...", c.name, reuse,
					len(got), head(got), len(want), head(want))
			}
			for _, r := range got {
				for ord, v := range r {
					keyed := !c.maskKey && ord == 0
					if v != nil && !need[ord] && !keyed {
						t.Fatalf("%s: column %d set (%v) outside the mask", c.name, ord, v)
					}
				}
			}
		}
	}
}

func head(rows [][]any) [][]any { return rows[:min(len(rows), 3)] }

// TestN158IndexOnlySkipsRows: an entry whose row is gone fails every
// row-fetching scan ("points at a missing row") and not a covered one,
// which never looks; a mask the index does not cover still fetches,
// and so does a covered one with index-only scans turned off.
func TestN158IndexOnlySkipsRows(t *testing.T) {
	e := openAnyOrderTable(t, 100)
	desc := e.Table("t")
	byK := desc.Index("by_k")
	key, err := tuple.Append(indexPrefix(desc.ID, byK.ID), int64(5000), int64(7777))
	if err != nil {
		t.Fatal(err)
	}
	setRaw(t, e, string(key), []byte{})
	scan := func(o ScanOptions) ([][]any, error) {
		var rows [][]any
		err := e.ReadTxn(func(tx *Txn) error {
			for row, err := range tx.ScanAnyOrder("t", o) {
				if err != nil {
					return err
				}
				rows = append(rows, slices.Clone(row.Vals))
			}
			return nil
		})
		return rows, err
	}
	covered := ScanOptions{Index: "by_k", From: []any{5000}, Cols: mask("k", "id"), MaskKey: true}
	rows, err := scan(covered)
	if err != nil || len(rows) != 1 || rows[0][2] != int64(5000) || rows[0][0] != int64(7777) {
		t.Fatalf("covered scan: %v, %v; want the entry's k 5000, id 7777 and no fetch", rows, err)
	}
	for name, o := range map[string]ScanOptions{
		"v not in the index": {Index: "by_k", From: []any{5000}, Cols: mask("k", "v"), MaskKey: true},
		"every column":       {Index: "by_k", From: []any{5000}},
	} {
		if _, err := scan(o); err == nil || !strings.Contains(err.Error(), "missing row") {
			t.Fatalf("%s: %v, want the missing row's error", name, err)
		}
	}
	setIndexOnly(t, false)
	if _, err := scan(covered); err == nil || !strings.Contains(err.Error(), "missing row") {
		t.Fatalf("index-only off: %v, want the missing row's error", err)
	}
}

// TestN158LossyKeysFetch: the five types whose keys do not read back as
// stored values are never taken from an entry. Each case stores a value
// whose key form differs (1.50's scale, '30 days' as a span, mixed case,
// a jsonb number spelled 1.0, -0) and reads it through a covered-looking
// mask: the stored value must come back, so the row was fetched.
func TestN158LossyKeysFetch(t *testing.T) {
	cases := []struct {
		name string
		typ  ColType
		val  any
		want string
	}{
		{"numeric", TNumeric, decimal.MustParse("1.50"), "1.50"},
		// The key keeps the span, which reads back justified: 1 mon.
		{"interval", TInterval, "30 days", "30 days"},
		{"citext", TCIText, "MiXeD", "MiXeD"},
		// Stored canonical (no spaces), numbers as written; the key
		// would read {"a":1}.
		{"jsonb", TJSONB, `{"a": 1.0}`, `{"a":1.0}`},
		// math.Copysign: the Go constant -0.0 is +0.
		{"float -0", TFloat, math.Copysign(0, -1), "-0"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			e := openEngine(t, filepath.Join(t.TempDir(), "db"))
			defer e.Close()
			if _, err := e.CreateTable("l", []Column{{Name: "id", Type: TInt}, {Name: "x", Type: c.typ}}, "id"); err != nil {
				t.Fatal(err)
			}
			if err := e.Insert("l", int64(1), c.val); err != nil {
				t.Fatal(err)
			}
			if _, err := e.CreateIndex("l", "by_x", false, "x"); err != nil {
				t.Fatal(err)
			}
			desc := e.Table("l")
			if indexCovers(desc, desc.Index("by_x"), []bool{false, true}) {
				t.Fatalf("%s: an index on it covers its column", c.typ)
			}
			var got any
			err := e.ReadTxn(func(tx *Txn) error {
				for row, err := range tx.ScanAnyOrder("l", ScanOptions{Index: "by_x", Cols: []bool{false, true}, MaskKey: true}) {
					if err != nil {
						return err
					}
					got = row.Vals[1]
				}
				return nil
			})
			if err != nil {
				t.Fatal(err)
			}
			if s := renderLossy(got); s != c.want {
				t.Fatalf("%s: read back %q, want %q as stored", c.name, s, c.want)
			}
		})
	}
	// A lossy primary key stops a scan that reads the key, too.
	e := openEngine(t, filepath.Join(t.TempDir(), "db"))
	defer e.Close()
	if _, err := e.CreateTable("p", []Column{{Name: "id", Type: TNumeric}, {Name: "x", Type: TInt}}, "id"); err != nil {
		t.Fatal(err)
	}
	if _, err := e.CreateIndex("p", "by_x", false, "x"); err != nil {
		t.Fatal(err)
	}
	desc := e.Table("p")
	if indexCovers(desc, desc.Index("by_x"), []bool{true, true}) {
		t.Fatal("a numeric primary key read through an index is covered")
	}
	if !indexCovers(desc, desc.Index("by_x"), []bool{false, true}) {
		t.Fatal("the int column alone, key masked off, is not covered")
	}
}

// renderLossy prints the values TestN158LossyKeysFetch reads back.
func renderLossy(v any) string {
	if f, ok := v.(float64); ok && f == 0 {
		if 1/f < 0 {
			return "-0"
		}
		return "0"
	}
	return fmt.Sprint(v)
}

// TestN158IndexOnlySerializable: a covered scan reads the index range
// and nothing else. A concurrent update of a column outside the index
// changed nothing it read: no conflict, where the row-fetching scans
// conflict on the row key they read (TestN153AnyOrderSerializable). A
// write to what it read conflicts: an indexed value changed, a row
// leaving or entering the range, a delete.
func TestN158IndexOnlySerializable(t *testing.T) {
	cases := []struct {
		name     string
		write    func(e *Engine) error
		conflict bool
	}{
		{"score of a scanned row", func(e *Engine) error {
			_, err := e.Update("users", []any{150}, map[string]any{"score": 99})
			return err
		}, false},
		{"team of a scanned row", func(e *Engine) error {
			_, err := e.Update("users", []any{150}, map[string]any{"team": "green"})
			return err
		}, true},
		{"a row joining the range", func(e *Engine) error {
			_, err := e.Update("users", []any{1500}, map[string]any{"team": "red"})
			return err
		}, true},
		{"a new row in the range", func(e *Engine) error {
			return e.Insert("users", 9000, "red", 0)
		}, true},
		{"a scanned row deleted", func(e *Engine) error {
			_, err := e.Delete("users", 10)
			return err
		}, true},
		{"a row outside the range", func(e *Engine) error {
			_, err := e.Update("users", []any{1500}, map[string]any{"team": "blue"})
			return err
		}, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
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
					if i < 300 {
						team = "red"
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
			// count(*) where team = 'red': the team column only.
			o := ScanOptions{Index: "by_team", From: []any{"red"}, To: []any{"red"}, ToIncl: true,
				Cols: []bool{false, true, false}, MaskKey: true}
			for _, err := range tx.ScanAnyOrder("users", o) {
				if err != nil {
					t.Fatal(err)
				}
				n++
			}
			if n != 300 {
				t.Fatalf("scanned %d rows, want 300", n)
			}
			if err := tx.Insert("users", 5000, "green", 0); err != nil {
				t.Fatal(err)
			}
			if err := c.write(e); err != nil {
				t.Fatal(err)
			}
			err = tx.Commit()
			if c.conflict && !errors.Is(err, btypedb.ErrTxConflict) {
				t.Fatalf("%s: commit %v; want ErrTxConflict", c.name, err)
			}
			if !c.conflict && err != nil {
				t.Fatalf("%s: commit %v; want no conflict", c.name, err)
			}
		})
	}
}

// TestN158IndexOnlyCorruptEntries: a covered scan walks every entry's
// pk to its end, so a corrupt entry fails it as it fails the other index
// scans (TestN153AnyOrderCorruptEntries), even when the pk is masked off.
func TestN158IndexOnlyCorruptEntries(t *testing.T) {
	e := openEngine(t, filepath.Join(t.TempDir(), "db"))
	defer e.Close()
	desc, err := e.CreateTable("t", []Column{{Name: "id", Type: TInt}, {Name: "k", Type: TInt}, {Name: "u", Type: TInt}}, "id")
	if err != nil {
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
		col   int
		bound int64
		key   string
		val   []byte
		want  string
	}{
		{"pk too long", byK, 1, 11, entry(byK, int64(11), int64(1), int64(99)), []byte{}, "wrong arity"},
		{"unique form, empty pk", byU, 2, 21, entry(byU, int64(21)), []byte{}, "wrong arity"},
		{"malformed pk element", byK, 1, 12, entry(byK, int64(12)) + "\x04\x01", []byte{}, "truncated"},
		{"malformed unique-form pk", byU, 2, 23, entry(byU, int64(23)), []byte{0x07, 'x'}, "unterminated"},
		{"malformed indexed value", byK, 1, 14, string(indexPrefix(desc.ID, byK.ID)) + "\x04\x01", []byte{}, "truncated"},
	}
	for _, c := range cases {
		setRaw(t, e, c.key, c.val)
		need := make([]bool, 3)
		need[c.col] = true
		var got error
		_ = e.ReadTxn(func(tx *Txn) error {
			o := ScanOptions{Index: c.index.Name, From: []any{c.bound}, To: []any{c.bound + 1}, Cols: need, MaskKey: true}
			if c.name == "malformed indexed value" {
				o.From, o.To = nil, nil
			}
			for _, err := range tx.ScanAnyOrder("t", o) {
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
}

// TestN158IndexOnlyStop: a consumer that stops early stops the scan.
func TestN158IndexOnlyStop(t *testing.T) {
	e := openAnyOrderTable(t, 1000)
	for _, stopAt := range []int{1, 2, 50} {
		n := 0
		err := e.ReadTxn(func(tx *Txn) error {
			for _, err := range tx.ScanAnyOrder("t", ScanOptions{Index: "by_a", Cols: mask("a"), MaskKey: true}) {
				if err != nil {
					return err
				}
				if n++; n == stopAt {
					break
				}
			}
			return nil
		})
		if err != nil || n != stopAt {
			t.Fatalf("stop at %d: %d rows, %v", stopAt, n, err)
		}
	}
}

// TestN158IndexOnlyAllocs: a covered, lent scan of small ints allocates
// per scan, not per entry: the iterator, the pk mask, the row slice.
func TestN158IndexOnlyAllocs(t *testing.T) {
	e := openAnyOrderTable(t, 5000)
	o := ScanOptions{Index: "by_a", From: []any{0}, To: []any{0}, ToIncl: true, Cols: mask("a"), MaskKey: true, ReuseVals: true}
	rows := 0
	allocs := testing.AllocsPerRun(20, func() {
		rows = 0
		_ = e.ReadTxn(func(tx *Txn) error {
			for _, err := range tx.ScanAnyOrder("t", o) {
				if err != nil {
					return err
				}
				rows++
			}
			return nil
		})
	})
	if rows < 4000 || allocs > 40 {
		t.Fatalf("%d rows, %.0f allocations; want a few dozen per scan", rows, allocs)
	}
	t.Logf("%d rows, %.0f allocations", rows, allocs)
}
