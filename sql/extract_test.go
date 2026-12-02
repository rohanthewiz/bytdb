package sql

// N-065: EXTRACT is numeric, as in Postgres 14+, through the SQL layer,
// for what the difftest corpus (corpus/88_extract.sql, checked against
// Postgres 16) does not reach: the Go types an embedded caller reads
// (decimal.Decimal from EXTRACT, float64 from date_part), the result
// types a Describe reports, the column name, EXPLAIN's rendering, and
// the typing pass's switch to extract's date variant.

import (
	"strings"
	"testing"

	"github.com/rohanthewiz/bytdb"
	"github.com/rohanthewiz/bytdb/decimal"
)

func TestExtractNumericGoTypes(t *testing.T) {
	d := openDB(t)
	exec(t, d, `create table e (id int primary key, ts timestamp, d date, iv interval)`)
	exec(t, d, `insert into e values (1, '2024-02-29 13:45:30.5', '2024-02-29', '1 day 02:00:00.25')`)
	res := exec(t, d, `select extract(second from ts), extract(epoch from d), extract(second from iv),
		date_part('second', ts), date_part('epoch', d), date_part('second', iv) from e`)
	wantTypes := []bytdb.ColType{bytdb.TNumeric, bytdb.TNumeric, bytdb.TNumeric, bytdb.TFloat, bytdb.TFloat, bytdb.TFloat}
	for i, typ := range res.Types {
		if typ != wantTypes[i] {
			t.Errorf("column %d (%s) typed %q, want %q", i, res.Cols[i], typ, wantTypes[i])
		}
	}
	row := res.Rows[0]
	// EXTRACT's cells are decimals carrying Postgres's display scale:
	// six decimals for second, none for a date's epoch.
	for i, want := range []string{"30.500000", "1709164800", "0.250000"} {
		dec, ok := row[i].(decimal.Decimal)
		if !ok {
			t.Errorf("extract cell %d is %T (%v), want decimal.Decimal", i, row[i], row[i])
			continue
		}
		if dec.String() != want {
			t.Errorf("extract cell %d = %s, want %s", i, dec.String(), want)
		}
	}
	// date_part's are float64, unchanged by N-065.
	for i, want := range []float64{30.5, 1709164800, 0.25} {
		f, ok := row[3+i].(float64)
		if !ok || f != want {
			t.Errorf("date_part cell %d = %T %v, want float64 %v", i, row[3+i], row[3+i], want)
		}
	}
}

func TestExtractColumnNameAndExplain(t *testing.T) {
	d := openDB(t)
	exec(t, d, `create table e (id int primary key, ts timestamp, d date)`)
	exec(t, d, `insert into e values (1, '2024-02-29 13:45:30', '2024-02-29')`)
	// Postgres 14+ names the column "extract" (date_part's name before
	// N-065), for a date's variant too; date_part keeps its own name.
	res := exec(t, d, `select extract(year from ts), extract(year from d), date_part('year', ts) from e`)
	if got := strings.Join(res.Cols, ","); got != "extract,extract,date_part" {
		t.Errorf("columns = %q", got)
	}
	// EXPLAIN prints the call in its SQL form, field quoted as an
	// identifier only when it needs it, not as extract('year', ts) or the
	// internal extract~date name.
	res = exec(t, d, `explain select id from e where extract(year from ts) = 2024 and extract("Doy" from d) > 1`)
	var plan strings.Builder
	for _, row := range res.Rows {
		plan.WriteString(row[0].(string) + "\n")
	}
	for _, want := range []string{"EXTRACT(year FROM ts)", `EXTRACT("Doy" FROM d)`} {
		if !strings.Contains(plan.String(), want) {
			t.Errorf("explain lacks %s:\n%s", want, plan.String())
		}
	}
	if strings.Contains(plan.String(), "~") {
		t.Errorf("explain shows an internal name:\n%s", plan.String())
	}
}

// TestExtractDateVariant pins the typing pass's switch: a date argument
// resolves to extract~date (days, extract_date's rules), not to a cast
// to timestamp (date_part's rule), including where the date comes from
// an expression rather than a column, and where the call is re-typed (a
// view over it, a CTE).
func TestExtractDateVariant(t *testing.T) {
	d := openDB(t)
	exec(t, d, `create table e (id int primary key, d date)`)
	exec(t, d, `insert into e values (1, '2024-02-29')`)
	exec(t, d, `create view v as select id, extract(epoch from d) as ep, extract(julian from d + 1) as jd from e`)
	for _, q := range []string{
		`select extract(epoch from d), extract(julian from d + 1) from e`,
		`select ep, jd from v`,
		`with c as (select extract(epoch from d) as ep, extract(julian from d + 1) as jd from e) select ep, jd from c`,
	} {
		res := exec(t, d, q)
		if got := rowsText(res); got != "1709164800 2460371" {
			t.Errorf("%s: %q, want whole numbers 1709164800 2460371", q, got)
		}
		for i, typ := range res.Types {
			if typ != bytdb.TNumeric {
				t.Errorf("%s: column %d typed %q", q, i, typ)
			}
		}
	}
	// The time-of-day units are refused for a date, where a cast to its
	// midnight would have read 0.
	if _, err := d.Exec(`select extract(hour from d) from e`); err == nil ||
		!strings.Contains(err.Error(), `unit "hour" not supported for type date`) {
		t.Errorf("extract(hour from date): err = %v", err)
	}
	// date_part of a date is still its midnight's float.
	res := exec(t, d, `select date_part('hour', d), date_part('epoch', d) from e`)
	if got := rowsText(res); got != "0 1.7091648e+09" {
		t.Errorf("date_part of a date: %q", got)
	}
}
