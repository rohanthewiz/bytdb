package sql

// NP-43: window execution. The moving and deque strategies and the
// memoized inputs must give every frame the value a fresh accumulation
// gives; windowStrategies=false is that reference (the pre-NP-43
// computation), so most tests here run a query both ways.

import (
	"fmt"
	"math/rand"
	"strings"
	"testing"
)

// np43Run executes q with the window strategies on or off and renders
// the result as text, type included, so NaN compares equal to NaN and
// 1.0 differs from 1.00.
func np43Run(d *DB, q string, on bool) (string, error) {
	old := windowStrategies
	windowStrategies = on
	defer func() { windowStrategies = old }()
	res, err := d.Exec(q)
	if err != nil {
		return "", err
	}
	var b strings.Builder
	for _, r := range res.Rows {
		for _, v := range r {
			fmt.Fprintf(&b, "%T:%s|", v, valText(v))
		}
		b.WriteByte('\n')
	}
	return b.String(), nil
}

// np43Same runs q both ways and fails when the results (or errors)
// differ. It returns the strategies' result.
func np43Same(t *testing.T, d *DB, q string) string {
	t.Helper()
	got, gerr := np43Run(d, q, true)
	want, werr := np43Run(d, q, false)
	if (gerr == nil) != (werr == nil) || (gerr != nil && gerr.Error() != werr.Error()) {
		t.Fatalf("%s\nerror with strategies: %v\nerror recomputing:     %v", q, gerr, werr)
	}
	if got != want {
		t.Fatalf("%s\nwith strategies:\n%s\nrecomputing:\n%s", q, got, want)
	}
	return got
}

// np43Table fills a table w whose columns exercise every moving
// aggregate's input kinds: NULLs everywhere, duplicate order keys
// (peer groups), int and bigint values near the int64 edge, numerics of
// mixed scales with NaN and the infinities, floats, booleans, text,
// money and timestamps that cross month ends.
func np43Table(t *testing.T, d *DB, rows int, seed int64) {
	t.Helper()
	exec(t, d, `create table w (id int primary key, p int, k int, x int, xb bigint, n numeric,
		f float8, b boolean, s text, m money, ts timestamp)`)
	r := rand.New(rand.NewSource(seed))
	pick := func(opts ...string) string { return opts[r.Intn(len(opts))] }
	var vals []string
	for i := range rows {
		vals = append(vals, fmt.Sprintf("(%d, %s, %s, %s, %s, %s, %s, %s, %s, %s, %s)", i,
			pick("0", "1", "2", "null"),
			pick("null", "1", "2", "2", "3", "5", "8", "8", "8", "-4", fmt.Sprint(r.Intn(20))),
			pick("null", "0", "1", "-7", "255", "256", "1000", fmt.Sprint(r.Intn(100)-50)),
			pick("null", "1", "-3", "9223372036854775000", "-9223372036854775000", "4611686018427387904", fmt.Sprint(r.Intn(1000))),
			pick("null", "1.5", "2.25", "3", "0.125", "1.000", "1.0", "-2.50", "'NaN'", "'Infinity'", "'-Infinity'", "100000000000000000000.5"),
			pick("null", "1.5", "0.1", "-2", "1e300", "'NaN'", "3"),
			pick("null", "true", "false", "true"),
			pick("null", "'a'", "'b'", "'B'", "''", "'zz'"),
			pick("null", "1.25", "-3", "100"),
			pick("null", "'2024-01-31'", "'2024-02-29 12:00'", "'2024-03-30 12:00'", "'2024-03-31'", "'2024-04-30'", "'2024-05-01'"),
		))
	}
	exec(t, d, "insert into w values "+strings.Join(vals, ","))
}

// TestNP43StrategiesMatchRecompute runs random window aggregates —
// every moving and deque aggregate, the ones that only recompute, with
// and without FILTER, over ROWS / RANGE / GROUPS frames of every bound
// shape and every EXCLUDE — with the strategies on and off.
func TestNP43StrategiesMatchRecompute(t *testing.T) {
	d := openDB(t)
	np43Table(t, d, 60, 43)
	aggs := []string{
		"count(*)", "count(x)", "count(n)", "sum(x)", "avg(x)", "sum(xb)", "avg(xb)",
		"sum(n)", "avg(n)", "sum(m)", "sum(f)", "avg(f)", "min(x)", "max(x)", "min(n)", "max(n)",
		"min(s)", "max(s)", "min(f)", "max(ts)", "bool_and(b)", "bool_or(b)", "every(b)",
		"bit_xor(x)", "bit_and(x)", "bit_or(xb)", "string_agg(s, ',')", "array_agg(x)",
		"count(distinct k)", "sum(distinct x)",
		"sum(x) filter (where k % 2 = 0)", "count(*) filter (where b)", "min(n) filter (where x > 0)",
		"avg(n) filter (where s <> 'a')", "bool_or(b) filter (where k > 2)",
		// An argument evaluated per row rather than read.
		"sum(x * 2 + k)", "max(n * 2)", "sum(case when b then n else x end)",
	}
	r := rand.New(rand.NewSource(4343))
	type order struct {
		sql   string
		rng   []string // RANGE offsets valid for this key ("" = none)
		multi bool
	}
	orders := []order{
		{"", nil, false},
		{"order by k", []string{"0", "1", "3"}, false},
		{"order by k desc nulls first", []string{"0", "2"}, false},
		{"order by k nulls first", []string{"1", "4"}, false},
		{"order by k, id", nil, true},
		{"order by id", []string{"2", "5"}, false},
		{"order by n", []string{"0.5", "2"}, false},
		{"order by f desc", []string{"1.5"}, false},
		{"order by ts", []string{"'1 day'", "'1 mon'", "'36 hours'"}, false},
		{"order by x / 10", nil, false},
	}
	excludes := []string{"", "", " exclude current row", " exclude group", " exclude ties", " exclude no others"}
	ok, errs := 0, map[string]int{}
	for i := range 1500 {
		o := orders[r.Intn(len(orders))]
		mode := []string{"rows", "range", "groups"}[r.Intn(3)]
		off := func() string {
			if mode == "range" {
				if len(o.rng) == 0 {
					return "1" // errors the same both ways
				}
				return o.rng[r.Intn(len(o.rng))]
			}
			return fmt.Sprint(r.Intn(4))
		}
		bound := func(start bool) string {
			switch r.Intn(5) {
			case 0:
				if start {
					return "unbounded preceding"
				}
				return "unbounded following"
			case 1:
				return off() + " preceding"
			case 2:
				return "current row"
			default:
				return off() + " following"
			}
		}
		frame := ""
		if r.Intn(6) > 0 {
			frame = fmt.Sprintf("%s between %s and %s%s", mode, bound(true), bound(false), excludes[r.Intn(len(excludes))])
		}
		part := []string{"", "partition by p", "partition by p, b"}[r.Intn(3)]
		agg := aggs[r.Intn(len(aggs))]
		q := fmt.Sprintf("select id, %s over (%s %s %s) from w order by id", agg, part, o.sql, frame)
		if i%10 == 0 {
			// Two windows over the same rows, one reading the other's
			// partition: the shared env must not leak a row between them.
			q = fmt.Sprintf("select id, %s over (%s %s %s), count(*) over (partition by k order by id rows 1 preceding) from w order by id",
				agg, part, o.sql, frame)
		}
		if _, err := np43Run(d, q, true); err != nil {
			errs[err.Error()]++
		} else {
			ok++
		}
		np43Same(t, d, q)
	}
	// The refused frame shapes (a start after the end, GROUPS without
	// ORDER BY, RANGE offsets over two keys) error the same both ways;
	// most queries must run, or the comparison says little.
	t.Logf("%d of 1500 ran", ok)
	for e, n := range errs {
		t.Logf("%4d refused: %s", n, e)
	}
	if ok < 1000 {
		t.Errorf("only %d of 1500 queries ran", ok)
	}
}

// TestNP43MovingValues pins values the moving strategies compute where
// the inverse is delicate, each also checked against the recompute.
func TestNP43MovingValues(t *testing.T) {
	d := openDB(t)
	exec(t, d, `create table v (id int primary key, n numeric, x int, b boolean, s numeric)`)
	exec(t, d, `insert into v values
		(1, 1.000, 5, true, 1.0), (2, 2, null, false, 1.00), (3, 3.5, 3, true, 2),
		(4, 'NaN', 6, true, 1.00), (5, 4, null, null, 0.5), (6, 1.25, 7, true, 1.0)`)
	cases := []struct {
		q    string
		want string
	}{
		// The total's scale is the largest present: 1.000 leaving takes
		// the sum back to scale 1 (Postgres restarts the aggregate there).
		{`select sum(n) over (order by id rows between 1 preceding and current row) from v order by id`,
			"decimal.Decimal:1.000|\ndecimal.Decimal:3.000|\ndecimal.Decimal:5.5|\ndecimal.Decimal:NaN|\ndecimal.Decimal:NaN|\ndecimal.Decimal:5.25|\n"},
		{`select avg(x) over (order by id rows between 1 preceding and 1 following) from v order by id`,
			"decimal.Decimal:5.0000000000000000|\ndecimal.Decimal:4.0000000000000000|\ndecimal.Decimal:4.5000000000000000|\ndecimal.Decimal:4.5000000000000000|\ndecimal.Decimal:6.5000000000000000|\ndecimal.Decimal:7.0000000000000000|\n"},
		// bool_and turns back to true once the false leaves.
		{`select bool_and(b) over (order by id rows between 1 preceding and current row) from v order by id`,
			"bool:true|\nbool:false|\nbool:false|\nbool:true|\nbool:true|\nbool:true|\n"},
		// bit_xor over a frame of NULLs alone is NULL; xor retracts.
		{`select bit_xor(x) over (order by id rows between current row and 1 following) from v order by id`,
			"int64:5|\nint64:3|\nint64:5|\nint64:6|\nint64:7|\nint64:7|\n"},
		{`select bit_xor(x) over (order by id rows between current row and current row) from v where x is null order by id`,
			"<nil>:<nil>|\n<nil>:<nil>|\n"},
		// Among equal minimums the last in frame order wins, as in a
		// fresh accumulation: 1.0, then 1.00, then 1.00 (row 4), then 1.0.
		{`select min(s) over (order by id rows between 1 preceding and 1 following) from v order by id`,
			"decimal.Decimal:1.00|\ndecimal.Decimal:1.00|\ndecimal.Decimal:1.00|\ndecimal.Decimal:0.5|\ndecimal.Decimal:0.5|\ndecimal.Decimal:0.5|\n"},
		{`select max(s) over (order by id rows between 1 preceding and 1 following) from v order by id`,
			"decimal.Decimal:1.00|\ndecimal.Decimal:2|\ndecimal.Decimal:2|\ndecimal.Decimal:2|\ndecimal.Decimal:1.0|\ndecimal.Decimal:1.0|\n"},
		// EXCLUDE CURRENT ROW over the whole partition, retracting one row.
		{`select count(x), sum(x) over (order by id rows between unbounded preceding and unbounded following exclude current row)
			from v group by id, x order by id`, ""},
		{`select sum(x) over (order by id rows between unbounded preceding and unbounded following exclude current row) from v order by id`,
			"int64:16|\nint64:21|\nint64:18|\nint64:15|\nint64:21|\nint64:14|\n"},
	}
	for _, c := range cases {
		got := np43Same(t, d, c.q)
		if c.want != "" && got != c.want {
			t.Errorf("%s\ngot:\n%s\nwant:\n%s", c.q, got, c.want)
		}
	}
}

// TestNP43CalendarRangeMovesBack: under RANGE ... '1 mon' PRECEDING over
// timestamps the exact frame start can move back a row (NP-24). Since
// N-125 the start stays put there, as Postgres's does, so the frames no
// longer move back; the strategies must still agree with recomputing on
// that data (the mover's and the deque's rebuilds remain as guards).
func TestNP43CalendarRangeMovesBack(t *testing.T) {
	d := openDB(t)
	exec(t, d, `create table c (id int primary key, ts timestamp, x int)`)
	exec(t, d, `insert into c values (1, '2024-02-29 00:00', 1), (2, '2024-02-29 12:00', 2),
		(3, '2024-03-30 12:00', 4), (4, '2024-03-31 00:00', 8), (5, '2024-04-30 00:00', 16)`)
	for _, agg := range []string{"sum(x)", "count(*)", "max(x)", "min(x)", "bit_xor(x)"} {
		np43Same(t, d, fmt.Sprintf(`select %s over (order by ts range between '1 mon' preceding and current row) from c order by id`, agg))
		np43Same(t, d, fmt.Sprintf(`select %s over (order by ts range between '1 mon' preceding and '1 mon' following exclude current row) from c order by id`, agg))
	}
}

// TestNP43VolatileArgsNotMemoized: a volatile argument evaluates per
// frame row, as before and as in Postgres; volatility is found through
// nested calls and subqueries.
func TestNP43VolatileArgsNotMemoized(t *testing.T) {
	for src, want := range map[string]bool{
		"select x + 1":                         false,
		"select random()":                      true,
		"select abs(random() - 0.5) * 2":       true,
		"select (select nextval('s'))":         true,
		"select coalesce(x, 1)":                false,
		"select gen_random_uuid()::text":       true,
		"select now()":                         false,
		"select clock_timestamp()":             true,
		"select (select max(y) from t)":        false,
		"select case when x then random() end": true,
	} {
		sel := mustParse(t, src).(*Select)
		if got := exprVolatile(sel.Items[0].Ex); got != want {
			t.Errorf("exprVolatile(%s) = %v, want %v", src, got, want)
		}
	}
	d := openDB(t)
	exec(t, d, `create table r (id int primary key)`)
	exec(t, d, `insert into r select generate_series(1, 50)`)
	// 0 <= random() < 1, so each frame's sum lies in [0, frame rows).
	res := exec(t, d, `select count(*) from (select sum(random()) over (order by id rows between 2 preceding and current row) as s from r) q
		where s >= 0 and s < 3`)
	if fmt.Sprint(res.Rows) != "[[50]]" {
		t.Errorf("rows = %v", res.Rows)
	}
}

// TestNP43AllocsPerRow: a sliding frame of width W used to cost an
// allocation per frame row (an environment copy per evaluation), W per
// output row; EXCLUDE CURRENT ROW over the whole partition, one per row
// of every frame, rows per output row. Each now costs a few per output
// row, whatever the width: measured as the growth from n to 2n rows.
func TestNP43AllocsPerRow(t *testing.T) {
	d := openDB(t)
	exec(t, d, `create table a (id int primary key, x int, f float8)`)
	exec(t, d, `insert into a select i, i % 97, i * 0.5 from generate_series(0, 3999) i`)
	for _, c := range []struct {
		name, q string
		max     float64
	}{
		{"sliding sum", `select sum(x) over (order by id rows between 50 preceding and 50 following) from a where id < %d`, 12},
		{"sliding max", `select max(x) over (order by id rows between 50 preceding and 50 following) from a where id < %d`, 12},
		{"exclude current", `select count(x) over (order by id rows between unbounded preceding and unbounded following exclude current row) from a where id < %d`, 12},
		{"partitioned rank", `select rank() over (partition by x order by f) from a where id < %d`, 12},
		{"running sum", `select sum(f) over (partition by x order by id) from a where id < %d`, 12},
	} {
		allocs := func(n int) float64 {
			q := fmt.Sprintf(c.q, n)
			return testing.AllocsPerRun(3, func() {
				if _, err := d.Exec(q); err != nil {
					t.Fatal(err)
				}
			})
		}
		a1, a2 := allocs(1000), allocs(2000)
		if per := (a2 - a1) / 1000; per > c.max {
			t.Errorf("%s: %.1f allocations per row (%v at 1000 rows, %v at 2000), want <= %v", c.name, per, a1, a2, c.max)
		}
	}
}

// TestNP43SortAndPartitions: the partition and ORDER BY work that every
// window shares — first-seen partitions, the stable order of ties, NULL
// placement and descending keys, rank and percent_rank over the peers —
// against the reference, over many partitions.
func TestNP43SortAndPartitions(t *testing.T) {
	d := openDB(t)
	np43Table(t, d, 300, 7)
	for _, q := range []string{
		`select id, row_number() over (order by k) from w order by id`,
		`select id, row_number() over (partition by p order by k desc nulls last, s) from w order by id`,
		`select id, rank() over (partition by s order by x nulls first), dense_rank() over (order by n) from w order by id`,
		`select id, percent_rank() over (partition by p, b order by k), cume_dist() over (order by f desc) from w order by id`,
		`select id, ntile(4) over (partition by p order by id), lag(x, 2) over (order by k, id), lead(s) over (partition by b order by ts) from w order by id`,
		`select id, first_value(x) over (partition by k order by id rows between 1 following and 3 following),
			last_value(n) over (order by k groups between 1 preceding and current row exclude ties),
			nth_value(s, 2) over (partition by p order by k range between 2 preceding and 1 following) from w order by id`,
		`select id, row_number() over (partition by p) from w order by id`,
		`select p, rank() over (order by sum(x) desc), sum(count(*)) over (order by p rows 1 preceding) from w group by p order by p`,
	} {
		np43Same(t, d, q)
	}
}

// TestNP43TiesKeepScanOrder: the partition sort is pdqsort with the base
// row index as the last key, which must number tied rows in scan order
// exactly as the stable sort did. w scans in id order, so within a
// partition and a sort key, row_number rises with id.
func TestNP43TiesKeepScanOrder(t *testing.T) {
	d := openDB(t)
	np43Table(t, d, 400, 11)
	for _, q := range []string{
		`select p, k, id, row_number() over (partition by p order by k) from w`,
		`select p, k, id, row_number() over (partition by p order by k desc nulls last) from w`,
		`select b, s, id, row_number() over (partition by b order by s nulls first) from w`,
	} {
		res := exec(t, d, q)
		last := map[string][2]int64{} // partition|key -> (id, row_number) of the last row seen
		for _, r := range res.Rows {
			pk := fmt.Sprintf("%v|%v", r[0], r[1])
			id, rn := r[2].(int64), r[3].(int64)
			if prev, ok := last[pk]; ok && (id > prev[0]) != (rn > prev[1]) {
				t.Fatalf("%s: tie %s numbered out of scan order: id %d -> %d, row_number %d -> %d", q, pk, prev[0], id, prev[1], rn)
			}
			last[pk] = [2]int64{id, rn}
		}
	}
}
