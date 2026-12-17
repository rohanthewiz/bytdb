package bytdb

// n124_test.go: timestamp without time zone (TTimestampNTZ, N-124) at
// the engine: its text input keeps the written clock and drops any zone,
// its text output has no zone, it stores and keys like a timestamptz,
// and the assignment casts between it, timestamptz and date keep the
// microseconds (the session time zone being UTC).

import (
	"path/filepath"
	"testing"
	"time"
)

func TestN124ParseFormatNTZ(t *testing.T) {
	cases := []struct {
		in       string
		ntz, tz  string // FormatTimestampNTZ of ParseTimestampNTZ, FormatTimestamp of ParseTimestamp
		sameMics bool   // the two parses agree (no zone in the text, or UTC)
	}{
		{"2024-01-01 12:00:00", "2024-01-01 12:00:00", "2024-01-01 12:00:00+00", true},
		{"2024-01-01 12:00+05", "2024-01-01 12:00:00", "2024-01-01 07:00:00+00", false},
		{"2024-01-01T12:00:00.5-03:30", "2024-01-01 12:00:00.5", "2024-01-01 15:30:00.5+00", false},
		{"2024-01-01 12:00 America/New_York", "2024-01-01 12:00:00", "2024-01-01 17:00:00+00", false},
		{"2024-01-01 12:00 UTC", "2024-01-01 12:00:00", "2024-01-01 12:00:00+00", true},
		{"2024-01-01", "2024-01-01 00:00:00", "2024-01-01 00:00:00+00", true},
		{"0050-01-01 12:30:00.25 BC", "0050-01-01 12:30:00.25 BC", "0050-01-01 12:30:00.25+00 BC", true},
		{"0050-01-01 12:00 BC America/New_York", "0050-01-01 12:00:00 BC", "0050-01-01 16:56:02+00 BC", false},
		{"infinity", "infinity", "infinity", true},
		{"-infinity", "-infinity", "-infinity", true},
	}
	for _, c := range cases {
		n, err := ParseTimestampNTZ(c.in)
		if err != nil {
			t.Errorf("ParseTimestampNTZ(%q): %v", c.in, err)
			continue
		}
		z, err := ParseTimestamp(c.in)
		if err != nil {
			t.Errorf("ParseTimestamp(%q): %v", c.in, err)
			continue
		}
		if got := FormatTimestampNTZ(n); got != c.ntz {
			t.Errorf("%q as timestamp: %q, want %q", c.in, got, c.ntz)
		}
		if got := FormatTimestamp(z); got != c.tz {
			t.Errorf("%q as timestamptz: %q, want %q", c.in, got, c.tz)
		}
		if (n == z) != c.sameMics {
			t.Errorf("%q: timestamp %d, timestamptz %d; same = %v, want %v", c.in, n, z, n == z, c.sameMics)
		}
		// The kind-dispatching helpers pick the same functions.
		if k, _ := ParseTimestampKind(c.in, TTimestampNTZ); k != n || FormatTimestampKind(n, TTimestampNTZ) != c.ntz {
			t.Errorf("%q: the Kind helpers disagree for TTimestampNTZ", c.in)
		}
		if k, _ := ParseTimestampKind(c.in, TTimestamp); k != z || FormatTimestampKind(z, TTimestamp) != c.tz {
			t.Errorf("%q: the Kind helpers disagree for TTimestamp", c.in)
		}
	}
	// Bad text fails for both kinds alike.
	for _, bad := range []string{"not a time", "2024-13-01 00:00", "0000-01-01 00:00"} {
		if _, err := ParseTimestampNTZ(bad); err == nil {
			t.Errorf("ParseTimestampNTZ(%q) succeeded", bad)
		}
	}
}

func TestN124EngineColumn(t *testing.T) {
	e := openEngine(t, filepath.Join(t.TempDir(), "n124.db"))
	if _, err := e.CreateTable("k", []Column{
		{Name: "id", Type: TInt}, {Name: "ts", Type: TTimestampNTZ}, {Name: "tz", Type: TTimestamp}, {Name: "d", Type: TDate},
	}, "id"); err != nil {
		t.Fatal(err)
	}
	// A time.Time is an instant: the timestamp takes its UTC clock, as
	// the date takes its UTC day. Text keeps the clock it was written in.
	at := time.Date(2024, 1, 1, 2, 0, 0, 0, time.FixedZone("x", 5*3600)) // 2023-12-31 21:00 UTC
	if err := e.Insert("k", int64(1), at, at, at); err != nil {
		t.Fatal(err)
	}
	if err := e.Insert("k", int64(2), "2024-02-29 08:30+05", "2024-02-29 08:30+05", "2024-02-29"); err != nil {
		t.Fatal(err)
	}
	for id, want := range map[int64][2]string{
		1: {"2023-12-31 21:00:00", "2023-12-31"},
		2: {"2024-02-29 08:30:00", "2024-02-29"},
	} {
		row, ok, err := e.Get("k", id)
		if err != nil || !ok {
			t.Fatalf("Get %d: %v %v", id, ok, err)
		}
		if got := ValueOutText(row.Vals[1], TTimestampNTZ); got != want[0] {
			t.Errorf("row %d ts: %q, want %q", id, got, want[0])
		}
		if got := ValueOutText(row.Vals[3], TDate); got != want[1] {
			t.Errorf("row %d d: %q, want %q", id, got, want[1])
		}
		// Row.Time gives the clock back as a UTC time.Time, which a
		// second Insert reads to the same value.
		tm, ok := row.Time("ts")
		if !ok || tm.Location() != time.UTC || FormatTimestampNTZ(tm.UnixMicro()) != want[0] {
			t.Errorf("row %d Row.Time: %v %v", id, tm, ok)
		}
	}

	// The assignment casts ALTER COLUMN TYPE uses: the kinds convert both
	// ways keeping the microseconds, a date as its midnight.
	for _, c := range []struct {
		from, to ColType
		in, out  any
	}{
		{TTimestampNTZ, TTimestamp, int64(42), int64(42)},
		{TTimestamp, TTimestampNTZ, int64(42), int64(42)},
		{TDate, TTimestampNTZ, int64(1), int64(86_400_000_000)},
		{TTimestampNTZ, TDate, int64(86_400_000_001), int64(1)},
	} {
		cast := assignmentCast(c.from, c.to)
		if cast == nil {
			t.Errorf("no assignment cast %s -> %s", c.from, c.to)
			continue
		}
		if got, err := cast(c.in); err != nil || got != c.out {
			t.Errorf("%s -> %s of %v: %v, %v; want %v", c.from, c.to, c.in, got, err, c.out)
		}
	}
	if got, _ := castToText(int64(0), TTimestampNTZ); got != "1970-01-01 00:00:00" {
		t.Errorf("castToText: %q", got)
	}
	if sqlTypeName(TTimestampNTZ) != "timestamp without time zone" || sqlTypeName(TTimestamp) != "timestamp with time zone" {
		t.Errorf("sqlTypeName: %q, %q", sqlTypeName(TTimestampNTZ), sqlTypeName(TTimestamp))
	}
}
