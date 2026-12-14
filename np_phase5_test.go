package bytdb

// Regression tests for neon-relia-perf Phase 5 (core engine and tuple
// hot-path performance). Each change there is a pure speed-up, so the
// tests pin two things: that results are exactly what the slower code
// produced, and that the allocations the change removed stay removed.

import (
	"fmt"
	"math"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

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
	need := []bool{false, false, false, true} // a narrow read, as SQL passes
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
		row, err := rowFromIndexEntry(tx.tx, desc, idx, key, val, need)
		if err != nil || row.Vals[0] != int64(1000) {
			t.Fatalf("%s: resolved to %v, %v", name, row.Vals, err)
		}
		got := testing.AllocsPerRun(100, func() {
			rowFromIndexEntry(tx.tx, desc, idx, key, val, need) //nolint:errcheck
		})
		if got > base+1 {
			t.Fatalf("%s: resolving an entry allocates %v times, the row alone %v; want at most one more", name, got, base)
		}
	}
}
