package sql

// Regression tests for the neon-relia-perf Phase 2 parser items: NP-10
// (unguarded parser recursion), NP-11 (exponential AST sharing from
// desugarings, volatile double evaluation) and NP-12 (exponential
// backtracking in the SQL keyword call forms). Every input here used to
// crash the process or hang it, so each runs under a deadline: a
// regression fails fast instead of stalling the suite.

import (
	"fmt"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"
)

// within runs fn and fails the test if it does not return in d. The
// goroutine is abandoned on timeout; the test binary exits soon after.
func within(t *testing.T, d time.Duration, name string, fn func()) {
	t.Helper()
	done := make(chan struct{})
	go func() {
		defer close(done)
		fn()
	}()
	select {
	case <-done:
	case <-time.After(d):
		t.Fatalf("%s: did not finish within %v (exponential or unbounded work)", name, d)
	}
}

// TestNP10ParserRecursionGuards: repeated EXPLAIN and deeply
// parenthesized DEFAULTs recursed without the depth guard, overflowing
// the goroutine stack — a fatal error recover() cannot catch. Both must
// now be ordinary errors.
func TestNP10ParserRecursionGuards(t *testing.T) {
	within(t, 10*time.Second, "explain chain", func() {
		_, err := Parse(strings.Repeat("explain ", 200_000) + "select 1")
		if err == nil {
			t.Error("EXPLAIN EXPLAIN ... parsed")
		}
	})
	// A single EXPLAIN still works.
	if _, err := Parse("explain select 1"); err != nil {
		t.Fatalf("explain select 1: %v", err)
	}

	within(t, 10*time.Second, "default parens", func() {
		q := "create table t (a int default " + strings.Repeat("(", 200_000) + "1" + strings.Repeat(")", 200_000) + ")"
		_, err := Parse(q)
		if err == nil || !strings.Contains(err.Error(), "nested too deeply") {
			t.Errorf("deep DEFAULT parens: err = %v, want nested too deeply", err)
		}
	})
	// Ordinary parenthesized defaults keep working.
	d := openDB(t)
	exec(t, d, `create table t (id int primary key, a int default ((7)))`)
	exec(t, d, `insert into t (id) values (1)`)
	wantRows(t, d, `select a from t`, [][]any{{int64(7)}})
}

// TestNP11ChainedBetweenAndDistinct: chaining BETWEEN SYMMETRIC built
// 4^N logical paths and IS DISTINCT FROM 2^N, because each desugaring
// referenced its operand several times. As single nodes they are linear.
func TestNP11ChainedBetweenAndDistinct(t *testing.T) {
	d := openDB(t)
	within(t, 20*time.Second, "between symmetric chain", func() {
		// true BETWEEN SYMMETRIC false AND true is true at every level.
		q := "select true" + strings.Repeat(" between symmetric false and true", 40)
		res, err := d.Exec(q)
		if err != nil {
			t.Errorf("between chain: %v", err)
			return
		}
		if res.Rows[0][0] != true {
			t.Errorf("between chain = %v, want true", res.Rows[0][0])
		}
	})
	within(t, 20*time.Second, "not between chain", func() {
		q := "select true" + strings.Repeat(" not between symmetric false and false", 41)
		// true NOT BETWEEN false AND false is true; true again for each
		// level, since the operand stays true.
		res, err := d.Exec(q)
		if err != nil {
			t.Errorf("not between chain: %v", err)
			return
		}
		if res.Rows[0][0] != true {
			t.Errorf("not between chain = %v, want true", res.Rows[0][0])
		}
	})
	within(t, 20*time.Second, "is distinct chain", func() {
		// Each level flips the value: x IS DISTINCT FROM true is NOT x.
		q := "select true" + strings.Repeat(" is distinct from true", 61)
		res, err := d.Exec(q)
		if err != nil {
			t.Errorf("distinct chain: %v", err)
			return
		}
		if res.Rows[0][0] != false {
			t.Errorf("distinct chain = %v, want false (61 flips)", res.Rows[0][0])
		}
	})
	within(t, 20*time.Second, "explain between chain", func() {
		q := "explain select true" + strings.Repeat(" between symmetric false and true", 40)
		if _, err := d.Exec(q); err != nil {
			t.Errorf("explain between chain: %v", err)
		}
	})
}

// TestNP11BetweenParity: the ExBetween node (a non-column operand) must
// answer exactly as the desugared comparisons (a column operand) do,
// three-valued logic included, for every form.
func TestNP11BetweenParity(t *testing.T) {
	d := openDB(t)
	exec(t, d, `create table t (id int primary key, n int, lo int, hi int)`)
	exec(t, d, `insert into t values
		(1, 5, 1, 10), (2, 10, 10, 1), (3, null, 1, 10), (4, 5, null, 10),
		(5, 5, 1, null), (6, 0, 1, 10), (7, 11, 10, 1), (8, 5, 6, null), (9, 5, null, 4)`)
	forms := []string{"between", "not between", "between symmetric", "not between symmetric"}
	for _, f := range forms {
		plain := `select id, n ` + f + ` lo and hi from t order by id`
		node := `select id, (n + 0) ` + f + ` lo and hi from t order by id`
		a, b := exec(t, d, plain), exec(t, d, node)
		if !reflect.DeepEqual(a.Rows, b.Rows) {
			t.Errorf("%s:\n desugared %v\n node      %v", f, a.Rows, b.Rows)
		}
		wa := ids(t, d, `select id from t where n `+f+` lo and hi order by id`)
		wb := ids(t, d, `select id from t where n * 1 `+f+` lo and hi order by id`)
		if !reflect.DeepEqual(wa, wb) {
			t.Errorf("WHERE %s: desugared %v, node %v", f, wa, wb)
		}
	}
	// Column names stay ?column?, as for any operator.
	res := exec(t, d, `select (n + 0) between 1 and 2, n is distinct from 1 from t where id = 1`)
	if got := []string{res.Cols[0], res.Cols[1]}; !reflect.DeepEqual(got, []string{"?column?", "?column?"}) {
		t.Errorf("column names = %v", got)
	}
}

// TestNP11BetweenTypedConversions: comparing a non-column operand with
// bounds of other types converts it per bound (date against a timestamp
// bound is widened; against a date bound it is not), as the two
// comparisons would.
func TestNP11BetweenTypedConversions(t *testing.T) {
	d := openDB(t)
	exec(t, d, `create table ev (id int primary key, d date)`)
	exec(t, d, `insert into ev values (1, '2024-01-01'), (2, '2024-01-02'), (3, '2024-01-03'), (4, null)`)
	q := `select id from ev where d + 0 between '2024-01-01 12:00'::timestamp and '2024-01-03'::date order by id`
	if got := ids(t, d, q); !reflect.DeepEqual(got, []int64{2, 3}) {
		t.Errorf("date between timestamp and date = %v, want [2 3]", got)
	}
	q = `select id from ev where d + 0 between symmetric '2024-01-03'::date and '2024-01-01 12:00'::timestamp order by id`
	if got := ids(t, d, q); !reflect.DeepEqual(got, []int64{2, 3}) {
		t.Errorf("symmetric mixed bounds = %v, want [2 3]", got)
	}
	// Untyped bounds take the operand's type.
	q = `select id from ev where d + 1 between '2024-01-03' and '2024-01-04' order by id`
	if got := ids(t, d, q); !reflect.DeepEqual(got, []int64{2, 3}) {
		t.Errorf("untyped bounds = %v, want [2 3]", got)
	}
	// Placeholders as bounds still bind.
	if got := ids(t, d, `select id from ev where d + 0 between $1 and $2 order by id`, "2024-01-02", "2024-01-03"); !reflect.DeepEqual(got, []int64{2, 3}) {
		t.Errorf("param bounds = %v, want [2 3]", got)
	}
	// citext against a text bound is cast to text per bound (case
	// sensitive), against an untyped bound it stays citext: the node
	// must agree with the desugared column form either way.
	exec(t, d, `create table ci (id int primary key, c citext)`)
	exec(t, d, `insert into ci values (1, 'B'), (2, 'b'), (3, 'Z')`)
	for _, bounds := range []string{`'a'::text and 'c'::text`, `'a' and 'c'`, `'a'::text and 'c'`} {
		col := ids(t, d, `select id from ci where c between `+bounds+` order by id`)
		node := ids(t, d, `select id from ci where (c || '')::citext between `+bounds+` order by id`)
		if !reflect.DeepEqual(col, node) {
			t.Errorf("citext between %s: column %v, node %v", bounds, col, node)
		}
	}
	wantRows(t, d, `select upper(c)::citext between 'a'::text and 'c'::text, upper(c)::citext between 'a' and 'c' from ci where id = 2`,
		[][]any{{false, true}})
}

// TestNP11VolatileOnce: a volatile operand is evaluated once per row,
// not once per reference in the desugared form.
func TestNP11VolatileOnce(t *testing.T) {
	d := openDB(t)
	exec(t, d, `create sequence s`)
	wantRows(t, d, `select nextval('s') between 1 and 10`, [][]any{{true}})
	wantRows(t, d, `select currval('s')`, [][]any{{int64(1)}})
	wantRows(t, d, `select nextval('s') between symmetric 10 and 1`, [][]any{{true}})
	wantRows(t, d, `select currval('s')`, [][]any{{int64(2)}})
	wantRows(t, d, `select nextval('s') is distinct from 0`, [][]any{{true}})
	wantRows(t, d, `select currval('s')`, [][]any{{int64(3)}})
	wantRows(t, d, `select nextval('s') is not distinct from 4`, [][]any{{true}})
	wantRows(t, d, `select currval('s')`, [][]any{{int64(4)}})
}

// TestNP11DistinctSemantics pins IS [NOT] DISTINCT FROM over NULLs and
// values, in the select list, WHERE, HAVING and a CHECK.
func TestNP11DistinctSemantics(t *testing.T) {
	d := openDB(t)
	wantRows(t, d, `select null is distinct from null, null is distinct from 1, 1 is distinct from 1, 1 is distinct from 2,
		null is not distinct from null, null is not distinct from 1, 1 is not distinct from 1, 1 is not distinct from 2`,
		[][]any{{false, true, false, true, true, false, true, false}})
	exec(t, d, `create table p (id int primary key, a int, b int check (b is distinct from 0))`)
	exec(t, d, `insert into p values (1, 1, 1), (2, null, null), (3, 1, null), (4, 2, 3)`)
	if got := ids(t, d, `select id from p where a is not distinct from b order by id`); !reflect.DeepEqual(got, []int64{1, 2}) {
		t.Errorf("WHERE not distinct = %v", got)
	}
	if _, err := d.Exec(`insert into p values (5, 1, 0)`); err == nil {
		t.Error("CHECK (b IS DISTINCT FROM 0) admitted 0")
	}
	wantRows(t, d, `select count(*) from p having sum(a) is distinct from 0`, [][]any{{int64(4)}})
	wantRows(t, d, `select sum(a) between 1 and 10 from p`, [][]any{{true}})
	// Typed comparison: a date against a timestamp literal widens.
	wantRows(t, d, `select '2024-01-01'::date is not distinct from '2024-01-01 00:00'::timestamp`, [][]any{{true}})
}

// TestNP11NestedRowInRefused: (a, b) IN (...) lowers to an OR of row
// equalities that each reference the row again; nesting row INs in the
// row multiplies that per level. It must be refused as too complex
// quickly, while a long flat list keeps working.
func TestNP11NestedRowInRefused(t *testing.T) {
	d := openDB(t)
	within(t, 20*time.Second, "nested row in", func() {
		e := "true"
		for range 15 {
			e = "((" + e + ", true) in ((true, true), (false, true), (true, false), (false, false)))"
		}
		_, err := d.Exec("select " + e)
		if err == nil || !strings.Contains(err.Error(), "statement too complex") {
			t.Errorf("nested row IN: err = %v, want statement too complex", err)
		}
	})
	exec(t, d, `create table r (a int, b int, primary key (a, b))`)
	exec(t, d, `insert into r values (1, 2), (3, 4)`)
	var items []string
	for i := range 50_000 {
		items = append(items, "("+strconv.Itoa(i)+", "+strconv.Itoa(i+1)+")")
	}
	res := exec(t, d, "select count(*) from r where (a, b) in ("+strings.Join(items, ", ")+")")
	if res.Rows[0][0] != int64(2) {
		t.Errorf("flat row IN count = %v, want 2", res.Rows[0][0])
	}
	// A shallow nesting is still fine.
	wantRows(t, d, `select ((1, 2) in ((1, 2)), 1) in ((true, 1))`, [][]any{{true}})
}

// TestNP11CitextTranslateNested: the citext translate rewrite
// referenced its arguments twice per call; nested 40 deep it must be
// immediate and still fold case.
func TestNP11CitextTranslateNested(t *testing.T) {
	d := openDB(t)
	within(t, 20*time.Second, "nested citext translate", func() {
		q := "select " + strings.Repeat("translate(", 40) + "'Hello'::citext" + strings.Repeat(", 'L', 'l')::citext", 40)
		res, err := d.Exec(q)
		if err != nil {
			t.Errorf("nested translate: %v", err)
			return
		}
		if fmt.Sprint(res.Rows[0][0]) != "Hello" {
			t.Errorf("nested translate = %v, want Hello", res.Rows[0][0])
		}
	})
	res := exec(t, d, `select translate('HeLLo'::citext, 'l', 'x'), translate(null::citext, 'l', 'x')`)
	if got := fmt.Sprint(res.Rows[0]); got != "[Hexxo <nil>]" {
		t.Errorf("citext translate = %s, want [Hexxo <nil>]", got)
	}
}

// TestNP12SQLFuncFormLinear: substring/overlay/position parsed their
// first argument, rewound on the comma form, and parsed it again — 2^N
// for N levels — leaking the derived tables it hoisted. Nested 40 deep
// they must parse at once, and the hoisting must happen once.
func TestNP12SQLFuncFormLinear(t *testing.T) {
	d := openDB(t)
	within(t, 20*time.Second, "nested substring", func() {
		q := "select " + strings.Repeat("substring(", 40) + "'abcdef'" + strings.Repeat(", 1, 5)", 40)
		res, err := d.Exec(q)
		if err != nil {
			t.Errorf("nested substring: %v", err)
			return
		}
		if res.Rows[0][0] != "abcde" {
			t.Errorf("nested substring = %v", res.Rows[0][0])
		}
	})
	within(t, 20*time.Second, "nested overlay", func() {
		q := "select " + strings.Repeat("overlay(", 40) + "'abc'" + strings.Repeat(", 'x', 1)", 40)
		res, err := d.Exec(q)
		if err != nil {
			t.Errorf("nested overlay: %v", err)
			return
		}
		if res.Rows[0][0] != "xbc" {
			t.Errorf("nested overlay = %v", res.Rows[0][0])
		}
	})
	within(t, 20*time.Second, "nested position comma form", func() {
		// position(a, b) is not the IN form: each level is tried as the
		// keyword form, missed, and re-parsed as a call. Only the parse
		// is under test.
		q := "select " + strings.Repeat("position(", 40) + "'a'" + strings.Repeat(", 'b')", 40)
		_, _ = Parse(q)
	})
	// The keyword forms still parse.
	wantRows(t, d, `select substring('abcdef' from 2 for 3), overlay('abcdef' placing 'XY' from 2), position('c' in 'abc')`,
		[][]any{{"bcd", "aXYdef", int64(3)}})

	// A derived table inside the first argument is hoisted exactly once.
	for _, q := range []string{
		`select substring((select x from (select 'abc' as x) d), 1, 2)`,
		`select overlay((select x from (select 'abc' as x) d), 'z', 1)`,
		`select position((select x from (select 'b' as x) d), 'abc')`,
	} {
		st, err := Parse(q)
		if err != nil {
			t.Fatalf("Parse(%q): %v", q, err)
		}
		if n := len(st.(*Select).With); n != 1 {
			t.Errorf("%s: %d WITH entries, want 1", q, n)
		}
	}
	wantRows(t, d, `select substring((select x from (select 'abc' as x) d), 1, 2)`, [][]any{{"ab"}})
}
