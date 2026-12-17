package bytdb

// Regression tests for neon-relia-perf Phase 5 (core engine and tuple
// hot-path performance). Each change there is a pure speed-up, so the
// tests pin two things: that results are exactly what the slower code
// produced, and that the allocations the change removed stay removed.

import (
	"bytes"
	"errors"
	"fmt"
	"math"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/rohanthewiz/btypedb"
	"github.com/rohanthewiz/bytdb/decimal"
	"github.com/rohanthewiz/bytdb/tuple"
	"github.com/rohanthewiz/serr"
)

// TestIndexPrefixLen pins indexPrefixLen to what appendIndexPrefix
// actually writes, for IDs at both ends of the range: rowFromIndexEntry
// steps over an entry's header by this length instead of decoding it.
func TestIndexPrefixLen(t *testing.T) {
	for _, ids := range [][2]uint64{{0, 0}, {1, primaryIndexID}, {sysDescTableID, 7}, {math.MaxInt64, math.MaxInt64}} {
		if got := len(indexPrefix(ids[0], ids[1])); got != indexPrefixLen {
			t.Fatalf("indexPrefix(%d, %d) is %d bytes, indexPrefixLen says %d", ids[0], ids[1], got, indexPrefixLen)
		}
		if got := len(appendIndexPrefix(nil, ids[0], ids[1])); got != indexPrefixLen {
			t.Fatalf("appendIndexPrefix(%d, %d) is %d bytes, indexPrefixLen says %d", ids[0], ids[1], got, indexPrefixLen)
		}
	}
}

// TestNP37IndexScanEveryPKType: an index entry resolves to its row for
// every primary-key type, through ascending, descending, mixed-direction
// and unique indexes, in both entry forms (a unique index's entry for a
// NULL key is pk-suffixed, not unique-form). NP-37 builds the row key
// from the entry's raw pk bytes instead of decoding and re-encoding
// them, which is only right if the two encodings agree byte for byte —
// most interestingly for the types whose key form differs from their
// stored form (numeric's dropped scale, interval's span, citext's fold,
// jsonb's number spelling). A mismatch would surface as "index entry
// points at a missing row", or as a different row than the primary scan
// returns.
func TestNP37IndexScanEveryPKType(t *testing.T) {
	cases := []struct {
		name string
		typ  ColType
		pks  []any
	}{
		{"int", TInt, []any{int64(-5), int64(0), int64(300), int64(1) << 40}},
		{"text", TString, []any{"", "a", "a\x00b", "zz"}},
		{"bytes", TBytes, []any{[]byte{}, []byte{0}, []byte{0, 0xFF}, []byte("k")}},
		{"float", TFloat, []any{-2.5, 0.0, 3.25, math.Inf(1)}},
		{"numeric", TNumeric, []any{"1.50", "-0.001", "1e20", "0"}},
		{"interval", TInterval, []any{"1 mon", "1 day 02:00:00", "-3 hours", "0"}},
		{"citext", TCIText, []any{"Alpha", "beta", "GAMMA", ""}},
		{"jsonb", TJSONB, []any{`{"a":1.50}`, `[1e3]`, `"x"`, `null`}},
		{"uuid", TUUID, []any{"00000000-0000-4000-8000-000000000001", "ffffffff-0000-4000-8000-000000000000"}},
		{"timestamp", TTimestamp, []any{"2026-12-13 10:00:00", "1999-01-01 00:00:00.5"}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			e := openEngine(t, filepath.Join(t.TempDir(), "db"))
			defer e.Close()
			cols := []Column{{Name: "pk", Type: c.typ}, {Name: "k", Type: TInt}, {Name: "u", Type: TInt}, {Name: "v", Type: TString}}
			if _, err := e.CreateTable("t", cols, "pk"); err != nil {
				t.Fatal(err)
			}
			for i, pk := range c.pks {
				var u any = int64(100 - i)
				if i == 0 {
					u = nil // the unique index's pk-suffixed form
				}
				if err := e.Insert("t", pk, int64(i%2), u, fmt.Sprintf("v%d", i)); err != nil {
					t.Fatalf("insert %v: %v", pk, err)
				}
			}
			ixs := []IndexSpec{
				{Name: "by_k", Cols: []IndexCol{{Name: "k"}}},
				{Name: "by_kd", Cols: []IndexCol{{Name: "k", Desc: true}}},
				{Name: "by_k_vd", Cols: []IndexCol{{Name: "k"}, {Name: "v", Desc: true}}},
				{Name: "by_u", Cols: []IndexCol{{Name: "u"}}, Unique: true},
				{Name: "by_v", Cols: []IndexCol{{Name: "v"}}, Unique: true},
			}
			for _, spec := range ixs {
				if _, err := e.CreateIndexSpec("t", spec); err != nil {
					t.Fatalf("create %s: %v", spec.Name, err)
				}
			}
			// The primary scan is the reference: v is unique, so it keys
			// each row.
			want := map[string][]any{}
			for row, err := range e.Scan("t") {
				if err != nil {
					t.Fatal(err)
				}
				want[row.Vals[3].(string)] = row.Vals
			}
			if len(want) != len(c.pks) {
				t.Fatalf("primary scan returned %d rows, want %d", len(want), len(c.pks))
			}
			for _, spec := range ixs {
				for _, rev := range []bool{false, true} {
					seen := 0
					rows := e.ScanIndex("t", spec.Name, nil, nil)
					if rev {
						rows = e.ScanIndexRev("t", spec.Name, nil, nil, false)
					}
					for row, err := range rows {
						if err != nil {
							t.Fatalf("%s (rev=%v): %v", spec.Name, rev, err)
						}
						ref, ok := want[row.Vals[3].(string)]
						if !ok || !reflect.DeepEqual(row.Vals, ref) {
							t.Fatalf("%s (rev=%v) returned %#v, primary scan has %#v", spec.Name, rev, row.Vals, ref)
						}
						seen++
					}
					if seen != len(c.pks) {
						t.Fatalf("%s (rev=%v) returned %d rows, want %d", spec.Name, rev, seen, len(c.pks))
					}
				}
			}
		})
	}
}

// TestNP37IndexScanCompositePK: a multi-column primary key (text, int)
// is copied as one run of elements, and both entry forms carry all of
// it.
func TestNP37IndexScanCompositePK(t *testing.T) {
	e := openEngine(t, filepath.Join(t.TempDir(), "db"))
	defer e.Close()
	cols := []Column{{Name: "a", Type: TString}, {Name: "b", Type: TInt}, {Name: "k", Type: TInt}}
	if _, err := e.CreateTable("t", cols, "a", "b"); err != nil {
		t.Fatal(err)
	}
	for i := range 6 {
		if err := e.Insert("t", fmt.Sprintf("a%d", i%2), int64(1000+i), int64(i)); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := e.CreateIndex("t", "by_k", false, "k"); err != nil {
		t.Fatal(err)
	}
	if _, err := e.CreateIndex("t", "by_k_u", true, "k"); err != nil {
		t.Fatal(err)
	}
	for _, index := range []string{"by_k", "by_k_u"} {
		var got []string
		for row, err := range e.ScanIndex("t", index, nil, nil) {
			if err != nil {
				t.Fatalf("%s: %v", index, err)
			}
			got = append(got, fmt.Sprint(row.Vals))
		}
		want := "[a0 1000 0]|[a1 1001 1]|[a0 1002 2]|[a1 1003 3]|[a0 1004 4]|[a1 1005 5]"
		if strings.Join(got, "|") != want {
			t.Fatalf("%s rows:\n got %s\nwant %s", index, strings.Join(got, "|"), want)
		}
	}
}

// TestNP37CorruptIndexEntries: entries whose primary key is malformed,
// short, or long still fail the scan with the errors the decoding path
// gave (the codec's own message for a malformed element, an arity error
// otherwise), now that the pk is only walked (SkipOne/Skip), never
// decoded;
// and a well-formed entry for a row that is not there is still reported
// as such rather than read as an empty result.
func TestNP37CorruptIndexEntries(t *testing.T) {
	e := openEngine(t, filepath.Join(t.TempDir(), "db"))
	defer e.Close()
	cols := []Column{{Name: "id", Type: TInt}, {Name: "k", Type: TInt}, {Name: "u", Type: TInt}}
	desc, err := e.CreateTable("t", cols, "id")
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
	entry := func(idx *IndexDesc, vals ...any) []byte {
		b, err := tuple.Append(indexPrefix(desc.ID, idx.ID), vals...)
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	cases := []struct {
		name  string
		index *IndexDesc
		bound int64 // the planted entry's indexed value, scanned alone
		key   []byte
		val   []byte
		want  string
	}{
		{"pk too long", byK, 11, entry(byK, int64(11), int64(1), int64(99)), []byte{}, "wrong arity"},
		{"unique form, empty pk", byU, 21, entry(byU, int64(21)), []byte{}, "wrong arity"},
		{"unique form, pk too long", byU, 22, entry(byU, int64(22)), entry(byU, int64(1), int64(2))[indexPrefixLen:], "wrong arity"},
		{"malformed pk element", byK, 12, append(entry(byK, int64(12)), 0x04, 0x01), []byte{}, "truncated"},
		{"malformed unique-form pk", byU, 23, entry(byU, int64(23)), []byte{0x07, 'x'}, "unterminated"},
		{"missing row", byK, 13, entry(byK, int64(13), int64(777)), []byte{}, "missing row"},
	}
	for _, c := range cases {
		setRaw(t, e, string(c.key), c.val)
		var got error
		for _, err := range e.ScanIndex("t", c.index.Name, []any{c.bound}, []any{c.bound + 1}) {
			if err != nil {
				got = err
				break
			}
		}
		if got == nil || !strings.Contains(got.Error(), c.want) {
			t.Fatalf("%s: scan error %v, want one containing %q", c.name, got, c.want)
		}
	}
	// The real entries still resolve.
	for _, index := range []string{"by_k", "by_u"} {
		n := 0
		bound := []any{int64(10)}
		if index == "by_u" {
			bound = []any{int64(20)}
		}
		for row, err := range e.ScanIndex("t", index, bound, []any{bound[0].(int64) + 1}) {
			if err != nil {
				t.Fatalf("%s: %v", index, err)
			}
			if row.Vals[0] != int64(1) {
				t.Fatalf("%s resolved to %v", index, row.Vals)
			}
			n++
		}
		if n != 1 {
			t.Fatalf("%s returned %d rows, want 1", index, n)
		}
	}
}

// TestNP37IndexEntryAllocs: resolving an index entry costs no
// allocation on top of fetching and decoding the row itself (N-128;
// NP-37 left one, the row key string). Before NP-37 it cost about
// four more — the entry's
// []byte copy, the decoded pk slice, the boxed pk value, and the
// re-encoded key — for every row any index scan returned. The pk is
// above 255 so a boxed int64 would allocate, as it does in practice.
func TestNP37IndexEntryAllocs(t *testing.T) {
	e := openEngine(t, filepath.Join(t.TempDir(), "db"))
	defer e.Close()
	cols := []Column{{Name: "id", Type: TInt}, {Name: "k", Type: TInt}, {Name: "u", Type: TInt}, {Name: "s", Type: TString}}
	if _, err := e.CreateTable("t", cols, "id"); err != nil {
		t.Fatal(err)
	}
	if err := e.Insert("t", int64(1000), int64(5), int64(7), "a text index value of some length"); err != nil {
		t.Fatal(err)
	}
	for _, spec := range []IndexSpec{
		{Name: "by_k", Cols: []IndexCol{{Name: "k"}}},
		{Name: "by_kd", Cols: []IndexCol{{Name: "k", Desc: true}}},
		{Name: "by_u", Cols: []IndexCol{{Name: "u"}}, Unique: true},
		{Name: "by_s", Cols: []IndexCol{{Name: "s"}}},
	} {
		if _, err := e.CreateIndexSpec("t", spec); err != nil {
			t.Fatal(err)
		}
	}
	tx, err := e.readSnapshot()
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	desc, err := tx.desc("t")
	if err != nil {
		t.Fatal(err)
	}
	rk, err := rowKey(desc, []any{int64(1000)})
	if err != nil {
		t.Fatal(err)
	}
	// A narrow read that keeps the key: the internal mask covers key
	// columns too since NP-38, and this is the mask ScanWith builds for
	// Cols {s} without MaskKey.
	need := []bool{true, false, false, true}
	// The row fetch and decode every index scan pays regardless.
	base := testing.AllocsPerRun(100, func() {
		rv, _ := tx.tx.Get(rk)
		decodeRowCols(desc, rk, rv, need) //nolint:errcheck
	})
	for _, name := range []string{"by_k", "by_kd", "by_u", "by_s"} {
		idx := desc.Index(name)
		var key string
		var val []byte
		for k, v := range tx.tx.Ascend(string(indexPrefix(desc.ID, idx.ID))) {
			key, val = k, v
			break
		}
		// The scan's row-key buffer, reused from entry to entry as
		// scanIndexRows reuses it.
		var rkBuf []byte
		row, err := rowFromIndexEntry(tx.tx, desc, idx, key, val, need, nil, &rkBuf)
		if err != nil || row.Vals[0] != int64(1000) {
			t.Fatalf("%s: resolved to %v, %v", name, row.Vals, err)
		}
		got := testing.AllocsPerRun(100, func() {
			rowFromIndexEntry(tx.tx, desc, idx, key, val, need, nil, &rkBuf) //nolint:errcheck
		})
		// N-128: the row-key string, the one allocation NP-37 left,
		// is gone too outside serializable mode (the row key is
		// borrowed from the reused buffer for the lookup).
		if got > base {
			t.Fatalf("%s: resolving an entry allocates %v times, the row alone %v; want no more", name, got, base)
		}
	}
}

// TestNP38CoerceKeepsCallerBox: a value that already has its column's
// canonical Go type comes back from coerce as the very interface it
// went in as — no allocation. Re-boxing the typed variable a type switch
// extracted cost an allocation per int64 above 255, string, []byte,
// Interval and Decimal on every key lookup and written column.
func TestNP38CoerceKeepsCallerBox(t *testing.T) {
	cases := []struct {
		typ ColType
		v   any
	}{
		{TBool, true},
		{TInt, int64(100000)},
		{TFloat, 2.5},
		{TString, "some text"},
		{TBytes, []byte("raw")},
		{TTimestamp, int64(1_700_000_000_000_000)},
		{TDate, int64(20000)},
		{TUUID, make([]byte, 16)},
		{TCIText, CIText("MiXeD")},
		{TMoney, int64(12345)},
		{TInterval, Interval{Months: 1, Days: 2, Micros: 3}},
		{TNumeric, decimal.MustParse("12.50")},
	}
	for _, c := range cases {
		got, err := coerce(c.v, c.typ)
		if err != nil || !reflect.DeepEqual(got, c.v) {
			t.Fatalf("coerce(%#v, %s) = %#v, %v", c.v, c.typ, got, err)
		}
		if n := testing.AllocsPerRun(50, func() { coerce(c.v, c.typ) }); n != 0 { //nolint:errcheck
			t.Fatalf("coerce(%T, %s) allocated %v times per run", c.v, c.typ, n)
		}
	}
	// A value that needs converting still converts.
	if got, err := coerce(int32(7), TInt); err != nil || got != int64(7) {
		t.Fatalf("coerce(int32(7), TInt) = %#v, %v", got, err)
	}
	if got, err := coerce(int64(3), TNumeric); err != nil || got.(Decimal).String() != "3" {
		t.Fatalf("coerce(int64(3), TNumeric) = %#v, %v", got, err)
	}
}

// TestNP38ScanWithKeyContract: ScanOptions.Cols still decodes the key
// whatever the mask says, and ScanOptions.MaskKey is the opt-out that
// lets a scan skip it — through a primary scan, an index scan, a
// composite key whose first column is skipped (the walk must still
// position the second), and a key-lossy numeric key (stored in the value
// too, which must be skipped as well). The caller's mask is never
// written.
func TestNP38ScanWithKeyContract(t *testing.T) {
	e := openEngine(t, filepath.Join(t.TempDir(), "db"))
	defer e.Close()
	if _, err := e.CreateTable("t", []Column{{Name: "id", Type: TInt}, {Name: "a", Type: TInt}, {Name: "b", Type: TString}}, "id"); err != nil {
		t.Fatal(err)
	}
	if _, err := e.CreateTable("c", []Column{{Name: "k1", Type: TString}, {Name: "k2", Type: TInt}, {Name: "a", Type: TInt}}, "k1", "k2"); err != nil {
		t.Fatal(err)
	}
	if _, err := e.CreateTable("n", []Column{{Name: "id", Type: TNumeric}, {Name: "a", Type: TInt}}, "id"); err != nil {
		t.Fatal(err)
	}
	for i := range 3 {
		if err := e.Insert("t", int64(1000+i), int64(i), fmt.Sprint("b", i)); err != nil {
			t.Fatal(err)
		}
		if err := e.Insert("c", fmt.Sprint("key-", i), int64(500+i), int64(i)); err != nil {
			t.Fatal(err)
		}
		if err := e.Insert("n", fmt.Sprintf("%d.50", i), int64(i)); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := e.CreateIndex("t", "t_a", false, "a"); err != nil {
		t.Fatal(err)
	}
	scan := func(table string, o ScanOptions) []string {
		t.Helper()
		var out []string
		err := e.ReadTxn(func(tx *Txn) error {
			for row, err := range tx.ScanWith(table, o) {
				if err != nil {
					return err
				}
				out = append(out, fmt.Sprint(row.Vals))
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	only := []bool{false, true, false}
	for _, index := range []string{"", "t_a"} {
		got := strings.Join(scan("t", ScanOptions{Index: index, Cols: only}), " ")
		if want := "[1000 0 <nil>] [1001 1 <nil>] [1002 2 <nil>]"; got != want {
			t.Fatalf("index %q, Cols without MaskKey: %s, want %s", index, got, want)
		}
		got = strings.Join(scan("t", ScanOptions{Index: index, Cols: only, MaskKey: true}), " ")
		if want := "[<nil> 0 <nil>] [<nil> 1 <nil>] [<nil> 2 <nil>]"; got != want {
			t.Fatalf("index %q, Cols with MaskKey: %s, want %s", index, got, want)
		}
	}
	if fmt.Sprint(only) != "[false true false]" {
		t.Fatalf("ScanWith wrote the caller's mask: %v", only)
	}
	// MaskKey without Cols is a no-op: every column decodes.
	if got := strings.Join(scan("t", ScanOptions{MaskKey: true}), " "); got != "[1000 0 b0] [1001 1 b1] [1002 2 b2]" {
		t.Fatalf("MaskKey without Cols: %s", got)
	}
	got := strings.Join(scan("c", ScanOptions{Cols: []bool{false, true, false}, MaskKey: true}), " ")
	if want := "[<nil> 500 <nil>] [<nil> 501 <nil>] [<nil> 502 <nil>]"; got != want {
		t.Fatalf("composite key, second column only: %s, want %s", got, want)
	}
	got = strings.Join(scan("n", ScanOptions{Cols: []bool{false, true}, MaskKey: true}), " ")
	if want := "[<nil> 0] [<nil> 1] [<nil> 2]"; got != want {
		t.Fatalf("numeric key masked: %s, want %s", got, want)
	}
	got = strings.Join(scan("n", ScanOptions{Cols: []bool{false, true}}), " ")
	if want := "[0.50 0] [1.50 1] [2.50 2]"; got != want {
		t.Fatalf("numeric key kept (display scale from the value): %s, want %s", got, want)
	}
}

// TestNP38DecodeRowAllocs pins decodeRowCols' per-row allocations: the
// row slice plus one per decoded value that boxes, and nothing else —
// no []byte(key) copy for a key over 32 bytes, no boxed column ID tag,
// and, with the key masked, no decoded key.
func TestNP38DecodeRowAllocs(t *testing.T) {
	e := openEngine(t, filepath.Join(t.TempDir(), "db"))
	defer e.Close()
	desc, err := e.CreateTable("t", []Column{{Name: "id", Type: TString}, {Name: "v", Type: TInt}, {Name: "w", Type: TInt}}, "id")
	if err != nil {
		t.Fatal(err)
	}
	longKey := strings.Repeat("k", 40) // the row key is well over 32 bytes
	row := []any{longKey, int64(100000), int64(200000)}
	key, err := rowKeyFromRow(desc, row)
	if err != nil {
		t.Fatal(err)
	}
	val, err := encodeRowValue(desc, row)
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		name string
		need []bool
		want float64
	}{
		// A decoded string is two allocations (its bytes, then the
		// interface box); each int above 255 is one.
		{"every column", nil, 5},                              // slice, key string (2), two ints
		{"key and v", []bool{true, true, false}, 4},           // slice, key string (2), v
		{"v only, key masked", []bool{false, true, false}, 2}, // slice, v
	} {
		got, err := decodeRowCols(desc, key, val, c.need)
		if err != nil || got.Vals[1] != int64(100000) {
			t.Fatalf("%s: decoded %v, %v", c.name, got.Vals, err)
		}
		if n := testing.AllocsPerRun(100, func() { decodeRowCols(desc, key, val, c.need) }); n != c.want { //nolint:errcheck
			t.Fatalf("%s: %v allocations per row, want %v", c.name, n, c.want)
		}
	}
	// A column tag that is not an int is still refused.
	bad, _ := tuple.AppendValue(nil, "not an id", int64(1))
	if _, err := decodeRowCols(desc, key, bad, nil); err == nil || !strings.Contains(err.Error(), "not an int") {
		t.Fatalf("decoding a value with a string column tag: %v", err)
	}
}

// TestNP38KeyAndValueBuildAllocs: building a row key (from user values
// or a full row) and a row value costs exactly the one allocation the
// result needs. The key builders collected key values into an []any
// first, and the value encoder grew its buffer from empty.
func TestNP38KeyAndValueBuildAllocs(t *testing.T) {
	e := openEngine(t, filepath.Join(t.TempDir(), "db"))
	defer e.Close()
	desc, err := e.CreateTable("t", []Column{{Name: "id", Type: TInt}, {Name: "s", Type: TString}, {Name: "f", Type: TFloat}, {Name: "v", Type: TInt}}, "id")
	if err != nil {
		t.Fatal(err)
	}
	pk := []any{int64(123456)}
	row := []any{int64(123456), "a short text value", 2.75, int64(99999)}
	for name, fn := range map[string]func(){
		"fullPKKey":      func() { fullPKKey(desc, pk) },       //nolint:errcheck
		"rowKeyFromRow":  func() { rowKeyFromRow(desc, row) },  //nolint:errcheck
		"encodeRowValue": func() { encodeRowValue(desc, row) }, //nolint:errcheck
	} {
		if n := testing.AllocsPerRun(100, fn); n != 1 {
			t.Errorf("%s: %v allocations, want 1", name, n)
		}
	}
	// The builders agree with the reference encodings.
	k1, err1 := fullPKKey(desc, pk)
	k2, err2 := rowKeyFromRow(desc, row)
	k3, err3 := rowKey(desc, pkValues(desc, row))
	if err1 != nil || err2 != nil || err3 != nil || k1 != k3 || k2 != k3 {
		t.Fatalf("keys disagree: %q %q %q (%v %v %v)", k1, k2, k3, err1, err2, err3)
	}
	v, err := encodeRowValue(desc, row)
	if err != nil {
		t.Fatal(err)
	}
	if len(v) != cap(v) {
		t.Fatalf("stored value carries slack: len %d cap %d", len(v), cap(v))
	}
	back, err := decodeRow(desc, k1, v)
	if err != nil || !reflect.DeepEqual(back.Vals, row) {
		t.Fatalf("round trip: %v, %v", back.Vals, err)
	}
	// An all-NULL value is still an empty, non-nil slice.
	if v, err := encodeRowValue(desc, []any{int64(1), nil, nil, nil}); err != nil || v == nil || len(v) != 0 {
		t.Fatalf("all-NULL value = %#v, %v", v, err)
	}
	// Errors keep their wording: a NULL key, a value of the wrong type.
	if _, err := fullPKKey(desc, []any{nil}); err == nil || !strings.Contains(err.Error(), "may not be NULL") {
		t.Fatalf("NULL key: %v", err)
	}
	if _, err := fullPKKey(desc, []any{"x"}); err == nil {
		t.Fatal("string for an int key accepted")
	}
}

// np39Engine builds the table the NP-39 engine tests scan: an int key,
// a small int, a text column added after half the rows exist, and an
// index on the small int. Of the later rows every third stores the
// text, the rest store NULL; the earlier rows lack it altogether. A
// reused row slice must read NULL for both kinds of missing value,
// whatever the row before held.
func np39Engine(t *testing.T) *Engine {
	t.Helper()
	e := openEngine(t, filepath.Join(t.TempDir(), "db"))
	if _, err := e.CreateTable("t", []Column{{Name: "id", Type: TInt}, {Name: "n", Type: TInt}}, "id"); err != nil {
		t.Fatal(err)
	}
	for i := range 20 {
		if err := e.Insert("t", int64(i), int64(i%4)); err != nil {
			t.Fatal(err)
		}
	}
	if err := e.AddColumn("t", Column{Name: "s", Type: TString}); err != nil {
		t.Fatal(err)
	}
	for i := 20; i < 40; i++ {
		var s any
		if i%3 == 0 {
			s = fmt.Sprint("s", i)
		}
		if err := e.Insert("t", int64(i), int64(i%4), s); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := e.CreateIndex("t", "t_n", false, "n"); err != nil {
		t.Fatal(err)
	}
	return e
}

// TestNP39ReuseValsMatchesOwnedScan: a ReuseVals scan yields exactly the
// rows an ordinary scan does — through the primary key and an index, in
// both directions, bounded and not, masked and not — while every row
// arrives in the same slice. Values read out of a lent row stay valid
// after the scan moves on: only the slice is reused.
func TestNP39ReuseValsMatchesOwnedScan(t *testing.T) {
	e := np39Engine(t)
	defer e.Close()
	shapes := []ScanOptions{
		{},
		{Reverse: true},
		{From: []any{int64(15)}, To: []any{int64(31)}},
		{From: []any{int64(15)}, To: []any{int64(31)}, ToIncl: true, Reverse: true},
		{Index: "t_n"},
		{Index: "t_n", Reverse: true},
		{Index: "t_n", From: []any{int64(1)}, To: []any{int64(2)}, ToIncl: true},
		{Cols: []bool{false, false, true}},
		{Cols: []bool{false, false, true}, MaskKey: true},
		{Index: "t_n", Cols: []bool{false, true, false}, MaskKey: true, Reverse: true},
	}
	for _, o := range shapes {
		var want []string
		var got []string
		var kept []any // the s values, read out of lent rows
		err := e.ReadTxn(func(tx *Txn) error {
			for row, err := range tx.ScanWith("t", o) {
				if err != nil {
					return err
				}
				want = append(want, fmt.Sprint(row.Vals))
			}
			lent := o
			lent.ReuseVals = true
			var first *any
			for row, err := range tx.ScanWith("t", lent) {
				if err != nil {
					return err
				}
				if first == nil {
					first = &row.Vals[0]
				} else if &row.Vals[0] != first {
					t.Fatalf("%+v: a lent row arrived in a new slice", o)
				}
				got = append(got, fmt.Sprint(row.Vals))
				kept = append(kept, row.Vals[2])
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
		if strings.Join(got, " ") != strings.Join(want, " ") {
			t.Fatalf("%+v:\n lent  %v\n owned %v", o, got, want)
		}
		// The values kept from lent rows are the rows' own, intact.
		var wantKept []string
		for _, w := range want {
			f := strings.Fields(strings.Trim(w, "[]"))
			wantKept = append(wantKept, f[len(f)-1])
		}
		if gotKept := strings.Fields(strings.Trim(fmt.Sprint(kept), "[]")); strings.Join(gotKept, " ") != strings.Join(wantKept, " ") {
			t.Fatalf("%+v: values kept from lent rows %v, want %v", o, gotKept, wantKept)
		}
	}
}

// TestNP39ScratchCarriesAcrossScans: a Scratch slot is filled by the
// first scan and decoded into by the next; a slot of the wrong length
// (another table's, or a stale one) is replaced rather than trusted, and
// without ReuseVals the slot is left alone. Iterating one sequence
// twice, one loop inside the other, gives each loop its own slice when
// there is no slot.
func TestNP39ScratchCarriesAcrossScans(t *testing.T) {
	e := np39Engine(t)
	defer e.Close()
	err := e.ReadTxn(func(tx *Txn) error {
		var slot []any
		scan := func(o ScanOptions) *any {
			var at *any
			for row, err := range tx.ScanWith("t", o) {
				if err != nil {
					t.Fatal(err)
				}
				at = &row.Vals[0]
			}
			return at
		}
		if scan(ScanOptions{Scratch: &slot}); slot != nil {
			t.Fatalf("Scratch without ReuseVals was written: %v", slot)
		}
		at := scan(ScanOptions{ReuseVals: true, Scratch: &slot})
		if len(slot) != 3 || at != &slot[0] {
			t.Fatalf("first scan did not store its slice in the slot (len %d)", len(slot))
		}
		if again := scan(ScanOptions{ReuseVals: true, Scratch: &slot, Index: "t_n"}); again != at {
			t.Fatal("second scan did not decode into the slot's slice")
		}
		stale := make([]any, 2)
		slot = stale
		if at := scan(ScanOptions{ReuseVals: true, Scratch: &slot}); len(slot) != 3 || at != &slot[0] || &slot[0] == &stale[0] {
			t.Fatal("a slot of the wrong length was not replaced")
		}
		// Nested iterations of one sequence, without a slot.
		seq := tx.ScanWith("t", ScanOptions{ReuseVals: true, To: []any{int64(3)}})
		for outer, err := range seq {
			if err != nil {
				return err
			}
			id := outer.Vals[0]
			for inner, err := range seq {
				if err != nil {
					return err
				}
				_ = inner
			}
			if outer.Vals[0] != id {
				t.Fatalf("the inner iteration overwrote the outer row: %v, was %v", outer.Vals[0], id)
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

// TestNP39ReuseValsAllocs pins what ReuseVals removes: the row slice,
// the one allocation per row left once a scan skips the key and reads a
// small int (Go boxes ints below 256 without allocating). A lent scan's
// allocations then do not grow with the row count at all: a 40-row
// scan and a 4-row scan cost the same, through the primary key; through
// an index each entry still allocates its row key (rowFromIndexEntry).
func TestNP39ReuseValsAllocs(t *testing.T) {
	e := np39Engine(t)
	defer e.Close()
	tx, err := e.readSnapshot()
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	cols := []bool{false, true, false}
	count := func(o ScanOptions) float64 {
		return testing.AllocsPerRun(50, func() {
			for _, err := range tx.ScanWith("t", o) {
				if err != nil {
					t.Fatal(err)
				}
			}
		})
	}
	var slot []any
	for _, c := range []struct {
		name string
		o    ScanOptions
	}{
		{"primary", ScanOptions{Cols: cols, MaskKey: true}},
		{"index", ScanOptions{Index: "t_n", Cols: cols, MaskKey: true}},
	} {
		owned := count(c.o)
		lent := c.o
		lent.ReuseVals, lent.Scratch = true, &slot
		reused := count(lent)
		// 40 rows: 40 slices saved.
		if owned-reused != 40 {
			t.Errorf("%s: %v allocations owned, %v lent; want exactly 40 fewer", c.name, owned, reused)
		}
		// Two bounded scans, so both pay for encoding their bound.
		short, long := lent, lent
		short.To, long.To = []any{int64(4)}, []any{int64(40)}
		if s, l := count(short), count(long); c.o.Index == "" && s != l {
			t.Errorf("%s: a 4-row lent scan allocates %v, a 40-row one %v; want equal", c.name, s, l)
		}
	}
}

// --- NP-40: descriptor cache, descriptor keys, shared FK references ---

// np40Sink and np40Str keep the allocation tests' results alive, so
// the compiler cannot drop the call being measured. A string result
// goes in the string sink: storing it in the interface would box it,
// an allocation the test would then charge to the call.
var (
	np40Sink any
	np40Str  string
)

// TestNP40DescKeyEncoding: descKey builds exactly the bytes the
// variadic encoder built, and descNameFromKey reads every name back,
// whether through the substring fast path (no 0x00 in the name) or
// the decoder (a 0x00, escaped in the key). Keys from other keyspaces,
// and truncated ones, are not descriptor keys.
func TestNP40DescKeyEncoding(t *testing.T) {
	names := []string{
		"", "t", "orders", "ünïcödé", "\x01\xff", // fast path
		"with\x00nul", "\x00", "trail\x00", // decoder: 0x00 is escaped
		strings.Repeat("a", MaxIdentLen),    // fills the stack buffer exactly
		strings.Repeat("b", MaxIdentLen+40), // a legacy long name: the buffer grows
	}
	for _, n := range names {
		want := string(mustEncode(int64(sysDescTableID), int64(primaryIndexID), n))
		if got := descKey(n); got != want {
			t.Errorf("descKey(%q) = %x, want %x", n, got, want)
		}
		if got, ok := descNameFromKey(want); !ok || got != n {
			t.Errorf("descNameFromKey(descKey(%q)) = %q, %v", n, got, ok)
		}
		if got := descKeyName(want); got != n {
			t.Errorf("descKeyName(descKey(%q)) = %q", n, got)
		}
	}
	k := descKey("t")
	for _, bad := range []string{
		"",
		seqNameKey("t"),                     // same shape, other table ID
		viewKey("t"),                        // likewise
		string(tablePrefix(sysDescTableID)), // the prefix alone
		descKeyHead,                         // head without a name or terminator
		k[:len(k)-1],                        // terminator cut short
		k + "\x00",                          // trailing garbage
		k + string(mustEncode(int64(1))),    // a fourth element
	} {
		if n, ok := descNameFromKey(bad); ok {
			t.Errorf("descNameFromKey(%x) = %q, true; want false", bad, n)
		}
	}
	// descKeyName keeps its error-report fallback for such keys.
	if got := descKeyName(viewKey("t")); !strings.HasPrefix(got, "key ") {
		t.Errorf("descKeyName(viewKey) = %q, want the raw-key fallback", got)
	}
}

// TestNP40DescKeyAllocs: building a descriptor key costs the result
// string and nothing else, for any name up to MaxIdentLen bytes; reading
// a name back out of a key costs nothing.
func TestNP40DescKeyAllocs(t *testing.T) {
	for _, n := range []string{"t", strings.Repeat("n", MaxIdentLen)} {
		if a := testing.AllocsPerRun(100, func() { np40Str = descKey(n) }); a != 1 {
			t.Errorf("descKey(%d-byte name): %v allocations, want 1", len(n), a)
		}
	}
	k := descKey("orders")
	if a := testing.AllocsPerRun(100, func() { np40Str, _ = descNameFromKey(k) }); a != 0 {
		t.Errorf("descNameFromKey: %v allocations, want 0", a)
	}
}

// TestNP40SameBlob: the pointer test is a shortcut only. Equal bytes in
// different slices still match, and a shared prefix with different
// lengths does not.
func TestNP40SameBlob(t *testing.T) {
	a := []byte(`{"name":"t"}`)
	b := []byte(`{"name":"t"}`)
	c := []byte(`{"name":"u"}`)
	for _, tc := range []struct {
		x, y []byte
		want bool
	}{
		{a, a, true}, {a, b, true}, {a, c, false},
		{a, a[:len(a)-1], false}, {a[:0], b[:0], true}, {nil, []byte{}, true},
	} {
		if got := sameBlob(tc.x, tc.y); got != tc.want {
			t.Errorf("sameBlob(%q, %q) = %v, want %v", tc.x, tc.y, got, tc.want)
		}
	}
}

// np40Catalog creates p, a child c with two foreign keys to p, and n
// filler tables, so catalog walks have something to walk past.
func np40Catalog(t *testing.T, e *Engine, from, n int) {
	t.Helper()
	if from == 0 {
		if _, err := e.CreateTable("p", []Column{{Name: "id", Type: TInt}, {Name: "v", Type: TInt}}, "id"); err != nil {
			t.Fatal(err)
		}
		if _, err := e.CreateTable("c", []Column{{Name: "id", Type: TInt}, {Name: "pid", Type: TInt}, {Name: "qid", Type: TInt}}, "id"); err != nil {
			t.Fatal(err)
		}
		for _, fk := range []FKDesc{
			{Name: "c_pid", Cols: []int{1}, RefTable: "p", RefCols: []string{"id"}},
			{Name: "c_qid", Cols: []int{2}, RefTable: "p", RefCols: []string{"id"}, OnDelete: FKCascade},
		} {
			if err := e.AddForeignKey("c", fk, false); err != nil {
				t.Fatal(err)
			}
		}
	}
	for i := from; i < from+n; i++ {
		if _, err := e.CreateTable(fmt.Sprintf("f%03d", i), []Column{{Name: "id", Type: TInt}, {Name: "s", Type: TString}}, "id"); err != nil {
			t.Fatal(err)
		}
	}
}

// TestNP40CachedResolutionAllocs: resolving a cached table allocates
// nothing (the slot carries the key, the hit compares slice pointers),
// and a catalog walk's allocations do not grow with the catalog. The
// walk used to decode each name out of its key and Get the descriptor
// again, several allocations per table.
func TestNP40CachedResolutionAllocs(t *testing.T) {
	e := openEngine(t, filepath.Join(t.TempDir(), "db"))
	np40Catalog(t, e, 0, 10)

	measure := func() (resolve, walk float64) {
		t.Helper()
		tx, err := e.kv.Begin(false)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback()
		first, err := e.tableFromView(tx, "p")
		if err != nil || first == nil {
			t.Fatal(first, err)
		}
		resolve = testing.AllocsPerRun(100, func() {
			d, err := e.tableFromView(tx, "p")
			if err != nil || d != first {
				t.Fatalf("cached resolution returned %p, %v; want the cached %p", d, err, first)
			}
		})
		walk = testing.AllocsPerRun(20, func() {
			refs, err := e.referencingFKs(tx, "p", false)
			if err != nil || len(refs) != 2 {
				t.Fatalf("referencingFKs: %d refs, %v; want 2", len(refs), err)
			}
		})
		return resolve, walk
	}
	r10, w10 := measure()
	np40Catalog(t, e, 10, 40)
	r50, w50 := measure()
	if r10 != 0 || r50 != 0 {
		t.Errorf("cached tableFromView: %v and %v allocations, want 0", r10, r50)
	}
	if w10 != w50 {
		t.Errorf("referencingFKs allocates %v over 12 tables, %v over 52; want the same", w10, w50)
	}
}

// TestNP40CacheFollowsSnapshots: the cache serves each snapshot the
// descriptor of its own bytes. After a DDL, an old snapshot and a new
// one alternate on one slot, each re-parsing and swapping the entry,
// and neither is ever handed the other's schema. The slot itself
// stays: a changed table swaps an entry, and the map is not copied.
func TestNP40CacheFollowsSnapshots(t *testing.T) {
	e := openEngine(t, filepath.Join(t.TempDir(), "db"))
	if _, err := e.CreateTable("t", []Column{{Name: "id", Type: TInt}, {Name: "a", Type: TInt}}, "id"); err != nil {
		t.Fatal(err)
	}
	old, err := e.kv.Begin(false)
	if err != nil {
		t.Fatal(err)
	}
	defer old.Rollback()
	d1, err := e.tableFromView(old, "t")
	if err != nil {
		t.Fatal(err)
	}
	if again, _ := e.tableFromView(old, "t"); again != d1 {
		t.Fatal("an unchanged descriptor was parsed twice")
	}
	slot := e.descSlots()["t"]
	nslots := len(e.descSlots())

	if err := e.AddColumn("t", Column{Name: "b", Type: TString}); err != nil {
		t.Fatal(err)
	}
	cur, err := e.kv.Begin(false)
	if err != nil {
		t.Fatal(err)
	}
	defer cur.Rollback()
	for i := range 3 {
		o, err := e.tableFromView(old, "t")
		if err != nil || len(o.Columns) != 2 {
			t.Fatalf("round %d: old snapshot got %d columns (%v), want 2", i, len(o.Columns), err)
		}
		n, err := e.tableFromView(cur, "t")
		if err != nil || len(n.Columns) != 3 {
			t.Fatalf("round %d: new snapshot got %d columns (%v), want 3", i, len(n.Columns), err)
		}
	}
	if s := e.descSlots()["t"]; s != slot {
		t.Error("a DDL on a cached table replaced its slot; it should swap the entry")
	}
	if n := len(e.descSlots()); n != nslots {
		t.Errorf("cache has %d names after an ALTER, want %d", n, nslots)
	}
}

// TestNP40CacheEvictsDroppedNames: DROP and RENAME take their names
// out of the cache map, so create/drop churn leaves nothing behind,
// and a table re-created under a dropped name resolves to its own
// schema, not the dropped one's.
func TestNP40CacheEvictsDroppedNames(t *testing.T) {
	e := openEngine(t, filepath.Join(t.TempDir(), "db"))
	base := len(e.descSlots())
	for i := range 20 {
		name := fmt.Sprintf("churn%d", i)
		if _, err := e.CreateTable(name, []Column{{Name: "id", Type: TInt}}, "id"); err != nil {
			t.Fatal(err)
		}
		if e.Table(name) == nil {
			t.Fatalf("%s: not found after create", name)
		}
		if err := e.DropTable(name); err != nil {
			t.Fatal(err)
		}
	}
	if n := len(e.descSlots()); n != base {
		t.Errorf("cache has %d names after create/drop churn, want %d", n, base)
	}

	if _, err := e.CreateTable("r1", []Column{{Name: "id", Type: TInt}}, "id"); err != nil {
		t.Fatal(err)
	}
	e.Table("r1")
	if err := e.RenameTable("r1", "r2"); err != nil {
		t.Fatal(err)
	}
	if _, ok := e.descSlots()["r1"]; ok {
		t.Error("the renamed-away name is still cached")
	}
	if d := e.Table("r2"); d == nil || d.Name != "r2" {
		t.Fatalf("r2 after rename: %+v", d)
	}
	if e.Table("r1") != nil {
		t.Error("r1 still resolves after its rename")
	}

	if _, err := e.CreateTable("churn0", []Column{{Name: "id", Type: TInt}, {Name: "x", Type: TString}, {Name: "y", Type: TFloat}}, "id"); err != nil {
		t.Fatal(err)
	}
	if d := e.Table("churn0"); d == nil || len(d.Columns) != 3 {
		t.Fatalf("re-created churn0 resolved to %+v, want its 3 columns", d)
	}
}

// TestNP40OpenFillsCache: Open publishes every table's slot at once,
// each holding the stored key and the stored bytes themselves, so the
// first resolution after Open is already a hit. It also pins the
// premise of sameBlob's pointer test: btypedb hands back the very
// slice it holds, so an unchanged descriptor matches without its bytes
// being compared. If btypedb ever copied on Get, the cache would stay
// correct (the comparison falls through to bytes.Equal) but would read
// every descriptor in full on every hit; this test is what would say so.
func TestNP40OpenFillsCache(t *testing.T) {
	path := filepath.Join(t.TempDir(), "db")
	e := openEngine(t, path)
	np40Catalog(t, e, 0, 5)
	if err := e.Close(); err != nil {
		t.Fatal(err)
	}
	e = openEngine(t, path)
	slots := e.descSlots()
	if len(slots) != 7 {
		t.Fatalf("cache has %d names after Open, want 7", len(slots))
	}
	tx, err := e.kv.Begin(false)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	for name, s := range slots {
		if s.key != descKey(name) {
			t.Errorf("%s: slot key %x, want %x", name, s.key, descKey(name))
		}
		blob, ok := tx.Get(s.key)
		ent := s.ent.Load()
		if !ok || ent == nil || len(blob) == 0 || &blob[0] != &ent.blob[0] {
			t.Errorf("%s: the cached bytes are not the slice the store returns", name)
		}
	}
	if a := testing.AllocsPerRun(50, func() { np40Sink, _ = e.tableFromView(tx, "c") }); a != 0 {
		t.Errorf("first resolutions after Open allocate %v, want 0 (a hit)", a)
	}
}

// TestNP40CacheConcurrentDDL: readers resolve tables on several
// goroutines while DDL alters, creates, renames and drops tables. Under
// -race this is the lock-free cache's memory-safety check. Each read
// must also get the parse of the very bytes its snapshot holds, never a
// neighbor snapshot's schema.
func TestNP40CacheConcurrentDDL(t *testing.T) {
	e := openEngine(t, filepath.Join(t.TempDir(), "db"))
	if _, err := e.CreateTable("hot", []Column{{Name: "id", Type: TInt}, {Name: "c0", Type: TInt}}, "id"); err != nil {
		t.Fatal(err)
	}
	const alters = 30
	var stop atomic.Bool
	var wg sync.WaitGroup
	errs := make(chan error, 8)
	for g := range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for !stop.Load() {
				tx, err := e.kv.Begin(false)
				if err != nil {
					errs <- err
					return
				}
				blob, _ := tx.Get(descKey("hot"))
				d, err := e.tableFromView(tx, "hot")
				_, cerr := e.tableFromView(tx, fmt.Sprintf("tmp%d", g%4))
				tx.Rollback()
				if err == nil {
					err = cerr
				}
				if err != nil {
					errs <- err
					return
				}
				want, err := parseDesc(blob)
				if err != nil {
					errs <- err
					return
				}
				if len(d.Columns) != len(want.Columns) {
					errs <- fmt.Errorf("resolved %d columns from bytes holding %d", len(d.Columns), len(want.Columns))
					return
				}
			}
		}()
	}
	for i := range alters {
		if err := e.AddColumn("hot", Column{Name: fmt.Sprintf("c%d", i+1), Type: TInt}); err != nil {
			t.Fatal(err)
		}
		tmp := fmt.Sprintf("tmp%d", i%4)
		if _, err := e.CreateTable(tmp, []Column{{Name: "id", Type: TInt}}, "id"); err != nil {
			t.Fatal(err)
		}
		if err := e.RenameTable(tmp, tmp+"x"); err != nil {
			t.Fatal(err)
		}
		if err := e.DropTable(tmp + "x"); err != nil {
			t.Fatal(err)
		}
	}
	stop.Store(true)
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Error(err)
	}
	if d := e.Table("hot"); d == nil || len(d.Columns) != alters+2 {
		t.Fatalf("hot after the run: %+v, want %d columns", d, alters+2)
	}
}

// TestNP40ReferencingFKsShared: the shared variant returns the
// transaction's memo, holding the engine's own descriptors (the same
// Child the transaction resolves for that table). ReferencingFKs still
// returns copies with the same content, and changing a copy reaches
// neither the memo nor the cache.
func TestNP40ReferencingFKsShared(t *testing.T) {
	e := openEngine(t, filepath.Join(t.TempDir(), "db"))
	np40Catalog(t, e, 0, 3)
	var closed *Txn
	err := e.ReadTxn(func(tx *Txn) error {
		closed = tx
		shared, err := tx.ReferencingFKsShared("p")
		if err != nil {
			return err
		}
		copies, err := tx.ReferencingFKs("p")
		if err != nil {
			return err
		}
		if len(shared) != 2 || len(copies) != 2 {
			t.Fatalf("%d shared and %d copied references, want 2 each", len(shared), len(copies))
		}
		for i := range shared {
			s, c := shared[i], copies[i]
			if s.Child != tx.TableShared(s.Child.Name) {
				t.Errorf("shared ref %d: Child is not the transaction's shared descriptor", i)
			}
			if c.Child == s.Child {
				t.Errorf("copied ref %d: Child is the shared descriptor", i)
			}
			if c.Child.Name != s.Child.Name || !reflect.DeepEqual(*c.FK, *s.FK) {
				t.Errorf("copied ref %d differs: %+v vs %+v", i, *c.FK, *s.FK)
			}
		}
		// Both FKs are on one child: one copy serves both, as before.
		if copies[0].Child != copies[1].Child {
			t.Error("two FKs of one child got separate copies")
		}
		copies[0].Child.Columns[0].Name = "mutated"
		copies[0].FK.RefCols[0] = "mutated"
		again, err := tx.ReferencingFKsShared("p")
		if err != nil {
			return err
		}
		if &again[0] != &shared[0] {
			t.Error("a second call re-walked the catalog instead of returning the memo")
		}
		if again[0].Child.Columns[0].Name == "mutated" || again[0].FK.RefCols[0] == "mutated" {
			t.Error("changing a ReferencingFKs copy reached the shared descriptors")
		}
		if none, err := tx.ReferencingFKsShared("c"); err != nil || len(none) != 0 {
			t.Errorf("c: %d references (%v), want none", len(none), err)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := closed.ReferencingFKsShared("p"); !errors.Is(err, ErrTxClosed) {
		t.Errorf("after the transaction: %v, want ErrTxClosed", err)
	}
}

// np41Table is a table whose rows hold several kinds of stored value
// next to the key, and a nullable column added after the first half of
// the rows, so those rows carry no pair for it.
func np41Table(t *testing.T, e *Engine, rows int) {
	t.Helper()
	if _, err := e.CreateTable("t", []Column{{Name: "id", Type: TInt}, {Name: "k", Type: TInt},
		{Name: "s", Type: TString}, {Name: "f", Type: TFloat}, {Name: "d", Type: TNumeric}}, "id"); err != nil {
		t.Fatal(err)
	}
	for i := range rows / 2 {
		if err := e.Insert("t", int64(i), int64(i%7), fmt.Sprint("row-", i), float64(i)/3, decimal.MustParse("1.50")); err != nil {
			t.Fatal(err)
		}
	}
	if err := e.AddColumn("t", Column{Name: "late", Type: TString}); err != nil {
		t.Fatal(err)
	}
	for i := rows / 2; i < rows; i++ {
		if err := e.Insert("t", int64(i), int64(i%7), fmt.Sprint("row-", i), float64(i)/3, decimal.MustParse("2.5"), fmt.Sprint("l", i)); err != nil {
			t.Fatal(err)
		}
	}
}

// np41Stored returns the table's stored (key, value) pairs in key order.
func np41Stored(t *testing.T, e *Engine, table string) (keys []string, vals [][]byte) {
	t.Helper()
	prefix := tablePrefix(e.Table(table).ID)
	end := string(tuple.PrefixEnd(prefix))
	if err := e.kv.View(func(tx *btypedb.Tx[string, []byte]) error {
		for k, v := range tx.Ascend(string(prefix)) {
			if k >= end {
				break
			}
			keys = append(keys, k)
			vals = append(vals, slices.Clone(v))
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	return keys, vals
}

// TestNP41BackfillBytes: ADD COLUMN's backfills write exactly the bytes
// the old code wrote, the row's stored value with the new (column ID,
// value) pair appended, for a constant default of several types, a
// volatile default (a fresh uuid per row) and an identity column (1..n
// in key order, the counter left at n+1). NP-41 encodes the constant
// pair once and builds each new value in one exact-size allocation.
func TestNP41BackfillBytes(t *testing.T) {
	e := openEngine(t, filepath.Join(t.TempDir(), "db"))
	defer e.Close()
	np41Table(t, e, 40)
	for _, c := range []struct {
		col  Column
		fill any // nil: a fresh value per row
	}{
		{Column{Name: "c_int", Type: TInt, Default: "300"}, int64(300)},
		{Column{Name: "c_text", Type: TString, Default: "'a b'"}, "a b"},
		{Column{Name: "c_float", Type: TFloat, Default: "2.5"}, 2.5},
		{Column{Name: "c_dec", Type: TNumeric, Default: "1.50"}, decimal.MustParse("1.50")},
		{Column{Name: "c_uuid", Type: TUUID, Default: defaultRandomUUIDText}, nil},
	} {
		_, before := np41Stored(t, e, "t")
		if err := e.AddColumn("t", c.col); err != nil {
			t.Fatalf("%s: %v", c.col.Name, err)
		}
		desc := e.Table("t")
		ord := desc.ColIndex(c.col.Name)
		keys, after := np41Stored(t, e, "t")
		seen := map[string]bool{}
		for i := range after {
			row, err := decodeRow(desc, keys[i], after[i])
			if err != nil {
				t.Fatal(err)
			}
			fill := c.fill
			if fill == nil {
				fill = row.Vals[ord]
				if b, _ := fill.([]byte); len(b) != 16 || seen[string(b)] {
					t.Fatalf("%s row %d: volatile default %v missing or repeated", c.col.Name, i, fill)
				}
				seen[string(fill.([]byte))] = true
			}
			want, err := tuple.AppendValue(slices.Clone(before[i]), int64(desc.Columns[ord].ID), fill)
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(after[i], want) {
				t.Fatalf("%s row %d:\n got %x\nwant %x", c.col.Name, i, after[i], want)
			}
		}
	}
	_, before := np41Stored(t, e, "t")
	if err := e.AddColumn("t", Column{Name: "ident", Type: TInt, Identity: true}); err != nil {
		t.Fatal(err)
	}
	desc := e.Table("t")
	ord := desc.ColIndex("ident")
	_, after := np41Stored(t, e, "t")
	for i := range after {
		want, _ := tuple.Append(slices.Clone(before[i]), int64(desc.Columns[ord].ID), int64(i+1))
		if !bytes.Equal(after[i], want) {
			t.Fatalf("identity row %d:\n got %x\nwant %x", i, after[i], want)
		}
	}
	// Every column but the key and the identity column NULL: the
	// identity column draws.
	vals := make([]any, len(desc.Columns))
	vals[0] = int64(1000)
	if err := e.Insert("t", vals...); err != nil {
		t.Fatal(err)
	}
	row, ok, err := e.Get("t", int64(1000))
	if err != nil || !ok || row.Vals[ord] != int64(len(after)+1) {
		t.Fatalf("next identity draw after the backfill: %v %v %v, want %d", row.Vals, ok, err, len(after)+1)
	}
}

// TestNP41BackfillAllocsPerRow: a constant-default backfill and an
// identity backfill each allocate once per row for the new value; both
// used to allocate twice, and the identity one also boxed each row
// number above 255. Measured
// as the growth in allocations from a 300- to a 600-row table over the
// same growth for a bare ADD COLUMN, so the DDL's fixed cost and the
// row scan's cancel out. What remains per row is the new value, the
// collected (key, value) entry's share of its slice, and btypedb's own
// cost of a Set.
func TestNP41BackfillAllocsPerRow(t *testing.T) {
	perRow := func(col Column) float64 {
		run := func(rows int) uint64 {
			e, err := Open(filepath.Join(t.TempDir(), "db"), WithSyncNever())
			if err != nil {
				t.Fatal(err)
			}
			defer e.Close()
			if _, err := e.CreateTable("t", []Column{{Name: "id", Type: TInt}, {Name: "s", Type: TString}}, "id"); err != nil {
				t.Fatal(err)
			}
			if err := e.WriteTxn(func(tx *Txn) error {
				for i := range rows {
					if err := tx.Insert("t", int64(i), "x"); err != nil {
						return err
					}
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			var ms runtime.MemStats
			runtime.ReadMemStats(&ms)
			before := ms.Mallocs
			if err := e.AddColumn("t", col); err != nil {
				t.Fatal(err)
			}
			runtime.ReadMemStats(&ms)
			return ms.Mallocs - before
		}
		return float64(run(600)-run(300)) / 300
	}
	bare := perRow(Column{Name: "c", Type: TString})
	for _, col := range []Column{
		{Name: "c", Type: TInt, Default: "300"},
		{Name: "c", Type: TInt, Identity: true},
	} {
		got := perRow(col) - bare
		t.Logf("default %q identity %v: %.2f allocations per row", col.Default, col.Identity, got)
		if got > np41BackfillAllocsMax {
			t.Errorf("default %q identity %v: %.2f allocations per row, want at most %v",
				col.Default, col.Identity, got, np41BackfillAllocsMax)
		}
	}
}

// np41BackfillAllocsMax bounds a backfill's allocations per row over a
// bare ADD COLUMN's: 2.0 measured on the NP-41 code (the new value and
// btypedb's Set), against 3.0 for a constant default and 4.0 for an
// identity column on the code before it.
const np41BackfillAllocsMax = 2.5

// TestNP41ColumnHasNoNulls: SET NOT NULL's validation walk passes a
// table exactly when decodeRow reads the column non-NULL in every row:
// a row with no pair for the column (written before the column existed,
// or NULL when written) fails it, and so do value shapes encodeRowValue
// never writes but a reader would see as NULL (an explicit NULL pair,
// or a NULL pair after a value for the same column, since the last pair
// decoded wins). The walk allocates nothing per row, and a column tag
// that is not an int is reported as corruption.
func TestNP41ColumnHasNoNulls(t *testing.T) {
	e := openEngine(t, filepath.Join(t.TempDir(), "db"))
	defer e.Close()
	np41Table(t, e, 40)
	desc := e.Table("t")
	check := func(col string) (bool, error) {
		var ok bool
		err := e.kv.View(func(tx *btypedb.Tx[string, []byte]) error {
			var err error
			ok, err = columnHasNoNulls(tx, desc, desc.Columns[desc.ColIndex(col)].ID)
			return err
		})
		return ok, err
	}
	for col, want := range map[string]bool{"k": true, "s": true, "f": true, "d": true, "late": false} {
		if got, err := check(col); err != nil || got != want {
			t.Errorf("column %s: no nulls = %v, %v; want %v", col, got, err, want)
		}
	}
	if err := e.SetColumnNotNull("t", "s"); err != nil {
		t.Fatalf("SET NOT NULL over a full column: %v", err)
	}
	if err := e.SetColumnNotNull("t", "late"); err == nil {
		t.Fatal("SET NOT NULL over a column with missing pairs succeeded")
	}

	// Rows read through the walk allocate nothing: the same count over
	// 40 rows as over a table of 400.
	walkAllocs := func() float64 {
		return testing.AllocsPerRun(20, func() {
			if _, err := check("s"); err != nil {
				t.Fatal(err)
			}
		})
	}
	small := walkAllocs()
	if err := e.WriteTxn(func(tx *Txn) error {
		for i := 40; i < 400; i++ {
			if err := tx.Insert("t", int64(i), int64(1), "x", 1.0, decimal.MustParse("1"), "y"); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	desc = e.Table("t")
	if large := walkAllocs(); large != small {
		t.Errorf("walk allocations: %v over 40 rows, %v over 400", small, large)
	}

	// Row 3's value rewritten to shapes encodeRowValue never writes; the
	// walk must agree with decodeRow on each.
	keys, vals := np41Stored(t, e, "t")
	fOrd := desc.ColIndex("f")
	fID := int64(desc.Columns[fOrd].ID)
	nullPair, _ := tuple.AppendValue(nil, fID, nil)
	valPair, _ := tuple.AppendValue(nil, fID, 2.5)
	var withoutF []byte // row 3's pairs other than f's
	for rest := vals[3]; len(rest) > 0; {
		id, v, _ := tuple.DecodeInt(rest)
		next, _ := tuple.Skip(v)
		if id != fID {
			withoutF = append(withoutF, rest[:len(rest)-len(next)]...)
		}
		rest = next
	}
	for name, v := range map[string][]byte{
		"only a NULL pair":    slices.Concat(withoutF, nullPair),
		"NULL then a value":   slices.Concat(nullPair, withoutF, valPair),
		"a value then NULL":   slices.Concat(valPair, withoutF, nullPair),
		"a value, as written": vals[3],
		"two values":          slices.Concat(valPair, vals[3]),
		"NULL between values": slices.Concat(valPair, nullPair, withoutF, valPair),
	} {
		if err := e.kv.Update(func(tx *btypedb.Tx[string, []byte]) error { return tx.Set(keys[3], v) }); err != nil {
			t.Fatal(err)
		}
		row, err := decodeRow(desc, keys[3], v)
		if err != nil {
			t.Fatal(err)
		}
		if got, err := check("f"); err != nil || got != (row.Vals[fOrd] != nil) {
			t.Errorf("%s: no nulls = %v, %v; decodeRow reads f = %v", name, got, err, row.Vals[fOrd])
		}
	}
	corrupt, _ := tuple.Append(nil, "not an id", int64(1))
	if err := e.kv.Update(func(tx *btypedb.Tx[string, []byte]) error {
		return tx.Set(keys[3], corrupt)
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := check("f"); err == nil {
		t.Error("a non-int column tag was not reported")
	}
}

// TestNP41IndexBackfillMask: CREATE INDEX now decodes only the indexed
// and key columns of each row, into one reused slice. Every entry it
// writes must still be exactly what indexEntry makes from the whole
// row, for a plain, descending, composite (key column included),
// unique, and unique-with-NULLs index; and a unique build over
// duplicates still names the duplicated key.
func TestNP41IndexBackfillMask(t *testing.T) {
	e := openEngine(t, filepath.Join(t.TempDir(), "db"))
	defer e.Close()
	np41Table(t, e, 60)
	specs := []IndexSpec{
		{Name: "by_k", Cols: []IndexCol{{Name: "k"}}},
		{Name: "by_s_desc", Cols: []IndexCol{{Name: "s", Desc: true}}},
		{Name: "by_d_id", Cols: []IndexCol{{Name: "d"}, {Name: "id", Desc: true}}},
		{Name: "by_s_u", Unique: true, Cols: []IndexCol{{Name: "s"}}},
		{Name: "by_late_u", Unique: true, Cols: []IndexCol{{Name: "late"}}},
	}
	for _, spec := range specs {
		idx, err := e.CreateIndexSpec("t", spec)
		if err != nil {
			t.Fatalf("%s: %v", spec.Name, err)
		}
		desc := e.Table("t")
		want := map[string]string{}
		keys, vals := np41Stored(t, e, "t")
		for i := range keys {
			row, err := decodeRow(desc, keys[i], vals[i])
			if err != nil {
				t.Fatal(err)
			}
			k, v, _, err := indexEntry(desc, idx, row.Vals)
			if err != nil {
				t.Fatal(err)
			}
			want[k] = string(v)
		}
		got := map[string]string{}
		prefix := indexPrefix(desc.ID, idx.ID)
		end := string(tuple.PrefixEnd(prefix))
		if err := e.kv.View(func(tx *btypedb.Tx[string, []byte]) error {
			for k, v := range tx.Ascend(string(prefix)) {
				if k >= end {
					break
				}
				got[k] = string(v)
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("%s: %d entries written, want %d (or contents differ)", spec.Name, len(got), len(want))
		}
	}
	_, err := e.CreateIndexSpec("t", IndexSpec{Name: "dup", Unique: true, Cols: []IndexCol{{Name: "k"}, {Name: "d"}}})
	if err == nil || !strings.HasPrefix(detailOf(err), "Key (k, d)=(") || !strings.HasSuffix(detailOf(err), ") is duplicated.") {
		t.Fatalf("unique build over duplicates: %v (detail %q)", err, detailOf(err))
	}
}

// TestNP41ForeignKeyValidationMask: ADD FOREIGN KEY's validation scans
// decode only the key columns, into lent rows, and encode each key into
// one reused buffer. It still passes valid data, skips a child key with
// a NULL in it (MATCH SIMPLE), and names the first dangling child key
// with its values intact, composite keys included.
func TestNP41ForeignKeyValidationMask(t *testing.T) {
	e := openEngine(t, filepath.Join(t.TempDir(), "db"))
	defer e.Close()
	if _, err := e.CreateTable("p", []Column{{Name: "a", Type: TInt}, {Name: "b", Type: TString},
		{Name: "pad", Type: TString}}, "a", "b"); err != nil {
		t.Fatal(err)
	}
	if _, err := e.CreateTable("c", []Column{{Name: "id", Type: TInt}, {Name: "x", Type: TString},
		{Name: "a", Type: TInt}, {Name: "b", Type: TString}}, "id"); err != nil {
		t.Fatal(err)
	}
	if err := e.WriteTxn(func(tx *Txn) error {
		for i := range 300 {
			if err := tx.Insert("p", int64(i), fmt.Sprint("b", i), strings.Repeat("p", 40)); err != nil {
				return err
			}
			var b any = fmt.Sprint("b", i)
			if i%10 == 0 {
				b = nil
			}
			if err := tx.Insert("c", int64(i), "x", int64(i), b); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	fk := FKDesc{Name: "c_ab_fk", Cols: []int{2, 3}, RefTable: "p", RefCols: []string{"a", "b"}}
	if err := e.AddForeignKey("c", fk, true); err != nil {
		t.Fatalf("valid references refused: %v", err)
	}
	if _, err := e.DropForeignKey("c", "c_ab_fk"); err != nil {
		t.Fatal(err)
	}
	// Two dangling rows; the first in key order is named.
	if err := e.Insert("c", int64(1000), "x", int64(7), "zz"); err != nil {
		t.Fatal(err)
	}
	if err := e.Insert("c", int64(1001), "x", int64(8), "yy"); err != nil {
		t.Fatal(err)
	}
	err := e.AddForeignKey("c", fk, true)
	if want := `Key (a, b)=(7, zz) is not present in table "p".`; err == nil || detailOf(err) != want {
		t.Fatalf("dangling reference: %v, detail %q; want %q", err, detailOf(err), want)
	}
}

// TestNP41MemGuardSingleFlight: of the checks that find the verdict
// expired while another goroutine is taking the reading, none takes a
// reading of its own unless the verdict is more than one interval past
// due; then each does, so the single flight never stretches staleness
// past two intervals. The shared reading reuses the guard's buffer, so
// a reading costs one allocation (the published verdict).
func TestNP41MemGuardSingleFlight(t *testing.T) {
	e := openEngine(t, filepath.Join(t.TempDir(), "db"))
	defer e.Close()
	g := &e.mem
	var reads atomic.Int64
	f := sampleFunc(func() (uint64, uint64) { reads.Add(1); return 1, 0 })
	g.sample.Store(&f)

	now := monoNow()
	expired := &memVerdict{at: now - int64(memSampleInterval) - 1}
	g.verdict.Store(expired)
	g.sampling.Store(true) // a reading in flight elsewhere
	if v := g.current(); v != expired || reads.Load() != 0 {
		t.Fatalf("loser within two intervals: verdict %p (want the expiring %p), %d readings", v, expired, reads.Load())
	}
	stale := &memVerdict{at: now - 2*int64(memSampleInterval) - 1}
	g.verdict.Store(stale)
	if v := g.current(); v == stale || reads.Load() != 1 {
		t.Fatalf("loser past two intervals: kept the stale verdict or took %d readings, want 1", reads.Load())
	}
	g.verdict.Store(nil)
	if v := g.current(); v == nil || reads.Load() != 2 {
		t.Fatalf("loser with no verdict at all: %v, %d readings", v, reads.Load())
	}
	g.sampling.Store(false)
	g.verdict.Store(expired)
	if v := g.current(); v == expired || reads.Load() != 3 || g.sampling.Load() {
		t.Fatalf("winner: kept the old verdict, took %d readings, or left sampling held", reads.Load())
	}

	// The runtime path in the shared buffer: one allocation, the verdict.
	g.sample.Store(nil)
	allocs := testing.AllocsPerRun(100, func() {
		g.verdict.Store(expired)
		g.current()
	})
	if allocs != 1 {
		t.Errorf("a shared runtime reading allocates %v times, want 1 (the verdict)", allocs)
	}
	if live, _ := runtimeMemSample(&g.samples); live == 0 {
		t.Error("the shared buffer read no live heap")
	}
}

// TestNP41NextValOCC: under concurrent writes Engine.NextVal and SetVal
// skip the empty transaction around them and draw from the allocator
// directly. The values are those the transactional wrapper gave, a
// draw from inside a DDL callback is still refused, and an unknown
// sequence still reports as one.
func TestNP41NextValOCC(t *testing.T) {
	e := openOCCEngine(t, filepath.Join(t.TempDir(), "db"))
	defer e.Close()
	if err := e.CreateSequence(&SeqDesc{Name: "s", Start: 10, Increment: 5, Min: 1, Max: 1 << 40, Cache: 3}); err != nil {
		t.Fatal(err)
	}
	for _, want := range []int64{10, 15, 20, 25, 30} {
		if v, err := e.NextVal("s"); err != nil || v != want {
			t.Fatalf("NextVal = %d, %v; want %d", v, err, want)
		}
	}
	if err := e.SetVal("s", 100, true); err != nil {
		t.Fatal(err)
	}
	if v, err := e.NextVal("s"); err != nil || v != 105 {
		t.Fatalf("NextVal after SetVal(100, true) = %d, %v; want 105", v, err)
	}
	if err := e.SetVal("s", 7, false); err != nil {
		t.Fatal(err)
	}
	if err := e.WriteTxn(func(tx *Txn) error { _, err := tx.NextVal("s"); return err }); err != nil {
		t.Fatal(err)
	}
	if v, err := e.NextVal("s"); err != nil || v != 12 {
		t.Fatalf("NextVal after a transactional draw of 7 = %d, %v; want 12", v, err)
	}
	if _, err := e.NextVal("nope"); err == nil || !strings.Contains(err.Error(), "does not exist") {
		t.Fatalf("NextVal of an unknown sequence: %v", err)
	}
	if err := e.SetVal("nope", 1, true); err == nil {
		t.Fatal("SetVal of an unknown sequence succeeded")
	}
	if _, err := e.CreateTable("t", []Column{{Name: "id", Type: TInt}}, "id"); err != nil {
		t.Fatal(err)
	}
	if err := e.Insert("t", int64(1)); err != nil {
		t.Fatal(err)
	}
	for what, run := range map[string]func() error{
		"NextVal": func() error { _, err := e.NextVal("s"); return err },
		"SetVal":  func() error { return e.SetVal("s", 50, true) },
	} {
		var inner error
		err := e.AddCheck("t", CheckDesc{Name: "c_" + what, Expr: "id > 0"}, func(Row) error {
			inner = run()
			return inner
		})
		if inner == nil || !strings.Contains(inner.Error(), "would deadlock") || err == nil {
			t.Fatalf("%s from a DDL callback: inner %v, DDL %v; want the reentrant-write refusal", what, inner, err)
		}
	}
}

// TestNP41UpdateColSet: updateRow's set of SET columns is a bit set up
// to 64 columns and a bool slice past that; either way an index moves
// exactly when one of its columns is SET (or the key changes). Without
// secondary indexes the SETs write into the decoded row itself: the
// returned row and the stored one agree.
func TestNP41UpdateColSet(t *testing.T) {
	for _, width := range []int{3, 64, 65, 80} {
		e := openEngine(t, filepath.Join(t.TempDir(), "db"))
		cols := []Column{{Name: "id", Type: TInt}}
		for i := 1; i < width; i++ {
			cols = append(cols, Column{Name: fmt.Sprint("c", i), Type: TInt})
		}
		if _, err := e.CreateTable("t", cols, "id"); err != nil {
			t.Fatal(err)
		}
		row := make([]any, width)
		row[0] = int64(1)
		for i := 1; i < width; i++ {
			row[i] = int64(i)
		}
		if err := e.Insert("t", row...); err != nil {
			t.Fatal(err)
		}
		last := fmt.Sprint("c", width-1)
		// No index yet: the in-place path.
		if err := e.WriteTxn(func(tx *Txn) error {
			got, ok, err := tx.UpdateReturning("t", []any{int64(1)}, map[string]any{last: int64(-1)})
			if err != nil || !ok || got.Vals[width-1] != int64(-1) || got.Vals[1] != int64(1) {
				return fmt.Errorf("UpdateReturning = %v, %v, %v", got.Vals, ok, err)
			}
			return nil
		}); err != nil {
			t.Fatalf("width %d: %v", width, err)
		}
		if got, _, _ := e.Get("t", int64(1)); got.Vals[width-1] != int64(-1) {
			t.Fatalf("width %d: stored %v after the in-place update", width, got.Vals[width-1])
		}
		if _, err := e.CreateIndex("t", "by_last", false, last); err != nil {
			t.Fatal(err)
		}
		if _, err := e.CreateIndex("t", "by_c1", false, "c1"); err != nil {
			t.Fatal(err)
		}
		for _, set := range []map[string]any{{last: int64(-2)}, {"c1": int64(-3)}} {
			if _, err := e.Update("t", []any{int64(1)}, set); err != nil {
				t.Fatal(err)
			}
		}
		for idx, want := range map[string]int64{"by_last": -2, "by_c1": -3} {
			n := 0
			col := map[string]int{"by_last": width - 1, "by_c1": 1}[idx]
			for r, err := range e.ScanIndex("t", idx, []any{want}, []any{want + 1}) {
				if err != nil {
					t.Fatal(err)
				}
				if r.Vals[col] != want {
					t.Fatalf("width %d %s: row %v", width, idx, r.Vals)
				}
				n++
			}
			if n != 1 {
				t.Fatalf("width %d: index %s finds %d rows at %d, want 1", width, idx, n, want)
			}
		}
		e.Close()
	}
	var s colSet
	s.add(0)
	s.add(63)
	if !s.hasAny([]int{63}) || !s.hasAny([]int{5, 0}) || s.hasAny([]int{1, 62}) {
		t.Fatalf("narrow colSet %b", s.bits)
	}
	w := newColSet(100)
	w.add(99)
	if !w.hasAny([]int{99}) || w.hasAny([]int{35, 0}) || w.bits != 0 {
		t.Fatal("wide colSet")
	}
}

// TestNP41OrdByNamePastIDCap: a descriptor whose column IDs passed the
// direct-index cap (thousands of ADD/DROP COLUMN cycles) keeps its name
// index; it used to lose it along with the ID table.
func TestNP41OrdByNamePastIDCap(t *testing.T) {
	d := &TableDesc{Name: "t"}
	for i := range 20 {
		d.Columns = append(d.Columns, Column{Name: fmt.Sprint("c", i), Type: TInt, ID: uint32(5000 + i)})
	}
	d.buildOrdByID()
	if d.ordByID != nil {
		t.Fatal("ID table built past the cap")
	}
	if d.ordByName == nil {
		t.Fatal("name index dropped past the ID cap")
	}
	for i := range 20 {
		if got := d.ColIndex(fmt.Sprint("c", i)); got != i {
			t.Fatalf("ColIndex(c%d) = %d", i, got)
		}
		if got := d.colOrdinalByID(uint32(5000 + i)); got != i {
			t.Fatalf("colOrdinalByID(%d) = %d", 5000+i, got)
		}
	}
}

// TestNP41TimestampLayoutPick: ParseTimestamp now tries the layout the
// text's shape picks before the full loop over tsLayouts. Over every
// shape the pick knows and many it does not, its result, success or
// error, is the loop's; and whenever the pick parses, every layout
// before it in tsLayouts fails, so the pick is the one the loop would
// have reached first.
func TestNP41TimestampLayoutPick(t *testing.T) {
	loop := func(s string) (int64, error) { // ParseTimestamp before NP-41
		s = strings.TrimSpace(s)
		if v, ok := specialTime(s, time.Now()); ok {
			return v, nil
		}
		rest, zone := splitZoneName(s)
		if zone != nil {
			s = rest
		}
		var rangeErr bool
		for _, layout := range tsLayouts {
			t, err := time.Parse(layout, s)
			if err == nil {
				return inZone(t, layout, zone), nil
			}
			rangeErr = rangeErr || isFieldRangeErr(err)
		}
		if rangeErr {
			return 0, errFieldRange(s)
		}
		return 0, serr.New("invalid input syntax for type timestamp", "value", s)
	}
	var inputs []string
	for _, date := range []string{"2024-01-02", "2024-02-30", "2024-13-01", "1999-12-31", "2024-1-2", "20240102", "2024/01/02"} {
		inputs = append(inputs, date)
		for _, sep := range []string{" ", "T", "t", "  "} {
			for _, tod := range []string{"03:04", "23:59:59", "03:04:05.1", "03:04:05.123456", "03:04:05.1234567891",
				"25:00", "03:60:00", "03:04:5", "03:04:05.", "3:04:05", "03:04:05,5"} {
				for _, zone := range []string{"", "Z", "z", "+05:30", "-08:00", "+0530", "-0800", "+05", "-07",
					"+05:30:15", "+5", "+05:3", " UTC", " America/New_York", " PST", "+25:00", "+0560"} {
					inputs = append(inputs, date+sep+tod+zone)
				}
			}
		}
	}
	inputs = append(inputs, "", "now", "Epoch", "-infinity", "  2024-01-02 03:04:05  ", "2024-01-02T", "2024-01-02 ")
	picked := 0
	for _, s := range inputs {
		got, gotErr := ParseTimestamp(s)
		want, wantErr := loop(s)
		if s == "now" {
			continue // a moving target, and not the pick's business
		}
		if got != want || (gotErr == nil) != (wantErr == nil) ||
			(gotErr != nil && gotErr.Error() != wantErr.Error()) {
			t.Fatalf("ParseTimestamp(%q) = %d, %v; the loop gives %d, %v", s, got, gotErr, want, wantErr)
		}
		trimmed := strings.TrimSpace(s)
		if rest, loc := splitZoneName(trimmed); loc != nil {
			trimmed = rest
		}
		layout := tsLayoutFor(trimmed)
		if layout == "" {
			continue
		}
		if !slices.Contains(tsLayouts, layout) {
			t.Fatalf("tsLayoutFor(%q) = %q, not in tsLayouts", trimmed, layout)
		}
		if _, err := time.Parse(layout, trimmed); err != nil {
			continue
		}
		picked++
		for _, earlier := range tsLayouts[:slices.Index(tsLayouts, layout)] {
			if _, err := time.Parse(earlier, trimmed); err == nil {
				t.Fatalf("%q: picked %q but the earlier %q parses it too", trimmed, layout, earlier)
			}
		}
	}
	if picked < 200 {
		t.Fatalf("the pick parsed only %d inputs; the corpus no longer exercises it", picked)
	}
	// The common forms, picked right, allocate nothing; each used to
	// cost a *time.ParseError per layout tried before the right one.
	for _, s := range []string{"2024-01-02 03:04:05", "2024-01-02T03:04:05.123456", "2024-01-02T03:04:05Z", "2024-01-02", "2024-01-02 03:04:05+00"} {
		if allocs := testing.AllocsPerRun(50, func() { ParseTimestamp(s) }); allocs != 0 {
			t.Errorf("ParseTimestamp(%q) allocates %v times, want 0", s, allocs)
		}
	}
}
