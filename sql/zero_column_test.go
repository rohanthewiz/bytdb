package sql

import (
	"fmt"
	"strings"
	"testing"
)

// TestN150ZeroColumnSelect: an empty select list is a query with no
// columns that yields its rows, as in Postgres (each count was checked
// against PG17).
func TestN150ZeroColumnSelect(t *testing.T) {
	d := openDB(t)
	exec(t, d, `create table zt (id int primary key, a int)`)
	exec(t, d, `insert into zt values (1, 10), (2, 20), (3, 20)`)
	counts := []struct {
		q    string
		rows int
	}{
		{`select from zt`, 3},
		{`select from zt where a = 20`, 2},
		{`select`, 1},
		{`select;`, 1},
		{`select where false`, 0},
		{`select all from zt`, 3},
		{`select from zt order by a desc limit 2`, 2},
		{`select from zt group by a`, 2},
		{`select from zt union all select from zt`, 6},
		{`select from zt union select from zt`, 1},
	}
	for _, c := range counts {
		r := exec(t, d, c.q)
		if len(r.Cols) != 0 || len(r.Rows) != c.rows {
			t.Errorf("%s: %d cols, %d rows; want 0 cols, %d rows", c.q, len(r.Cols), len(r.Rows), c.rows)
		}
		for _, row := range r.Rows {
			if len(row) != 0 {
				t.Errorf("%s: a row with %d values", c.q, len(row))
			}
		}
	}
	vals := []struct{ q, want string }{
		{`select exists (select from zt where a = 20)`, "true"},
		{`select exists (select from zt where a = 30)`, "false"},
		{`select count(*) from (select from zt) s`, "3"},
		{`select count(*) from (select from zt where a = 20) s`, "2"},
	}
	for _, c := range vals {
		if got := exec(t, d, c.q).Rows[0][0]; fmt.Sprint(got) != c.want {
			t.Errorf("%s = %v, want %s", c.q, got, c.want)
		}
	}
	// DISTINCT needs a list, and a comma needs an item after it.
	for _, q := range []string{`select distinct from zt`, `select a, from zt`} {
		if _, err := d.Exec(q); err == nil || !strings.HasPrefix(err.Error(), `syntax error at or near "from"`) {
			t.Errorf("%s: %v", q, err)
		}
	}
	// Reserved words bytdb accepts as unquoted column names keep
	// working where they read as a column: before , FROM AS, an
	// operator, or after a comma.
	exec(t, d, `create table kw (id int primary key, "order" int, "limit" int, "offset" int, "window" int)`)
	exec(t, d, `insert into kw values (1, 2, 3, 4, 5)`)
	for _, q := range []string{`select order from kw`, `select limit from kw`, `select offset, id from kw`,
		`select id, offset from kw`, `select window as w from kw`, `select limit + 1 from kw`} {
		if r := exec(t, d, q); len(r.Cols) == 0 || len(r.Rows) != 1 {
			t.Errorf("%s: %d cols, %d rows", q, len(r.Cols), len(r.Rows))
		}
	}
	// And the clause readings: LIMIT 1, a set operation.
	if r := exec(t, d, `select limit 1`); len(r.Cols) != 0 || len(r.Rows) != 1 {
		t.Errorf("select limit 1: %d cols, %d rows", len(r.Cols), len(r.Rows))
	}
	if r := exec(t, d, `select union all select`); len(r.Cols) != 0 || len(r.Rows) != 2 {
		t.Errorf("select union all select: %d cols, %d rows", len(r.Cols), len(r.Rows))
	}
	// A quoted "from" is still a column name.
	if _, err := d.Exec(`select "from" from zt`); err == nil || !strings.Contains(err.Error(), `column "from" does not exist`) {
		t.Errorf(`select "from": %v`, err)
	}
}
