package pgwire_test

// N-147: a LIMIT/OFFSET placeholder inside a derived table, a CTE, a
// UNION chain in FROM or a subquery is described as bigint, as at the
// top level. It was left unknown, so pgx sent 3 as text and binding
// refused it ("LIMIT requires a non-negative integer", XX000).

import (
	"context"
	"testing"
)

func TestNestedLimitParams(t *testing.T) {
	c := connect(t, startServer(t))
	ctx := context.Background()
	for _, q := range []string{
		`create table wp (id int primary key, v int)`,
		`insert into wp select g, g % 5 from generate_series(1, 20) g`,
	} {
		if _, err := c.Exec(ctx, q); err != nil {
			t.Fatal(err)
		}
	}
	const oidInt8 = 20
	cases := []struct {
		q    string
		args []any
		want int64
	}{
		{`select count(*) from (select distinct v from wp limit $1) x`, []any{3}, 3},
		{`with c as (select v from wp limit $1) select count(*) from c`, []any{4}, 4},
		{`select count(*) from ((select id from wp union all select id from wp) limit $1 offset $2) x`, []any{7, 35}, 5},
		{`select count(*) from wp where id in (select id from wp order by id limit $1)`, []any{6}, 6},
		{`select (select id from wp order by id offset $1 limit 1)`, []any{9}, 10},
	}
	for _, tc := range cases {
		sd, err := c.PgConn().Prepare(ctx, "", tc.q, nil)
		if err != nil {
			t.Fatalf("%s: prepare: %v", tc.q, err)
		}
		for i, oid := range sd.ParamOIDs {
			if oid != oidInt8 {
				t.Errorf("%s: $%d described as OID %d, want %d", tc.q, i+1, oid, oidInt8)
			}
		}
		var got int64
		if err := c.QueryRow(ctx, tc.q, tc.args...).Scan(&got); err != nil {
			t.Errorf("%s: %v", tc.q, err)
			continue
		}
		if got != tc.want {
			t.Errorf("%s = %d, want %d", tc.q, got, tc.want)
		}
	}
	// UPDATE and DELETE subqueries take the same typing.
	tag, err := c.Exec(ctx, `delete from wp where id in (select id from wp order by id limit $1)`, 2)
	if err != nil || tag.RowsAffected() != 2 {
		t.Errorf("delete: %v %v", tag, err)
	}
	tag, err = c.Exec(ctx, `update wp set v = 0 where id in (select id from wp order by id desc limit $1)`, 3)
	if err != nil || tag.RowsAffected() != 3 {
		t.Errorf("update: %v %v", tag, err)
	}
}
