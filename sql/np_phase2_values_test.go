package sql

// Regression tests for the neon-relia-perf Phase 2 value and executor
// items: NP-13 (numeric typmod bounds), NP-14 (bit strings), NP-15
// (jsonb numbers, interval parsing), NP-16 (string memory bombs),
// NP-17 (CASE/COALESCE typing, checked argument types) and NP-19
// (cancellation and memory-budget blind spots).

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"
)

// wantErrNP runs q and requires an error containing want. Unlike
// wantErr (fk_test.go) it reports with Errorf, so it is safe inside
// within's goroutine.
func wantErrNP(t *testing.T, d *DB, q, want string) {
	t.Helper()
	_, err := d.Exec(q)
	if err == nil || !strings.Contains(err.Error(), want) {
		t.Errorf("%s:\n err = %v\nwant error containing %q", q, err, want)
	}
}

// TestNP13NumericTypmodBounds: a cast typmod was unbounded, so
// 1::numeric(1000000000, 1000000000) rounded to a billion places.
func TestNP13NumericTypmodBounds(t *testing.T) {
	d := openDB(t)
	within(t, 10*time.Second, "numeric typmods", func() {
		wantErrNP(t, d, `select 1::numeric(1000000000, 1000000000)`, "NUMERIC precision 1000000000 must be between 1 and 1000")
		wantErrNP(t, d, `select 1::numeric(5, 1001)`, "NUMERIC scale 1001 must be between -1000 and 1000")
		wantErrNP(t, d, `select 1::numeric(5, -1001)`, "NUMERIC scale -1001 must be between -1000 and 1000")
		wantErrNP(t, d, `create table n (x numeric(1001, 2))`, "NUMERIC precision 1001")
		// round() with extreme places neither panics nor hangs.
		res, err := d.Exec(`select round(123.456, -2147483648), trunc(123.456, -2147483648), round(1.5, 2147483647)`)
		if err != nil {
			t.Errorf("extreme round: %v", err)
			return
		}
		if got := fmt.Sprint(res.Rows[0][:2]); got != "[0 0]" {
			t.Errorf("extreme round = %s, want [0 0]", got)
		}
	})
}

// TestNP14BitStrings: shift by MinInt64 panicked; an unbounded bit(n)
// length allocated the pad.
func TestNP14BitStrings(t *testing.T) {
	d := openDB(t)
	within(t, 10*time.Second, "bit strings", func() {
		wantRows(t, d, `select B'1010' << (-9223372036854775808), B'1010' >> (-9223372036854775808), B'1010' << -1, B'1010' >> 9223372036854775807`,
			[][]any{{"0000", "0000", "0101", "0000"}})
		wantErrNP(t, d, `select '1'::bit(10000000000)`, "length for type bit")
		wantErrNP(t, d, `select '1'::bit(83886081)`, "cannot exceed 83886080")
		wantErrNP(t, d, `create table b (x bit varying(100000000))`, "cannot exceed 83886080")
		wantRows(t, d, `select 5::bit(4)`, [][]any{{"0101"}})
	})
}

// TestNP15JsonbHugeExponent: containment compared numbers through
// big.Rat, materializing 10^(10^10).
func TestNP15JsonbHugeExponent(t *testing.T) {
	d := openDB(t)
	within(t, 10*time.Second, "jsonb exponent", func() {
		_, _ = d.Exec(`select '1e9999999999' @> '1'`)
		_, _ = d.Exec(`select '[1e9999999999]'::jsonb @> '[1]'`)
	})
	// Numeric equality inside containment still holds across spellings.
	wantRows(t, d, `select '[1.0, 1e3]'::jsonb @> '[1, 1000]', '{"a": 1.50}'::jsonb @> '{"a": 1.5}', '[2]'::jsonb @> '[1]'`,
		[][]any{{true, true, false}})
}

// TestNP16StringBombs: each of these built (or tried to build) gigabytes,
// or panicked on an overflowed size check.
func TestNP16StringBombs(t *testing.T) {
	d := openDB(t)
	within(t, 20*time.Second, "string bombs", func() {
		wantErrNP(t, d, `select repeat('ab', 4611686018427387904)`, "requested length too large")
		wantErrNP(t, d, `select lpad('a', 10000000000)`, "requested length too large")
		wantErrNP(t, d, `select rpad('a', 10000000000, 'é')`, "requested length too large")
		wantErrNP(t, d, `select format(repeat('%1$s', 100000), repeat('a', 100000))`, "requested length too large")
		wantErrNP(t, d, `select replace(repeat('a', 100000), 'a', repeat('b', 10000))`, "requested length too large")
		wantErrNP(t, d, `select regexp_replace(repeat('a', 100000), 'a', repeat('b', 10000), 'g')`, "requested length too large")
		// The citext version (replace~ci) needs an untyped replacement:
		// a text-typed one resolves to plain text replace, as in Postgres.
		wantErrNP(t, d, `select replace(repeat('a', 100000)::citext, 'A', '`+strings.Repeat("b", 10000)+`')`, "requested length too large")
	})
	// Ordinary use is unchanged; an empty search string leaves the text
	// alone, as in Postgres.
	wantRows(t, d, `select repeat('ab', 3), lpad('7', 3, '0'), rpad('ab', 5, 'é'), replace('abc', '', 'x'), replace('abca', 'a', 'xy'),
		format('%s-%s', 'a', 'b'), regexp_replace('aaa', 'a', 'b', 'g')`,
		[][]any{{"ababab", "007", "abééé", "abc", "xybcxy", "a-b", "bbb"}})
}

// TestNP17BranchTypes: CASE and COALESCE took the first concrete branch
// type without checking the rest, so an interval-typed COALESCE could
// evaluate to text and panic a function that asserted an Interval.
func TestNP17BranchTypes(t *testing.T) {
	d := openDB(t)
	wantErrNP(t, d, `select justify_days(coalesce(null::interval, 'x'::text))`, "COALESCE types interval and text cannot be matched")
	wantErrNP(t, d, `select case when true then 1 else 'x'::text end`, "CASE types bigint and text cannot be matched")
	wantErrNP(t, d, `select greatest(1, true)`, "GREATEST types bigint and boolean cannot be matched")
	wantErrNP(t, d, `select cash_words(coalesce(null::money, 'x'::text))`, "cannot be matched")
	wantErrNP(t, d, `select bit_count(coalesce(null::bit(3), 1))`, "cannot be matched")

	// Compatible branches widen to the common type, every row.
	res := exec(t, d, `select case when x = 1 then 1 else 2.5 end, coalesce(null::int, 2.5), greatest(1, 2.5::float8) from generate_series(1, 2) x`)
	for _, row := range res.Rows {
		if got := fmt.Sprintf("%T %T %T", row[0], row[1], row[2]); got != "decimal.Decimal decimal.Decimal float64" {
			t.Errorf("widened types = %s", got)
		}
	}
	// A date branch beside a timestamp one is a timestamp, not a raw
	// day count: of the timestamp's kind, here without time zone, and
	// timestamptz beside a timestamptz (N-124).
	wantRows(t, d, `select (case when true then '2024-01-02'::date else '2024-01-01 10:00'::timestamp end)::text`,
		[][]any{{"2024-01-02 00:00:00"}})
	wantRows(t, d, `select (case when true then '2024-01-02'::date else '2024-01-01 10:00'::timestamptz end)::text`,
		[][]any{{"2024-01-02 00:00:00+00"}})
	// citext meets text as text (case-sensitive comparisons from there).
	wantRows(t, d, `select coalesce(null::citext, 'B'::text) = 'b'`, [][]any{{false}})
	// Untyped literals still adapt.
	wantRows(t, d, `select coalesce(null, 'x'), coalesce(null::int, '5') + 1, justify_days(coalesce(null::interval, '35 days'))::text`,
		[][]any{{"x", int64(6), "1 mon 5 days"}})
}

// TestNP19CancelInMemoryLoops: loops that run over materialized rows,
// with no scan underneath, now notice statement cancellation.
func TestNP19CancelInMemoryLoops(t *testing.T) {
	d := openDB(t)
	exec(t, d, `create table big (id int primary key, x int)`)
	var vals []string
	for i := range 20000 {
		vals = append(vals, fmt.Sprintf("(%d, %d)", i, i%97))
	}
	exec(t, d, "insert into big values "+strings.Join(vals, ","))
	cases := map[string]string{
		// 20000 x 20000 combinations from two CTEs: no scan per probe.
		"cte cross join": `with a as (select x from big), b as (select x from big) select count(*) from a cross join b`,
		// One skewed hash bucket: every row joins on the same key.
		"skewed hash join": `with a as (select 1 as k, id from big), b as (select 1 as k, id from big) select count(*) from a join b on a.k = b.k`,
		// A sliding frame recomputed per row: O(rows x frame). The sum is
		// a float's: an integer sum retracts the rows leaving the frame
		// since NP-43, which makes the same frame O(rows), while a float
		// total has no exact inverse and still recomputes each frame.
		"sliding window": `select sum(x::float8) over (order by id rows between 19999 preceding and current row exclude current row) from big`,
	}
	for name, q := range cases {
		ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
		start := time.Now()
		_, err := d.ExecCtx(ctx, q)
		cancel()
		if el := time.Since(start); el > 5*time.Second {
			t.Errorf("%s: took %v after a 100ms timeout", name, el)
		}
		if err == nil || !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("%s: err = %v, want deadline exceeded", name, err)
		}
	}
}

// TestNP19AggregateBudgetIsQueryWide: the row budget used to be charged
// per accumulator, so many small groups never tripped it.
func TestNP19AggregateBudgetIsQueryWide(t *testing.T) {
	d := openDB(t)
	exec(t, d, `create table g (id int primary key, k int)`)
	var vals []string
	for i := range 5000 {
		vals = append(vals, fmt.Sprintf("(%d, %d)", i, i%100))
	}
	exec(t, d, "insert into g values "+strings.Join(vals, ","))
	d.e.SetMaxResultRows(1000)
	defer d.e.SetMaxResultRows(0)
	// 100 groups of 50 items: each accumulator is small, the total is not.
	wantErrNP(t, d, `select k, string_agg(id::text, ',') from g group by k`, "result row limit")
	wantErrNP(t, d, `select k, count(distinct id) from g group by k`, "result row limit")
	// Under the cap it works.
	d.e.SetMaxResultRows(10000)
	res := exec(t, d, `select k, string_agg(id::text, ',') from g group by k`)
	if len(res.Rows) != 100 {
		t.Errorf("groups = %d", len(res.Rows))
	}
}

// TestNP19DeleteAndCascadeBudget: a DELETE's collected keys are a row
// set held to the cap, and ON DELETE CASCADE still works through it.
func TestNP19DeleteAndCascadeBudget(t *testing.T) {
	d := openDB(t)
	exec(t, d, `create table p (id int primary key)`)
	exec(t, d, `create table c (id int primary key, pid int references p (id) on delete cascade)`)
	exec(t, d, `create table gc (id int primary key, cid int references c (id))`)
	var pv, cv []string
	for i := range 50 {
		pv = append(pv, fmt.Sprintf("(%d)", i))
		cv = append(cv, fmt.Sprintf("(%d, %d)", i, i))
	}
	exec(t, d, "insert into p values "+strings.Join(pv, ","))
	exec(t, d, "insert into c values "+strings.Join(cv, ","))
	exec(t, d, `insert into gc values (1, 7)`)
	// The NO ACTION grandchild blocks the cascade through c.
	wantErrNP(t, d, `delete from p`, "violates foreign key constraint")
	exec(t, d, `delete from gc`)
	d.e.SetMaxResultRows(10)
	wantErrNP(t, d, `delete from p`, "result row limit")
	d.e.SetMaxResultRows(0)
	res := exec(t, d, `delete from p`)
	if res.RowsAffected != 50 {
		t.Errorf("deleted %d", res.RowsAffected)
	}
	wantRows(t, d, `select count(*) from c`, [][]any{{int64(0)}})
}
