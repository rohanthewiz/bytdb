// Package bytdb is a relational layer over btypedb, in the way
// CockroachDB layers SQL over Pebble: tables, rows, and (eventually)
// secondary indexes are all encoded into one ordered key space, so
// relational operations become key scans.
//
// Key layout (see the tuple package for the order-preserving encoding):
//
//	tuple(tableID, indexID, pk...) -> tuple(non-pk columns in order)
//
// System state lives at reserved table IDs: table descriptors are rows
// of a descriptors table keyed by name, the table-ID sequence is a
// single key, and named sequences (see seq.go) are rows of a sequences
// table keyed by name. User tables start at ID 100.
package bytdb

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"iter"
	"maps"
	"os"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/rohanthewiz/btypedb"
	"github.com/rohanthewiz/bytdb/citext"
	"github.com/rohanthewiz/bytdb/decimal"
	"github.com/rohanthewiz/bytdb/interval"
	"github.com/rohanthewiz/bytdb/jsonb"
	"github.com/rohanthewiz/bytdb/tuple"
	"github.com/rohanthewiz/serr"
)

const (
	sysIDSeqTableID  = 0 // single key: next table ID to allocate
	sysDescTableID   = 1 // (name) -> JSON TableDesc
	sysSeqTableID    = 2 // (name) -> big-endian uint64: sequence's next value
	sysViewTableID   = 3 // (name) -> JSON ViewDesc
	firstUserTableID = 100

	primaryIndexID = 1

	// identitySeqIndexID is the "index" within the system sequences
	// table holding identity-column counters, keyed by (tableID, colID)
	// — a namespace of their own, so they can never collide with named
	// sequences (index 1) and survive table renames.
	identitySeqIndexID = 2
)

// ColType is a column's SQL-ish type. It decides how Insert coerces
// values and how keys and rows decode.
type ColType string

const (
	TBool   ColType = "bool"
	TInt    ColType = "int"   // int64
	TFloat  ColType = "float" // float64
	TString ColType = "string"
	TBytes  ColType = "bytes"
	// The date/time and UUID types ride on integer and byte runtime
	// representations (see types.go), so keys and index entries order
	// chronologically / bytewise with no new tuple encoding.
	TTimestamp ColType = "timestamp" // int64: microseconds since the Unix epoch, UTC
	// TTimestampNTZ is Postgres's timestamp without time zone (N-124):
	// a wall-clock reading with no zone attached. It rides on the same
	// int64 microseconds as TTimestamp, holding the wall clock as if it
	// were UTC (Postgres stores its timestamp the same way, as a count
	// from its epoch read as UTC), so keys, comparison, hashing and
	// interval arithmetic need nothing new. What differs is meaning, not
	// representation:
	//
	//	                    TTimestamp (timestamptz)   TTimestampNTZ (timestamp)
	//	text output         2024-02-29 12:00:00+00     2024-02-29 12:00:00
	//	text input zone     applied                    ignored, as Postgres does
	//	wire OID            1184                       1114
	//	x AT TIME ZONE z    wall time in z (NTZ)       the instant of wall time x in z
	//
	// bytdb computes in UTC whatever TimeZone is set to (SET time zone
	// is remembered for SHOW, not applied), and Postgres converts between
	// the kinds in the session time zone, so the casts between them are
	// the identity on the microseconds.
	//
	// The persisted name is not "timestamp": that string was TTimestamp's
	// before the two kinds were told apart, and descriptors written then
	// still say it, so an existing column keeps reading as timestamptz.
	TTimestampNTZ ColType = "timestamp_ntz"
	TDate         ColType = "date" // int64: days since the Unix epoch
	TUUID         ColType = "uuid" // []byte: 16 bytes, RFC 4122 order
	// TTextArray rides on a string runtime representation: the
	// canonical Postgres array literal ('{a,"b c"}', see types.go).
	// One dimension, text elements only — enough for the tag/category
	// columns arrays are used for, without a new tuple encoding.
	TTextArray ColType = "text_array"
	// TJSONB's runtime value is JSONB (package jsonb): the canonical
	// re-rendering of the JSON document (see CanonJSONB in types.go),
	// numbers kept as written. Every write path canonicalizes, so
	// whitespace and key order don't matter and the last duplicate key
	// wins; the value's own comparison then treats numbers as numerics,
	// as Postgres does ('1.0'::jsonb = '1'::jsonb, N-099). Its tuple
	// encoding follows citext's split under the string tag: keys hold
	// the numbers in one spelling per value, stored values the text as
	// written. Ordering (ORDER BY, index keys) is bytewise on that key
	// text, not Postgres's jsonb type ordering; jsonb columns are for
	// storage and equality, not range scans.
	TJSONB ColType = "jsonb"
	// TNumeric is Postgres's exact numeric / decimal (N-048). Unlike the
	// types above it has its own runtime representation, Decimal, and
	// its own tuple encoding: equality ignores scale (1.0 = 1.00, one
	// key) while the stored value keeps it, which no existing
	// representation can do. Column.Precision / Column.Scale carry a
	// numeric(p, s) declaration.
	TNumeric ColType = "numeric"
	// TInterval is Postgres's interval (N-053), with its own runtime
	// value, Interval: months, days and microseconds kept apart, since
	// each moves a timestamp differently. Its tuple encoding follows
	// numeric's split: keys encode the span (a month counted as 30 days,
	// a day as 24 hours), so '1 mon' and '30 days' are one key as they
	// are equal in Postgres, while stored values keep the fields as
	// written. Column.IntervalTypmod carries a declaration such as
	// interval day to second(3).
	TInterval ColType = "interval"
	// TMoney is Postgres's money (N-053): a whole number of cents in an
	// int64, the way timestamps ride on int64 microseconds, so keys and
	// comparisons need nothing new. Its text ($1,234.56), its arithmetic
	// (money × float8 rounds back to cents, money / money is float8) and
	// its casts are the SQL layer's, through the helpers in money.go.
	TMoney ColType = "money"
	// TCIText is the citext extension's case-insensitive text (N-053),
	// with its own runtime value, CIText, whose comparison folds case;
	// its tuple encoding keys the lowercase form ('ABC' and 'abc' are
	// one key) and stores the text as written.
	TCIText ColType = "citext"
	// TBit and TVarBit are Postgres's bit(n) and bit varying(n) (N-053),
	// riding on a string of '0'/'1' characters whose byte order is the
	// bit strings' order (see bits.go). Column.MaxLen is n: bit(n) takes
	// exactly n bits (0 reads as bit(1), the bare "bit"), bit varying(n)
	// at most n (0: unlimited).
	TBit    ColType = "bit"
	TVarBit ColType = "varbit"
)

// IsTimestamp reports whether t is either timestamp kind, timestamptz
// (TTimestamp) or timestamp without time zone (TTimestampNTZ). Both are
// int64 microseconds at run time and share every path that only cares
// about the representation: keys, comparison, hashing, interval
// arithmetic, binary wire encoding. Code that has to tell the kinds
// apart (text I/O, OIDs, AT TIME ZONE, type names) switches on the
// constant itself.
func IsTimestamp(t ColType) bool { return t == TTimestamp || t == TTimestampNTZ }

// CIText is the runtime value of a TCIText column (see package citext):
// a string that compares case-insensitively. Insert accepts it, a string
// or []byte; Row.String returns its text.
type CIText = citext.Text

// JSONB is the runtime value of a TJSONB column (see package jsonb): the
// document's canonical text, numbers as written, compared as Postgres
// compares jsonb (numbers by value, so 1.0 = 1). Insert accepts it, a
// string or []byte of JSON text, and canonicalizes any of them; query
// results carry it (before N-099 they carried a plain string), and
// Row.String returns its text. FormatJSONB renders Postgres's printed
// form.
type JSONB = jsonb.Doc

// CITextOID is the pg_type oid bytdb gives citext. Postgres assigns the
// extension type's oid when CREATE EXTENSION runs, so no fixed value
// exists to copy; clients look citext up by name. This one sits below
// 2^31 (some clients read oids as signed) and far above any oid bytdb
// derives from a table ID.
const CITextOID = 2_100_000_000

// Interval is the runtime value of a TInterval column (see package
// interval). Insert accepts it, a time.Duration (truncated to whole
// microseconds, all in the clock field) and interval text ('1 day
// 02:00', 'P1DT2H', '3 hours ago').
type Interval = interval.Interval

// ParseInterval reads Postgres interval text into an Interval.
func ParseInterval(s string) (Interval, error) { return interval.Parse(s) }

// IntervalInfinity and IntervalNegInfinity are Postgres 17's 'infinity'
// and '-infinity' intervals (N-069), the interval counterparts of
// TimestampInfinity and TimestampNegInfinity. They are ordinary
// Interval values with every field at its extreme (see package
// interval), so they store, index and travel over the wire like any
// other interval; Interval.IsFinite tells them apart.
var (
	IntervalInfinity    = interval.Infinity
	IntervalNegInfinity = interval.NegInfinity
)

// keyLossy reports whether a type's key encoding drops part of the
// value — numeric's display scale, interval's split into fields,
// citext's case, jsonb's number spellings — so a
// primary-key column of the type is also written into the row value,
// where decodeRow reads the value as written.
func keyLossy(t ColType) bool {
	return t == TNumeric || t == TInterval || t == TCIText || t == TJSONB
}

// Decimal is the runtime value of a TNumeric column: an exact decimal
// with a display scale (see package decimal). Insert accepts it, any Go
// integer, a float64 (its shortest round-trip text, so 0.1 stays 0.1)
// and numeric text ("19.99", "1e3").
type Decimal = decimal.Decimal

// ParseDecimal reads Postgres numeric text into a Decimal.
func ParseDecimal(s string) (Decimal, error) { return parseDecimalErr(s) }

// Column describes one table column. ID is assigned by the engine
// when the column is created and is never reused within its table —
// row values are stored as (column ID, value) pairs, which is what
// lets AddColumn and DropColumn skip rewriting rows. Leave ID zero
// when declaring columns; input values are ignored. A NotNull column
// rejects NULL on insert and update.
//
// An Identity column (int only) auto-fills: inserting NULL draws the
// next value from the column's own durable counter (starting at 1),
// and inserting an explicit value bumps the counter past it so later
// draws cannot collide. Identity implies NOT NULL.
type Column struct {
	Name     string  `json:"name"`
	Type     ColType `json:"type"`
	ID       uint32  `json:"id"`
	NotNull  bool    `json:"not_null,omitempty"`
	Identity bool    `json:"identity,omitempty"`
	// Default is the column's DEFAULT as SQL literal text ("" = none).
	// Like checks, it is stored and reported by the engine but applied
	// by the SQL layer, which owns the literal syntax — engine-API
	// inserts take explicit values for every column.
	Default string `json:"default,omitempty"`
	// MaxLen is a string column's VARCHAR(n) limit in characters
	// (0 = unbounded). Enforced on every insert and update with
	// Postgres semantics: overflow errors, except overflow that is all
	// spaces, which truncates silently (the SQL standard's one
	// concession). Valid on string columns, and as the n of bit(n) and
	// bit varying(n) (see TBit).
	MaxLen int `json:"max_len,omitempty"`
	// Precision and Scale are a numeric column's numeric(p, s) typmod.
	// Precision 0 means unconstrained (plain numeric: any value, scale
	// kept as written). Otherwise every write rounds half away from zero
	// to Scale places and refuses a value that then needs more than
	// Precision - Scale digits before the point ("numeric field
	// overflow"), as Postgres does. Scale may be negative or exceed
	// Precision (Postgres 15+): numeric(2,-3) rounds to thousands,
	// numeric(3,5) holds values below 0.01. Only valid on numeric
	// columns.
	Precision int32 `json:"precision,omitempty"`
	Scale     int32 `json:"scale,omitempty"`
	// IntervalTypmod is an interval column's type modifier, the
	// qualifier and precision of interval day to second(3), as the
	// atttypmod value Postgres reports for it (interval.Typmod builds
	// one); 0 is a plain interval, since no real modifier is 0. Every
	// write zeroes the fields right of the qualifier's last one and
	// rounds the clock to the precision, and interval text is read with
	// the qualifier in mind ('5' is five minutes in an interval minute
	// column). Only valid on interval columns.
	IntervalTypmod int32 `json:"interval_typmod,omitempty"`
	// IntBytes is an int column's declared width in bytes: 2 for
	// smallint (int2, smallserial), 4 for integer (int, int4, serial),
	// 0 for bigint. Every int column holds an int64 at run time and in
	// storage, whatever its width; the width only bounds what a write
	// may store (outside it is "integer out of range" or "smallint out
	// of range", 22003, as in Postgres) and is what the catalogs report
	// (integer vs bigint in information_schema, int4 vs int8 in
	// pg_attribute). 0 is the zero value so that descriptors written
	// before widths were recorded (N-072) read as bigint, which is how
	// they have always behaved; a build predating the field ignores it
	// and simply doesn't bound the column, so the addition doesn't bump
	// descFormatVersion. Only valid on int columns.
	IntBytes int `json:"int_bytes,omitempty"`
}

// CheckDesc is one CHECK constraint: a SQL boolean expression over the
// table's columns, stored as text. The engine stores and reports
// checks; enforcing them belongs to the SQL layer, which owns the
// expression language — writes through the engine API alone do not
// evaluate them.
type CheckDesc struct {
	Name string `json:"name"`
	Expr string `json:"expr"`
}

// FKDesc is one foreign-key constraint, stored on the referencing
// (child) table: the child columns, by ordinal, that must match a row
// of RefTable on RefCols. RefCols name the parent's primary key or the
// columns of one of its unique indexes — the uniqueness is what makes
// "the referenced row" well-defined. Like checks, the engine stores
// and reports FKs and guards the schema side (you cannot drop a
// referenced table or an involved column), while row-level enforcement
// belongs to the SQL layer — engine-API writes alone do not check
// references.
type FKDesc struct {
	Name     string   `json:"name"`
	Cols     []int    `json:"cols"`
	RefTable string   `json:"ref_table"`
	RefCols  []string `json:"ref_cols"`
	// OnDelete is the referential action when a referenced parent row
	// is deleted: "" (NO ACTION/RESTRICT — refuse the delete) or
	// FKCascade. The zero value carries the pre-action meaning, so
	// descriptors written before actions existed read unchanged, and a
	// build predating the field enforces the stricter refuse semantics
	// rather than cascading wrongly — which is why this addition does
	// not bump descFormatVersion. There is no ON UPDATE action: parent
	// key updates always refuse while referenced.
	OnDelete string `json:"on_delete,omitempty"`
}

// FKCascade is the FKDesc.OnDelete marker for ON DELETE CASCADE:
// deleting a parent row deletes, transitively, every row referencing
// it through this constraint.
const FKCascade = "cascade"

// descFormatVersion is the newest descriptor version this build reads.
// A descriptor is stamped with the oldest version that reads its table
// correctly (descVersionFor), so a layout change bumps only the tables
// it touches; Open refuses descriptors from the future with a clear
// error instead of misreading them. Descriptors written before
// versioning carry 0 and read as 1.
//
//	1  the original layout
//	2  jsonb in a key (N-099): a primary key or index over a jsonb
//	   column holds each document with its numbers in one spelling per
//	   value ({"a":1.0} and {"a":1} are one key). An older build would
//	   look such documents up by their text as written, miss, and admit
//	   a duplicate, so it must not open the table. Open upgrades a table
//	   stamped 0 or 1 that has jsonb in a key by rewriting the keys that
//	   changed (migrateJSONBKeys).
const descFormatVersion = 2

// descVersionBase is the version of every descriptor no later layout
// change touches (see descFormatVersion); sequence descriptors carry it
// too.
const descVersionBase = 1

// descVersionJSONBKeys is the version a table with jsonb in a key
// needs (see descFormatVersion).
const descVersionJSONBKeys = 2

// descVersionFor is the descriptor version desc is stamped with: the
// oldest layout that reads it correctly.
func descVersionFor(desc *TableDesc) uint32 {
	if desc.hasJSONBKey() {
		return descVersionJSONBKeys
	}
	return descVersionBase
}

// hasJSONBKey reports whether a jsonb column is part of the primary
// key or of any index.
func (d *TableDesc) hasJSONBKey() bool {
	isJ := func(ord int) bool { return ord >= 0 && ord < len(d.Columns) && d.Columns[ord].Type == TJSONB }
	if slices.ContainsFunc(d.PKCols, isJ) {
		return true
	}
	for i := range d.Indexes {
		if slices.ContainsFunc(d.Indexes[i].Cols, isJ) {
			return true
		}
	}
	return false
}

// TableDesc describes a table: its columns in declared order, which of
// them (by ordinal) form the primary key in key order, its secondary
// indexes, and its CHECK constraints. Descriptors are persisted as
// JSON rows of the system descriptors table.
type TableDesc struct {
	FormatVersion uint32      `json:"format_version,omitempty"`
	ID            uint64      `json:"id"`
	Name          string      `json:"name"`
	Columns       []Column    `json:"columns"`
	PKCols        []int       `json:"pk_cols"`
	Indexes       []IndexDesc `json:"indexes,omitempty"`
	Checks        []CheckDesc `json:"checks,omitempty"`
	ForeignKeys   []FKDesc    `json:"foreign_keys,omitempty"`
	NextColID     uint32      `json:"next_col_id"`

	// ordByID maps a column's stable ID to its ordinal (-1 = dropped),
	// indexed directly by ID. It exists because decodeRow resolves the
	// ordinal for every non-PK value of every row read — a linear scan
	// there makes row decoding O(columns²), which shows on wide tables.
	// Built by parseDesc, so every descriptor served from the parse
	// cache carries it; deliberately dropped by clone(), whose result
	// DDL mutates — a nil table falls back to the linear scan, and the
	// mutated descriptor is re-parsed (table rebuilt) the next time it
	// is resolved from storage.
	ordByID []int32
	// ordBySparseID is ordByID for a wide table whose IDs passed the
	// direct-index cap (N-122): a map, so a table that reached ID 4096
	// through thousands of ADD/DROP COLUMN cycles still resolves each
	// stored value in O(1) instead of scanning its columns. nil when
	// ordByID is set, and for a narrow table (nameIndexMin columns or
	// fewer), where the scan beats hashing the ID. Same lifecycle.
	ordBySparseID map[uint32]int32

	// ordByName maps column names to ordinals for wide descriptors
	// (more than nameIndexMin columns) whose names are unique; nil
	// otherwise, and ColIndex scans. The SQL layer resolves a column
	// reference by name for every row an expression reads, and the scan
	// cost 88 ns for the 40th column (deep-look D-44). Same lifecycle as
	// ordByID: built by parseDesc, dropped by clone().
	ordByName map[string]int32
}

// nameIndexMin is the column count above which a parsed descriptor
// carries a name index: below it a linear scan beats hashing the name.
const nameIndexMin = 8

// marshalDesc encodes a descriptor for the system descriptors table,
// stamping the current format version. Every descriptor write goes
// through here.
func marshalDesc(desc *TableDesc) ([]byte, error) {
	desc.FormatVersion = descVersionFor(desc)
	blob, err := json.Marshal(desc)
	if err != nil {
		return nil, serr.Wrap(err, "op", "encode table descriptor")
	}
	return blob, nil
}

// IndexDesc describes one secondary index: which columns (by ordinal)
// it orders, in key order. A unique index rejects two rows with equal
// indexed values, except that rows with NULL in any indexed column
// never conflict (SQL semantics). Desc marks which key columns order
// descending (nil: all ascending); a descending column's NULLs sort
// after its values, mirroring ascending.
type IndexDesc struct {
	ID     uint64 `json:"id"`
	Name   string `json:"name"`
	Cols   []int  `json:"cols"`
	Unique bool   `json:"unique"`
	Desc   []bool `json:"desc,omitempty"`
	// IndexOnly marks a unique index made by CREATE UNIQUE INDEX, as
	// opposed to one that implements a UNIQUE constraint. Both enforce
	// uniqueness the same way. Only the catalog tells them apart:
	// Postgres lists constraints in pg_constraint, table_constraints,
	// key_column_usage and constraint_column_usage, and a bare unique
	// index in none of them. Clients act on the difference. GORM's
	// AutoMigrate reads a listed UNIQUE constraint on a `uniqueIndex`
	// field as an undeclared constraint and drops it. It is false on every
	// index written before the field existed, so those keep reading as
	// constraints, as they did when created.
	IndexOnly bool `json:"index_only,omitempty"`
}

// DescAt reports whether the i-th key column orders descending.
func (x *IndexDesc) DescAt(i int) bool {
	return i < len(x.Desc) && x.Desc[i]
}

// hasConstraint reports whether a CHECK or foreign key on the table
// already uses name; the two share one namespace per table. A legacy
// constraint name over 63 bytes counts as using its truncation
// (N-063): a new constraint under that name would leave the old one
// unreachable from SQL.
func (d *TableDesc) hasConstraint(name string) bool {
	return d.constraintName(name) != ""
}

// constraintName resolves name among the table's CHECK and foreign-key
// names, as resolveIdent describes, returning the stored name or "".
// The two kinds share one namespace, so they are searched as one list:
// a CHECK named exactly <63 bytes> wins over a legacy foreign key whose
// name begins with those 63 bytes, and a truncation two legacy
// constraints share (one of each kind) is ambiguous.
func (d *TableDesc) constraintName(name string) string {
	nc := len(d.Checks)
	at := func(i int) string {
		if i < nc {
			return d.Checks[i].Name
		}
		return d.ForeignKeys[i-nc].Name
	}
	if i := resolveIdent(name, nc+len(d.ForeignKeys), at); i >= 0 {
		return at(i)
	}
	return ""
}

// checkIndex returns the position in Checks of the CHECK constraint
// name resolves to (constraintName), or -1.
func (d *TableDesc) checkIndex(name string) int {
	n := d.constraintName(name)
	if n == "" {
		return -1
	}
	return slices.IndexFunc(d.Checks, func(c CheckDesc) bool { return c.Name == n })
}

// foreignKeyIndex is checkIndex for ForeignKeys.
func (d *TableDesc) foreignKeyIndex(name string) int {
	n := d.constraintName(name)
	if n == "" {
		return -1
	}
	return slices.IndexFunc(d.ForeignKeys, func(f FKDesc) bool { return f.Name == n })
}

// Index returns the named index's descriptor, or nil. The name
// resolves as resolveIdent describes; the returned descriptor's Name is
// the stored spelling, which is what a caller must key on afterwards.
func (d *TableDesc) Index(name string) *IndexDesc {
	for i := range d.Indexes {
		if d.Indexes[i].Name == name {
			return &d.Indexes[i]
		}
	}
	if i := resolveTruncated(name, len(d.Indexes), func(i int) string { return d.Indexes[i].Name }); i >= 0 {
		return &d.Indexes[i]
	}
	return nil
}

// clone returns a deep copy: no slice, at any depth, is shared with d.
// Two kinds of caller rely on that. DDL clones the descriptor it is
// changing, and a nested slice shared with the original (an index's
// Cols, a foreign key's RefCols) would let an in-place edit reach the
// parse cache every transaction reads from. The exported accessors
// (Engine.Table, Txn.Table, ReferencingFKs) hand callers a copy for
// the same reason in the other direction: a caller "normalizing its
// copy" must not rewrite the schema (deep-look D-19).
func (d *TableDesc) clone() *TableDesc {
	c := *d
	c.Columns = slices.Clone(d.Columns)
	c.PKCols = slices.Clone(d.PKCols)
	c.Indexes = slices.Clone(d.Indexes)
	for i := range c.Indexes {
		c.Indexes[i].Cols = slices.Clone(c.Indexes[i].Cols)
		c.Indexes[i].Desc = slices.Clone(c.Indexes[i].Desc)
	}
	c.Checks = slices.Clone(d.Checks)
	c.ForeignKeys = slices.Clone(d.ForeignKeys)
	for i := range c.ForeignKeys {
		c.ForeignKeys[i].Cols = slices.Clone(c.ForeignKeys[i].Cols)
		c.ForeignKeys[i].RefCols = slices.Clone(c.ForeignKeys[i].RefCols)
	}
	// The clone exists to be mutated, which would desynchronize a
	// carried-over lookup table; drop it and let colOrdinalByID fall
	// back to the linear scan until the descriptor is re-parsed.
	c.ordByID = nil
	c.ordBySparseID = nil
	c.ordByName = nil
	return &c
}

// Clone returns a deep copy of the descriptor that the caller may
// modify freely. The descriptors the engine hands out are already
// copies (see clone), except Row.Desc, which is shared and read-only;
// Clone is how to get a private one from a row.
func (d *TableDesc) Clone() *TableDesc {
	if d == nil {
		return nil
	}
	return d.clone()
}

// ColIndex returns the ordinal of the named column, or -1. A column
// stored under a name longer than 63 bytes before N-063 answers to its
// truncation too (resolveIdent's rule), so a reference the lexer
// truncated still finds it, and so does a stored CHECK or DEFAULT
// expression that names it, which is re-lexed under the same rule.
// Callers that go on to compare the name with stored ones (a foreign
// key's columns, say) should use Columns[ord].Name, the stored
// spelling.
func (d *TableDesc) ColIndex(name string) int {
	if d.ordByName != nil {
		if i, ok := d.ordByName[name]; ok {
			return int(i)
		}
		return d.colTruncated(name)
	}
	for i, c := range d.Columns {
		if c.Name == name {
			return i
		}
	}
	return d.colTruncated(name)
}

// colTruncated is ColIndex's fallback after the exact name missed. It
// returns at once for a name too short to be a truncation, so the miss
// path of an everyday lookup costs a length check.
func (d *TableDesc) colTruncated(name string) int {
	if len(name) < minTruncatedLen {
		return -1
	}
	return resolveTruncated(name, len(d.Columns), func(i int) string { return d.Columns[i].Name })
}

// ColIndexUnique is ColIndex that also reports whether the name is
// unique among the descriptor's columns. A stored table's always are;
// a descriptor the SQL layer synthesizes for a derived table or CTE
// need not be (SELECT a.id, b.id ...), and a reference to a duplicated
// name is ambiguous. One pass answers both, where ColIndex followed by
// a scan for a second match cost two.
func (d *TableDesc) ColIndexUnique(name string) (ord int, unique bool) {
	if d.ordByName != nil { // built only when every name is unique
		if i, ok := d.ordByName[name]; ok {
			return int(i), true
		}
		return d.colTruncated(name), true
	}
	ord = -1
	for i := range d.Columns {
		if d.Columns[i].Name == name {
			if ord >= 0 {
				return ord, false
			}
			ord = i
		}
	}
	if ord < 0 {
		// No exact match: a legacy long name may answer to the
		// truncation (see ColIndex). resolveTruncated already refuses
		// two legacy candidates, so what it returns is unique.
		ord = d.colTruncated(name)
	}
	return ord, true
}

// colOrdinalByID returns the ordinal of the column with the given
// stable ID, or -1 — the not-found case is normal: it means a row
// value carries data for a since-dropped column.
func (d *TableDesc) colOrdinalByID(id uint32) int {
	if d.ordByID != nil {
		if int(id) < len(d.ordByID) {
			return int(d.ordByID[id])
		}
		return -1
	}
	if d.ordBySparseID != nil {
		if ord, ok := d.ordBySparseID[id]; ok {
			return int(ord)
		}
		return -1
	}
	for i := range d.Columns {
		if d.Columns[i].ID == id {
			return i
		}
	}
	return -1
}

// buildOrdByID populates the ID→ordinal lookup, and the name index
// (ordByName) for a wide table. Column IDs are dense — NextColID grows
// by one per column ever added — so direct indexing is compact; the cap
// guards a corrupt descriptor with an absurd ID, whose table would be
// huge. A table can pass the cap legitimately too, after thousands of
// ADD/DROP COLUMN cycles. The name index does not depend on IDs, so it
// is built either way (NP-41), and past the cap a wide table's IDs go in
// a map (ordBySparseID, N-122), sized by its column count whatever the
// IDs are. Only a narrow table keeps the scan, which is the fastest
// lookup at that size.
//
//	max ID <= 4096           -> ordByID       (direct index)
//	> 4096, > 8 columns      -> ordBySparseID (map)
//	> 4096, <= 8 columns     -> linear scan in colOrdinalByID
func (d *TableDesc) buildOrdByID() {
	var maxID uint32
	for i := range d.Columns {
		maxID = max(maxID, d.Columns[i].ID)
	}
	if maxID <= 4096 {
		t := make([]int32, maxID+1)
		for i := range t {
			t[i] = -1
		}
		for i := range d.Columns {
			t[d.Columns[i].ID] = int32(i)
		}
		d.ordByID = t
	} else if len(d.Columns) > nameIndexMin {
		m := make(map[uint32]int32, len(d.Columns))
		for i := range d.Columns {
			m[d.Columns[i].ID] = int32(i)
		}
		d.ordBySparseID = m
	}

	if len(d.Columns) > nameIndexMin {
		m := make(map[string]int32, len(d.Columns))
		for i := range d.Columns {
			if _, dup := m[d.Columns[i].Name]; dup {
				return // ColIndexUnique must keep reporting the duplicate
			}
			m[d.Columns[i].Name] = int32(i)
		}
		d.ordByName = m
	}
}

func (d *TableDesc) isPK(ordinal int) bool {
	return slices.Contains(d.PKCols, ordinal)
}

// Engine is a relational store in a single btypedb file. It is safe
// for concurrent use.
//
// The kv keyspace is the single source of truth for the catalog:
// every transaction — read or write — resolves table descriptors from
// its own kv snapshot, so the schema a transaction sees is exactly the
// schema of the data it sees, by construction. There is no separate
// in-memory catalog to keep coherent (an earlier design had one, plus
// a seqlock to patch the resulting torn-snapshot window); the only
// in-memory state is a parse cache keyed by descriptor bytes.
type Engine struct {
	kv *btypedb.DB[string, []byte]

	// occ mirrors the kv store's concurrent-writes mode. It never
	// changes after Open, so it is read without synchronization. When
	// set, sequence and identity allocation route through the in-memory
	// allocators below instead of the transactional counter keys — see
	// seqalloc.go for why OCC forces that split.
	occ bool

	// seqMu guards the allocator maps (not the allocators themselves —
	// each carries its own mutex, so a watermark extension on one
	// sequence never blocks allocation on another). Populated lazily,
	// only in occ mode.
	seqMu        sync.Mutex
	seqAllocs    map[string]*counterAlloc
	seqObjAllocs map[string]*seqObjAlloc

	// descCache avoids re-parsing descriptor JSON on every resolution.
	// One entry per table name, validated by blob identity: a hit
	// counts only when the snapshot's stored bytes equal the cached
	// ones, so a stale entry can never leak across a DDL — at worst a
	// reader over an old snapshot re-parses. Parsed descriptors are
	// immutable (DDL clones and rewrites), so sharing one *TableDesc
	// across transactions is safe.
	//
	// Reads take no lock (NP-40). Every table resolution reads this
	// cache: each one-shot Get, Insert and Delete, each transaction's
	// first use of a table, each statement whose TableShared memo
	// missed. Under the RWMutex it used to have, every RLock was an
	// atomic add on one shared word, a cache line that bounced between
	// all the cores reading in parallel. The cache now has two levels,
	// so a read is two atomic loads and one map lookup:
	//
	//	descCache ─atomic─▶ map[name]*descSlot   copy-on-write: replaced
	//	                         │                whole when a name is
	//	                         ▼                added or evicted
	//	                    descSlot{key, ent}
	//	                               │ atomic   swapped in place when a
	//	                               ▼          name's stored bytes change
	//	                    descCacheEntry{blob, desc}
	//
	// The common write swaps one slot's entry: a DDL changed a table,
	// and the next reader re-parses it. That costs O(1) and takes no
	// lock. Only a new name (its first resolution after CREATE TABLE or
	// RENAME) or an eviction (DROP, RENAME) copies the map, under
	// cacheMu, which serializes those writers so that none drops
	// another's name. The copy is O(tables), and it follows a DDL that
	// has just committed through the WAL anyway. Open fills the map in
	// one publish, not one copy per table (see loadCatalog).
	cacheMu   sync.Mutex
	descCache atomic.Pointer[map[string]*descSlot]

	// latest memoizes Engine.TableShared — the descriptor of the latest
	// committed catalog, absent tables included (nil) — for as long as
	// the catalog version stays latestVer (deep-look D-40). TableShared
	// used to open a KV snapshot per call, and the SQL layer resolves
	// every table a statement names that way before execution: ~9% of a
	// prepared point read. Every descriptor write commits through
	// updateDDL, which bumps catalogVer after the commit, so an entry
	// keyed by the version read BEFORE resolving is current until that
	// bump (see catalogVer for why the order makes this safe).
	latestMu  sync.RWMutex
	latestVer uint64
	latest    map[string]*TableDesc

	// writerGID is the ID of the goroutine holding the open writable
	// transaction (from WriteTxn or Begin(true)), or 0. The kv writer
	// lock is not reentrant, so a one-shot write or DDL issued from
	// that same goroutine would block behind its own transaction — a
	// permanent, server-wide deadlock. The guard turns that programming
	// error into an error return (see checkReentrantWrite).
	writerGID atomic.Uint64

	// ddlGoroutines holds the IDs of goroutines currently inside a DDL
	// transaction in concurrent-writes mode, and ddlActive counts them.
	// writerGID cannot serve there: it is one slot, and under OCC many
	// write transactions (and several optimistic DDL attempts) can be
	// open at once, each storing and clearing it. The set exists for
	// DDL callbacks (AddCheck's validate, AlterColumnType's Using,
	// AlterSequence's mutate) that issue an engine write: the nested
	// commit invalidates every optimistic attempt, forcing escalation to
	// UpdateExclusive, which then waits on its own nested commit forever
	// (deep-look D-12). ddlActive keeps the common path to one atomic
	// load: the goroutine-ID parse (curGID) runs only while some DDL is
	// in flight.
	ddlMu         sync.Mutex
	ddlGoroutines map[uint64]struct{}
	ddlActive     atomic.Int32

	// backfillLimit caps how many rows ALTER TABLE ADD COLUMN with a
	// DEFAULT will rewrite in one transaction; 0 or less disables the
	// guard. Atomic rather than a plain field because it is a knob a
	// caller may flip between DDL statements (raise it for one known
	// migration, drop it back) from a different goroutine than the one
	// running the ALTER. See SetBackfillLimit.
	backfillLimit atomic.Int64

	// maxResultRows caps the rows one SQL query may materialize; 0 or
	// less disables it. Atomic for the same reason as backfillLimit.
	// See SetMaxResultRows.
	maxResultRows atomic.Int64

	// maxTxnWrites caps the row inserts and updates one transaction may
	// stage before commit; 0 or less disables it. Atomic for the same
	// reason as backfillLimit. Counted per transaction in Txn.writes.
	// See SetMaxTxnWrites.
	maxTxnWrites atomic.Int64

	// mem is the memory-ceiling admission control; see memguard.go.
	mem memGuard

	// catalogVer counts committed DDL: every successful updateDDL bumps
	// it once, after its commit. It is the cheap "has the schema changed
	// since I looked?" test for anything that caches schema-derived
	// state (a wire-protocol prepared statement's result description
	// today; plans and typing later). The protocol for a cache is: read
	// the version BEFORE resolving the catalog, store the two together,
	// and treat a different version later as possibly stale. Bumping
	// after the commit is what makes that safe — a reader that sees
	// version v resolves a catalog at least as new as v's DDL; bumping
	// before would let a reader record the new version against the old
	// schema and never look again.
	catalogVer atomic.Uint64

	// ddlInFlight counts DDL calls between their start and their
	// version bump (updateDDL). While it is above zero, TableShared
	// skips its memo and reads a fresh snapshot (N-120). The bump comes
	// after the commit is visible, and the commit's WAL sync sits in
	// between: a DDL took ~2.7 ms on an M3, all of it a window in which
	// new snapshots already held the new descriptor while the memo, still
	// at the old version, served the old one. An extended-protocol
	// statement described from the memo and executed on a snapshot then
	// failed with 0A000 "cached plan must not change result type": 20% of
	// the reads in N-120's stress (4 readers, 4 DDLs a round), 0.1% with
	// the memo skipped while a DDL runs.
	ddlInFlight atomic.Int64

	// writeSlot is the engine's write admission in the default
	// single-writer mode: a one-slot semaphore every writer takes before
	// btypedb's writer lock and gives back after it (nil under
	// WithConcurrentWrites, whose writers hold no lock across a
	// transaction). btypedb's writer lock is a mutex, and a mutex wait
	// cannot be interrupted, so a write queued behind an open
	// transaction block waited out every context and statement_timeout
	// (up to the 5-minute idle-in-transaction limit) and then committed
	// for a client long gone (deep-look D-33). Waiting on a channel
	// instead, every writer can give up when its context ends; and since
	// all of this engine's writers pass through the slot first, the
	// mutex behind it is never contended. The plan proposed making
	// btypedb's own lock context-aware; doing it here needs no btypedb
	// release and changes nothing for other btypedb users.
	writeSlot chan struct{}

	// viewCount is how many views exist (see HasViews). Counted at Open
	// and kept by CreateView/DropView after their commits; it only
	// gates a lookup, so a moment's lag after a concurrent CREATE VIEW
	// costs nothing a statement racing that DDL could rely on anyway.
	viewCount atomic.Int64

	// testCommitErr, when non-nil, replaces a successful DDL commit's
	// result (see updateDDL). Only tests set it, to simulate a WAL
	// append or fsync failing after the transaction closure ran.
	testCommitErr error
}

// descSlot is one table name's place in the descriptor cache (see
// Engine.descCache). The slot outlives its entries: a DDL on the table
// swaps ent, and the map that holds the slot stays as it is.
type descSlot struct {
	// key is descKey(name), built once with the slot. A cache hit reads
	// it instead of encoding the key again, so resolving a cached table
	// allocates nothing.
	key string
	ent atomic.Pointer[descCacheEntry]
}

type descCacheEntry struct {
	// blob is the stored value the desc was parsed from: the slice
	// btypedb returned, not a copy. btypedb hands out the slice it
	// stored (Set keeps the caller's slice; Open's replay decodes each
	// value into a fresh clone), and no one ever writes into a
	// descriptor value after storing it: each DDL stores a new
	// json.Marshal result. So as long as the stored bytes have not
	// changed, every read returns this very slice. That lets the hit
	// test compare pointers first (sameBlob). The entry also keeps the
	// slice alive, so its address cannot be reused for other bytes.
	blob []byte
	desc *TableDesc
}

// sameBlob reports whether a and b hold the same bytes. Two reads of an
// unchanged descriptor return one slice (see descCacheEntry.blob), so the
// first test settles the common case without reading the bytes. Different
// slices can still hold equal bytes, for example after a DDL that
// rewrote the descriptor unchanged, so they fall through to the
// comparison.
func sameBlob(a, b []byte) bool {
	if len(a) != len(b) {
		return false
	}
	if len(a) == 0 || &a[0] == &b[0] {
		return true
	}
	return bytes.Equal(a, b)
}

// ddlOptimisticTries is how many times updateDDL attempts a DDL as an
// exclusive-but-optimistic transaction — no locks held while the
// closure runs, commit succeeds only if no other commit landed —
// before escalating to a run under the writer lock, which cannot lose.
// Two attempts cover the common case (a short closure slipping between
// commits); a long closure under sustained writes (an index backfill)
// loses every optimistic race, and re-running its full work more times
// would only burn CPU before the inevitable escalation.
const ddlOptimisticTries = 2

// updateDDL runs one DDL transaction. With the catalog in the kv
// keyspace, the descriptor write commits — or rolls back — atomically
// with the schema change's data (backfill, range deletes), so there is
// no publish/un-publish dance and no window where the engine
// advertises schema that missed the disk. DDL serializes on the kv
// writer lock; each DDL resolves the descriptor it mutates inside its
// own transaction, so it always builds on the committed state of the
// one before it.
//
// In concurrent-writes mode DDL stays FULLY serialized — against other
// DDL and against every write transaction — where ordinary writes only
// validate key overlap. Key overlap is not enough for schema changes
// in either direction: an index backfill misses rows committed after
// its snapshot without ever touching their keys, and an in-flight
// insert planned against the old schema writes row keys no descriptor
// write overlaps. So each DDL runs exclusive (btypedb.MarkExclusive):
// it commits only onto an unmoved head, and its commit invalidates
// every overlapping transaction via a wildcard validation entry. Any
// commit landing mid-DDL therefore aborts the attempt; the closures
// are pure functions of their snapshot, so the attempt is re-run here,
// and after ddlOptimisticTries losses it escalates to
// UpdateExclusive — the writer lock held across the closure — which
// freezes the head and cannot lose. DDL under sustained write load
// costs those writers one stall (plus a retry for the transactions the
// wildcard aborts), never the DDL its progress.
//
// The call counts as in flight (ddlInFlight) from before its commit
// until after its bump, in that order, so a lookup never finds the
// memo usable while the commit is visible and the version unbumped.
func (e *Engine) updateDDL(fn func(tx *btypedb.Tx[string, []byte]) error) error {
	e.ddlInFlight.Add(1)
	err := e.runDDL(fn)
	if err == nil {
		e.catalogVer.Add(1)
	}
	e.ddlInFlight.Add(-1) // after the bump: see ddlInFlight
	return err
}

// acquireWrite takes the write slot, waiting until it is free or ctx is
// done. A statement whose context ended while it waited does not run:
// ctx is checked again once the slot is held. A nil slot (concurrent
// writes) admits at once.
func (e *Engine) acquireWrite(ctx context.Context) error {
	if e.writeSlot == nil {
		return nil
	}
	select {
	case e.writeSlot <- struct{}{}: // free: the common, uncontended case
	default:
		select {
		case e.writeSlot <- struct{}{}:
		case <-ctx.Done():
			return serr.Wrap(ctx.Err(), "op", "wait for the writer lock")
		}
	}
	if err := ctx.Err(); err != nil {
		<-e.writeSlot
		return serr.Wrap(err, "op", "wait for the writer lock")
	}
	return nil
}

// releaseWrite gives the write slot back.
func (e *Engine) releaseWrite() {
	if e.writeSlot != nil {
		<-e.writeSlot
	}
}

// kvUpdate is btypedb's Update behind the write slot: the one-shot
// write and DDL paths all take the writer lock this way.
func (e *Engine) kvUpdate(ctx context.Context, fn func(tx *btypedb.Tx[string, []byte]) error) error {
	if err := e.acquireWrite(ctx); err != nil {
		return err
	}
	defer e.releaseWrite()
	return e.kv.Update(fn)
}

// CatalogVersion reports how many DDL transactions have committed since
// Open. It changes after every schema change (tables, indexes,
// constraints, views, sequences) and at no other time, so a caller
// holding schema-derived state can revalidate only when it moved: read
// it before resolving the catalog, and compare later. Equal versions
// mean no DDL committed in between.
func (e *Engine) CatalogVersion() uint64 { return e.catalogVer.Load() }

// runDDL is updateDDL's body; see updateDDL.
func (e *Engine) runDDL(fn func(tx *btypedb.Tx[string, []byte]) error) error {
	if err := e.checkReentrantWrite("ddl"); err != nil {
		return err
	}
	// Some DDL closures run caller-supplied callbacks inside the
	// transaction — AddCheck's per-row validate, AlterColumnType's
	// Using/Validate, AlterSequence's mutate — and a callback may issue
	// an engine write. The writer lock is not reentrant, so that write
	// would wait forever on the DDL that is waiting for it (deep-look
	// D-12). Mark the goroutine for the guard:
	//   - default mode: the closure holds the writer lock, so writerGID
	//     is exactly right — set it inside the closure, as writeTxn
	//     does, and checkReentrantWrite refuses the nested write;
	//   - concurrent writes: register in the DDL goroutine set for the
	//     whole call (optimistic attempts and the exclusive escalation
	//     alike), which checkReentrantWrite and seqPut consult.
	if e.occ {
		defer e.enterDDL()()
	} else {
		fn = markWriter(e, fn)
	}
	// The same callbacks mean a panic can originate outside this
	// package. btypedb's Update recovers, rolls back and re-panics
	// since v0.6.1, but this guard predates that and costs nothing; it
	// keeps the lock-release guarantee local rather than depending on
	// the dependency's version. Roll back to release, then re-panic
	// with the original value. guardPanic wraps markWriter, so on a
	// panic the marker is cleared before Rollback releases the lock.
	fn = guardPanic(fn)
	if e.testCommitErr != nil {
		// Simulate the failed commit: run the closure, then roll the
		// transaction back, leaving both disk and the catalog exactly
		// as a failed WAL append would — unchanged.
		if err := e.acquireWrite(context.Background()); err != nil {
			return err
		}
		defer e.releaseWrite()
		tx, err := e.kv.Begin(true)
		if err != nil {
			return err
		}
		defer tx.Rollback()
		if err := fn(tx); err != nil {
			return err
		}
		return e.testCommitErr
	}
	if !e.occ {
		return e.kvUpdate(context.Background(), fn)
	}
	var err error
	for range ddlOptimisticTries {
		err = e.kv.Update(func(tx *btypedb.Tx[string, []byte]) error {
			tx.MarkExclusive()
			return fn(tx)
		})
		if !errors.Is(err, btypedb.ErrTxConflict) {
			return err
		}
	}
	return e.kv.UpdateExclusive(fn)
}

// checkReentrantWrite refuses a one-shot write, DDL, or nested writable
// transaction issued from the goroutine that already holds the open
// writable transaction: the kv writer lock is not reentrant, so the
// call would deadlock the whole engine forever. Calls from other
// goroutines pass — blocking behind the open transaction is their
// normal, correct behavior.
func (e *Engine) checkReentrantWrite(op string) error {
	if e.occ {
		// The open-transaction hazard does not exist in concurrent-
		// writes mode: Begin holds no lock across the transaction, so a
		// same-goroutine one-shot write cannot block behind it — it just
		// commits as its own transaction (and conflicts like any other
		// writer). The writerGID marker is also meaningless here: it is
		// a single slot, and occ mode allows many open writable
		// transactions. DDL is the exception: it can escalate to holding
		// the writer lock across its closure, so a write from a DDL
		// callback is refused (see Engine.ddlGoroutines).
		if e.inOwnDDL() {
			return reentrantWriteErr(op)
		}
		return nil
	}
	// Cheap common case first: no writable transaction open at all.
	// The stack parse in curGID only runs while one is.
	if g := e.writerGID.Load(); g != 0 && g == curGID() {
		return reentrantWriteErr(op)
	}
	return nil
}

func reentrantWriteErr(op string) error {
	return serr.New("engine write inside the goroutine's own open write transaction would deadlock",
		"op", op, "hint", "use the Txn methods instead; DDL callbacks must not write")
}

// markWriter wraps a default-mode kv write closure so the goroutine
// running it is recorded as the writer-lock holder for the closure's
// duration — the same marker writeTxn sets, with the same ordering:
// cleared by a defer before the closure returns, so before the commit
// (or a panic's rollback) releases the lock to the next writer.
func markWriter(e *Engine, fn func(tx *btypedb.Tx[string, []byte]) error) func(tx *btypedb.Tx[string, []byte]) error {
	return func(tx *btypedb.Tx[string, []byte]) error {
		e.writerGID.Store(curGID())
		defer e.writerGID.Store(0)
		return fn(tx)
	}
}

// enterDDL registers the calling goroutine as running a DDL
// transaction (concurrent-writes mode) and returns the matching exit.
// A goroutine is in at most one DDL at a time — checkReentrantWrite
// refuses a nested one before it gets here — so a set suffices.
func (e *Engine) enterDDL() (exit func()) {
	gid := curGID()
	e.ddlMu.Lock()
	if e.ddlGoroutines == nil {
		e.ddlGoroutines = map[uint64]struct{}{}
	}
	e.ddlGoroutines[gid] = struct{}{}
	e.ddlMu.Unlock()
	e.ddlActive.Add(1)
	return func() {
		e.ddlActive.Add(-1)
		e.ddlMu.Lock()
		delete(e.ddlGoroutines, gid)
		e.ddlMu.Unlock()
	}
}

// inOwnDDL reports whether the calling goroutine is inside a DDL
// transaction (concurrent-writes mode). One atomic load when no DDL is
// in flight, which is nearly always.
func (e *Engine) inOwnDDL() bool {
	if e.ddlActive.Load() == 0 {
		return false
	}
	gid := curGID()
	e.ddlMu.Lock()
	_, ok := e.ddlGoroutines[gid]
	e.ddlMu.Unlock()
	return ok
}

// curGID returns the current goroutine's ID, parsed from the runtime
// stack header ("goroutine N [running]:"). The runtime exposes no
// direct accessor; this parse is the standard fallback and is only
// consulted while a writable transaction is open.
func curGID() uint64 {
	var buf [40]byte
	n := runtime.Stack(buf[:], false)
	var id uint64
	for _, c := range buf[len("goroutine "):n] {
		if c < '0' || c > '9' {
			break
		}
		id = id*10 + uint64(c-'0')
	}
	return id
}

// WithSyncNever opens the engine with WAL fsyncs left to the operating
// system: much faster writes, at the cost that a power loss (not a
// process crash) may lose recently acknowledged transactions. Exposed
// here so embedders and bytdbd can select the policy without importing
// btypedb.
func WithSyncNever() btypedb.Option {
	return btypedb.WithSyncPolicy(btypedb.SyncNever)
}

// WithEncryptionKey encrypts the write-ahead log at rest with AES-256-GCM,
// keyed by a 32-byte master the caller supplies (env var, mounted file, KMS
// — the engine neither sources nor persists it). Only each row's value bytes
// are sealed; the tuple-encoded key stays cleartext, so ordering and range
// scans are untouched and rows remain plaintext in memory — queries pay no
// crypto cost. Because replication and backup ship raw log bytes, the
// object-store replica and backup files become ciphertext too, and a follower
// or restore needs this same key to Open.
//
// Value-only scope means primary-key column values are NOT protected on disk;
// it is aimed at databases whose PKs are surrogate IDs/UUIDs. Opening with a
// wrong or missing key fails with btypedb.ErrWrongKey / ErrKeyRequired;
// passing a key to a plaintext database fails with btypedb.ErrNotEncrypted.
// There is no in-place conversion — migrate by copying rows into a fresh
// database opened with (or without) this option. Re-exported here so
// embedders and bytdbd need not import btypedb.
func WithEncryptionKey(key []byte) btypedb.Option {
	return btypedb.WithEncryptionKey(key)
}

// DecodeEncryptionKey interprets raw key material for WithEncryptionKey:
// exactly 32 bytes is used verbatim (a raw binary key file); otherwise
// the trimmed text is decoded as hex (64 characters) or base64, and must
// yield 32 bytes. bytdbd's -encryption-key-file and the database/sql
// DSN's encryption_key_file accept the same forms.
func DecodeEncryptionKey(raw []byte) ([]byte, error) {
	if len(raw) == 32 {
		return raw, nil
	}
	s := strings.TrimSpace(string(raw))
	if len(s) == 64 {
		if k, err := hex.DecodeString(s); err == nil && len(k) == 32 {
			return k, nil
		}
	}
	if k, err := base64.StdEncoding.DecodeString(s); err == nil && len(k) == 32 {
		return k, nil
	}
	return nil, serr.New("encryption key must be 32 raw bytes, 64 hex characters, or base64 of 32 bytes")
}

// ReadEncryptionKeyFile reads and decodes a key file (DecodeEncryptionKey's
// forms). A key in a file stays out of DSNs, command lines and the logs
// that echo them.
func ReadEncryptionKeyFile(path string) ([]byte, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, serr.Wrap(err, "op", "read encryption key file", "path", path)
	}
	return DecodeEncryptionKey(b)
}

// WithConcurrentWrites lets write transactions run concurrently under
// optimistic concurrency control: they execute against private
// snapshots and validate at commit, where the first committer wins and
// the loser's commit fails with btypedb.ErrTxConflict — a retryable
// error (re-run the transaction from the top). Isolation is snapshot
// isolation, Postgres REPEATABLE READ in spirit.
//
// The mode also changes sequence and identity semantics to Postgres':
// allocation becomes non-transactional and gap-tolerant. NextSeq,
// nextval, and identity draws are never rolled back — values drawn by
// an aborted transaction are burned — and SetSeq/setval take effect
// immediately rather than at commit. Without this trade concurrent
// inserts into the same table would all conflict on its counter key,
// and OCC would buy nothing. See seqalloc.go.
//
// Off by default: transactions serialize on the writer lock exactly as
// before, allocation stays transactional and gapless-on-rollback, and
// ErrTxConflict is never returned.
func WithConcurrentWrites() btypedb.Option {
	return btypedb.WithConcurrentWrites()
}

// Open opens (creating if necessary) the database at path and
// validates the catalog.
//
// Open fails with ErrLocked if another engine (or any btypedb.DB)
// holds the database. btypedb.Open takes an exclusive lock on a
// "<path>.lock" sidecar before it touches the file and holds it until
// Close, so the engine needs no lock of its own — and must not take
// one: the lock is not reentrant, so a second acquisition from this
// engine would refuse its own open.
//
// Open fails with ErrOutOfMemory, leaving the file unchanged, if loading
// the database takes the process past GOMEMLIMIT. With no GOMEMLIMIT set
// it loads whatever it is given. See openguard.go.
func Open(path string, opts ...btypedb.Option) (*Engine, error) {
	return open(path, newOpenGuard(), opts...)
}

// open is Open under a given guard, which tests supply with a fake heap.
func open(path string, guard *openGuard, opts ...btypedb.Option) (*Engine, error) {
	kv, err := btypedb.Open(path, guard.keyCodec(), guard.valueCodec(), opts...)
	if err != nil {
		if guard.limit != 0 {
			return nil, guard.refusal(path)
		}
		return nil, serr.Wrap(err, "op", "open kv store")
	}
	e := &Engine{
		kv:           kv,
		occ:          kv.ConcurrentWrites(),
		seqAllocs:    map[string]*counterAlloc{},
		seqObjAllocs: map[string]*seqObjAlloc{},
	}
	// The cache map must exist before the first read: a read loads the
	// pointer and dereferences it without a nil check (see descSlots).
	// loadCatalog replaces this empty map with the full one.
	e.descCache.Store(&map[string]*descSlot{})
	if !e.occ {
		e.writeSlot = make(chan struct{}, 1)
	}
	e.backfillLimit.Store(DefaultBackfillLimit)
	e.maxResultRows.Store(DefaultMaxResultRows)
	e.maxTxnWrites.Store(DefaultMaxTxnWrites)
	// "No forced GC yet" must read as a full interval ago (NP-36). The
	// clock (monoNow) starts at process start, so a zero here meant a
	// collection had just been forced, and the guard could not force
	// one, its only way to see memory recover, during the process's
	// first second. That is exactly when a bulk load at startup trips
	// the ceiling.
	e.mem.lastForcedGC.Store(-int64(memForceGCInterval))
	upgrade, err := e.loadCatalog()
	if err != nil {
		kv.Close() // also releases the file lock
		return nil, err
	}
	// Tables written before N-099 with jsonb in a key get their keys
	// rewritten once, before anything can read or write them (see
	// jsonb_migrate.go).
	if err := e.migrateJSONBKeys(upgrade); err != nil {
		kv.Close()
		return nil, err
	}
	return e, nil
}

// Close closes the underlying store, which does the final WAL fsync and
// only then releases the file lock (unlocking first would let a new
// engine replay a log that is still being written). Close is
// idempotent, as kv.Close is.
func (e *Engine) Close() error {
	return e.kv.Close()
}

// ConcurrentWrites reports whether the engine was opened with
// WithConcurrentWrites. Layers above use it to describe isolation
// honestly (SHOW transaction_isolation) and to skip serializable
// read tracking where the single-writer default already guarantees
// serializability for free.
func (e *Engine) ConcurrentWrites() bool { return e.occ }

// DefaultBackfillLimit is how many rows ALTER TABLE ADD COLUMN with a
// DEFAULT will rewrite in a single transaction before refusing.
//
// The guard exists because the one-shot form's cost is *live* memory,
// not time. The backfill is atomic, so every rewritten row is retained
// until the commit — measured at roughly +0.7-1 KB of heap per row for
// a ~60-byte row, which GOMEMLIMIT cannot cap because the memory is
// reachable. A 100M-row table therefore needs ~71 GB and dies by OOM
// kill part-way through a migration rather than returning an error.
// Refusing up front turns that into a message naming the batched
// alternative, which bounds memory by the chunk size.
//
// One million rows is ~0.7-1 GB by the same figures: high enough that
// no ordinary migration trips it, low enough to catch the shape the
// guard was written for.
const DefaultBackfillLimit = 1_000_000

// SetBackfillLimit changes the row cap enforced by ALTER TABLE ADD
// COLUMN with a DEFAULT (see DefaultBackfillLimit). A value of 0 or
// less disables the guard entirely — the same "negative means no
// limit" idiom the pgwire server uses for MaxConns.
//
// Safe to call at any time, including concurrently with DDL: the
// limit is read once at the start of each backfill.
func (e *Engine) SetBackfillLimit(n int64) { e.backfillLimit.Store(n) }

// BackfillLimit reports the current ADD COLUMN backfill row cap.
func (e *Engine) BackfillLimit() int64 { return e.backfillLimit.Load() }

// Backup writes a consistent point-in-time copy of the database to
// destPath without blocking readers or writers: every transaction
// committed before the call is in the copy, whole — catalog and rows
// alike, since both live in the one kv keyspace. The copy lands
// atomically (temp file + fsync + rename), and restoring is just Open
// on the backup file.
//
// Backup fails with ErrLocked when destPath is a live database — this
// engine's own path, or one another engine holds — rather than rename
// the copy over a file whose holder would keep appending to the
// unlinked original and lose every later write at its next open.
func (e *Engine) Backup(destPath string) error {
	if err := e.kv.Backup(destPath); err != nil {
		return serr.Wrap(err, "op", "engine backup")
	}
	return nil
}

// BackupTo streams a consistent point-in-time copy of the database to
// w with the same guarantees as Backup, but no local temp file — the
// natural fit for piping straight into an object-store upload. The
// caller owns atomicity at the destination (upload to a temp key, or
// rely on the store's atomic PUT).
func (e *Engine) BackupTo(w io.Writer) (int64, error) {
	n, err := e.kv.BackupTo(w)
	if err != nil {
		return n, serr.Wrap(err, "op", "engine backup stream")
	}
	return n, nil
}

// Compact rewrites the storage log on demand as a minimal snapshot of
// the live dataset, dropping overwritten and deleted records — the same
// pass btypedb runs in the background once the log outgrows its
// auto-compact threshold (see btypedb.WithAutoCompact). Calling it
// directly is for when the caller knows better than the growth
// heuristic: right after a bulk delete or a DROP TABLE of a large
// table, before a Backup to ship the smallest file, or when auto
// compaction was turned off with btypedb.WithAutoCompactDisabled.
//
// Readers and writers keep running; btypedb only pauses writers twice,
// briefly (snapshot, then splice-and-rename), and a crash at any point
// leaves either the old or the new complete log. Neither pause grows
// with the database: since btypedb v0.9.0 the snapshot, and the log
// tail that piled up while it streamed, are copied and fsynced before
// writers are paused, so the second pause covers only a residue of at
// most ~1 MB (unless writers outrun the disk). Before that, the whole
// snapshot was fsynced under the lock, and on darwin (F_FULLFSYNC) a
// ~900 MB database stalled writers for hundreds of milliseconds. Catalog
// and rows share the one kv keyspace, so no engine-level state needs
// coordinating.
//
// A successful compaction bumps the log epoch (Stats.LogEpoch,
// LogState), which is how the replicate package notices it and rolls
// to a new generation — so on a replicated database each call costs a
// full re-ship of the compacted file.
func (e *Engine) Compact() error {
	// Compaction takes the kv writer lock, like any write. Called from
	// the goroutine that holds an open writable transaction, it would
	// wait on that lock forever, and with it every writer of the engine
	// (NP-36). Every other write entry point already refuses that call.
	if err := e.checkReentrantWrite("compact"); err != nil {
		return err
	}
	if err := e.kv.Compact(); err != nil {
		return serr.Wrap(err, "op", "engine compact")
	}
	return nil
}

// LogState exposes the storage log's replication cursor: the current
// file epoch and byte size. Together with ReadLogRange it is the whole
// surface the replicate package needs to ship the database
// incrementally; see btypedb's replication docs for the epoch contract.
func (e *Engine) LogState() (epoch uint64, size int64, err error) {
	return e.kv.LogState()
}

// ReadLogRange copies up to max bytes of the storage log starting at
// offset from, for the given epoch, into w. It returns
// btypedb.ErrEpochChanged if a compaction replaced the file since epoch
// was captured — the signal to restart shipping from offset zero.
func (e *Engine) ReadLogRange(epoch uint64, from, max int64, w io.Writer) (int64, error) {
	return e.kv.ReadLogRange(epoch, from, max, w)
}

// loadCatalog validates every table descriptor at open, warming the
// parse cache. Unreadable or too-new descriptors fail the open —
// silently skipping one would hide the table's rows and let a
// re-CREATE reuse key space an existing table owns — but all offenders
// are collected first, so one error message names every broken
// descriptor instead of surfacing them one restart at a time.
//
// It returns the tables whose keys Open must upgrade (jsonbKeyMigrations).
func (e *Engine) loadCatalog() ([]string, error) {
	prefix := descTablePrefix()
	end := string(tuple.PrefixEnd([]byte(prefix)))
	var bad []string
	var descs []*TableDesc
	// The cache is built here and published once at the end. Storing
	// table by table would copy the copy-on-write map per table, O(N²)
	// for a catalog of N tables (see Engine.descCache). Nothing reads
	// the cache before Open returns.
	slots := map[string]*descSlot{}
	for k, v := range e.kv.Ascend(prefix) {
		if k >= end {
			break
		}
		desc, err := parseDesc(v)
		if err != nil {
			bad = append(bad, fmt.Sprintf("%s: %v", descKeyName(k), err))
			continue
		}
		// k is the stored key, equal to descKey(desc.Name), so the slot
		// keeps it rather than encoding it again.
		s := &descSlot{key: k}
		s.ent.Store(&descCacheEntry{blob: v, desc: desc})
		slots[desc.Name] = s
		descs = append(descs, desc)
	}
	e.descCache.Store(&slots)
	// Count views for HasViews.
	vprefix := string(tablePrefix(sysViewTableID))
	vend := string(tuple.PrefixEnd([]byte(vprefix)))
	for k := range e.kv.Ascend(vprefix) {
		if k >= vend {
			break
		}
		e.viewCount.Add(1)
	}
	if len(bad) > 0 {
		// The offenders go in the message itself, not structured
		// fields: this error's job is to tell an operator exactly what
		// to repair, wherever it gets logged.
		return nil, serr.New(fmt.Sprintf("unreadable table descriptors (%d): %s",
			len(bad), strings.Join(bad, "; ")))
	}
	return jsonbKeyMigrations(descs), nil
}

// parseDesc decodes one stored descriptor, refusing versions from the
// future (misreading a newer layout is worse than failing).
func parseDesc(blob []byte) (*TableDesc, error) {
	desc := &TableDesc{}
	if err := json.Unmarshal(blob, desc); err != nil {
		return nil, err
	}
	if desc.FormatVersion > descFormatVersion {
		return nil, fmt.Errorf(
			"descriptor format version %d is newer than this bytdb supports (%d); upgrade bytdb",
			desc.FormatVersion, descFormatVersion)
	}
	desc.buildOrdByID()
	return desc, nil
}

// descKeyName recovers the table name from a descriptor key for error
// reporting, falling back to the raw key when even that won't decode.
//
// The decode is descNameFromKey's, which returns the common name as a
// substring of k without decoding (NP-40).
func descKeyName(k string) string {
	if s, ok := descNameFromKey(k); ok {
		return s
	}
	return fmt.Sprintf("key %q", k)
}

// tableFromView resolves a table's descriptor from a kv view — the
// caller's transaction or snapshot, making the schema seen exactly the
// schema of the data seen. Absent tables return (nil, nil); a stored
// descriptor that will not parse is an error (possible only through
// external corruption: loadCatalog validated everything at open, and
// every writer since was this process).
func (e *Engine) tableFromView(v kvView, name string) (*TableDesc, error) {
	// A cached name carries its key (NP-40): building it cost about
	// four allocations per resolution (the variadic encoder's []any,
	// the boxed name, the grown buffer, the string), and on a one-shot
	// Get that was 40% of all allocations. Only a name the cache has
	// never seen builds its key.
	slot := e.descSlots()[name]
	var key string
	if slot != nil {
		key = slot.key
	} else {
		key = descKey(name)
	}
	blob, ok := v.Get(key)
	if !ok {
		// A miss may be a legacy table stored under a name longer than
		// 63 bytes, asked for by the truncated name the lexer now makes
		// of it (N-063). The fallback costs nothing for names under 60
		// bytes, which is every lookup in practice.
		if name, ok = resolveCatalogName(v, name, relKeys...); !ok {
			return nil, nil
		}
		if blob, ok = v.Get(descKey(name)); !ok {
			return nil, nil // the name belongs to a view or sequence
		}
	}
	return e.descFromBlob(name, blob)
}

// descSlots returns the descriptor cache's current map. The map is
// never written after it is published (writers copy it; see
// Engine.descCache), so the caller may read it without a lock for as
// long as it likes; it just won't see names added after the load.
func (e *Engine) descSlots() map[string]*descSlot {
	return *e.descCache.Load()
}

// descFromBlob turns a table's stored descriptor bytes into its parsed
// descriptor, through the cache: a hit when the cached entry was parsed
// from these same bytes, otherwise a parse whose result replaces the
// entry. tableFromView ends here after its Get. Catalog walks call it
// directly with the bytes their Ascend yielded (NP-40). They used to
// drop those bytes, decode the name out of the key, and look the same
// key up again through tableFromView.
func (e *Engine) descFromBlob(name string, blob []byte) (*TableDesc, error) {
	slot := e.descSlots()[name]
	if slot != nil {
		if ent := slot.ent.Load(); ent != nil && sameBlob(ent.blob, blob) {
			return ent.desc, nil
		}
	}
	desc, err := parseDesc(blob)
	if err != nil {
		return nil, serr.Wrap(err, "op", "decode table descriptor", "table", name)
	}
	e.cacheStore(slot, name, blob, desc)
	return desc, nil
}

// descForDDL resolves the descriptor a DDL transaction builds on by
// parsing the stored bytes afresh, bypassing the parse cache. The
// cache's descriptors are shared, and one reaches callers as Row.Desc;
// a caller that mutated it would otherwise have that mutation cloned
// into the next DDL's descriptor and persisted. Parsing from the
// bytes makes the stored schema the only input to a schema change.
// DDL is rare, so the parse costs nothing that matters.
func (e *Engine) descForDDL(v kvView, table string) (*TableDesc, error) {
	blob, ok := v.Get(descKey(table))
	if !ok {
		// As in tableFromView: a legacy long name answers to its
		// truncation (N-063). The caller persists under desc.Name, the
		// stored spelling, never under the name it asked with.
		stored, found := resolveCatalogName(v, table, relKeys...)
		if found {
			blob, ok = v.Get(descKey(stored))
		}
		if !ok {
			return nil, errNoSuchTable(table)
		}
	}
	desc, err := parseDesc(blob)
	if err != nil {
		return nil, serr.Wrap(err, "op", "decode table descriptor", "table", table)
	}
	return desc, nil
}

// descFromView is tableFromView with the absent case as an error, for
// callers that require the table to exist.
func (e *Engine) descFromView(v kvView, table string) (*TableDesc, error) {
	desc, err := e.tableFromView(v, table)
	if err != nil {
		return nil, err
	}
	if desc == nil {
		return nil, errNoSuchTable(table)
	}
	return desc, nil
}

// cacheStore records desc as parsed from blob under name. slot is the
// name's slot as the caller's lookup found it (nil if the name was
// absent then).
//
// A known name only swaps its slot's entry: lock-free, O(1). Two
// racing stores for one name, say a reader on an old snapshot and one
// on the new, simply leave whichever lands last. Either entry is valid
// for the bytes it holds, and the loser's next read re-parses, as it
// did under the lock.
//
// A new name copies the map under cacheMu. The lookup is repeated
// under the lock, because another writer may have added the name since
// the caller's load; making a second slot would orphan the first, and
// any entry stored into it.
func (e *Engine) cacheStore(slot *descSlot, name string, blob []byte, desc *TableDesc) {
	ent := &descCacheEntry{blob: blob, desc: desc}
	if slot != nil {
		slot.ent.Store(ent)
		return
	}
	e.cacheMu.Lock()
	defer e.cacheMu.Unlock()
	cur := e.descSlots()
	if s := cur[name]; s != nil {
		s.ent.Store(ent)
		return
	}
	s := &descSlot{key: descKey(name)}
	s.ent.Store(ent)
	next := make(map[string]*descSlot, len(cur)+1)
	maps.Copy(next, cur)
	next[name] = s
	e.descCache.Store(&next)
}

// cacheEvict drops a name's parse-cache entry after DROP or RENAME
// commits. Without it the entry lives forever — the blob-identity check
// keeps a dead entry from ever being USED wrongly, but nothing else
// removes it, so create/drop churn (per-tenant tables, test harnesses)
// would leak one parsed descriptor per name. Readers still on old
// snapshots simply re-parse — the cache is a pure performance layer.
//
// Evicting copies the map (see Engine.descCache). A reader that loaded
// the old map may still store into the evicted slot. That entry is
// unreachable and is collected with the slot. A reader on an old
// snapshot may also re-add the name after the eviction, and could
// before NP-40 too. The entry is valid for its bytes, and the next
// DROP or RENAME of the name evicts it again.
func (e *Engine) cacheEvict(name string) {
	e.cacheMu.Lock()
	defer e.cacheMu.Unlock()
	cur := e.descSlots()
	if _, ok := cur[name]; !ok {
		return
	}
	next := maps.Clone(cur)
	delete(next, name)
	e.descCache.Store(&next)
}

// kvView is the read surface shared by the store and its transactions;
// write paths always use a concrete transaction.
type kvView interface {
	Get(key string) ([]byte, bool)
	Contains(key string) bool
	Ascend(from string) iter.Seq2[string, []byte]
	Descend(from string) iter.Seq2[string, []byte]
}

// readMarker is the slice of btypedb.Tx that records a transaction's
// semantic reads for serializable validation (see WriteTxnSerializable).
// The shared read helpers receive a kvView, which may be a raw snapshot
// as well as a transaction, so marking goes through a type assertion:
// only a writable, read-tracking transaction records anything — every
// other view (read-only snapshot, snapshot-isolation transaction,
// default-mode transaction) makes the calls no-ops.
//
// The discipline for what to mark: every read whose RESULT the
// transaction acts on, except reads that are always paired with a
// write of the same key in the same code path — those are already
// covered by write-write validation, and skipping them keeps bulk
// writes from bloating the read set. Scans mark their semantic
// [start, end) bounds, not the keys they yielded: the interval claim
// is what catches phantoms (the keys a scan did NOT see).
type readMarker interface {
	MarkRead(key string)
	MarkReadRange(min, max string)
}

func markRead(v kvView, key string) {
	if m, ok := v.(readMarker); ok {
		m.MarkRead(key)
	}
}

// getMarked is markRead(v, key) then v.Get(key), for a key the caller
// holds in a byte buffer it reuses, such as one built on the stack.
//
// When v is a btypedb transaction that records no reads (every view but
// a SERIALIZABLE writer's), nothing keeps the key past the lookup, so
// btypedb.GetBytes reads with the buffer borrowed and no string is
// made. Otherwise the key becomes a string the read set can own:
// MarkRead keeps it until Commit, and a borrowed buffer would change
// under it. A read view of a SERIALIZABLE writer (Txn.ReadView) records
// its reads on that writer and reports TracksReads accordingly, so it
// takes the string path as well. Any view of another type takes it too,
// so a view that may record is never handed a borrowed key.
func getMarked(v kvView, key []byte) ([]byte, bool) {
	if tx, ok := v.(*btypedb.Tx[string, []byte]); ok && !tx.TracksReads() {
		return btypedb.GetBytes(tx, key)
	}
	k := string(key)
	markRead(v, k)
	return v.Get(k)
}

func markReadRange(v kvView, min, max string) {
	if m, ok := v.(readMarker); ok {
		m.MarkReadRange(min, max)
	}
}

// --- key helpers ---

func mustEncode(vals ...any) []byte {
	b, err := tuple.Encode(vals...)
	if err != nil {
		panic(err) // internal values only; never user input
	}
	return b
}

// tableSpace is the key prefix covering a table's entire key space:
// primary rows and every secondary index.
func tableSpace(tableID uint64) []byte {
	return mustEncode(int64(tableID))
}

// indexPrefix is the key prefix covering one index of one table.
//
// Built with appendIndexPrefix into a buffer of the exact size: one
// allocation, which the compiler can place on the stack when the caller
// only reads the prefix (it is small enough to inline). mustEncode went
// through the variadic encoder — an []any for the two IDs and a buffer
// grown from nil, about four allocations — on every scan's setup
// (NP-38).
func indexPrefix(tableID, indexID uint64) []byte {
	return appendIndexPrefix(make([]byte, 0, indexPrefixLen), tableID, indexID)
}

// tablePrefix is the key prefix covering every row of a table's
// primary index.
func tablePrefix(tableID uint64) []byte {
	return indexPrefix(tableID, primaryIndexID)
}

func descTablePrefix() string {
	return string(tablePrefix(sysDescTableID))
}

// descKey is a table descriptor's key: (sysDescTableID, primaryIndexID,
// name), tuple-encoded.
//
// The key is built in a stack buffer, so the result string is the only
// allocation (NP-40). It went through mustEncode, about four
// allocations (the variadic []any, the boxed name, a buffer grown from
// nil, then the string), and it ran on every table resolution: 28.6% of
// all allocations in BenchmarkDLEngineGetParallel. The descriptor cache
// now also keeps each cached name's key (descSlot.key), so a cached
// table never comes here.
func descKey(name string) string {
	var stack [descKeyBufCap]byte
	return string(appendDescKey(stack[:0], name))
}

// nameKey is a catalog key made of a two-ID prefix and a name, the
// bytes mustEncode(int64(tableID), int64(indexID), name) gives, built
// the way descKey is: in a stack buffer, with one allocation for the
// string (N-121). TestNameKeyMatchesEncode pins the equivalence.
func nameKey(tableID, indexID uint64, name string) string {
	var stack [descKeyBufCap]byte
	return string(tuple.AppendString(appendIndexPrefix(stack[:0], tableID, indexID), name))
}

// descKeyBufCap fits any name up to MaxIdentLen bytes with no 0x00 in
// it: the two-ID prefix, the string tag, the name, and the two-byte
// terminator. A longer name (a legacy one; see N-063) grows the buffer
// onto the heap, which costs an allocation, not correctness.
const descKeyBufCap = indexPrefixLen + 1 + MaxIdentLen + 2

// appendDescKey appends descKey(name)'s bytes to buf.
func appendDescKey(buf []byte, name string) []byte {
	return tuple.AppendString(appendIndexPrefix(buf, sysDescTableID, primaryIndexID), name)
}

// descKeyHead is the part of every descriptor key that comes before
// the name's bytes: the two-ID prefix and the string element's tag.
var descKeyHead = descKey("")[:indexPrefixLen+1]

// descKeyTail is the string element's terminator, which ends every
// descriptor key.
const descKeyTail = "\x00\x01"

// descNameFromKey extracts the table name from a descriptor key. For a
// name with no 0x00 byte, which is every name in practice, the
// encoding is the name's bytes between descKeyHead and descKeyTail.
// That case returns a substring of k: no decode, no allocation. Catalog
// walks call this once per table, and every SQL DELETE, and every
// UPDATE that changes a row, walks the catalog for the target's inbound
// foreign keys (NP-40). A name holding 0x00 goes
// through the decoder. ok is false for a key that is not a descriptor
// key: one outside descKeyHead, or one that does not decode to the
// three elements.
func descNameFromKey(k string) (name string, ok bool) {
	if !strings.HasPrefix(k, descKeyHead) {
		return "", false
	}
	// A 0x00 in the body is an escape (0x00 0xFF), which only the
	// decoder undoes. Without one, the body is the name verbatim: the
	// only escape in the string encoding is for 0x00.
	if body, cut := strings.CutSuffix(k[len(descKeyHead):], descKeyTail); cut && strings.IndexByte(body, 0) < 0 {
		return body, true
	}
	if vals, err := tuple.Decode([]byte(k)); err == nil && len(vals) == 3 {
		if s, ok := vals[2].(string); ok {
			return s, true
		}
	}
	return "", false
}

func seqKey() string {
	return string(mustEncode(int64(sysIDSeqTableID)))
}

// seqNameKey is a named sequence's key in the system sequences table.
func seqNameKey(name string) string {
	return string(mustEncode(int64(sysSeqTableID), int64(primaryIndexID), name))
}

// identitySeqKey is an identity column's counter key.
func identitySeqKey(tableID uint64, colID uint32) string {
	return string(mustEncode(int64(sysSeqTableID), int64(identitySeqIndexID), int64(tableID), int64(colID)))
}

// identitySeqTablePrefix covers every identity counter of one table,
// for DropTable's cleanup.
func identitySeqTablePrefix(tableID uint64) []byte {
	return mustEncode(int64(sysSeqTableID), int64(identitySeqIndexID), int64(tableID))
}

// rowKey builds a table's primary-index key from already-coerced PK
// values.
func rowKey(d *TableDesc, pkVals []any) (string, error) {
	buf := appendIndexPrefix(make([]byte, 0, keyBufCap), d.ID, primaryIndexID)
	buf, err := tuple.Append(buf, pkVals...)
	if err != nil {
		return "", serr.Wrap(err, "op", "encode primary key")
	}
	return string(buf), nil
}

// keyBufCap sizes the buffer a row or index key is built in: room for
// the prefix and a few columns, so the common key needs no regrowth.
// Keys were built by appending to the freshly encoded prefix, a slice
// with no spare capacity, which reallocated on the first column
// (deep-look D-45).
const keyBufCap = 64

// indexPrefixLen is the byte length of indexPrefix(tableID, indexID) for
// any IDs: two tuple int elements, each a tag byte and an 8-byte
// big-endian body. Every row key and index entry starts with it, so a
// reader that already knows which index a key belongs to (it found the
// key inside that index's prefix range) can step past the header by
// slicing instead of decoding two elements. The int encoding is
// persistent (tuple's tags are never renumbered), so the length is too;
// TestIndexPrefixLen pins it.
const indexPrefixLen = 2 * (1 + 8)

// appendIndexPrefix appends indexPrefix(tableID, indexID) to buf
// without the intermediate allocations of encoding it on its own.
func appendIndexPrefix(buf []byte, tableID, indexID uint64) []byte {
	return tuple.AppendInt(tuple.AppendInt(buf, int64(tableID)), int64(indexID))
}
