package sql

import (
	"fmt"
	"reflect"
	"strings"
	"testing"
)

// TestOrderByOutputNames pins N-085: a bare name in ORDER BY (and
// GROUP BY) matches an output column by the name the column carries —
// its alias, or the name it was given without one (count for count(*),
// upper for upper(x), ?column? for x+1) — as Postgres's SQL92 rule
// does (findTargetlistEntrySQL92). Before N-085 only an AS alias
// matched. Every expected answer and error below was taken from PG17
// (docker bytdb-pg17) on the same data.
func TestOrderByOutputNames(t *testing.T) {
	d := openDB(t)
	seedUsers(t, d) // ada 36 london, grace 45 nyc, alan 41 london, edsger 39 austin, barbara 28 nyc
	exec(t, d, `create table nums (id int primary key, n int)`)
	exec(t, d, `insert into nums values (1, 9), (2, 10), (3, 100)`)

	// rows renders a result compactly: "a b | c d".
	rows := func(q string) string {
		t.Helper()
		res := exec(t, d, q)
		parts := make([]string, len(res.Rows))
		for i, r := range res.Rows {
			vals := make([]string, len(r))
			for j, v := range r {
				vals[j] = fmt.Sprint(v)
			}
			parts[i] = strings.Join(vals, " ")
		}
		return strings.Join(parts, " | ")
	}

	for _, c := range []struct{ q, want string }{
		// Implicit names in a plain SELECT.
		{`select upper(city) from users order by upper`, "AUSTIN | LONDON | LONDON | NYC | NYC"},
		{`select age + 1 from users order by "?column?" desc limit 1`, "46"},
		// Aggregate query: count(*) is "count", sum(age+0) is "sum".
		{`select city, count(*) from users group by city order by count desc, city`, "london 2 | nyc 2 | austin 1"},
		{`select city, sum(age + 0) from users group by city order by sum desc`, "london 77 | nyc 73 | austin 39"},
		// Window query: sum(...) over (...) is "sum".
		{`select sum(age) over (order by id) from users order by sum desc limit 1`, "189"},
		// The output wins over a FROM column of the same name: n::text
		// is named n, and sorts as text.
		{`select n::text from nums order by n`, "10 | 100 | 9"},
		// Several outputs of one name that are the same expression are
		// not ambiguous.
		{`select age, age from users order by age limit 1`, "28 28"},
		{`select age, users.age from users order by age limit 1`, "28 28"},
		{`select upper(city), upper(city) from users order by upper limit 1`, "AUSTIN AUSTIN"},
		{`select count(*), count(*) from users order by count`, "5 5"},
		// A join: only u.id is selected, so id is that output — before
		// N-085 this fell through to the FROM columns and was ambiguous.
		{`select u.id from users u join users v on v.id = u.id order by id desc limit 1`, "5"},
		// GROUP BY a derived output name (an input column would win).
		{`select upper(city), count(*) from users group by upper order by upper`, "AUSTIN 1 | LONDON 2 | NYC 2"},
		{`select upper(city) as city, count(*) from users group by city order by city`, "AUSTIN 1 | LONDON 2 | NYC 2"},
		// DISTINCT and UNION sort projected rows by output name.
		{`select distinct upper(city) from users order by upper`, "AUSTIN | LONDON | NYC"},
		{`select distinct u.city, city from users u order by city`, "austin austin | london london | nyc nyc"},
		{`select 1 as a union select 2 order by a desc`, "2 | 1"},
		// Unchanged: an alias, an input column no output names, a
		// literal output (a constant key), a position.
		{`select name as age from users order by age limit 1`, "ada"},
		{`select upper(name) from users order by age limit 1`, "BARBARA"},
		{`select 5 as k, age from users order by k, age limit 1`, "5 28"},
		{`select city, count(*) from users group by city order by 2, 1`, "austin 1 | london 2 | nyc 2"},
	} {
		if got := rows(c.q); got != c.want {
			t.Errorf("%s\n  got:  %s\n  want: %s", c.q, got, c.want)
		}
	}

	// Different expressions under one name: Postgres's 42702 wording
	// (pgwire maps "ambiguous" to 42702).
	for _, c := range []struct{ q, want string }{
		{`select min(age), min(name) from users order by min`, `ORDER BY "min" is ambiguous`},
		{`select name as age, age from users order by age`, `ORDER BY "age" is ambiguous`},
		{`select n::text, n from nums order by n`, `ORDER BY "n" is ambiguous`},
		{`select upper(city), lower(city) as upper from users order by upper`, `ORDER BY "upper" is ambiguous`},
		{`select * from users u join users v on v.id = u.id order by id`, `ORDER BY "id" is ambiguous`},
		{`select upper(city), lower(city) as upper from users group by upper`, `GROUP BY "upper" is ambiguous`},
		{`select distinct min(age), min(name) from users order by min`, `ORDER BY "min" is ambiguous`},
		{`select 1 as a, 1 as a union select 3, 3 order by a`, `ORDER BY "a" is ambiguous`},
	} {
		wantErr(t, d, c.q, c.want)
	}

	// Prepare/Describe and EXPLAIN resolve ORDER BY the same way.
	if info := describe(t, d, `select city, count(*) from users group by city order by count`); !reflect.DeepEqual(info.Cols, []string{"city", "count"}) {
		t.Errorf("describe: cols %v", info.Cols)
	}
	if lines := explainLines(t, d, `explain select upper(city) from users order by upper`); len(lines) == 0 {
		t.Error("explain: no plan")
	}
}
