package pgwire_test

// N-058 over the wire: a narrowing integer cast out of range is 22003,
// as in Postgres, from a number and from text alike.

import (
	"context"
	"errors"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"
)

func TestIntCastRangeOverWire(t *testing.T) {
	ctx := context.Background()
	c := connect(t, startServer(t))
	for _, q := range []string{
		`select 3000000000::int4`,
		`select 40000::int2`,
		`select '3000000000'::int4`,
		`select '99999999999999999999'::int8`,
	} {
		_, err := c.Exec(ctx, q)
		var pe *pgconn.PgError
		if !errors.As(err, &pe) || pe.Code != "22003" {
			t.Errorf("%s: %v, want 22003", q, err)
		}
	}
	var n int64
	if err := c.QueryRow(ctx, `select 2147483647::int4`).Scan(&n); err != nil || n != 2147483647 {
		t.Errorf("in range: %d %v", n, err)
	}
}
