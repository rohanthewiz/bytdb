package sql

// N-100: jsonb input refuses numbers numeric cannot hold, through every
// SQL entry point (casts, INSERT, UPDATE), and the jsonb shape functions
// read numbers past float64's range. Postgres 17's answers; the shapes
// are also in sql/difftest/corpus/9l_jsonb_number_range.sql.

import (
	"strings"
	"testing"
)

func TestJSONBNumberRangeSQL(t *testing.T) {
	d := openDB(t)
	exec(t, d, `create table jr (id int primary key, j jsonb)`)
	for _, q := range []string{
		`select '1e131072'::jsonb`,
		`select '{"a": [1, {"b": 1e-16384}]}'::jsonb`,
		`insert into jr values (1, '[1.0e-16383]')`,
		`insert into jr values (2, '{"x": 10e131071}')`,
	} {
		_, err := d.Exec(q)
		if err == nil || !strings.Contains(err.Error(), "value overflows numeric format") {
			t.Errorf("%s: got %v", q, err)
		}
	}
	exec(t, d, `insert into jr values (3, '[1]')`)
	if _, err := d.Exec(`update jr set j = '1e131072' where id = 3`); err == nil {
		t.Error("update: expected overflow")
	}
	for _, c := range []struct{ q, want string }{
		{`select '[1e2, 0e131073, 1.50, 0.000e500000]'::jsonb`, "[100, 0, 1.50, 0]"},
		{`select '[0e131073]'::jsonb ->> 0`, "0"},
		{`select jsonb_typeof('1e131071'::jsonb), jsonb_typeof('1e400'::jsonb)`, "number number"},
		{`select jsonb_array_length('[1e400, 2]'::jsonb)`, "2"},
		{`select '1e131071'::jsonb = '1e131071'::jsonb`, "t"},
		{`select '0e131073'::numeric`, "0"},
		{`select j from jr`, "[1]"},
	} {
		res, err := d.Exec(c.q)
		if err != nil {
			t.Errorf("%s: %v", c.q, err)
			continue
		}
		if got := srfText(res); got != c.want {
			t.Errorf("%s: got %s, want %s", c.q, got, c.want)
		}
	}
}
