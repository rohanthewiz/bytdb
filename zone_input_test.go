package bytdb

import (
	"testing"
	"time"
)

// TestN135TimestampTextZones: timestamp text ending in a zone reads as
// Postgres 17 reads it, through ParseTimestamp's layouts: abbreviations
// (fixed all year, and MSK dynamic), the T form, a fraction, a bare
// date, and New York's repeated and skipped hours. internal/tz's
// TestN135InputMatchesPostgres covers the zone rules at length.
func TestN135TimestampTextZones(t *testing.T) {
	cases := []struct{ in, want string }{
		{"2024-01-02 03:04 PST", "2024-01-02T11:04:00Z"},
		{"2024-07-02 03:04 CET", "2024-07-02T02:04:00Z"},
		{"2012-07-01 12:00 msk", "2012-07-01T08:00:00Z"},
		{"2024-01-02T03:04:05 PST", "2024-01-02T11:04:05Z"},
		{"2024-01-02 03:04:05.5 EST", "2024-01-02T08:04:05.5Z"},
		{"2024-01-02 EST", "2024-01-02T05:00:00Z"},
		{"2024-11-03 01:30 America/New_York", "2024-11-03T06:30:00Z"},
		{"2024-03-10 02:30 America/New_York", "2024-03-10T07:30:00Z"},
		{"2024-11-03 01:30:00 EDT", "2024-11-03T05:30:00Z"},
		// Text with its own offset and no zone word is untouched.
		{"2024-01-02 03:04:05+02", "2024-01-02T01:04:05Z"},
	}
	for _, c := range cases {
		got, err := ParseTimestamp(c.in)
		if err != nil {
			t.Errorf("%q: %v", c.in, err)
			continue
		}
		want, _ := time.Parse(time.RFC3339Nano, c.want)
		if got != want.UnixMicro() {
			t.Errorf("%q = %v, want %v", c.in, time.UnixMicro(got).UTC(), want)
		}
	}
	// A date drops the zone, as date_in does.
	if d, err := ParseDate("2024-01-02 PST"); err != nil || d != 19724 {
		t.Errorf("ParseDate: %d, %v", d, err)
	}
}
