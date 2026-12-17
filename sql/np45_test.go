package sql

// NP-45: expression and built-in function hot paths. Each change keeps
// an answer and finds it faster, so each test compares the new path
// against the old one, kept as the reference:
//
//	column memo        colMemoOn=false (resolve by name every row)
//	LIKE matcher       the regex likeRegex builds (buildRegexp)
//	bounded cache      its bound, promotion, and races (-race)
//	zone cache         loadZone (no cache)
//	regexp limit       matches with no limit, truncated
//	jsonb walk         jsonbWalk=false (decode with encoding/json)
//	to_char            toCharOld, the renderer before NP-45
//	translate          translateOld
//	lexer              scanQuotedOld

import (
	"encoding/json"
	"fmt"
	"math/rand"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode"
	"unicode/utf8"
	"unsafe"

	"github.com/rohanthewiz/bytdb"
)

// --- 1. column memo ---

// np45MemoQueries are statements whose expressions read columns in
// every way resolution distinguishes: unqualified and qualified names,
// a USING merge, a derived table repeating a name (ambiguous), names
// only an outer query has (correlated subqueries, at two levels), a
// grouped query's subquery reading a grouped column, window
// expressions, CASE, ORDER BY expressions, a missing column, and a
// column a later ON names before its table joins.
var np45MemoQueries = []string{
	`select a * 2 + b, s from m1 order by id`,
	`select m1.a + m2.c, m2.s, m1.s from m1 join m2 on m2.m1id = m1.id order by m1.id, m2.id`,
	`select count(*) from m1 join m2 on m2.m1id = m1.id where m1.a + m2.c > 10`,
	`select id, s from m1 join m3 using (id) order by id`,
	`select x.id from (select m1.id, m2.id from m1 join m2 on m2.m1id = m1.id) x`,
	`select id, (select count(*) from m2 where m2.m1id = m1.id and m2.c > m1.a) from m1 order by id`,
	`select id, (select max(c) from m2 where m1id = m1.id and exists (select 1 from m3 where m3.id = m2.m1id and m3.t <> m1.s)) from m1 order by id`,
	`select a, (select count(*) from m2 where m2.c > m1.a) from m1 group by a order by a`,
	`select a, sum(b), (select min(c) from m2 where c > a) from m1 group by a order by a`,
	`select id, sum(a + b) over (order by id rows between 1 preceding and current row), a * 2 from m1 order by id`,
	`select id, case when a % 2 = 0 then s when b > 3 then 'big' else null end from m1 order by id`,
	`select id from m1 order by a * b desc, id`,
	`select nosuch + 1 from m1`,
	`select m1.a from m1 join m2 on m2.c = m3.t join m3 on m3.id = m1.id`,
	`select coalesce(m2.c, -1) + m1.a from m1 left join m2 on m2.m1id = m1.id and m2.c > 5 order by 1`,
	`select string_agg(s || '-' || a, ',' order by a, s) from m1`,
	`select a, count(*) filter (where b > a) from m1 group by a order by a`,
}

func np45MemoDB(t *testing.T) *DB {
	d := openDB(t)
	exec(t, d, `create table m1 (id int primary key, a int, b float, s text)`)
	exec(t, d, `create table m2 (id int primary key, m1id int, c int, s text)`)
	exec(t, d, `create table m3 (id int primary key, t text)`)
	for i := range 40 {
		exec(t, d, fmt.Sprintf(`insert into m1 values (%d, %d, %d.5, 's%d')`, i, i%7, i%5, i%4))
		exec(t, d, fmt.Sprintf(`insert into m2 values (%d, %d, %d, 'x%d')`, i, i%13, i%9, i%3))
		if i%2 == 0 {
			exec(t, d, fmt.Sprintf(`insert into m3 values (%d, 's%d')`, i, i%5))
		}
	}
	return d
}

// TestNP45ColMemoMatchesNames runs every memo query with the memo and
// with resolution by name (the old path), comparing answers and errors.
func TestNP45ColMemoMatchesNames(t *testing.T) {
	d := np45MemoDB(t)
	for _, q := range np45MemoQueries {
		np44Same(t, d, q, &colMemoOn, false)
	}
}

// TestNP45ColMemoWrites runs writing statements, whose SET, WHERE,
// RETURNING, ON CONFLICT and CHECK expressions read columns, on two
// copies of the same data: one with the memo, one without.
func TestNP45ColMemoWrites(t *testing.T) {
	stmts := []string{
		`alter table m1 add constraint ck check (a + b < 100)`,
		`update m1 set b = b + a, s = s || a where a + b > 3 returning id, a * b, s`,
		`update m1 set a = m2.c + m1.a from m2 where m2.m1id = m1.id and m2.c > 4 returning m1.id, m1.a`,
		`insert into m3 values (1, 'n1'), (2, 'n2') on conflict (id) do update set t = excluded.t || m3.t returning id, t`,
		`delete from m2 where c * 2 > m1id returning id, c + m1id`,
		`update m1 set b = 1000 where id = 3`,
		`select id, a, b, s from m1 order by id`,
		`select id, t from m3 order by id`,
	}
	on, off := np45MemoDB(t), np45MemoDB(t)
	for _, q := range stmts {
		run := func(d *DB, memo bool) string {
			old := colMemoOn
			colMemoOn = memo
			defer func() { colMemoOn = old }()
			res, err := d.Exec(q)
			if err != nil {
				return "error: " + err.Error()
			}
			return np44Text(res, false)
		}
		if got, want := run(on, true), run(off, false); got != want {
			t.Fatalf("%s\nmemo:\n%s\nby name:\n%s", q, got, want)
		}
	}
}

// TestNP45ColMemoRemembers checks the memo itself: a node is resolved
// by name once per scope, an outer reference is never remembered, and
// the memo stops at colMemoMax.
func TestNP45ColMemoRemembers(t *testing.T) {
	desc := &bytdb.TableDesc{Name: "t", Columns: []bytdb.Column{{Name: "a"}, {Name: "b"}}}
	odesc := &bytdb.TableDesc{Name: "o", Columns: []bytdb.Column{{Name: "z"}}}
	lookup := func(name string) (*bytdb.TableDesc, [][]any) {
		if name == "o" {
			return odesc, nil
		}
		return desc, nil
	}
	sc, err := buildScope(lookup, []FromItem{{Table: "t"}})
	if err != nil {
		t.Fatal(err)
	}
	osc, err := buildScope(lookup, []FromItem{{Table: "o"}})
	if err != nil {
		t.Fatal(err)
	}
	outer := &exEnv{sc: osc, row: []any{"outer z"}}
	env := &exEnv{sc: sc, row: []any{int64(1), "x"}, outer: outer}
	b, z := &ExCol{Col: ColRef{Name: "b"}}, &ExCol{Col: ColRef{Name: "z"}}
	for row := range 3 {
		env.row = []any{int64(row), fmt.Sprint("b", row)}
		v, err := evalEx(env, b)
		if err != nil || v != fmt.Sprint("b", row) {
			t.Fatalf("row %d: b = %v, %v", row, v, err)
		}
		v, err = evalEx(env, z)
		if err != nil || v != "outer z" {
			t.Fatalf("row %d: z = %v, %v", row, v, err)
		}
	}
	if sc.colMemo == nil || len(sc.colMemo.ents) != 1 || sc.colMemo.ents[0].col != b || sc.colMemo.ents[0].ord != 1 {
		t.Fatalf("memo = %+v, want only b at ordinal 1", sc.colMemo)
	}
	if osc.colMemo != nil {
		t.Fatalf("the outer scope remembered %+v, from an inner evaluation", osc.colMemo.ents)
	}
	// A partial row (an ON condition's) errors from the memo as by name.
	env.row = env.row[:1]
	if _, err := evalEx(env, b); err == nil || !strings.Contains(err.Error(), "not yet available") {
		t.Fatalf("partial row: %v", err)
	}
	for range colMemoMax + 5 {
		env.row = []any{int64(1), "x"}
		if _, err := evalEx(env, &ExCol{Col: ColRef{Name: "a"}}); err != nil {
			t.Fatal(err)
		}
	}
	if len(sc.colMemo.ents) != colMemoMax {
		t.Fatalf("memo holds %d, want the cap %d", len(sc.colMemo.ents), colMemoMax)
	}
	// The scope keeps its pre-NP-45 size class: the memo is behind a
	// pointer (see colMemo).
	if n := unsafe.Sizeof(scope{}); n > 80 {
		t.Errorf("scope is %d bytes, past the 80-byte size class", n)
	}
}

// --- 2. LIKE ---

// TestNP45FoldOrbits pins the premise of the ASCII-folding fast path:
// under Unicode simple folding, which RE2's (?i) uses, an ASCII letter's
// orbit leaves ASCII only for k and s, and no other rune folds onto an
// ASCII one.
func TestNP45FoldOrbits(t *testing.T) {
	for r := rune(0); r < utf8.RuneSelf; r++ {
		for f := unicode.SimpleFold(r); f != r; f = unicode.SimpleFold(f) {
			if f >= utf8.RuneSelf && !strings.ContainsRune("kKsS", r) {
				t.Errorf("%q folds onto %q", r, f)
			}
		}
	}
	for r := rune(utf8.RuneSelf); r <= unicode.MaxRune; r++ {
		for f := unicode.SimpleFold(r); f != r; f = unicode.SimpleFold(f) {
			if f < utf8.RuneSelf && !strings.ContainsRune("kKsS", f) {
				t.Errorf("%U folds onto %q", r, f)
			}
		}
	}
}

// np45LikeCheck compares the matcher with the regex for one pattern
// and subject, both case modes.
func np45LikeCheck(t *testing.T, pat, s string) {
	t.Helper()
	for _, ins := range []bool{false, true} {
		k := patKey{pat: pat, like: true, insensitive: ins}
		m, merr := buildLike(k)
		re, rerr := buildRegexp(k)
		if (merr == nil) != (rerr == nil) {
			t.Fatalf("pattern %q (insensitive %v): matcher error %v, regex error %v", pat, ins, merr, rerr)
		}
		if merr != nil {
			if merr.Error() != rerr.Error() {
				t.Fatalf("pattern %q: errors %q vs %q", pat, merr, rerr)
			}
			continue
		}
		if got, want := m.match(s), re.MatchString(s); got != want {
			t.Fatalf("%q LIKE %q (insensitive %v) = %v, regex says %v (segs %q)", s, pat, ins, got, want, m.segs)
		}
	}
}

func TestNP45LikeMatchesRegex(t *testing.T) {
	cases := [][2]string{
		{"abc", "abc"}, {"abc", "abd"}, {"abc%", "abcdef"}, {"%def", "abcdef"},
		{"%cd%", "abcdef"}, {"a%a", "a"}, {"a%a", "aa"}, {"ab%ba", "aba"},
		{"%", ""}, {"", ""}, {"", "x"}, {"%%", "anything"}, {"a%b%c", "aXbYc"},
		{"a%b%c", "acb"}, {"a%b%b%c", "abbc"}, {"a%b%b%c", "abc"}, {`a\%b`, "a%b"},
		{`a\%b`, "aXb"}, {`a\_b`, "a_b"}, {`a\_b`, "aXb"}, {`\\%`, `\x`}, {`abc\`, "abc"},
		{"_bc", "abc"}, {"%b_", "abc"}, {"ABC%", "abcd"}, {"%K%", "x\u212ay"},
		{"%s%", "\u017f"}, {"%S", "ß"}, {"%é%", "café"}, {"%É%", "CAFÉ"},
		{"%\ufffd%", "a\xffb"}, {"a\xff%", "a\xffb"}, {"%b%", "a\xffb"}, {"%\n%", "a\nb"},
		{"é_", "éx"}, {"x%", "X\u212a"}, {"%k", "\u212a"}, {"%k", "K"},
	}
	for _, c := range cases {
		np45LikeCheck(t, c[0], c[1])
	}
	// The everyday shapes take the fast path, with no regex at all.
	for _, c := range []struct {
		pat string
		ins bool
	}{{"abc", false}, {"abc%", false}, {"%abc", false}, {"%abc%", false}, {"a%b%c", false},
		{`50\%%`, false}, {"%café%", false}, {"ABC%", true}, {"%note number%", true}} {
		m, err := buildLike(patKey{pat: c.pat, like: true, insensitive: c.ins})
		if err != nil || m.segs == nil || m.re != nil {
			t.Errorf("%q (insensitive %v): segs %q, regex %v, err %v; want the fast path alone", c.pat, c.ins, m.segs, m.re, err)
		}
	}
	alphabet := []string{"a", "b", "A", "k", "K", "s", "S", "%", "%", "_", `\`, "é", "É",
		"\u212a", "\u017f", "\ufffd", "\xff", "\n", "ß"}
	rng := rand.New(rand.NewSource(45))
	gen := func(n int) string {
		var b strings.Builder
		for range rng.Intn(n) {
			b.WriteString(alphabet[rng.Intn(len(alphabet))])
		}
		return b.String()
	}
	for range 20000 {
		np45LikeCheck(t, gen(7), strings.ReplaceAll(gen(9), "%", "x"))
	}
}

// FuzzNP45Like compares the LIKE matcher with the regex.
func FuzzNP45Like(f *testing.F) {
	for _, s := range [][2]string{{"%abc%", "xxabcxx"}, {"a%b", "ab"}, {"%K", "\u212a"}, {`\%%`, "%x"}} {
		f.Add(s[0], s[1])
	}
	f.Fuzz(func(t *testing.T, pat, s string) {
		np45LikeCheck(t, pat, s)
	})
}

// TestNP45LikeSQL checks the operator forms end to end: LIKE, NOT LIKE,
// ILIKE, citext LIKE (case-insensitive), and bytea LIKE.
func TestNP45LikeSQL(t *testing.T) {
	d := openDB(t)
	exec(t, d, `create table lk (id int primary key, s text, c citext, b bytea)`)
	exec(t, d, `insert into lk values (1, 'Note number 12', 'Note Number 12', '\x6162ff63'),
		(2, 'note 2', 'NOTE 2', '\x616263'), (3, 'other', 'Kelvin', '\x00'), (4, null, null, null)`)
	for _, c := range []struct{ q, want string }{
		{`select id from lk where s like '%ber 1%' order by id`, "1"},
		{`select id from lk where s not like 'note%' order by id`, "1,3"},
		{`select id from lk where s ilike 'NOTE%' order by id`, "1,2"},
		{`select id from lk where c like 'note%' order by id`, "1,2"},
		{`select id from lk where c like '%k%' order by id`, "3"},
		{`select id from lk where b like '\x616225'::bytea order by id`, "1,2"},
		{`select id from lk where b like '\x25ff25'::bytea order by id`, "1"},
	} {
		res := exec(t, d, c.q)
		var ids []string
		for _, r := range res.Rows {
			ids = append(ids, valText(r[0]))
		}
		if got := strings.Join(ids, ","); got != c.want {
			t.Errorf("%s = %s, want %s", c.q, got, c.want)
		}
	}
	if _, err := d.Exec(`select 'a' like 'a\'`); err == nil || !strings.Contains(err.Error(), "must not end with escape") {
		t.Errorf("trailing escape: %v", err)
	}
}

// --- 3. bounded cache ---

func TestNP45BoundedCache(t *testing.T) {
	c := newBoundedCache[string](8)
	for i := range 100 {
		c.store(fmt.Sprint("k", i), i)
		if n := c.size(); n > 16 {
			t.Fatalf("after %d stores the cache holds %d, past 2 generations of 8", i+1, n)
		}
		// Older generations must be unreachable, not just unsearched,
		// or they stay in memory.
		depth := 0
		for g := c.cur.Load(); g != nil; g = g.prev.Load() {
			depth++
		}
		if depth > 2 {
			t.Fatalf("after %d stores %d generations are reachable", i+1, depth)
		}
	}
	// A key in use survives any number of one-off keys passing through.
	c.clear()
	c.store("hot", "h")
	for i := range 1000 {
		c.store(fmt.Sprint("once", i), i)
		if v, ok := c.load("hot"); !ok || v != "h" {
			t.Fatalf("hot key lost after %d one-off keys", i+1)
		}
	}
	// A key unused for two generations ages out.
	c.clear()
	c.store("cold", 1)
	for i := range 20 {
		c.store(fmt.Sprint("x", i), i)
	}
	if _, ok := c.load("cold"); ok {
		t.Fatal("a key unused for two generations is still cached")
	}
	// Racing stores of one key all get the first value.
	if v := c.store("dup", 1); v != 1 {
		t.Fatal(v)
	}
	if v := c.store("dup", 2); v != 1 {
		t.Fatalf("second store returned %v, want the first value", v)
	}
	// Concurrent use (meaningful under -race).
	c.clear()
	var wg sync.WaitGroup
	for g := range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range 2000 {
				k := fmt.Sprint(i % (10 + g))
				if v, ok := c.load(k); ok && v != k {
					t.Errorf("key %s holds %v", k, v)
					return
				}
				c.store(k, k)
			}
		}()
	}
	wg.Wait()
}

// TestNP45PatCacheKeepsHotPatterns: a constant pattern stays compiled
// while a data-driven LIKE pushes thousands of distinct patterns
// through the cache (the old cache cleared itself every 1,024).
func TestNP45PatCacheKeepsHotPatterns(t *testing.T) {
	hot, err := compileLike("hot%", false)
	if err != nil {
		t.Fatal(err)
	}
	for i := range 5000 {
		if _, err := compileLike(fmt.Sprint("p", i, "%"), false); err != nil {
			t.Fatal(err)
		}
		if m, _ := compileLike("hot%", false); m != hot {
			t.Fatalf("the hot pattern was recompiled after %d others", i+1)
		}
	}
}

// --- 4. zone cache ---

func TestNP45ZoneCache(t *testing.T) {
	instants := []time.Time{
		time.Date(2024, 1, 15, 12, 0, 0, 0, time.UTC),
		time.Date(2024, 7, 15, 12, 0, 0, 0, time.UTC),
	}
	for _, name := range []string{"UTC", " utc ", "GMT", "z", "Zulu", "America/New_York",
		"Europe/Berlin", "Asia/Kolkata", "+05:30", "-08", "+5", "Nowhere/Land", "", "+x"} {
		for round := range 2 { // the second round reads the cache
			got, gerr := zoneLocation(name)
			want, werr := loadZone(name)
			if (gerr == nil) != (werr == nil) {
				t.Fatalf("%q round %d: error %v, want %v", name, round, gerr, werr)
			}
			// That a failed name is not cached is internal/tz's test now
			// (TestLookupCachesOnlySuccesses), where the cache lives.
			if gerr != nil {
				continue
			}
			for _, at := range instants {
				goff, woff := got.OffsetAt(at.Unix()), want.OffsetAt(at.Unix())
				if goff != woff {
					t.Fatalf("%q at %v: %+d, want %+d", name, at, goff, woff)
				}
			}
		}
	}
}

// --- 5. regexp functions ---

// TestNP45RegexpLimit: a limited match loop returns exactly the first
// matches of the unlimited one, and the offset form compiles only when
// a search starts past the beginning.
func TestNP45RegexpLimit(t *testing.T) {
	pats := []string{"[0-9]", "a*", "", "b|ab", "\\w+", "(a)(b)?", "^a", "x"}
	texts := []string{"", "a1b22c333", "baaac", "ababab", "no digits", "aaa"}
	for _, p := range pats {
		for _, f := range []reFlags{{}, {insensitive: true}, {nlStop: true}} {
			pgreCache.clear()
			r, err := compilePGRegexp(p, f)
			if err != nil {
				t.Fatal(err)
			}
			if r.shiftedOnce.Load() != nil {
				t.Fatalf("%q: shifted form compiled before any offset search", p)
			}
			for _, s := range texts {
				for _, deg := range []bool{false, true} {
					all, err := r.matches(s, 0, true, deg, 0)
					if err != nil {
						t.Fatal(err)
					}
					for n := 1; n <= len(all)+1; n++ {
						got, err := r.matches(s, 0, true, deg, n)
						if err != nil {
							t.Fatal(err)
						}
						want := all[:min(n, len(all))]
						if fmt.Sprint(got) != fmt.Sprint(want) {
							t.Fatalf("%q in %q limit %d: %v, want %v", p, s, n, got, want)
						}
					}
				}
			}
		}
	}
	d := openDB(t)
	for _, c := range []struct{ q, want string }{
		{`select regexp_substr('a1b22c333', '[0-9]+', 1, 2)`, "22"},
		{`select regexp_instr('a1b22c333', '[0-9]+', 1, 3)`, "7"},
		{`select regexp_instr('a1b22c333', '[0-9]+', 1, 4)`, "0"},
		{`select regexp_replace('a1b22c333', '[0-9]+', 'N', 1, 2)`, "a1bNc333"},
		{`select regexp_replace('a1b22c333', '[0-9]+', 'N', 1, 0)`, "aNbNcN"},
		{`select regexp_replace('a1b22c333', '[0-9]+', 'N', 'g')`, "aNbNcN"},
		{`select regexp_count('baaac', 'a*')`, "4"},
		{`select regexp_like('xAy', 'a', 'i')`, "true"},
	} {
		res := exec(t, d, c.q)
		if got := valText(res.Rows[0][0]); got != c.want {
			t.Errorf("%s = %s, want %s", c.q, got, c.want)
		}
	}
}

// TestNP45CitextFuncsCached: replace and split_part on citext compile
// their needle once, regex metacharacters quoted.
func TestNP45CitextFuncsCached(t *testing.T) {
	d := openDB(t)
	for _, c := range []struct{ q, want string }{
		{`select replace('A.b.C'::citext, '.', '*')`, "A*b*C"},
		{`select replace('aXbxc'::citext, 'x', '(\&)')`, "a(X)b(x)c"},
		{`select replace('KELVIN'::citext, 'k', 'c')`, "cELVIN"},
		{`select split_part('one.TWO.three'::citext, '.', 2)`, "TWO"},
		{`select split_part('aXbxc'::citext, 'x', 3)`, "c"},
	} {
		for range 2 {
			res := exec(t, d, c.q)
			if got := valText(res.Rows[0][0]); got != c.want {
				t.Errorf("%s = %s, want %s", c.q, got, c.want)
			}
		}
	}
}

// --- 6. jsonb walk ---

// np45JSONGen builds random JSON documents from pools that reach the
// walker's edges: escaped keys and strings (\" \\ \n, control bytes,
// U+2028), keys that sort together, numbers in several spellings of
// one value, empty containers, and nesting.
type np45JSONGen struct{ rng *rand.Rand }

var (
	np45Keys    = []string{"a", "b", "k", "aa", "é", `q"t`, `b\s`, "n\nl", "\u2028", "", "x y", "0", `k\`}
	np45Strs    = []string{"a", "s", "", `q"t`, `b\s`, "n\nl", "\u0001", "\u2028", "é", "<&>", "1", "null", `end\`, `\`}
	np45Numbers = []string{"1", "1.0", "-0", "0", "1e3", "1000", "0.5", "-1.5E-3", "12345678901234567890"}
)

func (g np45JSONGen) value(depth int) string {
	switch k := g.rng.Intn(10); {
	case k < 2 && depth < 4:
		var b strings.Builder
		b.WriteByte('{')
		for i := range g.rng.Intn(5) {
			if i > 0 {
				b.WriteByte(',')
			}
			kb, _ := json.Marshal(np45Keys[g.rng.Intn(len(np45Keys))])
			b.Write(kb)
			b.WriteByte(':')
			b.WriteString(g.value(depth + 1))
		}
		b.WriteByte('}')
		return b.String()
	case k < 4 && depth < 4:
		var b strings.Builder
		b.WriteByte('[')
		for i := range g.rng.Intn(5) {
			if i > 0 {
				b.WriteByte(',')
			}
			b.WriteString(g.value(depth + 1))
		}
		b.WriteByte(']')
		return b.String()
	case k < 6:
		sb, _ := json.Marshal(np45Strs[g.rng.Intn(len(np45Strs))])
		return string(sb)
	case k < 8:
		return np45Numbers[g.rng.Intn(len(np45Numbers))]
	}
	return []string{"true", "false", "null"}[g.rng.Intn(3)]
}

// np45Same compares two operator outcomes by type, value and error.
func np45Same(gv any, gerr error, wv any, werr error) bool {
	if (gerr == nil) != (werr == nil) || (gerr != nil && gerr.Error() != werr.Error()) {
		return false
	}
	return fmt.Sprintf("%T:%v", gv, gv) == fmt.Sprintf("%T:%v", wv, wv)
}

// np45JSONBCheck runs every accessor and predicate on doc both ways.
func np45JSONBCheck(t *testing.T, doc string, rng *rand.Rand, g np45JSONGen) {
	t.Helper()
	canon, err := bytdb.CanonJSONB(doc)
	if err != nil {
		return
	}
	d := bytdb.JSONB(canon)
	var keys []any
	for _, k := range np45Keys {
		keys = append(keys, k)
	}
	for i := int64(-4); i <= 4; i++ {
		keys = append(keys, i)
	}
	paths := []string{`{}`, `{a}`, `{a,0}`, `{a,b}`, `{0}`, `{-1}`, `{" 1"}`, `{x}`, `{a,NULL}`, `{"q\"t"}`, `{k,k,k}`, `{0,a,0}`}
	for i := 0; i < 4; i++ {
		var p []any
		for range rng.Intn(4) {
			if rng.Intn(2) == 0 {
				p = append(p, np45Keys[rng.Intn(len(np45Keys))])
			} else {
				p = append(p, fmt.Sprint(rng.Intn(5)-2))
			}
		}
		paths = append(paths, bytdb.FormatTextArray(p))
	}
	// A canonical document never sends the walk to the decoder: every
	// step and predicate must answer on the text.
	if end := jsonbValueEnd(canon, 0); end != len(canon) {
		t.Fatalf("%s: value ends at %d of %d", canon, end, len(canon))
	}
	for _, k := range keys {
		if _, _, ok := jsonbStep(canon, k); !ok {
			t.Fatalf("%s -> %#v: the walk bailed on canonical text", canon, k)
		}
	}
	for _, k := range np45Keys {
		if _, ok, _ := jsonbPredicateText(OpKeyExists, canon, k); !ok {
			t.Fatalf("%s ? %q: the walk bailed on canonical text", canon, k)
		}
		if _, ok, _ := jsonbPredicateText(OpContains, canon, canon); !ok {
			t.Fatalf("%s @> itself: the walk bailed on canonical text", canon)
		}
	}
	for _, op := range []string{"->", "->>"} {
		for _, k := range keys {
			gv, gerr := jsonbAccess(op, d, k, true)
			wv, werr := jsonbArith(op, d, k)
			if !np45Same(gv, gerr, wv, werr) {
				t.Fatalf("%s %s %#v: walk %T %v (%v), decode %T %v (%v)", canon, op, k, gv, gv, gerr, wv, wv, werr)
			}
		}
	}
	for _, op := range []string{"#>", "#>>"} {
		for _, p := range paths {
			gv, gerr := jsonbAccess(op, d, p, true)
			wv, werr := jsonbArith(op, d, p)
			if !np45Same(gv, gerr, wv, werr) {
				t.Fatalf("%s %s %s: walk %v (%v), decode %v (%v)", canon, op, p, gv, gerr, wv, werr)
			}
		}
	}
	// Needles: the document, each value the accessors reach, and fresh
	// random documents; keys and key lists from the pools.
	needles := []string{canon, "{}", "[]", "1", `"a"`, "null", g.value(2), g.value(1)}
	for _, k := range keys {
		if v, err := jsonbArith("->", d, k); err == nil && v != nil {
			needles = append(needles, string(v.(bytdb.JSONB)))
		}
	}
	// Needles derived from the document's own shape (np45Needle) make
	// containment true deep down, where random ones rarely do.
	if dv, err := parseJSONB(canon); err == nil {
		for range 6 {
			if n, err := renderJSONB(np45Needle(dv, rng)); err == nil {
				needles = append(needles, n)
			}
		}
	}
	for _, op := range []PredOp{OpContains, OpContainedBy} {
		for _, n := range needles {
			gv, gerr := jsonbPredicate(op, canon, true, n)
			wv, werr := jsonbPredicate(op, canon, false, n)
			if !np45Same(gv, gerr, wv, werr) {
				t.Fatalf("%s %v %s: walk %v (%v), decode %v (%v)", canon, op, n, gv, gerr, wv, werr)
			}
		}
	}
	for _, k := range np45Keys {
		gv, gerr := jsonbPredicate(OpKeyExists, canon, true, k)
		wv, werr := jsonbPredicate(OpKeyExists, canon, false, k)
		if !np45Same(gv, gerr, wv, werr) {
			t.Fatalf("%s ? %q: walk %v, decode %v", canon, k, gv, wv)
		}
	}
	for _, op := range []PredOp{OpKeyExistsAny, OpKeyExistsAll} {
		for _, l := range []string{`{}`, `{a}`, `{a,b}`, `{nope,a}`, `{"q\"t",é}`, `{a,NULL}`, `{bad`} {
			gv, gerr := jsonbPredicate(op, canon, true, l)
			wv, werr := jsonbPredicate(op, canon, false, l)
			if !np45Same(gv, gerr, wv, werr) {
				t.Fatalf("%s %v %s: walk %v (%v), decode %v (%v)", canon, op, l, gv, gerr, wv, werr)
			}
		}
	}
	for _, fn := range []string{"jsonb_typeof", "jsonb_array_length"} {
		f := scalarFuncs[fn]
		gv, gerr := f.eval([]any{d})
		jsonbWalk = false
		wv, werr := f.eval([]any{d})
		jsonbWalk = true
		if !np45Same(gv, gerr, wv, werr) {
			t.Fatalf("%s(%s): walk %v (%v), decode %v (%v)", fn, canon, gv, gerr, wv, werr)
		}
	}
}

// np45Needle derives a containment needle from a decoded document: an
// object keeps a random subset of its members, an array a random subset
// of its elements, each derived in turn, and an array may also be
// replaced by one of its scalar elements, which containment accepts
// only at the top level.
func np45Needle(v any, rng *rand.Rand) any {
	switch x := v.(type) {
	case map[string]any:
		out := map[string]any{}
		for k, sub := range x {
			if rng.Intn(3) > 0 {
				out[k] = np45Needle(sub, rng)
			}
		}
		return out
	case []any:
		if len(x) > 0 && rng.Intn(4) == 0 {
			e := x[rng.Intn(len(x))]
			switch e.(type) {
			case map[string]any, []any:
			default:
				return e
			}
		}
		out := []any{}
		for _, e := range x {
			if rng.Intn(3) > 0 {
				out = append(out, np45Needle(e, rng))
			}
		}
		return out
	}
	return v
}

func TestNP45JsonbWalkMatchesDecode(t *testing.T) {
	rng := rand.New(rand.NewSource(4545))
	g := np45JSONGen{rng}
	for _, doc := range []string{`{}`, `[]`, `1`, `"s"`, `null`, `true`, `{"a":{"a":{"a":1}}}`,
		`[[1,[2]],{"k":[]}]`, `{"a":[1,"a",{"a":null}],"b":"\u2028"}`, `[1.0,1,1e0,-0,0]`} {
		np45JSONBCheck(t, doc, rng, g)
	}
	for range 3000 {
		np45JSONBCheck(t, g.value(0), rng, g)
	}
}

// FuzzNP45JsonbWalk compares the walk with decoding on any document the
// canonicalizer accepts.
func FuzzNP45JsonbWalk(f *testing.F) {
	for _, s := range []string{`{"a":1}`, `[1,[2,{"b":"x"}]]`, `{"k\"":"\n"}`, `"s"`} {
		f.Add(s, int64(7))
	}
	f.Fuzz(func(t *testing.T, doc string, seed int64) {
		rng := rand.New(rand.NewSource(seed))
		np45JSONBCheck(t, doc, rng, np45JSONGen{rng})
	})
}

// TestNP45JsonbSQL compares accessor chains and predicates in SQL with
// the walk and with decoding, over random documents.
func TestNP45JsonbSQL(t *testing.T) {
	d := openDB(t)
	exec(t, d, `create table jw (id int primary key, doc jsonb, t text)`)
	g := np45JSONGen{rand.New(rand.NewSource(99))}
	for i := range 300 {
		doc := g.value(0)
		if i%10 == 0 {
			doc = `{"a":{"b":[1,{"c":"deep"}],"k":"v"},"n":` + fmt.Sprint(i) + `}`
		}
		if _, err := d.Exec(`insert into jw values ($1, $2::jsonb, $2)`, i, doc); err != nil {
			t.Fatal(err)
		}
	}
	for _, q := range []string{
		`select id, doc->'a', doc->>'a', doc->'a'->'b', doc->'a'->'b'->1->>'c', doc#>'{a,b,1}', doc#>>'{a,k}' from jw order by id`,
		`select id, doc->0, doc->-1, doc->0->>0, doc->'a'->>0 from jw order by id`,
		`select id, jsonb_typeof(doc), jsonb_typeof(doc->'a') from jw order by id`,
		`select id from jw where doc @> '{"a":{"k":"v"}}' order by id`,
		`select id from jw where doc ? 'a' or doc ?| '{b,k}' or doc ?& '{a,n}' order by id`,
		`select id from jw where doc <@ '{"a":1,"b":[1,2],"k":"s"}' order by id`,
		`select id, t::jsonb->'a'->>'k' from jw order by id`,
		`select count(*) from jw where (doc->'a'->>'k') = 'v'`,
	} {
		np44Same(t, d, q, &jsonbWalk, false)
	}
}

// --- 7. to_char, translate, lexer ---

// toCharPatternsNP45 is the pattern list toChar knew before N-133 ported
// Postgres's whole keyword table; toCharOld and the oracle test below
// cover only these.
var toCharPatternsNP45 = []string{
	"MONTH", "Month", "month", "HH24", "HH12", "YYYY", "DAY", "Day", "day",
	"MON", "Mon", "mon", "DDD", "DY", "Dy", "dy", "YY", "MM", "DD", "HH", "MI", "SS", "MS", "US",
	"AM", "PM", "am", "pm", "Q", "D",
}

// toCharOld is toChar before NP-45, the reference.
func toCharOld(micros int64, layout string) string {
	t := time.UnixMicro(micros).UTC()
	var b strings.Builder
	for i := 0; i < len(layout); {
		if layout[i] == '"' {
			j := strings.IndexByte(layout[i+1:], '"')
			if j < 0 {
				b.WriteString(layout[i+1:])
				break
			}
			b.WriteString(layout[i+1 : i+1+j])
			i += j + 2
			continue
		}
		matched := ""
		for _, p := range toCharPatternsNP45 {
			if strings.HasPrefix(layout[i:], p) {
				matched = p
				break
			}
		}
		if matched == "" {
			b.WriteByte(layout[i])
			i++
			continue
		}
		i += len(matched)
		h12 := t.Hour() % 12
		if h12 == 0 {
			h12 = 12
		}
		switch matched {
		case "YYYY":
			fmt.Fprintf(&b, "%04d", calendarYear(t.Year()))
		case "YY":
			fmt.Fprintf(&b, "%02d", calendarYear(t.Year())%100)
		case "MM":
			fmt.Fprintf(&b, "%02d", int(t.Month()))
		case "DD":
			fmt.Fprintf(&b, "%02d", t.Day())
		case "DDD":
			fmt.Fprintf(&b, "%03d", t.YearDay())
		case "D":
			fmt.Fprintf(&b, "%d", int(t.Weekday())+1)
		case "Q":
			fmt.Fprintf(&b, "%d", (int(t.Month())-1)/3+1)
		case "HH24":
			fmt.Fprintf(&b, "%02d", t.Hour())
		case "HH", "HH12":
			fmt.Fprintf(&b, "%02d", h12)
		case "MI":
			fmt.Fprintf(&b, "%02d", t.Minute())
		case "SS":
			fmt.Fprintf(&b, "%02d", t.Second())
		case "MS":
			fmt.Fprintf(&b, "%03d", t.Nanosecond()/1e6)
		case "US":
			fmt.Fprintf(&b, "%06d", t.Nanosecond()/1e3)
		case "AM", "PM":
			b.WriteString(map[bool]string{true: "PM", false: "AM"}[t.Hour() >= 12])
		case "am", "pm":
			b.WriteString(map[bool]string{true: "pm", false: "am"}[t.Hour() >= 12])
		case "MONTH":
			fmt.Fprintf(&b, "%-9s", strings.ToUpper(t.Month().String()))
		case "Month":
			fmt.Fprintf(&b, "%-9s", t.Month().String())
		case "month":
			fmt.Fprintf(&b, "%-9s", strings.ToLower(t.Month().String()))
		case "MON":
			b.WriteString(strings.ToUpper(t.Month().String()[:3]))
		case "Mon":
			b.WriteString(t.Month().String()[:3])
		case "mon":
			b.WriteString(strings.ToLower(t.Month().String()[:3]))
		case "DAY":
			fmt.Fprintf(&b, "%-9s", strings.ToUpper(t.Weekday().String()))
		case "Day":
			fmt.Fprintf(&b, "%-9s", t.Weekday().String())
		case "day":
			fmt.Fprintf(&b, "%-9s", strings.ToLower(t.Weekday().String()))
		case "DY":
			b.WriteString(strings.ToUpper(t.Weekday().String()[:3]))
		case "Dy":
			b.WriteString(t.Weekday().String()[:3])
		case "dy":
			b.WriteString(strings.ToLower(t.Weekday().String()[:3]))
		}
	}
	return b.String()
}

func TestNP45ToCharMatchesOld(t *testing.T) {
	rng := rand.New(rand.NewSource(7))
	templates := []string{"YYYY-MM-DD HH24:MI:SS", "Day, DD Month YYYY", "HH12:MI am", "YYYYMMDD",
		`"quoted YYYY" YYYY`, `"unclosed MM`, "DDD Q D", "MS US", "MONTH month Mon mon DY dy",
		"PM pm AM", "YY", "HH HH12 HH24", "", "x", `""`, "YYYYY", "MMDD"}
	parts := append(slices.Clone(toCharPatternsNP45), `"`, "-", " ", "x", ":", `"q"`)
	for range 300 {
		var b strings.Builder
		for range rng.Intn(6) {
			b.WriteString(parts[rng.Intn(len(parts))])
		}
		templates = append(templates, b.String())
	}
	instants := []int64{0, -1, 1_700_000_000_123_456,
		time.Date(-49, 3, 1, 13, 5, 9, 0, time.UTC).UnixMicro(), // 50 BC
		time.Date(0, 12, 31, 0, 0, 0, 0, time.UTC).UnixMicro(),  // 1 BC
		time.Date(12345, 6, 7, 23, 59, 59, 999_999_000, time.UTC).UnixMicro()}
	for range 200 {
		instants = append(instants, rng.Int63n(2*253402300800_000_000)-253402300800_000_000)
	}
	for _, layout := range templates {
		// Since N-133 a template can mean more than the old renderer
		// knew: YYYYY is YYYY then Y (the year's last digit), not YYYY
		// and a letter, and the pieces joined here can spell FM, TH or
		// another of Postgres's patterns. The old renderer is the oracle
		// only for templates the new parser reads as the old patterns
		// and literal text; tochar_test.go covers the rest.
		if !onlyNP45Patterns(layout) {
			continue
		}
		for _, m := range instants {
			if got, want := toChar(m, layout, false), toCharOld(m, layout); got != want {
				t.Fatalf("to_char(%d, %q) = %q, want %q", m, layout, got, want)
			}
		}
	}
}

// onlyNP45Patterns reports whether layout parses into the patterns
// toCharOld knew, with no FM/TM/TH modifier, and literal text that the
// old renderer would copy the same way: its literal pieces must not
// hold a backslash (now an escape before a quote).
func onlyNP45Patterns(layout string) bool {
	for _, tk := range toCharTokens(layout) {
		if tk.fm || tk.tm || tk.th != 0 || strings.Contains(tk.lit, `\`) {
			return false
		}
		if tk.pat != "" && !slices.Contains(toCharPatternsNP45, tk.src) {
			return false
		}
	}
	return true
}

// translateOld is translateRunes before NP-45, the reference.
func translateOld(s, from, to string) string {
	fr, tr := []rune(from), []rune(to)
	var b strings.Builder
	for _, c := range s {
		i := slices.Index(fr, c)
		switch {
		case i < 0:
			b.WriteRune(c)
		case i < len(tr):
			b.WriteRune(tr[i])
		}
	}
	return b.String()
}

func TestNP45TranslateMatchesOld(t *testing.T) {
	rng := rand.New(rand.NewSource(11))
	alphabet := []string{"a", "b", "c", "A", "é", "\u212a", "\xff", "\ufffd", " ", "z"}
	gen := func(n int) string {
		var b strings.Builder
		for range rng.Intn(n) {
			b.WriteString(alphabet[rng.Intn(len(alphabet))])
		}
		return b.String()
	}
	for range 20000 {
		s, from, to := gen(10), gen(5), gen(5)
		if got, want := translateRunes(s, from, to), translateOld(s, from, to); got != want {
			t.Fatalf("translate(%q, %q, %q) = %q, want %q", s, from, to, got, want)
		}
	}
}

// scanQuotedOld is scanQuoted before NP-45, the reference.
func scanQuotedOld(s string, q byte) (string, int, bool) {
	var b strings.Builder
	i := 1
	for i < len(s) {
		if s[i] == q {
			if i+1 < len(s) && s[i+1] == q {
				b.WriteByte(q)
				i += 2
				continue
			}
			return b.String(), i + 1, true
		}
		b.WriteByte(s[i])
		i++
	}
	return "", 0, false
}

func TestNP45ScanQuotedMatchesOld(t *testing.T) {
	// A literal with no doubled quote is a substring of the source.
	src := "'a plain literal', 'and more'"
	if n := testing.AllocsPerRun(100, func() { scanQuoted(src, '\'') }); n != 0 {
		t.Errorf("an unescaped literal costs %v allocations", n)
	}
	rng := rand.New(rand.NewSource(13))
	alphabet := []string{"a", "'", "''", `"`, " ", "é", "\n"}
	for range 20000 {
		var b strings.Builder
		b.WriteByte('\'')
		for range rng.Intn(8) {
			b.WriteString(alphabet[rng.Intn(len(alphabet))])
		}
		src := b.String()
		for _, q := range []byte{'\'', '"'} {
			src := string(q) + src[1:]
			got, gn, gerr := scanQuoted(src, q)
			want, wn, wok := scanQuotedOld(src, q)
			if (gerr == nil) != wok || got != want || gn != wn {
				t.Fatalf("scanQuoted(%q) = %q, %d, %v; want %q, %d, %v", src, got, gn, gerr, want, wn, wok)
			}
		}
	}
}

// TestNP45ExprFuncsSQL spot-checks the rewritten functions in SQL.
func TestNP45ExprFuncsSQL(t *testing.T) {
	d := openDB(t)
	for _, c := range []struct{ q, want string }{
		{`select length('héllo')`, "5"},
		{`select char_length('')`, "0"},
		{`select translate('hello world', 'lo', 'L')`, "heLL wrLd"},
		{`select translate('héllo', 'é', 'e')`, "hello"},
		{`select to_char('2024-03-05 14:07:09+00'::timestamptz, 'YYYY-MM-DD HH24:MI:SS')`, "2024-03-05 14:07:09"},
		{`select to_char('2024-03-05 14:07:09+00'::timestamptz, 'Day DD Mon, HH12 PM')`, "Tuesday   05 Mar, 02 PM"},
		// timestamptz AT TIME ZONE is a timestamp without time zone,
		// printed without one (N-124).
		{`select timezone('America/New_York', '2024-07-01 12:00:00+00'::timestamptz)::text`, "2024-07-01 08:00:00"},
		{`select ('2024-07-01 12:00:00+00'::timestamptz at time zone '+05:30')::text`, "2024-07-01 06:30:00"},
	} {
		res := exec(t, d, c.q)
		if got := valText(res.Rows[0][0]); got != c.want {
			t.Errorf("%s = %q, want %q", c.q, got, c.want)
		}
	}
	if _, err := d.Exec(`select timezone('Nowhere/Land', now())`); err == nil {
		t.Error("an unknown zone was accepted")
	}
}

// TestNP45LikeAndRegexCachesApart: a LIKE pattern used by the operator
// (a *likeMatcher) and through compilePattern (its regex translation)
// in either order gets each caller its own type, from separate caches.
func TestNP45LikeAndRegexCachesApart(t *testing.T) {
	for _, likeFirst := range []bool{true, false} {
		pat := fmt.Sprint("apart_", likeFirst, "%")
		k := patKey{pat: pat, like: true}
		var re *regexp.Regexp
		var m *likeMatcher
		var err error
		if likeFirst {
			if m, err = compileLike(pat, false); err == nil {
				re, err = compilePattern(k)
			}
		} else {
			if re, err = compilePattern(k); err == nil {
				m, err = compileLike(pat, false)
			}
		}
		if err != nil {
			t.Fatal(err)
		}
		subj := fmt.Sprint("apart-", likeFirst, "!")
		if got, want := m.match(subj), re.MatchString(subj); got != want || !got {
			t.Fatalf("likeFirst %v: matcher %v, regex %v", likeFirst, got, want)
		}
	}
}

// TestNP45PGRegexpFlagSlots: each of the 32 flag combinations a pattern
// can compile under gets its own slot. Filling every slot of one
// pattern, then reading them back, gives each the regex a fresh compile
// under its flags gives.
func TestNP45PGRegexpFlagSlots(t *testing.T) {
	flagsOf := func(i int) reFlags {
		return reFlags{insensitive: i&1 != 0, nlStop: i&2 != 0, nlAnchor: i&4 != 0,
			quote: i&8 != 0, expanded: i&16 != 0}
	}
	const pat = "^a.b # c"
	want := make([]string, 32)
	for i := range 32 {
		if flagsOf(i).index() != i {
			t.Fatalf("flags %d index as %d", i, flagsOf(i).index())
		}
		pgreCache.clear()
		r, err := compilePGRegexp(pat, flagsOf(i))
		if err != nil {
			t.Fatal(err)
		}
		want[i] = r.re.String()
	}
	pgreCache.clear()
	for round := range 2 {
		for i := range 32 {
			r, err := compilePGRegexp(pat, flagsOf(i))
			if err != nil {
				t.Fatal(err)
			}
			if got := r.re.String(); got != want[i] {
				t.Fatalf("round %d flags %05b: %q, want %q", round, i, got, want[i])
			}
		}
	}
	if pgreCache.size() != 1 {
		t.Fatalf("one pattern under 32 flag sets holds %d entries", pgreCache.size())
	}
}

// TestNP45HitsDoNotAllocate: a cache hit on each per-row path is free of
// allocations.
func TestNP45HitsDoNotAllocate(t *testing.T) {
	pat, doc, path := "note _umber%", `{"a":[1]}`, `{a,0}`
	checks := map[string]func(){
		"like":   func() { compileLike(pat, true) },
		"regex":  func() { compileRegexOp(pat, false) },
		"pgre":   func() { compilePGRegexp(pat, reFlags{insensitive: true}) },
		"citext": func() { ciLiteralRegexp("NOTE") },
		"zone":   func() { zoneLocation("America/New_York") },
		"doc":    func() { jsonbDocOf(doc) },
		"path":   func() { jsonbPathOf(path) },
	}
	for name, f := range checks {
		f() // fill
		if n := testing.AllocsPerRun(200, f); n != 0 {
			t.Errorf("%s: %v allocations a hit", name, n)
		}
	}
}

// TestNP45RegexOpCaseModes: ~ and ~* on one pattern, in either order,
// each keep their own compiled form.
func TestNP45RegexOpCaseModes(t *testing.T) {
	d := openDB(t)
	for _, q := range []string{
		`select 'ABC' ~ 'b', 'ABC' ~* 'b', 'ABC' ~ 'b', 'ABC' !~* 'b'`,
		`select 'XYZ' ~* 'y', 'XYZ' ~ 'y', 'XYZ' ~* 'y', 'XYZ' !~ 'y'`,
	} {
		res := exec(t, d, q)
		var got []string
		for _, v := range res.Rows[0] {
			got = append(got, valText(v))
		}
		want := "false,true,false,false"
		if strings.HasPrefix(q, `select 'XYZ'`) {
			want = "true,false,true,true"
		}
		if g := strings.Join(got, ","); g != want {
			t.Errorf("%s = %s, want %s", q, g, want)
		}
	}
}
