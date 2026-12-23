package pgwire

// errors.go: rendering bytdb errors as ErrorResponse messages. The
// error's structured fields (serr UserFields) map onto the protocol's
// typed fields — a "pos" byte offset becomes Position (1-based
// character offset), the message stays Message, and the remaining
// fields join into Detail — rather than being flattened into one
// string.

import (
	"context"
	"errors"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/rohanthewiz/bytdb"
	"github.com/rohanthewiz/serr"
)

// sqlstateOf picks the SQLSTATE for err: by its bytdb sentinel when it
// has one (deep-look D-56: the engine and SQL layer classify the
// errors callers branch on), else by message text (sqlstate).
func sqlstateOf(err error, msg string, hasPos bool) string {
	switch {
	case hasPos && !positionedDataError(msg):
		return "42601" // syntax_error
	case errors.Is(err, bytdb.ErrNoSuchTable):
		return "42P01" // undefined_table
	case errors.Is(err, bytdb.ErrNoSuchColumn):
		return "42703" // undefined_column
	case errors.Is(err, bytdb.ErrUniqueViolation):
		return "23505" // unique_violation
	case errors.Is(err, bytdb.ErrNotNull):
		return "23502" // not_null_violation
	case errors.Is(err, bytdb.ErrForeignKey):
		return "23503" // foreign_key_violation
	case errors.Is(err, bytdb.ErrCheck):
		return "23514" // check_violation
	case errors.Is(err, bytdb.ErrRelationExists):
		return "42P07" // duplicate_table
	case errors.Is(err, bytdb.ErrDependentObjects):
		return "2BP01" // dependent_objects_still_exist: a RESTRICT drop
	}
	return sqlstate(msg, hasPos)
}

// positionedDataError reports a lexer error that carries a source
// position but is not a syntax error: the literal parsed, and its value
// is what Postgres refuses. An E-string whose escapes spell invalid
// UTF-8 or a NUL is 22021 there, position and all (NP-36). The rule
// that a positioned error is 42601 used to claim it.
func positionedDataError(msg string) bool {
	return strings.HasPrefix(msg, `invalid byte sequence for encoding "UTF8"`)
}

// sqlstate picks a five-character SQLSTATE code from an error's
// message: the fallback for errors no sentinel classifies, keyed off
// the stable message texts; anything unrecognized is XX000
// (internal_error).
func sqlstate(msg string, hasPos bool) string {
	switch {
	case hasPos && !positionedDataError(msg):
		return "42601" // syntax_error
	// Extended-protocol object errors (NP-30), first so that no broader
	// rule below can claim them through a portal's name. Postgres's
	// wording and codes: a missing portal, a named one bound twice, a
	// completed non-row portal executed again, and a Parse of several
	// statements.
	case strings.HasPrefix(msg, `portal "`) && strings.HasSuffix(msg, `" does not exist`):
		return "34000" // invalid_cursor_name
	case strings.HasPrefix(msg, `portal "`) && strings.HasSuffix(msg, `" already exists`):
		return "42P03" // duplicate_cursor
	case strings.HasPrefix(msg, `portal "`) && strings.HasSuffix(msg, `" cannot be run`):
		return "55000" // object_not_in_prerequisite_state
	case msg == "cannot insert multiple commands into a prepared statement",
		strings.HasPrefix(msg, "multiple assignments to same column "): // UPDATE SET (NP-36)
		return "42601" // syntax_error
	// A frontend message that does not parse: a missing terminator, a
	// short body, or an unknown Describe/Close kind. Postgres reports
	// these as 08P01 ("invalid message format", "invalid DESCRIBE
	// message subtype").
	case strings.HasPrefix(msg, "bad ") && strings.HasSuffix(msg, " message"),
		msg == "bad Describe kind", msg == "bad Close kind":
		return "08P01" // protocol_violation
	case strings.Contains(msg, "no such table"),
		strings.HasPrefix(msg, `relation "`) && strings.HasSuffix(msg, `" does not exist`),
		// A locking clause's OF naming no FROM item (N-162).
		strings.HasPrefix(msg, `relation "`) && strings.Contains(msg, `" in FOR `) &&
			strings.HasSuffix(msg, ` clause not found in FROM clause`):
		return "42P01" // undefined_table
	// A locking clause on a query whose rows are not table rows, or on
	// a VALUES list, WITH query or function (N-162): Postgres's
	// CheckSelectLocking and transformLockingClause refusals. Ahead of
	// every other case, since the shape is named at the end ("... is not
	// allowed with window functions") where looser matches could claim it.
	case lockingRefusal(msg):
		return "0A000" // feature_not_supported
	// The text form of bytdb.ErrRelationExists, for an error that lost
	// its sentinel on the way (re-raised from text, or an embedder's own
	// wording). Postgres uses 42P07 for every relation kind: table,
	// view, sequence and index alike. It sits ahead of the 42710 case
	// below, which would otherwise claim a relation whose name contains
	// "constraint". The "skipping" notice never reaches here (noticeBody
	// maps it), and the anchored suffix keeps it out regardless.
	case strings.HasPrefix(msg, `relation "`) && strings.HasSuffix(msg, `" already exists`):
		return "42P07" // duplicate_table
	// Also Postgres's wording for ALTER COLUMN / ADD PRIMARY KEY naming
	// a missing column, and CREATE TABLE's key naming an undeclared one.
	// The `column "` prefix keeps a constraint's "does not exist"
	// (42704, below) out of this case.
	case strings.Contains(msg, "no such column"),
		strings.Contains(msg, "primary key column not declared"),
		strings.HasPrefix(msg, `column "`) && strings.HasSuffix(msg, `" does not exist`),
		strings.HasPrefix(msg, `column "`) && strings.Contains(msg, `" specified in USING clause does not exist in `):
		return "42703" // undefined_column
	// ON CONFLICT DO UPDATE on a target called excluded (N-186). Ahead of
	// the column's code, which goes by the word "ambiguous" alone.
	case strings.HasPrefix(msg, `table reference "`) && strings.HasSuffix(msg, `" is ambiguous`):
		return "42P09" // ambiguous_alias
	case strings.Contains(msg, "ambiguous"),
		strings.HasPrefix(msg, `common column name "`): // JOIN ... USING (N-176)
		return "42702" // ambiguous_column
	// A column named twice in a key, a RENAME onto a taken name, or a
	// view whose output columns repeat a name (N-086; the `column "`
	// prefix keeps the 42712 `WITH query name "q" specified more than
	// once` out). This must precede the 23505 case: "duplicate primary
	// key column" is a DDL mistake, but it contains "duplicate primary
	// key", the data-conflict wording, and used to be reported as
	// unique_violation.
	case strings.Contains(msg, "duplicate primary key column"),
		strings.Contains(msg, "appears twice in primary key"),
		strings.HasPrefix(msg, `column "`) && strings.HasSuffix(msg, `" already exists`),
		strings.HasPrefix(msg, `column "`) && strings.HasSuffix(msg, `" specified more than once`):
		return "42701" // duplicate_column
	case strings.Contains(msg, "duplicate primary key"),
		strings.Contains(msg, "unique index violation"),
		strings.HasPrefix(msg, "duplicate key value violates unique constraint"),
		strings.Contains(msg, "could not create unique index"):
		return "23505" // unique_violation
	// "UNION types boolean and bigint cannot be matched": a set
	// operation's arms with no common type (N-070), Postgres's wording.
	// "could not determine polymorphic type ...": an anyarray function
	// given only an untyped literal, cardinality('{a}') (N-090).
	// "cannot subscript type text because it does not support
	// subscripting" and "array subscript must have type integer": a
	// subscript on a non-array or with a non-integer index (N-097).
	case strings.Contains(msg, "cannot be cast automatically"),
		strings.HasSuffix(msg, "cannot be matched"),
		strings.HasPrefix(msg, "could not determine polymorphic type"),
		strings.HasSuffix(msg, "does not support subscripting"),
		msg == "array subscript must have type integer":
		return "42804" // datatype_mismatch
	// Every refusal here protects the one-primary-key-per-table
	// invariant. Postgres itself uses 42P16 for a second key (in CREATE
	// TABLE, ALTER TABLE ADD PRIMARY KEY, or ADD COLUMN ... PRIMARY KEY)
	// and for DROP NOT NULL on a key column. The rest exist because
	// bytdb requires a key where Postgres would allow a keyless table:
	// CREATE TABLE without one, dropping the pkey constraint, or
	// dropping a key column (Postgres would drop the key with it).
	// "multiple primary keys" matches both the parser's short form and
	// the ALTER form ("... for table "t" are not allowed").
	case strings.Contains(msg, "multiple primary keys"),
		strings.Contains(msg, "cannot add a primary key column"),
		strings.Contains(msg, "cannot drop constraint"),
		strings.Contains(msg, "cannot drop a primary key column"),
		strings.Contains(msg, "a primary key is required"),
		strings.HasSuffix(msg, `" is in a primary key`):
		return "42P16" // invalid_table_definition
	// Interval input (N-053) takes datetime.c's codes, not the generic
	// 22P02: a malformed interval is invalid_datetime_format, a field
	// that overflows its unit interval_field_overflow.
	// Date and timestamp input follow (N-066): date_in and timestamp_in
	// report a malformed string as 22007, and a well-formed one whose
	// field is out of range ('2024-13-01', '2024-02-30') as 22008.
	case strings.Contains(msg, "invalid input syntax for type interval"),
		strings.Contains(msg, "invalid input syntax for type date"),
		strings.Contains(msg, "invalid input syntax for type timestamp"):
		return "22007" // invalid_datetime_format
	case msg == "date/time field value out of range",
		// make_date's (and make_date(0, ...)'s: there is no year 0, N-115).
		strings.HasPrefix(msg, "date field value out of range: "):
		return "22008" // datetime_field_overflow
	// to_char(interval) with a calendar pattern (Day, Month, AM; N-069).
	case msg == "invalid format specification for an interval value":
		return "22007" // invalid_datetime_format
	case strings.Contains(msg, "interval field value out of range"):
		return "22015" // interval_field_overflow
	// Every per-type literal parse failure (int, float, bool, bytea,
	// date, timestamp, uuid, json) shares this wording, as in Postgres.
	case strings.Contains(msg, "invalid input syntax for type"):
		return "22P02" // invalid_text_representation
	// array_in's refusal of text that is no array: '{a' cast to text[],
	// or an untyped literal beside an array under || ('c' in
	// tags || 'c', which reads as an array, N-088). It was XX000.
	// An E-string escape that spells bytes no UTF-8 text may hold: an
	// invalid sequence, or a NUL (NP-36). Postgres's code for both.
	case strings.HasPrefix(msg, `invalid byte sequence for encoding "UTF8"`):
		return "22021" // character_not_in_repertoire
	// chr()'s refusals, with Postgres's codes (NP-36).
	case msg == "character number must be positive":
		return "22023" // invalid_parameter_value
	case msg == "null character not permitted",
		strings.HasPrefix(msg, "requested character too large for encoding"),
		strings.HasPrefix(msg, "requested character not valid for encoding"):
		return "54000" // program_limit_exceeded
	case strings.HasPrefix(msg, "malformed array literal"):
		return "22P02" // invalid_text_representation
	// array_position(a, x, NULL) (N-090).
	case strings.HasPrefix(msg, "initial position must not be null"):
		return "22004" // null_value_not_allowed
	// format()'s refusals (N-091), in Postgres's codes: a malformed
	// specifier or a missing argument is 22023, %I over NULL 22004, and
	// a position or width past int32 22003.
	case msg == "unterminated format() type specifier",
		strings.HasPrefix(msg, "unrecognized format() type specifier "),
		msg == "too few arguments for format()",
		msg == "format specifies argument 0, but arguments are numbered from 1",
		msg == `width argument position must be ended by "$"`:
		return "22023" // invalid_parameter_value
	case msg == "null values cannot be formatted as an SQL identifier":
		return "22004" // null_value_not_allowed
	case msg == "number is out of range":
		return "22003" // numeric_value_out_of_range
	// Arithmetic range and domain errors, numeric's (N-048) and the
	// integer ones that predate it, which used to fall through to XX000.
	case msg == "bigint out of range", msg == "integer out of range",
		msg == "smallint out of range", // ::int2 (N-058)
		msg == "numeric field overflow",
		msg == "value overflows numeric format",
		msg == "money out of range",
		msg == "value out of range: overflow",
		// Text input past the type: money's, and the integer casts'
		// value "3000000000" is out of range for type integer (N-058).
		strings.HasPrefix(msg, `value "`) && strings.Contains(msg, `" is out of range for type `),
		// float8in / float4in's wording, for a text float parameter
		// past its type (NP-31).
		strings.HasPrefix(msg, `"`) && (strings.HasSuffix(msg, `" is out of range for type double precision`) ||
			strings.HasSuffix(msg, `" is out of range for type real`)):
		return "22003" // numeric_value_out_of_range
	case msg == "division by zero":
		return "22012" // division_by_zero
	// A subquery or a set operation's arm with the wrong number of
	// columns (N-175).
	case msg == "subquery must return only one column", msg == "subquery has too many columns",
		strings.HasPrefix(msg, "each ") && strings.HasSuffix(msg, " query must have the same number of columns"):
		return "42601" // syntax_error
	// A scalar subquery with a second row, and an upsert whose rows
	// meet the same target row twice (N-170).
	case msg == "more than one row returned by a subquery used as an expression",
		strings.HasPrefix(msg, "ON CONFLICT DO UPDATE command cannot affect row a second time"):
		return "21000" // cardinality_violation
	// The math functions' domain errors, in Postgres's wording and codes
	// (N-052: decimal.ErrSqrtNegative etc., and the float versions).
	case strings.HasPrefix(msg, "cannot take logarithm of "):
		return "2201E" // invalid_argument_for_logarithm
	case msg == "cannot take square root of a negative number",
		msg == "zero raised to a negative power is undefined",
		msg == "a negative number raised to a non-integer power yields a complex result":
		return "2201F" // invalid_argument_for_power_function
	case msg == "argument of ntile must be greater than zero":
		return "22014" // invalid_argument_for_ntile_function (N-104)
	case strings.HasPrefix(msg, "NUMERIC precision "), strings.HasPrefix(msg, "NUMERIC scale "):
		return "22023" // invalid_parameter_value
	// numeric NaN / ±Infinity cast to an integer type (N-051): Postgres
	// raises these as feature_not_supported.
	case strings.HasPrefix(msg, "cannot convert NaN to "),
		strings.HasPrefix(msg, "cannot convert infinity to "):
		return "0A000" // feature_not_supported
	// decimal.ErrSpecial's text, from before numeric had NaN and
	// Infinity (N-051); nothing in bytdb raises it now, but a caller
	// holding the deprecated error still maps to the code it had.
	case msg == "numeric NaN and Infinity are not supported":
		return "0A000" // feature_not_supported
	// to_timestamp of a NaN, float8's or (since N-051) numeric's; and
	// interval and timestamp arithmetic leaving their ranges (N-053).
	// "cannot subtract infinite timestamps" is Postgres 16's refusal of
	// timestamp - timestamp with an infinite side; since N-069 bytdb
	// follows Postgres 17, which returns an infinite interval there, but
	// a bytdb release from before then still raises it.
	case msg == "timestamp cannot be NaN",
		msg == "interval out of range",
		msg == "timestamp out of range",
		msg == "date out of range", // a binary date parameter or result past Postgres's range (NP-31)
		msg == "cannot subtract infinite timestamps":
		return "22008" // datetime_field_overflow
	// Bit strings (N-053): bit_in's digit errors, the length rules of
	// bit(n) (exact) and bit varying(n) (at most), the bitwise operators'
	// equal-size rule, and get_bit/set_bit's arguments.
	case strings.HasSuffix(msg, `is not a valid binary digit`),
		strings.HasSuffix(msg, `is not a valid hexadecimal digit`):
		return "22P02" // invalid_text_representation
	case strings.HasPrefix(msg, "bit string length ") && strings.Contains(msg, " does not match type bit("),
		strings.HasPrefix(msg, "cannot AND bit strings"),
		strings.HasPrefix(msg, "cannot OR bit strings"),
		strings.HasPrefix(msg, "cannot XOR bit strings"):
		return "22026" // string_data_length_mismatch
	case strings.HasPrefix(msg, "bit string too long for type bit varying("),
		strings.HasPrefix(msg, "value too long for type character varying("): // XX000 before N-177
		return "22001" // string_data_right_truncation
	// substring with a negative length, and overlay starting before
	// position 1 (N-067), which the standard defines through substring.
	case msg == "negative substring length not allowed":
		return "22011" // substring_error
	case strings.HasPrefix(msg, "bit index ") && strings.Contains(msg, " out of valid range"):
		return "2202E" // array_subscript_error
	case msg == "new bit must be 0 or 1":
		return "22023" // invalid_parameter_value
	// A negative (or NaN) RANGE frame offset, numeric or interval.
	case msg == "invalid preceding or following size in window function":
		return "22013" // invalid_preceding_or_following_size
	// extract / date_part / date_trunc units: a known unit that a type
	// has no use for, and a word that is no unit at all.
	case strings.HasPrefix(msg, `unit "`) && strings.Contains(msg, `" not supported for type `):
		return "0A000" // feature_not_supported
	case strings.HasPrefix(msg, `unit "`) && strings.Contains(msg, `" not recognized for type `):
		return "22023" // invalid_parameter_value
	// encode / decode (sql/encode.go, N-126).
	case strings.HasPrefix(msg, "unrecognized encoding: "),
		strings.HasPrefix(msg, "invalid hexadecimal d"), // digit, data: odd number of digits
		strings.HasSuffix(msg, " while decoding base64 sequence"),
		msg == "invalid base64 end sequence":
		return "22023" // invalid_parameter_value
	// LIKE: a pattern ending in its escape, and an ESCAPE of more than
	// one character (sql/like_escape.go, N-136).
	case msg == "LIKE pattern must not end with escape character", msg == "invalid escape string":
		return "22025" // invalid_escape_sequence
	// AT TIME ZONE / timezone() with a name that is no abbreviation,
	// tzdata zone or POSIX string (internal/tz, N-136).
	case strings.HasPrefix(msg, `time zone "`) && strings.HasSuffix(msg, `" not recognized`):
		return "22023" // invalid_parameter_value
	// Bind-time parameter decoding (values.go). A malformed binary value
	// is Postgres's 22P03; a malformed text value is the same 22P02 as a
	// bad literal. The space count pins the text form to "bad <type>
	// parameter", so no other "bad ..." message can fall into it
	// ("bad parameter format code" does not end in "parameter" anyway;
	// it is a protocol violation, mapped below).
	case strings.HasPrefix(msg, "bad binary ") && strings.HasSuffix(msg, " parameter"):
		return "22P03" // invalid_binary_representation
	case strings.HasPrefix(msg, "bad ") && strings.HasSuffix(msg, " parameter") &&
		strings.Count(msg, " ") == 2:
		return "22P02" // invalid_text_representation
	case strings.Contains(msg, "violates not-null constraint"),
		strings.Contains(msg, "primary key column may not be NULL"),
		strings.Contains(msg, "contains null values"):
		return "23502" // not_null_violation
	case strings.Contains(msg, "violates foreign key constraint"):
		return "23503" // foreign_key_violation
	case strings.Contains(msg, "truncate a table referenced in a foreign key"):
		return "0A000" // feature_not_supported (Postgres's code for it sans CASCADE)
	// Subquery shapes the subquery executor does not run (LIMIT/OFFSET
	// until deep-look D-27; UNION and GROUP BY in a scalar subquery).
	// The typed bind pass's refusals, in Postgres's wording.
	case strings.HasPrefix(msg, "operator does not exist"),
		strings.HasPrefix(msg, "function ") && strings.Contains(msg, " does not exist"):
		return "42883" // undefined_function
	// The reg* types' text input (N-092, sql/regtypes.go): a name that
	// names nothing, and the input functions' syntax errors, worded and
	// coded as Postgres's regproc.c and type grammar raise them.
	// ('function "now" does not exist' and 'operator does not exist: +'
	// take the 42883 case above.)
	case strings.HasPrefix(msg, `type "`) && strings.HasSuffix(msg, `" does not exist`),
		strings.HasPrefix(msg, `role "`) && strings.HasSuffix(msg, `" does not exist`):
		return "42704" // undefined_object
	case strings.HasPrefix(msg, `schema "`) && strings.HasSuffix(msg, `" does not exist`):
		return "3F000" // invalid_schema_name
	case strings.HasPrefix(msg, `invalid type name "`),
		strings.HasPrefix(msg, "improper qualified name (too many dotted names): "):
		return "42601" // syntax_error
	case msg == "invalid name syntax":
		return "42602" // invalid_name
	case msg == "expected a left parenthesis", msg == "expected a right parenthesis",
		msg == "expected a type name", msg == "improper type name":
		return "22P02" // invalid_text_representation
	case msg == "missing argument":
		return "42P02" // undefined_parameter
	case msg == "too many arguments":
		return "54023" // too_many_arguments
	case strings.HasPrefix(msg, "cross-database references are not implemented: "):
		return "0A000" // feature_not_supported
	// The built-in catalog (N-093): a regproc or regoper name that
	// matches more than one function or operator, and
	// pg_get_functiondef of an aggregate (\sf count).
	case strings.HasPrefix(msg, "more than one function named "),
		strings.HasPrefix(msg, "more than one operator named "):
		return "42725" // ambiguous_function
	case strings.HasPrefix(msg, `"`) && strings.HasSuffix(msg, `" is an aggregate function`):
		return "42809" // wrong_object_type
	case strings.HasPrefix(msg, "precision for type float must be "):
		return "22023" // invalid_parameter_value
	case strings.HasPrefix(msg, "cannot cast type "):
		return "42846" // cannot_coerce
	// Set-returning functions (N-077): an overload untyped literals
	// cannot choose (unnest('{1,2}')), a column alias list longer than
	// a FROM function's columns, the placements Postgres refuses and
	// the ones bytdb does not implement, and generate_series's
	// argument checks.
	case strings.HasPrefix(msg, "function ") && strings.HasSuffix(msg, " is not unique"):
		return "42725" // ambiguous_function
	case (strings.HasPrefix(msg, `table "`) || strings.HasPrefix(msg, `WITH query "`)) &&
		strings.Contains(msg, " columns available but ") && strings.HasSuffix(msg, " columns specified"),
		strings.HasPrefix(msg, "invalid reference to FROM-clause entry for table "):
		return "42P10" // invalid_column_reference
	// Grouping errors: an aggregate where its query may not aggregate
	// (a FROM function's arguments, WHERE, GROUP BY, JOIN conditions,
	// FILTER, UPDATE, RETURNING, VALUES, a CHECK constraint; N-105
	// moved several to the typing pass) or inside another aggregate of
	// its level, a column an aggregate query reads that neither GROUP
	// BY nor an aggregate covers, and a subquery's outer reference to
	// such a column (N-102). They used to fall through to XX000.
	case strings.HasPrefix(msg, "aggregate functions are not allowed in "),
		msg == "aggregate function calls cannot be nested",
		strings.HasPrefix(msg, `column "`) &&
			strings.HasSuffix(msg, `" must appear in the GROUP BY clause or be used in an aggregate function`),
		strings.HasPrefix(msg, `subquery uses ungrouped column "`) && strings.HasSuffix(msg, `" from outer query`):
		return "42803" // grouping_error
	case strings.HasPrefix(msg, "set-returning functions are not allowed in "),
		strings.HasPrefix(msg, "set-returning functions ") && strings.HasSuffix(msg, " are not supported"),
		msg == "set-returning functions must appear at top level of FROM",
		msg == "set-returning function called in context that cannot accept a set",
		msg == "aggregate function calls cannot contain set-returning function calls",
		msg == "window function calls cannot contain set-returning function calls",
		strings.HasPrefix(msg, "function arguments in FROM cannot reference other FROM items"),
		// An aggregate that Postgres hands to the enclosing query where
		// bytdb's move does not reach (a derived table inside the
		// subquery, a subquery in the call's argument; N-105): refused
		// rather than folded as a constant.
		msg == "an aggregate whose arguments are all outer-query columns is not supported",
		// An ORDER BY inside a window aggregate's call
		// (string_agg(x, ',' order by id) over (...)): Postgres's own
		// refusal and wording, which fell through to XX000 (N-157).
		msg == "aggregate ORDER BY is not implemented for window functions":
		return "0A000" // feature_not_supported
	case msg == "step size cannot equal zero",
		msg == "step size cannot be infinite",
		strings.HasSuffix(msg, " cannot be NaN") && (strings.HasPrefix(msg, "start value ") ||
			strings.HasPrefix(msg, "stop value ") || strings.HasPrefix(msg, "step size ")),
		strings.HasSuffix(msg, " cannot be infinity") && (strings.HasPrefix(msg, "start value ") ||
			strings.HasPrefix(msg, "stop value ") || strings.HasPrefix(msg, "step size ")):
		return "22023" // invalid_parameter_value
	case strings.Contains(msg, "subquery is not supported"),
		msg == "an alias on a parenthesized join is not supported",
		strings.Contains(msg, "cached plan must not change result type"),
		strings.HasPrefix(msg, "a primary key index cannot be renamed"):
		return "0A000" // feature_not_supported
	// Schema changes refused because another object depends on the
	// target. The drops themselves follow Postgres (N-056, bytdb's
	// drop.go): DROP TABLE / VIEW / INDEX / COLUMN without CASCADE
	// refuse with Postgres's "cannot drop X because other objects depend
	// on it". That error carries bytdb.ErrDependentObjects, mapped above,
	// and the text case here keeps it 2BP01 when it reaches this switch
	// without the sentinel. The rest are changes bytdb refuses where
	// Postgres would allow them, because bytdb tracks dependencies by
	// name and Postgres by oid: renaming a referenced table or column,
	// changing a FK column's type, renaming a column a CHECK mentions,
	// replacing the primary key a foreign key relies on. The remedy is
	// to remove the dependent object first and retry. 0A000 would tell a
	// client the change can never work, and it can once the dependent
	// object is gone.
	// The wordings covered, by origin:
	//   "... because other objects depend on it|them" DROP TABLE/VIEW/INDEX/COLUMN, RENAME COLUMN (CHECK)
	//   "... a foreign key depends on"                 PK replace
	//   "... referenced by a foreign key"             RENAME TABLE/COLUMN, ALTER TYPE
	//   "cannot change the type of a foreign key column"
	// The truncate case above says "referenced in", not "by", so it
	// keeps Postgres's 0A000.
	case strings.Contains(msg, "because other objects depend on "),
		strings.Contains(msg, "a foreign key depends on"),
		strings.HasPrefix(msg, "cannot ") && (strings.Contains(msg, "referenced by a foreign key") ||
			strings.Contains(msg, "a foreign key column")):
		return "2BP01" // dependent_objects_still_exist
	case strings.Contains(msg, "violates check constraint"),
		strings.Contains(msg, "is violated by some row"):
		return "23514" // check_violation
	case strings.Contains(msg, "constraint") && strings.Contains(msg, "already exists"):
		return "42710" // duplicate_object
	case strings.Contains(msg, "constraint") && strings.Contains(msg, "does not exist"):
		return "42704" // undefined_object
	// DROP INDEX of a missing index: the SQL layer's Postgres wording, and
	// the engine's own text for a table-qualified DROP INDEX ... ON t.
	// Both used to fall through to XX000, and a migration tool that
	// tolerates 42704 then saw an internal error.
	case strings.HasPrefix(msg, `index "`) && strings.HasSuffix(msg, `" does not exist`),
		strings.Contains(msg, "no such index"),
		strings.HasPrefix(msg, `window "`) && strings.HasSuffix(msg, `" does not exist`): // OVER w (N-082)
		return "42704" // undefined_object
	// Named windows (N-082): a duplicate WINDOW name, and the rules on
	// what OVER (w ...) may add to the window it names.
	case strings.HasPrefix(msg, `window "`) && strings.HasSuffix(msg, `" is already defined`),
		strings.HasPrefix(msg, "cannot override PARTITION BY clause of window"),
		strings.HasPrefix(msg, "cannot override ORDER BY clause of window"),
		strings.HasPrefix(msg, "cannot copy window"),
		// A window function where none may appear: VALUES, RETURNING,
		// UPDATE SET, a CHECK constraint, a USING transform (NP-36).
		strings.HasPrefix(msg, "window functions are not allowed in "):
		return "42P20" // windowing_error
	case strings.Contains(msg, "prepared statement already exists"):
		return "42P05" // duplicate_prepared_statement
	case strings.Contains(msg, "too many prepared statements"),
		strings.Contains(msg, "too many portals"),
		strings.Contains(msg, "result row limit"),                 // Engine.SetMaxResultRows
		strings.Contains(msg, "transaction write limit exceeded"): // bytdb.ErrTxnTooLarge
		return "54000" // program_limit_exceeded
	// The parser's expression-depth bound (sql maxExprDepth). Postgres
	// reports a statement that would recurse too deeply as 54001
	// (statement_too_complex) — its "stack depth limit exceeded".
	case strings.Contains(msg, "statement too complex"):
		return "54001" // statement_too_complex
	// The engine's memory ceiling (bytdb.ErrOutOfMemory). Postgres
	// raises 53200 when an allocation fails; clients and pools treat
	// the 53 class as "server resources", retryable later, rather than
	// a fault in the statement.
	case strings.Contains(msg, "out of memory"):
		return "53200" // out_of_memory
	// Both are malformed Bind messages rather than bad data: a
	// parameter count that disagrees with the statement, or a format
	// code other than 0 (text) / 1 (binary). Postgres reports the
	// latter as "unsupported format code" under 08P01 too. The format
	// code case cannot reach the "bad <type> parameter" rules above:
	// its message does not end in "parameter".
	case strings.Contains(msg, "wrong number of parameters"),
		strings.Contains(msg, "bad parameter format code"):
		return "08P01" // protocol_violation
	// A negative bound count surfaces at execution (a negative literal
	// is caught at parse and reports 42601 like any syntax error).
	case strings.Contains(msg, "LIMIT must not be negative"):
		return "2201W" // invalid_row_count_in_limit_clause
	case strings.Contains(msg, "OFFSET must not be negative"):
		return "2201X" // invalid_row_count_in_result_offset_clause
	case strings.Contains(msg, "current transaction is aborted"):
		return "25P02" // in_failed_sql_transaction
	case strings.Contains(msg, "read-only transaction"),
		strings.HasPrefix(msg, "cannot make a READ ONLY transaction block writable"):
		return "25006" // read_only_sql_transaction
	// The session surface (deep-look D-51): DEALLOCATE of an unknown
	// name, SHOW / current_setting of an unknown parameter, and a bad
	// parameter value.
	case strings.HasPrefix(msg, `prepared statement "`) && strings.HasSuffix(msg, `" does not exist`):
		return "26000" // invalid_sql_statement_name
	case strings.HasPrefix(msg, "unrecognized configuration parameter"):
		return "42704" // undefined_object
	// The regexp functions (N-074): a bad flag, 'g' where the function
	// has no global form, and a pattern RE2 refuses.
	case strings.HasPrefix(msg, "invalid regular expression option: "),
		strings.HasSuffix(msg, `() does not support the "global" option`):
		return "22023" // invalid_parameter_value
	case strings.HasPrefix(msg, "invalid regular expression"):
		return "2201B" // invalid_regular_expression
	case strings.HasPrefix(msg, `regular expression option "b"`):
		return "0A000" // feature_not_supported
	case strings.HasPrefix(msg, "invalid value for parameter"),
		strings.HasPrefix(msg, "parameter \"") && strings.HasSuffix(msg, "requires a Boolean value"):
		return "22023" // invalid_parameter_value
	case strings.Contains(msg, "cannot run inside a transaction block"),
		strings.Contains(msg, "must be called before any query"):
		return "25001" // active_sql_transaction (late SET TRANSACTION)
	case strings.Contains(msg, "can only be used in transaction blocks"):
		return "25P01" // no_active_sql_transaction
	case strings.Contains(msg, "savepoint") && strings.Contains(msg, "does not exist"):
		return "3B001" // invalid_savepoint_specification
	case strings.Contains(msg, "not yet defined in this session"):
		return "55000" // object_not_in_prerequisite_state (lastval/currval)
	// ALTER COLUMN ... RESTART on a column with no counter: Postgres's
	// wording and code.
	case strings.HasSuffix(msg, "is not an identity column"):
		return "55000" // object_not_in_prerequisite_state
	// A RESTART value outside the counter's bounds, from ALTER SEQUENCE
	// or ALTER COLUMN ... RESTART. Postgres reports both as 22023.
	case strings.HasPrefix(msg, "RESTART value ("):
		return "22023" // invalid_parameter_value
	}
	return "XX000"
}

// cancelBody builds the ErrorResponse for a canceled statement:
// SQLSTATE 57014 (query_canceled) at ordinary ERROR severity — the
// connection survives; only the statement died.
func cancelBody(msg string) wbuf {
	var b wbuf
	b.byte('S')
	b.cstr("ERROR")
	b.byte('V')
	b.cstr("ERROR")
	b.byte('C')
	b.cstr("57014")
	b.byte('M')
	b.cstr(msg)
	b.byte(0)
	return b
}

// fatalBody builds an ErrorResponse body at FATAL severity — the
// severity Postgres uses when the server, not the statement, is about
// to end the connection (e.g. the idle-in-transaction timeout).
func fatalBody(msg, code string) wbuf {
	var b wbuf
	b.byte('S')
	b.cstr("FATAL")
	b.byte('V')
	b.cstr("FATAL")
	b.byte('C')
	b.cstr(code)
	b.byte('M')
	b.cstr(msg)
	b.byte(0)
	return b
}

// fatalize raises an ERROR-severity ErrorResponse body (errorBody,
// cancelBody, conflictBody) to FATAL in place, keeping its SQLSTATE and
// fields. Every such body opens with the same two severity fields, and
// "ERROR" and "FATAL" are both five bytes, so the swap never moves a
// byte. A body that does not open that way is returned unchanged.
func fatalize(b wbuf) wbuf {
	const head = "SERROR\x00VERROR\x00"
	//            0123456789...: S at 0, text at 1:6, V at 7, text at 8:13
	if len(b) >= len(head) && string(b[:len(head)]) == head {
		copy(b[1:6], "FATAL")
		copy(b[8:13], "FATAL")
	}
	return b
}

// conflictBody builds the ErrorResponse for an optimistic-concurrency
// loss: SQLSTATE 40001 (serialization_failure) with Postgres's exact
// message and retry hint — connection pools and ORM retry middleware
// pattern-match all three. Reaching here means the server has already
// spent its own retries where it safely could (autocommit statements);
// what remains is genuinely the client's to re-run.
func conflictBody() wbuf {
	var b wbuf
	b.byte('S')
	b.cstr("ERROR")
	b.byte('V')
	b.cstr("ERROR")
	b.byte('C')
	b.cstr("40001")
	b.byte('M')
	b.cstr("could not serialize access due to concurrent update")
	b.byte('H')
	b.cstr("The transaction might succeed if retried.")
	b.byte(0)
	return b
}

// noticeBody builds a NoticeResponse body for one line of a statement's
// notice: the same field format as ErrorResponse, with the severity and
// code Postgres uses for the same message.
//
//	message                                     severity  code
//	──────────────────────────────────────────  ────────  ──────────────────────
//	relation "x" already exists, skipping       NOTICE    42P07 duplicate_table
//	column "c" of relation "t" already
//	  exists, skipping                          NOTICE    42701 duplicate_column
//	… does not exist, skipping                  NOTICE    00000
//	drop cascades to … (DROP … CASCADE)         NOTICE    00000
//	compacted the storage log: … (VERBOSE)      INFO      00000
//	there is already a transaction in progress  WARNING   25001
//	there is no transaction in progress,
//	  SET TRANSACTION outside a block           WARNING   25P01
//	identifier "…" will be truncated to "…"     NOTICE    42622 name_too_long
//	anything else, e.g. VACUUM's
//	  skipping "v" --- cannot vacuum …          WARNING   01000
//
// The IF [NOT] EXISTS skips used to go out as WARNING/01000 too. A client
// that logs or filters by severity showed them as warnings, though
// Postgres treats them as routine. VACUUM's non-table skip is a real
// WARNING in Postgres and stays one: it doesn't end in ", skipping".
func noticeBody(msg string) wbuf {
	severity, code := "WARNING", "01000" // warning
	switch {
	case strings.HasSuffix(msg, " already exists, skipping"):
		severity, code = "NOTICE", "42P07" // duplicate_table
		if strings.HasPrefix(msg, "column ") {
			code = "42701" // duplicate_column
		}
	case strings.HasSuffix(msg, " does not exist, skipping"),
		strings.HasPrefix(msg, "drop cascades to "):
		// Postgres's DROP ... IF EXISTS skips and DROP ... CASCADE's
		// report carry no errcode, so they get the NOTICE default,
		// successful_completion.
		severity, code = "NOTICE", "00000"
	case strings.HasPrefix(msg, `identifier "`) && strings.Contains(msg, `" will be truncated to "`):
		// The lexer's notice for an identifier over 63 bytes (N-063),
		// Postgres's scanner's wording and code.
		severity, code = "NOTICE", "42622" // name_too_long
	case strings.HasPrefix(msg, "compacted the storage log: "):
		// VACUUM VERBOSE's report (sql.vacuumReport). Postgres sends
		// VERBOSE output at INFO, which clients always receive, whatever
		// client_min_messages says.
		severity, code = "INFO", "00000"
	case strings.Contains(msg, "already a transaction"):
		code = "25001" // active_sql_transaction
	case strings.Contains(msg, "no transaction"):
		code = "25P01" // no_active_sql_transaction
	case strings.Contains(msg, "can only be used in transaction blocks"):
		code = "25P01" // no_active_sql_transaction (stray SET TRANSACTION)
	}
	var b wbuf
	b.byte('S')
	b.cstr(severity)
	b.byte('V')
	b.cstr(severity)
	b.byte('C')
	b.cstr(code)
	b.byte('M')
	b.cstr(msg)
	b.byte(0)
	return b
}

// sqlPos reports the "pos" field's byte offset, or -1 when the error
// has none (or it does not parse). errorBody needs the SQLSTATE, which
// depends on it, before walking the rest of the fields.
func sqlPos(flds []string) int {
	for i := 0; i+1 < len(flds); i += 2 {
		if flds[i] == "pos" {
			if p, err := strconv.Atoi(flds[i+1]); err == nil {
				return p
			}
		}
	}
	return -1
}

// objFields collects an integrity violation's object names for the
// ErrorResponse's s/t/c/n fields (N-062). The first value of each kind
// wins: an error wrapped twice repeats its table field, and the inner,
// original one comes first.
type objFields struct {
	table, column, constraint string
}

// take records k=v if k names an object field, reporting whether it did.
func (o *objFields) take(k, v string) bool {
	var dst *string
	switch k {
	case "table":
		dst = &o.table
	case "column":
		dst = &o.column
	case "constraint":
		dst = &o.constraint
	default:
		return false
	}
	if *dst == "" {
		*dst = v
	}
	return true
}

// write appends the fields in Postgres's order (schema, table, column,
// constraint). Every bytdb relation lives in the public schema, so s is
// public whenever there is a table to qualify.
func (o *objFields) write(b *wbuf) {
	if o.table != "" {
		b.byte('s')
		b.cstr("public")
		b.byte('t')
		b.cstr(o.table)
	}
	if o.column != "" {
		b.byte('c')
		b.cstr(o.column)
	}
	if o.constraint != "" {
		b.byte('n')
		b.cstr(o.constraint)
	}
}

// errorBody builds an ErrorResponse body. query is the full text the
// position should index into and base the byte offset of the failing
// statement within it (0 when they are the same string).
func errorBody(err error, query string, base int) wbuf {
	// A canceled or timed-out statement gets Postgres's exact 57014
	// wording rather than the internal error chain: clients and
	// connection pools pattern-match both the code and the message.
	if errors.Is(err, context.DeadlineExceeded) {
		return cancelBody("canceling statement due to statement timeout")
	}
	if errors.Is(err, context.Canceled) {
		return cancelBody("canceling statement due to user request")
	}
	// An optimistic-concurrency loss likewise gets Postgres's canonical
	// rendering rather than the engine's error text.
	if errors.Is(err, bytdb.ErrTxConflict) {
		return conflictBody()
	}
	msg := err.Error()
	flds := serr.SErrFromErr(err).UserFields()
	pos := -1
	code := sqlstateOf(err, msg, sqlPos(flds) >= 0)
	// Integrity violations (class 23) name the objects involved in
	// Postgres's typed fields (N-062): s schema, t table, c column, n
	// constraint. Clients map a violation to its constraint by n (pgx's
	// PgError.ConstraintName, SQLAlchemy's diag.constraint_name), which
	// was empty here, so they had to parse the message. The values are
	// the error's own table/column/constraint context fields. They leave
	// DETAIL, which had carried them as "table: t, constraint: c" (a
	// shape no client matches). Other classes keep those fields in
	// DETAIL: their table context is not Postgres's object report.
	var obj objFields
	lift := strings.HasPrefix(code, "23")
	var detail []string
	var explicit, hint string
	for i := 0; i+1 < len(flds); i += 2 {
		k, v := flds[i], flds[i+1]
		if lift && obj.take(k, v) {
			continue
		}
		if k == "pos" {
			if p, perr := strconv.Atoi(v); perr == nil {
				pos = p
			}
			continue
		}
		if k == "hint" {
			// Postgres's HINT field. It used to ride in DETAIL as
			// "hint: ...", or be dropped beside an explicit detail,
			// which lost the "Use DROP ... CASCADE" advice a RESTRICT
			// drop's refusal carries (N-056).
			hint = v
			continue
		}
		if k == "detail" {
			// A field named detail already holds Postgres's DETAIL
			// sentence ("A field with precision 5, scale 2 must round
			// to ..."), so it goes out as written and alone: the context
			// fields that ride along (table, column, op) would make it a
			// line no client matches.
			explicit = v
			continue
		}
		// Once each: a wrapper repeats the table its error already names
		// (as in bytdb.ErrText, N-177).
		if part := k + ": " + v; !slices.Contains(detail, part) {
			detail = append(detail, part)
		}
	}
	if lift {
		// A class-23 DETAIL is Postgres's sentence or nothing (N-073):
		// the key, the failing row, or (ADD CHECK over existing rows)
		// none at all. Context fields left after the objects were lifted
		// ("op: insert") are bytdb's bookkeeping, not anything Postgres
		// would send, so they stay out.
		detail = nil
	}
	if explicit != "" {
		detail = []string{explicit}
	}
	var b wbuf
	b.byte('S')
	b.cstr("ERROR")
	b.byte('V')
	b.cstr("ERROR")
	b.byte('C')
	b.cstr(code)
	b.byte('M')
	b.cstr(msg)
	if len(detail) > 0 {
		b.byte('D')
		b.cstr(strings.Join(detail, ", "))
	}
	if hint != "" {
		b.byte('H')
		b.cstr(hint)
	}
	if pos >= 0 {
		// Byte offset within the statement -> 1-based character
		// offset within the full query buffer.
		if off := base + pos; off <= len(query) {
			b.byte('P')
			b.cstr(strconv.Itoa(utf8.RuneCountInString(query[:off]) + 1))
		}
	}
	obj.write(&b)
	b.byte(0)
	return b
}

// lockingRefusal reports whether msg is one of Postgres's refusals of a
// locking clause (bytdb's sql/locking.go): "FOR <strength> is not
// allowed with ..." or "FOR <strength> cannot be applied to ...".
func lockingRefusal(msg string) bool {
	for _, st := range [...]string{"FOR UPDATE ", "FOR NO KEY UPDATE ", "FOR SHARE ", "FOR KEY SHARE "} {
		if rest, ok := strings.CutPrefix(msg, st); ok {
			return strings.HasPrefix(rest, "is not allowed with ") || strings.HasPrefix(rest, "cannot be applied to ")
		}
	}
	return false
}
