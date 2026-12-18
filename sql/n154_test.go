package sql

// N-154: a typed literal may carry a type modifier, timestamp(3) 'x' or
// varchar(2) 'abc', as Postgres reads it. The literal is the cast of its
// string, so each form here is pinned against its '...'::type spelling:
// same value, same static type, same column name. Only numeric's
// modifier is applied; the rest parse and are ignored, as for a cast
// (docs/gotchas.md, "Type modifiers on casts").

import (
	"reflect"
	"strings"
	"testing"

	"github.com/rohanthewiz/bytdb"
)

func TestN154ModifiedTypedLiteralIsItsCast(t *testing.T) {
	d := openDB(t)
	for _, c := range []struct{ lit, cast string }{
		{`timestamp(3) '2024-01-01 12:00:00.1234'`, `'2024-01-01 12:00:00.1234'::timestamp(3)`},
		{`timestamp(3) without time zone '2024-01-01 12:00:00.1234'`,
			`'2024-01-01 12:00:00.1234'::timestamp(3) without time zone`},
		{`timestamp(3) with time zone '2024-01-01 12:00:00.1234+05'`,
			`'2024-01-01 12:00:00.1234+05'::timestamp(3) with time zone`},
		{`timestamptz(3) '2024-01-01 12:00:00.1234+05'`, `'2024-01-01 12:00:00.1234+05'::timestamptz(3)`},
		{`varchar(2) 'abc'`, `'abc'::varchar(2)`},
		{`numeric(10,2) '1.234'`, `'1.234'::numeric(10,2)`},
		{`decimal( 10 , 2 ) '1.235'`, `'1.235'::decimal(10,2)`},
		{`numeric(5) '1.5'`, `'1.5'::numeric(5)`},
	} {
		l := exec(t, d, `select `+c.lit)
		k := exec(t, d, `select `+c.cast)
		if !reflect.DeepEqual(l.Rows, k.Rows) || !reflect.DeepEqual(l.Types, k.Types) ||
			!reflect.DeepEqual(l.Cols, k.Cols) {
			t.Errorf("%s: %v %v %v\n  cast %s: %v %v %v", c.lit, l.Rows, l.Types, l.Cols,
				c.cast, k.Rows, k.Types, k.Cols)
		}
	}
	// The kinds are N-124's: without a zone (or neither spelling) is
	// timestamp, with a zone timestamptz.
	got := colTypes(t, d, `select timestamp(0) '2024-01-01', timestamp(0) without time zone '2024-01-01',
		timestamp(6) with time zone '2024-01-01', timestamptz(0) '2024-01-01'`)
	want := []bytdb.ColType{bytdb.TTimestampNTZ, bytdb.TTimestampNTZ, bytdb.TTimestamp, bytdb.TTimestamp}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("kinds = %v, want %v", got, want)
	}
	// numeric's modifier is applied, rounding and refusing an overflow.
	wantRows(t, d, `select numeric(5,2) '12.345'::text, decimal(3) '12.5'::text`, [][]any{{"12.35", "13"}})
	wantErr(t, d, `select numeric(2,0) '123'`, "numeric field overflow")
}

// The literal reads wherever an expression does: a VALUES row, a
// comparison, a function argument.
func TestN154ModifiedTypedLiteralInStatements(t *testing.T) {
	d := openDB(t)
	exec(t, d, `create table m (id int primary key, ts timestamp(3), v varchar(5), n numeric(6,2))`)
	exec(t, d, `insert into m values (1, timestamp(3) '2024-01-01 12:00:00.5', varchar(5) 'abc', numeric(6,2) '1.005')`)
	wantRows(t, d, `select id, ts::text, v, n::text from m
		where ts = timestamp(3) without time zone '2024-01-01 12:00:00.5' and v = varchar(5) 'abc'`,
		[][]any{{int64(1), "2024-01-01 12:00:00.5", "abc", "1.01"}})
	wantRows(t, d, `select date_trunc('hour', timestamp(0) '2024-01-01 12:34:56')::text`,
		[][]any{{"2024-01-01 12:00:00"}})
}

// Tokens that only begin like a modified typed literal keep their own
// meaning: the lookahead takes integers in the parentheses and a string
// after them, or nothing.
func TestN154NotAModifiedTypedLiteral(t *testing.T) {
	d := openDB(t)
	// Function-style casts: an expression, or a string, in the
	// parentheses, and no string after them. timestamptz(x) is one in
	// Postgres too; numeric(x) and varchar(x) are not (their names are
	// keywords there, so a type must follow), but bytdb has always read
	// them as casts, and the lookahead leaves that as it was.
	wantRows(t, d, `select timestamptz('2024-01-01 12:00+00')::text`, [][]any{{"2024-01-01 12:00:00+00"}})
	wantRows(t, d, `select numeric(3)::text, varchar('ab'), numeric(1 + 1)::text`, [][]any{{"3", "ab", "2"}})
	// The unmodified literal is unchanged.
	wantRows(t, d, `select varchar 'abc', numeric '1.5'::text`, [][]any{{"abc", "1.5"}})
	// A type without a modifier in Postgres takes none here either. Each
	// is an error in Postgres 17 as well, some under other words: "type
	// modifier is not allowed for type date", "type modifiers must be
	// simple constants or identifiers".
	for _, q := range []string{
		`select date(3) '2024-01-01'`,
		`select uuid(1) 'a0eebc99-9c0b-4ef8-bb6d-6bb9bd380a11'`,
		// timestamptz has no WITH|WITHOUT TIME ZONE spelling.
		`select timestamptz(3) with time zone '2024-01-01'`,
		// A modifier is an integer constant, not an expression.
		`select numeric(1 + 1) '1.5'`,
		`select varchar(-2) 'abc'`,
	} {
		if _, err := d.Exec(q); err == nil || !strings.Contains(err.Error(), "syntax error") {
			t.Errorf("%s: err = %v, want a syntax error", q, err)
		}
	}
}
