package sql

// NP-44: planner and join-strategy upgrades. Every change here alters
// how rows are found, never which rows match, so each test runs its
// queries against a reference that takes the old path and compares:
//
//	cast folding        foldAllCasts=false (the D-37 types only)
//	index pushdown      an unindexed copy of the same rows (full scans)
//	numeric / skipped   hashJoins=false (the nested loop)
//	  hash keys
//	left builds         flipJoins=false (the written build side)
//	kept build tables   keepHashTables=false (a build per outer row)

import (
	"fmt"
	"math/rand"
	"slices"
	"strings"
	"testing"

	"github.com/rohanthewiz/bytdb"
)

// np44Text renders a result as typed text, one row per line, so NaN
// equals NaN and 1.0 differs from 1.00. sorted sorts the lines, for
// queries whose row order is unspecified.
func np44Text(res *Result, sorted bool) string {
	lines := make([]string, len(res.Rows))
	for i, r := range res.Rows {
		var b strings.Builder
		for _, v := range r {
			fmt.Fprintf(&b, "%T:%s|", v, valText(v))
		}
		lines[i] = b.String()
	}
	if sorted {
		slices.Sort(lines)
	}
	return strings.Join(lines, "\n")
}

// np44Same runs q with a switch on and off and fails when the results
// or errors differ. It returns the result with the switch on.
func np44Same(t *testing.T, d *DB, q string, sw *bool, sorted bool) string {
	t.Helper()
	run := func(on bool) (string, error) {
		old := *sw
		*sw = on
		defer func() { *sw = old }()
		res, err := d.Exec(q)
		if err != nil {
			return "", err
		}
		return np44Text(res, sorted), nil
	}
	got, gerr := run(true)
	want, werr := run(false)
	if (gerr == nil) != (werr == nil) || (gerr != nil && gerr.Error() != werr.Error()) {
		t.Fatalf("%s\nerror on:  %v\nerror off: %v", q, gerr, werr)
	}
	if got != want {
		t.Fatalf("%s\non:\n%s\noff:\n%s", q, got, want)
	}
	return got
}

// --- 1. cast folding ---

// TestNP44FoldCastsMatchCond: col <op> 'lit'::type folds to a pushable
// Pred for every type litFits admits. Each query runs folded and as the
// Cond the parser built (foldAllCasts=false), over values that probe the
// casts' own conversions (int widths, numeric(p,s) rounding, float4
// rounding, NaN and infinities, citext case, interval spans, bytea
// escapes, money spellings), with each operator, both ways round.
func TestNP44FoldCastsMatchCond(t *testing.T) {
	d := openDB(t)
	exec(t, d, `create table fc (id int primary key, i int, i2 smallint, s text, v varchar(10),
		n numeric, n2 numeric(6,2), f float8, f4 real, bo boolean, by bytea, ci citext,
		m money, iv interval, bt bit(4), vb varbit(8))`)
	for _, c := range []string{"i", "i2", "s", "v", "n", "n2", "f", "f4", "bo", "by", "ci", "m", "iv", "bt", "vb"} {
		exec(t, d, "create index fc_"+c+" on fc ("+c+")")
	}
	exec(t, d, `insert into fc values
		(1, 5, 5, 'abc', 'ab', 1.50, 1.56, 0.1, 0.1, true, '\x01', 'ABC', 1.25, '1 day', B'1010', B'101'),
		(2, -3, -3, 'ab', 'abc', 1.5, 1.55, 'NaN', 'NaN', false, '\x0102', 'abc', 2, '24 hours', B'0110', B'1'),
		(3, 70000, 7, '', '', 'NaN', -1.00, 'Infinity', 1.5, true, '', 'Abd', -1.25, '1 mon', B'1111', B''),
		(4, null, null, null, null, null, null, null, null, null, null, null, null, null, null, null),
		(5, 9, 9, 'b', 'b', 1e20, 9999.99, '-Infinity', 3.4e38, false, 'abc', 'B', 0, '30 days', B'0000', B'11111111')`)
	lits := map[string][]string{
		"i":  {"5::int4", "'5'::int8", "5::int2", "70000::int2", "' 9 '::int", "-3::int8"},
		"i2": {"5::int8", "7::int2", "'9'::smallint"},
		"s":  {"'abc'::text", "'ab'::varchar", "''::text", "'b'::name"},
		"v":  {"'ab'::varchar(10)", "'abc'::text"},
		"n":  {"1.50::numeric", "'1.5'::numeric(4,1)", "'NaN'::numeric", "1e20::numeric"},
		"n2": {"1.555::numeric(4,2)", "1.56::numeric", "'-1'::numeric(6,2)"},
		"f":  {"0.1::float8", "'NaN'::float8", "'Infinity'::float8", "'-Infinity'::double precision"},
		"f4": {"0.1::real", "0.1::float4", "'NaN'::real", "1.5::float4"},
		"bo": {"'t'::boolean", "false::bool"},
		"by": {`'\x01'::bytea`, `'\x0102'::bytea`, "''::bytea", "'abc'::bytea"},
		"ci": {"'abc'::citext", "'ABD'::citext", "'b'::citext"},
		"m":  {"'$1.25'::money", "1.25::money", "'-1.25'::money"},
		"iv": {"'1 day'::interval", "'24 hours'::interval", "'1 mon'::interval", "'720 hours'::interval"},
		"bt": {"'1010'::bit(4)", "B'0110'::bit(4)"},
		"vb": {"'101'::varbit", "B'1'::varbit(8)"},
	}
	ops := []string{"=", "<", "<=", ">", ">="}
	n := 0
	for col, ls := range lits {
		for _, lit := range ls {
			for _, op := range ops {
				np44Same(t, d, fmt.Sprintf("select id from fc where %s %s %s order by id", col, op, lit), &foldAllCasts, false)
				np44Same(t, d, fmt.Sprintf("select id from fc where %s %s %s order by id", lit, op, col), &foldAllCasts, false)
				n += 2
			}
		}
	}
	if n < 300 {
		t.Fatalf("only %d queries ran", n)
	}

	// The folded predicates drive the key: a point get on the primary
	// key, an index scan on the others. Unfolded, each was a full scan.
	for _, c := range []struct{ q, want string }{
		{`select * from fc where id = 5::int4`, "Point Get"},
		{`select * from fc where id = '3'::int8`, "Point Get"},
		{`select * from fc where i = 5::int2`, "Index Cond: (i = 5)"},
		{`select * from fc where s = 'ab'::text`, "Index Cond: (s = 'ab')"},
		{`select * from fc where n >= 1.5::numeric`, "Index Cond: (n >= 1.5)"},
		{`select * from fc where 0.1::float8 < f`, "Index Cond: (f > 0.1)"},
		{`select * from fc where ci = 'abc'::citext`, "Index Cond"},
		{`select * from fc where by = '\x01'::bytea`, "Index Cond"},
		{`select * from fc where iv = '1 day'::interval`, "Index Cond"},
		{`select * from fc where m = '$1.25'::money`, "Index Cond"},
		{`select * from fc where bt = '1010'::bit(4)`, "Index Cond"},
	} {
		if plan := explainText(t, d, c.q); !strings.Contains(plan, c.want) {
			t.Errorf("%s: want %q in\n%s", c.q, c.want, plan)
		}
	}
	// A placeholder in the cast, as ORMs write it ($1::int4), folds too:
	// parameters bind before typing, so the cast is of a literal by then.
	for _, c := range []struct {
		q, want string
		arg     any
	}{
		{`select * from fc where id = $1::int4`, "Point Get", int64(5)},
		{`select * from fc where s = $1::text`, "Index Cond: (s = 'ab')", "ab"},
		{`select * from fc where n >= $1::numeric`, "Index Cond: (n >= 1.5)", "1.5"},
	} {
		res, err := d.Exec("explain "+c.q, c.arg)
		if err != nil {
			t.Fatal(err)
		}
		if plan := np44Text(res, false); !strings.Contains(plan, c.want) {
			t.Errorf("%s: want %q in\n%s", c.q, c.want, plan)
		}
	}
	// A cast that fails stays a Cond, its error with the executor: the
	// row reaching it raises it, as before.
	if msg := execErr(t, d, `select id from fc where i = 70000::int2`); !strings.Contains(msg, "smallint out of range") {
		t.Fatalf("failing cast: %s", msg)
	}
}

// --- 2. index pushdown: bytea, IS NULL, tightest bounds ---

// TestNP44IndexPathsMatchFullScan runs random conjunctions over four
// tables holding the same rows: three indexed differently (ascending,
// descending first column, unique) and one with no index at all, whose
// full scans are the reference. The predicates are the ones NP-44
// pushes: IS NULL on an index column (alone, or before an equality on
// the next), two or three bounds on one column, LIKE prefixes beside
// bounds, and bytea equalities and ranges. ORDER BY on the index
// columns and LIMIT exercise the order-serving and reversed walks.
func TestNP44IndexPathsMatchFullScan(t *testing.T) {
	d := openDB(t)
	tables := []string{"ix_asc", "ix_desc", "ix_uniq", "nx"}
	for _, tb := range tables {
		exec(t, d, "create table "+tb+" (id int primary key, a int, c int, s text, b bytea)")
	}
	exec(t, d, `create index ix_asc_ac on ix_asc (a, c)`)
	exec(t, d, `create index ix_asc_s on ix_asc (s)`)
	exec(t, d, `create index ix_asc_b on ix_asc (b)`)
	exec(t, d, `create index ix_desc_ac on ix_desc (a desc, c)`)
	exec(t, d, `create index ix_desc_b on ix_desc (b desc)`)
	exec(t, d, `create unique index ix_uniq_c on ix_uniq (c)`)
	exec(t, d, `create index ix_uniq_s on ix_uniq (s desc)`)
	r := rand.New(rand.NewSource(44))
	var rows []string
	for i := range 400 {
		a := "null"
		if r.Intn(4) > 0 {
			a = fmt.Sprint(r.Intn(12) - 2)
		}
		c := "null" // unique column: NULLs repeat, values do not
		if r.Intn(3) > 0 {
			c = fmt.Sprint(i*3 - 300)
		}
		s := "null"
		if r.Intn(5) > 0 {
			s = fmt.Sprintf("'%s'", []string{"a", "ab", "abc", "b", "ba", "", "z", "\u00e9"}[r.Intn(8)]+fmt.Sprint(r.Intn(3)))
		}
		b := "null"
		if r.Intn(4) > 0 {
			b = fmt.Sprintf(`'\x%02x%02x'`, r.Intn(4), r.Intn(3)*0x7f)
			if r.Intn(3) == 0 {
				b = fmt.Sprintf(`'\x%02x'`, r.Intn(4))
			}
		}
		rows = append(rows, fmt.Sprintf("(%d, %s, %s, %s, %s)", i, a, c, s, b))
	}
	for _, tb := range tables {
		exec(t, d, "insert into "+tb+" values "+strings.Join(rows, ","))
	}

	pred := func() string {
		k := func() int { return r.Intn(12) - 2 }
		switch r.Intn(15) {
		case 0, 1:
			return "a is null"
		case 2:
			return fmt.Sprintf("a = %d", k())
		case 3:
			return fmt.Sprintf("a > %d and a >= %d", k(), k())
		case 4:
			return fmt.Sprintf("a < %d and a <= %d and a < %d", k(), k(), k())
		case 5:
			return fmt.Sprintf("a between %d and %d", k(), k())
		case 6:
			return "c is null"
		case 7:
			return fmt.Sprintf("c = %d", r.Intn(1200)-300)
		case 8:
			return fmt.Sprintf("c > %d and c > %d", r.Intn(1200)-300, r.Intn(1200)-300)
		case 9:
			return "s is null"
		case 10:
			return fmt.Sprintf("s like '%s%%' and s >= '%s'", []string{"a", "ab", "b", ""}[r.Intn(4)], []string{"a", "ab", "b", "c"}[r.Intn(4)])
		case 11:
			return "b is null"
		case 12:
			return fmt.Sprintf(`b = '\x%02x%02x'`, r.Intn(4), r.Intn(3)*0x7f)
		case 13:
			return fmt.Sprintf(`b >= '\x%02x' and b < '\x%02x7f'`, r.Intn(4), r.Intn(4))
		}
		return "a is not null"
	}
	orders := []string{"", " order by a, c, id", " order by a desc, c desc, id desc", " order by s, id", " order by b, id"}
	ran := 0
	for range 600 {
		var parts []string
		for j := 0; j < 1+r.Intn(3); j++ {
			parts = append(parts, pred())
		}
		where := strings.Join(parts, " and ")
		ord := orders[r.Intn(len(orders))]
		lim := ""
		if ord != "" && r.Intn(3) == 0 {
			lim = fmt.Sprintf(" limit %d", 1+r.Intn(20))
		}
		var want string
		for _, tb := range []string{"nx", "ix_asc", "ix_desc", "ix_uniq"} {
			q := "select id, a, c, s, b from " + tb + " where " + where + ord + lim
			res, err := d.Exec(q)
			if err != nil {
				t.Fatalf("%s: %v", q, err)
			}
			got := np44Text(res, ord == "")
			if tb == "nx" {
				want = got
				continue
			}
			if got != want {
				t.Fatalf("%s\nindexed:\n%s\nfull scan:\n%s", q, got, want)
			}
		}
		ran++
	}

	// The plans use the new pushdowns. IS NULL drives an index only
	// beside an equality or range on the same index (pathScore); alone it
	// filters a full scan, as before.
	for _, c := range []struct{ q, want string }{
		{`select id from ix_asc where a is null`, "Seq Scan on ix_asc"},
		{`select id from ix_uniq where c is null`, "Seq Scan on ix_uniq"},
		{`select id from ix_desc where a is null and c = 3`, "Index Cond: ((a IS NULL) AND (c = 3))"},
		{`select id from ix_asc where a is null and c > 5`, "Index Cond: ((a IS NULL) AND (c > 5))"},
		{`select id from ix_asc where a = 2 and c is null`, "Index Cond: ((a = 2) AND (c IS NULL))"},
		{`select id from ix_asc where a > 1 and a > 5 and a >= 5`, "Index Cond: (a > 5)"},
		{`select id from ix_asc where a < 9 and a <= 4 and a < 4`, "Index Cond: (a < 4)"},
		{`select id from ix_asc where s like 'ab%' and s >= 'b'`, "Index Cond: ((s >= 'b') AND (s < 'ac'))"},
		{`select id from ix_asc where b = '\x0100'`, "Index Cond: (b = '\\x0100')"},
		{`select id from ix_desc where b > '\x01'`, "Index Cond: (b > '\\x01')"},
	} {
		if plan := explainText(t, d, c.q); !strings.Contains(plan, c.want) {
			t.Errorf("%s: want %q in\n%s", c.q, c.want, plan)
		}
	}
	// A primary-key column is NOT NULL: IS NULL on it is never a key
	// bound (the engine refuses NULL in a primary key), only a filter.
	if plan := explainText(t, d, `select id from ix_asc where id is null`); strings.Contains(plan, "Point Get") || strings.Contains(plan, "Index Cond") {
		t.Errorf("IS NULL pushed on the primary key:\n%s", plan)
	}
	if res := exec(t, d, `select id from ix_asc where id is null`); len(res.Rows) != 0 {
		t.Errorf("id IS NULL matched %v", res.Rows)
	}
}

// TestNP44IsNullRanksBelowValue: an IS NULL equality scores one less
// than a value equality and nothing on its own (pathScore), so a value
// equality's index wins whichever index was created first, IS NULL
// alone stays a full scan, and a composite index over both columns
// beats either alone.
func TestNP44IsNullRanksBelowValue(t *testing.T) {
	d := openDB(t)
	exec(t, d, `create table sd (id int primary key, user_id int, deleted_at timestamp)`)
	exec(t, d, `create index sd_deleted on sd (deleted_at)`) // created first: it would win a tie
	exec(t, d, `create index sd_user on sd (user_id)`)
	exec(t, d, `insert into sd select g, g % 50, case when g % 20 = 0 then '2024-01-01'::timestamp end
		from generate_series(1, 1000) g`)
	q := `select id from sd where user_id = 5 and deleted_at is null`
	if plan := explainText(t, d, q); !strings.Contains(plan, "using sd_user") {
		t.Fatalf("value equality lost to IS NULL:\n%s", plan)
	}
	if plan := explainText(t, d, `select id from sd where deleted_at is null`); !strings.Contains(plan, "Seq Scan on sd") {
		t.Fatalf("IS NULL alone drove an index:\n%s", plan)
	}
	exec(t, d, `create index sd_both on sd (deleted_at, user_id)`)
	if plan := explainText(t, d, q); !strings.Contains(plan, "using sd_both") {
		t.Fatalf("composite index lost:\n%s", plan)
	}
	if res := exec(t, d, q); len(res.Rows) != 20 {
		t.Fatalf("rows: %d", len(res.Rows))
	}
}

// TestNP44ByteaKeys: a bytea primary key serves point gets and ranges,
// and a join on it probes by key, matching a scan of the same rows.
func TestNP44ByteaKeys(t *testing.T) {
	d := openDB(t)
	exec(t, d, `create table bk (k bytea primary key, v int)`)
	exec(t, d, `create table bn (k bytea, v int, id int primary key)`)
	exec(t, d, `create table probe (id int primary key, k bytea)`)
	var vals, pvals []string
	for i := range 300 {
		k := fmt.Sprintf(`'\x%02x%02x'`, i/3, (i%3)*0x7f)
		if i%7 == 0 {
			k = fmt.Sprintf(`'\x%02x'`, i/3)
		}
		vals = append(vals, fmt.Sprintf("(%s, %d)", k, i))
		pvals = append(pvals, fmt.Sprintf("(%d, %s)", i, k))
	}
	exec(t, d, "insert into bk values "+strings.Join(vals, ",")+" on conflict do nothing")
	exec(t, d, "insert into bn select k, v, v from bk")
	exec(t, d, "insert into probe values "+strings.Join(pvals, ","))
	for _, c := range []struct{ q, ref string }{
		{`select v from bk where k = '\x0a7f'`, `select v from bn where k = '\x0a7f'`},
		{`select v from bk where k >= '\x10' and k < '\x12' order by k`, `select v from bn where k >= '\x10' and k < '\x12' order by k`},
		{`select v from bk where k > '\x60' order by k desc limit 5`, `select v from bn where k > '\x60' order by k desc limit 5`},
		{`select p.id, b.v from probe p join bk b on b.k = p.k order by p.id`, `select p.id, b.v from probe p join bn b on b.k = p.k order by p.id`},
	} {
		got := np44Text(exec(t, d, c.q), false)
		want := np44Text(exec(t, d, c.ref), false)
		if got != want || got == "" {
			t.Fatalf("%s\nkeyed:\n%s\nscanned:\n%s", c.q, got, want)
		}
	}
	if plan := explainText(t, d, `select v from bk where k = '\x0a7f'`); !strings.Contains(plan, "Point Get") {
		t.Errorf("bytea key lookup:\n%s", plan)
	}
	if plan := explainText(t, d, `select p.id from probe p join bk b on b.k = p.k`); strings.Contains(plan, "Hash Join") || !strings.Contains(plan, "Point Get") {
		t.Errorf("bytea key join:\n%s", plan)
	}
}

// --- 3. hash joins: numeric keys, skipped keys ---

// TestNP44NumericAndSkippedHashKeys compares hash joins with the nested
// loop (hashJoins=false) on the shapes NP-44 moved onto the hash path:
// numeric against int, float and numeric keys (exact ints above 2^53,
// scales 1.0/1.00, NaN, ±Infinity, -0, NULL), an indexed int column the
// numeric values cannot probe, and an extra equality whose sides cannot
// share a key (uuid = bytea, jsonb = text), under INNER, LEFT and
// comma joins.
func TestNP44NumericAndSkippedHashKeys(t *testing.T) {
	d := openDB(t)
	exec(t, d, `create table hn (id int primary key, n numeric, i bigint, f float8, u uuid, j jsonb, s text, b bytea)`)
	exec(t, d, `create table hm (id int primary key, n numeric, i bigint, f float8, u uuid, j jsonb, s text, b bytea)`)
	exec(t, d, `create index hm_i on hm (i)`)
	nums := []string{"null", "0", "-0.0", "1", "1.0", "1.00", "2.5", "'NaN'", "'Infinity'", "'-Infinity'",
		"9007199254740993", "9007199254740992", "0.1", "-7", "12345678901234567.0"}
	ints := []string{"null", "0", "1", "2", "-7", "9007199254740993", "9007199254740992", "12345678901234567"}
	floats := []string{"null", "0", "-0.0", "1", "2.5", "'NaN'", "'Infinity'", "0.1", "9007199254740992", "-7"}
	uuids := []string{"null", "'00000000-0000-0000-0000-000000000001'", "'00000000-0000-0000-0000-000000000002'"}
	jsons := []string{"null", `'{"a": 1}'`, `'[1, 2]'`, `'"x"'`}
	texts := []string{"null", `'{"a": 1}'`, `'[1, 2]'`, `'"x"'`, "'y'"}
	bytes := []string{"null", `'\x00000000000000000000000000000001'`, `'\x00000000000000000000000000000002'`, `'\x01'`}
	r := rand.New(rand.NewSource(4402))
	pick := func(s []string) string { return s[r.Intn(len(s))] }
	for _, tb := range []string{"hn", "hm"} {
		var vals []string
		for i := range 120 {
			vals = append(vals, fmt.Sprintf("(%d, %s, %s, %s, %s, %s, %s, %s)", i,
				pick(nums), pick(ints), pick(floats), pick(uuids), pick(jsons), pick(texts), pick(bytes)))
		}
		exec(t, d, "insert into "+tb+" values "+strings.Join(vals, ","))
	}
	numCols := []string{"n", "i", "f"}
	extras := []string{"", " and x.u = y.b", " and x.b = y.u", " and x.j = y.s", " and x.s = y.j", " and x.i = y.i"}
	ran := 0
	for _, l := range numCols {
		for _, rc := range numCols {
			for _, ex := range extras {
				for _, form := range []string{
					"select x.id, y.id from hn x join hm y on x.%s = y.%s%s",
					"select x.id, y.id from hn x left join hm y on x.%s = y.%s%s",
					"select x.id, y.id from hn x, hm y where x.%s = y.%s%s",
					"select count(*), sum(x.id), max(y.id) from hm x join hn y on x.%s = y.%s%s",
				} {
					np44Same(t, d, fmt.Sprintf(form, l, rc, ex), &hashJoins, true)
					ran++
				}
			}
		}
	}
	if ran < 200 {
		t.Fatalf("only %d queries ran", ran)
	}

	// Plans: numeric keys hash, even against an indexed int column whose
	// key a numeric cannot probe; a skipped equality becomes a filter.
	for _, c := range []struct{ q, want, not string }{
		{`select * from hn x join hm y on x.n = y.n`, "Hash Cond: (y.n = x.n)", ""},
		{`select * from hn x join hm y on x.n = y.i`, "Hash Cond: (y.i = x.n)", ""},
		{`select * from hn x join hm y on x.f = y.n`, "Hash Cond: (y.n = x.f)", ""},
		{`select * from hn x join hm y on x.i = y.i`, "Index Cond: (y.i = x.i)", "Hash"}, // an int probes the index
		{`select * from hn x join hm y on x.n = y.n and x.u = y.b`, "Join Filter: (x.u = y.b)", ""},
	} {
		plan := explainText(t, d, c.q)
		if !strings.Contains(plan, c.want) || (c.not != "" && strings.Contains(plan, c.not)) {
			t.Errorf("%s: want %q (not %q) in\n%s", c.q, c.want, c.not, plan)
		}
	}
}

// --- 4. build side ---

// np44FlipTables makes sm (600 rows) and bg (3000 rows), neither
// indexed on its join columns: bg holds five times sm's rows, past
// flipMinRows, so a join written sm first hashes sm. The join columns
// k and t sit at different ordinals in the two tables, so a flipped key
// that read either table by the other's ordinals would not go unseen.
func np44FlipTables(t *testing.T, d *DB) {
	t.Helper()
	exec(t, d, `create table sm (id int primary key, k int, t text, g int)`)
	exec(t, d, `create table bg (w float8, t text, id int primary key, k int)`)
	var sv, bv []string
	for i := range 600 {
		k := fmt.Sprint(i % 450)
		if i%37 == 0 {
			k = "null"
		}
		sv = append(sv, fmt.Sprintf("(%d, %s, 'k%d', %d)", i, k, i%450, i%7))
	}
	for i := range 3000 {
		k := fmt.Sprint(i % 900)
		if i%53 == 0 {
			k = "null"
		}
		bv = append(bv, fmt.Sprintf("(%d.5, 'k%d', %d, %s)", i%11, i%900, i, k))
	}
	exec(t, d, "insert into sm values "+strings.Join(sv, ","))
	exec(t, d, "insert into bg values "+strings.Join(bv, ","))
}

// TestNP44FlipMatchesWrittenOrder runs two-table joins written small
// table first, which build the small table since NP-44, against the
// written build (flipJoins=false): plain rows (compared sorted: the
// order is unspecified and does change), aggregates, grouped
// aggregates, windows, extra ON and WHERE conditions on either side,
// NULL keys, int-key and text-key tables, comma joins, and joins whose
// keys only some rows satisfy.
func TestNP44FlipMatchesWrittenOrder(t *testing.T) {
	d := openDB(t)
	np44FlipTables(t, d)
	for _, q := range []string{
		`select s.id, b.id, s.t, b.w from sm s join bg b on s.k = b.k`,
		`select s.id, b.id from sm s join bg b on s.t = b.t`,
		`select s.id, b.id from sm s join bg b on s.k = b.k and s.t = b.t`,
		`select s.id, b.id from sm s join bg b on s.k = b.k and b.w > 3`,
		`select s.id, b.id from sm s join bg b on s.k = b.k and s.g < b.w`,
		`select s.id, b.id from sm s join bg b on s.k = b.k and (s.id + b.id) % 3 = 0`,
		`select s.id, b.id from sm s join bg b on s.k = b.k where s.g = 2`,
		`select s.id, b.id from sm s join bg b on s.k = b.k where b.w + s.g > 9`,
		`select s.id, b.id from sm s join bg b on s.k = b.k where s.id < 50 or b.id < 50`,
		`select s.id, b.id from sm s, bg b where s.k = b.k and s.g <> b.w::int`,
		`select count(*), sum(b.w), min(s.t), max(b.id) from sm s join bg b on s.k = b.k`,
		`select s.g, count(*), sum(b.w) from sm s join bg b on s.k = b.k group by s.g`,
		`select s.g, string_agg(b.t, ',' order by b.id) from sm s join bg b on s.k = b.k group by s.g`,
		`select s.id, b.id, rank() over (partition by s.g order by b.id) from sm s join bg b on s.k = b.k`,
		`select s.g, count(*), sum(count(*)) over () from sm s join bg b on s.k = b.k group by s.g`,
		`select s.id, b.id from sm s join bg b on s.k = b.k order by b.id desc, s.id limit 25`,
	} {
		np44Same(t, d, q, &flipJoins, true)
	}

	// The plan shows the left build: the scanned table first.
	plan := explainText(t, d, `select * from sm s join bg b on s.k = b.k`)
	if !strings.Contains(plan, "Hash Cond: (s.k = b.k)") ||
		strings.Index(plan, "Seq Scan on bg b") > strings.Index(plan, "Seq Scan on sm s") {
		t.Fatalf("flipped plan:\n%s", plan)
	}
	// Written big table first, the right (small) table is built as before.
	plan = explainText(t, d, `select * from bg b join sm s on s.k = b.k`)
	if !strings.Contains(plan, "Hash Cond: (s.k = b.k)") ||
		strings.Index(plan, "Seq Scan on bg b") > strings.Index(plan, "Seq Scan on sm s") {
		t.Fatalf("unflipped plan:\n%s", plan)
	}

	// Execution flips as the plan says. The order rows come out in shows
	// it: a flipped join emits them in the scanned table's order (bg's
	// primary key), the written one in sm's.
	ascending := func(flip bool, col int) bool {
		old := flipJoins
		flipJoins = flip
		defer func() { flipJoins = old }()
		res := exec(t, d, `select s.id, b.id from sm s join bg b on s.k = b.k`)
		for i := 1; i < len(res.Rows); i++ {
			if res.Rows[i][col].(int64) < res.Rows[i-1][col].(int64) {
				return false
			}
		}
		return len(res.Rows) > 100
	}
	if !ascending(true, 1) || ascending(true, 0) || !ascending(false, 0) {
		t.Fatalf("flipped execution order: bg.id ascending %v, sm.id ascending %v (written: sm.id %v)",
			ascending(true, 1), ascending(true, 0), ascending(false, 0))
	}

	// A LIMIT without ORDER BY may take any matching rows: the flipped
	// join returns as many, each a real match.
	res := exec(t, d, `select s.k, b.k from sm s join bg b on s.k = b.k limit 7`)
	if len(res.Rows) != 7 {
		t.Fatalf("limit: %v", res.Rows)
	}
	for _, row := range res.Rows {
		if row[0] != row[1] {
			t.Fatalf("limit row %v is not a match", row)
		}
	}
}

// TestNP44NoFlip: the shapes flipShape leaves alone keep the written
// build: a LEFT JOIN (its unmatched left rows NULL-extend in order), a
// filtered right table (its build is already small), three tables,
// similar sizes, a right table under flipMinRows, and UPDATE ... FROM
// (first match wins).
func TestNP44NoFlip(t *testing.T) {
	d := openDB(t)
	np44FlipTables(t, d)
	exec(t, d, `create table sm2 (id int primary key, k int)`)
	exec(t, d, `insert into sm2 select id, k from sm where id < 400`)
	exec(t, d, `create table tiny (id int primary key, k int)`)
	exec(t, d, `insert into tiny select id, k from sm where id < 100`)
	written := func(q, first string) {
		t.Helper()
		plan := explainText(t, d, q)
		lines := strings.Split(plan, "\n")
		var scans []string
		for _, l := range lines {
			if strings.Contains(l, "Scan on") {
				scans = append(scans, strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(l), "->")))
			}
		}
		if len(scans) == 0 || !strings.HasPrefix(scans[0], first) {
			t.Errorf("%s: want first scan %q in\n%s", q, first, plan)
		}
	}
	written(`select * from sm s left join bg b on s.k = b.k`, "Seq Scan on sm s")
	written(`select * from sm s join bg b on s.k = b.k where b.w = 2.5`, "Seq Scan on sm s")
	written(`select * from sm s join bg b on s.k = b.k join sm2 x on x.k = b.k`, "Seq Scan on sm s")
	written(`select * from sm2 x join sm s on s.k = x.k`, "Seq Scan on sm2 x")
	written(`select * from tiny x join sm s on s.k = x.k`, "Seq Scan on tiny x")
	np44Same(t, d, `select s.id, b.id from sm s left join bg b on s.k = b.k`, &flipJoins, true)

	// UPDATE ... FROM keeps the written order: the target row's first
	// match decides (the plan's fromPlan.flip stays off).
	exec(t, d, `create table up (id int primary key, k int, v int)`)
	exec(t, d, `insert into up select id, k, 0 from sm where id < 300`)
	exec(t, d, `update up set v = b.id from bg b where up.k = b.k`)
	res := exec(t, d, `select count(*) from up u where v <> (select min(b.id) from bg b where b.k = u.k)`)
	if res.Rows[0][0].(int64) != 0 {
		t.Fatalf("update ... from took a later match for %v rows", res.Rows[0][0])
	}
}

// TestNP44BuildLeft checks the counting decision itself at its edges.
func TestNP44BuildLeft(t *testing.T) {
	d := openDB(t)
	for _, tb := range []string{"e0", "e1"} {
		exec(t, d, "create table "+tb+" (id int primary key)")
	}
	fill := func(tb string, n int) {
		exec(t, d, "delete from "+tb)
		if n > 0 {
			exec(t, d, fmt.Sprintf("insert into %s select g from generate_series(1, %d) g", tb, n))
		}
	}
	for _, c := range []struct {
		left, right int
		want        bool
	}{
		{0, 0, false},
		{0, 1023, false}, // right under flipMinRows
		{0, 1024, true},  // an empty left builds nothing
		{511, 1023, false},
		{512, 1024, true},  // exactly flipRatio times, at flipMinRows
		{513, 1025, false}, // just under flipRatio times
		{1024, 2048, true}, // left exactly at the first cap
		{1024, 2047, false},
		{1025, 2050, true},
		{1025, 2049, false},
		{9000, 18000, true},
		{9000, 17999, false},
		{20000, 1000, false},
	} {
		fill("e0", c.left)
		fill("e1", c.right)
		var got bool
		err := d.e.ReadTxn(func(tx *bytdb.Txn) error {
			var err error
			got, err = buildLeft(tx, "e0", "e1")
			return err
		})
		if err != nil {
			t.Fatal(err)
		}
		if got != c.want {
			t.Errorf("left %d, right %d: buildLeft %v, want %v", c.left, c.right, got, c.want)
		}
	}
}

// --- 5. kept build tables ---

// TestNP44KeptHashTables: a correlated subquery whose hash step reads
// nothing of the outer row keeps its build table across outer rows. The
// answers match a build per row (keepHashTables=false) for every
// subquery shape (scalar, EXISTS, IN, ARRAY), with the correlation on
// the probe side, on the build side (never kept), through a LEFT JOIN
// and over a CTE; and the cost per outer row stops growing with the
// built table.
func TestNP44KeptHashTables(t *testing.T) {
	d := openDB(t)
	np44FlipTables(t, d)
	exec(t, d, `create table outer_t (id int primary key, k int)`)
	exec(t, d, `insert into outer_t select id, k from sm where id < 200`)
	for _, q := range []string{
		// Correlated on the probe side (sm), bg's build is kept.
		`select o.id, (select count(*) from sm s join bg b on b.k = s.k where s.id = o.id) from outer_t o`,
		`select o.id, (select sum(b.w) from sm s join bg b on b.t = s.t where s.k = o.k) from outer_t o`,
		`select o.id from outer_t o where exists (select 1 from sm s join bg b on b.k = s.k where s.id = o.id and b.w > 5)`,
		`select o.id from outer_t o where o.k in (select b.k from sm s join bg b on b.k = s.k where s.g = o.id % 7)`,
		`select o.id, array(select b.id from sm s join bg b on b.k = s.k where s.id = o.id) from outer_t o`,
		`select o.id, (select count(b.id) from sm s left join bg b on b.k = s.k where s.id = o.id) from outer_t o`,
		`with c as (select k, count(*) as n from bg group by k)
		 select o.id, (select sum(c.n) from sm s join c on c.k = s.k where s.id = o.id) from outer_t o`,
		// Correlated on the build side: bg carries a template, never kept.
		`select o.id, (select count(*) from sm s join bg b on b.t = s.t where b.k = o.k) from outer_t o`,
		// An outer reference only in ON stays a Cond: the build is kept,
		// ON decides per bucket row.
		`select o.id, (select count(*) from sm s join bg b on b.k = s.k and b.id > o.id where s.g = 1) from outer_t o`,
	} {
		np44Same(t, d, q, &keepHashTables, true)
	}

	// Allocations per outer row: with the table kept, doubling the outer
	// rows adds only the per-row probe work, not another build of bg's
	// 3000 rows per row. Measured: 103 per outer row kept, 19,438 built
	// per row.
	perRow := func(rows int) float64 {
		q := fmt.Sprintf(`select (select count(*) from sm s join bg b on b.k = s.k where s.id = o.id) from outer_t o where o.id < %d`, rows)
		return testing.AllocsPerRun(3, func() { exec(t, d, q) })
	}
	growth := (perRow(200) - perRow(100)) / 100
	if growth > 500 {
		t.Fatalf("allocations per outer row %.0f: the build table is rebuilt per row", growth)
	}
}

// TestNP44NoKeptTablesAcrossWrites: where a statement writes between a
// subquery's runs (ON CONFLICT DO UPDATE per conflicting row, RETURNING
// per affected row), a kept table must give the answers a build per run
// gives. NP-44 kept none there, because each run read the writes before
// it and a table frozen at its first run would have changed the answer.
// Since N-127 those subqueries read the statement's snapshot, which no
// write of the statement reaches, as in Postgres. The runs read the
// same state, so a kept table is safe again (the memos are no longer
// writesBetween), and both builds give Postgres's answers.
func TestNP44NoKeptTablesAcrossWrites(t *testing.T) {
	run := func(keep bool) string {
		old := keepHashTables
		keepHashTables = keep
		defer func() { keepHashTables = old }()
		d := openDB(t)
		exec(t, d, `create table t (id int primary key, k int, v int)`)
		exec(t, d, `create table u (id int primary key, k int)`)
		exec(t, d, `insert into t values (1, 1, 0), (2, 1, 0)`)
		exec(t, d, `insert into u select g, 1 from generate_series(1, 9) g`)
		// Row 3 is inserted between the conflicts of rows 1 and 2; t2 is
		// the hashed (unindexed k) side of the subquery's join.
		exec(t, d, `insert into t values (1, 1, 0), (3, 1, 0), (2, 1, 0) on conflict (id) do update
			set v = (select count(*) from u join t t2 on t2.k = u.k where u.id = excluded.id)`)
		out := np44Text(exec(t, d, `select id, v from t order by id`), false)
		res := exec(t, d, `insert into t values (4, 1, 0), (5, 1, 0), (6, 1, 0)
			returning id, (select count(*) from u join t t2 on t2.k = u.k where u.id = t.id)`)
		return out + "\n" + np44Text(res, true)
	}
	kept, rebuilt := run(true), run(false)
	if kept != rebuilt {
		t.Fatalf("writes between runs:\nkept:\n%s\nrebuilt:\n%s", kept, rebuilt)
	}
	// Row 2's conflict comes after row 3's insert and must not count it
	// (2, not 3), and each RETURNING run counts the three rows there were
	// before the statement, not the ones it inserted.
	want := "int64:1|int64:2|\nint64:2|int64:2|\nint64:3|int64:0|\nint64:4|int64:3|\nint64:5|int64:3|\nint64:6|int64:3|"
	if strings.TrimSpace(rebuilt) != want {
		t.Fatalf("answers differ from Postgres's statement snapshot (N-127):\n%s\nwant:\n%s", rebuilt, want)
	}
}
