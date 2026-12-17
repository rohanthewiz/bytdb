package sql

// N-069: SET intervalstyle takes Postgres's four styles and shapes the
// session's interval text; to_char formats intervals.

import (
	"strings"
	"testing"
)

func TestIntervalStyleSession(t *testing.T) {
	d := openDB(t)
	s := d.NewSession()
	defer s.Close()
	run := func(q string) *Result {
		t.Helper()
		res, err := s.Exec(q)
		if err != nil {
			t.Fatalf("%s: %v", q, err)
		}
		return res
	}
	const q = `select (interval '1 year 2 mons 3 days 04:05:06')::text, interval '-1 day' || ''`
	cases := []struct{ style, a, b string }{
		{"postgres", "1 year 2 mons 3 days 04:05:06", "-1 days"},
		{"sql_standard", "+1-2 +3 +4:05:06", "-1 0:00:00"},
		{"iso_8601", "P1Y2M3DT4H5M6S", "P-1D"},
		{"postgres_verbose", "@ 1 year 2 mons 3 days 4 hours 5 mins 6 secs", "@ 1 day ago"},
	}
	for _, c := range cases {
		run(`set intervalstyle = ` + strings.ToUpper(c.style))
		if got := run(`show intervalstyle`).Rows[0][0]; got != c.style {
			t.Errorf("show after %s: %v", c.style, got)
		}
		row := run(q).Rows[0]
		if row[0] != c.a || row[1] != c.b {
			t.Errorf("%s: %v, want [%s %s]", c.style, row, c.a, c.b)
		}
		if st := s.IntervalStyle(); st.String() != c.style {
			t.Errorf("IntervalStyle() = %v, want %s", st, c.style)
		}
	}
	// The value itself is unchanged; only its text follows the style.
	run(`set intervalstyle = iso_8601`)
	res := run(`select interval '36 hours' = interval '1 day 12 hours', interval '36 hours' > interval '1 day'`)
	if res.Rows[0][0] != true || res.Rows[0][1] != true {
		t.Errorf("comparisons under iso_8601: %v", res.Rows)
	}
	run(`reset intervalstyle`)
	if got := run(q).Rows[0][0]; got != "1 year 2 mons 3 days 04:05:06" {
		t.Errorf("after reset: %v", got)
	}
	if _, err := s.Exec(`set intervalstyle = iso`); err == nil ||
		!strings.Contains(err.Error(), `invalid value for parameter "intervalstyle": "iso"`) {
		t.Errorf("bad style: %v", err)
	}
	// A bare DB has no SET state: postgres style.
	if got := exec(t, d, q).Rows[0][0]; got != "1 year 2 mons 3 days 04:05:06" {
		t.Errorf("bare DB: %v", got)
	}
}

func TestToCharInterval(t *testing.T) {
	d := openDB(t)
	cases := []struct{ q, want string }{
		// Postgres's documented example.
		{`select to_char(interval '15h 2m 12s', 'HH24:MI:SS')`, "15:02:12"},
		{`select to_char(interval '100 hours 5 minutes', 'HH24:MI')`, "100:05"},
		{`select to_char(interval '15 hours', 'HH12 HH')`, "03 03"},
		{`select to_char(interval '12 hours', 'HH12')`, "12"},
		{`select to_char(interval '0 hours', 'HH')`, "12"},
		{`select to_char(interval '1 year 2 mons 3 days', 'YYYY-MM-DD DDD')`, "0001-02-03 423"},
		{`select to_char(interval '1.234567 seconds', 'SS.MS.US')`, "01.234.234567"},
		{`select to_char(interval '-5 hours -3 minutes', 'HH24:MI')`, "-05:-03"},
		{`select to_char(interval '-12 hours', 'HH')`, "012"},
		{`select to_char(interval '14 mons', 'YY Q')`, "01 1"},
		{`select to_char(interval '1 year', 'Q')`, ""},
		{`select to_char(interval '3 days', '"days:" DD')`, "days: 03"},
		// AM/PM read the hours as a clock, which Postgres allows for an
		// interval (N-133; bytdb refused it before).
		{`select to_char(interval '1 hour', 'HH AM')`, "01 AM"},
		{`select to_char(interval '13 hours', 'HH a.m.')`, "01 p.m."},
		// FM drops the padding (N-133).
		{`select to_char(interval '3 days 4 hours', 'FMDD FMHH24')`, "3 4"},
	}
	for _, c := range cases {
		res := exec(t, d, c.q)
		if res.Rows[0][0] != c.want {
			t.Errorf("%s: %q, want %q", c.q, res.Rows[0][0], c.want)
		}
	}
	for _, q := range []string{
		`select to_char(interval '1 day', 'Day')`,
		`select to_char(interval '1 mon', 'Month')`,
		`select to_char(interval '1 day', 'D')`,
		`select to_char(interval '1 day', 'BC')`,
		`select to_char(interval '1 day', 'TZ')`,
	} {
		if _, err := d.Exec(q); err == nil || !strings.Contains(err.Error(), "invalid format specification for an interval value") {
			t.Errorf("%s: %v", q, err)
		}
	}
	// Timestamps keep their own formatting.
	if got := exec(t, d, `select to_char(timestamp '2024-02-29 13:05:00', 'YYYY-MM-DD HH12 AM')`).Rows[0][0]; got != "2024-02-29 01 PM" {
		t.Errorf("timestamp: %q", got)
	}
}

// TestIntervalStyleSQLStandardInput: under sql_standard, a leading '-'
// with no other sign makes every field negative (N-069 (2)), wherever
// the session's interval text is read: literals, casts, typed literals,
// values bound for a column (with and without a type modifier),
// comparisons, UPDATE SET, ON CONFLICT DO UPDATE and bound arguments.
// What the style prints reads back to the same value. Expected values
// are Postgres 16's (see interval/sqlstd_input_test.go).
func TestIntervalStyleSQLStandardInput(t *testing.T) {
	d := openDB(t)
	s := d.NewSession()
	defer s.Close()
	run := func(q string, args ...any) *Result {
		t.Helper()
		res, err := s.Exec(q, args...)
		if err != nil {
			t.Fatalf("%s: %v", q, err)
		}
		return res
	}
	// Each value printed in the postgres style, so the check doesn't
	// depend on the output side.
	pg := func(q string, args ...any) []any {
		t.Helper()
		run(`set intervalstyle = sql_standard`)
		res := run(q, args...)
		run(`set intervalstyle = postgres`)
		var out []any
		for _, r := range res.Rows {
			for _, v := range r {
				out = append(out, valText(v))
			}
		}
		return out
	}
	want := func(got []any, w ...string) {
		t.Helper()
		if len(got) != len(w) {
			t.Fatalf("got %v, want %v", got, w)
		}
		for i := range w {
			if got[i] != w[i] {
				t.Errorf("value %d: got %q, want %q", i, got[i], w[i])
			}
		}
	}

	want(pg(`select '-1 2:03:04'::interval, interval '-1 2:03:04', cast('-1.5 2:00:00' as interval),
		'-1 +2:03:04'::interval, '-1-2 3 4:05:06'::interval, '-1 2:03'::interval day to minute`),
		"-1 days -02:03:04", "-1 days -02:03:04", "-1 days -14:00:00",
		"-1 days +02:03:04", "-1 years -2 mons -3 days -04:05:06", "-1 days -02:03:00")

	run(`create table iv (id int primary key, v interval, m interval day to minute)`)
	run(`set intervalstyle = sql_standard`)
	run(`insert into iv values (1, '-1 2:03:04', '-1 2:03'), (2, '1 2:03:04', '1 2:03')`)
	run(`set intervalstyle = postgres`)
	want(pg(`select v, m from iv order by id`),
		"-1 days -02:03:04", "-1 days -02:03:00", "1 day 02:03:04", "1 day 02:03:00")
	// A comparison literal reads the same way.
	want(pg(`select id from iv where v = '-1 2:03:04'`), "1")
	want(pg(`select id from iv where v in ('-1 2:03:04', '-5 0:00:00')`), "1")
	// UPDATE SET and ON CONFLICT DO UPDATE.
	pg(`update iv set v = '-2 1:00:00' where id = 2`)
	pg(`insert into iv values (1, '0 0:00:00', null) on conflict (id) do update set m = '-3 4:05'`)
	want(pg(`select v, m from iv order by id`),
		"-1 days -02:03:04", "-3 days -04:05:00", "-2 days -01:00:00", "1 day 02:03:00")
	// A bound text argument bound for an interval column.
	pg(`insert into iv values ($1, $2, null)`, int64(3), "-4 5:06:07")
	want(pg(`select v from iv where id = 3`), "-4 days -05:06:07")

	// Round trip: the style's own text reads back to the value, for
	// uniform and mixed signs alike.
	run(`set intervalstyle = sql_standard`)
	for _, id := range []int{1, 2, 3} {
		txt := run(`select v::text from iv where id = $1`, int64(id)).Rows[0][0].(string)
		res := run(`select v = $1::interval, v = '`+txt+`'::interval from iv where id = $2`, txt, int64(id))
		if res.Rows[0][0] != true || res.Rows[0][1] != true {
			t.Errorf("id %d: %q doesn't read back: %v", id, txt, res.Rows[0])
		}
	}
	// string_agg takes the text the style prints.
	if got := run(`select string_agg(v::text, '|' order by id) from iv`).Rows[0][0]; got != "-1 2:03:04|-2 1:00:00|-4 5:06:07" {
		t.Errorf("string_agg: %v", got)
	}
	run(`set intervalstyle = postgres`)

	// The other styles, and a bare DB, read the postgres way.
	for _, st := range []string{"postgres", "postgres_verbose", "iso_8601"} {
		run(`set intervalstyle = ` + st)
		if got := run(`select '-1 2:03:04'::interval = interval '-1 day' + interval '02:03:04'`).Rows[0][0]; got != true {
			t.Errorf("%s: leading sign applied to every field", st)
		}
	}
	if got := exec(t, d, `select '-1 2:03:04'::interval`).Rows[0][0]; valText(got) != "-1 days +02:03:04" {
		t.Errorf("bare DB: %v", got)
	}
}
