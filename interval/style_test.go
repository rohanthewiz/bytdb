package interval

// N-069: the IntervalStyles. The first three rows are the example table
// in Postgres's manual (8.5.5, "Interval Output"); the rest pin
// EncodeInterval's edge rules.

import "testing"

func TestIntervalStyles(t *testing.T) {
	cases := []struct {
		in                   string
		sqlStd, verbose, iso string
	}{
		{"1 year 2 mons", "1-2", "@ 1 year 2 mons", "P1Y2M"},
		{"3 days 04:05:06", "3 4:05:06", "@ 3 days 4 hours 5 mins 6 secs", "P3DT4H5M6S"},
		{"-1 year -2 mons +3 days -04:05:06", "-1-2 +3 -4:05:06",
			"@ 1 year 2 mons -3 days 4 hours 5 mins 6 secs ago", "P-1Y-2M3DT-4H-5M-6S"},
		{"0", "0", "@ 0", "PT0S"},
		{"1.5 seconds", "0:00:01.5", "@ 1.5 secs", "PT1.5S"},
		{"-1.5 seconds", "-0:00:01.5", "@ 1.5 secs ago", "PT-1.5S"},
		{"1 second", "0:00:01", "@ 1 sec", "PT1S"},
		{"-3 days -04:05:06", "-3 4:05:06", "@ 3 days 4 hours 5 mins 6 secs ago", "P-3DT-4H-5M-6S"},
		// Mixed signs always print the year-month part, as Postgres's
		// regression output "+0-0 -1 +1:00:00" shows.
		{"-1 days +01:00:00", "+0-0 -1 +1:00:00", "@ 1 day -1 hours ago", "P-1DT1H"},
		{"1 year 3 days", "+1-0 +3 +0:00:00", "@ 1 year 3 days", "P1Y3D"},
		{"-2 years", "-2-0", "@ 2 years ago", "P-2Y"},
		{"25:00:00.000001", "25:00:00.000001", "@ 25 hours 0.000001 secs", "PT25H0.000001S"},
		{"1 mon", "0-1", "@ 1 mon", "P1M"},
	}
	for _, c := range cases {
		iv, err := Parse(c.in)
		if err != nil {
			t.Fatalf("Parse(%q): %v", c.in, err)
		}
		for _, s := range []struct {
			st   Style
			want string
		}{{StyleSQLStandard, c.sqlStd}, {StylePostgresVerbose, c.verbose}, {StyleISO8601, c.iso}, {StylePostgres, iv.String()}} {
			if got := iv.StyleText(s.st); got != s.want {
				t.Errorf("%q in %s: %q, want %q", c.in, s.st, got, s.want)
			}
		}
	}
	for _, s := range []string{"postgres", "POSTGRES_VERBOSE", " sql_standard ", "Iso_8601"} {
		st, ok := ParseStyle(s)
		if !ok || st.String() == "" {
			t.Errorf("ParseStyle(%q): %v %v", s, st, ok)
		}
	}
	if _, ok := ParseStyle("iso"); ok {
		t.Error(`ParseStyle("iso") accepted`)
	}
}
