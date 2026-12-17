package sql

// Phase 6 (neon-relia-perf, SQL planner & executor performance) tests.
//
// NP-42: hash keys for hash joins, GROUP BY, DISTINCT and the IN probes
// are built without allocating; GROUP BY without a GROUP BY clause skips
// the group map; one-key GROUP BYs and int hash joins key their maps by
// the value itself; string_agg without ORDER BY streams into a builder,
// and with one ORDER BY key keeps it inline.

import (
	"bytes"
	"fmt"
	"math"
	"math/rand/v2"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/rohanthewiz/bytdb"
	"github.com/rohanthewiz/bytdb/tuple"
)

// np42OldHashKey is hashKey as it was before NP-42: normalize into a
// copy of vals, then tuple.Encode. The new appender must write exactly
// these bytes — group order, DISTINCT and set operations all read them.
func np42OldHashKey(vals ...any) ([]byte, error) {
	norm := vals
	for i, v := range vals {
		nv, changed := hashNorm(v)
		if !changed {
			continue
		}
		if &norm[0] == &vals[0] {
			norm = append([]any(nil), vals...)
		}
		norm[i] = nv
	}
	return tuple.Encode(norm...)
}

// np42OldJoinKey is hashJoinKey as it was before NP-42 (per value
// normalization onto the float line, then tuple.Encode).
func np42OldJoinKey(vals []any) (string, bool) {
	ks := make([]any, len(vals))
	for i, v := range vals {
		if v == nil {
			return "", false
		}
		switch n := v.(type) {
		case int64:
			v = float64(n)
		case float64:
			if math.IsNaN(n) {
				v = nanKey
			}
		case bytdb.Decimal:
			if n.IsNaN() {
				v = nanKey
			} else {
				v = n.Float64()
			}
		}
		ks[i] = v
	}
	kb, err := tuple.Encode(ks...)
	if err != nil {
		return "", false
	}
	return string(kb), true
}

// np42OldJoinNorm is one value's pre-NP-42 join-key form, boxed: the
// float line's fold without the key slice and encode around it.
func np42OldJoinNorm(v any) any {
	switch n := v.(type) {
	case int64:
		return float64(n)
	case float64:
		if math.IsNaN(n) {
			return nanKey
		}
	case bytdb.Decimal:
		if n.IsNaN() {
			return nanKey
		}
		return n.Float64()
	}
	return v
}

func np42Dec(t testing.TB, s string) bytdb.Decimal {
	t.Helper()
	d, err := bytdb.ParseDecimal(s)
	if err != nil {
		t.Fatal(err)
	}
	return d
}

// np42KeyCorpus is every kind of value a key can hold, with the edges
// each fold has: integral and not, the int64 range's ends, the special
// floats and numerics, -0, and the types that share a tag (string,
// jsonb) or fold (citext).
func np42KeyCorpus(t testing.TB) []any {
	iv, err := bytdb.ParseInterval("1 mon 2 days")
	if err != nil {
		t.Fatal(err)
	}
	return []any{
		nil, true, false,
		int64(0), int64(1), int64(-1), int64(255), int64(256), int64(math.MaxInt64), int64(math.MinInt64),
		int64(1 << 53), int64(1<<53 + 1),
		0.0, math.Copysign(0, -1), 1.0, -1.0, 2.5, -2.5, 1e300, math.Inf(1), math.Inf(-1), math.NaN(),
		float64(1 << 62), -float64(1 << 63), float64(1 << 63), 9.007199254740993e15,
		np42Dec(t, "0"), np42Dec(t, "1.00"), np42Dec(t, "-7"), np42Dec(t, "2.5"), np42Dec(t, "1e30"),
		np42Dec(t, "123456789012345678901234567890.5"), np42Dec(t, "NaN"), np42Dec(t, "Infinity"), np42Dec(t, "-Infinity"),
		"", "a", "ab", "a\x00", "a\x01", "\xff", strings.Repeat("x", 100),
		[]byte{}, []byte{0, 1, 2}, nanKey,
		bytdb.CIText("Abc"), bytdb.CIText("abc"),
		bytdb.JSONB(`{"a": 1}`), bytdb.JSONB(`{"a": 1.0}`), bytdb.JSONB(`"s"`),
		iv,
	}
}

// TestNP42HashKeyMatchesNorm: appendHashKey writes hashNorm's form byte
// for byte (the pre-NP-42 hashKey), alone, in pairs and onto a prefix,
// and allocates nothing into a buffer with room.
func TestNP42HashKeyMatchesNorm(t *testing.T) {
	corpus := np42KeyCorpus(t)
	prefix := []byte("prefix")
	for _, a := range corpus {
		want, err := np42OldHashKey(a)
		if err != nil {
			t.Fatalf("old hashKey(%#v): %v", a, err)
		}
		got, err := hashKey(a)
		if err != nil || !bytes.Equal(got, want) {
			t.Errorf("hashKey(%#v) = %x, %v; want %x", a, got, err, want)
		}
		got, err = appendHashKey(slices.Clone(prefix), []any{a})
		if err != nil || !bytes.Equal(got, append(slices.Clone(prefix), want...)) {
			t.Errorf("appendHashKey(prefix, %#v) = %x, %v", a, got, err)
		}
		for _, b := range corpus {
			want, _ := np42OldHashKey(a, b)
			if got, err := hashKey(a, b); err != nil || !bytes.Equal(got, want) {
				t.Errorf("hashKey(%#v, %#v) = %x, %v; want %x", a, b, got, err, want)
			}
		}
	}
	// The folds: 1, 1.0 and 1.00::numeric are one key; NaNs of both
	// types are one key; numeric's infinities are float8's.
	same := func(a, b any) {
		ka, _ := hashKey(a)
		kb, _ := hashKey(b)
		if !bytes.Equal(ka, kb) {
			t.Errorf("hashKey(%#v) != hashKey(%#v)", a, b)
		}
	}
	same(int64(1), 1.0)
	same(int64(1), np42Dec(t, "1.00"))
	same(math.NaN(), np42Dec(t, "NaN"))
	same(math.Inf(-1), np42Dec(t, "-Infinity"))

	// Into a buffer with room, the builder allocates nothing of its own:
	// the folds are typed, the special values pre-boxed, the rest passed
	// as the interface they already are. What is left is what the value
	// itself costs to fold and encode — a wide numeric's integer test and
	// digits, citext's case fold, jsonb's key form — measured as the old
	// per-value normalization plus the encode, without the key slice,
	// the copy of vals and the fresh buffer the old hashKey added; for
	// every other value the builder's count is 0.
	buf := make([]byte, 0, 256)
	for _, v := range corpus {
		vals := []any{v, v}
		enc := testing.AllocsPerRun(50, func() {
			n1, _ := hashNorm(v) // once per key value, as the builder folds each
			n2, _ := hashNorm(v)
			buf, _ = tuple.Append(buf[:0], n1, n2)
		})
		if a := testing.AllocsPerRun(50, func() { buf, _ = appendHashKey(buf[:0], vals) }); a > enc {
			t.Errorf("appendHashKey(%#v): %v allocations, the encoder alone %v", v, a, enc)
		}
	}
	for _, v := range []any{nil, true, int64(1 << 40), 2.0, 2.5, math.NaN(), math.Inf(1), "abc", []byte("abc"),
		np42Dec(t, "7"), np42Dec(t, "2.5"), np42Dec(t, "NaN"), np42Dec(t, "-Infinity")} {
		vals := []any{v, v}
		if a := testing.AllocsPerRun(50, func() { buf, _ = appendHashKey(buf[:0], vals) }); a != 0 {
			t.Errorf("appendHashKey(%#v): %v allocations, want 0", v, a)
		}
	}
}

// TestNP42JoinKeyMatchesOld: appendJoinKeys (and the hashJoinKey string
// form) write the pre-NP-42 join key byte for byte, refuse the same rows,
// and allocate nothing into a buffer with room.
func TestNP42JoinKeyMatchesOld(t *testing.T) {
	corpus := np42KeyCorpus(t)
	one := []hashEqKey{{innerOrd: 0, srcOrd: 1}}
	two := []hashEqKey{{innerOrd: 0, srcOrd: 2}, {innerOrd: 1, srcOrd: 3}}
	for _, a := range corpus {
		want, wantOK := np42OldJoinKey([]any{a})
		for _, inner := range []bool{true, false} {
			row := []any{a, a}
			got, ok := appendJoinKeys(nil, row, one, inner)
			if ok != wantOK || (ok && string(got) != want) {
				t.Errorf("appendJoinKeys(%#v, inner=%v) = %x, %v; want %x, %v", a, inner, got, ok, want, wantOK)
			}
		}
		if got, ok := hashJoinKey([]any{a}, func(hashEqKey) int { return 0 }, []hashEqKey{{}}); ok != wantOK || got != want {
			t.Errorf("hashJoinKey(%#v) = %x, %v; want %x, %v", a, got, ok, want, wantOK)
		}
		for _, b := range corpus {
			want, wantOK := np42OldJoinKey([]any{a, b})
			got, ok := appendJoinKeys(nil, []any{a, b, a, b}, two, false)
			if ok != wantOK || (ok && string(got) != want) {
				t.Errorf("appendJoinKeys(%#v, %#v) = %x, %v; want %x, %v", a, b, got, ok, want, wantOK)
			}
		}
	}
	// As for appendHashKey: nothing beyond the encoder's own cost, and
	// nothing at all for the plain values and every number.
	buf := make([]byte, 0, 256)
	for _, v := range corpus {
		row := []any{v, v, v, v}
		enc := testing.AllocsPerRun(50, func() {
			buf, _ = tuple.Append(buf[:0], np42OldJoinNorm(v), np42OldJoinNorm(v))
		})
		if a := testing.AllocsPerRun(50, func() { buf, _ = appendJoinKeys(buf[:0], row, two, true) }); a > enc {
			t.Errorf("appendJoinKeys(%#v): %v allocations, the encoder alone %v", v, a, enc)
		}
	}
	for _, v := range []any{true, int64(1 << 40), 2.0, 2.5, math.NaN(), "abc", []byte("abc"),
		np42Dec(t, "7"), np42Dec(t, "2.5"), np42Dec(t, "NaN"), np42Dec(t, "-Infinity")} {
		row := []any{v, v, v, v}
		if a := testing.AllocsPerRun(50, func() { buf, _ = appendJoinKeys(buf[:0], row, two, true) }); a != 0 {
			t.Errorf("appendJoinKeys(%#v): %v allocations, want 0", v, a)
		}
	}
}

// np42Pool is the value pool the randomized grouper and join-table runs
// draw from: mostly a few ints, strings and NULL, plus every value that
// forces a specialized mode back to the generic keys.
func np42Pool(t testing.TB) (ints, strs, slips []any) {
	ints = []any{int64(-3), int64(0), int64(1), int64(2), int64(300), int64(1 << 60), int64(1<<60 + 1)}
	strs = []any{"", "a", "b", "a\x00", "a\x01", "\xff", "ab"}
	slips = []any{1.0, 2.5, math.NaN(), np42Dec(t, "2"), np42Dec(t, "0.5"), float64(1 << 60),
		bytdb.JSONB(`"a"`), bytdb.CIText("A"), []byte("a"), true}
	return ints, strs, slips
}

// np42Groups feeds keys through a one-key grouper and returns, per input
// row, the index of its group in sorted() order, and the sorted groups'
// key values.
func np42Groups(t *testing.T, keys []any, specialize bool) ([]int, []any) {
	t.Helper()
	old := specializeGroups
	specializeGroups = specialize
	defer func() { specializeGroups = old }()
	q := &aggQuery{keys: []aggKey{{ord: 0}}, grouping: 1}
	gr := newGrouper(q)
	of := make([]*group, len(keys))
	for i, k := range keys {
		gr.keyVals[0] = k
		g, isNew, err := gr.find([]any{k})
		if err != nil {
			t.Fatal(err)
		}
		if isNew != (gr.n > 0 && !slices.Contains(of[:i], g)) {
			t.Fatalf("row %d (%#v): isNew %v disagrees with the groups seen", i, k, isNew)
		}
		of[i] = g
	}
	sorted := gr.sorted()
	if len(sorted) != gr.n {
		t.Fatalf("sorted() has %d groups, n = %d", len(sorted), gr.n)
	}
	pos := make(map[*group]int, len(sorted))
	kvs := make([]any, len(sorted))
	for i, g := range sorted {
		pos[g] = i
		kvs[i] = g.keyVals[0]
	}
	idx := make([]int, len(keys))
	for i, g := range of {
		idx[i] = pos[g]
	}
	return idx, kvs
}

// TestNP42GrouperModes: the one-key grouper modes (ints, strings, NULL
// aside) and their switch to the generic keys group every row exactly as
// the generic grouper does, and return the groups in the same order —
// over runs that stay specialized, and runs where a float, numeric,
// jsonb, citext, bytes or bool arrives part-way (before, after or
// between NULLs).
func TestNP42GrouperModes(t *testing.T) {
	ints, strs, slips := np42Pool(t)
	r := rand.New(rand.NewPCG(42, 42))
	pick := func(p []any) any { return p[r.IntN(len(p))] }
	cases := map[string][]any{
		"empty":     nil,
		"nulls":     {nil, nil},
		"ints":      {int64(2), nil, int64(-3), int64(2), int64(300), nil},
		"strs":      {"b", "a", nil, "a\x00", "", "b", "\xff", "a\x01"},
		"int→float": {int64(2), nil, int64(1), 2.0, 1.5, int64(1)},
		"str→jsonb": {"a", nil, "b", bytdb.JSONB(`"a"`), "a"},
		"null→dec":  {nil, np42Dec(t, "2"), int64(2), nil},
		"bigints":   {int64(1 << 60), int64(1<<60 + 1), float64(1 << 60)},
	}
	for i := range 300 {
		n := r.IntN(60)
		keys := make([]any, n)
		for j := range keys {
			switch x := r.IntN(20); {
			case x == 0:
				keys[j] = nil
			case x == 1 && i%3 == 0:
				keys[j] = pick(slips)
			case i%2 == 0:
				keys[j] = pick(ints)
			default:
				keys[j] = pick(strs)
			}
		}
		cases[fmt.Sprintf("random%d", i)] = keys
	}
	for name, keys := range cases {
		gotIdx, gotKV := np42Groups(t, keys, true)
		wantIdx, wantKV := np42Groups(t, keys, false)
		if !reflect.DeepEqual(gotIdx, wantIdx) || !np42SameVals(gotKV, wantKV) {
			t.Errorf("%s %#v:\n specialized %v %#v\n generic     %v %#v", name, keys, gotIdx, gotKV, wantIdx, wantKV)
		}
	}
}

// np42SameVals compares key values, NaN equal to NaN.
func np42SameVals(a, b []any) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		fa, okA := a[i].(float64)
		fb, okB := b[i].(float64)
		if okA && okB && math.IsNaN(fa) && math.IsNaN(fb) {
			continue
		}
		if !reflect.DeepEqual(a[i], b[i]) {
			return false
		}
	}
	return true
}

// np42Probe builds a one-key join table over build and returns, per
// probe, the ids (column 1) of the bucket's rows that ON's equality
// keeps. A bucket is only a superset of the matches (the float line
// merges ints above 2^53), so the comparison the join makes next is
// applied here too: that is what the two table modes must agree on.
func np42Probe(t *testing.T, build, probes []any, ints bool) [][]int64 {
	t.Helper()
	keys := []hashEqKey{{innerOrd: 0, srcOrd: 0}}
	tbl := newJoinTable(keys, ints)
	for i, v := range build {
		tbl.add([]any{v, int64(i)}, i%2 == 0) // every other row lent: copied on the way in
	}
	out := make([][]int64, len(probes))
	for i, v := range probes {
		for _, row := range tbl.rows([]any{v}) {
			if c, ok := compareVals(row[0], v); ok && c == 0 {
				out[i] = append(out[i], row[1].(int64))
			}
		}
	}
	return out
}

// TestNP42JoinTableModes: the int-key join table finds exactly the
// generic table's bucket for every probe, in the same order, while every
// value is an int64 or NULL; and once a float, numeric or NaN arrives on
// either side (a slip) it moves to the float line and finds the same
// rows from then on. Ints above 2^53 that round to one float64 merge on
// the move, so there only the set of rows is compared.
func TestNP42JoinTableModes(t *testing.T) {
	ints, _, slips := np42Pool(t)
	slips = slips[:6] // the numeric slips: a join is typed, so text never meets an int
	r := rand.New(rand.NewPCG(7, 42))
	draw := func(n int, slip bool) []any {
		vs := make([]any, n)
		for i := range vs {
			switch x := r.IntN(12); {
			case x == 0:
				vs[i] = nil
			case x == 1 && slip:
				vs[i] = slips[r.IntN(len(slips))]
			default:
				vs[i] = ints[r.IntN(len(ints))]
			}
		}
		return vs
	}
	for i := range 400 {
		slipBuild, slipProbe := i%4 == 1, i%4 == 2
		build, probes := draw(r.IntN(40), slipBuild), draw(r.IntN(40), slipProbe)
		got := np42Probe(t, build, probes, true)
		want := np42Probe(t, build, probes, false)
		for p := range probes {
			g, w := slices.Clone(got[p]), slices.Clone(want[p])
			if slipBuild || slipProbe {
				slices.Sort(g)
				slices.Sort(w)
			}
			if !slices.Equal(g, w) {
				t.Fatalf("run %d probe %#v: int-key %v, generic %v (build %#v)", i, probes[p], got[p], want[p], build)
			}
		}
	}
	// The merge on the move: 2^60 and 2^60+1 are two int buckets but one
	// float key, so a float probe after the move sees both.
	got := np42Probe(t, []any{int64(1 << 60), int64(1<<60 + 1), int64(5)}, []any{int64(1 << 60), float64(1 << 60), int64(5)}, true)
	if want := [][]int64{{0}, {0, 1}, {2}}; !reflect.DeepEqual(got, want) {
		t.Errorf("merge on the move: got %v, want %v", got, want)
	}
}

// np42Both runs q with the one-key grouper modes and the int-key join
// tables on and off, and fails unless both give exactly want (ordered).
func np42Both(t *testing.T, d *DB, q string, want [][]any) {
	t.Helper()
	g, j := specializeGroups, specializeJoins
	defer func() { specializeGroups, specializeJoins = g, j }()
	for _, on := range []bool{true, false} {
		specializeGroups, specializeJoins = on, on
		res, err := d.Exec(q)
		if err != nil {
			t.Fatalf("specialized=%v %s: %v", on, q, err)
		}
		if !reflect.DeepEqual(res.Rows, want) {
			t.Fatalf("specialized=%v %s\n got: %#v\nwant: %#v", on, q, res.Rows, want)
		}
	}
}

// TestNP42GroupByAndJoinSQL pins grouping and hash-join results through
// SQL, with the specialized maps on and off: group order (NULL first,
// then ascending), NULL keys, expression keys, two keys, a grouped
// primary key's dependent columns, the ungrouped one-group path over
// zero rows, and hash joins over int, date, mixed int/float and text
// keys, LEFT JOIN, NULL keys and a catalog oid join.
func TestNP42GroupByAndJoinSQL(t *testing.T) {
	d := openDB(t)
	exec(t, d, `create table g (id int primary key, k int, s text, f float, dt date)`)
	exec(t, d, `insert into g values
		(1, 3, 'b', 1.5, '2024-01-02'), (2, null, 'a', 2, '2024-01-01'), (3, 1, null, 1.5, null),
		(4, 3, 'b', null, '2024-01-02'), (5, 1, 'a', 3, '2024-01-03'), (6, null, null, 2, '2024-01-01'),
		(7, -2, '', 0, '2024-01-03')`)
	exec(t, d, `create table h (hk int, hs text, hf float, hdt date, hid int primary key)`) // no index on the join columns
	exec(t, d, `insert into h values (3, 'b', 3, '2024-01-02', 10), (1, 'a', 1.5, '2024-01-03', 11),
		(3, 'x', 2, null, 12), (null, null, null, '2024-01-01', 13), (7, '', 0, '2024-01-01', 14)`)

	np42Both(t, d, `select k, count(*), sum(id) from g group by k`, [][]any{
		{nil, int64(2), int64(8)}, {int64(-2), int64(1), int64(7)}, {int64(1), int64(2), int64(8)}, {int64(3), int64(2), int64(5)}})
	np42Both(t, d, `select s, count(*) from g group by s`, [][]any{
		{nil, int64(2)}, {"", int64(1)}, {"a", int64(2)}, {"b", int64(2)}})
	// Key-byte order, which is not numeric order for floats: integral
	// floats fold to int keys (hashKey), and the int tag sorts below the
	// float tag, so 1.5 comes after 3. That predates NP-42; SQL leaves
	// the order of a GROUP BY without ORDER BY unspecified.
	np42Both(t, d, `select f, count(*) from g group by f`, [][]any{
		{nil, int64(1)}, {0.0, int64(1)}, {2.0, int64(2)}, {3.0, int64(1)}, {1.5, int64(2)}})
	np42Both(t, d, `select k * 2, count(*) from g group by k * 2`, [][]any{
		{nil, int64(2)}, {int64(-4), int64(1)}, {int64(2), int64(2)}, {int64(6), int64(2)}})
	np42Both(t, d, `select k, s, count(*) from g group by k, s`, [][]any{
		{nil, nil, int64(1)}, {nil, "a", int64(1)}, {int64(-2), "", int64(1)},
		{int64(1), nil, int64(1)}, {int64(1), "a", int64(1)}, {int64(3), "b", int64(2)}})
	np42Both(t, d, `select id, k, s from g where id < 3 group by id`, [][]any{{int64(1), int64(3), "b"}, {int64(2), nil, "a"}})
	// A date is its int64 day count in a Go result (19723 = 2024-01-01),
	// so it groups through the int map.
	np42Both(t, d, `select dt, count(*) from g group by dt`, [][]any{
		{nil, int64(1)}, {int64(19723), int64(2)}, {int64(19724), int64(2)}, {int64(19725), int64(2)}})
	np42Both(t, d, `select count(*), sum(k), string_agg(s, ',') from g where id > 100`, [][]any{{int64(0), nil, nil}})
	np42Both(t, d, `select count(*), sum(k) from g`, [][]any{{int64(7), int64(6)}})

	// Hash joins: int = int (int-key table), date = date (int-key), int =
	// float (float line), text = text, LEFT JOIN with misses and NULLs.
	np42Both(t, d, `select g.id, h.hid from g join h on h.hk = g.k order by 1, 2`, [][]any{
		{int64(1), int64(10)}, {int64(1), int64(12)}, {int64(3), int64(11)}, {int64(4), int64(10)}, {int64(4), int64(12)}, {int64(5), int64(11)}})
	np42Both(t, d, `select g.id, h.hid from g join h on h.hdt = g.dt order by 1, 2`, [][]any{
		{int64(1), int64(10)}, {int64(2), int64(13)}, {int64(2), int64(14)}, {int64(4), int64(10)}, {int64(5), int64(11)},
		{int64(6), int64(13)}, {int64(6), int64(14)}, {int64(7), int64(11)}})
	np42Both(t, d, `select g.id, h.hid from g join h on h.hf = g.k order by 1, 2`, [][]any{
		{int64(1), int64(10)}, {int64(4), int64(10)}})
	np42Both(t, d, `select g.id, h.hid from g join h on h.hk = g.f order by 1, 2`, [][]any{
		{int64(5), int64(10)}, {int64(5), int64(12)}})
	np42Both(t, d, `select g.id, h.hid from g join h on h.hs = g.s order by 1, 2`, [][]any{
		{int64(1), int64(10)}, {int64(2), int64(11)}, {int64(4), int64(10)}, {int64(5), int64(11)}, {int64(7), int64(14)}})
	np42Both(t, d, `select g.id, h.hid from g left join h on h.hk = g.k order by 1, 2`, [][]any{
		{int64(1), int64(10)}, {int64(1), int64(12)}, {int64(2), nil}, {int64(3), int64(11)}, {int64(4), int64(10)},
		{int64(4), int64(12)}, {int64(5), int64(11)}, {int64(6), nil}, {int64(7), nil}})
	np42Both(t, d, `select count(*) from g join h on h.hk = g.k join h h2 on h2.hs = h.hs`, [][]any{{int64(6)}})
	np42Both(t, d, `select a.attname from pg_attribute a join pg_class c on c.oid = a.attrelid
		where c.relname = 'h' and a.attnum > 0 order by a.attnum`, [][]any{{"hk"}, {"hs"}, {"hf"}, {"hdt"}, {"hid"}})

	// The same per-row probes NP-42 moved onto stack buffers: count
	// DISTINCT, IN lists, IN subqueries, DISTINCT, set operations.
	np42Both(t, d, `select count(distinct k), count(distinct s), count(distinct f) from g`, [][]any{{int64(3), int64(3), int64(4)}})
	np42Both(t, d, `select id from g where k in (1, 3) order by id`, [][]any{{int64(1)}, {int64(3)}, {int64(4)}, {int64(5)}})
	np42Both(t, d, `select id from g where k in (select hk from h) order by id`, [][]any{{int64(1)}, {int64(3)}, {int64(4)}, {int64(5)}})
	np42Both(t, d, `select distinct k from g order by k`, [][]any{{int64(-2)}, {int64(1)}, {int64(3)}, {nil}})
	np42Both(t, d, `select k from g intersect select hk from h order by 1`, [][]any{{int64(1)}, {int64(3)}, {nil}})
	np42Both(t, d, `select k from g except all select hk from h order by 1`, [][]any{{int64(-2)}, {int64(1)}, {nil}})
	np42Both(t, d, `select array(select distinct s from g order by 1)`, [][]any{{`{"",a,b,NULL}`}})
}

// TestNP42StringAgg pins string_agg through both of its paths: streamed
// (no ORDER BY in the call) and held (ORDER BY, one key inline or
// several in a slice). The streamed result must be what the held items
// joined: NULL over zero or all-NULL input, the empty string for one
// empty value, each later value preceded by its own row's delimiter (a
// NULL delimiter joins with nothing), FILTER and DISTINCT applied
// first, citext as text. Window frames use it too: a running frame reads the builder
// after every row.
func TestNP42StringAgg(t *testing.T) {
	d := openDB(t)
	exec(t, d, `create table sa (id int primary key, g int, s text, sep text, c citext)`)
	exec(t, d, `insert into sa values
		(1, 1, 'x', '-', 'Ab'), (2, 1, null, '+', null), (3, 1, '', null, 'cD'), (4, 1, 'y', '/', 'Ab'),
		(5, 2, null, ',', null), (6, 3, '', ',', ''), (7, 4, 'z', ',', 'Q'), (8, 4, 'x', ';', 'q')`)

	wantRows(t, d, `select g, string_agg(s, sep) from sa group by g`, [][]any{
		{int64(1), "x/y"}, {int64(2), nil}, {int64(3), ""}, {int64(4), "z;x"}})
	wantRows(t, d, `select g, string_agg(s, ',') from sa group by g`, [][]any{
		{int64(1), "x,,y"}, {int64(2), nil}, {int64(3), ""}, {int64(4), "z,x"}})
	wantRows(t, d, `select string_agg(s, ',') from sa where id > 100`, [][]any{{nil}})
	wantRows(t, d, `select string_agg(s, ',') from sa`, [][]any{{"x,,y,,z,x"}})
	wantRows(t, d, `select string_agg(s, ',') filter (where id <> 1) from sa`, [][]any{{",y,,z,x"}})
	wantRows(t, d, `select string_agg(distinct s, '|') from sa`, [][]any{{"x||y|z"}})
	wantRows(t, d, `select g, string_agg(c, '.') from sa group by g`, [][]any{
		{int64(1), "Ab.cD.Ab"}, {int64(2), nil}, {int64(3), ""}, {int64(4), "Q.q"}})
	wantRows(t, d, `select string_agg(s, c) from sa where g = 1`, [][]any{{"xcDAby"}})

	// Held: one ORDER BY key (inline), two keys (slice), DESC and NULLS.
	wantRows(t, d, `select g, string_agg(s, ',' order by s) from sa group by g`, [][]any{
		{int64(1), ",x,y"}, {int64(2), nil}, {int64(3), ""}, {int64(4), "x,z"}})
	wantRows(t, d, `select string_agg(s, ',' order by g desc, s) from sa`, [][]any{{"x,z,,,x,y"}})
	wantRows(t, d, `select string_agg(s, ',' order by sep nulls first) from sa`, [][]any{{",,z,x,y,x"}})

	// Windows: a running frame (the builder read after every row), a
	// partitioned one, and a sliding frame (rebuilt per row).
	wantRows(t, d, `select id, string_agg(s, ',') over (order by id) from sa order by id`, [][]any{
		{int64(1), "x"}, {int64(2), "x"}, {int64(3), "x,"}, {int64(4), "x,,y"},
		{int64(5), "x,,y"}, {int64(6), "x,,y,"}, {int64(7), "x,,y,,z"}, {int64(8), "x,,y,,z,x"}})
	wantRows(t, d, `select id, string_agg(s, sep) over (partition by g order by id) from sa order by id`, [][]any{
		{int64(1), "x"}, {int64(2), "x"}, {int64(3), "x"}, {int64(4), "x/y"},
		{int64(5), nil}, {int64(6), ""}, {int64(7), "z"}, {int64(8), "z;x"}})
	wantRows(t, d, `select id, string_agg(s, ',') over (order by id rows between 1 preceding and current row) from sa order by id`, [][]any{
		{int64(1), "x"}, {int64(2), "x"}, {int64(3), ""}, {int64(4), ",y"},
		{int64(5), "y"}, {int64(6), ""}, {int64(7), ",z"}, {int64(8), "z,x"}})

	// Which path each call takes.
	for _, c := range []struct {
		order  int
		stream bool
	}{{0, true}, {1, false}, {2, false}} {
		a := accum{fn: AggStringAgg, spec: &accumSpec{order: make([]aggSortKey, c.order)}}
		if a.streams() != c.stream {
			t.Errorf("string_agg with %d ORDER BY keys: streams() = %v", c.order, a.streams())
		}
	}
	if a := (accum{fn: AggStringAgg}); !a.streams() {
		t.Error("string_agg without a spec (scalar subquery) should stream")
	}
	if a := (accum{fn: AggArrayAgg}); a.streams() {
		t.Error("array_agg must not stream")
	}
}

// np42PerRow is the allocations per input row a query costs, measured as
// the difference between the same query over two tables of n and 2n rows
// (so fixed per-statement and per-group costs cancel).
func np42PerRow(t *testing.T, d *DB, q string, n int) float64 {
	t.Helper()
	run := func(table string) float64 {
		sq := strings.ReplaceAll(q, "$T", table)
		if _, err := d.Exec(sq); err != nil {
			t.Fatalf("%s: %v", sq, err)
		}
		return testing.AllocsPerRun(5, func() {
			if _, err := d.Exec(sq); err != nil {
				t.Fatal(err)
			}
		})
	}
	small, large := run("pr1"), run("pr2")
	return (large - small) / float64(n)
}

// TestNP42AllocsPerRow: a row of an existing group, a hash-join probe
// that misses, a count(DISTINCT) input, an IN-subquery probe and the
// held item of a one-key ORDER BY string_agg cost no allocation of
// their own. The columns hold ints below 256 (boxed without allocating)
// and the primary key is not read, so a scanned row costs nothing to
// decode either; before NP-42 each of these paid 2–5 allocations per
// row for its key (one, the keys slice, for string_agg).
func TestNP42AllocsPerRow(t *testing.T) {
	const n = 1000
	d := openDB(t)
	for i, size := range []int{n, 2 * n} {
		tbl := fmt.Sprintf("pr%d", i+1)
		exec(t, d, `create table `+tbl+` (id int primary key, k int, v int, s text)`)
		var sb strings.Builder
		sb.WriteString(`insert into ` + tbl + ` values `)
		for r := range size {
			if r > 0 {
				sb.WriteByte(',')
			}
			fmt.Fprintf(&sb, "(%d, %d, %d, 's%d')", r+1000, r%7, r%100, r%3)
		}
		exec(t, d, sb.String())
	}
	exec(t, d, `create table pru (uk int, upk int primary key)`) // unindexed join column
	exec(t, d, `insert into pru values (200, 1), (201, 2), (202, 3), (203, 4)`)

	for _, c := range []struct {
		name, q string
		max     float64
	}{
		{"group by int", `select k, count(*), sum(v) from $T group by k`, 0.05},
		{"group by two", `select k, v, count(*) from $T group by k, v`, 0.05 + 100.0/n*2}, // 100 more groups
		{"ungrouped", `select count(*), sum(v) from $T`, 0.05},
		{"hash join miss", `select count(*) from $T t join pru u on u.uk = t.k`, 0.05},
		{"count distinct", `select count(distinct v) from $T`, 0.05},
		{"in subquery", `select count(*) from $T where k in (select uk from pru)`, 0.05},
	} {
		if got := np42PerRow(t, d, c.q, n); got > c.max {
			t.Errorf("%s: %.3f allocations per row, want <= %.3f", c.name, got, c.max)
		}
	}
	// string_agg ORDER BY one key holds each item, and decoding s costs
	// what it costs: count(s) over the same rows measures that, and the
	// held item adds nothing on top (the items slice grows by doubling).
	base := np42PerRow(t, d, `select k, count(s) from $T group by k`, n)
	held := np42PerRow(t, d, `select k, string_agg(s, ',' order by v) from $T group by k`, n)
	if held > base+0.1 {
		t.Errorf("string_agg ORDER BY one key: %.3f allocations per row, decoding alone %.3f", held, base)
	}
}

// FuzzNP42HashKey holds the allocation-free key builders to the
// pre-NP-42 encodings over arbitrary ints, floats (any bit pattern),
// strings and numerics, alone and paired.
func FuzzNP42HashKey(f *testing.F) {
	f.Add(int64(1), math.Float64bits(1.0), "a", "1.00")
	f.Add(int64(math.MinInt64), math.Float64bits(math.NaN()), "", "NaN")
	f.Add(int64(1<<53+1), math.Float64bits(math.Copysign(0, -1)), "a\x00b", "-Infinity")
	f.Add(int64(-1), math.Float64bits(9.2233720368547758e18), "\xff\x00", "123456789012345678901234567890.25")
	f.Fuzz(func(t *testing.T, n int64, fbits uint64, s, ds string) {
		vals := []any{n, math.Float64frombits(fbits), s, nil}
		if d, err := bytdb.ParseDecimal(ds); err == nil {
			vals = append(vals, d)
		}
		for _, a := range vals {
			for _, b := range vals {
				want, err := np42OldHashKey(a, b)
				if err != nil {
					t.Fatalf("old hashKey(%#v, %#v): %v", a, b, err)
				}
				if got, err := hashKey(a, b); err != nil || !bytes.Equal(got, want) {
					t.Fatalf("hashKey(%#v, %#v) = %x, %v; want %x", a, b, got, err, want)
				}
				wantJ, okJ := np42OldJoinKey([]any{a, b})
				gotJ, ok := appendJoinKeys(nil, []any{a, b}, []hashEqKey{{srcOrd: 0}, {srcOrd: 1}}, false)
				if ok != okJ || (ok && string(gotJ) != wantJ) {
					t.Fatalf("appendJoinKeys(%#v, %#v) = %x, %v; want %x, %v", a, b, gotJ, ok, wantJ, okJ)
				}
			}
		}
	})
}
