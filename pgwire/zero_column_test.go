package pgwire_test

import (
	"context"
	"testing"

	"github.com/jackc/pgx/v5"
)

// TestN150ZeroColumnWire: SELECT FROM t is a query over the wire too, in
// every protocol mode: a RowDescription of zero fields (Describe answers
// with it, not NoData), one empty DataRow per row, and SELECT n, as
// Postgres sends it. A client probing for existence with rows.Next()
// (or database/sql's QueryRow) then sees the rows; a bare
// CommandComplete read as none.
func TestN150ZeroColumnWire(t *testing.T) {
	ctx := context.Background()
	c := connect(t, startServer(t))
	mustExec(t, c, `create table zt (id int primary key, a int)`)
	mustExec(t, c, `insert into zt values (1, 10), (2, 20), (3, 20)`)
	modes := []pgx.QueryExecMode{pgx.QueryExecModeCacheStatement, pgx.QueryExecModeDescribeExec,
		pgx.QueryExecModeExec, pgx.QueryExecModeSimpleProtocol}
	cases := []struct {
		q    string
		args []any
		rows int
	}{
		{`select from zt`, nil, 3},
		{`select from zt where a = 20`, nil, 2},
		{`select from zt where a = $1`, []any{20}, 2},
		{`select from zt where a = 30`, nil, 0},
		{`select`, nil, 1},
		{`select from zt union all select from zt order by 1 limit 4`, nil, -1}, // ORDER BY 1 has no column: an error
	}
	for _, mode := range modes {
		for _, cs := range cases {
			rows, err := c.Query(ctx, cs.q, append([]any{mode}, cs.args...)...)
			if err != nil {
				if cs.rows >= 0 {
					t.Fatalf("mode %v %s: %v", mode, cs.q, err)
				}
				continue
			}
			n := 0
			for rows.Next() {
				if vals := rows.RawValues(); len(vals) != 0 {
					t.Errorf("mode %v %s: a row with %d values", mode, cs.q, len(vals))
				}
				n++
			}
			rows.Close()
			err = rows.Err()
			if cs.rows < 0 {
				if err == nil {
					t.Errorf("mode %v %s: no error", mode, cs.q)
				}
				continue
			}
			if err != nil {
				t.Fatalf("mode %v %s: %v", mode, cs.q, err)
			}
			if n != cs.rows || len(rows.FieldDescriptions()) != 0 {
				t.Errorf("mode %v %s: %d rows, %d fields; want %d rows, 0 fields",
					mode, cs.q, n, len(rows.FieldDescriptions()), cs.rows)
			}
			if tag := rows.CommandTag(); !tag.Select() || tag.RowsAffected() != int64(cs.rows) {
				t.Errorf("mode %v %s: tag %q", mode, cs.q, tag)
			}
		}
	}
	// A statement that is not a query still gets NoData: its Describe
	// reports no fields and Exec returns just its tag.
	sd, err := c.Prepare(ctx, "upd", `update zt set a = a where id = 1`)
	if err != nil {
		t.Fatal(err)
	}
	if len(sd.Fields) != 0 {
		t.Errorf("update described with %d fields", len(sd.Fields))
	}
}
