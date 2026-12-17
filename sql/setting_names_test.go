package sql

import (
	"fmt"
	"testing"
)

// TestN143SettingNames: pg_settings, SHOW ALL and SHOW's column label
// spell DateStyle, IntervalStyle and TimeZone as Postgres does; every
// other name stays lower case, and lookups fold case.
func TestN143SettingNames(t *testing.T) {
	d := openDB(t)
	r := exec(t, d, `select name from pg_settings where name in ('DateStyle', 'TimeZone', 'datestyle', 'search_path') order by lower(name)`)
	if got := fmt.Sprint(r.Rows); got != "[[DateStyle] [search_path] [TimeZone]]" {
		t.Errorf("pg_settings names: %s", got)
	}
	if r := exec(t, d, `show datestyle`); r.Cols[0] != "DateStyle" {
		t.Errorf("SHOW column: %q", r.Cols[0])
	}
	if r := exec(t, d, `show search_path`); r.Cols[0] != "search_path" {
		t.Errorf("SHOW column: %q", r.Cols[0])
	}
	found := false
	for _, row := range exec(t, d, `show all`).Rows {
		found = found || row[0] == "TimeZone"
		if row[0] == "timezone" {
			t.Error("SHOW ALL lists timezone in lower case")
		}
	}
	if !found {
		t.Error("SHOW ALL lacks TimeZone")
	}
	if v := exec(t, d, `select current_setting('DATESTYLE')`).Rows[0][0]; v != "ISO, MDY" {
		t.Errorf("current_setting: %v", v)
	}
}
