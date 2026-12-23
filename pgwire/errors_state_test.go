package pgwire

import (
	"bytes"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/rohanthewiz/bytdb"
	"github.com/rohanthewiz/bytdb/sql"
)

// TestSQLStateMapping pins every message-text -> SQLSTATE branch.
// bytdb errors carry no code, so sqlstate keys off stable message
// substrings; this table is the contract that clients (which switch on
// SQLSTATE, not text) depend on.
func TestSQLStateMapping(t *testing.T) {
	cases := []struct {
		msg    string
		hasPos bool
		want   string
	}{
		// The reg* types' text input (N-092), as Postgres 17 codes it.
		{`type "nope" does not exist`, false, "42704"},
		{`type "pg_catalog.nope[]" does not exist`, false, "42704"},
		{`role "nope" does not exist`, false, "42704"},
		{`schema "nope" does not exist`, false, "3F000"},
		{`function "now" does not exist`, false, "42883"},
		{`function "f(numeric(10,2))" does not exist`, false, "42883"},
		{"operator does not exist: +(int,int)", false, "42883"},
		{`invalid type name "int4 garbage"`, false, "42601"},
		{`invalid type name ""`, false, "42601"},
		{"improper qualified name (too many dotted names): a.b.c.d", false, "42601"},
		{"invalid name syntax", false, "42602"},
		{"expected a left parenthesis", false, "22P02"},
		{"expected a right parenthesis", false, "22P02"},
		{"expected a type name", false, "22P02"},
		{"improper type name", false, "22P02"},
		{"missing argument", false, "42P02"},
		{"too many arguments", false, "54023"},
		{"cross-database references are not implemented: a.b.c", false, "0A000"},
		// The built-in catalog (N-093), worded as Postgres 17 raises them.
		{`more than one function named "abs"`, false, "42725"},
		{"more than one operator named +", false, "42725"},
		{`"count" is an aggregate function`, false, "42809"},
		{"precision for type float must be less than 54 bits", false, "22023"},
		{"precision for type float must be at least 1 bit", false, "22023"},
		// Column counts (N-174, N-175).
		{`WITH query "c" has 1 columns available but 2 columns specified`, false, "42P10"},
		{"subquery must return only one column", false, "42601"},
		{"subquery has too many columns", false, "42601"},
		{"each UNION query must have the same number of columns", false, "42601"},
		{"each EXCEPT query must have the same number of columns", false, "42601"},
		// Cardinality violations (N-170).
		{"more than one row returned by a subquery used as an expression", false, "21000"},
		{"ON CONFLICT DO UPDATE command cannot affect row a second time", false, "21000"},
		// AT TIME ZONE with no such zone (N-136).
		{`time zone "Nowhere/Land" not recognized`, false, "22023"},
		{"LIKE pattern must not end with escape character", false, "22025"},
		{"invalid escape string", false, "22025"},
		// encode / decode (N-126).
		{`unrecognized encoding: "foo"`, false, "22023"},
		{"invalid hexadecimal data: odd number of digits", false, "22023"},
		{`invalid hexadecimal digit: "z"`, false, "22023"},
		{`invalid symbol "!" found while decoding base64 sequence`, false, "22023"},
		{`unexpected "=" while decoding base64 sequence`, false, "22023"},
		{"invalid base64 end sequence", false, "22023"},
		// Text that is no array (N-088: tags || 'c' reads 'c' as one).
		{`malformed array literal: "c"`, false, "22P02"},
		{"malformed array literal", false, "22P02"},
		// The array functions (N-090).
		{"could not determine polymorphic type because input has type unknown", false, "42804"},
		{"initial position must not be null", false, "22004"},
		{"function array_remove(text[], bigint) does not exist", false, "42883"},
		// format() (N-091).
		{"unterminated format() type specifier", false, "22023"},
		{`unrecognized format() type specifier "x"`, false, "22023"},
		{"too few arguments for format()", false, "22023"},
		{"format specifies argument 0, but arguments are numbered from 1", false, "22023"},
		{`width argument position must be ended by "$"`, false, "22023"},
		{"null values cannot be formatted as an SQL identifier", false, "22004"},
		{"number is out of range", false, "22003"},
		// Set-returning functions (N-077), as Postgres 17 codes them.
		{"function unnest(unknown) is not unique", false, "42725"},
		{"function generate_series(unknown, unknown) is not unique", false, "42725"},
		{`table "g" has 1 columns available but 2 columns specified`, false, "42P10"},
		{`invalid reference to FROM-clause entry for table "dst"`, false, "42P10"},
		{"aggregate functions are not allowed in functions in FROM", false, "42803"},
		// Placement and nesting (N-105), as Postgres 17 codes them.
		{"aggregate functions are not allowed in WHERE", false, "42803"},
		{"aggregate functions are not allowed in GROUP BY", false, "42803"},
		{"aggregate functions are not allowed in JOIN conditions", false, "42803"},
		{"aggregate functions are not allowed in FILTER", false, "42803"},
		{"aggregate functions are not allowed in UPDATE", false, "42803"},
		{"aggregate functions are not allowed in RETURNING", false, "42803"},
		{"aggregate functions are not allowed in FROM clause of their own query level", false, "42803"},
		{"aggregate function calls cannot be nested", false, "42803"},
		// Grouping errors (N-102), Postgres's wording.
		{`column "t.n" must appear in the GROUP BY clause or be used in an aggregate function`, false, "42803"},
		{`subquery uses ungrouped column "t.n" from outer query`, false, "42803"},
		{"argument of ntile must be greater than zero", false, "22014"},
		{"set-returning functions are not allowed in WHERE", false, "0A000"},
		// Joins (N-176).
		{"an alias on a parenthesized join is not supported", false, "0A000"},
		{`common column name "x" appears more than once in left table`, false, "42702"},
		{`column "x" specified in USING clause does not exist in right table`, false, "42703"},
		{"an aggregate whose arguments are all outer-query columns is not supported", false, "0A000"},
		// An ORDER BY inside a window aggregate's call (N-157).
		{"aggregate ORDER BY is not implemented for window functions", false, "0A000"},
		{"set-returning functions are not allowed in CASE", false, "0A000"},
		{"set-returning functions in a window's PARTITION BY or ORDER BY are not supported", false, "0A000"},
		{"set-returning functions are not allowed in window definitions", false, "0A000"},
		{"set-returning functions must appear at top level of FROM", false, "0A000"},
		{"set-returning function called in context that cannot accept a set", false, "0A000"},
		{"aggregate function calls cannot contain set-returning function calls", false, "0A000"},
		{"window function calls cannot contain set-returning function calls", false, "0A000"},
		{"function arguments in FROM cannot reference other FROM items: LATERAL is not supported", false, "0A000"},
		{"step size cannot equal zero", false, "22023"},
		{"step size cannot be infinite", false, "22023"},
		{"start value cannot be NaN", false, "22023"},
		{"stop value cannot be infinity", false, "22023"},
		{"step size cannot be NaN", false, "22023"},
		{`regexp_split_to_table() does not support the "global" option`, false, "22023"},
		// Resource refusals: the engine's result row cap, transaction
		// write cap and memory ceiling (bytdb.SetMaxResultRows /
		// ErrTxnTooLarge / ErrOutOfMemory).
		{"query would hold more rows in memory than the result row limit allows; narrow it", false, "54000"},
		{"transaction write limit exceeded", false, "54000"},
		{"out of memory", false, "53200"},
		// Arithmetic range and domain errors (N-048 mapped the integer
		// ones too, which were XX000).
		{"numeric field overflow", false, "22003"},
		{"value overflows numeric format", false, "22003"},
		{"bigint out of range", false, "22003"},
		{"division by zero", false, "22012"},
		{"cannot take logarithm of zero", false, "2201E"},
		{"cannot take logarithm of a negative number", false, "2201E"},
		{"cannot take square root of a negative number", false, "2201F"},
		{"zero raised to a negative power is undefined", false, "2201F"},
		{"a negative number raised to a non-integer power yields a complex result", false, "2201F"},
		{`invalid input syntax for type numeric: "abc"`, false, "22P02"},
		{"NUMERIC precision 0 must be between 1 and 1000", false, "22023"},
		{"NUMERIC scale 1001 must be between -1000 and 1000", false, "22023"},
		{"numeric NaN and Infinity are not supported", false, "0A000"},
		// N-051: numeric's special values cast to an integer, and
		// to_timestamp of a NaN.
		{"cannot convert NaN to bigint", false, "0A000"},
		{"cannot convert infinity to integer", false, "0A000"},
		{"timestamp cannot be NaN", false, "22008"},
		{"bad binary numeric parameter", false, "22P03"},

		// N-049: a missing index, by DROP INDEX's Postgres wording and
		// the engine's own text (42704); ALTER INDEX's relation wording
		// (42P01); the primary-key index rename refusal; and a quoted
		// LIMIT/OFFSET count's coercion errors.
		{`index "idx_users_name2" does not exist`, false, "42704"},
		{"no such index", false, "42704"},
		{`relation "nope" does not exist`, false, "42P01"},
		// Locking clauses (N-162), as Postgres 17 codes them.
		{`relation "vagg" in FOR UPDATE clause not found in FROM clause`, false, "42P01"},
		{"FOR UPDATE is not allowed with aggregate functions", false, "0A000"},
		{"FOR SHARE is not allowed with GROUP BY clause", false, "0A000"},
		{"FOR NO KEY UPDATE is not allowed with DISTINCT clause", false, "0A000"},
		{"FOR KEY SHARE is not allowed with UNION/INTERSECT/EXCEPT", false, "0A000"},
		{"FOR UPDATE is not allowed with HAVING clause", false, "0A000"},
		{"FOR UPDATE is not allowed with window functions", false, "0A000"},
		{"FOR UPDATE is not allowed with set-returning functions in the target list", false, "0A000"},
		{"FOR SHARE cannot be applied to VALUES", false, "0A000"},
		{"FOR UPDATE cannot be applied to a WITH query", false, "0A000"},
		{"FOR UPDATE cannot be applied to a function", false, "0A000"},
		{"a primary key index cannot be renamed; its name follows the table's", false, "0A000"},
		{"invalid input syntax for type bigint", false, "22P02"},
		{"LIMIT must not be negative", false, "2201W"},
		{"OFFSET must not be negative", false, "2201X"},

		// A position always means the parser rejected the text,
		// regardless of the message wording.
		{"unexpected token", true, "42601"},

		{"no such table users", false, "42P01"},
		{"no such column age", false, "42703"},
		{"column ref is ambiguous", false, "42702"},
		{`table reference "excluded" is ambiguous`, false, "42P09"},

		// Both uniqueness wordings share one code.
		{"duplicate key value violates unique constraint", false, "23505"},
		{"unique index violation on idx_users_email", false, "23505"},

		// The three not-null wordings share one code.
		{"value violates not-null constraint", false, "23502"},
		{"violates not-null constraint", false, "23502"},
		{"column age contains null values", false, "23502"},

		// Both check wordings share one code.
		{"new row violates check constraint chk_age", false, "23514"},
		{"check constraint chk_age is violated by some row", false, "23514"},

		// The regexp functions (N-074), in Postgres's codes.
		{`invalid regular expression option: "z"`, false, "22023"},
		{`regexp_match() does not support the "global" option`, false, "22023"},
		{"invalid regular expression: missing closing )", false, "2201B"},
		{`regular expression option "b" (basic syntax) is not supported`, false, "0A000"},

		{"constraint chk_age already exists", false, "42710"},
		// Any relation kind's duplicate is 42P07 (N-054), including one
		// whose name contains "constraint", which the 42710 case would
		// otherwise claim.
		{`relation "t" already exists`, false, "42P07"},
		{`relation "constraint_log" already exists`, false, "42P07"},
		{"constraint chk_age does not exist", false, "42704"},

		// Literal parse failures, whatever the type.
		{"invalid input syntax for type int", false, "22P02"},
		{"invalid input syntax for type uuid", false, "22P02"},

		// Bind-parameter decoding: text vs binary representation.
		{"bad integer parameter", false, "22P02"},
		{"bad bytea parameter", false, "22P02"},
		{"bad binary int8 parameter", false, "22P03"},
		{"bad binary array parameter", false, "22P03"},
		// A format code other than text/binary is a malformed Bind.
		{"bad parameter format code", false, "08P01"},

		// Every primary-key invariant refusal.
		{`multiple primary keys for table "t" are not allowed`, false, "42P16"},
		{"multiple primary keys", false, "42P16"},
		{"cannot add a primary key column", false, "42P16"},
		{`cannot drop constraint "t_pkey" of relation "t"`, false, "42P16"},
		{"cannot drop a primary key column", false, "42P16"},
		{"a primary key is required", false, "42P16"},
		{`column "id" is in a primary key`, false, "42P16"},

		// Naming a column that isn't there, or naming one twice.
		{"primary key column not declared", false, "42703"},
		{`column "zz" of relation "t" does not exist`, false, "42703"},
		{"duplicate primary key column", false, "42701"},
		{`column "a" appears twice in primary key constraint`, false, "42701"},
		{`column "b" of relation "t" already exists`, false, "42701"},
		{`column "min" specified more than once`, false, "42701"}, // CREATE VIEW (N-086)
		// A constraint's "does not exist" stays 42704, not 42703.
		{`constraint "c" of relation "t" does not exist`, false, "42704"},

		{"wrong number of parameters", false, "08P01"},
		{"current transaction is aborted, commands ignored", false, "25P02"},
		{"cannot execute INSERT in a read-only transaction", false, "25006"},
		{"CREATE INDEX CONCURRENTLY cannot run inside a transaction block", false, "25001"},
		{"SET TRANSACTION ISOLATION LEVEL must be called before any query", false, "25001"},
		{"SAVEPOINT can only be used in transaction blocks", false, "25P01"},
		{"savepoint sp1 does not exist", false, "3B001"},

		// Every dependency refusal shares one code, whichever object
		// (FK, CHECK, index, view) is in the way. The RESTRICT drops
		// (N-056) carry bytdb.ErrDependentObjects too; their text maps
		// the same without it.
		{`cannot drop table p because other objects depend on it`, false, "2BP01"},
		{`cannot drop column code of table p because other objects depend on it`, false, "2BP01"},
		{`cannot drop index p_code_key because other objects depend on it`, false, "2BP01"},
		{`cannot drop view v because other objects depend on it`, false, "2BP01"},
		{`cannot drop desired object(s) because other objects depend on them`, false, "2BP01"},
		{`cannot rename column "a" of table "t" because other objects depend on it`, false, "2BP01"},
		{"cannot drop the primary key a foreign key depends on", false, "2BP01"},
		{"cannot rename a table referenced by a foreign key", false, "2BP01"},
		{"cannot rename a column referenced by a foreign key", false, "2BP01"},
		{"cannot change the type of a foreign key column; drop the constraint first", false, "2BP01"},
		{"cannot change the type of a column referenced by a foreign key; drop the constraint first", false, "2BP01"},
		// Postgres's own code for TRUNCATE of a referenced table stays.
		{"cannot truncate a table referenced in a foreign key constraint", false, "0A000"},

		// Identity counters (N-032): RESTART on a plain column, and a
		// RESTART value out of range, from ALTER COLUMN or ALTER
		// SEQUENCE alike.
		{`column "name" of relation "t" is not an identity column`, false, "55000"},
		{"RESTART value (0) cannot be less than MINVALUE (1)", false, "22023"},
		{"RESTART value (11) cannot be greater than MAXVALUE (10)", false, "22023"},

		// The parser's expression-depth bound (deep-look D-06).
		{"statement too complex: expression is nested more than 10000 levels deep", false, "54001"},

		// Anything unrecognized is internal_error.
		{"disk exploded", false, "XX000"},
	}
	for _, c := range cases {
		if got := sqlstate(c.msg, c.hasPos); got != c.want {
			t.Errorf("sqlstate(%q, %v) = %s; want %s", c.msg, c.hasPos, got, c.want)
		}
	}
}

// TestResourceErrorsEndToEnd renders the real errors, wrapped the way
// the engine and executor wrap them, so a reworded message or an
// extra wrapping layer cannot silently drop them to XX000.
func TestResourceErrorsEndToEnd(t *testing.T) {
	e, err := bytdb.Open(filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer e.Close()
	d := sql.New(e)
	if _, err := d.Exec(`create table t (id int primary key)`); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Exec(`insert into t values (1), (2), (3)`); err != nil {
		t.Fatal(err)
	}

	e.SetMaxResultRows(2)
	_, err = d.Exec(`select * from t`)
	if got := codeOf(errorBody(err, "", 0)); got != "54000" {
		t.Errorf("row cap: SQLSTATE %q (err %v), want 54000", got, err)
	}
	e.SetMaxResultRows(0)

	e.SetMaxTxnWrites(2)
	_, err = d.Exec(`update t set id = id + 10`)
	if got := codeOf(errorBody(err, "", 0)); got != "54000" {
		t.Errorf("write cap: SQLSTATE %q (err %v), want 54000", got, err)
	}
	e.SetMaxTxnWrites(0)

	runtime.GC() // populate the marked-heap figure the ceiling reads
	e.SetMemoryCeiling(1)
	_, err = d.Exec(`insert into t values (4)`)
	if got := codeOf(errorBody(err, "", 0)); got != "53200" {
		t.Errorf("memory ceiling: SQLSTATE %q (err %v), want 53200", got, err)
	}
}

// codeOf extracts the 'C' (SQLSTATE) field from an ErrorResponse body.
func codeOf(b wbuf) string {
	fields := bytes.Split(b, []byte{0})
	for _, f := range fields {
		if len(f) > 1 && f[0] == 'C' {
			return string(f[1:])
		}
	}
	return ""
}
