package sql

// N-133: to_char's templates follow Postgres's DCH_keywords table. The
// expected values are Postgres 17.11's (TimeZone UTC), for 2024-02-29
// 13:05:09.123456 and 50 BC (0001-03-01 12:00 minus 50 years). The
// difftest corpus (9r_expr_funcs.sql) compares more against a live
// Postgres; this keeps the answers pinned where none runs.

import (
	"testing"
	"time"

	"github.com/rohanthewiz/bytdb"
)

func TestN133ToCharTemplates(t *testing.T) {
	leap := time.Date(2024, 2, 29, 13, 5, 9, 123456000, time.UTC).UnixMicro()
	bc := time.Date(-49, 3, 1, 12, 0, 0, 0, time.UTC).UnixMicro()
	cases := []struct{ tpl, leap, bc string }{
		{"yyyy-mm-dd hh24:mi:ss", "2024-02-29 13:05:09", "0050-03-01 12:00:00"},
		{`FMDay, FMDDth "of" FMMonth YYYY`, "Thursday, 29th of February 2024", "Thursday, 1st of March 0050"},
		{"IYYY-IW-ID IDDD", "2024-09-4 060", "0050-09-4 060"},
		{"WW W J CC Y,YYY", "09 5 2460370 21 2,024", "09 1 1703222 -01 0,050"},
		{"RM rm FMRM", "II   ii   II", "III  iii  III"},
		{"SSSS FF1 FF3 FF6", "47109 1 123 123456", "43200 0 000 000000"},
		{"A.M. p.m. AD b.c.", "P.M. p.m. AD a.d.", "P.M. p.m. BC b.c."},
		{"TZ tz OF TZH:TZM", "UTC utc +00 +00:00", "UTC utc +00 +00:00"},
		{"TMMonth|Month|DDTH|ddth", "February|February |29TH|29th", "March|March    |01ST|01st"},
		{"Dd YYYYY FMx", "55 20244 x", "55 00500 x"},
		{"Q q MMSP", "1 1 02", "1 1 03"},
	}
	for _, c := range cases {
		if got := toChar(leap, c.tpl, false); got != c.leap {
			t.Errorf("to_char(2024-02-29, %q) = %q, want %q", c.tpl, got, c.leap)
		}
		if got := toChar(bc, c.tpl, false); got != c.bc {
			t.Errorf("to_char(50 BC, %q) = %q, want %q", c.tpl, got, c.bc)
		}
	}
	// Quoting: \ escapes inside quotes, \" outside them is a quote, and
	// an unclosed quote runs to the end.
	for tpl, want := range map[string]string{
		`"quo\"ted" YYYY`: `quo"ted 2024`,
		`\"YYYY`:          `"2024`,
		`"unclosed MM`:    "unclosed MM",
		`FM`:              "",
	} {
		if got := toChar(leap, tpl, false); got != want {
			t.Errorf("to_char(%q) = %q, want %q", tpl, got, want)
		}
	}
	// Intervals: Postgres's interval_to_char, odd fields and all.
	iv := bytdb.Interval{Months: -14, Days: 3, Micros: ((4*60+5)*60+6)*1_000_000 + 789_000}
	for tpl, want := range map[string]string{
		"J W WW IW IDDD IYYY": "1720605 1 -58 40 279 -0002",
		"CC Y,YYY YYY Y":      "00 0,-01 -001 -1",
		"RM rm SSSS FF3":      "XI   xi   14706 789",
		"FMDD DDth FMHH24 Q":  "3 03rd 4 0",
		"HH AM":               "04 AM",
	} {
		got, err := toCharInterval(iv, tpl)
		if err != nil || got != want {
			t.Errorf("to_char(interval, %q) = %q, %v; want %q", tpl, got, err, want)
		}
	}
	for _, tpl := range []string{"AD", "TZ", "OF", "D", "ID", "Month", "Dy"} {
		if _, err := toCharInterval(iv, tpl); err == nil {
			t.Errorf("to_char(interval, %q) accepted", tpl)
		}
	}
}
