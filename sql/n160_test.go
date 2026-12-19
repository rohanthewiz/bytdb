package sql

// N-160: more consumers for index-only scans. A SELECT whose first scan
// reads only columns its index's entries hold (the indexed columns and
// the primary key) runs it as an ordered index-only scan
// (runJoinCovered over bytdb.Txn.ScanCovered), and a scalar subquery's
// lone aggregate now has column masks, so its any-order scan can be
// covered too (N-158's path). These pin which scans take the path, that
// every answer, in order, is the row-fetching scan's, and, under
// SERIALIZABLE, that a covered read claims only its index range while
// FOR UPDATE still claims its rows.

import (
	"errors"
	"reflect"
	"testing"

	"github.com/rohanthewiz/bytdb"
)

// setCoverSelects sets coverSelects for one test.
func setCoverSelects(t *testing.T, on bool) {
	t.Helper()
	was := coverSelects
	coverSelects = on
	t.Cleanup(func() { coverSelects = was })
}

// TestN160CoveredScanModes: the scans each statement starts, over
// n158DB's c (indexes c_a, c_k, c_sd on s desc, c_u unique, c_ak on
// (a, k); v in none). "only" is a covered ordered scan, "any" an
// any-order one (whose coverage the engine decides), "ord" the ordered
// row-fetching scan. A point get starts no scan.
func TestN160CoveredScanModes(t *testing.T) {
	d := n158DB(t)
	cases := []struct {
		q    string
		want []string
	}{
		// The item's own example, and its shapes: reverse, an IN-list's
		// probes, a descending index, both entry forms of a unique one,
		// a composite one, a LIMIT, DISTINCT.
		{`select k from c where k between 100 and 200`, []string{"c/c_k/only"}},
		{`select id, k from c where k < 50 order by k desc`, []string{"c/c_k/only"}},
		{`select k from c where k in (5, 3, 9)`, []string{"c/c_k/only", "c/c_k/only", "c/c_k/only"}},
		{`select s from c where s > 's-1000' order by s desc limit 5`, []string{"c/c_sd/only"}},
		{`select u, id from c where u > 2900`, []string{"c/c_u/only"}},
		// An equality on a unique index reads one row at most, which
		// does not repay the covered path (uniqueLookup); an IN-list on
		// it reads one per key, many in all.
		{`select u, id from c where u = 2900`, []string{"c/c_u/ord"}},
		{`select u from c where u in (2900, 2950)`, []string{"c/c_u/only", "c/c_u/only"}},
		{`select a, k from c where a = 1 and k > 500`, []string{"c/c_ak/only"}},
		{`select distinct a from c where a >= 0`, []string{"c/c_a/only"}},
		// The executors besides the plain one that declare their
		// columns: an order-sensitive aggregate, a window, a derived
		// table, a scalar subquery the full executor runs (an
		// aggregate of an expression), and one runScalarSub folds
		// itself (a lone order-sensitive aggregate of a column).
		{`select string_agg(k::text, ',') from c where k < 5`, []string{"c/c_k/only"}},
		{`select k, row_number() over () from c where k < 5`, []string{"c/c_k/only"}},
		{`select count(*) from (select k from c where k < 50 limit 5) s`, []string{"c/c_k/only"}},
		{`select (select string_agg(k::text, ',') from c where k < 5)`, []string{"c/c_k/only"}},
		{`select (select array_agg(k) from c where k < 5)`, []string{"c/c_k/only"}},
		// A join's first step; its inner side is a point get here.
		{`select c1.k, c2.v from c c1 join c c2 on c2.id = c1.k where c1.k < 20`, []string{"c/c_k/only"}},
		// Not covered: a column outside the index, every column.
		{`select k, v from c where k < 10`, []string{"c/c_k/ord"}},
		{`select * from c where k < 10`, []string{"c/c_k/ord"}},
		// FOR UPDATE claims its rows, so it fetches them, a derived
		// table's too (DB.lockRows).
		{`select k from c where k < 10 for update`, []string{"c/c_k/ord"}},
		{`select * from (select k from c where k < 10) s for update`, []string{"c/c_k/ord"}},
		// The primary key has no entries to read instead.
		{`select id from c where id < 10`, []string{"c/pk/ord"}},
		// The reduced subquery runners declare no columns.
		{`select exists (select 1 from c where k = 5)`, []string{"c/c_k/ord"}},
		// An order-free aggregate keeps its any-order scan.
		{`select count(*) from c where k < 5`, []string{"c/c_k/any"}},
		{`select (select count(*) from c where a = 1)`, []string{"c/c_a/any"}},
	}
	for _, c := range cases {
		if got := scanModes(t, d, c.q); !reflect.DeepEqual(got, c.want) {
			t.Errorf("%s:\n got %v\nwant %v", c.q, got, c.want)
		}
	}
	// A table the index holds whole needs no mask: select * is covered.
	exec(t, d, `create table w (id int primary key, k int)`)
	exec(t, d, `create index w_k on w (k)`)
	exec(t, d, `insert into w select id, k from c`)
	if got := scanModes(t, d, `select * from w where k < 10`); !reflect.DeepEqual(got, []string{"w/w_k/only"}) {
		t.Errorf("select * over an index holding the table: %v", got)
	}
	// A view a FOR UPDATE reads fetches its rows; read plainly, it is
	// covered.
	exec(t, d, `create view vk as select k from c where k < 10`)
	if got := scanModes(t, d, `select * from vk for update`); !reflect.DeepEqual(got, []string{"c/c_k/ord"}) {
		t.Errorf("a view under FOR UPDATE: %v", got)
	}
	if got := scanModes(t, d, `select * from vk`); !reflect.DeepEqual(got, []string{"c/c_k/only"}) {
		t.Errorf("a view: %v", got)
	}
	// Off, every plain SELECT fetches.
	setCoverSelects(t, false)
	if got := scanModes(t, d, `select k from c where k between 100 and 200`); !reflect.DeepEqual(got, []string{"c/c_k/ord"}) {
		t.Errorf("coverSelects off: %v", got)
	}
}

// TestN160CoveredAnswers: each covered SELECT answers, row for row and
// in the same order, as its row-fetching twin does (coverSelects off,
// the same plan), and the twin as a full scan does (+ 0 keeps the
// predicate out of the index); the scalar subqueries answer as they do
// with no column masks at all.
func TestN160CoveredAnswers(t *testing.T) {
	d := n158DB(t)
	for _, c := range []struct{ q, full string }{
		{`select k from c where k between 100 and 200`,
			`select k from c where k + 0 between 100 and 200 order by k`},
		{`select id, k from c where k < 50 order by k desc`,
			`select id, k from c where k + 0 < 50 order by k desc`},
		{`select k, id from c where k in (5, 3, 9, 1400) order by k desc`,
			`select k, id from c where k + 0 in (5, 3, 9, 1400) order by k desc`},
		{`select s from c where s > 's-1000' order by s desc limit 5`,
			`select s from c where s || '' > 's-1000' order by s desc limit 5`},
		{`select u, id from c where u > 2900`, `select u, id from c where u + 0 > 2900 order by u`},
		{`select id, u from c where u is null and id < 100 order by id`,
			`select id, u from c where (u + 0) is null and id < 100 order by id`},
		{`select a, k, id from c where a = 1 and k > 500`,
			`select a, k, id from c where a + 0 = 1 and k + 0 > 500 order by a, k, id`},
		{`select k from c where k >= 1490 order by k desc limit 3 offset 1`,
			`select k from c where k + 0 >= 1490 order by k desc limit 3 offset 1`},
		{`select distinct a from c where a >= 0`, `select distinct a from c where a + 0 >= 0 order by a`},
		{`select c1.k, c2.v from c c1 join c c2 on c2.id = c1.k where c1.k < 20`,
			`select c1.k, c2.v from c c1 join c c2 on c2.id = c1.k where c1.k + 0 < 20 order by c1.k`},
		{`select k, row_number() over (order by k) from c where k < 10`,
			`select k, row_number() over (order by k) from c where k + 0 < 10 order by k`},
		{`select string_agg(k::text, ',') from c where k < 25`,
			`select string_agg(k::text, ',' order by k) from c where k + 0 < 25`},
	} {
		got := exec(t, d, c.q)
		setCoverSelects(t, false)
		twin := exec(t, d, c.q)
		setCoverSelects(t, true)
		full := exec(t, d, c.full)
		if len(got.Rows) == 0 || !reflect.DeepEqual(got.Rows, twin.Rows) || !reflect.DeepEqual(got.Rows, full.Rows) {
			t.Errorf("%s\n  got  %v\n  twin %v\n  full %v", c.q, got.Rows, twin.Rows, full.Rows)
		}
	}
	// The scalar subqueries, against no column masks (whole rows: no
	// scan is covered), correlated too: c_ak holds (a, k) for the
	// inner count.
	for _, q := range []string{
		`select (select count(*) from c where a = 1), (select max(k) from c where k < 700)`,
		`select (select string_agg(k::text, ',') from c where k < 25)`,
		`select (select array_agg(k) from c where k < 25), (select array_agg(id) from c where a = 2 and k < 300)`,
		`select id, (select count(*) from c c2 where c2.a = c.a and c2.k < c.k) from c where id < 40 order by id`,
	} {
		got := exec(t, d, q)
		was := useColumnMasks
		useColumnMasks = false
		want := exec(t, d, q)
		useColumnMasks = was
		if len(got.Rows) == 0 || !reflect.DeepEqual(got.Rows, want.Rows) {
			t.Errorf("%s\n  got  %v\n  no masks %v", q, got.Rows, want.Rows)
		}
	}
}

// TestN160CoveredSerializable: under SERIALIZABLE, a covered read claims
// its index range and not its rows, so a concurrent update of a column
// outside the index (v) changed nothing it read and its block commits:
// a plain SELECT (runJoinCovered) and a scalar subquery's count, newly
// masked. The same SELECT fetching its rows (coverSelects off) conflicts
// on the row it read, and so does SELECT ... FOR UPDATE, whose promise
// is the row's, in a block that FOR UPDATE alone upgrades, over its own
// FROM or a derived table's.
func TestN160CoveredSerializable(t *testing.T) {
	cases := []struct {
		name     string
		begin    string
		read     string
		off      bool // coverSelects off
		conflict bool
	}{
		{"covered select", `begin isolation level serializable`, `select k from c where k between 10 and 20`, false, false},
		{"row-fetching select", `begin isolation level serializable`, `select k from c where k between 10 and 20`, true, true},
		{"scalar subquery count", `begin isolation level serializable`, `select (select count(*) from c where k between 10 and 20)`, false, false},
		{"for update", `begin`, `select k from c where k between 10 and 20 for update`, false, true},
		{"for update of a derived table", `begin`, `select * from (select k from c where k between 10 and 20) s for update`, false, true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			d := openOCC(t)
			exec(t, d, `create table c (id int primary key, k int, v int)`)
			exec(t, d, `create index c_k on c (k)`)
			exec(t, d, `create table log (id int primary key)`)
			exec(t, d, `insert into c select i, i, 0 from generate_series(0, 99) as i`)
			if c.off {
				setCoverSelects(t, false)
			}
			a := d.NewSession()
			defer a.Close()
			sessExec(t, a, c.begin)
			if res := sessExec(t, a, c.read); len(res.Rows) == 0 {
				t.Fatalf("%s: no rows", c.read)
			}
			sessExec(t, a, `insert into log values (1)`) // a write, so the commit validates
			exec(t, d, `update c set v = 99 where id = 15`)
			_, err := a.Exec(`commit`)
			if c.conflict && !errors.Is(err, bytdb.ErrTxConflict) {
				t.Fatalf("commit: %v; want ErrTxConflict", err)
			}
			if !c.conflict && err != nil {
				t.Fatalf("commit: %v; want no conflict", err)
			}
		})
	}
}
