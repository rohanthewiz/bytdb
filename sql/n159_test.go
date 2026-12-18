package sql

// N-159: the rest of the type names bytdb's cast reads are typed
// literals too, int4 '5', double precision '1.5', char(1) 'x', name 'x',
// regclass 'pg_class', as Postgres reads them. Each literal is the cast
// of its string, so each is pinned against its '...'::type spelling:
// same value, same static type, same column name. The one exception is
// a bare bit '101', which keeps the string's length (the constant
// B'101') where the cast '101'::bit is bit(1). Values and names were
// checked against Postgres 17; the modifiers bytdb does not apply
// (char(1), varchar(2)) are given strings they would not change.

import (
	"reflect"
	"testing"

	"github.com/rohanthewiz/bytdb"
)

func TestN159TypedLiteralIsItsCast(t *testing.T) {
	d := openDB(t)
	for _, c := range []struct{ lit, cast string }{
		{`int2 '5'`, `'5'::int2`},
		{`int4 '5'`, `'5'::int4`},
		{`int8 '5'`, `'5'::int8`},
		{`dec '1.5'`, `'1.5'::dec`},
		{`dec(10,2) '1.234'`, `'1.234'::dec(10,2)`},
		{`float '1.5'`, `'1.5'::float`},
		{`float(24) '1.5'`, `'1.5'::float(24)`},
		{`float(53) '1.5'`, `'1.5'::float(53)`},
		{`double precision '1.5'`, `'1.5'::double precision`},
		{`char 'x'`, `'x'::char`},
		{`char(1) 'x'`, `'x'::char(1)`},
		{`character 'x'`, `'x'::character`},
		{`character(2) 'x'`, `'x'::character(2)`},
		{`character varying 'ab'`, `'ab'::character varying`},
		{`character varying(2) 'ab'`, `'ab'::character varying(2)`},
		{`char varying(2) 'ab'`, `'ab'::char varying(2)`},
		{`bpchar 'x'`, `'x'::bpchar`},
		{`name 'x'`, `'x'::name`},
		{`bit(3) '101'`, `'101'::bit(3)`},
		{`bit(2) '101'`, `'101'::bit(2)`},
		{`bit varying '101'`, `'101'::bit varying`},
		{`bit varying(5) '101'`, `'101'::bit varying(5)`},
		{`varbit '101'`, `'101'::varbit`},
		{`oid '5'`, `'5'::oid`},
		{`regclass 'pg_class'`, `'pg_class'::regclass`},
		{`regtype 'int4'`, `'int4'::regtype`},
	} {
		l := exec(t, d, `select `+c.lit)
		k := exec(t, d, `select `+c.cast)
		if !reflect.DeepEqual(l.Rows, k.Rows) || !reflect.DeepEqual(l.Types, k.Types) ||
			!reflect.DeepEqual(l.Cols, k.Cols) {
			t.Errorf("%s: %v %v %v\n  cast %s: %v %v %v", c.lit, l.Rows, l.Types, l.Cols,
				c.cast, k.Rows, k.Types, k.Cols)
		}
	}
	// The column names are Postgres 17's for the same literals.
	res := exec(t, d, `select int4 '5', dec '1.5', float '1.5', float(24) '1.5', double precision '1.5',
		char 'x', character varying(2) 'ab', char varying 'ab', bpchar 'x', name 'x',
		bit(3) '101', bit varying '101', oid '5', regclass 'pg_class'`)
	want := []string{"int4", "numeric", "float8", "float4", "float8", "bpchar", "varchar", "varchar",
		"bpchar", "name", "bit", "varbit", "oid", "regclass"}
	if !reflect.DeepEqual(res.Cols, want) {
		t.Errorf("names = %v, want %v", res.Cols, want)
	}
	wantRows(t, d, `select dec(10,2) '1.234'::text, bit(2) '101'::text, regtype 'int4'::text`,
		[][]any{{"1.23", "10", "integer"}})
}

// A bare bit constant keeps every bit of its string, typed bit and
// named bit; hex input is four bits a digit; a bad digit is refused.
func TestN159BareBitLiteral(t *testing.T) {
	d := openDB(t)
	wantRows(t, d, `select bit '101', length(bit '101'), bit 'x1F', length(bit ''), '101'::bit`,
		[][]any{{"101", int64(3), "00011111", int64(0), "1"}})
	if got := colTypes(t, d, `select bit '101'`); !reflect.DeepEqual(got, []bytdb.ColType{bytdb.TBit}) {
		t.Errorf("type = %v", got)
	}
	l := exec(t, d, `select bit '0110'`)
	k := exec(t, d, `select B'0110'`)
	if !reflect.DeepEqual(l.Rows, k.Rows) || !reflect.DeepEqual(l.Types, k.Types) || l.Cols[0] != "bit" {
		t.Errorf("bit '0110' = %v %v %v; B'0110' = %v %v", l.Rows, l.Types, l.Cols, k.Rows, k.Types)
	}
	wantErr(t, d, `select bit '102'`, `"2" is not a valid binary digit`)
}

// float(p) follows Postgres: float4 to 24 bits, float8 to 53, refused
// outside, for the cast as for the literal. char varying is varchar.
func TestN159FloatPrecisionAndCharVarying(t *testing.T) {
	d := openDB(t)
	res := exec(t, d, `select '1'::float(1), '1'::float(24), '1'::float(25), '1'::float(53), '1'::float,
		cast('1' as float(24)), 'x'::char varying, cast('x' as char varying(3))`)
	want := []string{"float4", "float4", "float8", "float8", "float8", "float4", "varchar", "varchar"}
	if !reflect.DeepEqual(res.Cols, want) {
		t.Errorf("names = %v, want %v", res.Cols, want)
	}
	for _, q := range []string{`select '1'::float(0)`, `select float(0) '1'`} {
		wantErr(t, d, q, "precision for type float must be at least 1 bit")
	}
	for _, q := range []string{`select '1'::float(54)`, `select float(54) '1'`} {
		wantErr(t, d, q, "precision for type float must be less than 54 bits")
	}
}

// The literals read wherever an expression does, and the shapes that
// are not literals are left alone: a function-style cast, a call, a
// column of the same name, double without precision (no type), and a
// modifier on a type that takes none.
func TestN159NotLiterals(t *testing.T) {
	d := openDB(t)
	exec(t, d, `create table n (id int primary key, name text, bit int, b bit(3), f float8)`)
	exec(t, d, `insert into n values (1, name 'ada', 2, bit '101', double precision '2.5')`)
	wantRows(t, d, `select id, name, bit, b::text, f from n
		where name = name 'ada' and b = bit '101' and id = int4 '1'`,
		[][]any{{int64(1), "ada", int64(2), "101", 2.5}})
	wantRows(t, d, `select int4(5), float8(2), name('x'), bit(5)::text`,
		[][]any{{int64(5), 2.0, "x", "1"}})
	wantErr(t, d, `select double '1.5'`, "syntax error")
	wantErr(t, d, `select int4(5) '5'`, "syntax error")
	wantErr(t, d, `select name(2) 'x'`, "syntax error")
}
