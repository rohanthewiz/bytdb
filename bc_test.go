package bytdb

// bc_test.go: BC dates and timestamps print and parse as Postgres's
// (N-115): the year counted back from 1 BC with " BC" after everything
// else, never Go's astronomical year (-0049, 0000).

import (
	"strings"
	"testing"
)

func TestN115BCText(t *testing.T) {
	cases := []struct {
		in, ts, date string // input, FormatTimestamp, FormatDate of the parsed value
	}{
		{"0050-01-01 BC", "0050-01-01 00:00:00+00 BC", "0050-01-01 BC"},
		{"0050-01-01 12:30:00.25 BC", "0050-01-01 12:30:00.25+00 BC", "0050-01-01 BC"},
		{"0050-01-01 12:30:00+00 BC", "0050-01-01 12:30:00+00 BC", "0050-01-01 BC"},
		{"0050-01-01T12:30:00 bc", "0050-01-01 12:30:00+00 BC", "0050-01-01 BC"},
		{"0050-01-01BC", "0050-01-01 00:00:00+00 BC", "0050-01-01 BC"},
		{"00500101 BC", "0050-01-01 00:00:00+00 BC", "0050-01-01 BC"},
		{"0001-12-31 23:59:59 BC", "0001-12-31 23:59:59+00 BC", "0001-12-31 BC"},
		{"0001-02-29 BC", "0001-02-29 00:00:00+00 BC", "0001-02-29 BC"}, // 1 BC is a leap year
		{"0005-02-29 BC", "0005-02-29 00:00:00+00 BC", "0005-02-29 BC"},
		{"1000-06-15 BC", "1000-06-15 00:00:00+00 BC", "1000-06-15 BC"},
		{"4714-11-24 BC", "4714-11-24 00:00:00+00 BC", "4714-11-24 BC"}, // Julian day 0
		{"2024-01-02 AD", "2024-01-02 00:00:00+00", "2024-01-02"},
		{"0001-01-01 00:30:00+01", "0001-12-31 23:30:00+00 BC", "0001-01-01"}, // the date is the one written
		// A zone name before or after the era: local mean time, as
		// Postgres reads a BC wall time in New York.
		{"0050-01-01 12:00 BC America/New_York", "0050-01-01 16:56:02+00 BC", "0050-01-01 BC"},
		{"0050-01-01 12:00 America/New_York BC", "0050-01-01 16:56:02+00 BC", "0050-01-01 BC"},
	}
	for _, c := range cases {
		us, err := ParseTimestamp(c.in)
		if err != nil {
			t.Errorf("ParseTimestamp(%q): %v", c.in, err)
			continue
		}
		if got := FormatTimestamp(us); got != c.ts {
			t.Errorf("FormatTimestamp(ParseTimestamp(%q)) = %q, want %q", c.in, got, c.ts)
		}
		if back, err := ParseTimestamp(FormatTimestamp(us)); err != nil || back != us {
			t.Errorf("%q: round trip %d -> %q -> %d, %v", c.in, us, FormatTimestamp(us), back, err)
		}
		days, err := ParseDate(c.in)
		if err != nil {
			t.Errorf("ParseDate(%q): %v", c.in, err)
			continue
		}
		if got := FormatDate(days); got != c.date {
			t.Errorf("FormatDate(ParseDate(%q)) = %q, want %q", c.in, got, c.date)
		}
	}
	// Arithmetic results print the same way: the day before 0001-01-01.
	if got := FormatDate(-719163); got != "0001-12-31 BC" {
		t.Errorf("FormatDate(-719163) = %q", got)
	}
}

func TestN115BCRefusals(t *testing.T) {
	for _, c := range []struct{ in, want string }{
		{"0000-01-01", "date/time field value out of range"}, // there is no year 0
		{"0000-01-01 BC", "date/time field value out of range"},
		{"0002-02-29 BC", "date/time field value out of range"}, // 2 BC is not a leap year
		{"4714-11-23 BC", "out of range"},                       // before Julian day 0
		{"Asia/Baghdad", "invalid input syntax"},                // ends in "ad", is no era
	} {
		_, terr := ParseTimestamp(c.in)
		_, derr := ParseDate(c.in)
		if terr == nil || !strings.Contains(terr.Error(), c.want) {
			t.Errorf("ParseTimestamp(%q) = %v, want %q", c.in, terr, c.want)
		}
		if derr == nil || !strings.Contains(derr.Error(), c.want) {
			t.Errorf("ParseDate(%q) = %v, want %q", c.in, derr, c.want)
		}
	}
}
