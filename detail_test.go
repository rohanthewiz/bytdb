package bytdb

// N-073: integrity violations' DETAIL text. The wire-level expectations
// (Postgres 16's output for the same statements) are in
// pgwire/error_fields_test.go; these pin the renderer's edges and the
// engine's ordering.

import (
	"errors"
	"math"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/rohanthewiz/serr"
)

func detailOf(err error) string {
	flds := serr.SErrFromErr(err).UserFields()
	for i := 0; i+1 < len(flds); i += 2 {
		if flds[i] == "detail" {
			return flds[i+1]
		}
	}
	return ""
}

func TestValueOutText(t *testing.T) {
	uuid, _ := ParseUUID("a0eebc99-9c0b-4ef8-bb6d-6bb9bd380a11")
	dec, _ := ParseDecimal("1.50")
	iv, _ := ParseInterval("-1 day 02:00")
	for _, c := range []struct {
		v    any
		t    ColType
		want string
	}{
		{nil, TInt, "null"},
		{true, TBool, "t"},
		{false, TBool, "f"},
		{int64(-7), TInt, "-7"},
		{int64(0), TTimestamp, "1970-01-01 00:00:00+00"},
		{int64(19782), TDate, "2024-02-29"},
		{int64(150), TMoney, "$1.50"},
		{1.5, TFloat, "1.5"},
		{math.NaN(), TFloat, "NaN"},
		{"it's", TString, "it's"},
		{"0101", TBit, "0101"},
		{CIText("MiXed"), TCIText, "MiXed"},
		{[]byte{1, 0xff}, TBytes, `\x01ff`},
		{uuid, TUUID, "a0eebc99-9c0b-4ef8-bb6d-6bb9bd380a11"},
		{dec, TNumeric, "1.50"},
		{iv, TInterval, "-1 days +02:00:00"},
		// jsonb prints as jsonb_out does, not as stored (N-098).
		{`{"a":1,"bb":[1e3]}`, TJSONB, `{"a": 1, "bb": [1000]}`},
		// A Go type the column type doesn't explain still renders.
		{int32(5), TString, "5"},
	} {
		if got := ValueOutText(c.v, c.t); got != c.want {
			t.Errorf("ValueOutText(%v, %s) = %q, want %q", c.v, c.t, got, c.want)
		}
	}
}

// TestFailingRowClip: a value of exactly 64 bytes prints whole, one
// byte more is cut at 64 with "...", and a multi-byte character the
// limit would split is left out whole.
func TestFailingRowClip(t *testing.T) {
	desc := &TableDesc{Name: "t", Columns: []Column{{Name: "a", Type: TString}, {Name: "b", Type: TString}}}
	z64 := strings.Repeat("z", 64)
	for _, c := range []struct {
		v, want string
	}{
		{z64, z64},
		{z64 + "z", z64 + "..."},
		{strings.Repeat("z", 63) + "é", strings.Repeat("z", 63) + "..."}, // é would end at byte 65
		{strings.Repeat("z", 62) + "é", strings.Repeat("z", 62) + "é"},   // ends exactly at 64
		{strings.Repeat("z", 61) + "😀x", strings.Repeat("z", 61) + "..."},
	} {
		got := FailingRowDetail(desc, []any{c.v, nil})
		if want := "Failing row contains (" + c.want + ", null)."; got != want {
			t.Errorf("%q:\n got %q\nwant %q", c.v, got, want)
		}
	}
}

func TestViolationDetails(t *testing.T) {
	e := openEngine(t, filepath.Join(t.TempDir(), "d.db"))
	defer e.Close()
	if _, err := e.CreateTable("t", []Column{
		{Name: "id", Type: TInt}, {Name: "a", Type: TString, NotNull: true},
		{Name: "b", Type: TBool, NotNull: true}, {Name: "d", Type: TDate},
	}, "id"); err != nil {
		t.Fatal(err)
	}
	if _, err := e.CreateIndex("t", "t_a_key", true, "a"); err != nil {
		t.Fatal(err)
	}
	if err := e.Insert("t", 1, "x", true, int64(19782)); err != nil {
		t.Fatal(err)
	}

	err := e.Insert("t", 1, "y", false, nil)
	if !errors.Is(err, ErrDuplicateKey) || detailOf(err) != "Key (id)=(1) already exists." {
		t.Errorf("pk: %v / %q", err, detailOf(err))
	}
	err = e.Insert("t", 2, "x", false, nil)
	if !errors.Is(err, ErrUniqueViolation) || detailOf(err) != "Key (a)=(x) already exists." {
		t.Errorf("unique: %v / %q", err, detailOf(err))
	}
	// The whole row is formed before NOT NULL is checked: the detail
	// shows every value, and a bad value later in the row is reported
	// ahead of a missing one earlier, as Postgres orders them.
	err = e.Insert("t", 2, nil, true, int64(0))
	if !errors.Is(err, ErrNotNull) || detailOf(err) != "Failing row contains (2, null, t, 1970-01-01)." {
		t.Errorf("not null: %v / %q", err, detailOf(err))
	}
	if err := e.Insert("t", 2, nil, "not a bool", nil); err == nil || errors.Is(err, ErrNotNull) {
		t.Errorf("a bad value should outrank a NULL before it: %v", err)
	}
	// An UPDATE nulling two NOT NULL columns names the first in column
	// order, every time (SET is a map), with the new row as detail.
	for range 20 {
		_, err := e.Update("t", []any{1}, map[string]any{"b": nil, "a": nil})
		if !errors.Is(err, ErrNotNull) || !strings.Contains(err.Error(), `column "a"`) ||
			detailOf(err) != "Failing row contains (1, null, null, 2024-02-29)." {
			t.Fatalf("update: %v / %q", err, detailOf(err))
		}
	}
	// An UPDATE onto another row's key or unique value names it.
	if err := e.Insert("t", 2, "y", false, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := e.Update("t", []any{2}, map[string]any{"a": "x"}); detailOf(err) != "Key (a)=(x) already exists." {
		t.Errorf("update unique: %v / %q", err, detailOf(err))
	}
	if _, err := e.Update("t", []any{2}, map[string]any{"id": 1}); detailOf(err) != "Key (id)=(1) already exists." {
		t.Errorf("update pk: %v / %q", err, detailOf(err))
	}
	// A unique build over duplicates is Postgres's "could not create
	// unique index", a unique violation naming the key.
	if err := e.Insert("t", 3, "z", false, int64(19782)); err != nil {
		t.Fatal(err)
	}
	_, err = e.CreateIndex("t", "t_d_key", true, "d")
	if !errors.Is(err, ErrUniqueViolation) || !strings.Contains(err.Error(), `could not create unique index "t_d_key"`) ||
		detailOf(err) != "Key (d)=(2024-02-29) is duplicated." {
		t.Errorf("unique build: %v / %q", err, detailOf(err))
	}
	if got := slices.Collect(func(yield func(string) bool) {
		for _, ix := range e.Table("t").Indexes {
			if !yield(ix.Name) {
				return
			}
		}
	}); slices.Contains(got, "t_d_key") {
		t.Errorf("failed unique build left an index: %v", got)
	}
}
