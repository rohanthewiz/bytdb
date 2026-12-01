package pgwire_test

// N-072 over the wire: a value past an integer or smallint column's
// width is 22003, whether it arrives as a literal, as quoted text, or
// as a binary parameter (pgx encodes a Go int64 as int8, which is how
// the column's placeholder is still described: results and parameters
// stay bigint, only the column bounds what it stores). information_schema
// reports the declared width.

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

func TestIntWidthOverWire(t *testing.T) {
	ctx := context.Background()
	c := connect(t, startServer(t))
	mustExec(t, c, `create table w (id int primary key, a int, b smallint)`)
	code := func(err error) string {
		var pe *pgconn.PgError
		if errors.As(err, &pe) {
			return pe.Code + " " + pe.Message
		}
		return fmt.Sprint("no PgError: ", err)
	}
	// A row for the UPDATE to reach (an UPDATE matching nothing writes
	// nothing and can't fail, in Postgres too).
	mustExec(t, c, `insert into w values (9, 0, 0)`)
	for _, mode := range []pgx.QueryExecMode{pgx.QueryExecModeDescribeExec, pgx.QueryExecModeExec, pgx.QueryExecModeSimpleProtocol} {
		for _, tc := range []struct {
			q    string
			args []any
			want string // for a parameter: its message in the extended protocol
			text string // and in the simple protocol, which inlines it as quoted text
		}{
			{`insert into w (id, a) values (1, 3000000000)`, nil, "22003 integer out of range", ""},
			{`insert into w (id, a) values (1, '3000000000')`, nil, `22003 value "3000000000" is out of range for type integer`, ""},
			{`insert into w (id, a) values ($1, $2)`, []any{1, int64(3000000000)}, "22003 integer out of range",
				`22003 value "3000000000" is out of range for type integer`},
			{`insert into w (id, b) values ($1, $2)`, []any{1, 40000}, "22003 smallint out of range",
				`22003 value "40000" is out of range for type smallint`},
			{`update w set b = $1`, []any{-40000}, "22003 smallint out of range",
				`22003 value "-40000" is out of range for type smallint`},
		} {
			_, err := c.Exec(ctx, tc.q, append([]any{mode}, tc.args...)...)
			want := tc.want
			if mode == pgx.QueryExecModeSimpleProtocol && tc.text != "" {
				want = tc.text
			}
			if got := code(err); got != want {
				t.Errorf("%v: %s %v: got %q, want %q", mode, tc.q, tc.args, got, want)
			}
		}
	}
	mustExec(t, c, `insert into w values ($1, $2, $3)`, 1, int64(2147483647), int16(-32768))
	var a, b int64
	if err := c.QueryRow(ctx, `select a, b from w where id = 1`).Scan(&a, &b); err != nil || a != 2147483647 || b != -32768 {
		t.Fatalf("edges: %d %d %v", a, b, err)
	}
	var dt string
	if err := c.QueryRow(ctx, `select string_agg(data_type, ',' order by ordinal_position) from information_schema.columns where table_name = 'w'`).Scan(&dt); err != nil || dt != "integer,integer,smallint" {
		t.Fatalf("data_type: %q %v", dt, err)
	}
}
