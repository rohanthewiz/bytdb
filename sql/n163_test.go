package sql

// N-163: the reduced subquery runners that collect a whole value set,
// IN / ANY / ALL (runSubColumn) and ARRAY(SELECT ...) (runArraySub), set
// their plan's column analysis (readSubColumnsOf), so a first scan its
// index covers reads index entries alone (coveredFirst), as a SELECT's
// does since N-160. These pin which scans take the path, that every
// answer is the one read with whole rows, and that under SERIALIZABLE a
// covered subquery claims its index range, not its rows.

import (
	"errors"
	"reflect"
	"strings"
	"testing"

	"github.com/rohanthewiz/bytdb"
)

// n163DB is n158DB's c (indexes c_a, c_k, c_sd on s desc, c_u unique,
// c_ak on (a, k); v in none) plus w, a small table of its own that the
// subqueries' outer queries and writes read.
func n163DB(t *testing.T) *DB {
	t.Helper()
	d := n158DB(t)
	exec(t, d, `create table w (id int primary key, k int, n int)`)
	exec(t, d, `insert into w select i, i * 3, i % 4 from generate_series(0, 59) as i`)
	return d
}

// TestN163SubquerySetScanModes: the scans each statement starts ("only"
// a covered scan, "ord" a row-fetching one; see scanModes).
func TestN163SubquerySetScanModes(t *testing.T) {
	d := n163DB(t)
	cases := []struct {
		q    string
		want []string
	}{
		// Uncorrelated: the set is read once per statement.
		{`select 5 in (select k from c where k < 50)`, []string{"c/c_k/only"}},
		{`select 5 = any (select k from c where k between 3 and 9)`, []string{"c/c_k/only"}},
		{`select 5 < all (select id from c where a = 1)`, []string{"c/c_a/only"}},
		{`select 5 not in (select u from c where u > 2990)`, []string{"c/c_u/only"}},
		{`select array(select k from c where k < 10)`, []string{"c/c_k/only"}},
		{`select array(select distinct a from c where a > 0)`, []string{"c/c_a/only"}},
		{`select count(*) from w where k in (select k from c where k < 100)`, []string{"w/pk/ord", "c/c_k/only"}},
		// The outer query's column in the item: c2's scan decodes only
		// a (its WHERE), which c_a holds.
		{`select id from w where id < 2 and 5 in (select w.k from c c2 where c2.a = 1)`,
			[]string{"w/pk/ord", "c/c_a/only", "c/c_a/only"}},
		// Correlated: once per outer row, each covered.
		{`select id from w where id < 3 and k in (select c.k from c where c.a = w.n and c.k < 100)`,
			[]string{"w/pk/ord", "c/c_ak/only", "c/c_ak/only", "c/c_ak/only"}},
		{`select id, array(select c.id from c where c.k = w.k) from w where id < 2`,
			[]string{"w/pk/ord", "c/c_k/only", "c/c_k/only"}},
		// Not covered: a column outside the index (v; c_a lacks k); an
		// equality on a unique index (one row: uniqueLookup).
		{`select 5 in (select v from c where k < 50)`, []string{"c/c_k/ord"}},
		{`select 5 = any (select k from c where a = 1)`, []string{"c/c_a/ord"}},
		{`select 5 in (select u from c where u = 2900)`, []string{"c/c_u/ord"}},
		// FOR UPDATE, the subquery's own, or its statement's (DB.lockRows
		// reaches the subquery's run; conservative, since Postgres locks
		// no subquery row there).
		{`select id from w where id < 1 and k in (select k from c where k < 50 for update)`, []string{"w/pk/ord", "c/c_k/ord"}},
		{`select id from w where id < 1 and k in (select k from c where k < 50) for update`, []string{"w/pk/ord", "c/c_k/ord"}},
		// EXISTS and a non-aggregate scalar subquery read one row: they
		// still fetch it.
		{`select exists (select 1 from c where k < 50)`, []string{"c/c_k/ord"}},
		{`select (select id from c where k = 7)`, []string{"c/c_k/ord"}},
		// A write's WHERE: the subquery is a plain read. Last, since it
		// removes w's rows 0 and 1.
		{`delete from w where id < 3 and k in (select k from c where k < 5)`, []string{"w/pk/ord", "c/c_k/only"}},
	}
	for _, c := range cases {
		if got := scanModes(t, d, c.q); !reflect.DeepEqual(got, c.want) {
			t.Errorf("%s:\n got %v\nwant %v", c.q, got, c.want)
		}
	}
	// Off, the set runners fetch like every SELECT.
	setCoverSelects(t, false)
	if got := scanModes(t, d, `select array(select k from c where k < 10)`); !reflect.DeepEqual(got, []string{"c/c_k/ord"}) {
		t.Errorf("coverSelects off: %v", got)
	}
}

// TestN163SubquerySetAnswers: each statement answers as it does with no
// column masks at all (whole rows; no scan is covered) and with the
// covered path off; a write's effect too.
func TestN163SubquerySetAnswers(t *testing.T) {
	d := n163DB(t)
	for _, q := range []string{
		`select 5 in (select k from c where k < 50), 5000 in (select k from c where k < 50)`,
		`select 5 = any (select k from c where k between 3 and 9), 5 < all (select id from c where a = 1)`,
		// NULLs in the set: c_u holds a NULL u for every fifth id.
		`select 7 not in (select u from c where u > 2990), 7 not in (select u from c where u is null and id < 50)`,
		`select array(select u from c where u > 2950)`,
		`select array(select k from c where k < 10), array(select k from c where k >= 1490)`,
		`select array(select id from c where a = 2 and k > 700)`,
		`select array(select distinct a from c where a > 0)`,
		`select array(select s from c where s > 's-1490')`,
		`select count(*) from w where k in (select k from c where k < 100)`,
		`select id from w where id < 4 and 3 in (select w.k from c c2 where c2.a = 1) order by id`,
		`select id from w where k in (select c.k from c where c.a = w.n and c.k < 100) order by id`,
		`select id, array(select c.id from c where c.k = w.k) from w where id < 8 order by id`,
		`select id, w.k = any (select c.k from c where c.a = w.n) from w where id < 12 order by id`,
	} {
		got := exec(t, d, q)
		was := useColumnMasks
		useColumnMasks = false
		whole := exec(t, d, q)
		useColumnMasks = was
		setCoverSelects(t, false)
		fetched := exec(t, d, q)
		setCoverSelects(t, true)
		if len(got.Rows) == 0 || !reflect.DeepEqual(got.Rows, whole.Rows) || !reflect.DeepEqual(got.Rows, fetched.Rows) {
			t.Errorf("%s\n  got     %v\n  whole   %v\n  fetched %v", q, got.Rows, whole.Rows, fetched.Rows)
		}
	}
	// A write whose WHERE holds a covered IN: the rows it removes.
	exec(t, d, `delete from w where k in (select k from c where k < 30)`)
	if got := exec(t, d, `select count(*), min(id) from w`); !reflect.DeepEqual(got.Rows, [][]any{{int64(50), int64(10)}}) {
		t.Errorf("delete with a covered IN left %v; want [[50 10]]", got.Rows)
	}
}

// TestN163CoveredSubquerySerializable: under SERIALIZABLE, a covered
// subquery set claims its index range and not its rows, so a concurrent
// update of a column outside the index (v) changed nothing it read and
// its block commits; read fetching its rows (coverSelects off), it
// conflicts on a row it read.
func TestN163CoveredSubquerySerializable(t *testing.T) {
	for _, c := range []struct {
		name     string
		read     string
		off      bool
		conflict bool
	}{
		{"covered IN", `select 15 in (select k from c where k between 10 and 20)`, false, false},
		{"covered ARRAY", `select array(select k from c where k between 10 and 20)`, false, false},
		{"row-fetching IN", `select 15 in (select k from c where k between 10 and 20)`, true, true},
	} {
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
			sessExec(t, a, `begin isolation level serializable`)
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

// TestN163ExplainUnchanged: EXPLAIN draws a subquery inline, so the
// outer plan is what it was; the outer scan's label is its own.
func TestN163ExplainUnchanged(t *testing.T) {
	d := n163DB(t)
	got := strings.Join(explainLines(t, d, `explain select id from w where k in (select k from c where k < 100)`), "\n")
	if !strings.HasPrefix(got, "Seq Scan on w") {
		t.Errorf("plan:\n%s", got)
	}
}
