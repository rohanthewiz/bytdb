package sql

// Regression tests for the neon-relia-perf Phase 4 items that live in
// the SQL layer: NP-32 (Describe and EXPLAIN parity for aliased and
// joined UPDATE/DELETE and INSERT ... SELECT, ORDER BY $1), then NP-36's
// SQL-side polish.

import (
	"reflect"
	"strings"
	"testing"

	"github.com/rohanthewiz/bytdb"
)

// np32DB is a database with a target table t and a join table o.
func np32DB(t *testing.T) *DB {
	t.Helper()
	d := openDB(t)
	exec(t, d, `create table t (id int primary key, n int, s text)`)
	exec(t, d, `create table o (id int primary key, k text, n int)`)
	exec(t, d, `insert into t values (1, 10, 'a'), (2, 20, 'b')`)
	exec(t, d, `insert into o values (1, 'x', 100), (2, 'y', 200)`)
	return d
}

// describeNP32 prepares q and describes it, failing the test on error.
func describeNP32(t *testing.T, d *DB, q string) (*Stmt, *StmtInfo) {
	t.Helper()
	st, err := d.Prepare(q)
	if err != nil {
		t.Fatalf("%s: prepare: %v", q, err)
	}
	info, err := st.Describe()
	if err != nil {
		t.Fatalf("%s: describe: %v", q, err)
	}
	return st, info
}

// TestNP32DescribeAliasedJoinedDML: an UPDATE or DELETE whose target
// has an alias, or that joins FROM / USING tables, describes. It used
// to fail with "no such table in FROM", which failed every
// extended-protocol Parse of it, so pgx could not run them at all.
// Parameters infer from the right table, and RETURNING reads the
// target under its alias.
func TestNP32DescribeAliasedJoinedDML(t *testing.T) {
	d := np32DB(t)
	for _, tc := range []struct {
		q      string
		params []bytdb.ColType
		cols   []string
		types  []bytdb.ColType
	}{
		{`update t as x set n = $1 where x.id = $2 returning x.n, x.s`,
			[]bytdb.ColType{bytdb.TInt, bytdb.TInt}, []string{"n", "s"}, []bytdb.ColType{bytdb.TInt, bytdb.TString}},
		{`update t set n = o.n from o where t.id = o.id and o.k = $1 returning t.n`,
			[]bytdb.ColType{bytdb.TString}, []string{"n"}, []bytdb.ColType{bytdb.TInt}},
		{`delete from t x where x.id = $1 returning x.id`,
			[]bytdb.ColType{bytdb.TInt}, []string{"id"}, []bytdb.ColType{bytdb.TInt}},
		{`delete from t using o where t.id = o.id and o.k = $1 returning s`,
			[]bytdb.ColType{bytdb.TString}, []string{"s"}, []bytdb.ColType{bytdb.TString}},
		{`explain update t as x set n = $1 where x.id = $2`,
			[]bytdb.ColType{bytdb.TInt, bytdb.TInt}, []string{"QUERY PLAN"}, []bytdb.ColType{bytdb.TString}},
	} {
		_, info := describeNP32(t, d, tc.q)
		if !reflect.DeepEqual(info.Params, tc.params) || !reflect.DeepEqual(info.Cols, tc.cols) ||
			!reflect.DeepEqual(info.Types, tc.types) {
			t.Errorf("%s:\n got params %q cols %v types %v\nwant params %q cols %v types %v",
				tc.q, info.Params, info.Cols, info.Types, tc.params, tc.cols, tc.types)
		}
	}
	// And the described statements run as described.
	st, _ := describeNP32(t, d, `update t as x set n = $1 where x.id = $2 returning x.n`)
	res, err := st.Exec(int64(11), int64(1))
	if err != nil || len(res.Rows) != 1 || res.Rows[0][0] != int64(11) {
		t.Fatalf("aliased UPDATE: %v %v", res, err)
	}
}

// TestNP32InsertSelectParams: INSERT ... SELECT's bare placeholder
// outputs take their target columns' types, and RETURNING / ON
// CONFLICT parse after a FROM-less select list. The keyword used to
// become the last item's alias.
func TestNP32InsertSelectParams(t *testing.T) {
	d := np32DB(t)
	st, info := describeNP32(t, d, `insert into t (id, n) select $1, $2 returning id, s`)
	if !reflect.DeepEqual(info.Params, []bytdb.ColType{bytdb.TInt, bytdb.TInt}) ||
		!reflect.DeepEqual(info.Cols, []string{"id", "s"}) {
		t.Fatalf("params %q cols %v", info.Params, info.Cols)
	}
	if res, err := st.Exec(int64(5), int64(50)); err != nil || res.Rows[0][0] != int64(5) {
		t.Fatalf("exec: %v %v", res, err)
	}
	// Every arm of a set operation feeds the same columns.
	_, info = describeNP32(t, d, `insert into t (id, s) select $1, $2 union all select $3, $4`)
	want := []bytdb.ColType{bytdb.TInt, bytdb.TString, bytdb.TInt, bytdb.TString}
	if !reflect.DeepEqual(info.Params, want) {
		t.Fatalf("union params %q, want %q", info.Params, want)
	}
	exec(t, d, `insert into t select 7, 7, 'z' on conflict do nothing`)
	exec(t, d, `insert into t select 7, 8, 'z' on conflict (id) do update set n = excluded.n`)
	if res := exec(t, d, `select n from t where id = 7`); res.Rows[0][0] != int64(8) {
		t.Fatalf("ON CONFLICT after INSERT ... SELECT: n = %v", res.Rows[0][0])
	}
	// An explicit AS still names an output after any of these words.
	if res := exec(t, d, `select 1 as returning, 2 as on, 3 as window`); !reflect.DeepEqual(res.Cols, []string{"returning", "on", "window"}) {
		t.Fatalf("AS aliases: %v", res.Cols)
	}
}

// TestNP32Explain: EXPLAIN of an aliased or joined UPDATE/DELETE plans
// it instead of failing, and EXPLAIN INSERT ... SELECT shows the query
// that feeds the insert.
func TestNP32Explain(t *testing.T) {
	d := np32DB(t)
	plan := func(q string) string {
		t.Helper()
		res := exec(t, d, q)
		var lines []string
		for _, r := range res.Rows {
			lines = append(lines, r[0].(string))
		}
		return strings.Join(lines, "\n")
	}
	for _, tc := range []struct{ q, want string }{
		{`explain update t as x set n = 1 where x.id = 2`, "Update on t x\n  ->  Point Get on t x\n        Key: (x.id = 2)"},
		{`explain delete from t x where x.id = 2`, "Delete on t x\n  ->  Point Get on t x\n        Key: (x.id = 2)"},
		{`explain update t set n = 1 where id = 2`, "Update on t\n  ->  Point Get on t\n        Key: (id = 2)"},
		{`explain insert into t select o.id + 10, o.n, o.k from o where o.k = 'x'`,
			"Insert on t\n  ->  Seq Scan on o\n        Filter: (o.k = 'x')"},
		{`explain insert into t values (9, 9, 'q')`, "Insert on t\n  ->  Values Scan on \"*VALUES*\""},
	} {
		if got := plan(tc.q); got != tc.want {
			t.Errorf("%s:\n got:\n%s\nwant:\n%s", tc.q, got, tc.want)
		}
	}
	for _, q := range []string{
		`explain update t set n = o.n from o where t.id = o.id and o.k = 'x'`,
		`explain delete from t using o where t.id = o.id and o.k = 'x'`,
	} {
		got := plan(q)
		verb := "Update on t\n"
		if strings.HasPrefix(q, "explain delete") {
			verb = "Delete on t\n"
		}
		if !strings.HasPrefix(got, verb) || !strings.Contains(got, " on o") || !strings.Contains(got, "(o.k = 'x')") {
			t.Errorf("%s:\n%s", q, got)
		}
	}
}

// TestNP32OrderByParam: ORDER BY $1 is a constant sort expression, as
// in Postgres, not a select-list position. Its placeholder used to be
// neither declared nor bound.
func TestNP32OrderByParam(t *testing.T) {
	d := np32DB(t)
	st, err := d.Prepare(`select id from t order by $1, id desc`)
	if err != nil {
		t.Fatal(err)
	}
	if st.NumParams() != 1 {
		t.Fatalf("NumParams = %d, want 1", st.NumParams())
	}
	for _, arg := range []any{int64(1), "z", nil} {
		res, err := st.Exec(arg)
		if err != nil {
			t.Fatalf("ORDER BY $1 = %v: %v", arg, err)
		}
		// $1 = 1 must not sort by the first column: the rows come out
		// by the second key, id descending.
		if len(res.Rows) != 2 || res.Rows[0][0] != int64(2) {
			t.Fatalf("ORDER BY $1 = %v: %v", arg, res.Rows)
		}
	}
	// A literal integer is still a position.
	if res := exec(t, d, `select n, id from t order by 2 desc`); res.Rows[0][1] != int64(2) {
		t.Fatalf("ORDER BY 2: %v", res.Rows)
	}
}

// TestNP33SessionReset: Reset drops what DISCARD ALL drops, refuses
// inside a block, and leaves a pristine session alone.
func TestNP33SessionReset(t *testing.T) {
	d := openDB(t)
	exec(t, d, `create table c (id int generated by default as identity primary key, v int)`)
	s := d.NewSession()
	defer s.Close()
	if err := s.Reset(); err != nil { // pristine: the fast path
		t.Fatal(err)
	}
	sessExec(t, s, `set statement_timeout = '3s'`)
	sessExec(t, s, `set default_transaction_read_only = on`)
	sessExec(t, s, `set application_name = 'borrower'`)
	sessExec(t, s, `select pg_advisory_lock(7)`)
	sessExec(t, s, `reset default_transaction_read_only`)
	sessExec(t, s, `insert into c (v) values (1)`)
	sessExec(t, s, `set default_transaction_read_only = on`)

	sessExec(t, s, `begin`)
	if err := s.Reset(); err == nil {
		t.Fatal("Reset inside a block succeeded")
	}
	sessExec(t, s, `rollback`)
	if err := s.Reset(); err != nil {
		t.Fatal(err)
	}
	for q, want := range map[string]string{
		`show statement_timeout`:             "0",
		`show default_transaction_read_only`: "off",
		`show application_name`:              "",
	} {
		if r := sessExec(t, s, q); r.Rows[0][0] != want {
			t.Errorf("%s after Reset: %v, want %q", q, r.Rows[0][0], want)
		}
	}
	sessErr(t, s, `select lastval()`, "not yet defined")
	// Another session can take the advisory lock now.
	o := d.NewSession()
	defer o.Close()
	if r := sessExec(t, o, `select pg_try_advisory_lock(7)`); r.Rows[0][0] != true {
		t.Fatal("advisory lock 7 survived Reset")
	}
}

// TestNP36RowExprRefusals: CHECK constraints and ALTER ... USING refuse
// window functions and set-returning functions, as Postgres does, at
// definition time.
func TestNP36RowExprRefusals(t *testing.T) {
	d := openDB(t)
	exec(t, d, `create table t (id int primary key, n int)`)
	for q, want := range map[string]string{
		`create table w (id int primary key, n int check (n < row_number() over ()))`:  "window functions are not allowed in check constraints",
		`create table w (id int primary key, n int check (n < generate_series(1, 2)))`: "set-returning functions are not allowed in check constraints",
		`alter table t add constraint c check (n > lag(n) over ())`:                    "window functions are not allowed in check constraints",
		`alter table t alter column n type bigint using row_number() over ()`:          "window functions are not allowed in transform expressions",
		`alter table t alter column n type bigint using generate_series(1, n)`:         "set-returning functions are not allowed in transform expressions",
	} {
		if _, err := d.Exec(q); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s:\n err %v\nwant %q", q, err, want)
		}
	}
}

// TestNP36ArrayLiteralElements: ANY's array literal keeps the spaces
// inside a quoted element, refuses an unclosed quote, and reads '{}'
// as an empty array (x < ANY('{}') is false, not NULL).
func TestNP36ArrayLiteralElements(t *testing.T) {
	d := openDB(t)
	for q, want := range map[string]any{
		`select 'x' = any('{" x ", y}')`:     false,
		`select ' x ' = any('{" x ", y}')`:   true,
		`select 1 < any('{}'::int[])`:        false,
		`select 2 = any('{1, 2 ,3}'::int[])`: true,
	} {
		if res := exec(t, d, q); res.Rows[0][0] != want {
			t.Errorf("%s = %v, want %v", q, res.Rows[0][0], want)
		}
	}
	if _, err := d.Exec(`select 'x' = any('{"x, y}')`); err == nil || !strings.Contains(err.Error(), "malformed array literal") {
		t.Errorf("unclosed quote: %v", err)
	}
}

// TestNP36EscapeNUL: E-string escapes cannot produce a NUL byte. An
// octal escape keeps its value's low byte, as in Postgres.
func TestNP36EscapeNUL(t *testing.T) {
	d := openDB(t)
	for _, q := range []string{`select E'a\0b'`, `select E'a\x00b'`, `select E'\400'`} {
		if _, err := d.Exec(q); err == nil || !strings.Contains(err.Error(), "0x00") {
			t.Errorf("%s: %v", q, err)
		}
	}
	if res := exec(t, d, `select E'\500'`); res.Rows[0][0] != "@" {
		t.Errorf(`E'\500' = %q, want "@"`, res.Rows[0][0])
	}
}

// TestNP36Functions: timezone() and to_char() with ±infinity, to_char
// BC years, chr() of surrogates and out-of-range values, ascii(U+FFFD).
func TestNP36Functions(t *testing.T) {
	d := openDB(t)
	for q, want := range map[string]any{
		`select timezone('America/New_York', 'infinity'::timestamptz)::text`:         "infinity",
		`select timezone('America/New_York', '-infinity'::timestamptz)::text`:        "-infinity",
		`select to_char('infinity'::timestamp, 'YYYY') is null`:                      true,
		`select to_char('0001-01-01'::timestamp - interval '50 years', 'YYYY YY')`:   "0050 50",
		`select to_char('0001-01-01'::timestamp - interval '1 year', 'YYYY')`:        "0001",
		`select to_char('2024-07-04'::timestamp, 'YYYY YY')`:                         "2024 24",
		`select ascii(chr(65533))`:                                                   int64(65533),
		`select ascii('')`:                                                           int64(0),
		`select sign('NaN'::float8)`:                                                 0.0, // as in Postgres
		`select timezone('Asia/Tokyo', '2024-01-01 00:00:00+00'::timestamptz)::text`: "2024-01-01 09:00:00",
	} {
		res, err := d.Exec(q)
		if err != nil {
			t.Errorf("%s: %v", q, err)
			continue
		}
		got := res.Rows[0][0]
		if s, ok := got.(string); ok {
			got = strings.TrimSuffix(s, "+00")
		}
		if got != want {
			t.Errorf("%s = %#v, want %#v", q, got, want)
		}
	}
	for q, want := range map[string]string{
		`select chr(55296)`:   "requested character not valid for encoding: 55296",
		`select chr(-1)`:      "character number must be positive",
		`select chr(1114112)`: "requested character too large for encoding: 1114112",
	} {
		if _, err := d.Exec(q); err == nil || err.Error() != want {
			t.Errorf("%s: %v, want %q", q, err, want)
		}
	}
}

// TestNP36UpdateDuplicateAssignment: a second assignment to a column is
// refused whichever form the first took, DEFAULT included.
func TestNP36UpdateDuplicateAssignment(t *testing.T) {
	d := openDB(t)
	exec(t, d, `create table t (id int primary key, n int default 5)`)
	for _, q := range []string{
		`update t set n = n + 1, n = default`,
		`update t set n = default, n = n + 1`,
		`update t set n = 1, n = default`,
		`update t set n = 1, n = 2`,
	} {
		if _, err := d.Exec(q); err == nil || err.Error() != `multiple assignments to same column "n"` {
			t.Errorf("%s: %v", q, err)
		}
	}
}

// TestNP36RowConstructorParams: placeholders inside a row constructor
// are counted, so the statement is refused for the row, not for a
// parameter count that left them out.
func TestNP36RowConstructorParams(t *testing.T) {
	d := openDB(t)
	st, err := d.Prepare(`select ($1, $2)`)
	if err != nil {
		t.Fatal(err)
	}
	if st.NumParams() != 2 {
		t.Fatalf("NumParams = %d, want 2", st.NumParams())
	}
	if _, err := st.Exec(int64(1), int64(2)); err == nil || !strings.Contains(err.Error(), "row constructor") {
		t.Fatalf("exec: %v", err)
	}
}

// TestNP36WindowTypes: a window's result type comes from its typed
// argument, and a window with no FROM still has one.
func TestNP36WindowTypes(t *testing.T) {
	d := openDB(t)
	exec(t, d, `create table t (id int primary key, n int)`)
	for q, want := range map[string]bytdb.ColType{
		`select lag(1) over ()`:              bytdb.TInt,
		`select count(*) over ()`:            bytdb.TInt,
		`select lag(n + 0.5) over () from t`: bytdb.TNumeric,
	} {
		_, info := describeNP32(t, d, q)
		if len(info.Types) != 1 || info.Types[0] != want {
			t.Errorf("%s: types %v, want %s", q, info.Types, want)
		}
	}
}

// TestNP36DateZoneAndPKIndex: '…UTC'::date parses, and CREATE INDEX
// cannot take the primary key's name.
func TestNP36DateZoneAndPKIndex(t *testing.T) {
	d := openDB(t)
	if res := exec(t, d, `select '2024-01-02 UTC'::date::text, '2024-01-02 America/New_York'::date::text`); res.Rows[0][0] != "2024-01-02" || res.Rows[0][1] != "2024-01-02" {
		t.Fatalf("dates with zones: %v", res.Rows)
	}
	exec(t, d, `create table t (id int primary key, n int)`)
	if _, err := d.Exec(`create index t_pkey on t (n)`); err == nil || !strings.Contains(err.Error(), `relation "t_pkey" already exists`) {
		t.Fatalf("index named t_pkey: %v", err)
	}
}
