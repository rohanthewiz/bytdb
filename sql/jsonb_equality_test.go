package sql

// jsonb numbers compare as numerics (N-099): 1.0 = 1, 1e3 = 1000 and
// -0 = 0 inside jsonb documents, as in Postgres, on every path that
// compares, hashes or keys a value, while each document keeps the
// spelling it was written with. sql/difftest/corpus/9d_jsonb_numeric_
// equality.sql checks the same against Postgres 17; this file keeps the
// behavior pinned where difftest does not run, and covers what the
// corpus cannot (bound Go arguments, foreign keys).

import (
	"errors"
	"reflect"
	"testing"

	"github.com/rohanthewiz/bytdb"
)

func TestJSONBNumericEquality(t *testing.T) {
	d := openDB(t)
	exec(t, d, `create table jn (id int primary key, j jsonb)`)
	exec(t, d, `insert into jn values
		(1, '{"a": 1}'), (2, '{"a": 1.0}'), (3, '{"a": 1e0}'),
		(4, '[1e3]'), (5, '[1000]'), (6, '-0.0'), (7, '0'), (8, '"1.0"')`)

	ids := func(q string, args ...any) []int64 {
		t.Helper()
		res := execArgs(t, d, q, args...)
		out := []int64{}
		for _, r := range res.Rows {
			out = append(out, r[0].(int64))
		}
		return out
	}
	for _, c := range []struct {
		q    string
		args []any
		want []int64
	}{
		{`select id from jn where j = '{"a": 1.00}' order by id`, nil, []int64{1, 2, 3}},
		{`select id from jn where j = '[1000.0]' order by id`, nil, []int64{4, 5}},
		{`select id from jn where j = '0' order by id`, nil, []int64{6, 7}},
		{`select id from jn where j = '"1"' order by id`, nil, []int64{}}, // strings compare as text
		{`select id from jn where j in ('[1e3]', '-0') order by id`, nil, []int64{4, 5, 6, 7}},
		{`select id from jn where j <> '{"a": 1}' order by id`, nil, []int64{4, 5, 6, 7, 8}},
		// A bound Go argument, as text and as a JSONB.
		{`select id from jn where j = $1 order by id`, []any{`{"a": 10e-1}`}, []int64{1, 2, 3}},
		{`select id from jn where j = $1 order by id`, []any{bytdb.JSONB(`[1E3]`)}, []int64{4, 5}},
		// Grouping keys: one group per value, the smallest id first.
		{`select min(id) from jn group by j order by 1`, nil, []int64{1, 4, 6, 8}},
		{`select b.id from jn a join jn b on a.j = b.j where a.id = 2 order by b.id`, nil, []int64{1, 2, 3}},
	} {
		if got := ids(c.q, c.args...); !reflect.DeepEqual(got, c.want) {
			t.Errorf("%s %v: got %v, want %v", c.q, c.args, got, c.want)
		}
	}
	for q, want := range map[string]int64{
		`select count(distinct j) from jn`:                                   4,
		`select count(*) from (select distinct j from jn) s`:                 4,
		`select count(*) from (select j from jn union select '{"a":1}') s`:   4,
		`select count(*) from (select j from jn intersect select '[1e3]') s`: 1,
		`select count(*) from (select j from jn except select '{"a":1}') s`:  3,
		`select count(*) from jn where j is not distinct from '{"a":1.000}'`: 3,
	} {
		if got := one(t, d, q); got != want {
			t.Errorf("%s = %v, want %d", q, got, want)
		}
	}

	// Each row keeps its spelling: the value is the stored text.
	res := exec(t, d, `select j from jn where id in (2, 4, 6) order by id`)
	want := [][]any{{bytdb.JSONB(`{"a":1.0}`)}, {bytdb.JSONB(`[1e3]`)}, {bytdb.JSONB(`-0.0`)}}
	if !reflect.DeepEqual(res.Rows, want) {
		t.Errorf("stored spellings: %v", res.Rows)
	}
}

// TestJSONBNumericKeys: primary keys, unique constraints, ON CONFLICT
// and foreign keys over jsonb see numerically equal documents as one
// key, and the row keeps the spelling it was inserted with.
func TestJSONBNumericKeys(t *testing.T) {
	d := openDB(t)
	exec(t, d, `create table p (k jsonb primary key, u jsonb unique, n int)`)
	exec(t, d, `create table c (id int primary key, pk jsonb references p (k))`)
	exec(t, d, `insert into p values ('{"a": 1.50}', '1', 1)`)

	for q, kind := range map[string]error{
		`insert into p values ('{"a": 1.5}', '2', 2)`:   bytdb.ErrDuplicateKey,
		`insert into p values ('{"b": 1}', '1.0', 2)`:   bytdb.ErrUniqueViolation,
		`insert into p values ('{"b": 1}', '10e-1', 2)`: bytdb.ErrUniqueViolation,
	} {
		if _, err := d.Exec(q); !errors.Is(err, kind) {
			t.Errorf("%s: %v, want %v", q, err, kind)
		}
	}

	exec(t, d, `insert into p values ('{"a": 15e-1}', '3', 3) on conflict (k) do update set n = excluded.n`)
	res := exec(t, d, `select k, u, n from p`)
	want := [][]any{{bytdb.JSONB(`{"a":1.50}`), bytdb.JSONB(`1`), int64(3)}}
	if !reflect.DeepEqual(res.Rows, want) {
		t.Fatalf("after ON CONFLICT: %v", res.Rows)
	}

	// A child spelled differently references the same parent row.
	exec(t, d, `insert into c values (1, '{"a": 1.5000}')`)
	if _, err := d.Exec(`insert into c values (2, '{"a": 1.51}')`); !errors.Is(err, bytdb.ErrForeignKey) {
		t.Errorf("child of a missing parent: %v", err)
	}
	if got := one(t, d, `select count(*) from c join p on c.pk = p.k`); got != int64(1) {
		t.Errorf("join on the key: %v", got)
	}
}
