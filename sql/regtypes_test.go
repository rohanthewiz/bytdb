package sql

import (
	"fmt"
	"strings"
	"testing"
)

// rowText renders a one-row result as space-joined values, NULL as
// <nil>.
func rowText(t *testing.T, d *DB, q string) string {
	t.Helper()
	r := exec(t, d, q)
	if len(r.Rows) != 1 {
		t.Fatalf("%s: %d rows", q, len(r.Rows))
	}
	parts := make([]string, len(r.Rows[0]))
	for i, v := range r.Rows[0] {
		parts[i] = fmt.Sprint(v)
	}
	return strings.Join(parts, " | ")
}

// TestRegTypeInOut pins the reg* types' text input and output against
// Postgres 17's answers for the same queries (N-092).
func TestRegTypeInOut(t *testing.T) {
	d := openDB(t)
	exec(t, d, `create table t (id bigint primary key, n integer)`)
	for _, c := range []struct{ q, want string }{
		// regtype input: pg_type names, SQL's type keywords, a
		// pg_catalog qualifier, quoting, case folding, and typmods
		// (read, then dropped: a regtype has none).
		{`select 'integer'::regtype::oid, 'int4'::regtype::oid, 'int'::regtype::oid, 'INTEGER'::regtype::oid`, "23 | 23 | 23 | 23"},
		{`select ' integer '::regtype::oid, 'pg_catalog.int4'::regtype::oid, '"int4"'::regtype::oid, 'pg_catalog."int4"'::regtype::oid`, "23 | 23 | 23 | 23"},
		{`select 'bytdb.pg_catalog.int4'::regtype::oid`, "23"},
		{`select 'double   precision'::regtype::text, 'float'::regtype::text, 'float(10)'::regtype::text, 'float(30)'::regtype::text`,
			"double precision | double precision | real | double precision"},
		{`select 'varchar(10)'::regtype::text, 'character varying'::regtype::text, 'char varying(3)'::regtype::text`,
			"character varying | character varying | character varying"},
		{`select 'timestamp'::regtype::text, 'timestamptz'::regtype::text, 'timestamp with time zone'::regtype::text,
			'timestamp(3) with time zone'::regtype::text, 'timestamp without time zone'::regtype::text`,
			"timestamp without time zone | timestamp with time zone | timestamp with time zone | timestamp with time zone | timestamp without time zone"},
		{`select 'text[]'::regtype::text, '_text'::regtype::text, 'text []'::regtype::text, 'text[3]'::regtype::text, 'text[][]'::regtype::oid`,
			"text[] | text[] | text[] | text[] | 1009"},
		{`select 'numeric(10,2)'::regtype::text, 'decimal'::regtype::text, 'dec'::regtype::text, 'bit varying'::regtype::text, 'varbit(3)'::regtype::text, 'bit'::regtype::text`,
			"numeric | numeric | numeric | bit varying | bit varying | bit"},
		{`select 'interval'::regtype::text, 'interval day to second'::regtype::text, 'interval(3)'::regtype::text, 'interval second(2)'::regtype::text`,
			"interval | interval | interval | interval"},
		{`select 'bool'::regtype::text, 'boolean'::regtype::text, 'name'::regtype::text, 'oid'::regtype::text,
			'smallint'::regtype::text, 'real'::regtype::text, 'bigint'::regtype::text, '"timestamp"'::regtype::text, 'pg_catalog.timestamptz'::regtype::text`,
			"boolean | boolean | name | oid | smallint | real | bigint | timestamp without time zone | timestamp with time zone"},

		// Output: the name for a listed oid, the number for one that
		// names nothing, and "-" for 0 (but "0" for the operator types).
		{`select 23::regtype::text, 1043::regtype::text, 1009::regtype::text, 99999::regtype::text`, "integer | character varying | text[] | 99999"},
		{`select 0::regtype::text, 0::regclass::text, 0::regnamespace::text, 0::regrole::text, 0::regproc::text,
			0::regprocedure::text, 0::regoper::text, 0::regoperator::text`, "- | - | - | - | - | - | 0 | 0"},
		{`select 99999::regnamespace::text, 99999::regrole::text, 99999::regproc::text, 99999::regoper::text, 99999::regclass::text`,
			"99999 | 99999 | 99999 | 99999 | 99999"},
		// "-" is InvalidOid as input, except for the operator types.
		{`select '-'::regtype::oid, '-'::regclass::oid, '-'::regnamespace::oid, '-'::regrole::oid, '-'::regproc::oid, '-'::regprocedure::oid`,
			"0 | 0 | 0 | 0 | 0 | 0"},
		{`select '0'::regoper::oid, '23'::regtype::text`, "0 | integer"},

		// regnamespace and regrole: one name, folded unless quoted.
		{`select 'public'::regnamespace::oid, 2200::regnamespace::text, 11::regnamespace::text, 'PUBLIC'::regnamespace::oid,
			'"public"'::regnamespace::oid, ' public '::regnamespace::oid`, "2200 | public | pg_catalog | 2200 | 2200 | 2200"},
		{`select 'bytdb'::regrole::oid, 10::regrole::text, 'information_schema'::regnamespace::text`, "10 | bytdb | information_schema"},

		// A top-level reg* select item renders as the name under its own
		// column name, as does a to_reg* call; inside an expression the
		// value is the oid.
		{`select 23::regtype, 'public'::regnamespace, 10::regrole, 't'::regclass, 0::regproc, 0::regoper`,
			"integer | public | bytdb | t | - | 0"},
		{`select to_regtype('int4'), to_regnamespace('pg_catalog'), to_regrole('bytdb'), to_regclass('t')`,
			"integer | pg_catalog | bytdb | t"},
		{`select 'integer'::regtype = 23, 'public'::regnamespace = 2200, 'int4'::regtype + 0`, "true | true | 23"},
		{`select count(*) from pg_attribute where attrelid = 't'::regclass and atttypid = 'bigint'::regtype`, "1"},
		{`select string_agg(atttypid::regtype::text, ',' order by attnum) from pg_attribute where attrelid = 't'::regclass and attnum > 0`,
			"bigint,integer"},

		// to_reg*: NULL for a name that is missing or does not split,
		// and for the soft parse errors; a number is taken as the oid.
		{`select to_regtype('nope'), to_regtype('nope.int4'), to_regtype(''), to_regnamespace('nope'), to_regnamespace('a.b'),
			to_regrole('nope'), to_regrole('a.b'), to_regproc('now'), to_regprocedure('f'), to_regprocedure('f(nosuch)'),
			to_regoper('+'), to_regoperator('+(int)'), to_regclass('nope')`,
			"<nil> | <nil> | <nil> | <nil> | <nil> | <nil> | <nil> | now | <nil> | <nil> | <nil> | <nil> | <nil>"},

		// regproc and friends resolve against the built-in functions and
		// operators (N-093), with Postgres's oids; an overloaded name is
		// ambiguous to regproc/regoper (to_regoper('+') above is NULL).
		{`select 'now'::regproc::oid, 'abs(int)'::regprocedure::oid, 'pg_catalog.now'::regproc::oid,
			'-(NONE,integer)'::regoperator::oid, '+(integer,integer)'::regoperator::oid,
			'format(text,"any")'::regprocedure::oid, '?&'::regoper::oid`,
			"1299 | 1397 | 1299 | 558 | 551 | 3539 | 3249"},
		// Output: the bare name when it is unique, else qualified, and
		// the argument types for regprocedure/regoperator (Postgres 17's
		// answers).
		{`select 1397::regproc::text, 1299::regproc::text, 'left'::regproc::oid::regproc::text,
			3539::regprocedure::text, 551::regoper::text, 551::regoperator::text,
			558::regoperator::text, 2803::regproc::text, 3249::regoper::text`,
			`pg_catalog.abs | now | "left" | format(text,"any") | pg_catalog.+ | +(integer,integer) | -(NONE,integer) | pg_catalog.count | ?&`},
		{`select to_regproc('now'), to_regprocedure('abs(int)'), to_regoperator('-(none,int)'), 'now'::regproc`,
			"now | abs(integer) | -(NONE,integer) | now"},
		{`select to_regtype('23'), to_regtype('99999'), to_regnamespace('11'), to_regtype(null)`, "integer | 99999 | pg_catalog | <nil>"},
	} {
		if got := rowText(t, d, c.q); got != c.want {
			t.Errorf("%s\n got %s\nwant %s", c.q, got, c.want)
		}
	}
	// The rewritten item keeps the column's name: the operand's, or the
	// alias.
	r := exec(t, d, `select atttypid::regtype, 2200::regnamespace as ns from pg_attribute
		where attrelid = 't'::regclass and attname = 'n'`)
	if got := fmt.Sprint(r.Cols, r.Rows); got != "[atttypid ns] [[integer public]]" {
		t.Errorf("columns and row: %s", got)
	}
}

// TestRegTypeInErrors pins the reg* input errors, Postgres 17's
// wording; to_reg* raises the hard ones (errRegHard) instead of
// answering NULL.
func TestRegTypeInErrors(t *testing.T) {
	d := openDB(t)
	for _, c := range []struct{ q, want string }{
		{`select 'nope'::regtype`, `type "nope" does not exist`},
		{`select 'Nope'::regtype`, `type "nope" does not exist`},
		{`select '"Nope"'::regtype`, `type "Nope" does not exist`},
		{`select 'pg_catalog.nope'::regtype`, `type "pg_catalog.nope" does not exist`},
		{`select 'public.int4'::regtype`, `type "public.int4" does not exist`},
		{`select 'nope[]'::regtype`, `type "nope[]" does not exist`},
		// Keywords are keywords only unquoted and unqualified.
		{`select '"integer"'::regtype`, `type "integer" does not exist`},
		{`select 'pg_catalog.integer'::regtype`, `type "pg_catalog.integer" does not exist`},
		{`select 'nope.int4'::regtype`, `schema "nope" does not exist`},
		{`select 'a.b.c'::regtype`, "cross-database references are not implemented: a.b.c"},
		{`select 'a.b.c.d'::regtype`, "improper qualified name (too many dotted names): a.b.c.d"},
		{`select 'int4 garbage'::regtype`, `invalid type name "int4 garbage"`},
		{`select 'text['::regtype`, `invalid type name "text["`},
		{`select ''::regtype`, `invalid type name ""`},
		{`select 'float(99)'::regtype`, "precision for type float must be less than 54 bits"},
		{`select 'float(0)'::regtype`, "precision for type float must be at least 1 bit"},

		{`select 'nope'::regnamespace`, `schema "nope" does not exist`},
		{`select 'Nope'::regnamespace`, `schema "nope" does not exist`},
		{`select '"Nope"'::regnamespace`, `schema "Nope" does not exist`},
		{`select 'a.b'::regnamespace`, "invalid name syntax"},
		{`select ''::regnamespace`, "invalid name syntax"},
		{`select 'nope'::regrole`, `role "nope" does not exist`},
		{`select '"Nope"'::regrole`, `role "Nope" does not exist`},

		// A name pg_proc does not list, or only in another schema, is
		// missing, quoted in the message as given; one it lists several
		// times is ambiguous (N-093).
		{`select 'nope'::regproc`, `function "nope" does not exist`},
		{`select 'Nope'::regproc`, `function "Nope" does not exist`},
		{`select 'nope.now'::regproc`, `function "nope.now" does not exist`},
		{`select 'public.now'::regproc`, `function "public.now" does not exist`},
		{`select 'abs'::regproc`, `more than one function named "abs"`},
		{`select 'now()'::regproc`, `function "now()" does not exist`},
		{`select 'a b'::regproc`, "invalid name syntax"},
		{`select 'a.b.c'::regproc`, "cross-database references are not implemented: a.b.c"},
		{`select '+'::regoper`, "more than one operator named +"},
		{`select '-'::regoper`, "more than one operator named -"},
		// bytdb has no prefix @ (absolute value), so the name is
		// missing, where Postgres finds several operators.
		{`select '@'::regoper`, "operator does not exist: @"},

		{`select 'nope'::regprocedure`, "expected a left parenthesis"},
		{`select 'nope(int'::regprocedure`, "expected a right parenthesis"},
		{`select 'nope(int) x'::regprocedure`, "expected a right parenthesis"},
		{`select 'nope(int,)'::regprocedure`, "expected a type name"},
		{`select 'f(,)'::regprocedure`, `invalid type name ""`},
		{`select 'nope(nosuch)'::regprocedure`, `type "nosuch" does not exist`},
		// NONE is a keyword in Postgres's grammar, a syntax error there
		// outside regoperator; bytdb's lexer has it as a plain word.
		{`select 'f(none)'::regprocedure`, `type "none" does not exist`},
		{`select 'a b(int)'::regprocedure`, "invalid name syntax"},
		{`select 'nope( int )'::regprocedure`, `function "nope( int )" does not exist`},
		{`select 'f()'::regprocedure`, `function "f()" does not exist`},
		{`select 'f(numeric(10,2), "text")'::regprocedure`, `function "f(numeric(10,2), "text")" does not exist`},
		{`select '"x("(int)'::regprocedure`, `function ""x("(int)" does not exist`},
		{`select '+'::regoperator`, "expected a left parenthesis"},
		{`select '+(int)'::regoperator`, "missing argument"},
		{`select '+(int,int,int)'::regoperator`, "too many arguments"},
		{`select '~~~~(none,int)'::regoperator`, "operator does not exist: ~~~~(none,int)"},
		{`select '+(int,text)'::regoperator`, "operator does not exist: +(int,text)"},
		{`select 'abs(text)'::regprocedure`, `function "abs(text)" does not exist`},

		// to_reg* raises the hard errors.
		{`select to_regtype('int4 garbage')`, `invalid type name "int4 garbage"`},
		{`select to_regtype('a.b.c')`, "cross-database references are not implemented: a.b.c"},
		{`select to_regproc('a.b.c')`, "cross-database references are not implemented: a.b.c"},
		{`select to_regprocedure('f(int garbage)')`, `invalid type name "int garbage"`},
		{`select to_regtype('float(99)')`, "precision for type float must be less than 54 bits"},
	} {
		_, err := d.Exec(c.q)
		if err == nil || err.Error() != c.want && !strings.HasPrefix(err.Error(), c.want+" ") {
			t.Errorf("%s: err %v, want %q", c.q, err, c.want)
		}
	}
}

// TestSplitNameList covers Postgres's SplitIdentifierString rules the
// reg* name inputs share.
func TestSplitNameList(t *testing.T) {
	for in, want := range map[string]string{
		"public":             "public",
		"  Public  ":         "public",
		`"Pub""lic"`:         `Pub"lic`,
		"a.b":                "a|b",
		" a . B ":            "a|b",
		`"a.b".c`:            "a.b|c",
		"+":                  "+",
		"pg_catalog.~~":      "pg_catalog|~~",
		"now()":              "now()",
		"":                   "!",
		"   ":                "!",
		"a b":                "!",
		"a.":                 "!",
		".a":                 "!",
		`"abc`:               "!",
		`"a"b`:               "!",
		"a..b":               "!",
		"bytdb.pg_catalog.x": "bytdb|pg_catalog|x",
	} {
		parts, ok := splitNameList(in)
		got := strings.Join(parts, "|")
		if !ok {
			got = "!"
		}
		if got != want {
			t.Errorf("splitNameList(%q) = %q, want %q", in, got, want)
		}
	}
}

// TestRegTypeParams checks a placeholder under a reg* cast: it
// describes as untyped (the wire's OID 0), so a driver sends a name or
// an oid in its own text form, and either binds.
func TestRegTypeParams(t *testing.T) {
	d := openDB(t)
	exec(t, d, `create table t (id bigint primary key, n integer)`)
	q := `select count(*) from pg_attribute where attrelid = $1::regclass and atttypid = $2::regtype`
	st, err := d.Prepare(q)
	if err != nil {
		t.Fatal(err)
	}
	info, err := st.Describe()
	if err != nil {
		t.Fatal(err)
	}
	if fmt.Sprint(info.Params) != "[ ]" {
		t.Fatalf("params %q, want both untyped", info.Params)
	}
	for _, args := range [][]any{{"t", "integer"}, {"t", "23"}, {"public.t", int64(23)}} {
		r, err := d.Exec(q, args...)
		if err != nil || fmt.Sprint(r.Rows) != "[[1]]" {
			t.Errorf("args %v: %v %v", args, r, err)
		}
	}
	// Under any other cast the placeholder still takes the cast's type.
	st, _ = d.Prepare(`select $1::int + 1`)
	if info, _ := st.Describe(); fmt.Sprint(info.Params) != "[int]" {
		t.Errorf("$1::int params %q", info.Params)
	}
}
