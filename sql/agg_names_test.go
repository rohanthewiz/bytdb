package sql

import (
	"reflect"
	"testing"
)

// TestAggregateColumnNames pins N-075: an unaliased aggregate is named
// after its function alone, as Postgres names it (count(*) -> "count",
// sum(id) -> "sum"), whichever path built it. Before N-075 an
// aggregate over a bare column or * rendered "fn(arg)" while the same
// aggregate over an expression, under DISTINCT, or as a window was
// already the bare name — so the cases below also guard against the
// paths drifting apart again.
func TestAggregateColumnNames(t *testing.T) {
	d := openDB(t)
	seedUsers(t, d)

	for _, c := range []struct {
		q    string
		cols []string
	}{
		// Aggregate over * and over a bare column: the paths N-075
		// changed (aggQuery.resultCols).
		{`select count(*) from users`, []string{"count"}},
		{`select count(*), min(age), max(age), sum(age), avg(age) from users`,
			[]string{"count", "min", "max", "sum", "avg"}},
		{`select city, count(*) from users group by city`, []string{"city", "count"}},
		// Over an expression, under DISTINCT, and as a window: already
		// bare before N-075; the column form now agrees with them.
		{`select sum(age), sum(age + 0) from users`, []string{"sum", "sum"}},
		{`select count(distinct city), count(city) from users`, []string{"count", "count"}},
		{`select sum(age) over () from users`, []string{"sum"}},
		// Two aggregates of one function share the name, as in Postgres;
		// AS is how a caller tells them apart.
		{`select min(age), min(name) from users`, []string{"min", "min"}},
		{`select min(age) as youngest, min(name) as first from users`, []string{"youngest", "first"}},
		{`select string_agg(name, ',') from users`, []string{"string_agg"}},
		{`select array_agg(name) from users`, []string{"array_agg"}},
	} {
		res := exec(t, d, c.q)
		if !reflect.DeepEqual(res.Cols, c.cols) {
			t.Errorf("%s: cols %q, want %q", c.q, res.Cols, c.cols)
		}
		// Describe (the extended protocol's RowDescription) must name
		// the columns the same way the executed statement does.
		if info := describe(t, d, c.q); !reflect.DeepEqual(info.Cols, c.cols) {
			t.Errorf("%s: described cols %q, want %q", c.q, info.Cols, c.cols)
		}
	}

	// The name is what an outer query sees: a derived table and a view
	// over an unaliased count(*) expose a column named "count", read
	// here by name.
	res := exec(t, d, `select s.count from (select count(*) from users) s`)
	if !reflect.DeepEqual(res.Rows, [][]any{{int64(5)}}) {
		t.Fatalf("derived table count: %v", res.Rows)
	}
	exec(t, d, `create view user_count as select count(*) from users`)
	res = exec(t, d, `select count from user_count`)
	if !reflect.DeepEqual(res.Cols, []string{"count"}) || !reflect.DeepEqual(res.Rows, [][]any{{int64(5)}}) {
		t.Fatalf("view count: cols %v rows %v", res.Cols, res.Rows)
	}

	// Shared names behave as Postgres's do one level up: SELECT * reads
	// both columns, a by-name reference is ambiguous.
	res = exec(t, d, `select * from (select min(age), min(name) from users) s`)
	if !reflect.DeepEqual(res.Cols, []string{"min", "min"}) || !reflect.DeepEqual(res.Rows, [][]any{{int64(28), "ada"}}) {
		t.Fatalf("derived min, min: cols %v rows %v", res.Cols, res.Rows)
	}
	if _, err := d.Exec(`select s.min from (select min(age), min(name) from users) s`); err == nil {
		t.Fatal("s.min over two min columns: want an ambiguous-column error")
	}
}
