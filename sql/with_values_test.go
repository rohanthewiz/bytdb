package sql

// N-071: a WITH entry's body is any query, VALUES and a parenthesized
// set operation included, not only SELECT.

import (
	"fmt"
	"testing"

	"github.com/rohanthewiz/bytdb"
)

func TestWithValuesBody(t *testing.T) {
	d := openDB(t)
	cases := []struct {
		q     string
		cols  string
		types []bytdb.ColType
		rows  string
	}{
		{`with v(x) as (values (1), (2)) select * from v`, "[x]", []bytdb.ColType{bytdb.TInt}, "[[1] [2]]"},
		// Column names default to column1..n; the arms resolve to one
		// type (N-070).
		{`with v as (values (1, 'a'), (2.5, 'b')) select column1, column2 from v order by 1`,
			"[column1 column2]", []bytdb.ColType{bytdb.TNumeric, bytdb.TString}, "[[1 a] [2.5 b]]"},
		{`with v(x) as (values (3), (1) order by 1 limit 1) select x from v`, "[x]", []bytdb.ColType{bytdb.TInt}, "[[1]]"},
		{`with v as ((select 1 as a) union all (select 2)) select a from v order by a`, "[a]", []bytdb.ColType{bytdb.TInt}, "[[1] [2]]"},
		{`with a as (select 1 as n), b(m) as (values (2)) select n, m from a, b`, "[n m]",
			[]bytdb.ColType{bytdb.TInt, bytdb.TInt}, "[[1 2]]"},
	}
	for _, c := range cases {
		res := exec(t, d, c.q)
		if fmt.Sprint(res.Cols) != c.cols || fmt.Sprint(res.Types) != fmt.Sprint(c.types) || fmt.Sprint(res.Rows) != c.rows {
			t.Errorf("%s: %v %v %v, want %s %v %s", c.q, res.Cols, res.Types, res.Rows, c.cols, c.types, c.rows)
		}
		if info := describe(t, d, c.q); fmt.Sprint(info.Types) != fmt.Sprint(c.types) {
			t.Errorf("Describe %s: %v", c.q, info.Types)
		}
	}
	if _, err := d.Exec(`with v as (values) select 1`); err == nil {
		t.Error("empty VALUES accepted")
	}
}
