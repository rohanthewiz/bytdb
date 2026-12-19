package sql

// N-153: an aggregate whose calls do not depend on the order of their
// input reads its first step's index range in any order
// (bytdb.Txn.ScanAnyOrder), which fetches a long range's rows in
// primary-key batches. These tests pin which scans get it and check
// that the answers are a full scan's.

import (
	"fmt"
	"reflect"
	"strings"
	"testing"
)

// n153DB holds
//
//	t (2000 rows)  id int pk, a int (0 on 9 rows in 10), k int (a permutation of id), v int, f float8
//	               indexes t_a (a), t_k (k)
//	u  (200 rows)  id int pk, tid int (indexed)
func n153DB(t *testing.T) *DB {
	t.Helper()
	d := openDB(t)
	exec(t, d, `create table t (id int primary key, a int, k int, v int, f float8)`)
	exec(t, d, `create index t_a on t (a)`)
	exec(t, d, `create index t_k on t (k)`)
	exec(t, d, `create table u (id int primary key, tid int)`)
	exec(t, d, `create index u_tid on u (tid)`)
	var b strings.Builder
	for i := range 2000 {
		if i > 0 {
			b.WriteString(", ")
		}
		a := 0
		if i%10 == 3 {
			a = 1 + i%3
		}
		// 7919 is prime, so i*7919 mod 2000 visits every k once: an
		// index on k orders the rows in a scattered pk order.
		fmt.Fprintf(&b, "(%d, %d, %d, %d, %d.1)", i, a, i*7919%2000, i*3, i)
	}
	exec(t, d, `insert into t values `+b.String())
	b.Reset()
	for i := range 200 {
		if i > 0 {
			b.WriteString(", ")
		}
		fmt.Fprintf(&b, "(%d, %d)", i, i*10)
	}
	exec(t, d, `insert into u values `+b.String())
	return d
}

// scanModes runs q and returns each scan's "table/index/mode", in the
// order the scans started: mode is "any" for an any-order scan, "only"
// for an ordered one answered from its index entries (N-160) and "ord"
// otherwise, and index is "pk" for a primary-key scan.
func scanModes(t *testing.T, d *DB, q string) []string {
	t.Helper()
	var got []string
	testScanHook = func(table, index string, mode scanMode) {
		if index == "" {
			index = "pk"
		}
		got = append(got, table+"/"+index+"/"+string(mode))
	}
	defer func() { testScanHook = nil }()
	exec(t, d, q)
	return got
}

// TestN153AggregateScanOrder: the scans an order-insensitive aggregate
// starts over its first step read in any order; every other scan keeps its
// order: a plain SELECT, array_agg and string_agg (with an ORDER BY of
// their own too, since its ties keep arrival order), a join's later
// step, a LIMITed derived table, and a primary-key scan, which needs
// none.
func TestN153AggregateScanOrder(t *testing.T) {
	d := n153DB(t)
	cases := []struct {
		q    string
		want []string
	}{
		{`select count(*) from t where a = 0`, []string{"t/t_a/any"}},
		{`select sum(v), avg(v), min(v), max(v), bool_and(v >= 0), bit_or(v), count(distinct v) from t where a = 0`, []string{"t/t_a/any"}},
		{`select sum(f) from t where k between 100 and 1500`, []string{"t/t_k/any"}},
		{`select a, count(*) from t where k < 1000 group by a`, []string{"t/t_k/any"}},
		{`select count(*) filter (where v > 100) from t where a = 0`, []string{"t/t_a/any"}},
		{`select count(*) from t where a in (0, 2)`, []string{"t/t_a/any", "t/t_a/any"}},
		// A scalar subquery's lone aggregate takes it too (runScalarSub
		// folds it itself), unless it keeps its inputs' order.
		{`select (select count(*) from t where a = 0)`, []string{"t/t_a/any"}},
		{`select (select max(v) from t where k < 1000)`, []string{"t/t_k/any"}},
		{`select (select array_agg(v) from t where a = 0)`, []string{"t/t_a/ord"}},
		// Not an aggregate, or an order-sensitive one.
		{`select v from t where a = 0`, []string{"t/t_a/ord"}},
		{`select array_agg(v) from t where a = 0`, []string{"t/t_a/ord"}},
		{`select string_agg(v::text, ',') from t where a = 0`, []string{"t/t_a/ord"}},
		{`select string_agg(v::text, ',' order by a) from t where a = 0`, []string{"t/t_a/ord"}},
		{`select count(*), array_agg(v) from t where a = 0`, []string{"t/t_a/ord"}},
		// The primary key: no index, nothing to batch.
		{`select count(*) from t where id >= 100`, []string{"t/pk/ord"}},
		// A condition written on an expression bounds no index, so it
		// filters a full scan: docs/gotchas.md offers it for a condition
		// known to match most rows.
		{`select count(*) from t where a + 0 = 0`, []string{"t/pk/ord"}},
		// A LIMITed derived table keeps its scan's order: which rows the
		// LIMIT keeps depends on it.
		{`select count(*) from (select v from t where a = 0 limit 5) s`, []string{"t/t_a/ord"}},
	}
	for _, c := range cases {
		if got := scanModes(t, d, c.q); !reflect.DeepEqual(got, c.want) {
			t.Errorf("%s:\n got %v\nwant %v", c.q, got, c.want)
		}
	}
	// A join: the first step's scan may take any order, the inner
	// step's per-row probes keep theirs.
	got := scanModes(t, d, `select count(*) from t join u on u.tid = t.k where t.a = 0`)
	if len(got) < 2 || got[0] != "t/t_a/any" {
		t.Fatalf("join: first scan %v, want t/t_a/any", got)
	}
	for _, s := range got[1:] {
		if s != "u/u_tid/ord" {
			t.Fatalf("join: inner scan %s, want u/u_tid/ord", s)
		}
	}
}

// TestN153AggregateAnswers: an aggregate over an any-order index scan
// answers as it does over a full scan, which reads the same rows in key
// order. a + 0 and k + 0 keep the predicate out of the index. The
// ranges hold from a few rows (inside the scan's in-order lead) to most
// of the table (batched), with equalities whose pks arrive sorted and
// ranges whose pks arrive scattered.
func TestN153AggregateAnswers(t *testing.T) {
	d := n153DB(t)
	for _, where := range []string{
		"a = 0", "a = 1", "a in (0, 2)", "a >= 1",
		"k between 100 and 1500", "k < 30", "k >= 0", "k > 5000",
	} {
		full := strings.NewReplacer("a ", "a + 0 ", "k ", "k + 0 ").Replace(where)
		for _, sel := range []string{
			"count(*), sum(v), min(v), max(v), avg(v), bool_or(v > 3000), bit_xor(v), count(distinct v % 7)",
			// Exact for these values: every f is an integer plus .1, and
			// the sums stay far inside float64's exact range of tenths.
			"round(sum(f)::numeric, 1)",
		} {
			for _, group := range []string{"", " group by v % 5 order by 1"} {
				q := "select " + sel + " from t where " + where + group
				fq := "select " + sel + " from t where " + full + group
				if group != "" {
					q = "select v % 5, " + sel + " from t where " + where + group
					fq = "select v % 5, " + sel + " from t where " + full + group
				}
				got, want := exec(t, d, q).Rows, exec(t, d, fq).Rows
				if !reflect.DeepEqual(got, want) {
					t.Fatalf("%s:\n got %v\nwant %v (%s)", q, got, want, fq)
				}
			}
		}
		// The scalar subquery's lone aggregate.
		for _, agg := range []string{"count(*)", "sum(v)", "min(k)", "max(v)", "avg(v)"} {
			q := "select (select " + agg + " from t where " + where + ")"
			fq := "select (select " + agg + " from t where " + full + ")"
			got, want := exec(t, d, q).Rows, exec(t, d, fq).Rows
			if !reflect.DeepEqual(got, want) {
				t.Fatalf("%s:\n got %v\nwant %v (%s)", q, got, want, fq)
			}
		}
	}
}

// TestN153OrderFreeAggregates makes every aggregate bytdb parses take a
// side: orderFree lists the order-free ones, and a call it leaves out
// reads its rows in order. An aggregate added to aggNames fails here
// until it is listed in orderFree or in keepsOrder below, whichever it
// is.
func TestN153OrderFreeAggregates(t *testing.T) {
	keepsOrder := map[AggFunc]bool{AggStringAgg: true, AggArrayAgg: true}
	for name, f := range aggNames {
		if f.orderFree() == keepsOrder[f] {
			t.Errorf("%s: orderFree %v, keepsOrder %v: list it in exactly one", name, f.orderFree(), keepsOrder[f])
		}
	}
	if AggNone.orderFree() {
		t.Errorf("AggNone is order-free")
	}
}
