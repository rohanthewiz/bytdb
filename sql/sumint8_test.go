package sql

import (
	"reflect"
	"strings"
	"testing"

	"github.com/rohanthewiz/bytdb"
)

// TestSumBigintIsNumeric: sum over a known bigint argument totals as
// numeric, as Postgres's sum(int8) does, so it neither describes as
// bigint nor overflows at 2^63-1; sum over int and smallint (and over
// anything of unknown width) stays bigint (N-094).
func TestSumBigintIsNumeric(t *testing.T) {
	d := openDB(t)
	exec(t, d, `create table t (id int primary key, b bigint, i int, s smallint)`)
	exec(t, d, `insert into t values (1, 9223372036854775807, 2, 3), (2, 1, 4, 5)`)

	cases := []struct {
		q    string
		want any
		typ  bytdb.ColType
	}{
		// The overflow Postgres sums past: 2^63-1 + 1.
		{`select sum(b) from t`, decv("9223372036854775808"), bytdb.TNumeric},
		{`select sum(distinct b) from t`, decv("9223372036854775808"), bytdb.TNumeric},
		{`select sum(b) filter (where id > 0) from t`, decv("9223372036854775808"), bytdb.TNumeric},
		{`select sum(b) from t where id = 2`, decv("1"), bytdb.TNumeric},
		{`select sum(b) from t where id = 3`, nil, bytdb.TNumeric},
		{`select sum(i) from t`, int64(6), bytdb.TInt},
		{`select sum(s) from t`, int64(8), bytdb.TInt},
		{`select sum(1) from t`, int64(2), bytdb.TInt},
		{`select sum(i * 2) from t`, int64(12), bytdb.TInt},
		// A known int8 operand makes the expression int8.
		{`select sum(i::bigint) from t`, decv("6"), bytdb.TNumeric},
		{`select sum(int8(i)) from t`, decv("6"), bytdb.TNumeric},
		{`select sum(b - i) from t`, decv("9223372036854775802"), bytdb.TNumeric},
		{`select sum(case when id = 1 then b else 0 end) from t`, decv("9223372036854775807"), bytdb.TNumeric},
		{`select sum(coalesce(b, 0)) from t`, decv("9223372036854775808"), bytdb.TNumeric},
		{`select sum(3000000000) from t`, decv("6000000000"), bytdb.TNumeric},
		// Inside a larger expression, in HAVING, grouped.
		{`select sum(b) + 1 from t`, decv("9223372036854775809"), bytdb.TNumeric},
		{`select 1 from t having sum(b) > 9223372036854775807`, int64(1), bytdb.TInt},
		{`select max(id) from t group by i having sum(b) = 1`, int64(2), bytdb.TInt},
		// avg is unchanged: numeric over every integer argument.
		{`select avg(b) from t`, decv("4611686018427387904"), bytdb.TNumeric},
		// A correlated scalar subquery's single aggregate item.
		{`select (select sum(b) from t t2 where t2.id <= t.id) from t where id = 2`, decv("9223372036854775808"), bytdb.TNumeric},
	}
	for _, c := range cases {
		res, err := d.Exec(c.q)
		if err != nil {
			t.Errorf("%s: %v", c.q, err)
			continue
		}
		if got := res.Rows[0][0]; !reflect.DeepEqual(got, c.want) {
			t.Errorf("%s = %v (%T), want %v (%T)", c.q, got, got, c.want, c.want)
		}
		if res.Types[0] != c.typ {
			t.Errorf("%s: result type %s, want %s", c.q, res.Types[0], c.typ)
		}
		st, err := d.Prepare(c.q)
		if err != nil {
			t.Fatalf("Prepare(%q): %v", c.q, err)
		}
		info, err := st.Describe()
		if err != nil {
			t.Fatalf("Describe(%q): %v", c.q, err)
		}
		if info.Types[0] != c.typ {
			t.Errorf("Describe(%s) = %s, want %s", c.q, info.Types[0], c.typ)
		}
	}

	// A running window sum crosses 2^63 too.
	res := exec(t, d, `select id, sum(b) over (order by id) from t order by id`)
	if got := res.Rows[1][1]; !reflect.DeepEqual(got, decv("9223372036854775808")) {
		t.Errorf("window sum(b) = %v (%T), want 9223372036854775808", got, got)
	}
	if res.Types[1] != bytdb.TNumeric {
		t.Errorf("window sum(b) type %s, want numeric", res.Types[1])
	}

	// sum(int) keeps Postgres's bigint overflow.
	exec(t, d, `create table w (id serial primary key, x int)`)
	exec(t, d, `insert into w (x) select 2147483647 from generate_series(1, 3)`)
	if res := exec(t, d, `select sum(x) from w`); !reflect.DeepEqual(res.Rows[0][0], int64(6442450941)) {
		t.Errorf("sum(int) = %v", res.Rows[0][0])
	}

	// A CTE's columns carry no width, so their sum keeps the bigint
	// total (and its overflow): the documented gap.
	_, err := d.Exec(`with c as (select b from t) select sum(b) from c`)
	if err == nil || !strings.Contains(err.Error(), "bigint out of range") {
		t.Errorf("sum over a CTE's bigint column: %v, want bigint out of range", err)
	}
}

// TestPgTypeofAggregate: pg_typeof over an aggregate keeps the query an
// aggregate query (one row), and over a window call a windowed one; the
// typing pass used to fold the whole call to a literal, which dropped
// the aggregate and returned one row per input row (found with N-094).
func TestPgTypeofAggregate(t *testing.T) {
	d := openDB(t)
	exec(t, d, `create table t (id int primary key, b bigint)`)
	exec(t, d, `insert into t values (1, 5), (2, 6), (3, 7)`)
	res := exec(t, d, `select pg_typeof(sum(b)), pg_typeof(count(*)) from t`)
	if len(res.Rows) != 1 || res.Rows[0][0] != "numeric" || res.Rows[0][1] != "bigint" {
		t.Errorf("pg_typeof(sum(b)) = %v, want one row [numeric bigint]", res.Rows)
	}
	if res.Cols[0] != "pg_typeof" {
		t.Errorf("column name %q, want pg_typeof", res.Cols[0])
	}
	res = exec(t, d, `select pg_typeof(sum(b)) from t group by id % 2`)
	if len(res.Rows) != 2 {
		t.Errorf("grouped pg_typeof: %v, want 2 rows", res.Rows)
	}
	res = exec(t, d, `select pg_typeof(sum(b) over ()) from t`)
	if len(res.Rows) != 3 || res.Rows[0][0] != "numeric" {
		t.Errorf("pg_typeof over a window: %v, want 3 rows of numeric", res.Rows)
	}
}
