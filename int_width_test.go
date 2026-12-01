package bytdb

// N-072: an int column's declared width (Column.IntBytes). Values stay
// int64 everywhere; the width bounds writes (22003 wording) and
// survives a reopen, and ALTER COLUMN TYPE between widths rewrites
// nothing: widening publishes the descriptor, narrowing checks rows.

import (
	"math"
	"path/filepath"
	"testing"
)

func widthTable(t *testing.T, e *Engine) {
	t.Helper()
	if _, err := e.CreateTable("w", []Column{
		{Name: "id", Type: TInt},
		{Name: "i4", Type: TInt, IntBytes: 4},
		{Name: "i2", Type: TInt, IntBytes: 2},
		{Name: "i8", Type: TInt},
	}, "id"); err != nil {
		t.Fatal(err)
	}
}

func TestIntWidthBoundsWrites(t *testing.T) {
	path := filepath.Join(t.TempDir(), "w.db")
	e := openEngine(t, path)
	widthTable(t, e)

	// The edges of each width fit; NULL is no value to bound.
	ok := [][]any{
		{1, math.MaxInt32, math.MaxInt16, math.MaxInt64},
		{2, math.MinInt32, math.MinInt16, math.MinInt64},
		{3, nil, nil, nil},
		{4, int32(7), int8(-3), uint16(9)}, // narrow Go integers normalize first
	}
	for _, r := range ok {
		if err := e.Insert("w", r...); err != nil {
			t.Fatalf("insert %v: %v", r, err)
		}
	}
	for _, c := range []struct {
		row  []any
		want string
	}{
		{[]any{10, int64(math.MaxInt32) + 1, 0, 0}, "integer out of range"},
		{[]any{11, int64(math.MinInt32) - 1, 0, 0}, "integer out of range"},
		{[]any{12, 0, math.MaxInt16 + 1, 0}, "smallint out of range"},
		{[]any{13, 0, math.MinInt16 - 1, 0}, "smallint out of range"},
	} {
		wantErr(t, e.Insert("w", c.row...), c.want)
	}
	// Update goes through the same check, and a failed one changes
	// nothing.
	_, err := e.Update("w", []any{1}, map[string]any{"i2": 40000})
	wantErr(t, err, "smallint out of range")
	if _, err := e.Update("w", []any{1}, map[string]any{"i4": -5, "i2": 5}); err != nil {
		t.Fatal(err)
	}

	// The width is in the descriptor, so it outlives the engine.
	e.Close()
	e = openEngine(t, path)
	defer e.Close()
	desc := e.Table("w")
	if got := []int{desc.Columns[1].IntBytes, desc.Columns[2].IntBytes, desc.Columns[3].IntBytes}; got[0] != 4 || got[1] != 2 || got[2] != 0 {
		t.Fatalf("widths after reopen: %v", got)
	}
	wantErr(t, e.Insert("w", 20, int64(math.MaxInt32)+1, 0, 0), "integer out of range")
	if got := scanCol(t, e, "w", "i4"); len(got) != 4 || got[0] != int64(-5) {
		t.Fatalf("i4 after reopen: %v", got)
	}
}

func TestIntWidthValidation(t *testing.T) {
	e := openEngine(t, filepath.Join(t.TempDir(), "v.db"))
	defer e.Close()
	_, err := e.CreateTable("a", []Column{{Name: "id", Type: TInt}, {Name: "s", Type: TString, IntBytes: 4}}, "id")
	wantErr(t, err, "an integer width is only valid on int columns")
	for _, b := range []int{1, 3, 8, -4} {
		_, err := e.CreateTable("b", []Column{{Name: "id", Type: TInt, IntBytes: b}}, "id")
		wantErr(t, err, "IntBytes must be 2 (smallint), 4 (integer) or 0 (bigint)")
	}
	if _, err := e.CreateTable("c", []Column{{Name: "id", Type: TInt}}, "id"); err != nil {
		t.Fatal(err)
	}
	if err := e.AddColumn("c", Column{Name: "n", Type: TInt, IntBytes: 2}); err != nil {
		t.Fatal(err)
	}
	wantErr(t, e.Insert("c", 1, 99999), "smallint out of range")
	wantErr(t, e.AddColumn("c", Column{Name: "m", Type: TFloat, IntBytes: 2}), "only valid on int columns")
}

// TestAlterIntWidth: a width-only ALTER COLUMN TYPE writes no rows, a
// narrowing one refuses a row outside the new range and leaves the
// table as it was, and the width can change on a foreign-key column.
func TestAlterIntWidth(t *testing.T) {
	e := openEngine(t, filepath.Join(t.TempDir(), "a.db"))
	defer e.Close()
	widthTable(t, e)
	if _, err := e.CreateIndex("w", "w_i4", false, "i4"); err != nil {
		t.Fatal(err)
	}
	for i := range 500 {
		if err := e.Insert("w", i, i, i%100, int64(i)<<40); err != nil {
			t.Fatal(err)
		}
	}
	logGrowth := func(f func() error) (int64, error) {
		before := e.Stats().LogBytes
		err := f()
		return e.Stats().LogBytes - before, err
	}
	alter := func(col string, b int) func() error {
		return func() error { return e.AlterColumnType("w", col, ColumnTypeChange{Type: TInt, IntBytes: b}) }
	}
	// Widen i4 to bigint, then narrow it back: neither rewrites.
	for _, b := range []int{0, 4, 2} {
		n, err := logGrowth(alter("i4", b)) // i4 holds 0..499: every step fits
		if err != nil {
			t.Fatalf("i4 to %d bytes: %v", b, err)
		}
		if n > 4096 {
			t.Errorf("i4 to %d bytes: log grew %d bytes; a width change should not rewrite", b, n)
		}
		if got := e.Table("w").Columns[1].IntBytes; got != b {
			t.Fatalf("i4 width = %d, want %d", got, b)
		}
	}
	// i4 is now smallint: a value past it is refused on write.
	wantErr(t, e.Insert("w", 1000, 40000, 0, 0), "smallint out of range")

	// Narrowing i8, whose values are past int4, fails and changes
	// nothing.
	n, err := logGrowth(alter("i8", 4))
	wantErr(t, err, "integer out of range")
	if n > 4096 {
		t.Errorf("failed narrowing grew the log by %d bytes", n)
	}
	if got := e.Table("w").Columns[3].IntBytes; got != 0 {
		t.Fatalf("i8 width after a failed narrowing = %d", got)
	}
	if got := scanCol(t, e, "w", "i8"); len(got) != 500 || got[1] != int64(1)<<40 {
		t.Fatalf("i8 after a failed narrowing: %d rows, %v", len(got), got[1])
	}

	// A width change on a foreign-key column is allowed; a real type
	// change still isn't.
	if _, err := e.CreateTable("p", []Column{{Name: "id", Type: TInt, IntBytes: 4}}, "id"); err != nil {
		t.Fatal(err)
	}
	if _, err := e.CreateTable("ch", []Column{{Name: "id", Type: TInt}, {Name: "pid", Type: TInt, IntBytes: 4}}, "id"); err != nil {
		t.Fatal(err)
	}
	if err := e.AddForeignKey("ch", FKDesc{Name: "ch_pid_fkey", Cols: []int{1}, RefTable: "p", RefCols: []string{"id"}}, true); err != nil {
		t.Fatal(err)
	}
	if err := e.AlterColumnType("ch", "pid", ColumnTypeChange{Type: TInt}); err != nil {
		t.Fatalf("widen an FK column: %v", err)
	}
	if err := e.AlterColumnType("p", "id", ColumnTypeChange{Type: TInt, IntBytes: 2}); err != nil {
		t.Fatalf("narrow a referenced column: %v", err)
	}
	if err := e.AlterColumnType("ch", "pid", ColumnTypeChange{Type: TString}); err == nil {
		t.Fatal("a real type change on an FK column was accepted")
	}
}
