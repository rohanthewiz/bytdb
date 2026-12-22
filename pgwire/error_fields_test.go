package pgwire_test

// N-062: integrity violations carry Postgres's object fields (schema,
// table, column, constraint), which clients read to map an error to
// its constraint without parsing the message. N-066: date and
// timestamp input errors carry datetime.c's SQLSTATEs. N-073: their
// DETAIL is Postgres's sentence.

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"
)

func TestErrorObjectFields(t *testing.T) {
	const none = "(no detail)" // a case whose DETAIL must be empty
	ctx := context.Background()
	c := connect(t, startServer(t))
	mustExec(t, c, `create table p (id int primary key, u int unique, c int check (c > 0), nn text not null)`)
	mustExec(t, c, `create unique index p_nn_idx on p (nn)`)
	mustExec(t, c, `create table ch (id int primary key, pid int references p(id))`)
	mustExec(t, c, `insert into p values (1, 1, 1, 'a')`)
	mustExec(t, c, `insert into ch values (1, 1)`)
	mustExec(t, c, `create table orphan (id int primary key, pid int)`)
	mustExec(t, c, `insert into orphan values (1, 42)`)

	cases := []struct {
		q                               string
		code, table, column, constraint string
		detail                          string // "" = don't check
	}{
		// DETAIL is Postgres 16's for each (N-073): the key for a unique
		// violation, the new row for not-null and check, nothing for
		// ADD CHECK over existing rows.
		{q: `insert into p values (1, 2, 1, 'b')`, code: "23505", table: "p", constraint: "p_pkey",
			detail: `Key (id)=(1) already exists.`},
		{q: `insert into p values (2, 1, 1, 'b')`, code: "23505", table: "p", constraint: "p_u_key",
			detail: `Key (u)=(1) already exists.`},
		{q: `insert into p values (2, 2, 1, 'a')`, code: "23505", table: "p", constraint: "p_nn_idx",
			detail: `Key (nn)=(a) already exists.`},
		{q: `insert into p values (2, 2, -1, 'b')`, code: "23514", table: "p", constraint: "p_c_check",
			detail: `Failing row contains (2, 2, -1, b).`},
		{q: `update p set c = 0`, code: "23514", table: "p", constraint: "p_c_check",
			detail: `Failing row contains (1, 1, 0, a).`},
		{q: `alter table p add constraint big check (c > 100)`, code: "23514", table: "p", constraint: "big",
			detail: none},
		{q: `insert into p values (2, 2, 1, null)`, code: "23502", table: "p", column: "nn",
			detail: `Failing row contains (2, 2, 1, null).`},
		{q: `update p set nn = null`, code: "23502", table: "p", column: "nn",
			detail: `Failing row contains (1, 1, 1, null).`},
		// The FK's table is the referencing one on both sides, as in
		// Postgres; the child side's key names the child's columns.
		{q: `insert into ch values (2, 99)`, code: "23503", table: "ch", constraint: "ch_pid_fkey",
			detail: `Key (pid)=(99) is not present in table "p".`},
		{q: `delete from p where id = 1`, code: "23503", table: "ch", constraint: "ch_pid_fkey",
			detail: `Key (id)=(1) is still referenced from table "ch".`},
		{q: `alter table orphan add constraint orphan_fk foreign key (pid) references p(id)`,
			code: "23503", table: "orphan", constraint: "orphan_fk",
			detail: `Key (pid)=(42) is not present in table "p".`},
	}
	for _, tc := range cases {
		_, err := c.Exec(ctx, tc.q)
		var pe *pgconn.PgError
		if !errors.As(err, &pe) {
			t.Fatalf("%s: %v, want a PgError", tc.q, err)
		}
		if pe.Code != tc.code {
			t.Errorf("%s: code %s, want %s", tc.q, pe.Code, tc.code)
		}
		if pe.SchemaName != "public" || pe.TableName != tc.table ||
			pe.ColumnName != tc.column || pe.ConstraintName != tc.constraint {
			t.Errorf("%s: schema %q table %q column %q constraint %q, want public %q %q %q",
				tc.q, pe.SchemaName, pe.TableName, pe.ColumnName, pe.ConstraintName,
				tc.table, tc.column, tc.constraint)
		}
		switch {
		case tc.detail == none && pe.Detail != "":
			t.Errorf("%s: detail %q, want none", tc.q, pe.Detail)
		case tc.detail != "" && tc.detail != none && pe.Detail != tc.detail:
			t.Errorf("%s: detail %q, want %q", tc.q, pe.Detail, tc.detail)
		}
	}

	// Outside class 23 the fields stay empty, as Postgres leaves them
	// for an undefined table or a syntax error.
	for _, q := range []string{`select * from nope`, `select 1 +`, `select nosuch from p`} {
		_, err := c.Exec(ctx, q)
		var pe *pgconn.PgError
		if !errors.As(err, &pe) {
			t.Fatalf("%s: %v", q, err)
		}
		if pe.SchemaName != "" || pe.TableName != "" || pe.ColumnName != "" || pe.ConstraintName != "" {
			t.Errorf("%s (%s): object fields set: %q %q %q %q", q, pe.Code,
				pe.SchemaName, pe.TableName, pe.ColumnName, pe.ConstraintName)
		}
	}
}

func TestDatetimeInputCodes(t *testing.T) {
	ctx := context.Background()
	c := connect(t, startServer(t))
	mustExec(t, c, `create table ev (id int primary key, d date, ts timestamp)`)
	cases := []struct {
		q    string
		args []any
		code string
	}{
		{`select 'x'::date`, nil, "22007"},
		{`select date 'x'`, nil, "22007"},
		{`select 'x'::timestamp`, nil, "22007"},
		{`select 'x'::timestamptz`, nil, "22007"},
		{`insert into ev values (1, 'nope', null)`, nil, "22007"},
		{`insert into ev values (1, $1, null)`, []any{"nope"}, "22007"},
		{`insert into ev values (1, null, $1)`, []any{"nope"}, "22007"},
		// A well-formed value with a field out of range is a field
		// overflow, 22008.
		{`select '2024-13-01'::date`, nil, "22008"},
		{`select '2024-02-30'::date`, nil, "22008"},
		{`select '2024-01-01 25:00'::timestamp`, nil, "22008"},
		{`insert into ev values (1, '2023-02-29', null)`, nil, "22008"},
		// Interval input already reported 22007 (N-053).
		{`select 'x'::interval`, nil, "22007"},
	}
	for _, tc := range cases {
		_, err := c.Exec(ctx, tc.q, tc.args...)
		var pe *pgconn.PgError
		if !errors.As(err, &pe) || pe.Code != tc.code {
			t.Errorf("%s %v: %v, want %s", tc.q, tc.args, err, tc.code)
		}
	}
	// Leap day in a leap year is fine.
	mustExec(t, c, `insert into ev values (1, '2024-02-29', '2024-02-29 23:59:59')`)
}

// TestContextDetailOnce: outside class 23 the context fields ride in
// DETAIL, each once, though both the error and its statement's wrapper
// name the table (N-177).
func TestContextDetailOnce(t *testing.T) {
	c := connect(t, startServer(t))
	mustExec(t, c, `create table tools (id int primary key, code varchar(6))`)
	_, err := c.Exec(context.Background(), `insert into tools values (1, 'too long')`)
	var pe *pgconn.PgError
	if !errors.As(err, &pe) {
		t.Fatalf("%v, want a PgError", err)
	}
	if want := "table: tools, column: code, op: insert"; pe.Code != "22001" || pe.Detail != want {
		t.Errorf("code %s detail %q, want 22001 %q", pe.Code, pe.Detail, want)
	}
}

// TestIntegrityDetailText (N-073): DETAIL renders values as Postgres's
// output functions do and clips a failing row's long values at 64
// bytes on a character boundary, while a key is never clipped. Every
// expectation is Postgres 16's output for the same statements (probed
// 2026-12-01 on postgres:16).
func TestIntegrityDetailText(t *testing.T) {
	ctx := context.Background()
	c := connect(t, startServer(t))
	mustExec(t, c, `create table u (id int primary key, a text unique, b int not null, c timestamptz,
		d interval, e numeric, f text, g bool, h bytea, check (b > 0))`)
	mustExec(t, c, `create unique index u_be on u (b, e)`)
	mustExec(t, c, `insert into u values (1, 'x', 1, '2024-01-01 10:00+00', '1 day', 1.50, repeat('z', 100), true, '\x0102')`)
	mustExec(t, c, `create table arr (id int primary key, x text[], j jsonb, m money, n int not null)`)
	mustExec(t, c, `create table k (a text primary key)`)
	mustExec(t, c, `insert into k values (repeat('z', 100))`)
	z64 := strings.Repeat("z", 64)
	cases := []struct{ q, detail string }{
		{`insert into u values (2, 'x', 2, null, null, null, null, null, null)`, `Key (a)=(x) already exists.`},
		{`insert into u values (3, 'q', 1, null, null, 1.50, null, null, null)`, `Key (b, e)=(1, 1.50) already exists.`},
		{`insert into u values (4, 'w', null, '2024-01-01 10:00+00', '1 day', 2.5, repeat('é', 100), false, '\xff')`,
			`Failing row contains (4, w, null, 2024-01-01 10:00:00+00, 1 day, 2.5, ` + strings.Repeat("é", 32) + `..., f, \xff).`},
		{`insert into u values (5, 'v', -1, null, '-1 day', 1e30, 'it''s, "q"', null, null)`,
			`Failing row contains (5, v, -1, null, -1 days, 1000000000000000000000000000000, it's, "q", null, null).`},
		{`update u set b = null where id = 1`,
			`Failing row contains (1, x, null, 2024-01-01 10:00:00+00, 1 day, 1.50, ` + z64 + `..., t, \x0102).`},
		{`update u set b = 0 where id = 1`,
			`Failing row contains (1, x, 0, 2024-01-01 10:00:00+00, 1 day, 1.50, ` + z64 + `..., t, \x0102).`},
		{`insert into u values (6, null, 7, null, null, null, null, null, null), (6, null, 8, null, null, null, null, null, null)`,
			`Key (id)=(6) already exists.`},
		{`insert into u (id, a, b) values (1, 'x', 1) on conflict (id) do update set a = 'x2', b = -5`,
			`Failing row contains (1, x2, -5, 2024-01-01 10:00:00+00, 1 day, 1.50, ` + z64 + `..., t, \x0102).`},
		// jsonb prints as Postgres's jsonb output, not as its stored
		// compact canonical form, the same text a SELECT returns (N-098).
		{`insert into arr values (1, '{a,"b c"}', '{"k": [1, 2]}', 5, null)`,
			`Failing row contains (1, {a,"b c"}, {"k": [1, 2]}, $5.00, null).`},
		{`insert into k values (repeat('z', 100))`, `Key (a)=(` + strings.Repeat("z", 100) + `) already exists.`},
	}
	for _, tc := range cases {
		_, err := c.Exec(ctx, tc.q)
		var pe *pgconn.PgError
		if !errors.As(err, &pe) {
			t.Fatalf("%s: %v, want a PgError", tc.q, err)
		}
		if pe.Detail != tc.detail {
			t.Errorf("%s:\n detail %q\n   want %q", tc.q, pe.Detail, tc.detail)
		}
	}
}
