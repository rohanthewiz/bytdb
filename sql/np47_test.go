package sql

// NP-47: executor streaming, foreign-key fast paths, and the prepared
// point select's allocations. None of it changes an answer, so each part
// is held to the path it replaced, run on a twin database through a test
// switch, or to an independent statement of the same fact:
//
//	FK probes        fkPlanOnce=false (plan per probe, scan, DELETE's
//	                 parent re-check kept) on a twin, over a random
//	                 workload; fkLookup against fkRowExists per tuple
//	DISTINCT         streamDistinct=false (collect all, dedupRows)
//	UNION ALL LIMIT  unionArmLimits=false (every arm whole)
//	LIMIT 0          the same query under LIMIT 1 for names and types
//	grouped top-N    the same query with no LIMIT, sliced
//	top-N growth     put reports growth exactly n times
//	UPDATE arena     lendRows=false (scan rows handed over, no arena)
//	binds            a map, over random set/get sequences
//	conjuncts        the recursive form appendConjuncts replaced

import (
	"fmt"
	"math/rand/v2"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/rohanthewiz/bytdb"
	"github.com/rohanthewiz/serr"
)

// --- 1. foreign keys ---

// np47FKSchema covers every shape a probe can take: a primary-key parent
// (Txn.Exists), a single-column and a composite unique parent (rebound
// index scans), a unique key that contains the primary key (a point get
// that must still check the other column), cascades into a NO ACTION
// grandchild, a self-referencing cascade, and citext and numeric keys.
var np47FKSchema = []string{
	`create table p (id int primary key, code text unique, a int, b int, v int, unique (a, b))`,
	`create table p2 (id int primary key, x int, unique (id, x))`,
	`create table c1 (id int primary key, pid int references p(id))`,
	`create table c2 (id int primary key, pcode text references p(code) on delete cascade)`,
	`create table c3 (id int primary key, pa int, pb int, foreign key (pa, pb) references p(a, b))`,
	`create table c4 (id int primary key, pid int, px int, foreign key (pid, px) references p2(id, x))`,
	`create table gc (id int primary key, c2id int references c2(id))`,
	`create table node (id int primary key, parent int references node(id) on delete cascade)`,
	`create table ci (k citext primary key)`,
	`create table cic (id int primary key, k citext references ci(k))`,
	`create table nu (k numeric primary key)`,
	`create table nuc (id int primary key, k numeric references nu(k))`,
}

// np47FKWorkload generates n statements over np47FKSchema: inserts that
// reference present, absent and NULL keys, parent key updates (shifts,
// rotations, NULLs), deletes that cascade or are refused, and upserts that
// move keys. About a third of them fail, which is the point: the twin
// must fail the same way, with the same message.
func np47FKWorkload(seed uint64, n int) []string {
	r := rand.New(rand.NewPCG(seed, 47))
	key := func() string {
		if r.IntN(8) == 0 {
			return "null"
		}
		return fmt.Sprint(r.IntN(24))
	}
	code := func() string {
		if r.IntN(8) == 0 {
			return "null"
		}
		return fmt.Sprintf("'k%d'", r.IntN(24))
	}
	out := []string{}
	// Parents first, so most references can succeed.
	for i := range 16 {
		out = append(out, fmt.Sprintf(`insert into p values (%d, 'k%d', %d, %d, 0)`, i, i, i%4, i/4))
		out = append(out, fmt.Sprintf(`insert into p2 values (%d, %d)`, i, i%3))
		out = append(out, fmt.Sprintf(`insert into ci values ('K%d')`, i))
		out = append(out, fmt.Sprintf(`insert into nu values (%d.50)`, i))
	}
	nextID := 1000
	id := func() int { nextID++; return nextID }
	for range n {
		switch r.IntN(16) {
		case 0, 1: // multi-row child insert, one bad row now and then
			var vals []string
			for range 1 + r.IntN(6) {
				vals = append(vals, fmt.Sprintf("(%d, %s)", id(), key()))
			}
			out = append(out, `insert into c1 values `+strings.Join(vals, ", "))
		case 2:
			out = append(out, fmt.Sprintf(`insert into c2 values (%d, %s), (%d, %s)`, id(), code(), id(), code()))
		case 3:
			out = append(out, fmt.Sprintf(`insert into c3 values (%d, %s, %s)`, id(), key(), key()))
		case 4:
			// (id, x) must match a p2 row on both: x is often wrong.
			out = append(out, fmt.Sprintf(`insert into c4 values (%d, %s, %d)`, id(), key(), r.IntN(4)))
		case 5:
			out = append(out, fmt.Sprintf(`insert into gc values (%d, %d)`, id(), 1000+r.IntN(nextID-999)))
		case 6: // a node whose parent may arrive in the same statement
			a, b := id(), id()
			out = append(out, fmt.Sprintf(`insert into node values (%d, %d), (%d, %s)`, a, b, b, key()))
		case 7:
			out = append(out, fmt.Sprintf(`insert into cic values (%d, 'k%d')`, id(), r.IntN(20)))
			out = append(out, fmt.Sprintf(`insert into nuc values (%d, %d.5)`, id(), r.IntN(20)))
		case 8: // parent key shift: refused while referenced
			out = append(out, fmt.Sprintf(`update p set id = id + 100 where id = %d`, r.IntN(24)))
		case 9: // a rotates out, b takes its key: a's key is back by the end
			a := r.IntN(16)
			b := a + 1 + r.IntN(8)
			out = append(out, fmt.Sprintf(`update p set id = case id when %d then %d when %d then %d end where id in (%d, %d)`,
				a, 500+r.IntN(100), b, a, a, b))
		case 10:
			out = append(out, fmt.Sprintf(`update p set code = %s where id = %d`, code(), r.IntN(24)))
			out = append(out, fmt.Sprintf(`update p set a = a + 1 where id = %d`, r.IntN(24)))
		case 11:
			out = append(out, fmt.Sprintf(`update p2 set x = x + 1 where id = %d`, r.IntN(24)))
		case 12: // cascade into c2 and on into gc, or refused by c1/c3
			out = append(out, fmt.Sprintf(`delete from p where id = %d`, r.IntN(24)))
		case 13:
			out = append(out, fmt.Sprintf(`delete from node where id = %d`, 1000+r.IntN(nextID-999)))
			out = append(out, fmt.Sprintf(`delete from c2 where id %% 3 = %d`, r.IntN(3)))
		case 14: // an upsert that moves a referenced key
			k := r.IntN(24)
			out = append(out, fmt.Sprintf(`insert into p values (%d, 'n%d', 9, %d, 0) on conflict (id) do update set id = excluded.id + 200`, k, k, k))
		case 15:
			out = append(out, fmt.Sprintf(`update c1 set pid = %s where id %% 4 = %d`, key(), r.IntN(4)))
			out = append(out, fmt.Sprintf(`delete from ci where k = 'k%d'`, r.IntN(20)))
			out = append(out, fmt.Sprintf(`delete from nu where k = %d.5`, r.IntN(20)))
		}
	}
	return out
}

// np47Run executes statements on a fresh database and records each
// outcome, then every table's final rows.
func np47Run(t *testing.T, schema, stmts []string, tables []string) []string {
	t.Helper()
	d := openDB(t)
	for _, q := range schema {
		exec(t, d, q)
	}
	var out []string
	for _, q := range stmts {
		res, err := d.Exec(q)
		if err != nil {
			// The fields carry the detail (the violating key) and the
			// table and constraint a client is told: all must match.
			out = append(out, fmt.Sprintf("ERR %s %q", err.Error(), serr.SErrFromErr(err).UserFields()))
			continue
		}
		out = append(out, fmt.Sprintf("%v %d", res.Rows, res.RowsAffected))
	}
	for _, tb := range tables {
		res := exec(t, d, `select * from `+tb+` order by 1`)
		out = append(out, fmt.Sprintf("%s: %v", tb, res.Rows))
	}
	return out
}

// TestNP47FKMatchesPerRow: a random workload of child inserts and
// updates, parent key changes, cascades and upserts gives the same
// outcome, statement by statement, with the per-statement probes on and
// off, and leaves the same rows.
func TestNP47FKMatchesPerRow(t *testing.T) {
	tables := []string{"p", "p2", "c1", "c2", "c3", "c4", "gc", "node", "ci", "cic", "nu", "nuc"}
	for seed := range uint64(4) {
		stmts := np47FKWorkload(seed, 250)
		once := np47Run(t, np47FKSchema, stmts, tables)
		fkPlanOnce = false
		perRow := np47Run(t, np47FKSchema, stmts, tables)
		fkPlanOnce = true
		nerr := 0
		for i := range once {
			if once[i] != perRow[i] {
				q := "(final rows)"
				if i < len(stmts) {
					q = stmts[i]
				}
				t.Errorf("seed %d: %s\n once:    %s\n per row: %s", seed, q, once[i], perRow[i])
			}
			if strings.HasPrefix(once[i], "ERR ") {
				nerr++
			}
		}
		// The workload must exercise both outcomes, or it proves little.
		if nerr < len(stmts)/10 || nerr > len(stmts)*2/3 {
			t.Errorf("seed %d: %d of %d statements failed", seed, nerr, len(stmts))
		}
	}
}

// TestNP47FKLookupMatchesRowExists: an fkLookup, probed with many
// tuples in a row, answers each as the one-shot fkRowExists does, and
// asks Txn.Exists only for an exact primary-key equality.
func TestNP47FKLookupMatchesRowExists(t *testing.T) {
	d := openDB(t)
	for _, q := range np47FKSchema {
		exec(t, d, q)
	}
	for _, q := range []string{
		`insert into p values (1, 'k1', 0, 0, 0), (2, 'k2', 0, 1, 0), (3, 'k3', 1, 0, 0), (4, null, null, 2, 0)`,
		`insert into p2 values (1, 10), (2, 20), (3, null)`,
		`insert into ci values ('Ab'), ('cd')`,
		`insert into nu values (1.5), (2.50)`,
	} {
		exec(t, d, q)
	}
	type probe struct {
		table  string
		cols   []string
		exists bool
		tuples [][]any
	}
	probes := []probe{
		{"p", []string{"id"}, true, [][]any{{int64(1)}, {int64(9)}, {int64(4)}, {int64(0)}, {int64(2)}}},
		{"p", []string{"code"}, false, [][]any{{"k1"}, {"k9"}, {"k3"}, {"K1"}}},
		{"p", []string{"a", "b"}, false, [][]any{{int64(0), int64(1)}, {int64(1), int64(1)}, {int64(1), int64(0)}, {int64(0), int64(0)}}},
		// Contains the primary key: a get on id, and x still checked.
		{"p2", []string{"id", "x"}, false, [][]any{{int64(1), int64(10)}, {int64(1), int64(11)}, {int64(2), int64(20)}, {int64(3), int64(0)}}},
		{"p2", []string{"id"}, true, [][]any{{int64(3)}, {int64(5)}}},
		{"ci", []string{"k"}, true, [][]any{{bytdb.CIText("ab")}, {bytdb.CIText("AB")}, {bytdb.CIText("CD")}, {bytdb.CIText("x")}}},
		{"nu", []string{"k"}, true, [][]any{{np47Dec(t, "1.50")}, {np47Dec(t, "2.5")}, {np47Dec(t, "3")}}},
	}
	err := d.e.ReadTxn(func(tx *bytdb.Txn) error {
		for _, p := range probes {
			desc := tx.TableShared(p.table)
			l := d.newFKLookup(tx, p.table, desc, p.cols)
			for round := range 2 { // the second round runs on the kept plan
				for _, tup := range p.tuples {
					got, err := l.has(tx, tup)
					if err != nil {
						return err
					}
					want, err := d.fkRowExists(tx, p.table, p.cols, tup)
					if err != nil {
						return err
					}
					if got != want {
						t.Errorf("%s%v = %v (round %d): got %v, want %v", p.table, p.cols, tup, round, got, want)
					}
				}
			}
			if l.exists != p.exists {
				t.Errorf("%s%v: exists = %v, want %v", p.table, p.cols, l.exists, p.exists)
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

func np47Dec(t *testing.T, s string) bytdb.Decimal {
	t.Helper()
	v, err := bytdb.ParseDecimal(s)
	if err != nil {
		t.Fatal(err)
	}
	return v
}

// TestNP47FKErrorsNameTheRow: the violation reported is the first one in
// row order, with the failing row's key, as the per-row check reported
// it, for both sides.
func TestNP47FKErrorsNameTheRow(t *testing.T) {
	d := openDB(t)
	for _, q := range np47FKSchema {
		exec(t, d, q)
	}
	exec(t, d, `insert into p values (1, 'k1', 0, 0, 0), (2, 'k2', 0, 1, 0)`)
	wantDetail := func(q, want string) {
		t.Helper()
		_, err := d.Exec(q)
		if err == nil {
			t.Fatalf("%s: no error", q)
		}
		flds := serr.SErrFromErr(err).UserFields()
		got := ""
		for i := 0; i+1 < len(flds); i += 2 {
			if flds[i] == "detail" {
				got = flds[i+1]
			}
		}
		if got != want {
			t.Fatalf("%s\n detail %q\n want   %q", q, got, want)
		}
	}
	wantDetail(`insert into c1 values (10, 1), (11, 7), (12, 8)`, `Key (pid)=(7) is not present in table "p".`)
	wantDetail(`insert into c3 values (10, 0, 0), (11, 5, 5), (12, 6, 6)`, `Key (pa, pb)=(5, 5) is not present in table "p".`)
	exec(t, d, `insert into c1 values (10, 1), (11, 2)`)
	wantDetail(`update p set id = id + 10`, `Key (id)=(1) is still referenced from table "c1".`)
	wantDetail(`delete from p where id = 2`, `Key (id)=(2) is still referenced from table "c1".`)
}

// TestNP47FKExpectedOutcomes pins outcomes the twin comparison cannot
// see, because both twins share the code: a rotation of referenced
// keys passes (the parent re-check finds every old key again), a child with
// two foreign keys checks each against its own parent, and a change to
// any referenced column, not only the first one resolved, is re-checked.
func TestNP47FKExpectedOutcomes(t *testing.T) {
	d := openDB(t)
	for _, q := range np47FKSchema {
		exec(t, d, q)
	}
	exec(t, d, `create table c5 (id int primary key, pid int references p(id), p2id int references p2(id))`)
	exec(t, d, `insert into p values (1, 'k1', 0, 0, 0), (2, 'k2', 0, 1, 0), (3, 'k3', 1, 0, 0)`)
	exec(t, d, `insert into p2 values (1, 10), (2, 20)`)
	exec(t, d, `insert into c1 values (10, 1), (11, 2)`)
	exec(t, d, `insert into c2 values (20, 'k3')`)
	exec(t, d, `insert into c3 values (30, 0, 1)`)

	// 1 moves to 9, then 3 to 1: key 1 is back by the end of the
	// statement. (A direct swap fails on the primary key mid-statement,
	// in Postgres too.)
	exec(t, d, `update p set id = case id when 1 then 9 when 3 then 1 end where id in (1, 3)`)
	exec(t, d, `update p set id = 3 where id = 9`)
	// Each of c5's keys against its own parent.
	exec(t, d, `insert into c5 values (50, 1, 2), (51, null, 1), (52, 3, null)`)
	wantErr(t, d, `insert into c5 values (53, 1, 9)`, `"c5_p2id_fkey"`)
	wantErr(t, d, `insert into c5 values (54, 9, 1)`, `"c5_pid_fkey"`)
	// Keys present in one parent only: probing the other parent would
	// flip each answer.
	exec(t, d, `insert into p2 values (7, 70)`)
	exec(t, d, `insert into c5 values (55, 1, 7)`)                      // 7 is in p2, not in p
	wantErr(t, d, `insert into c5 values (56, 3, 3)`, `"c5_p2id_fkey"`) // 3 is in p, not in p2
	// p's referenced columns are id, code, a and b: a change to any one
	// that a child still uses is refused.
	wantErr(t, d, `update p set code = 'k9' where code = 'k3'`, `"c2_pcode_fkey"`)
	wantErr(t, d, `update p set b = 5 where code = 'k2'`, `"c3_pa_pb_fkey"`)
	exec(t, d, `update p set code = 'k8', b = 7 where code = 'k1'`) // nothing references k1 or (0, 0)
}

// TestNP47CascadeDeepTree: a self-referencing cascade 300 levels deep
// deletes every level through one prepared lookup, and a NO ACTION
// grandchild under a cascade still blocks the statement.
func TestNP47CascadeDeepTree(t *testing.T) {
	d := openDB(t)
	for _, q := range np47FKSchema {
		exec(t, d, q)
	}
	exec(t, d, `insert into node values (0, null)`)
	for i := 1; i <= 300; i++ {
		exec(t, d, fmt.Sprintf(`insert into node values (%d, %d)`, i, i-1))
	}
	if res := exec(t, d, `delete from node where id = 0`); res.RowsAffected != 1 {
		t.Fatalf("affected %d", res.RowsAffected)
	}
	if n := count(t, d, "node"); n != 0 {
		t.Fatalf("%d nodes left", n)
	}
	exec(t, d, `insert into p values (1, 'k1', 0, 0, 0)`)
	exec(t, d, `insert into c2 values (5, 'k1')`)
	exec(t, d, `insert into gc values (6, 5)`)
	wantErr(t, d, `delete from p where id = 1`, `violates foreign key constraint "gc_c2id_fkey" on table "gc"`)
	if n := count(t, d, "c2"); n != 1 {
		t.Fatalf("refused cascade left %d c2 rows", n)
	}
}

// --- 2. DISTINCT, UNION ALL, LIMIT 0 ---

func np47SelectDB(t *testing.T) *DB {
	t.Helper()
	d := openDB(t)
	exec(t, d, `create table sd (id int primary key, a int, b text, c float)`)
	exec(t, d, `create table se (id int primary key, a int)`)
	r := rand.New(rand.NewPCG(7, 47))
	var vals []string
	for i := range 300 {
		a := fmt.Sprint(r.IntN(7))
		if r.IntN(9) == 0 {
			a = "null"
		}
		b := fmt.Sprintf("'b%d'", r.IntN(4))
		if r.IntN(11) == 0 {
			b = "null"
		}
		vals = append(vals, fmt.Sprintf("(%d, %s, %s, %d.5)", i, a, b, r.IntN(3)))
	}
	exec(t, d, `insert into sd values `+strings.Join(vals, ", "))
	exec(t, d, `insert into se select id, a from sd where id % 3 = 0`)
	exec(t, d, `create sequence np47s`)
	return d
}

// np47Compare runs each query with a switch on and off and requires the
// same names, types and rows, in the same order.
func np47Compare(t *testing.T, d *DB, sw *bool, qs []string) {
	t.Helper()
	compared := 0
	for _, q := range qs {
		on, errOn := d.Exec(q)
		*sw = false
		off, errOff := d.Exec(q)
		*sw = true
		if errOff != nil && strings.Contains(errOff.Error(), `"*derived*`) {
			// N-145: a set operation nested in a UNION chain fails to
			// find its derived arm on the old path. The new one skips the
			// arm when the LIMIT is met before it, so it may answer.
			continue
		}
		compared++
		if (errOn == nil) != (errOff == nil) || (errOn != nil && errOn.Error() != errOff.Error()) {
			t.Errorf("%s\n on:  %v\n off: %v", q, errOn, errOff)
			continue
		}
		if errOn != nil {
			continue
		}
		if !reflect.DeepEqual(on.Cols, off.Cols) || !reflect.DeepEqual(on.Types, off.Types) ||
			!reflect.DeepEqual(on.Rows, off.Rows) {
			t.Errorf("%s\n on:  %v %v %v\n off: %v %v %v", q, on.Cols, on.Types, on.Rows, off.Cols, off.Types, off.Rows)
		}
	}
	if compared < len(qs)*3/4 {
		t.Errorf("only %d of %d queries compared", compared, len(qs))
	}
}

// TestNP47DistinctMatchesDedup: SELECT DISTINCT deduping as rows arrive
// returns what collecting everything and deduping returned, order
// included, over plain, expression, joined, set-returning and
// constant select lists, with and without ORDER BY, OFFSET and LIMIT.
func TestNP47DistinctMatchesDedup(t *testing.T) {
	d := np47SelectDB(t)
	lists := []string{"a", "b", "a, b", "a % 3, b", "c, 1", "upper(b), a is null",
		"sd.a, se.a", "generate_series(1, a % 3)", "b || 'x'", "*"}
	froms := []string{"sd", "sd join se on se.id = sd.id", "sd left join se on se.a = sd.a"}
	wheres := []string{"", " where a > 2", " where b is not null", " where id < 0"}
	tails := []string{"", " limit 3", " limit 5 offset 2", " offset 4", " limit 0", " limit 1 offset 1000",
		" order by 1", " order by 1 desc nulls first limit 4", " order by 1 limit 2 offset 1"}
	var qs []string
	r := rand.New(rand.NewPCG(1, 47))
	for range 400 {
		from := froms[r.IntN(len(froms))]
		list := lists[r.IntN(len(lists))]
		if from == "sd" && strings.Contains(list, "se.") {
			continue
		}
		if from != "sd" && list != "sd.a, se.a" && list != "*" {
			list = strings.ReplaceAll(list, "a", "sd.a")
			list = strings.ReplaceAll(list, "b", "sd.b")
			list = strings.ReplaceAll(list, "c", "sd.c")
			list = strings.ReplaceAll(list, "upper(sd.b)", "upper(sd.b)")
		}
		where := wheres[r.IntN(len(wheres))]
		if from != "sd" {
			where = strings.ReplaceAll(strings.ReplaceAll(strings.ReplaceAll(where, " a ", " sd.a "), " b ", " sd.b "), "id <", "sd.id <")
		}
		tail := tails[r.IntN(len(tails))]
		if list == "*" && strings.Contains(tail, "order") {
			tail = ""
		}
		qs = append(qs, "select distinct "+list+" from "+from+where+tail)
	}
	np47Compare(t, d, &streamDistinct, qs)
}

// TestNP47DistinctHoldsDistinctRows: the row cap now applies to the
// distinct rows held, not to every input row.
func TestNP47DistinctHoldsDistinctRows(t *testing.T) {
	d := np47SelectDB(t)
	d.e.SetMaxResultRows(50)
	defer d.e.SetMaxResultRows(0)
	res := exec(t, d, `select distinct a from sd order by a`)
	if len(res.Rows) != 8 { // 0..6 and NULL
		t.Fatalf("got %v", res.Rows)
	}
	streamDistinct = false
	_, err := d.Exec(`select distinct a from sd order by a`)
	streamDistinct = true
	if err == nil || !strings.Contains(err.Error(), "result row limit") {
		t.Fatalf("collecting all 300 rows under a cap of 50: %v", err)
	}
}

// TestNP47UnionAllMatchesWholeArms: UNION ALL chains under a LIMIT, with
// arms limited to what is still missing, return what running every arm
// whole returned: arms with their own LIMIT and OFFSET, DISTINCT,
// aggregate and ordered arms, and chains the rule must leave alone (an
// ORDER BY, a UNION or INTERSECT among the arms).
func TestNP47UnionAllMatchesWholeArms(t *testing.T) {
	d := np47SelectDB(t)
	arms := []string{
		"select a from sd", "select a from sd where a > 4", "(select a from sd order by a desc limit 3)",
		"(select a from sd order by id limit 4 offset 2)", "select distinct a from sd", "select count(*) from sd",
		"select a from se", "select a from sd where id < 0", "(select 2.5 limit 1)", "select null::int",
	}
	ops := []string{" union all ", " union all ", " union all ", " union ", " intersect all "}
	tails := []string{" limit 1", " limit 5", " limit 7 offset 3", " limit 0", " offset 2 limit 400", "", " order by 1 limit 4"}
	var qs []string
	r := rand.New(rand.NewPCG(2, 47))
	for range 300 {
		n := 2 + r.IntN(3)
		q := arms[r.IntN(len(arms))]
		for range n - 1 {
			q += ops[r.IntN(len(ops))] + arms[r.IntN(len(arms))]
		}
		qs = append(qs, q+tails[r.IntN(len(tails))])
	}
	np47Compare(t, d, &unionArmLimits, qs)
}

// TestNP47UnionAllStopsDrawing: arms past the limit never run their
// select lists, as in Postgres, so a sequence advances once per row
// returned.
func TestNP47UnionAllStopsDrawing(t *testing.T) {
	d := np47SelectDB(t)
	exec(t, d, `select setval('np47s', 1, false)`)
	res := exec(t, d, `select nextval('np47s') from sd union all select nextval('np47s') from sd limit 3`)
	if len(res.Rows) != 3 {
		t.Fatalf("rows %v", res.Rows)
	}
	if got := exec(t, d, `select nextval('np47s')`).Rows[0][0]; got != int64(4) {
		t.Fatalf("next draw %v, want 4: the arms drew past the limit", got)
	}
	// Three arms, the first two short of the limit: the second draws one,
	// the third none.
	exec(t, d, `select setval('np47s', 1, false)`)
	res = exec(t, d, `select nextval('np47s') from sd where id < 2 union all select nextval('np47s') from sd where id < 2
		union all select nextval('np47s') from sd limit 3`)
	if len(res.Rows) != 3 {
		t.Fatalf("rows %v", res.Rows)
	}
	if got := exec(t, d, `select nextval('np47s')`).Rows[0][0]; got != int64(4) {
		t.Fatalf("three arms: next draw %v, want 4", got)
	}
}

// TestNP47LimitZero: LIMIT 0 returns no rows with the names and types
// LIMIT 1 reports, without evaluating anything per row.
func TestNP47LimitZero(t *testing.T) {
	d := np47SelectDB(t)
	exec(t, d, `select setval('np47s', 1, false)`)
	for _, q := range []string{
		`select a, b || 'x', c * 2 from sd%s`,
		`select a, nextval('np47s') from sd order by c%s`,
		`select 10 / (a - a) from sd where a is not null%s`,
		`select sd.a, se.id from sd join se on se.a = sd.a%s`,
		`select generate_series(1, 3) as g from sd%s`,
	} {
		zero := exec(t, d, fmt.Sprintf(q, " limit 0"))
		if len(zero.Rows) != 0 {
			t.Errorf("%s: rows %v", q, zero.Rows)
		}
		if strings.Contains(q, "(a - a)") {
			continue // LIMIT 1 divides by zero; LIMIT 0 must not
		}
		one := exec(t, d, fmt.Sprintf(q, " limit 1"))
		if !reflect.DeepEqual(zero.Cols, one.Cols) || !reflect.DeepEqual(zero.Types, one.Types) {
			t.Errorf("%s: limit 0 %v %v, limit 1 %v %v", q, zero.Cols, zero.Types, one.Cols, one.Types)
		}
	}
	// Only the one LIMIT 1 above drew.
	if got := exec(t, d, `select nextval('np47s')`).Rows[0][0]; got != int64(301) {
		t.Fatalf("next draw %v, want 301", got)
	}
}

// --- 3. grouped ORDER BY ... LIMIT ---

// TestNP47GroupSortLimit: a grouped query under ORDER BY ... LIMIT (the
// bounded heap) returns the slice of the same query sorted whole (the
// flat sort), ties in group order, for every OFFSET/LIMIT pair.
func TestNP47GroupSortLimit(t *testing.T) {
	d := np47SelectDB(t)
	orders := []string{"count(*) desc", "a", "a desc nulls first", "sum(c), a", "min(b) nulls first, count(*)",
		"count(*) % 3, max(id) desc", "1"}
	for _, ob := range orders {
		q := `select a, count(*), sum(c), min(b) from sd group by a having count(*) > 0 order by ` + ob
		whole := exec(t, d, q).Rows
		for off := range 10 {
			for lim := range 10 {
				got := exec(t, d, fmt.Sprintf("%s limit %d offset %d", q, lim, off)).Rows
				want := whole[min(off, len(whole)):min(off+lim, len(whole))]
				if len(want) == 0 {
					want = nil
				}
				if len(got) == 0 {
					got = nil
				}
				if !reflect.DeepEqual(got, want) {
					t.Errorf("%s limit %d offset %d:\n got  %v\n want %v", q, lim, off, got, want)
				}
			}
		}
	}
}

// TestNP47GroupSortExpected: grouped ORDER BY against an order computed
// here, over enough groups that an unstable sort would reorder ties:
// ties keep group order (groups arrive in key order), and NULLS FIRST
// and LAST place the NULL groups. Both the flat sort and the bounded
// heap are held to it, which the slice comparison above cannot do
// (they share the keys).
func TestNP47GroupSortExpected(t *testing.T) {
	d := openDB(t)
	exec(t, d, `create table gt (id int primary key, g int, b text)`)
	type grp struct {
		g     int64
		n     int64
		nullB bool
	}
	var groups []grp
	var vals []string
	id := 0
	for g := range 60 {
		n := 1 + g%3
		nullB := g%4 == 1
		for range n {
			b := fmt.Sprintf("'b%02d'", 59-g)
			if nullB {
				b = "null"
			}
			vals = append(vals, fmt.Sprintf("(%d, %d, %s)", id, g, b))
			id++
		}
		groups = append(groups, grp{int64(g), int64(n), nullB})
	}
	exec(t, d, `insert into gt values `+strings.Join(vals, ", "))

	check := func(q string, want []grp) {
		t.Helper()
		for _, tail := range []string{"", " limit 1000", " limit 25 offset 7"} {
			got := exec(t, d, q+tail).Rows
			w := want
			if tail == " limit 25 offset 7" {
				w = want[7:32]
			}
			if len(got) != len(w) {
				t.Fatalf("%s%s: %d rows, want %d", q, tail, len(got), len(w))
			}
			for i := range w {
				if got[i][0] != w[i].g {
					t.Fatalf("%s%s: row %d is group %v, want %d\n got %v", q, tail, i, got[i][0], w[i].g, got)
				}
			}
		}
	}
	// Ties by count: group order within each count.
	byCount := slices.Clone(groups)
	slices.SortStableFunc(byCount, func(a, b grp) int { return int(a.n - b.n) })
	check(`select g, count(*) from gt group by g order by count(*)`, byCount)
	byCountDesc := slices.Clone(groups)
	slices.SortStableFunc(byCountDesc, func(a, b grp) int { return int(b.n - a.n) })
	check(`select g, count(*) from gt group by g order by count(*) desc`, byCountDesc)
	// min(b) is NULL for every fourth group; b falls as g rises.
	nullsFirst := slices.Clone(groups)
	slices.SortStableFunc(nullsFirst, func(a, b grp) int {
		switch {
		case a.nullB && b.nullB:
			return 0
		case a.nullB:
			return -1
		case b.nullB:
			return 1
		}
		return int(b.g - a.g) // ascending b is descending g
	})
	check(`select g, min(b) from gt group by g order by min(b) nulls first`, nullsFirst)
	descNullsLast := slices.Clone(groups)
	slices.SortStableFunc(descNullsLast, func(a, b grp) int {
		switch {
		case a.nullB && b.nullB:
			return 0
		case a.nullB:
			return 1
		case b.nullB:
			return -1
		}
		return int(a.g - b.g)
	})
	check(`select g, min(b) from gt group by g order by min(b) desc nulls last`, descNullsLast)
}

// --- 4. top-N growth and the row arena ---

// TestNP47TopNGrowth: put reports growth for exactly the first n rows,
// and never for a zero-size collector, so the budget is charged once
// per held row.
func TestNP47TopNGrowth(t *testing.T) {
	for _, n := range []int64{0, 1, 5, 1024} {
		top := newTopN([]sortKey{{ord: 0}}, n)
		grew := 0
		r := rand.New(rand.NewPCG(uint64(n), 47))
		for i := range 3000 {
			row := []any{int64(r.IntN(500)), int64(i)}
			var g bool
			if i%2 == 0 {
				g = top.add(row)
			} else {
				g = top.offer(row)
			}
			if g {
				grew++
			}
		}
		if int64(grew) != n || int64(top.held()) != n {
			t.Errorf("n=%d: grew %d times, holds %d", n, grew, top.held())
		}
	}
}

// TestNP47RowArena: copies equal their sources and outlive them, appends
// to one never reach the next, and chunks double from one row up to the
// cap (a row wider than the cap gets a chunk of its own).
func TestNP47RowArena(t *testing.T) {
	var a rowArena
	src := []any{int64(1), "x", nil}
	var rows [][]any
	for i := range 2000 {
		src[0] = int64(i)
		rows = append(rows, a.copy(src))
	}
	for i, r := range rows {
		if r[0] != int64(i) || r[1] != "x" || r[2] != nil || len(r) != 3 || cap(r) != 3 {
			t.Fatalf("row %d: %v (cap %d)", i, r, cap(r))
		}
	}
	_ = append(rows[0], "spill")
	if rows[1][0] != int64(1) {
		t.Fatal("an append to one row wrote into the next")
	}
	var b rowArena
	var sizes []int
	for range 50 { // 1 + 2 + 4 + 8 rows, then ten a chunk: four of 1,024
		b.copy(make([]any, 100))
		if len(b.buf) == 100 { // the row went into a new chunk
			sizes = append(sizes, cap(b.buf))
		}
	}
	if !slices.Equal(sizes, []int{100, 200, 400, 800, 1024, 1024, 1024, 1024}) {
		t.Fatalf("chunk sizes %v", sizes)
	}
	wide := make([]any, 3000)
	if got := len(b.copy(wide)); got != 3000 {
		t.Fatalf("wide row copied as %d values", got)
	}
}

// TestNP47UpdateArenaMatchesHandedRows: UPDATEs over lent scan rows
// copied into the arena do what they did over handed-over rows: SET
// expressions reading the old row, CHECKs, RETURNING, a WHERE that
// rejects most rows, and parent keys re-checked against children.
func TestNP47UpdateArenaMatchesHandedRows(t *testing.T) {
	schema := []string{
		`create table u (id int primary key, v int, s text, check (v < 5000))`,
		`create table uc (id int primary key, uid int references u(id))`,
	}
	var stmts []string
	var vals []string
	for i := range 400 {
		vals = append(vals, fmt.Sprintf("(%d, %d, 's%d')", i, i, i%7))
	}
	stmts = append(stmts, `insert into u values `+strings.Join(vals, ", "))
	stmts = append(stmts, `insert into uc values (1, 3), (2, 250)`)
	r := rand.New(rand.NewPCG(3, 47))
	for range 60 {
		switch r.IntN(5) {
		case 0:
			stmts = append(stmts, fmt.Sprintf(`update u set v = v + %d where id %% %d = 0 returning id, v`, r.IntN(9), 1+r.IntN(5)))
		case 1:
			stmts = append(stmts, fmt.Sprintf(`update u set s = s || 'y', v = v * 2 where s = 's%d'`, r.IntN(7)))
		case 2: // breaks the CHECK sooner or later
			stmts = append(stmts, `update u set v = v + 1000 where id > 300`)
		case 3: // moves referenced keys: refused when 3 or 250 moves
			stmts = append(stmts, fmt.Sprintf(`update u set id = id + 1000 where id between %d and %d`, r.IntN(400), r.IntN(400)))
		case 4:
			stmts = append(stmts, fmt.Sprintf(`update u set v = (select max(v) from u) - v where id < %d`, r.IntN(50)))
		}
	}
	lent := np47Run(t, schema, stmts, []string{"u", "uc"})
	lendRows = false
	handed := np47Run(t, schema, stmts, []string{"u", "uc"})
	lendRows = true
	for i := range lent {
		if lent[i] != handed[i] {
			q := "(final rows)"
			if i < len(stmts) {
				q = stmts[i]
			}
			t.Errorf("%s\n lent:   %s\n handed: %s", q, lent[i], handed[i])
		}
	}
}

// --- 5. planner trims ---

// TestNP47BindsMatchMap: binds answers as a map does over random
// sequences of sets (repeats included) and gets, inline and past it.
func TestNP47BindsMatchMap(t *testing.T) {
	r := rand.New(rand.NewPCG(5, 47))
	preds := make([]*Pred, 12)
	for i := range preds {
		preds[i] = &Pred{}
	}
	for range 500 {
		var b binds
		m := map[*Pred]binding{}
		for range r.IntN(30) {
			pr := preds[r.IntN(1+r.IntN(len(preds)))]
			bd := binding{r.IntN(9), r.IntN(9) - 1}
			b.set(pr, bd)
			m[pr] = bd
			for _, q := range preds {
				if got := b.get(q); got != m[q] {
					t.Fatalf("get after sets: %v, want %v", got, m[q])
				}
			}
		}
		c := b // a copy reads the same
		for _, q := range preds {
			if c.get(q) != m[q] {
				t.Fatal("a copied binds reads differently")
			}
		}
	}
}

// TestNP47LongOrChain: a WHERE with more leaves than binds holds inline
// filters exactly, through both the plan's and the join's binds.
func TestNP47LongOrChain(t *testing.T) {
	d := np47SelectDB(t)
	var ors []string
	for i := 0; i < 40; i += 3 {
		ors = append(ors, fmt.Sprintf("sd.id = %d", i))
	}
	where := strings.Join(ors, " or ")
	got := exec(t, d, `select count(*) from sd where `+where).Rows[0][0]
	if got != int64(len(ors)) {
		t.Fatalf("one table: %v of %d", got, len(ors))
	}
	got = exec(t, d, `select count(*) from sd join se on se.id = sd.id where (`+where+`) and sd.a = se.a`).Rows[0][0]
	want := exec(t, d, `select count(*) from sd join se on se.id = sd.id where sd.id % 3 = 0 and sd.id < 40 and sd.a = se.a`).Rows[0][0]
	if got != want {
		t.Fatalf("join: %v, want %v", got, want)
	}
}

// conjunctsRecursive is the form appendConjuncts replaced.
func conjunctsRecursive(e BoolExpr) []*Pred {
	switch n := e.(type) {
	case *Pred:
		return []*Pred{n}
	case *And:
		var out []*Pred
		for _, sub := range n.Exprs {
			out = append(out, conjunctsRecursive(sub)...)
		}
		return out
	}
	return nil
}

// TestNP47ConjunctsMatchRecursive: appendConjuncts lists the same
// leaves in the same order over random condition trees, into a buffer
// it may outgrow.
func TestNP47ConjunctsMatchRecursive(t *testing.T) {
	r := rand.New(rand.NewPCG(6, 47))
	var gen func(depth int) BoolExpr
	gen = func(depth int) BoolExpr {
		k := r.IntN(5)
		if depth > 3 {
			k = 0
		}
		switch k {
		case 0, 1:
			return &Pred{Val: int64(r.IntN(100))}
		case 2, 3:
			var es []BoolExpr
			for range r.IntN(5) {
				es = append(es, gen(depth+1))
			}
			return &And{Exprs: es}
		default:
			return &Or{Exprs: []BoolExpr{gen(depth + 1), gen(depth + 1)}}
		}
	}
	for range 2000 {
		e := gen(0)
		want := conjunctsRecursive(e)
		var buf [2]*Pred
		got := appendConjuncts(buf[:0], e)
		if len(got) == 0 {
			got = nil
		}
		if !slices.Equal(got, want) || !slices.Equal(conjuncts(e), want) {
			t.Fatalf("got %v, want %v", got, want)
		}
	}
}

// TestNP47SubMemoLazy: a statement's memo starts with no maps and makes
// each on its first write, and subqueries still memoize.
func TestNP47SubMemoLazy(t *testing.T) {
	m := newSubMemo()
	if m.vals != nil || m.corr != nil || m.plans != nil {
		t.Fatal("newSubMemo made maps")
	}
	sel := &Select{}
	m.setVal(sel, 7)
	m.setPlan(sel, &subPrep{})
	if m.vals[sel] != 7 || m.plans[sel] == nil {
		t.Fatal("setVal/setPlan lost the entry")
	}
	d := np47SelectDB(t)
	got := exec(t, d, `select count(*) from sd where a = (select max(a) from se) and exists (select 1 from se where se.id = sd.id)`).Rows[0][0]
	want := exec(t, d, `select count(*) from sd join se on se.id = sd.id where sd.a = 6`).Rows[0][0]
	if got != want {
		t.Fatalf("got %v, want %v", got, want)
	}
}

// TestNP47PointSelectAllocs pins the prepared point select's
// allocations below what NP-47 started from (64 on the M3), with room
// for drift in the layers under it.
func TestNP47PointSelectAllocs(t *testing.T) {
	d := np47SelectDB(t)
	st, err := d.Prepare(`select c from sd where id = $1`)
	if err != nil {
		t.Fatal(err)
	}
	n := testing.AllocsPerRun(200, func() {
		if _, err := st.Exec(int64(42)); err != nil {
			t.Fatal(err)
		}
	})
	if n > 42 {
		t.Fatalf("prepared point select: %.0f allocations, want at most 42", n)
	}
}
