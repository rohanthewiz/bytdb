package bytdb

// N-160: Txn.ScanCovered, the ordered index-only scan, and
// TableDesc.CoversScan, the check a caller makes before choosing it.
// These pin that a covered scan yields ScanWith's rows in ScanWith's
// order in both directions (every entry shape N-158's tests use), that
// it fetches no row while an uncovered one falls back to fetching, that
// CoversScan answers as the scans decide, the serializable reads of a
// reverse covered scan, a corrupt entry read backward, and an early
// stop.

import (
	"errors"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/rohanthewiz/btypedb"
	"github.com/rohanthewiz/bytdb/tuple"
)

// scanCoveredAll collects ScanCovered's rows (cloned), or ScanWith's
// when covered is false, over openAnyOrderTable's t.
func scanCoveredAll(t *testing.T, e *Engine, o ScanOptions, covered bool) ([][]any, error) {
	t.Helper()
	var rows [][]any
	err := e.ReadTxn(func(tx *Txn) error {
		seq := tx.ScanWith("t", o)
		if covered {
			seq = tx.ScanCovered("t", o)
		}
		for row, err := range seq {
			if err != nil {
				return err
			}
			rows = append(rows, slices.Clone(row.Vals))
		}
		return nil
	})
	return rows, err
}

// TestN160ScanCoveredSameRows: a covered scan yields the ordered scan's
// rows in its order, forward and reverse, for a pk-suffixed index
// (by_a, by_k), a unique one holding both entry forms (by_u), and a
// descending text one (by_sd); with the key masked off or not, rows
// lent or not. Each case is covered (CoversScan says so), and columns
// outside the mask stay nil.
func TestN160ScanCoveredSameRows(t *testing.T) {
	const n = 3000
	e := openAnyOrderTable(t, n)
	desc := e.Table("t")
	cases := []struct {
		name     string
		index    string
		from, to []any
		toIncl   bool
		cols     []string
		maskKey  bool
	}{
		{"a=0", "by_a", []any{0}, []any{0}, true, []string{"a"}, true},
		{"a all, with key", "by_a", nil, nil, false, []string{"a"}, false},
		{"a=2 key only", "by_a", []any{2}, []any{2}, true, []string{"id"}, true},
		{"k half", "by_k", []any{0}, []any{n / 2}, false, []string{"k", "id"}, true},
		{"k closed", "by_k", []any{100}, []any{200}, true, []string{"k"}, true},
		{"k empty", "by_k", []any{n + 5}, nil, false, []string{"k"}, true},
		{"u mixed forms", "by_u", nil, nil, false, []string{"u"}, false},
		{"u range", "by_u", []any{100}, []any{2000}, false, []string{"u", "id"}, true},
		{"s desc", "by_sd", nil, nil, false, []string{"s"}, false},
		{"s desc range", "by_sd", []any{"s-02000"}, []any{"s-01000"}, false, []string{"s"}, true},
		{"nothing read", "by_k", []any{10}, []any{20}, false, nil, true},
	}
	for _, c := range cases {
		for _, reverse := range []bool{false, true} {
			for _, reuse := range []bool{false, true} {
				need := mask(c.cols...)
				// "nothing read": mask() of no names is all false, not nil
				// (which would ask for every column).
				o := ScanOptions{Index: c.index, From: c.from, To: c.to, ToIncl: c.toIncl, Reverse: reverse,
					Cols: need, MaskKey: c.maskKey, ReuseVals: reuse}
				if !desc.CoversScan(o) {
					t.Fatalf("%s: CoversScan says no", c.name)
				}
				want, err := scanCoveredAll(t, e, o, false)
				if err != nil {
					t.Fatal(err)
				}
				got, err := scanCoveredAll(t, e, o, true)
				if err != nil {
					t.Fatal(err)
				}
				if !slices.EqualFunc(got, want, slices.Equal) {
					t.Fatalf("%s (reverse %v, reuse %v): %d rows %v..., ordered scan %d rows %v...",
						c.name, reverse, reuse, len(got), head(got), len(want), head(want))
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
}

// TestN160ScanCoveredSkipsRows: an entry whose row is gone fails every
// row-fetching scan ("points at a missing row") and not a covered one,
// in either direction, which never looks; an uncovered mask, a nil mask
// over a table the index does not hold whole, and index-only scans
// turned off all fall back to fetching, so they fail on it.
func TestN160ScanCoveredSkipsRows(t *testing.T) {
	e := openAnyOrderTable(t, 100)
	desc := e.Table("t")
	byK := desc.Index("by_k")
	key, err := tuple.Append(indexPrefix(desc.ID, byK.ID), int64(5000), int64(7777))
	if err != nil {
		t.Fatal(err)
	}
	setRaw(t, e, string(key), []byte{})
	for _, reverse := range []bool{false, true} {
		covered := ScanOptions{Index: "by_k", From: []any{5000}, Reverse: reverse, Cols: mask("k", "id"), MaskKey: true}
		rows, err := scanCoveredAll(t, e, covered, true)
		if err != nil || len(rows) != 1 || rows[0][2] != int64(5000) || rows[0][0] != int64(7777) {
			t.Fatalf("covered scan (reverse %v): %v, %v; want the entry's k 5000, id 7777 and no fetch", reverse, rows, err)
		}
		for name, o := range map[string]ScanOptions{
			"v not in the index": {Index: "by_k", From: []any{5000}, Reverse: reverse, Cols: mask("k", "v"), MaskKey: true},
			"every column":       {Index: "by_k", From: []any{5000}, Reverse: reverse},
		} {
			if desc.CoversScan(o) {
				t.Fatalf("%s: CoversScan says yes", name)
			}
			if _, err := scanCoveredAll(t, e, o, true); err == nil || !strings.Contains(err.Error(), "missing row") {
				t.Fatalf("%s (reverse %v): %v, want the missing row's error", name, reverse, err)
			}
		}
	}
	setIndexOnly(t, false)
	o := ScanOptions{Index: "by_k", From: []any{5000}, Cols: mask("k", "id"), MaskKey: true}
	if desc.CoversScan(o) {
		t.Fatal("index-only off: CoversScan says yes")
	}
	if _, err := scanCoveredAll(t, e, o, true); err == nil || !strings.Contains(err.Error(), "missing row") {
		t.Fatalf("index-only off: %v, want the missing row's error", err)
	}
}

// TestN160CoversScan: CoversScan's answers beside the cases the scans
// above take: never for the primary key or an unknown index; a mask
// built for another version of the table counts as every column; a key
// read without MaskKey must be lossless too; a nil mask is covered only
// by an index that, with the key, holds every column.
func TestN160CoversScan(t *testing.T) {
	e := openEngine(t, filepath.Join(t.TempDir(), "db"))
	defer e.Close()
	if _, err := e.CreateTable("p", []Column{{Name: "id", Type: TNumeric}, {Name: "x", Type: TInt}}, "id"); err != nil {
		t.Fatal(err)
	}
	if _, err := e.CreateIndex("p", "by_x", false, "x"); err != nil {
		t.Fatal(err)
	}
	if _, err := e.CreateTable("q", []Column{{Name: "id", Type: TInt}, {Name: "x", Type: TInt}}, "id"); err != nil {
		t.Fatal(err)
	}
	if _, err := e.CreateIndex("q", "by_x", false, "x"); err != nil {
		t.Fatal(err)
	}
	p, q := e.Table("p"), e.Table("q")
	for _, c := range []struct {
		name string
		desc *TableDesc
		o    ScanOptions
		want bool
	}{
		{"primary key", q, ScanOptions{Cols: []bool{true, true}, MaskKey: true}, false},
		{"unknown index", q, ScanOptions{Index: "nope", Cols: []bool{false, true}, MaskKey: true}, false},
		{"x alone", q, ScanOptions{Index: "by_x", Cols: []bool{false, true}, MaskKey: true}, true},
		{"x with the int key", q, ScanOptions{Index: "by_x", Cols: []bool{false, true}}, true},
		{"nil mask, index and key hold all", q, ScanOptions{Index: "by_x"}, true},
		{"stale mask: every column", q, ScanOptions{Index: "by_x", Cols: []bool{false, true, false}, MaskKey: true}, true},
		{"x, numeric key masked off", p, ScanOptions{Index: "by_x", Cols: []bool{false, true}, MaskKey: true}, true},
		{"x, numeric key read", p, ScanOptions{Index: "by_x", Cols: []bool{false, true}}, false},
		{"nil mask, numeric key", p, ScanOptions{Index: "by_x"}, false},
	} {
		if got := c.desc.CoversScan(c.o); got != c.want {
			t.Errorf("%s: CoversScan %v, want %v", c.name, got, c.want)
		}
	}
}

// TestN160ScanCoveredSerializable: a covered reverse scan, as a forward
// one does (TestN158IndexOnlySerializable), reads the index range and
// nothing else: an update of a column outside the index does not
// conflict with it; a write to what it read does. The row-fetching
// reverse scan (ScanWith) conflicts with the first too, on the row key
// it read.
func TestN160ScanCoveredSerializable(t *testing.T) {
	cases := []struct {
		name     string
		covered  bool
		write    func(e *Engine) error
		conflict bool
	}{
		{"score of a scanned row", true, func(e *Engine) error {
			_, err := e.Update("users", []any{150}, map[string]any{"score": 99})
			return err
		}, false},
		{"score, row-fetching scan", false, func(e *Engine) error {
			_, err := e.Update("users", []any{150}, map[string]any{"score": 99})
			return err
		}, true},
		{"team of a scanned row", true, func(e *Engine) error {
			_, err := e.Update("users", []any{150}, map[string]any{"team": "green"})
			return err
		}, true},
		{"a new row in the range", true, func(e *Engine) error {
			return e.Insert("users", 9000, "red", 0)
		}, true},
		{"a row outside the range", true, func(e *Engine) error {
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
			// select team from users where team = 'red' order by team desc
			o := ScanOptions{Index: "by_team", From: []any{"red"}, To: []any{"red"}, ToIncl: true, Reverse: true,
				Cols: []bool{false, true, false}, MaskKey: true}
			seq := tx.ScanWith("users", o)
			if c.covered {
				seq = tx.ScanCovered("users", o)
			}
			n := 0
			for _, err := range seq {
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

// TestN160ScanCoveredCorruptReverse: a covered reverse scan walks each
// entry's pk to its end as the forward one does
// (TestN158IndexOnlyCorruptEntries), so a corrupt entry fails it.
func TestN160ScanCoveredCorruptReverse(t *testing.T) {
	e := openEngine(t, filepath.Join(t.TempDir(), "db"))
	defer e.Close()
	desc, err := e.CreateTable("t", []Column{{Name: "id", Type: TInt}, {Name: "k", Type: TInt}}, "id")
	if err != nil {
		t.Fatal(err)
	}
	byK, err := e.CreateIndex("t", "by_k", false, "k")
	if err != nil {
		t.Fatal(err)
	}
	if err := e.Insert("t", int64(1), int64(10)); err != nil {
		t.Fatal(err)
	}
	// k 11 with a pk of two elements, one too many.
	rk, err := tuple.Append(indexPrefix(desc.ID, byK.ID), int64(11), int64(1), int64(99))
	if err != nil {
		t.Fatal(err)
	}
	setRaw(t, e, string(rk), []byte{})
	var got error
	_ = e.ReadTxn(func(tx *Txn) error {
		for _, err := range tx.ScanCovered("t", ScanOptions{Index: "by_k", Reverse: true, Cols: []bool{false, true}, MaskKey: true}) {
			if err != nil {
				got = err
				break
			}
		}
		return nil
	})
	if got == nil || !strings.Contains(got.Error(), "wrong arity") {
		t.Fatalf("scan error %v, want the wrong arity", got)
	}
}

// TestN160ScanCoveredStop: a consumer that stops early stops the scan,
// in either direction, and a primary-key ScanCovered is ScanWith's.
func TestN160ScanCoveredStop(t *testing.T) {
	e := openAnyOrderTable(t, 1000)
	for _, o := range []ScanOptions{
		{Index: "by_k", Cols: mask("k"), MaskKey: true},
		{Index: "by_k", Reverse: true, Cols: mask("k"), MaskKey: true},
		{Cols: mask("id"), MaskKey: true},
	} {
		for _, stopAt := range []int{1, 2, 50} {
			n := 0
			var last any
			err := e.ReadTxn(func(tx *Txn) error {
				for row, err := range tx.ScanCovered("t", o) {
					if err != nil {
						return err
					}
					last = row.Vals[2]
					if o.Index == "" {
						last = row.Vals[0]
					}
					if n++; n == stopAt {
						break
					}
				}
				return nil
			})
			if err != nil || n != stopAt {
				t.Fatalf("%+v stop at %d: %d rows, %v", o, stopAt, n, err)
			}
			// k and id run 0..999, so the stopAt-th row in either
			// direction is known.
			want := int64(stopAt - 1)
			if o.Reverse {
				want = int64(1000 - stopAt)
			}
			if last != want {
				t.Fatalf("%+v stop at %d: last row %v, want %d", o, stopAt, last, want)
			}
		}
	}
}
