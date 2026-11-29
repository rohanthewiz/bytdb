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
		`select to_char(interval '1 hour', 'HH AM')`,
		`select to_char(interval '1 day', 'D')`,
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
