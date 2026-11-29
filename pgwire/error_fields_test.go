package pgwire_test

// N-062: integrity violations carry Postgres's object fields (schema,
// table, column, constraint), which clients read to map an error to
// its constraint without parsing the message. N-066: date and
// timestamp input errors carry datetime.c's SQLSTATEs.

import (
	"context"
	"errors"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"
)

func TestErrorObjectFields(t *testing.T) {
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
		{q: `insert into p values (1, 2, 1, 'b')`, code: "23505", table: "p", constraint: "p_pkey"},
		{q: `insert into p values (2, 1, 1, 'b')`, code: "23505", table: "p", constraint: "p_u_key"},
		{q: `insert into p values (2, 2, 1, 'a')`, code: "23505", table: "p", constraint: "p_nn_idx"},
		{q: `insert into p values (2, 2, -1, 'b')`, code: "23514", table: "p", constraint: "p_c_check"},
		{q: `update p set c = 0`, code: "23514", table: "p", constraint: "p_c_check"},
		{q: `alter table p add constraint big check (c > 100)`, code: "23514", table: "p", constraint: "big"},
		{q: `insert into p values (2, 2, 1, null)`, code: "23502", table: "p", column: "nn"},
		{q: `update p set nn = null`, code: "23502", table: "p", column: "nn"},
		// The FK's table is the referencing one on both sides, as in
		// Postgres; the child side's key names the child's columns.
		{q: `insert into ch values (2, 99)`, code: "23503", table: "ch", constraint: "ch_pid_fkey",
			detail: `Key (pid)=(99) is not present in table "p"`},
		{q: `delete from p where id = 1`, code: "23503", table: "ch", constraint: "ch_pid_fkey",
			detail: `Key (id)=(1) is still referenced from table "ch"`},
		{q: `alter table orphan add constraint orphan_fk foreign key (pid) references p(id)`,
			code: "23503", table: "orphan", constraint: "orphan_fk",
			detail: `Key (pid)=(42) is not present in table "p"`},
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
		if tc.detail != "" && pe.Detail != tc.detail {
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
