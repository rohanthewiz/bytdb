package sql

import (
	"strings"
	"testing"

	"github.com/rohanthewiz/bytdb"
)

// TestFuncStyleCast: a one-argument call named after a type is a cast
// to it, named after the call, as in Postgres 17 (N-093).
func TestFuncStyleCast(t *testing.T) {
	d := openDB(t)
	exec(t, d, `create table fc (id int primary key, b text)`)
	exec(t, d, `insert into fc values (1, '2')`)
	for _, c := range []struct{ q, want string }{
		{`select int8(5), date('2020-01-02 03:04'::timestamp)::text, text(true), int4('7'), float8(1), "numeric"(5), name('x')`,
			"5 | 2020-01-02 | true | 7 | 1 | 5 | x"},
		// Postgres's own spellings: int8(1.9::float8) rounds, text(1.5)
		// prints the value, uuid/jsonb/money/bytea read their text.
		{`select int8(1.9::float8), text(1.5), jsonb('{}'), uuid('00000000-0000-0000-0000-000000000001')::text, money(5)::text, bool('t')`,
			"2 | 1.5 | {} | 00000000-0000-0000-0000-000000000001 | $5.00 | true"},
		// Quoted and pg_catalog-qualified names, and an array type's
		// internal name.
		{`select pg_catalog.int8(5), "int8"(6), pg_catalog."int4"(7), _text('{a,b}')`, "5 | 6 | 7 | {a,b}"},
		{`select int8(b) + id, text(id) || 'x' from fc where int4(b) = 2`, "3 | 1x"},
		{`select regclass('fc') = 'fc'::regclass`, "true"},
	} {
		if got := rowText(t, d, c.q); got != c.want {
			t.Errorf("%s\n got %s\nwant %s", c.q, got, c.want)
		}
	}
	// The column takes the call's name; a cast around it passes it on.
	r := exec(t, d, `select int8(5), date(now()), "numeric"(5), int4(id)::text from fc`)
	if got := strings.Join(r.Cols, " "); got != "int8 date numeric int4" {
		t.Errorf("columns %s", got)
	}
	// A placeholder under one describes as the cast's type.
	if info := describe(t, d, `select int8($1)`); len(info.Params) != 1 || info.Params[0] != bytdb.TInt {
		t.Errorf("int8($1) params %v", info.Params)
	}
	for _, c := range []struct{ q, want string }{
		// Two arguments are no cast; nor is a keyword spelling, a
		// pseudo-type or a name with case.
		{`select int4(1, 2)`, "function int4(bigint, bigint) does not exist"},
		{`select integer(5)`, "function integer(bigint) does not exist"},
		{`select anyelement(1)`, "function anyelement(bigint) does not exist"},
		{`select "Int8"(1)`, "function Int8(bigint) does not exist"},
		{`select "Now"()`, "function Now() does not exist"},
		{`select int4('t'::text)`, "invalid input syntax for type integer"},
	} {
		_, err := d.Exec(c.q)
		if err == nil || !strings.HasPrefix(err.Error(), c.want) {
			t.Errorf("%s: err %v, want %q", c.q, err, c.want)
		}
	}
}

// TestBuiltinRenderers pins the pg_get_function_* renderers, the
// descriptions and the catalog rows they read against Postgres 17's
// answers (N-093). TestGenerateBuiltins checks functionDef against
// Postgres for every catalogued function; these pin a few so that a
// change to the renderer shows up without Postgres at hand.
func TestBuiltinRenderers(t *testing.T) {
	d := openDB(t)
	for _, c := range []struct{ q, want string }{
		{`select pg_get_function_arguments('make_interval'::regproc)`,
			"years integer DEFAULT 0, months integer DEFAULT 0, weeks integer DEFAULT 0, days integer DEFAULT 0, " +
				"hours integer DEFAULT 0, mins integer DEFAULT 0, secs double precision DEFAULT 0.0"},
		{`select pg_get_function_identity_arguments('make_interval'::regproc)`,
			"years integer, months integer, weeks integer, days integer, hours integer, mins integer, secs double precision"},
		{`select pg_get_function_result('now'::regproc), pg_get_function_result('generate_series(int,int)'::regprocedure)`,
			"timestamp with time zone | SETOF integer"},
		{`select pg_get_function_arguments(2803), pg_get_function_arguments(1), pg_get_functiondef(1)`, " | <nil> | <nil>"},
		{`select pg_get_functiondef('now'::regproc)`,
			"CREATE OR REPLACE FUNCTION pg_catalog.now()\n RETURNS timestamp with time zone\n LANGUAGE internal\n" +
				" STABLE PARALLEL SAFE STRICT\nAS $function$now$function$\n"},
		{`select pg_get_functiondef('row_number'::regproc)`,
			"CREATE OR REPLACE FUNCTION pg_catalog.row_number()\n RETURNS bigint\n LANGUAGE internal\n" +
				" WINDOW IMMUTABLE PARALLEL SAFE SUPPORT window_row_number_support\nAS $function$window_row_number$function$\n"},
		// A SQL-standard body, kept as Postgres deparses it.
		{`select pg_get_functiondef('lpad(text,int)'::regprocedure)`,
			"CREATE OR REPLACE FUNCTION pg_catalog.lpad(text, integer)\n RETURNS text\n LANGUAGE sql\n" +
				" IMMUTABLE PARALLEL SAFE STRICT COST 1\nRETURN lpad($1, $2, ' '::text)\n"},
		// A keyword-named function is quoted, as quote_ident quotes it.
		{`select pg_get_functiondef('overlay(text,text,int)'::regprocedure)`,
			"CREATE OR REPLACE FUNCTION pg_catalog.\"overlay\"(text, text, integer)\n RETURNS text\n LANGUAGE internal\n" +
				" IMMUTABLE PARALLEL SAFE STRICT\nAS $function$textoverlay_no_len$function$\n"},

		// Descriptions: functions and operators, by catalog or (the
		// one-argument form) any.
		{`select obj_description(1299), obj_description(1299, 'pg_proc'), obj_description(551, 'pg_operator'),
			obj_description(1299, 'pg_operator'), obj_description(1, 'pg_proc')`,
			"current transaction time | current transaction time | add | <nil> | <nil>"},

		// The languages, and the pg_type rows the signatures name.
		{`select string_agg(lanname || ':' || lanpltrusted || ':' || obj_description(oid, 'pg_language'), ',' order by oid) from pg_language`,
			"internal:false:built-in functions,c:false:dynamically-loaded C functions,sql:true:SQL-language functions"},
		{`select format_type(2276, null), format_type(2277, null), format_type(2205, null), 'anyarray'::regtype::oid,
			typtype, typcategory from pg_type where oid = 2283`,
			`"any" | anyarray | regclass | 2277 | p | P`},

		// quote_ident quotes the column-name keywords as Postgres does.
		{`select quote_ident('overlay'), quote_ident('time'), quote_ident('values'), quote_ident('name')`,
			`"overlay" | "time" | "values" | name`},
	} {
		if got := rowText(t, d, c.q); got != c.want {
			t.Errorf("%s\n got %q\nwant %q", c.q, got, c.want)
		}
	}
	// \sf count: an aggregate has no CREATE FUNCTION text.
	if _, err := d.Exec(`select pg_get_functiondef(2147)`); err == nil || err.Error() != `"count" is an aggregate function` {
		t.Errorf("pg_get_functiondef(count): %v", err)
	}
}
