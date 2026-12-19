package sql

// N-158: an aggregate whose first scan reads only columns its index's
// entries hold (the indexed columns and the primary key) is answered
// from the entries, with no row fetched (bytdb.Txn.ScanAnyOrder's
// index-only path). The engine's tests pin when it applies and that it
// fetches nothing; these check the answers through SQL, each against the
// same query forced onto a full scan (a + 0 defeats the index), and that
// the column types whose index keys differ from their stored values
// (numeric, citext, interval, jsonb, float) still answer as stored.

import (
	"fmt"
	"reflect"
	"strings"
	"testing"
)

// n158DB holds c (1500 rows): id int pk, a int (0 on 9 rows in 10),
// k int (a permutation of id), s text (indexed descending), u int unique
// (NULL on every 5th row), v int; indexes c_a, c_k, c_sd (s desc), c_u,
// and c_ak on (a, k).
func n158DB(t *testing.T) *DB {
	t.Helper()
	d := openDB(t)
	exec(t, d, `create table c (id int primary key, a int, k int, s text, u int, v int)`)
	exec(t, d, `create index c_a on c (a)`)
	exec(t, d, `create index c_k on c (k)`)
	exec(t, d, `create index c_sd on c (s desc)`)
	exec(t, d, `create unique index c_u on c (u)`)
	exec(t, d, `create index c_ak on c (a, k)`)
	var b strings.Builder
	for i := range 1500 {
		if i > 0 {
			b.WriteString(", ")
		}
		a := 0
		if i%10 == 3 {
			a = 1 + i%3
		}
		u := fmt.Sprint(3000 - i)
		if i%5 == 0 {
			u = "null"
		}
		// 7 is coprime to 1500, so i*7 mod 1500 visits every k once.
		fmt.Fprintf(&b, "(%d, %d, %d, 's-%04d', %s, %d)", i, a, i*7%1500, (i*11)%1500, u, i*3)
	}
	exec(t, d, `insert into c values `+b.String())
	return d
}

// TestN158CoveredAggregatesAnswer: each covered aggregate (and a few
// that are not, beside them) answers as its full-scan twin does.
func TestN158CoveredAggregatesAnswer(t *testing.T) {
	d := n158DB(t)
	for _, c := range []struct{ q, full string }{
		{`select count(*) from c where a = 0`, `select count(*) from c where a + 0 = 0`},
		{`select count(*), sum(k), min(k), max(k) from c where k < 700`,
			`select count(*), sum(k), min(k), max(k) from c where k + 0 < 700`},
		{`select sum(id), count(id) from c where a = 2`, `select sum(id), count(id) from c where a + 0 = 2`},
		{`select a, count(*) from c where a between 1 and 3 group by a order by a`,
			`select a, count(*) from c where a + 0 between 1 and 3 group by a order by a`},
		{`select min(s), max(s), count(s) from c where s > 's-0500'`,
			`select min(s), max(s), count(s) from c where s || '' > 's-0500'`},
		{`select count(u), sum(u), min(u) from c where u > 2000`,
			`select count(u), sum(u), min(u) from c where u + 0 > 2000`},
		{`select count(*) from c where u is null`, `select count(*) from c where (u + 0) is null`},
		{`select count(*), sum(k) from c where a = 0 and k between 100 and 900`,
			`select count(*), sum(k) from c where a + 0 = 0 and k + 0 between 100 and 900`},
		{`select count(*) from c where a in (1, 3)`, `select count(*) from c where a + 0 in (1, 3)`},
		// v is in no index: these fetch their rows.
		{`select sum(v) from c where a = 0`, `select sum(v) from c where a + 0 = 0`},
		{`select count(*), max(v) from c where k < 300`, `select count(*), max(v) from c where k + 0 < 300`},
	} {
		got, want := exec(t, d, c.q), exec(t, d, c.full)
		if !reflect.DeepEqual(got.Rows, want.Rows) || len(got.Rows) == 0 {
			t.Errorf("%s\n  got  %v\n  full %v", c.q, got.Rows, want.Rows)
		}
	}
	// A subquery's lone aggregate takes the same path (runScalarSub).
	wantRows(t, d, `select (select count(*) from c where a = 0) = (select count(*) from c where a + 0 = 0)`,
		[][]any{{true}})
}

// TestN158LossyColumnsAnswerAsStored: an index on a column whose key
// form differs from its stored value never answers for it, so the
// aggregate reads the value as written: 1.50 with its scale, citext in
// its own case, an interval's fields, a jsonb document's 1.0, a float
// -0.
func TestN158LossyColumnsAnswerAsStored(t *testing.T) {
	d := openDB(t)
	exec(t, d, `create extension if not exists citext`)
	exec(t, d, `create table l (id int primary key, n numeric, ci citext, iv interval, j jsonb, f float8)`)
	for _, col := range []string{"n", "ci", "iv", "j", "f"} {
		exec(t, d, `create index l_`+col+` on l (`+col+`)`)
	}
	exec(t, d, `insert into l values (1, 1.50, 'MiXeD', '30 days', '{"a": 1.0}', '-0'),
		(2, 0.25, 'zz', '1 day', '{"a": 2}', 5)`)
	wantRows(t, d, `select max(n)::text from l where n > 1`, [][]any{{"1.50"}})
	wantRows(t, d, `select min(ci)::text from l where ci >= 'a'`, [][]any{{"MiXeD"}})
	wantRows(t, d, `select max(iv)::text from l where iv > '2 days'`, [][]any{{"30 days"}})
	wantRows(t, d, `select count(*) from l where j = '{"a": 1}'`, [][]any{{int64(1)}})
	wantRows(t, d, `select min(f)::text from l where f <= 0`, [][]any{{"-0"}})
}
