package tz

import (
	"strings"
	"testing"
	"time"
)

// probeInstants are the instants pgOffsets was read at.
var probeInstants = [4]time.Time{
	time.Date(2024, 7, 1, 12, 0, 0, 0, time.UTC),
	time.Date(2024, 1, 15, 12, 0, 0, 0, time.UTC),
	time.Date(2012, 7, 1, 12, 0, 0, 0, time.UTC),
	time.Date(1990, 7, 1, 12, 0, 0, 0, time.UTC),
}

// pgOffsets is Postgres 17.11's answer (seconds east of UTC) for
// timestamptz AT TIME ZONE name at each of probeInstants: abbreviations
// fixed and dynamic, tzdata names, POSIX strings with and without DST
// rules, and bare offsets. Names whose answer depends on the system's
// tzdata (backward links such as 'Japan', case-folded file names) are
// left out.
var pgOffsets = []struct {
	name string
	off  [4]int
}{
	{"+05", [4]int{-18000, -18000, -18000, -18000}},
	{"-08:00", [4]int{28800, 28800, 28800, 28800}},
	{"+5", [4]int{-18000, -18000, -18000, -18000}},
	{"05", [4]int{-18000, -18000, -18000, -18000}},
	{"5", [4]int{-18000, -18000, -18000, -18000}},
	{"+05:30", [4]int{-19800, -19800, -19800, -19800}},
	{"UTC+3", [4]int{-10800, -10800, -10800, -10800}},
	{"utc+3", [4]int{-10800, -10800, -10800, -10800}},
	{"<+0330>-03:30", [4]int{12600, 12600, 12600, 12600}},
	{"EST5EDT,M3.2.0,M11.1.0", [4]int{-14400, -18000, -14400, -14400}},
	{"XYZ+3", [4]int{-10800, -10800, -10800, -10800}},
	{"FOO3BAR", [4]int{-7200, -10800, -7200, -7200}},
	{"FOO3BAR2", [4]int{-7200, -10800, -7200, -7200}},
	{"UTC+3:30:15", [4]int{-12615, -12615, -12615, -12615}},
	{"utc", [4]int{0, 0, 0, 0}},
	{"pst", [4]int{-28800, -28800, -28800, -28800}},
	{"MSK", [4]int{10800, 10800, 14400, 10800}},
	{"msk", [4]int{10800, 10800, 14400, 10800}},
	{"IRKT", [4]int{28800, 28800, 32400, 32400}},
	{"CET", [4]int{3600, 3600, 3600, 3600}},
	{"cest", [4]int{7200, 7200, 7200, 7200}},
	{"EST", [4]int{-18000, -18000, -18000, -18000}},
	{"EDT", [4]int{-14400, -14400, -14400, -14400}},
	{"EST5EDT", [4]int{-14400, -18000, -14400, -14400}},
	{"GMT+2", [4]int{-7200, -7200, -7200, -7200}},
	{"Etc/GMT+2", [4]int{-7200, -7200, -7200, -7200}},
	{"UT", [4]int{0, 0, 0, 0}},
	{"Z", [4]int{0, 0, 0, 0}},
	{"zulu", [4]int{0, 0, 0, 0}},
	{"ZULU", [4]int{0, 0, 0, 0}},
	{"GMT", [4]int{0, 0, 0, 0}},
	{"UCT", [4]int{0, 0, 0, 0}},
	{"AKST9AKDT", [4]int{-28800, -32400, -28800, -28800}},
	{"<-03>3", [4]int{-10800, -10800, -10800, -10800}},
	{"NZST-12NZDT,M9.5.0,M4.1.0/3", [4]int{43200, 46800, 43200, 43200}},
	{"IST-5:30", [4]int{19800, 19800, 19800, 19800}},
	{"AAA+0", [4]int{0, 0, 0, 0}},
	{"A+3", [4]int{-10800, -10800, -10800, -10800}},
	{"ABCD-14", [4]int{50400, 50400, 50400, 50400}},
	{"XYZ+24", [4]int{-86400, -86400, -86400, -86400}},
	{"XYZ+25", [4]int{-90000, -90000, -90000, -90000}},
	{"XYZ+167", [4]int{-601200, -601200, -601200, -601200}},
	{"XYZ+3junk", [4]int{-7200, -10800, -7200, -7200}},
	{"XYZ3XYD,J60,J300", [4]int{-7200, -10800, -7200, -7200}},
	{"XYZ3XYD,60,300", [4]int{-7200, -10800, -7200, -7200}},
	{"XYZ3XYD-1,M3.2.0/-1,M11.1.0/26", [4]int{3600, -10800, 3600, 3600}},
	{"-00", [4]int{0, 0, 0, 0}},
	{"EST5", [4]int{-18000, -18000, -18000, -18000}},
	{"MST7MDT", [4]int{-21600, -25200, -21600, -21600}},
	{"PST8PDT", [4]int{-25200, -28800, -25200, -25200}},
	{"Asia/Kolkata", [4]int{19800, 19800, 19800, 19800}},
	{"+05:30:15", [4]int{-19815, -19815, -19815, -19815}},
	{"-14", [4]int{50400, 50400, 50400, 50400}},
	{"+15", [4]int{-54000, -54000, -54000, -54000}},
	{"+16", [4]int{-57600, -57600, -57600, -57600}},
	{"+00", [4]int{0, 0, 0, 0}},
	{"0", [4]int{0, 0, 0, 0}},
	{"+1:2", [4]int{-3720, -3720, -3720, -3720}},
	{"12:30", [4]int{-45000, -45000, -45000, -45000}},
	{"+12:3", [4]int{-43380, -43380, -43380, -43380}},
	{"EST5EDT4", [4]int{-14400, -18000, -14400, -14400}},
	{"EST5EDT4,M3.2.0/2:30,M11.1.0", [4]int{-14400, -18000, -14400, -14400}},
	{"<AB>5", [4]int{-18000, -18000, -18000, -18000}},
	{"<A1B>-5", [4]int{18000, 18000, 18000, 18000}},
	{"X+3", [4]int{-10800, -10800, -10800, -10800}},
	{"<+05>-5<+06>,M3.5.0,M10.5.0", [4]int{21600, 18000, 21600, 21600}},
	{"EAT", [4]int{10800, 10800, 10800, 10800}},
	{"NZDT", [4]int{46800, 46800, 46800, 46800}},
	{"JST", [4]int{32400, 32400, 32400, 32400}},
	{"ACDT", [4]int{37800, 37800, 37800, 37800}},
	{"LHDT", [4]int{37800, 39600, 37800, 37800}},
	{"MSD", [4]int{14400, 14400, 14400, 14400}},
	{"ART", [4]int{-10800, -10800, -10800, -10800}},
}

func TestN135OffsetsMatchPostgres(t *testing.T) {
	for _, c := range pgOffsets {
		z, err := Lookup(c.name)
		if err != nil {
			t.Errorf("%q: %v", c.name, err)
			continue
		}
		for i, at := range probeInstants {
			if got := z.OffsetAt(at.Unix()); got != c.off[i] {
				t.Errorf("%q at %v: %+d, Postgres %+d", c.name, at, got, c.off[i])
			}
		}
	}
}

func TestN135RefusedAsPostgresRefuses(t *testing.T) {
	refused := []string{"+0530", "XYZ+168", "XYZ", "LMT", "Etc/Unknown", " UTC", "UTC ", "ZZZ",
		"", "Local", ":XYZ+3", "UTC;", "EST5EDT;M3.2.0,M11.1.0", "XYZ3XYD,M3.2.0", "XYZ3XYD,M3.2.0,M11.1.0x",
		"XYZ3XYD,M13.2.0,M11.1.0", "XYZ3XYD,J0,J300", "XYZ3XYD,366,300", "UTC+3:60", "UTC+3:59:61", "<5",
		"XYZ+3<>", "XYZ+3<D", "XYZ-", "XYZ+", "+", strings.Repeat("A", 254) + "+3"}
	for _, name := range refused {
		_, err := Lookup(name)
		if err == nil || err.Error() != `time zone "`+name+`" not recognized` {
			t.Errorf("%q: %v, want not recognized", name, err)
		}
	}
	// And the edge forms it takes.
	for _, name := range []string{":UTC", "XYZ3XYD,M3.2.0/24:00:60,M11.1.0", "UTC+3:59:60", "<>5",
		"XYZ+3<D>", "-1:2:3", "XYZ+3D-25", strings.Repeat("A", 253) + "+3"} {
		if _, err := Lookup(name); err != nil {
			t.Errorf("%q: %v", name, err)
		}
	}
}

// pgInput is Postgres 17.11's reading of timestamp text ending in a zone
// (session zone UTC): abbreviations, and wall times in DST gaps and
// overlaps in both hemispheres, across a Moscow change of standard time,
// before a zone's first transition and past its stored ones.
var pgInput = []struct{ text, want string }{
	{"2024-01-02 03:04 PST", "2024-01-02 11:04:00+00"},
	{"2024-07-02 03:04 CET", "2024-07-02 02:04:00+00"},
	{"2024-07-02 03:04 cest", "2024-07-02 01:04:00+00"},
	{"2012-07-01 12:00 MSK", "2012-07-01 08:00:00+00"},
	{"1990-07-01 12:00 MSK", "1990-07-01 09:00:00+00"},
	{"2024-07-01 12:00 IRKT", "2024-07-01 04:00:00+00"},
	{"2024-01-02 03:04 pst", "2024-01-02 11:04:00+00"},
	{"2024-01-02 03:04 America/New_York", "2024-01-02 08:04:00+00"},
	{"2024-11-03 01:30 America/New_York", "2024-11-03 06:30:00+00"},
	{"2024-03-10 02:30 America/New_York", "2024-03-10 07:30:00+00"},
	{"2024-03-10 01:59:59 America/New_York", "2024-03-10 06:59:59+00"},
	{"2024-03-10 03:00 America/New_York", "2024-03-10 07:00:00+00"},
	{"2024-11-03 00:59 America/New_York", "2024-11-03 04:59:00+00"},
	{"2024-11-03 02:00 America/New_York", "2024-11-03 07:00:00+00"},
	{"2024-03-31 02:30 Europe/Berlin", "2024-03-31 01:30:00+00"},
	{"2024-10-27 02:30 Europe/Berlin", "2024-10-27 01:30:00+00"},
	{"2024-04-07 02:30 Australia/Sydney", "2024-04-06 16:30:00+00"},
	{"2024-10-06 02:30 Australia/Sydney", "2024-10-05 16:30:00+00"},
	{"2024-04-07 01:45 Australia/Lord_Howe", "2024-04-06 15:15:00+00"},
	{"2024-10-06 02:15 Australia/Lord_Howe", "2024-10-05 15:45:00+00"},
	{"2014-10-26 01:30 Europe/Moscow", "2014-10-25 22:30:00+00"},
	{"2011-03-27 02:30 Europe/Moscow", "2011-03-26 23:30:00+00"},
	{"2024-09-01 00:30 America/Santiago", "2024-09-01 04:30:00+00"},
	{"2024-04-06 23:30 America/Santiago", "2024-04-07 03:30:00+00"},
	{"2024-03-31 01:30 Europe/London", "2024-03-31 01:30:00+00"},
	{"2024-10-27 01:30 Europe/London", "2024-10-27 01:30:00+00"},
	{"2024-01-02T03:04:05 PST", "2024-01-02 11:04:05+00"},
	{"2024-01-02 03:04:05.5 EST", "2024-01-02 08:04:05.5+00"},
	{"2024-01-02 EST", "2024-01-02 05:00:00+00"},
	{"2024-01-02 03:04 Z", "2024-01-02 03:04:00+00"},
	{"2024-01-02 03:04 zulu", "2024-01-02 03:04:00+00"},
	{"2024-01-02 03:04 UTC", "2024-01-02 03:04:00+00"},
	{"2024-11-03 01:30:00 EDT", "2024-11-03 05:30:00+00"},
	{"2024-11-03 01:30:00 EST", "2024-11-03 06:30:00+00"},
	{"2024-07-02 03:04 MSD", "2024-07-01 23:04:00+00"},
	{"2024-07-02 03:04 JST", "2024-07-01 18:04:00+00"},
	{"2024-07-02 03:04 NZDT", "2024-07-01 14:04:00+00"},
	{"2024-07-02 03:04 ACDT", "2024-07-01 16:34:00+00"},
	{"2024-07-02 03:04 LHDT", "2024-07-01 16:34:00+00"},
	{"2024-01-15 03:04 LHDT", "2024-01-14 16:04:00+00"},
	{"1883-11-18 12:00 America/New_York", "1883-11-18 17:00:00+00"},
	{"2050-07-01 12:00 America/New_York", "2050-07-01 16:00:00+00"},
	{"2050-03-13 02:30 America/New_York", "2050-03-13 07:30:00+00"},
	{"2100-11-07 01:30 America/New_York", "2100-11-07 06:30:00+00"},
}

func TestN135InputMatchesPostgres(t *testing.T) {
	for _, c := range pgInput {
		i := strings.LastIndexByte(c.text, ' ')
		z := ForInput(c.text[i+1:])
		if z == nil {
			t.Errorf("%q: no zone", c.text)
			continue
		}
		layout := "2006-01-02 15:04:05.999999"
		clock := strings.Replace(c.text[:i], "T", " ", 1)
		if len(clock) == len("2006-01-02") {
			clock += " 00:00"
		}
		if strings.Count(clock, ":") == 1 {
			layout = "2006-01-02 15:04"
		}
		wall, err := time.Parse(layout, clock)
		if err != nil {
			t.Fatal(err)
		}
		got := time.Unix(z.Instant(wall.Unix()), int64(wall.Nanosecond())).UTC()
		want, err := time.Parse("2006-01-02 15:04:05.999999-07", c.want)
		if err != nil {
			t.Fatal(err)
		}
		if !got.Equal(want) {
			t.Errorf("%q = %v, Postgres %v", c.text, got, want.UTC())
		}
	}
}

// ForInput takes abbreviations and tzdata names, and leaves bare offsets
// and POSIX strings to the timestamp layouts ('+05' is east there).
func TestForInputWords(t *testing.T) {
	for _, w := range []string{"PST", "pst", "Z", "zulu", "MSK", "America/New_York"} {
		if ForInput(w) == nil {
			t.Errorf("%q: not a zone", w)
		}
	}
	for _, w := range []string{"+05", "05", "UTC+3", "EST5EDT", "PM", "AM", "BC", "Nowhere/Land", "A/B+3", ""} {
		if ForInput(w) != nil {
			t.Errorf("%q: read as a zone", w)
		}
	}
}

func TestLookupCachesOnlySuccesses(t *testing.T) {
	for _, name := range []string{"Nowhere/Land", "XYZ", "+0530"} {
		if _, err := Lookup(name); err == nil {
			t.Fatalf("%q resolved", name)
		}
		if _, ok := cache.load(name); ok {
			t.Fatalf("%q: a failed zone was cached", name)
		}
	}
	a, _ := Lookup("America/New_York")
	b, _ := Lookup("America/New_York")
	if a != b {
		t.Fatal("a second lookup built the zone again")
	}
}

// A cache hit, an abbreviation, and the offset at an instant allocate
// nothing: they run per row and per value.
func TestZoneHitsDoNotAllocate(t *testing.T) {
	Lookup("America/New_York")
	sec := probeInstants[0].Unix()
	z := ForInput("MSK")
	checks := map[string]func(){
		"lookup":  func() { Lookup("America/New_York") },
		"abbrev":  func() { ForInput("PST") },
		"offset":  func() { z.OffsetAt(sec) },
		"instant": func() { z.Instant(sec) },
	}
	for name, f := range checks {
		if n := testing.AllocsPerRun(100, f); n != 0 {
			t.Errorf("%s: %v allocations", name, n)
		}
	}
}

// Past a zone's stored transitions Go's bounds come from its rule
// string, and in a leap year the bound after the year's last change is
// December 31 (nextBound). The walks still advance: a rule-only zone
// resolves wall times around that day and lists a dynamic abbreviation's
// uses without looping.
func TestRuleZoneWalksAdvance(t *testing.T) {
	z, err := Lookup("FOO3BAR")
	if err != nil {
		t.Fatal(err)
	}
	for _, d := range []time.Time{
		time.Date(2024, 12, 31, 0, 0, 0, 0, time.UTC),
		time.Date(2024, 12, 31, 23, 30, 0, 0, time.UTC),
		time.Date(2025, 1, 1, 0, 30, 0, 0, time.UTC),
	} {
		if got, want := z.Instant(d.Unix()), d.Unix()+3*3600; got != want {
			t.Errorf("%v: %d, want %d", d, got, want)
		}
	}
	// parsePOSIX names the rule's periods S and D.
	if uses := abbrUses(z.loc, "D"); len(uses) < 2*(2099-1970) {
		t.Errorf("%d uses of D", len(uses))
	}
}
