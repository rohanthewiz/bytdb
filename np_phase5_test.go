package bytdb

// Regression tests for neon-relia-perf Phase 5 (core engine and tuple
// hot-path performance). Each change there is a pure speed-up, so the
// tests pin two things: that results are exactly what the slower code
// produced, and that the allocations the change removed stay removed.

import (
	"errors"
	"fmt"
	"math"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/rohanthewiz/bytdb/decimal"
	"github.com/rohanthewiz/bytdb/tuple"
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

// TestNP37IndexEntryAllocs: resolving an index entry costs at most one
// allocation (the row key string) on top of fetching and decoding the
// row itself. Before NP-37 it cost about four more — the entry's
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
		row, err := rowFromIndexEntry(tx.tx, desc, idx, key, val, need, nil)
		if err != nil || row.Vals[0] != int64(1000) {
			t.Fatalf("%s: resolved to %v, %v", name, row.Vals, err)
		}
		got := testing.AllocsPerRun(100, func() {
			rowFromIndexEntry(tx.tx, desc, idx, key, val, need, nil) //nolint:errcheck
		})
		if got > base+1 {
			t.Fatalf("%s: resolving an entry allocates %v times, the row alone %v; want at most one more", name, got, base)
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
