package sql

// N-104: ntile, percent_rank and cume_dist, Postgres 17's answers
// (probed 2026-12-02); the shapes are also in
// sql/difftest/corpus/9n_window_distribution.sql.

import (
	"strings"
	"testing"
)

func TestWindowDistribution(t *testing.T) {
	d := openDB(t)
	exec(t, d, `create table wd (id int primary key, g int, v int)`)
	exec(t, d, `insert into wd values (1,1,10),(2,1,20),(3,1,20),(4,1,30),(5,1,40),(6,2,5),(7,2,null),(8,3,1)`)
	for _, c := range []struct{ q, want string }{
		// 8 rows in 3 buckets: 3, 3, 2 (the first rows%n take one more).
		{`select id, ntile(3) over (order by id) from wd order by id`, "1 1 | 2 1 | 3 1 | 4 2 | 5 2 | 6 2 | 7 3 | 8 3"},
		{`select id, ntile(3) over (partition by g order by id) from wd order by id`, "1 1 | 2 1 | 3 2 | 4 2 | 5 3 | 6 1 | 7 2 | 8 1"},
		{`select id, ntile(10) over (order by id) from wd order by id`, "1 1 | 2 2 | 3 3 | 4 4 | 5 5 | 6 6 | 7 7 | 8 8"},
		// n is read at the partition's first row; NULL n is NULL.
		{`select id, ntile(g) over (partition by g order by id) from wd order by id`, "1 1 | 2 1 | 3 1 | 4 1 | 5 1 | 6 1 | 7 2 | 8 1"},
		{`select id, ntile(id) over (order by id) from wd order by id`, "1 1 | 2 1 | 3 1 | 4 1 | 5 1 | 6 1 | 7 1 | 8 1"},
		{`select id, ntile(null) over (order by id) from wd where id < 3 order by id`, "1 <nil> | 2 <nil>"},
		// An untyped literal is an integer, as are LAG's offset and
		// NTH_VALUE's n.
		{`select id, ntile('2') over (order by id), lag(id, '1') over (order by id), nth_value(id, '2') over (order by id) from wd where id < 4 order by id`,
			"1 1 <nil> <nil> | 2 1 1 2 | 3 2 2 2"},
		// The frame is ignored.
		{`select id, ntile(2) over (order by v desc nulls last rows between current row and current row) from wd order by id`,
			"1 2 | 2 1 | 3 1 | 4 1 | 5 1 | 6 2 | 7 2 | 8 2"},
		// Peers share a value; NULLs sort last.
		{`select id, percent_rank() over (order by v) from wd order by id`,
			"1 0.2857142857142857 | 2 0.42857142857142855 | 3 0.42857142857142855 | 4 0.7142857142857143 | 5 0.8571428571428571 | 6 0.14285714285714285 | 7 1 | 8 0"},
		{`select id, cume_dist() over (order by v) from wd order by id`,
			"1 0.375 | 2 0.625 | 3 0.625 | 4 0.75 | 5 0.875 | 6 0.25 | 7 1 | 8 0.125"},
		{`select id, percent_rank() over (partition by g order by v), cume_dist() over (partition by g order by v) from wd order by id`,
			"1 0 0.2 | 2 0.25 0.6 | 3 0.25 0.6 | 4 0.75 0.8 | 5 1 1 | 6 0 0.5 | 7 1 1 | 8 0 1"},
		// No ORDER BY: every row a peer of every other.
		{`select id, percent_rank() over (), cume_dist() over () from wd where g = 2 order by id`, "6 0 1 | 7 0 1"},
		// Over groups.
		{`select g, ntile(2) over (order by g), percent_rank() over (order by sum(v)), cume_dist() over (order by count(*)) from wd group by g order by g`,
			"1 1 1 1 | 2 1 0.5 0.6666666666666666 | 3 2 0 0.3333333333333333"},
	} {
		res, err := d.Exec(c.q)
		if err != nil {
			t.Errorf("%s: %v", c.q, err)
			continue
		}
		if got := srfText(res); got != c.want {
			t.Errorf("%s:\n got %s\nwant %s", c.q, got, c.want)
		}
	}
	for q, want := range map[string]string{
		`select ntile(0) over () from wd`:        "argument of ntile must be greater than zero",
		`select ntile(-1) over () from wd`:       "argument of ntile must be greater than zero",
		`select ntile() over () from wd`:         "wrong number of arguments",
		`select percent_rank(1) over () from wd`: "wrong number of arguments",
		`select ntile(2.5) over () from wd`:      "argument of ntile must be an integer",
		`select ntile(2) from wd`:                "OVER",
	} {
		_, err := d.Exec(q)
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: got %v, want %q", q, err, want)
		}
	}
	// pg_proc lists them (builtins_gen.go).
	if got := srfText(exec(t, d, `select proname from pg_proc where proname in ('ntile', 'percent_rank', 'cume_dist') order by 1`)); got != "cume_dist | ntile | percent_rank" {
		t.Errorf("pg_proc: %s", got)
	}
}

// N-104: every aggregate runs as a window, FILTER included, through the
// same accumulator a group uses. Postgres 17's answers.
func TestWindowExtendedAggregates(t *testing.T) {
	d := openDB(t)
	exec(t, d, `create table wa (id int primary key, g int, s text, b bool, x int)`)
	exec(t, d, `insert into wa values (1,1,'a',true,6),(2,1,'b',false,3),(3,1,null,true,5),(4,2,'c',null,12),(5,2,'d',true,null)`)
	for _, c := range []struct{ q, want string }{
		{`select id, string_agg(s, ',') over (order by id) from wa order by id`, "1 a | 2 a,b | 3 a,b | 4 a,b,c | 5 a,b,c,d"},
		{`select id, string_agg(s, '-') over (partition by g order by id rows between 1 preceding and current row) from wa order by id`,
			"1 a | 2 a-b | 3 b | 4 c | 5 c-d"},
		{`select id, array_agg(x) over (partition by g order by id) from wa order by id`,
			"1 {6} | 2 {6,3} | 3 {6,3,5} | 4 {12} | 5 {12,NULL}"},
		{`select id, array_agg(s) over (order by id rows between current row and 1 following) from wa order by id`,
			"1 {a,b} | 2 {b,NULL} | 3 {NULL,c} | 4 {c,d} | 5 {d}"},
		{`select id, bool_and(b) over (order by id), bool_or(b) over (partition by g), every(b) over () from wa order by id`,
			"1 t t f | 2 f t f | 3 f t f | 4 f t f | 5 f t f"},
		{`select id, bit_and(x) over (order by id), bit_or(x) over (order by id), bit_xor(x) over (order by id) from wa order by id`,
			"1 6 6 6 | 2 2 7 5 | 3 0 7 0 | 4 0 15 12 | 5 0 15 12"},
		{`select id, count(*) filter (where b) over (order by id), sum(x) filter (where x > 4) over (partition by g) from wa order by id`,
			"1 1 11 | 2 1 11 | 3 2 11 | 4 2 12 | 5 3 12"},
		{`select id, string_agg(s, ',') filter (where id <> 2) over (order by id) from wa order by id`,
			"1 a | 2 a | 3 a | 4 a,c | 5 a,c,d"},
		// Over groups, a per-row delimiter, EXCLUDE.
		{`select g, string_agg(max(s), '|') over (order by g), array_agg(sum(x)) over () from wa group by g order by g`,
			"1 b {14,12} | 2 b|d {14,12}"},
		{`select id, string_agg(s, s) over (order by id) from wa order by id`, "1 a | 2 abb | 3 abb | 4 abbcc | 5 abbccdd"},
		{`select id, string_agg(s, ',') over (order by id rows between unbounded preceding and current row exclude current row) from wa order by id`,
			"1 <nil> | 2 a | 3 a,b | 4 a,b | 5 a,b,c"},
		// A parameter in FILTER binds like any other.
		{`select id, count(*) filter (where x > 4) over () from wa where id < 3 order by id`, "1 1 | 2 1"},
	} {
		res, err := d.Exec(c.q)
		if err != nil {
			t.Errorf("%s: %v", c.q, err)
			continue
		}
		if got := srfText(res); got != c.want {
			t.Errorf("%s:\n got %s\nwant %s", c.q, got, c.want)
		}
	}
	st, err := d.Prepare(`select id, count(*) filter (where x > $1) over (), string_agg(s, $2) over (order by id) from wa where id < 3 order by id`)
	if err != nil {
		t.Fatal(err)
	}
	res, err := st.Exec(int64(4), "+")
	if err != nil {
		t.Fatal(err)
	}
	if got := srfText(res); got != "1 1 a | 2 1 a+b" {
		t.Errorf("prepared: %s", got)
	}
	for q, want := range map[string]string{
		`select string_agg(x, ',') over () from wa`:                               "function string_agg(bigint, unknown) does not exist",
		`select count(*) filter (where x) over () from wa`:                        "argument of FILTER must be type boolean",
		`select array_agg(x order by id) over () from wa`:                         "aggregate ORDER BY is not implemented for window functions",
		`select count(*) filter (where row_number() over () > 1) over () from wa`: "cannot be nested",
	} {
		if _, err := d.Exec(q); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: got %v, want %q", q, err, want)
		}
	}
	got := strings.Join(explainLines(t, d, `explain select string_agg(s, ',') filter (where b) over (order by id) from wa`), "\n")
	if !strings.Contains(got, "string_agg(s, ',') FILTER (WHERE b) OVER (ORDER BY id)") {
		t.Errorf("explain:\n%s", got)
	}
}
