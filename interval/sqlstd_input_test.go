package interval

// N-069 (2): interval input under IntervalStyle sql_standard. Each
// expectation below is what Postgres 16 stored for the input when the
// session style was sql_standard, printed afterwards in the postgres
// style (probed 2026-12-01 against postgres:16: insert under
// sql_standard, then SET intervalstyle = postgres and select). The
// postgres-style column is the same input read with the default style,
// from the same server.

import (
	"errors"
	"math/rand/v2"
	"testing"
)

func TestParseSQLStandardSign(t *testing.T) {
	cases := []struct {
		in, sqlStd, postgres string // "" = 22007 (invalid syntax)
	}{
		// The headline case: one leading sign covers every field.
		{"-1 2:03:04", "-1 days -02:03:04", "-1 days +02:03:04"},
		// Applied per field as decoded: the clock is -2h first, then
		// the -0.5 day fraction adds -12h on top (-14h, not -10h).
		{"-1.5 2:00:00", "-1 days -14:00:00", "-1 days -10:00:00"},
		{"-0.5 1:00", "-13:00:00", "-11:00:00"},
		// A second explicit sign switches the rule off.
		{"-1 +2:03:04", "-1 days +02:03:04", "-1 days +02:03:04"},
		{"-1 -2:03:04", "-1 days -02:03:04", "-1 days -02:03:04"},
		{"-1-2 +3 4:05:06", "-1 years -2 mons +3 days 04:05:06", "-1 years -2 mons +3 days 04:05:06"},
		{"-2 -0:01", "-2 days -00:01:00", "-2 days -00:01:00"},
		{"-1 day -2 hours", "-1 days -02:00:00", "-1 days -02:00:00"},
		// The years-months form's own '-' is not a second sign.
		{"-1-2 3 4:05:06", "-1 years -2 mons -3 days -04:05:06", "-1 years -2 mons +3 days 04:05:06"},
		{"-1-2 3", "-1 years -2 mons -00:00:03", "-1 years -2 mons +00:00:03"},
		{"-1-2", "-1 years -2 mons", "-1 years -2 mons"},
		// Unit words, fractions cascading into lower fields, "ago".
		{"-1 2 hours", "-1 days -02:00:00", "-1 days +02:00:00"},
		{"-1 year 2 mons", "-1 years -2 mons", "-10 mons"},
		{"-1 years 2.5 mons", "-1 years -2 mons -15 days", "-10 mons +15 days"},
		{"-1 day 2.5 hours", "-1 days -02:30:00", "-1 days +02:30:00"},
		{"-1 day 2 hours 3 mins", "-1 days -02:03:00", "-1 days +02:03:00"},
		{"-1 day 2 hours ago", "1 day 02:00:00", "1 day -02:00:00"},
		{"-1 day 2:03 ago", "1 day 02:03:00", "1 day -02:03:00"},
		{"-1 2:03:04 ago", "1 day 02:03:04", "1 day -02:03:04"},
		// '-0' still starts with '-'.
		{"-0 2:00", "-02:00:00", "02:00:00"},
		{"-1 0:00:00.5", "-1 days -00:00:00.5", "-1 days +00:00:00.5"},
		{"-1 2:03:04.5", "-1 days -02:03:04.5", "-1 days +02:03:04.5"},
		{"-178000000 2:00", "-178000000 days -02:00:00", "-178000000 days +02:00:00"},
		// No leading '-': nothing changes.
		{"1 -2:03", "1 day -02:03:00", "1 day -02:03:00"},
		// One field only: the same either way.
		{"-1.5", "-00:00:01.5", "-00:00:01.5"},
		{"-01:02:03", "-01:02:03", "-01:02:03"},
		// Errors are unchanged.
		{"-1 2", "", ""},
		{"-1:30 2", "", ""},
		{"-1 +2", "", ""},
		{"-P1D", "", ""},
		{"-1 @ 2 days", "", ""},
		{"-1 day 01:00 1.5 days", "", ""},
	}
	for _, c := range cases {
		for _, s := range []struct {
			st   Style
			want string
		}{{StyleSQLStandard, c.sqlStd}, {StylePostgres, c.postgres}, {StylePostgresVerbose, c.postgres}, {StyleISO8601, c.postgres}} {
			iv, err := ParseTypmodStyle(c.in, NoTypmod, s.st)
			if s.want == "" {
				if !errors.Is(err, ErrSyntax) {
					t.Errorf("%s: %q: got %v, %v; want invalid syntax", s.st, c.in, iv, err)
				}
				continue
			}
			if err != nil {
				t.Errorf("%s: %q: %v", s.st, c.in, err)
				continue
			}
			if got := iv.String(); got != s.want {
				t.Errorf("%s: %q = %q, want %q", s.st, c.in, got, s.want)
			}
		}
	}
}

// TestParseSQLStandardTypmod: the leading sign reaches a bare number
// whose unit comes from the type modifier ('-1 2' under interval day
// to hour is -1 day -2 hours).
func TestParseSQLStandardTypmod(t *testing.T) {
	tm, err := Typmod("day to hour", -1)
	if err != nil {
		t.Fatal(err)
	}
	iv, err := ParseTypmodStyle("-1 2", tm, StyleSQLStandard)
	if err != nil {
		t.Fatal(err)
	}
	if got, want := iv.String(), "-1 days -02:00:00"; got != want {
		t.Errorf("got %q, want %q", got, want)
	}
	if iv, err = ParseTypmodStyle("-1 2", tm, StylePostgres); err != nil {
		t.Fatal(err)
	}
	if got, want := iv.String(), "-1 days +02:00:00"; got != want {
		t.Errorf("postgres style: got %q, want %q", got, want)
	}
}

// TestSQLStandardRoundTrip: what the sql_standard style prints, it
// reads back to the same interval. Before N-069 (2) a uniformly
// negative day-time value ('-1 2:03:04') came back with a positive
// clock.
func TestSQLStandardRoundTrip(t *testing.T) {
	r := rand.New(rand.NewPCG(69, 2))
	pick := func(lim int64) int64 {
		switch r.IntN(4) {
		case 0:
			return 0
		case 1:
			return -r.Int64N(lim)
		}
		return r.Int64N(lim)
	}
	for i := 0; i < 20000; i++ {
		iv := Interval{
			Months: int32(pick(1 << 20)),
			Days:   int32(pick(1 << 20)),
			Micros: pick(1 << 50),
		}
		// Half the time make every field share one sign: that's the
		// shape the style prints with a single leading '-'.
		if r.IntN(2) == 0 {
			iv.Months, iv.Days, iv.Micros = -abs32(iv.Months), -abs32(iv.Days), -abs64(iv.Micros)
		}
		text := iv.StyleText(StyleSQLStandard)
		back, err := ParseTypmodStyle(text, NoTypmod, StyleSQLStandard)
		if err != nil {
			t.Fatalf("%v printed as %q: %v", iv, text, err)
		}
		if back != iv {
			t.Fatalf("%v printed as %q read back as %v", iv, text, back)
		}
	}
}

func abs32(v int32) int32 {
	if v < 0 {
		return -v
	}
	return v
}

func abs64(v int64) int64 {
	if v < 0 {
		return -v
	}
	return v
}
