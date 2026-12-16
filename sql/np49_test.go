package sql

// Tests behind NP-49 (streamed SELECT results). The oracle is the
// materialized path itself: every query runs once through ExecStmtCtx
// and once through ExecStmtStream, and the rows the sink saw (copied,
// since the sink's row slice is lent) must equal Result.Rows, in order,
// with the same columns and types. Queries that must not stream are
// checked to have left the sink untouched and to return their Result
// whole. The rest pins the deliberate differences and the guards: an
// error part-way arrives after the rows before it, LIMIT stops the scan,
// a sink's own errors abort the statement, nothing nested streams, and
// a started stream is never retried.

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/rohanthewiz/bytdb"
	"github.com/rohanthewiz/serr"
)

// np49DB is a database with three tables: s (2,000 rows: id pk, k int
// indexed, v text, f float, nullable n), p (100 rows referenced by s.k
// % 100) and an empty table e.
func np49DB(t *testing.T) *DB {
	t.Helper()
	d := openDB(t)
	exec(t, d, `create table s (id int primary key, k int, v text, f float, n int)`)
	exec(t, d, `create index s_k on s (k)`)
	exec(t, d, `create table p (id int primary key, label text)`)
	exec(t, d, `create table e (id int primary key)`)
	var b strings.Builder
	for i := range 2000 {
		if i%500 == 0 {
			if b.Len() > 0 {
				exec(t, d, strings.TrimSuffix(b.String(), ","))
			}
			b.Reset()
			b.WriteString(`insert into s values `)
		}
		n := "null"
		if i%3 != 0 {
			n = fmt.Sprint(i % 7)
		}
		fmt.Fprintf(&b, "(%d, %d, 'v%d', %g, %s),", i, (i*37)%1000, i%50, float64(i)/4, n)
	}
	exec(t, d, strings.TrimSuffix(b.String(), ","))
	b.Reset()
	b.WriteString(`insert into p values `)
	for i := range 100 {
		fmt.Fprintf(&b, "(%d, 'p%d'),", i, i)
	}
	exec(t, d, strings.TrimSuffix(b.String(), ","))
	return d
}

// collectSink returns a sink that copies every row it is lent.
func collectSink(rows *[][]any, cols *[]string, types *[]bytdb.ColType) *RowSink {
	return &RowSink{
		Header: func(c []string, ts []bytdb.ColType) error {
			*cols, *types = c, ts
			return nil
		},
		Row: func(r []any) error {
			*rows = append(*rows, append([]any(nil), r...))
			return nil
		},
	}
}

// np49Run runs q (with args) both ways in fresh sessions and reports
// whether it streamed. Errors must agree (both or neither).
func np49Run(t *testing.T, d *DB, q string, args ...any) bool {
	t.Helper()
	st, err := d.Prepare(q)
	if err != nil {
		t.Fatalf("%s: %v", q, err)
	}
	ms := d.NewSession()
	defer ms.Close()
	want, werr := ms.ExecStmtCtx(context.Background(), st, args...)

	ss := d.NewSession()
	defer ss.Close()
	var rows [][]any
	var cols []string
	var types []bytdb.ColType
	sink := collectSink(&rows, &cols, &types)
	got, gerr := ss.ExecStmtStream(context.Background(), st, sink, args...)
	if (werr == nil) != (gerr == nil) {
		t.Fatalf("%s: materialized error %v, streamed error %v", q, werr, gerr)
	}
	if werr != nil {
		return sink.started
	}
	if !sink.started {
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("%s: not streamed, but the Result differs:\n got %#v\nwant %#v", q, got, want)
		}
		return false
	}
	if got.Rows != nil {
		t.Fatalf("%s: a streamed Result carries rows", q)
	}
	if !reflect.DeepEqual(cols, want.Cols) || !reflect.DeepEqual(types, want.Types) ||
		!reflect.DeepEqual(got.Cols, want.Cols) || !reflect.DeepEqual(got.Types, want.Types) {
		t.Fatalf("%s: header %v %v, want %v %v", q, cols, types, want.Cols, want.Types)
	}
	if len(rows) != len(want.Rows) {
		t.Fatalf("%s: streamed %d rows, materialized %d", q, len(rows), len(want.Rows))
	}
	for i := range rows {
		if !reflect.DeepEqual(rows[i], want.Rows[i]) {
			t.Fatalf("%s: row %d streamed %#v, materialized %#v", q, i, rows[i], want.Rows[i])
		}
	}
	return true
}

// TestNP49StreamMatchesMaterialized: streamed rows equal the
// materialized ones over every shape the plain path takes, and the
// shapes that must materialize do.
func TestNP49StreamMatchesMaterialized(t *testing.T) {
	d := np49DB(t)
	streams := []string{
		`select * from s`,
		`select id, v from s where k < 100`,
		`select id, v || '!' as w, f * 2, n + 1, 'lit', 7 from s`,
		`select * from s limit 10`,
		`select * from s limit 10 offset 1995`,
		`select * from s offset 1990`,
		`select * from s limit 5 offset 5000`,
		`select id from s order by id`, // the scan's own order: no sort
		`select id from s order by id desc limit 7`,
		`select * from s where id = 77`,
		`select * from s where id in (1, 5, 1999, 4000)`,
		`select * from e`,
		`select s.id, p.label from s join p on p.id = s.k % 100 where s.id < 300`,
		`select s.id, p.label from s left join p on p.id = s.n where s.id < 50`,
		`select a.id, b.id from p a, p b where a.id < 3 and b.id < 4`,
		`select id, (select label from p where p.id = s.n) from s where id < 40`,
		`select id from s where k in (select id * 10 from p)`,
		`select id from s where exists (select 1 from p where p.id = s.n)`,
		`select relname from pg_catalog.pg_class where relname like 's%'`,
		`select 1, 'x'`,
		`select case when n is null then 'none' else v end from s`,
	}
	for _, q := range streams {
		if !np49Run(t, d, q) {
			t.Errorf("%s: did not stream", q)
		}
	}
	materializes := []string{
		`select id from s order by v, id`,
		`select id from s order by f desc limit 3`,
		`select count(*) from s`,
		`select k % 10, count(*) from s group by 1`,
		`select distinct v from s`,
		`select id, row_number() over () from s where id < 10`,
		`select id from s where id < 3 union all select id from p where id < 3`,
		`with w as (select id from s where id < 5) select * from w`,
		`select * from (select id from s where id < 5) x`,
		`select generate_series(1, 3)`,
		`select * from s limit 0`,
		`delete from e`,
		`show statement_timeout`,
	}
	for _, q := range materializes {
		if np49Run(t, d, q) {
			t.Errorf("%s: streamed", q)
		}
	}
	// Parameters, in a prepared statement.
	if !np49Run(t, d, `select id, v from s where k = $1 or id = $2`, int64(37), int64(5)) {
		t.Error("parameterized select did not stream")
	}
	// A view and a sequence-writing select materialize.
	exec(t, d, `create view sv as select id from s where id < 4`)
	exec(t, d, `create sequence q`)
	if np49Run(t, d, `select * from sv`) {
		t.Error("a view streamed")
	}
	// nextval advances between the two runs, so only the sink is checked.
	ss := d.NewSession()
	defer ss.Close()
	st, _ := d.Prepare(`select nextval('q'), id from p where id < 3`)
	sink := &RowSink{Row: func([]any) error { return nil }}
	if res, err := ss.ExecStmtStream(context.Background(), st, sink); err != nil || sink.started || len(res.Rows) != 3 {
		t.Errorf("a sequence-writing select: %v, started %v", err, sink.started)
	}
}

// TestNP49StreamInBlock: a SELECT inside a transaction block streams
// and sees the block's own uncommitted writes.
func TestNP49StreamInBlock(t *testing.T) {
	d := np49DB(t)
	s := d.NewSession()
	defer s.Close()
	sessExec(t, s, `begin`)
	sessExec(t, s, `insert into e values (41), (42)`)
	st, _ := d.Prepare(`select id from e`)
	var rows [][]any
	var cols []string
	var types []bytdb.ColType
	sink := collectSink(&rows, &cols, &types)
	if _, err := s.ExecStmtStream(context.Background(), st, sink); err != nil {
		t.Fatal(err)
	}
	if !sink.started || !reflect.DeepEqual(rows, [][]any{{int64(41)}, {int64(42)}}) {
		t.Fatalf("streamed %v (started %v)", rows, sink.started)
	}
	sessExec(t, s, `rollback`)
}

// TestNP49StreamErrors: an evaluation error part-way delivers the rows
// before it, then fails; an error in a row OFFSET skips still fails the
// statement (it is evaluated, as Postgres evaluates it); the sink's own
// errors abort the statement with that error; the sink is reusable.
func TestNP49StreamErrors(t *testing.T) {
	d := np49DB(t)
	s := d.NewSession()
	defer s.Close()
	run := func(q string, sink *RowSink) error {
		st, err := d.Prepare(q)
		if err != nil {
			t.Fatal(err)
		}
		_, err = s.ExecStmtStream(context.Background(), st, sink)
		return err
	}
	var rows [][]any
	var cols []string
	var types []bytdb.ColType
	sink := collectSink(&rows, &cols, &types)
	err := run(`select id, 10 / (id - 500) from s`, sink)
	if err == nil || !strings.Contains(err.Error(), "division by zero") || len(rows) != 500 {
		t.Fatalf("got %d rows and %v; want 500 rows then division by zero", len(rows), err)
	}
	rows = nil
	if err := run(`select 10 / (id - 3) from s offset 10 limit 1`, sink); err == nil || len(rows) != 0 {
		t.Fatalf("an error in an OFFSET row: %d rows, %v", len(rows), err)
	}

	// The sink's errors.
	boom := errors.New("boom")
	n := 0
	rowErr := &RowSink{Row: func([]any) error {
		if n++; n == 3 {
			return boom
		}
		return nil
	}}
	if err := run(`select * from s`, rowErr); !errors.Is(err, boom) || n != 3 {
		t.Fatalf("a Row error: %v after %d rows", err, n)
	}
	hdrErr := &RowSink{
		Header: func([]string, []bytdb.ColType) error { return serr.New("shape changed") },
		Row:    func([]any) error { t.Fatal("a row after a Header error"); return nil },
	}
	if err := run(`select * from s`, hdrErr); err == nil || !strings.Contains(err.Error(), "shape changed") {
		t.Fatalf("a Header error: %v", err)
	}
	// The same sink, used again: started afresh, rows delivered.
	rows = nil
	if err := run(`select id from s where id < 3`, sink); err != nil || len(rows) != 3 {
		t.Fatalf("reused sink: %d rows, %v", len(rows), err)
	}
	if err := run(`select count(*) from s`, sink); err != nil || sink.started {
		t.Fatalf("a materialized statement left the reused sink started (%v)", err)
	}
	// After an aborting error the session is still usable (autocommit).
	if err := run(`select 1`, sink); err != nil {
		t.Fatal(err)
	}
}

// TestNP49StreamStopsAtLimit: LIMIT ends the scan, not just the output:
// with a row-counting Row and an error planted after the limit, the
// statement succeeds having produced only the rows asked for.
func TestNP49StreamStopsAtLimit(t *testing.T) {
	d := np49DB(t)
	s := d.NewSession()
	defer s.Close()
	st, _ := d.Prepare(`select 10 / (id - 100) from s limit 50 offset 20`)
	n := 0
	sink := &RowSink{Row: func([]any) error { n++; return nil }}
	if _, err := s.ExecStmtStream(context.Background(), st, sink); err != nil || n != 50 {
		t.Fatalf("%d rows, %v; want 50 and no error (row 100 is never evaluated)", n, err)
	}
}

// TestNP49NoRetryAfterStreaming: an optimistic conflict injected after a
// streamed SELECT surfaces instead of re-running it, which would deliver
// its rows twice. A materialized statement still retries.
func TestNP49NoRetryAfterStreaming(t *testing.T) {
	d := np49DB(t)
	s := d.NewSession()
	defer s.Close()
	defer testInjectConflicts.Store(0)
	st, _ := d.Prepare(`select id from s where id < 4`)
	n := 0
	sink := &RowSink{Row: func([]any) error { n++; return nil }}
	testInjectConflicts.Store(1)
	_, err := s.ExecStmtStream(context.Background(), st, sink)
	if !errors.Is(err, bytdb.ErrTxConflict) || n != 4 {
		t.Fatalf("%d rows delivered, %v; want 4 and the conflict", n, err)
	}
	testInjectConflicts.Store(1)
	agg, _ := d.Prepare(`select count(*) from s`)
	res, err := s.ExecStmtStream(context.Background(), agg, sink)
	if err != nil || res.Rows[0][0] != int64(2000) {
		t.Fatalf("a materialized statement under one injected conflict: %v, %v", res, err)
	}
}

// TestNP49NestedNeverStreams: statements that run a SELECT inside
// themselves keep it to themselves. INSERT ... SELECT inserts every row
// and the sink hears nothing.
func TestNP49NestedNeverStreams(t *testing.T) {
	d := np49DB(t)
	s := d.NewSession()
	defer s.Close()
	exec(t, d, `create table c (id int primary key)`)
	st, _ := d.Prepare(`insert into c select id from s where id < 100`)
	sink := &RowSink{Row: func([]any) error { t.Fatal("INSERT ... SELECT streamed"); return nil }}
	res, err := s.ExecStmtStream(context.Background(), st, sink)
	if err != nil || res.RowsAffected != 100 || sink.started {
		t.Fatalf("%v, %v, started %v", res, err, sink.started)
	}
}

// BenchmarkNP49Scan2k compares a 2,000-row scan materialized and
// streamed into a sink that only counts.
func BenchmarkNP49Scan2k(b *testing.B) {
	e, err := bytdb.Open(filepath.Join(b.TempDir(), "bench.db"), bytdb.WithSyncNever())
	if err != nil {
		b.Fatal(err)
	}
	defer e.Close()
	d := New(e)
	exec2 := func(q string) {
		if _, err := d.Exec(q); err != nil {
			b.Fatal(err)
		}
	}
	exec2(`create table s (id int primary key, v text, f float)`)
	var sb strings.Builder
	sb.WriteString(`insert into s values `)
	for i := range 2000 {
		fmt.Fprintf(&sb, "(%d, 'v%d', %d.5),", i, i, i)
	}
	exec2(strings.TrimSuffix(sb.String(), ","))
	st, _ := d.Prepare(`select id, v, f from s`)
	s := d.NewSession()
	defer s.Close()
	ctx := context.Background()
	b.Run("materialized", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			if _, err := s.ExecStmtCtx(ctx, st); err != nil {
				b.Fatal(err)
			}
		}
	})
	b.Run("streamed", func(b *testing.B) {
		n := 0
		sink := &RowSink{Row: func([]any) error { n++; return nil }}
		b.ReportAllocs()
		for b.Loop() {
			if _, err := s.ExecStmtStream(ctx, st, sink); err != nil {
				b.Fatal(err)
			}
		}
	})
}
