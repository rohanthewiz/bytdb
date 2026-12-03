package sql

// N-108: a bare * beside other select items (select *, count(*) over ()
// as total from t) parses as a star item with no table and expands over
// every FROM table, as Postgres allows. Alone it is still Select.Star.
// Expectations are Postgres 17's (probed 2026-12-02); the shapes are
// also in sql/difftest/corpus/9k_bare_star_items.sql.

import (
	"fmt"
	"strings"
	"testing"

	"github.com/rohanthewiz/bytdb"
)

func TestBareStarItems(t *testing.T) {
	d := pkDB(t)
	for _, c := range []struct{ q, cols, want string }{
		{`select *, count(*) over () as total from pku order by id limit 2`, "id name age total",
			"1 ann 30 3 | 2 bob 40 3"},
		{`select *, 1 from pku order by 1`, "id name age ?column?", "1 ann 30 1 | 2 bob 40 1 | 3 cy 50 1"},
		{`select 1, * from pku order by 2`, "?column? id name age", "1 1 ann 30 | 1 2 bob 40 | 1 3 cy 50"},
		{`select *, * from pku where id = 1`, "id name age id name age", "1 ann 30 1 ann 30"},
		{`select pku.*, * from pku join pko on pko.uid = pku.id where oid = 12`,
			"id name age id name age oid uid amt", "2 bob 40 2 bob 40 12 2 9"},
		// Aggregates (expanded before grouping, N-107), windows over
		// groups, DISTINCT, set functions, expressions.
		{`select *, count(*) from pku group by id order by name desc`, "id name age count",
			"3 cy 50 1 | 2 bob 40 1 | 1 ann 30 1"},
		{`select *, row_number() over (order by name) from pku group by id order by 1`,
			"id name age row_number", "1 ann 30 1 | 2 bob 40 2 | 3 cy 50 3"},
		{`select distinct *, 1 as k from pku order by name`, "id name age k",
			"1 ann 30 1 | 2 bob 40 1 | 3 cy 50 1"},
		{`select *, generate_series(1, 2) from pku where id = 1 order by 4`, "id name age generate_series",
			"1 ann 30 1 | 1 ann 30 2"},
		{`select *, age * 2 as dbl from pku order by dbl desc`, "id name age dbl",
			"3 cy 50 100 | 2 bob 40 80 | 1 ann 30 60"},
		// ORDER BY a FROM column, qualified or not, beside the star.
		{`select *, 1 as k from pku order by age desc`, "id name age k", "3 cy 50 1 | 2 bob 40 1 | 1 ann 30 1"},
		{`select *, count(*) over () as total from pku order by pku.name desc limit 2`, "id name age total",
			"3 cy 50 3 | 2 bob 40 3"},
		// UNION arms and a derived table.
		{`select *, id from pku union all select *, id from pku order by 1 limit 2`, "id name age id",
			"1 ann 30 1 | 1 ann 30 1"},
		{`select (select count(*) from (select *, 1 from pku) z)`, "count", "3"},
	} {
		res, err := d.Exec(c.q)
		if err != nil {
			t.Errorf("%s: %v", c.q, err)
			continue
		}
		if got := strings.Join(res.Cols, " "); got != c.cols {
			t.Errorf("%s: cols %q, want %q", c.q, got, c.cols)
		}
		if got := srfText(res); got != c.want {
			t.Errorf("%s:\n got %s\nwant %s", c.q, got, c.want)
		}
	}
	// No FROM: bytdb's wording for SELECT * (Postgres: "SELECT * with no
	// tables specified is not valid").
	if _, err := d.Exec(`select *, 1`); err == nil || !strings.Contains(err.Error(), "requires a FROM clause") {
		t.Errorf("select *, 1: %v", err)
	}
	// A lone * is still the whole-list form.
	st, err := Parse(`select * from pku`)
	if err != nil {
		t.Fatal(err)
	}
	if s := st.(*Select); !s.Star || len(s.Items) != 0 {
		t.Errorf("lone *: Star %v, %d items", s.Star, len(s.Items))
	}
	// Describe expands the same way.
	p, err := d.Prepare(`select *, count(*) over () as total from pku`)
	if err != nil {
		t.Fatal(err)
	}
	info, err := p.Describe()
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(info.Cols, " "); got != "id name age total" {
		t.Errorf("describe cols %q", got)
	}
	if got, want := fmt.Sprint(info.Types), fmt.Sprint([]bytdb.ColType{bytdb.TInt, bytdb.TString, bytdb.TInt, bytdb.TInt}); got != want {
		t.Errorf("describe types %s, want %s", got, want)
	}
}
