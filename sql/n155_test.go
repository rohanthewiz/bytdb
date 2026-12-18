package sql

// N-155: pg_typeof over a set-returning call keeps the call. The typing
// pass folds pg_typeof(x) to x's static type name, which is right for a
// scalar argument and wrong when the argument is what shapes the result:
// an aggregate or window call (kept since pg_typeof~static) and, here, a
// set-returning call, whose expansion vanished with the fold, so
// pg_typeof(generate_series(1, 3)) gave one row where Postgres gives
// three. The type names are bytdb's (bigint where Postgres says integer,
// the documented int-width gap); the row counts are Postgres 17's.

import "testing"

func TestN155PgTypeofKeepsSetFunction(t *testing.T) {
	d := openDB(t)
	wantRows(t, d, `select pg_typeof(generate_series(1, 3))`,
		[][]any{{"bigint"}, {"bigint"}, {"bigint"}})
	wantRows(t, d, `select pg_typeof(unnest(array['a', 'b'])), 'k'`,
		[][]any{{"text", "k"}, {"text", "k"}})
	// Inside an expression, beside another set function (lock-step), and
	// nested in one (stacked levels) the call still expands.
	wantRows(t, d, `select pg_typeof(generate_series(1, 2) + 1)`, [][]any{{"bigint"}, {"bigint"}})
	// The padded third row still names the type: the exhausted call is
	// a NULL of its type, and pg_typeof is not strict (as in Postgres).
	wantRows(t, d, `select pg_typeof(generate_series(1, 2)), generate_series(1, 3)`,
		[][]any{{"bigint", int64(1)}, {"bigint", int64(2)}, {"bigint", int64(3)}})
	wantRows(t, d, `select count(*) from (select pg_typeof(generate_series(1, generate_series(1, 2)))) s`,
		[][]any{{int64(3)}})
	// Per input row, and after an aggregate (ProjectSet above Agg).
	wantRows(t, d, `select x, pg_typeof(generate_series(1, x)) from (values (1), (2)) v(x) order by x`,
		[][]any{{int64(1), "bigint"}, {int64(2), "bigint"}, {int64(2), "bigint"}})
	wantRows(t, d, `select count(*), pg_typeof(generate_series(1, 2)) from (values (1), (2), (3)) v(x)`,
		[][]any{{int64(3), "bigint"}, {int64(3), "bigint"}})
	// An empty set gives no rows, not one row naming the type.
	wantRows(t, d, `select pg_typeof(generate_series(3, 1))`, [][]any{})
	// The scalar fold is unchanged: no set function, one row.
	wantRows(t, d, `select pg_typeof(1), pg_typeof('x'::text)`, [][]any{{"bigint", "text"}})
}

// The placement refusals now see the set function too: before, the fold
// removed it, and a WHERE or COALESCE over pg_typeof of one ran as if
// it were a constant. Postgres refuses both (0A000).
func TestN155PgTypeofSetFunctionPlacement(t *testing.T) {
	d := openDB(t)
	wantErr(t, d, `select 1 where pg_typeof(generate_series(1, 2))::text = 'bigint'`,
		"set-returning functions are not allowed in WHERE")
	wantErr(t, d, `select coalesce(pg_typeof(generate_series(1, 2))::text, 'x')`,
		"set-returning functions are not allowed in COALESCE")
}
