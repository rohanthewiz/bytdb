package sql

// N-072: columns keep their declared integer width. Messages, catalog
// rows and ALTER outcomes below are Postgres 16's (probed 2026-12-01 on
// postgres:16), except where a comment says otherwise.

import (
	"strings"
	"testing"
)

func TestIntWidthDDLAndCatalogs(t *testing.T) {
	d := openDB(t)
	exec(t, d, `create table w (a int, b smallint, c bigint, d serial, e smallserial, f bigserial,
		g int4, h int2, i int8, j integer, k serial4, l serial2, m serial8, primary key (d))`)
	// Every spelling lands on the width Postgres gives it, in
	// information_schema (data_type, udt_name, precision in bits) and in
	// pg_attribute (type oid, attlen, and format_type over them).
	got := rowsText(exec(t, d, `select column_name, data_type, udt_name, numeric_precision, numeric_precision_radix, numeric_scale
		from information_schema.columns where table_name = 'w' order by ordinal_position`))
	want := "a integer int4 32 2 0 | b smallint int2 16 2 0 | c bigint int8 64 2 0 | " +
		"d integer int4 32 2 0 | e smallint int2 16 2 0 | f bigint int8 64 2 0 | " +
		"g integer int4 32 2 0 | h smallint int2 16 2 0 | i bigint int8 64 2 0 | " +
		"j integer int4 32 2 0 | k integer int4 32 2 0 | l smallint int2 16 2 0 | m bigint int8 64 2 0"
	if got != want {
		t.Errorf("information_schema.columns\n got %s\nwant %s", got, want)
	}
	got = rowsText(exec(t, d, `select attname, atttypid, attlen, format_type(atttypid, atttypmod)
		from pg_attribute where attrelid = 'w'::regclass and attnum > 0 order by attnum`))
	want = "a 23 4 integer | b 21 2 smallint | c 20 8 bigint | d 23 4 integer | e 21 2 smallint | " +
		"f 20 8 bigint | g 23 4 integer | h 21 2 smallint | i 20 8 bigint | j 23 4 integer | " +
		"k 23 4 integer | l 21 2 smallint | m 20 8 bigint"
	if got != want {
		t.Errorf("pg_attribute\n got %s\nwant %s", got, want)
	}
	// The pg_type join psql and ORMs use.
	got = rowsText(exec(t, d, `select a.attname, t.typname from pg_attribute a join pg_type t on t.oid = a.atttypid
		where a.attrelid = 'w'::regclass and a.attname in ('a', 'b', 'c') order by a.attnum`))
	if got != "a int4 | b int2 | c int8" {
		t.Errorf("pg_type join: %s", got)
	}
	// ADD COLUMN keeps the width too.
	exec(t, d, `alter table w add column n smallint`)
	if got := rowsText(exec(t, d, `select data_type from information_schema.columns where table_name = 'w' and column_name = 'n'`)); got != "smallint" {
		t.Errorf("added column: %s", got)
	}
}

func TestIntWidthWrites(t *testing.T) {
	d := openDB(t)
	exec(t, d, `create table w (id int primary key, a int, b smallint, c bigint)`)
	exec(t, d, `insert into w values (1, 2147483647, 32767, 9223372036854775807), (2, -2147483648, -32768, -9223372036854775808)`)
	for _, c := range []struct{ q, want string }{
		// A number past the width is the write check's error; quoted
		// text is the type's input, which names the value.
		{`insert into w (id, a) values (3, 3000000000)`, "integer out of range"},
		{`insert into w (id, a) values (3, '3000000000')`, `value "3000000000" is out of range for type integer`},
		{`insert into w (id, b) values (3, 40000)`, "smallint out of range"},
		{`insert into w (id, b) values (3, '40000')`, `value "40000" is out of range for type smallint`},
		{`insert into w (id, a) values (3, 2147483648)`, "integer out of range"},
		{`insert into w (id, b) values (3, -32769)`, "smallint out of range"},
		{`insert into w (id, a) values (3, '1.5')`, "invalid input syntax for type integer"},
		// Arithmetic is bigint here, so a + 1 at the edge is only caught
		// by the column: the same message Postgres's int4 overflow gives.
		{`update w set a = a + 1 where id = 1`, "integer out of range"},
		{`update w set b = b * 2`, "smallint out of range"},
		{`insert into w (id, a) select 9, c from w where id = 1`, "integer out of range"},
		{`insert into w (id, a) values (1, 0) on conflict (id) do update set a = 2147483648`, "integer out of range"},
		// The primary key is an int column like any other.
		{`insert into w (id) values (2147483648)`, "integer out of range"},
	} {
		if msg := execErr(t, d, c.q); !strings.Contains(msg, c.want) {
			t.Errorf("%s: %q, want %q", c.q, msg, c.want)
		}
	}
	// Nothing above got in, and a multi-row insert fails as a whole.
	if msg := execErr(t, d, `insert into w (id, b) values (10, 1), (11, 40000)`); !strings.Contains(msg, "smallint out of range") {
		t.Errorf("multi-row: %q", msg)
	}
	if got := rowsText(exec(t, d, `select id, a, b from w order by id`)); got != "1 2147483647 32767 | 2 -2147483648 -32768" {
		t.Errorf("rows after the refusals: %s", got)
	}
	// Values in range keep working through every path, and bigint
	// takes the full range.
	exec(t, d, `update w set a = a - 1, b = b - 1 where id = 1`)
	exec(t, d, `insert into w (id, a, b, c) values (3, '12', '-7', '9223372036854775807')`)
	if got := rowsText(exec(t, d, `select a, b, c from w where id = 3`)); got != "12 -7 9223372036854775807" {
		t.Errorf("in-range text: %s", got)
	}
}

func TestIntWidthDefaults(t *testing.T) {
	d := openDB(t)
	// A quoted default is the type's input, checked at CREATE; an
	// unquoted one is a bigint constant, refused only when it's used.
	if msg := execErr(t, d, `create table d1 (a smallint default '40000')`); !strings.Contains(msg, `value "40000" is out of range for type smallint`) {
		t.Errorf("quoted default: %q", msg)
	}
	exec(t, d, `create table d2 (id int primary key, a int default 3000000000)`)
	if msg := execErr(t, d, `insert into d2 (id) values (1)`); !strings.Contains(msg, "integer out of range") {
		t.Errorf("unquoted default at insert: %q", msg)
	}
	// An integer identity column is bounded by the column (Postgres says
	// its sequence reached its maximum instead; both are refusals).
	exec(t, d, `create table d3 (id smallserial primary key, n int)`)
	exec(t, d, `alter table d3 alter column id restart with 32767`)
	exec(t, d, `insert into d3 (n) values (1)`)
	if msg := execErr(t, d, `insert into d3 (n) values (2)`); !strings.Contains(msg, "smallint out of range") {
		t.Errorf("identity past smallint: %q", msg)
	}
}

func TestIntWidthAlterType(t *testing.T) {
	d := openDB(t)
	exec(t, d, `create table a (id int primary key, n bigint)`)
	exec(t, d, `insert into a values (1, 3000000000), (2, 5)`)
	// Narrowing checks the rows; USING may bring them in range.
	if msg := execErr(t, d, `alter table a alter column n type integer`); !strings.Contains(msg, "integer out of range") {
		t.Errorf("narrowing: %q", msg)
	}
	if got := rowsText(exec(t, d, `select data_type from information_schema.columns where table_name = 'a' and column_name = 'n'`)); got != "bigint" {
		t.Errorf("type after a failed narrowing: %s", got)
	}
	exec(t, d, `alter table a alter column n type integer using n / 2`)
	if got := rowsText(exec(t, d, `select n from a order by id`)); got != "1500000000 | 2" {
		t.Errorf("after USING: %s", got)
	}
	if msg := execErr(t, d, `insert into a values (3, 2147483648)`); !strings.Contains(msg, "integer out of range") {
		t.Errorf("write after narrowing: %q", msg)
	}
	// A narrower cast in USING is a real conversion, not a no-op.
	if msg := execErr(t, d, `alter table a alter column n type integer using n::smallint`); !strings.Contains(msg, "smallint out of range") {
		t.Errorf("narrower USING cast: %q", msg)
	}
	// Widening, and narrowing through an identity USING, both work.
	exec(t, d, `alter table a alter column n type bigint`)
	exec(t, d, `insert into a values (3, 2147483648)`)
	exec(t, d, `delete from a where id = 3`)
	exec(t, d, `alter table a alter column n type int4 using n::int4`)
	if got := rowsText(exec(t, d, `select udt_name from information_schema.columns where table_name = 'a' and column_name = 'n'`)); got != "int4" {
		t.Errorf("after identity USING narrowing: %s", got)
	}
	// A foreign-key column changes width; Postgres allows it too.
	exec(t, d, `create table c (id int primary key, aid int references a (id))`)
	exec(t, d, `insert into c values (1, 2)`)
	exec(t, d, `alter table c alter column aid type bigint`)
	exec(t, d, `alter table a alter column id type smallint`)
	if msg := execErr(t, d, `insert into c values (2, 99)`); !strings.Contains(msg, "foreign key") {
		t.Errorf("FK still enforced after width changes: %q", msg)
	}
}
