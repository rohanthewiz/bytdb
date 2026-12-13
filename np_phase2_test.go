package bytdb

// Regression tests for the engine-level parts of neon-relia-perf Phase
// 2: NP-13 (*big.Int numeric input), NP-14 (bit helpers), NP-15
// (failing-row detail, interval parsing), NP-17 (NormalizeValue) and
// NP-19 (index backfill duplicate naming).

import (
	"database/sql"
	"math"
	"math/big"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/rohanthewiz/bytdb/interval"
)

// TestNP13BigIntDigitLimit: a *big.Int past MaxIntDigits committed and
// then failed to decode on every read; it must be refused on write.
func TestNP13BigIntDigitLimit(t *testing.T) {
	e, err := Open(filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer e.Close()
	if _, err := e.CreateTable("n", []Column{{Name: "id", Type: TInt}, {Name: "v", Type: TNumeric}}, "id"); err != nil {
		t.Fatal(err)
	}
	huge := new(big.Int).Exp(big.NewInt(10), big.NewInt(140_000), nil)
	if err := e.Insert("n", int64(1), huge); err == nil {
		t.Fatal("inserted a 140,001-digit numeric")
	}
	ok := new(big.Int).Exp(big.NewInt(10), big.NewInt(1000), nil)
	if err := e.Insert("n", int64(2), ok); err != nil {
		t.Fatalf("1e1000: %v", err)
	}
}

// TestNP14BitHelpers: BitsShift(MinInt64) and IntToBits(n <= 0)
// panicked; IntToBits/FitBits never exceed MaxBitLen.
func TestNP14BitHelpers(t *testing.T) {
	for _, n := range []int64{math.MinInt64, math.MaxInt64, -4, 4, 100} {
		for _, left := range []bool{true, false} {
			if got := BitsShift("1010", n, left); got != "0000" {
				t.Errorf("BitsShift(1010, %d, %v) = %s", n, left, got)
			}
		}
	}
	if got := BitsShift("1010", -1, true); got != "0101" {
		t.Errorf("1010 << -1 = %s", got)
	}
	if got := IntToBits(5, -1); got != "" {
		t.Errorf("IntToBits(5, -1) = %q", got)
	}
	if got := IntToBits(5, 0); got != "" {
		t.Errorf("IntToBits(5, 0) = %q", got)
	}
	if got := IntToBits(5, 4); got != "0101" {
		t.Errorf("IntToBits(5, 4) = %q", got)
	}
	if err := CheckBitLen(MaxBitLen+1, "bit"); err == nil {
		t.Error("CheckBitLen accepted MaxBitLen+1")
	}
}

// TestNP15FailingRowDetailBytea: a large bytea was hex-encoded whole
// before being clipped to 64 bytes.
func TestNP15FailingRowDetailBytea(t *testing.T) {
	desc := &TableDesc{Name: "t", Columns: []Column{{Name: "id", Type: TInt}, {Name: "b", Type: TBytes}}}
	big := make([]byte, 32<<20)
	for i := range big {
		big[i] = byte(i)
	}
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	got := FailingRowDetail(desc, []any{int64(1), big})
	runtime.ReadMemStats(&after)
	if alloc := after.TotalAlloc - before.TotalAlloc; alloc > 1<<20 {
		t.Errorf("FailingRowDetail allocated %d bytes for a 32 MiB bytea", alloc)
	}
	full := ValueOutText(big[:40], TBytes)
	want := "Failing row contains (1, " + full[:detailFieldMax] + "...)."
	if got != want {
		t.Errorf("detail = %q\nwant     %q", got, want)
	}
}

// TestNP15IntervalISOLinear: the ISO 8601 parser lowered the whole
// remaining input once per field: quadratic.
func TestNP15IntervalISOLinear(t *testing.T) {
	start := time.Now()
	_, _ = interval.Parse("P" + strings.Repeat("1D", 100_000))
	if el := time.Since(start); el > 2*time.Second {
		t.Errorf("parsing a 200 KB ISO interval took %v", el)
	}
}

// TestNP17NormalizeValueNilAndCycles: a typed nil Valuer panicked; a
// self-referencing pointer overflowed the stack.
func TestNP17NormalizeValueNilAndCycles(t *testing.T) {
	v, err := NormalizeValue((*sql.NullString)(nil))
	if err != nil || v != nil {
		t.Errorf("(*sql.NullString)(nil) = %v, %v; want nil, nil", v, err)
	}
	v, err = NormalizeValue(&sql.NullString{String: "x", Valid: true})
	if err != nil || v != "x" {
		t.Errorf("&NullString{x} = %v, %v", v, err)
	}
	var p any
	p = &p
	if _, err := NormalizeValue(p); err == nil {
		t.Error("self-referencing pointer normalized")
	}
	n := int64(7)
	pp := &n
	if v, err := NormalizeValue(&pp); err != nil || v != int64(7) {
		t.Errorf("**int64 = %v, %v", v, err)
	}
}

// TestNP19UniqueIndexDuplicateNamed: the backfill no longer holds every
// row's values; the duplicate is still named from the re-read row.
func TestNP19UniqueIndexDuplicateNamed(t *testing.T) {
	e, err := Open(filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer e.Close()
	if _, err := e.CreateTable("u", []Column{{Name: "id", Type: TInt}, {Name: "email", Type: TString}}, "id"); err != nil {
		t.Fatal(err)
	}
	for i, s := range []string{"a@x", "b@x", "a@x"} {
		if err := e.Insert("u", int64(i), s); err != nil {
			t.Fatal(err)
		}
	}
	_, err = e.CreateIndexSpec("u", IndexSpec{Name: "u_email", Unique: true, Cols: []IndexCol{{Name: "email"}}})
	if err == nil || detailOf(err) != "Key (email)=(a@x) is duplicated." {
		t.Errorf("duplicate build err = %v, want the key named", err)
	}
	if _, err := e.CreateIndexSpec("u", IndexSpec{Name: "u_id_email", Unique: true, Cols: []IndexCol{{Name: "id"}, {Name: "email"}}}); err != nil {
		t.Errorf("unique (id, email): %v", err)
	}
}
