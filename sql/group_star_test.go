package sql

// N-107: SELECT * and t.* in an aggregate query expand into one column
// item per column before grouping is checked, as in Postgres, so a
// grouped primary key (N-106) makes the whole row readable — the shape
// ORMs emit for "the parent row plus a count". Expectations are
// Postgres 17's answers (probed 2026-12-02); the shapes are also in
// sql/difftest/corpus/9j_aggregate_star.sql.

import (
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/rohanthewiz/bytdb"
)

func TestAggregateStarValues(t *testing.T) {
	d := pkDB(t)
	for _, c := range []struct{ q, cols, want string }{
		{`select pku.*, count(pko.oid) from pku left join pko on pko.uid = pku.id group by pku.id order by 1`,
			"id name age count", "1 ann 30 2 | 2 bob 40 1 | 3 cy 50 0"},
		{`select * from pku group by id order by 1`, "id name age", "1 ann 30 | 2 bob 40 | 3 cy 50"},
		{`select pku.*, pko.* from pku join pko on pko.uid = pku.id group by pku.id, pko.oid order by 1, 4`,
			"id name age oid uid amt", "1 ann 30 10 1 5 | 1 ann 30 11 1 7 | 2 bob 40 12 2 9"},
		{`select distinct pku.* from pku group by id order by 1`, "id name age", "1 ann 30 | 2 bob 40 | 3 cy 50"},
		// Positions count the expanded columns.
		{`select * from pku group by 1 order by 3 desc`, "id name age", "3 cy 50 | 2 bob 40 | 1 ann 30"},
		{`select * from pkc group by a, b order by 1, 2`, "a b v", "1 1 x | 1 2 y | 2 1 z"},
		// Windows over the groups, HAVING, an output name in ORDER BY.
		{`select pku.*, sum(amt), rank() over (order by sum(amt) desc) from pku join pko on pko.uid = pku.id group by pku.id order by 1`,
			"id name age sum rank", "1 ann 30 12 1 | 2 bob 40 9 2"},
		{`select * from pku group by id, name, age having count(*) = 1 order by 1`,
			"id name age", "1 ann 30 | 2 bob 40 | 3 cy 50"},
		{`select count(*), pku.* from pku group by id order by 2`, "count id name age",
			"1 1 ann 30 | 1 2 bob 40 | 1 3 cy 50"},
		{`select pku.* from pku group by id order by name desc`, "id name age", "3 cy 50 | 2 bob 40 | 1 ann 30"},
		// Every column grouped: a derived table or a function in FROM.
		{`select x.* from (select id, name from pku) x group by x.id, x.name order by 1`, "id name",
			"1 ann | 2 bob | 3 cy"},
		{`select * from generate_series(1, 3) g group by g order by 1`, "g", "1 | 2 | 3"},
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
}

func TestAggregateStarErrors(t *testing.T) {
	d := pkDB(t)
	for _, c := range []struct{ q, want string }{
		{`select * from pku group by name`, `column "pku.id" must appear in the GROUP BY clause`},
		{`select * from pkc group by a`, `column "pkc.b" must appear in the GROUP BY clause`},
		{`select pko.* from pku join pko on pko.uid = pku.id group by pku.id`, `column "pko.oid" must appear`},
		{`select * from pku join pko on pko.uid = pku.id group by pku.id`, `column "pko.oid" must appear`},
		{`select nope.* from pku group by id`, `no such table in FROM`},
	} {
		_, err := d.Exec(c.q)
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: got %v, want %q", c.q, err, c.want)
		}
	}
}

// Describe and EXPLAIN see the same expansion as execution.
func TestAggregateStarDescribeExplain(t *testing.T) {
	d := pkDB(t)
	st, err := d.Prepare(`select pku.*, count(pko.oid) from pku left join pko on pko.uid = pku.id group by pku.id`)
	if err != nil {
		t.Fatal(err)
	}
	info, err := st.Describe()
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(info.Cols, " "); got != "id name age count" {
		t.Errorf("describe cols: %q", got)
	}
	if got := fmt.Sprint(info.Types); got != fmt.Sprint([]bytdb.ColType{bytdb.TInt, bytdb.TString, bytdb.TInt, bytdb.TInt}) {
		t.Errorf("describe types: %s", got)
	}
	got := explainLines(t, d, `explain select * from pku group by id`)
	if !slices.Contains(got, "  Group Key: id") {
		t.Fatalf("plan:\n%s", strings.Join(got, "\n"))
	}
}
