package sql

// N-058: the narrowing integer casts range-check as Postgres's do,
// while the value keeps bytdb's one int64 representation.

import (
	"strings"
	"testing"
)

func TestIntCastRange(t *testing.T) {
	d := openDB(t)
	// The bounds themselves pass, from every source kind.
	for _, q := range []string{
		`select 2147483647::int4, (-2147483648)::int4, 2147483647::integer, 2147483647::int`,
		`select 32767::int2, (-32768)::smallint`,
		`select '2147483647'::int4, ' -32768 '::int2`,
		`select 2147483647.4::int4, 32767.0::float8::int2`,
		`select 3000000000::bigint, 3000000000::int8, '3000000000'::bigint`,
		`select 3000000000::oid`,
	} {
		res := exec(t, d, q)
		for i, v := range res.Rows[0] {
			if _, ok := v.(int64); !ok {
				t.Errorf("%s: column %d is %T, want int64", q, i, v)
			}
		}
	}
	for _, c := range []struct{ q, err string }{
		{`select 3000000000::int4`, "integer out of range"},
		{`select 2147483648::integer`, "integer out of range"},
		{`select (-2147483649)::int`, "integer out of range"},
		{`select 3e9::int4`, "integer out of range"},
		{`select 3000000000.5::int4`, "integer out of range"},
		{`select 1e300::int4`, "integer out of range"},
		{`select 1e300::int8`, "bigint out of range"},
		{`select cast(40000 as smallint)`, "smallint out of range"},
		{`select (-32769)::int2`, "smallint out of range"},
		{`select 40000.0::float8::int2`, "smallint out of range"},
		// Text input names the value, as int4in does.
		{`select '3000000000'::int4`, `value "3000000000" is out of range for type integer`},
		{`select '70000'::int2`, `value "70000" is out of range for type smallint`},
		{`select '99999999999999999999'::int8`, `value "99999999999999999999" is out of range for type bigint`},
		// And a malformed one names the type as Postgres spells it.
		{`select 'x'::int4`, "invalid input syntax for type integer"},
		{`select 'x'::int2`, "invalid input syntax for type smallint"},
		{`select 'x'::int8`, "invalid input syntax for type bigint"},
	} {
		if _, err := d.Exec(c.q); err == nil || !strings.Contains(err.Error(), c.err) {
			t.Errorf("%s: %v, want %q", c.q, err, c.err)
		}
	}
	// Column values are checked per row.
	exec(t, d, `create table big (id int primary key, v bigint)`)
	exec(t, d, `insert into big values (1, 5), (2, 3000000000)`)
	if res := exec(t, d, `select v::int4 from big where id = 1`); res.Rows[0][0] != int64(5) {
		t.Errorf("in-range column cast: %v", res.Rows)
	}
	if _, err := d.Exec(`select v::int4 from big`); err == nil || !strings.Contains(err.Error(), "integer out of range") {
		t.Errorf("out-of-range column cast: %v", err)
	}
}
