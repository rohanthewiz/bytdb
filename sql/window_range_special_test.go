package sql

// N-061 and N-064: RANGE offset frames over numeric keys (exact, with
// Postgres's in_range_numeric_numeric special-value rules), quoted
// offsets, and date keys with interval offsets.

import (
	"fmt"
	"path/filepath"
	"strings"
	"testing"

	"github.com/rohanthewiz/bytdb"
)

// TestRangeFrameSpecialValues checks the PG16 reference answers
// recorded in 2026-1120-1558-n051-numeric-nan-infinity: counts over
// ORDER BY x for five frames, on a numeric and a float8 key holding
// -Infinity, -1, 0, 2.5, Infinity, NaN and NULL.
func TestRangeFrameSpecialValues(t *testing.T) {
	d := openDB(t)
	exec(t, d, `create table r (id int primary key, x numeric, f float8)`)
	exec(t, d, `insert into r values
		(1, '-Infinity', '-Infinity'), (2, -1, -1), (3, 0, 0), (4, 2.5, 2.5),
		(5, 'Infinity', 'Infinity'), (6, 'NaN', 'NaN'), (7, null, null)`)
	want := [][]int64{ // id 1..7: a b c d e
		{1, 5, 1, 5, 1},
		{2, 4, 2, 4, 1},
		{3, 3, 2, 3, 1},
		{4, 2, 1, 2, 1},
		{5, 1, 1, 1, 5},
		{1, 1, 1, 1, 6},
		{1, 1, 1, 1, 7},
	}
	for _, col := range []string{"x", "f"} {
		q := strings.ReplaceAll(`select id,
			count(*) over (order by K range between 'Infinity' preceding and current row) a,
			count(*) over (order by K range between current row and 'Infinity' following) b,
			count(*) over (order by K range between 1 preceding and 1 following) c,
			count(*) over (order by K desc range between 'Infinity' preceding and current row) d,
			count(*) over (order by K range between unbounded preceding and 'Infinity' preceding) e
			from r order by id`, "K", col)
		res := exec(t, d, q)
		for i, row := range res.Rows {
			for j, w := range want[i] {
				if row[j+1] != w {
					t.Errorf("key %s, id %v, frame %c: %v, want %d", col, row[0], 'a'+j, row[j+1], w)
				}
			}
		}
	}
	// NaN and negative sizes are 22013's wording, -Infinity included.
	for _, col := range []string{"x", "f"} {
		for _, off := range []string{`'NaN'`, `'-Infinity'`, `-1`, `-0.5`} {
			q := fmt.Sprintf(`select count(*) over (order by %s range between %s preceding and current row) from r`, col, off)
			if _, err := d.Exec(q); err == nil || !strings.Contains(err.Error(), "invalid preceding or following size") {
				t.Errorf("%s: %v, want invalid size", q, err)
			}
		}
	}
}

// TestRangeFrameNumericExact: numeric keys frame in exact decimal
// arithmetic. 0.1's frame CURRENT ROW AND 0.2 FOLLOWING ends at exactly
// 0.3, so it holds 0.3 but not 0.30000000000000000001. Through float8
// the threshold would be 0.30000000000000004 and the key would round
// to 0.3, which lets it in (4 rows instead of 3).
func TestRangeFrameNumericExact(t *testing.T) {
	d := openDB(t)
	exec(t, d, `create table n (id int primary key, x numeric, i int)`)
	exec(t, d, `insert into n values (1, 0.1, 1), (2, 0.2, 2), (3, 0.3, 3), (4, 0.30000000000000000001, 4), (5, 10, 5)`)
	cases := []struct {
		q    string
		want []int64
	}{
		{`select count(*) over (order by x range between current row and 0.2 following) from n order by id`,
			[]int64{3, 3, 2, 1, 1}},
		{`select count(*) over (order by x range between 0.2 preceding and current row) from n order by id`,
			[]int64{1, 2, 3, 3, 1}},
		// An integer offset over a numeric key, and a numeric offset
		// over an integer key, both compare exactly.
		{`select count(*) over (order by x range between 10 preceding and current row) from n order by id`,
			[]int64{1, 2, 3, 4, 5}},
		{`select count(*) over (order by i range between 1.5 preceding and 0.5 following) from n order by id`,
			[]int64{1, 2, 2, 2, 2}},
		// DESC flips the direction: PRECEDING means larger keys.
		{`select count(*) over (order by x desc range between 0.2 preceding and current row) from n order by id`,
			[]int64{3, 3, 2, 1, 1}},
		// A quoted offset reads as the key's type.
		{`select count(*) over (order by x range between '0.2' preceding and current row) from n order by id`,
			[]int64{1, 2, 3, 3, 1}},
	}
	for _, c := range cases {
		res := exec(t, d, c.q)
		for i, w := range c.want {
			if res.Rows[i][0] != w {
				t.Errorf("%s: row %d = %v, want %d (all %v)", c.q, i+1, res.Rows[i][0], w, res.Rows)
				break
			}
		}
	}
	// A placeholder offset over a numeric key describes as numeric.
	info := describe(t, d, `select count(*) over (order by x range between $1 preceding and current row) from n`)
	if len(info.Params) != 1 || info.Params[0] != "numeric" {
		t.Errorf("numeric offset param: %v", info.Params)
	}
}

// TestRangeFrameDateInterval (N-064): a date key takes an interval
// distance, compared as Postgres's in_range_date_interval does: both
// dates at midnight, the interval added on the calendar.
func TestRangeFrameDateInterval(t *testing.T) {
	d := openDB(t)
	exec(t, d, `create table ev (id int primary key, d date)`)
	exec(t, d, `insert into ev values (1, '2024-01-01'), (2, '2024-01-02'), (3, '2024-01-03'),
		(4, '2024-01-08'), (5, '2024-01-31'), (6, '2024-02-29'), (7, null), (8, 'infinity')`)
	cases := []struct {
		q    string
		want []int64
	}{
		{`select count(*) over (order by d range between interval '7 days' preceding and current row) from ev order by id`,
			[]int64{1, 2, 3, 4, 1, 1, 1, 1}},
		// 36 hours reaches a day and a half: Jan 1 12:00 from Jan 3, so
		// Jan 2 is in and Jan 1 out, with no rounding to whole days.
		{`select count(*) over (order by d range between interval '36 hours' preceding and current row) from ev order by id`,
			[]int64{1, 2, 2, 1, 1, 1, 1, 1}},
		{`select count(*) over (order by d range between current row and interval '36 hours' following) from ev order by id`,
			[]int64{2, 2, 1, 1, 1, 1, 1, 1}},
		// A month is a calendar month: Jan 31 + 1 mon is Feb 29.
		{`select count(*) over (order by d range between current row and interval '1 month' following) from ev order by id`,
			[]int64{5, 4, 3, 2, 2, 1, 1, 1}},
		// The untyped spelling reads as an interval, and DESC flips.
		{`select count(*) over (order by d desc range between '1 day' preceding and current row) from ev order by id`,
			[]int64{2, 2, 1, 1, 1, 1, 1, 1}},
	}
	for _, c := range cases {
		res := exec(t, d, c.q)
		for i, w := range c.want {
			if res.Rows[i][0] != w {
				t.Errorf("%s: row %d = %v, want %d (all %v)", c.q, i+1, res.Rows[i][0], w, res.Rows)
				break
			}
		}
	}
	// The key stays a date in the output, and an integer distance is
	// refused (Postgres has no in_range(date, integer)).
	res := exec(t, d, `select d, count(*) over (order by d range between '1 day' preceding and current row) from ev where id = 2`)
	if res.Types[0] != "date" || res.Rows[0][0] != int64(19724) {
		t.Errorf("date key output: %v %v", res.Types, res.Rows)
	}
	if _, err := d.Exec(`select count(*) over (order by d range between 1 preceding and current row) from ev`); err == nil ||
		!strings.Contains(err.Error(), "must be an interval") {
		t.Errorf("integer offset over date: %v", err)
	}
	if _, err := d.Exec(`select count(*) over (order by d range between interval '-1 day' preceding and current row) from ev`); err == nil ||
		!strings.Contains(err.Error(), "invalid preceding or following size") {
		t.Errorf("negative interval: %v", err)
	}
	info := describe(t, d, `select count(*) over (order by d range between $1 preceding and current row) from ev`)
	if len(info.Params) != 1 || info.Params[0] != "interval" {
		t.Errorf("date offset param: %v", info.Params)
	}
}

// BenchmarkWindowRangeFrame: RANGE offset frames over 50k rows, an
// integer and a float8 key. N-061 moved the edge search onto an
// in_range test value (rangeTest); this pins that it costs no more
// than the threshold search it replaced (allocations equal on the
// integer key, one fewer per row on the float key).
func BenchmarkWindowRangeFrame(b *testing.B) {
	e, err := bytdb.Open(filepath.Join(b.TempDir(), "b.db"))
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(func() { e.Close() })
	d := New(e)
	if _, err := d.Exec(`create table w (id int primary key, k int, f float8)`); err != nil {
		b.Fatal(err)
	}
	for start := 0; start < 50000; start += 1000 {
		var sb strings.Builder
		sb.WriteString("insert into w values ")
		for i := start; i < start+1000; i++ {
			if i > start {
				sb.WriteString(",")
			}
			fmt.Fprintf(&sb, "(%d, %d, %d.5)", i, i/3, i/3)
		}
		if _, err := d.Exec(sb.String()); err != nil {
			b.Fatal(err)
		}
	}
	for _, q := range []struct{ name, sql string }{
		{"int", `select count(*) over (order by k range between 10 preceding and 10 following) from w`},
		{"float", `select count(*) over (order by f range between 10 preceding and 10 following) from w`},
	} {
		b.Run(q.name, func(b *testing.B) {
			b.ReportAllocs()
			for i := 0; i < b.N; i++ {
				if _, err := d.Exec(q.sql); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}
