package sql

// Regression tests for the neon-relia-perf Phase 3 items (silent wrong
// results, transaction and isolation correctness): NP-20 onward.

import (
	"context"
	"math"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/rohanthewiz/bytdb"
)

// sessErr runs q in the session and requires an error containing want.
func sessErr(t *testing.T, s *Session, q, want string) {
	t.Helper()
	_, err := s.Exec(q)
	if err == nil || !strings.Contains(err.Error(), want) {
		t.Fatalf("%s:\n err = %v\nwant error containing %q", q, err, want)
	}
}

// TestNP20AlterIfExistsGuards: isDDL did not see through ALTER TABLE IF
// EXISTS, so the wrapped action ran (and committed its own schema
// transaction) inside a block and inside READ ONLY.
func TestNP20AlterIfExistsGuards(t *testing.T) {
	for _, occ := range []bool{false, true} {
		d := openDB(t)
		if occ {
			d = openOCC(t)
		}
		exec(t, d, `create table a (id int primary key)`)
		s := d.NewSession()

		sessExec(t, s, `begin`)
		sessErr(t, s, `alter table if exists a add column x int`, "cannot run inside a transaction block")
		sessExec(t, s, `rollback`)

		sessExec(t, s, `set default_transaction_read_only = on`)
		sessErr(t, s, `alter table if exists a add column y int`, "read-only transaction")
		sessExec(t, s, `reset default_transaction_read_only`)

		res := exec(t, d, `select count(*) from information_schema.columns where table_name = 'a'`)
		if res.Rows[0][0] != int64(1) {
			t.Fatalf("occ=%v: ALTER TABLE IF EXISTS changed the schema: %d columns", occ, res.Rows[0][0])
		}
		// Outside a block it still works, and a missing table still notices.
		sessExec(t, s, `alter table if exists a add column z int`)
		if r := sessExec(t, s, `alter table if exists nope add column z int`); r.Notice == "" {
			t.Fatal("missing table: no notice")
		}
		s.Close()
	}
}

// TestNP20SequenceSelectReadOnly: a SELECT calling nextval/setval was
// not a write, so it advanced sequences under read-only settings.
func TestNP20SequenceSelectReadOnly(t *testing.T) {
	d := openDB(t)
	exec(t, d, `create sequence sq`)
	s := d.NewSession()
	defer s.Close()

	sessExec(t, s, `set default_transaction_read_only = on`)
	sessErr(t, s, `select nextval('sq')`, "cannot execute nextval() in a read-only transaction")
	sessErr(t, s, `select x from (select setval('sq', 50) x) d`, "cannot execute setval() in a read-only transaction")
	sessExec(t, s, `reset default_transaction_read_only`)

	sessExec(t, s, `begin`)
	sessExec(t, s, `set transaction read only`)
	sessErr(t, s, `select nextval('sq')`, "read-only transaction")
	sessExec(t, s, `rollback`)

	// No draw happened: the first nextval is 1. Plain reads stay fine.
	sessExec(t, s, `set default_transaction_read_only = on`)
	sessExec(t, s, `select 1`)
	sessExec(t, s, `reset default_transaction_read_only`)
	if res := sessExec(t, s, `select nextval('sq')`); res.Rows[0][0] != int64(1) {
		t.Fatalf("first nextval = %v; want 1 (a refused draw advanced the sequence)", res.Rows[0][0])
	}
}

// TestNP20BeginInsideImplicit: BEGIN in a unit's implicit block cleared
// the implicit flag before checking for failure (wedging the session in
// an aborted explicit block) and ignored its modes.
func TestNP20BeginInsideImplicit(t *testing.T) {
	d := openDB(t)
	exec(t, d, `create table b (id int primary key)`)
	s := d.NewSession()
	defer s.Close()

	// A failed implicit block refuses BEGIN and is rolled back by the
	// unit's end; the session is idle afterwards.
	s.ArmImplicit()
	sessExec(t, s, `insert into b values (1)`)
	if _, err := s.Exec(`insert into b values (1)`); err == nil {
		t.Fatal("duplicate insert succeeded")
	}
	sessErr(t, s, `begin`, "current transaction is aborted")
	if err := s.EndImplicit(); err != nil {
		t.Fatal(err)
	}
	if s.Status() != TxIdle {
		t.Fatalf("status after the failed unit = %c; want I", s.Status())
	}
	if res := exec(t, d, `select count(*) from b`); res.Rows[0][0] != int64(0) {
		t.Fatalf("failed unit committed: %v", res.Rows)
	}

	// BEGIN READ ONLY takes the block over and makes it read-only.
	s.ArmImplicit()
	sessExec(t, s, `insert into b values (2)`)
	sessExec(t, s, `begin read only`)
	sessErr(t, s, `insert into b values (3)`, "read-only transaction")
	if err := s.EndImplicit(); err != nil { // explicit now: untouched
		t.Fatal(err)
	}
	if s.Status() != TxFailed {
		t.Fatalf("status = %c; want E (explicit block, failed)", s.Status())
	}
	sessExec(t, s, `rollback`)

	// A different isolation level after the block's first query is
	// refused, as SET TRANSACTION ISOLATION LEVEL would be.
	s.ArmImplicit()
	sessExec(t, s, `insert into b values (4)`)
	sessErr(t, s, `begin isolation level read committed`, "must be called before any query")
	if err := s.EndImplicit(); err != nil {
		t.Fatal(err)
	}
	if res := exec(t, d, `select count(*) from b`); res.Rows[0][0] != int64(0) {
		t.Fatalf("rows = %v; want none committed", res.Rows)
	}

	// The plain takeover still works and commits on COMMIT.
	s.ArmImplicit()
	sessExec(t, s, `insert into b values (5)`)
	sessExec(t, s, `begin`)
	if err := s.EndImplicit(); err != nil {
		t.Fatal(err)
	}
	sessExec(t, s, `commit`)
	if res := exec(t, d, `select count(*) from b`); res.Rows[0][0] != int64(1) {
		t.Fatalf("rows = %v; want 1", res.Rows)
	}
}

// TestNP21AmbiguousInnerColumn: a column two joined tables of a
// subquery both have resolved outward to the enclosing query's column
// of that name, instead of reporting the ambiguity, in every subquery
// path (item, WHERE Cond, pushed correlated template, decorrelated
// select item).
func TestNP21AmbiguousInnerColumn(t *testing.T) {
	d := openDB(t)
	exec(t, d, `create table t (pk int primary key, x int, k int)`)
	exec(t, d, `create table u (pk int primary key, x int, id int)`)
	exec(t, d, `create table v (pk int primary key, x int, id int)`)
	exec(t, d, `insert into t values (1, 100, 1)`)
	exec(t, d, `insert into u values (1, 1, 1)`)
	exec(t, d, `insert into v values (1, 2, 1)`)
	for _, q := range []string{
		`select (select x from u join v on u.id = v.id) from t`,
		`select (select 1 from u join v on u.id = v.id where x = 1) from t`,
		`select * from t where exists (select 1 from u join v on u.id = v.id where x = t.x)`,
		`select * from t where exists (select 1 from u join v on u.id = v.id where t.x = x)`,
		`select * from t where t.k in (select u.id from u join v on u.id = v.id where x = t.k)`,
		`select * from t where t.x = (select max(u.id) from u join v on u.id = v.id where x > 0)`,
		`select (select count(*) from u join v on u.id = v.id where x = t.k) from t`,
	} {
		wantErrNP(t, d, q, `column reference "x" is ambiguous`)
	}
	// Unambiguous inner and genuinely outer references still work.
	wantRows(t, d, `select (select u.x from u join v on u.id = v.id where v.id = t.k) from t`, [][]any{{int64(1)}})
	wantRows(t, d, `select (select k from u join v on u.id = v.id) from t`, [][]any{{int64(1)}})
	wantRows(t, d, `select count(*) from t where exists (select 1 from u join v on u.id = v.id where u.x = t.k)`, [][]any{{int64(1)}})
}

// TestNP22CrossTypeNumericKeys: CASE/COALESCE/GREATEST branches of
// different numeric types left mixed Go types under one column, so hash
// joins missed matches and DISTINCT/GROUP BY split equal values. The
// typer now casts every branch to the unified type (NP-17's
// widenBranch); hashJoinKey also folds numerics onto the float line.
func TestNP22CrossTypeNumericKeys(t *testing.T) {
	d := openDB(t)
	exec(t, d, `create table g (i int primary key, f float8, n numeric)`)
	exec(t, d, `insert into g values (1, 1.5, 1.5), (2, 1.5, 1), (3, 1, 1.0)`)
	wantRows(t, d, `with a as (select case when i = 1 then 1 else 1.5 end k from g)
		select count(*) from a join (select 1.0 k) b on a.k = b.k`, [][]any{{int64(1)}})
	wantRows(t, d, `with a as (select case when i = 1 then 1 else 1.5 end k from g)
		select count(*) from a join (select 1.5 k) b on a.k = b.k`, [][]any{{int64(2)}})
	wantRows(t, d, `select count(*) from (select distinct case when i = 1 then f else n end from g) s`, [][]any{{int64(2)}})
	wantRows(t, d, `select count(*) from (select distinct greatest(f, n) from g) s`, [][]any{{int64(2)}})
	wantRows(t, d, `select count(*) from (select k from (select case when i = 2 then n else f end k from g) s group by k) s2`, [][]any{{int64(2)}})
	wantRows(t, d, `select count(*) from g a join g b on a.f = b.n`, [][]any{{int64(4)}})

	// hashJoinKey: a numeric and a float key of equal value share a
	// bucket; NaN matches NaN.
	key := func(v any) string {
		k, ok := hashJoinKey([]any{v}, func(hashEqKey) int { return 0 }, []hashEqKey{{}})
		if !ok {
			t.Fatalf("hashJoinKey(%v) not ok", v)
		}
		return k
	}
	dec := func(s string) any {
		v, err := bytdb.ParseDecimal(s)
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
	if key(dec("1.5")) != key(1.5) || key(dec("2")) != key(int64(2)) || key(dec("NaN")) != key(math.NaN()) {
		t.Fatal("numeric and float keys of equal value differ")
	}
}

// TestNP23CoercionOrdering: ADD CHECK evaluated the untyped expression
// over existing rows; CHECK and the ON CONFLICT probe judged values
// before the column's typmod/type coercion.
func TestNP23CoercionOrdering(t *testing.T) {
	d := openDB(t)

	// ADD CHECK on existing rows uses the typed expression.
	exec(t, d, `create table ac (id int primary key, d date, ts timestamp)`)
	exec(t, d, `insert into ac values (1, '2021-06-01', '2021-06-01 10:00')`)
	exec(t, d, `alter table ac add check (d >= '2020-01-01')`)
	exec(t, d, `alter table ac add check (ts::date = d)`)
	wantErrNP(t, d, `alter table ac add check (d < '2020-01-01')`, "is violated by some row")
	wantErrNP(t, d, `insert into ac values (2, '2019-01-01', '2019-01-01')`, "violates check constraint")

	// CHECK sees the stored (rounded / trimmed) value.
	exec(t, d, `create table ck (id int primary key, n numeric(5,2) check (n <> 1.00), v varchar(3) check (v = 'abc'))`)
	wantErrNP(t, d, `insert into ck values (1, 1.004, 'abc')`, "violates check constraint")
	exec(t, d, `insert into ck values (1, 2, 'abc   ')`)
	wantErrNP(t, d, `update ck set n = 0.999 where id = 1`, "violates check constraint")
	wantErrNP(t, d, `insert into ck values (1, 3, 'abc') on conflict (id) do update set n = 1.001`, "violates check constraint")
	wantRows(t, d, `select n::text, v from ck`, [][]any{{"2.00", "abc"}})

	// ON CONFLICT probes with the coerced key.
	exec(t, d, `create table oc (id int primary key, u citext unique, n numeric(5,2) unique, v varchar(3) unique)`)
	exec(t, d, `insert into oc values (1, 'abc', 1.00, 'xyz')`)
	exec(t, d, `insert into oc values (2, upper('abc'), 9, 'q') on conflict (u) do nothing`)
	exec(t, d, `insert into oc values (3, 'zz', 1.004, 'r') on conflict (n) do nothing`)
	exec(t, d, `insert into oc values (4, 'yy', 8, 'xyz   ') on conflict (v) do nothing`)
	wantRows(t, d, `select count(*) from oc`, [][]any{{int64(1)}})
	exec(t, d, `insert into oc values (5, 'ABC', 7, 'p') on conflict (u) do update set n = excluded.n`)
	wantRows(t, d, `select id, n::text from oc`, [][]any{{int64(1), "7.00"}})
}

// TestNP24SilentWrongResults: HAVING converted a FILTERed/ordered
// aggregate to the legacy item and lost the clause; SELECT DISTINCT's
// qualified ORDER BY rewrite dropped NULLS FIRST/LAST; the UNBOUNDED
// PRECEDING frame fast path assumed the frame end never moves back.
func TestNP24SilentWrongResults(t *testing.T) {
	d := openDB(t)
	exec(t, d, `create table h (id int primary key, g int, v int)`)
	exec(t, d, `insert into h values (1, 1, 1), (2, 1, 2), (3, 1, 3), (4, 2, 4), (5, null, 5)`)
	wantRows(t, d, `select g from h group by g having count(*) filter (where v > 1) = 2`, [][]any{{int64(1)}})
	wantRows(t, d, `select g from h group by g having count(*) filter (where v > 2) > 0 order by g`, [][]any{{int64(1)}, {int64(2)}, {nil}})
	wantRows(t, d, `select g from h where g = 1 group by g having string_agg(v::text, '-' order by v desc) = '3-2-1'`, [][]any{{int64(1)}})

	wantRows(t, d, `select distinct h.g from h order by h.g nulls first`, [][]any{{nil}, {int64(1)}, {int64(2)}})
	wantRows(t, d, `select distinct h.g from h order by h.g desc nulls last`, [][]any{{int64(2)}, {int64(1)}, {nil}})

	exec(t, d, `create table w (id int primary key, ts timestamp, v int)`)
	exec(t, d, `insert into w values (1, '2024-02-29 06:00', 1), (2, '2024-03-30 12:00', 10), (3, '2024-03-31 00:00', 100)`)
	// Row 2's frame ends at 02-29 12:00 (includes row 1). Row 3's exact
	// end, 02-29 00:00, would include nothing, and NP-24 restarted the
	// accumulator to get that. Since N-125 a frame end never moves back,
	// as in Postgres (17.11 gives 1 here), so row 3 keeps row 2's end.
	wantRows(t, d, `select id, sum(v) over (order by ts range between unbounded preceding and interval '1 mon' preceding) from w order by id`,
		[][]any{{int64(1), nil}, {int64(2), int64(1)}, {int64(3), int64(1)}})
}

// TestNP25TypingCastsOverflows: IN/ANY/CASE compared a date with a
// timestamp as raw counts; ::bool and temporal casts to numeric, money
// and bit leaked raw values; substring/overlay/to_timestamp/setval
// overflowed int64; sequence MINVALUE could not be MinInt64; string_agg
// refused a citext delimiter.
func TestNP25TypingCastsOverflows(t *testing.T) {
	d := openDB(t)
	exec(t, d, `create table p (id int primary key, d date, ts timestamp, c citext)`)
	exec(t, d, `insert into p values (1, '2024-01-02', '2024-01-02 00:00', 'Abc')`)
	wantRows(t, d, `select d in (timestamp '2024-01-02 00:00'), d in (ts), ts in (d), '2024-01-02' in (d) from p`,
		[][]any{{true, true, true, true}})
	wantRows(t, d, `select d = any(array[timestamp '2024-01-02 00:00']), ts = any(array[d]) from p`, [][]any{{true, true}})
	wantRows(t, d, `select case d when ts then 'y' else 'n' end, case ts when d then 'y' else 'n' end,
		case '2024-01-02' when d then 'y' else 'n' end from p`, [][]any{{"y", "y", "y"}})
	// citext against text is text = text (case-sensitive), as in a single comparison.
	wantRows(t, d, `select c in ('abc'::text), c in ('Abc'::text), case c when 'abc'::text then 'y' else 'n' end from p`,
		[][]any{{false, true, "n"}})

	for q, want := range map[string]string{
		`select 1.5::bool`:                 "cannot cast type numeric to boolean",
		`select now()::bool`:               "to boolean",
		`select '{}'::jsonb::bool`:         "cannot cast jsonb",
		`select d::numeric from p`:         "cannot cast type date to numeric",
		`select ts::money from p`:          "to money",
		`select d::bit(8) from p`:          "cannot cast type date to bit",
		`select to_timestamp(1e20)`:        "timestamp out of range",
		`select to_timestamp(-1e12)`:       "timestamp out of range",
		`select repeat('a', 1e30::float8)`: "integer out of range",
	} {
		wantErrNP(t, d, q, want)
	}
	wantRows(t, d, `select 'true'::bool, 1::bool, 'true'::jsonb::bool`, [][]any{{true, true, true}})

	wantRows(t, d, `select substring('abc', 2, 9223372036854775807), substring('abc', -9223372036854775807, 9223372036854775807),
		overlay('abcdef' placing 'X' from 2 for 9223372036854775807), overlay('abcdef' placing 'X' from 3 for -9223372036854775807),
		left('abc', 2::numeric)`,
		[][]any{{"bc", "", "aX", "abXabcdef", "ab"}})

	exec(t, d, `create sequence s2 minvalue -9223372036854775808 start -9223372036854775808`)
	wantRows(t, d, `select nextval('s2')`, [][]any{{int64(-9223372036854775808)}})

	exec(t, d, `create table it (id bigint generated by default as identity primary key, v int)`)
	wantRows(t, d, `select setval('it_id_seq', 9223372036854775807)`, [][]any{{int64(9223372036854775807)}})
	wantErrNP(t, d, `insert into it (v) values (1)`, "exhausted")
	exec(t, d, `select setval('it_id_seq', 9223372036854775806)`)
	wantRows(t, d, `insert into it (v) values (1) returning id`, [][]any{{int64(9223372036854775807)}})

	wantRows(t, d, `select string_agg(x, 'A'::citext) from (values ('a'), ('b')) v(x)`, [][]any{{"aAb"}})
}

// TestNP27ForwardScanReadClaim: a forward bounded scan passed no upper
// key bound, so SERIALIZABLE claimed everything from the entry key to
// the end of the table or index, and a concurrent write far outside the
// region failed the reader's commit with 40001.
func TestNP27ForwardScanReadClaim(t *testing.T) {
	d := openOCC(t)
	exec(t, d, `create table ev (id int primary key, user_id int, v int)`)
	exec(t, d, `create index ev_user on ev (user_id)`)
	exec(t, d, `create table logt (id int primary key, n int)`)
	exec(t, d, `insert into ev values (1, 1, 0), (2, 1, 0), (15, 5, 0), (3000, 999998, 0)`)

	for i, read := range []string{
		`select count(*) from ev where user_id = 1`,
		`select count(*) from ev where id >= 10 and id < 20`,
		`select count(*) from ev where id between 10 and 20`,
		`select count(*) from ev where user_id > 0 and user_id <= 5`,
	} {
		a, b := d.NewSession(), d.NewSession()
		sessExec(t, a, `begin isolation level serializable`)
		sessExec(t, a, read)
		sessExec(t, a, `insert into logt values (`+strconv.Itoa(i)+`, 1)`)
		// Far outside every region read above, in both the table and the index.
		sessExec(t, b, `insert into ev values (`+strconv.Itoa(100000+i)+`, 999999, 0)`)
		if _, err := a.Exec(`commit`); err != nil {
			t.Fatalf("%s: commit after a disjoint concurrent write: %v", read, err)
		}
		a.Close()
		b.Close()
	}

	// A write inside the region still conflicts.
	a, b := d.NewSession(), d.NewSession()
	defer a.Close()
	defer b.Close()
	sessExec(t, a, `begin isolation level serializable`)
	sessExec(t, a, `select count(*) from ev where user_id = 1`)
	sessExec(t, a, `insert into logt values (99, 1)`)
	sessExec(t, b, `insert into ev values (500, 1, 0)`)
	if _, err := a.Exec(`commit`); err == nil {
		t.Fatal("commit after a concurrent write inside the read region succeeded")
	}
	// Bounded results are unchanged.
	wantRows(t, d, `select count(*) from ev where user_id = 1`, [][]any{{int64(3)}})
	wantRows(t, d, `select id from ev where id between 10 and 20`, [][]any{{int64(15)}})
	wantRows(t, d, `select id from ev where user_id > 0 and user_id <= 5 order by id`, [][]any{{int64(1)}, {int64(2)}, {int64(15)}, {int64(500)}})
}

// TestNP28BareDBStatementState: every goroutine calling Exec on a bare
// DB shared one sessState, so one statement's end released another's
// transaction-level advisory lock, a second goroutine "took" a held
// xact lock as the same reentrant owner, and txid_current()'s memo was
// a data race (run with -race).
func TestNP28BareDBStatementState(t *testing.T) {
	d := openDB(t)
	// Goroutine A's statement, mid-flight, holding xact lock 1.
	a := d.stmtState()
	if a == nil {
		t.Fatal("bare DB statement got no state of its own")
	}
	da := *d
	da.ss = a
	if got, _ := d.adv.acquire(context.Background(), advKey{a: 1}, a, true, false); !got {
		t.Fatal("A could not take the lock")
	}
	a.xactHeld.Add(1)
	// Another goroutine's statements neither share A's hold nor end it.
	wantRows(t, d, `select pg_try_advisory_xact_lock(1)`, [][]any{{false}})
	wantRows(t, d, `select pg_try_advisory_lock(1)`, [][]any{{false}})
	da.endXact()
	wantRows(t, d, `select pg_try_advisory_xact_lock(1), pg_try_advisory_xact_lock(1)`, [][]any{{true, true}})

	// Session-level locks still belong to the DB across statements.
	wantRows(t, d, `select pg_advisory_lock(2)`, [][]any{{""}})
	s := d.NewSession()
	defer s.Close()
	if res := sessExec(t, s, `select pg_try_advisory_lock(2)`); res.Rows[0][0] != false {
		t.Fatal("a session took the bare DB's session lock")
	}
	wantRows(t, d, `select pg_advisory_unlock(2)`, [][]any{{true}})
	if res := sessExec(t, s, `select pg_try_advisory_lock(2)`); res.Rows[0][0] != true {
		t.Fatal("the bare DB's session lock was not released")
	}

	// Concurrent statements: no race on the txid memo, and a statement's
	// two txid_current() calls agree.
	var wg sync.WaitGroup
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range 50 {
				res, err := d.Exec(`select txid_current(), txid_current(), pg_try_advisory_xact_lock(3)`)
				if err != nil {
					t.Error(err)
					return
				}
				if res.Rows[0][0] != res.Rows[0][1] {
					t.Errorf("txid_current changed within a statement: %v", res.Rows[0])
					return
				}
			}
		}()
	}
	wg.Wait()
}

// TestNP29CorrectnessBundle covers the NP-29 items that are visible
// from SQL: jsonb zero keys, ALTER COLUMN TYPE defaults, identity
// backfill width, duplicate referenced columns, RENAME TABLE with a
// table-qualified CHECK, and the view fixes (static CREATE VIEW,
// sequence-writing views, CTE-shadowed views, UPDATE FROM functions).
func TestNP29CorrectnessBundle(t *testing.T) {
	d := openDB(t)

	// (1) zero at any exponent is zero.
	wantRows(t, d, `select '0e1000000000'::jsonb = '0'::jsonb, '[-0.000e100000000]'::jsonb = '[0]'::jsonb`,
		[][]any{{true, true}})
	exec(t, d, `create table jj (id int primary key, j jsonb unique)`)
	exec(t, d, `insert into jj values (1, '0')`)
	wantErrNP(t, d, `insert into jj values (2, '0e1000000000')`, "duplicate key")

	// (3) defaults across ALTER COLUMN TYPE.
	exec(t, d, `create table ad (id int primary key, n bigint default 3000000000, m bigint default 7)`)
	wantErrNP(t, d, `alter table ad alter column n type int`, "integer out of range")
	exec(t, d, `alter table ad alter column m type int`)
	exec(t, d, `create table ad2 (id int primary key, ts timestamp default '2024-01-01 10:00', f float8 default 'NaN', g float8 default '-Infinity')`)
	exec(t, d, `alter table ad2 alter column ts type date`)
	exec(t, d, `alter table ad2 alter column f type numeric`)
	exec(t, d, `alter table ad2 alter column g type text`)
	exec(t, d, `insert into ad2 (id) values (1)`)
	wantRows(t, d, `select ts::text, f::text, g from ad2`, [][]any{{"2024-01-01", "NaN", "-Infinity"}})
	wantRows(t, d, `select column_default from information_schema.columns where table_name = 'ad2' and column_name = 'ts'`,
		[][]any{{"'2024-01-01'"}})

	// (4) an identity backfill that overflows its width is refused.
	exec(t, d, `create table bi (id int primary key, v int)`)
	exec(t, d, `insert into bi select g, g from generate_series(1, 40000) g`)
	wantErrNP(t, d, `alter table bi add column s smallint generated by default as identity`, "smallint out of range")
	exec(t, d, `alter table bi add column s int generated by default as identity`)

	// (5) a repeated referenced column is not a key.
	exec(t, d, `create table par (a int primary key, b int)`)
	exec(t, d, `create table chl (id int primary key, x int, y int)`)
	wantErrNP(t, d, `alter table chl add foreign key (x, y) references par (a, a)`, "no unique constraint")

	// (6) RENAME TABLE carries table-qualified CHECKs along, quoted
	// spellings included, and leaves other qualifiers alone.
	exec(t, d, `create table rn (id int primary key, a int, check (rn.a > 0), check ("rn".a < 100), check (a <> 50))`)
	exec(t, d, `alter table rn rename to "Rn Two"`)
	exec(t, d, `insert into "Rn Two" values (1, 1)`)
	wantErrNP(t, d, `insert into "Rn Two" values (2, 0)`, "violates check constraint")
	wantErrNP(t, d, `insert into "Rn Two" values (3, 100)`, "violates check constraint")
	if got, _ := requalifyCheck(`rn.a > 0 and 'rn.a' <> x.rn.b`, "rn", "new"); got != `new.a > 0 and 'rn.a' <> x.rn.b` {
		t.Fatalf("requalifyCheck = %q", got)
	}

	// (8) views: created without running, readable when they draw from
	// a sequence, shadowed by a CTE, and collected right from UPDATE FROM.
	exec(t, d, `create sequence sq`)
	exec(t, d, `create table vt0 (id int primary key, v int)`)
	exec(t, d, `insert into vt0 values (1, 10), (2, 20)`)
	exec(t, d, `create view vdiv as select 1/0 x`)
	wantErrNP(t, d, `select * from vdiv`, "division by zero")
	wantErrNP(t, d, `create view vbad as select nosuch from vt0`, `column "nosuch" does not exist`)
	exec(t, d, `create view vs as select nextval('sq') n`)
	wantRows(t, d, `select n from vs`, [][]any{{int64(1)}})
	wantRows(t, d, `select n from vs`, [][]any{{int64(2)}})
	wantRows(t, d, `with vdiv as (select 7 x) select x from vdiv`, [][]any{{int64(7)}})
	exec(t, d, `create view vt as select id, v from vt0`)
	exec(t, d, `update vt0 set v = g from generate_series(5, 5) g, vt where vt.id = vt0.id and vt0.id = (select max(id) from vt)`)
	wantRows(t, d, `select v from vt0 order by id`, [][]any{{int64(10)}, {int64(5)}})
}
