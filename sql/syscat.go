package sql

// syscat.go: the virtual system catalog — pg_catalog and
// information_schema tables synthesized from the engine catalog, so
// ORMs and tools can introspect over the wire with the queries they
// already know. Virtual tables enter a query as materialized rows in
// the FROM scope and flow through the ordinary join, filter, and
// aggregate machinery; they are read-only and their names are
// reserved.
//
// OIDs: a table's oid is its engine table ID; an index's oid is
// tableID*1000 + its index ID, with the primary key's synthetic
// "<table>_pkey" index at tableID*1000. Namespace oids are Postgres's
// well-known 11 (pg_catalog) and 2200 (public). The catalog lists
// user tables only — the system tables do not describe themselves.

import (
	"fmt"
	"strconv"
	"strings"
	"sync"

	"github.com/rohanthewiz/bytdb"
	"github.com/rohanthewiz/serr"
)

// tableLookup resolves a FROM name: a real table's descriptor, or a
// virtual table's descriptor plus its materialized rows (rows is
// non-nil exactly when the table is virtual).
type tableLookup func(name string) (desc *bytdb.TableDesc, rows [][]any)

// lookup layers the virtual system catalog under base (an Engine or
// Txn catalog): user tables win bare names; pg_catalog-qualified and
// information_schema-qualified names, and bare pg_catalog member
// names, resolve to synthesized tables.
func (d *DB) lookup(base func(string) *bytdb.TableDesc) tableLookup {
	return func(name string) (*bytdb.TableDesc, [][]any) {
		// The statement's materialized CTEs, derived tables, and views
		// come first: a WITH name shadows a real table, as in Postgres.
		if v, ok := d.vtabs[name]; ok {
			return v.desc, v.rows
		}
		if !strings.Contains(name, ".") {
			if desc := base(name); desc != nil {
				return desc, nil
			}
			// A sequence reads as a one-row virtual table, the way
			// Postgres exposes sequence state relations — drivers and
			// psql's \d issue SELECT last_value FROM seq.
			if sd := d.e.Sequence(name); sd != nil {
				return sysDesc(name,
						sysCol("last_value", bytdb.TInt),
						sysCol("log_cnt", bytdb.TInt),
						sysCol("is_called", bytdb.TBool)),
					[][]any{{sd.Last, int64(0), sd.Called}}
			}
		}
		if st := sysLookup(name); st != nil {
			var rows [][]any
			if st.rows != nil && !d.catalogShapes {
				rows = d.sysRows(st) // memoized per catalog version when st allows it
			}
			if rows == nil {
				rows = [][]any{} // non-nil marks the table virtual
			}
			return st.desc, rows
		}
		return nil, nil
	}
}

// shapeLookup is lookup for callers that need only the shape of what a
// name resolves to — typing, Describe, scope checks — never its rows:
// system tables resolve with their descriptors and no rows. A catalog
// table's rows are built from the whole catalog (pg_attribute over 200
// tables, 3 ms), and typing a statement used to build them once more
// before execution built them for real (deep-look D-47).
func (d *DB) shapeLookup(base func(string) *bytdb.TableDesc) tableLookup {
	sd := *d
	sd.catalogShapes = true
	return sd.lookup(base)
}

// sysLookup finds a system table by canonical name
// ("pg_catalog.pg_class", "information_schema.tables") or by bare
// name for pg_catalog members — pg_catalog is on the search path, as
// in Postgres; information_schema is not.
func sysLookup(name string) *sysTableDef {
	if st, ok := sysTables[name]; ok {
		return st
	}
	if !strings.Contains(name, ".") {
		if st, ok := sysTables["pg_catalog."+name]; ok {
			return st
		}
	}
	return nil
}

// sysWriteGuard rejects DML and DDL aimed at (or named like) a
// system table — including creating anything in a system schema (a
// dotted name can only be one; the parser folds public. away).
func sysWriteGuard(table string) error {
	if table == "" {
		return nil
	}
	if sysLookup(table) != nil || strings.Contains(table, ".") {
		return serr.New("system catalog is read-only", "table", table)
	}
	return nil
}

// writeTarget is the table a statement writes to or defines; "" for
// SELECT (and DROP INDEX without an ON clause).
func writeTarget(st Statement) string {
	switch s := st.(type) {
	case *AlterIfExists:
		return s.Table
	case *CreateTable:
		return s.Table
	case *DropTable:
		return s.Table
	case *AddColumn:
		return s.Table
	case *DropColumn:
		return s.Table
	case *AddConstraint:
		return s.Table
	case *AddFK:
		return s.Table
	case *AddUnique:
		return s.Table
	case *RenameTable:
		return s.Table
	case *RenameColumn:
		return s.Table
	case *AlterColumnDefault:
		return s.Table
	case *AlterColumnNotNull:
		return s.Table
	case *AlterColumnType:
		return s.Table
	case *ReplacePrimaryKey:
		return s.Table
	case *AlterColumnNoop:
		return s.Table
	case *AlterColumnRestart:
		return s.Table
	case *DropConstraint:
		return s.Table
	case *CreateIndex:
		return s.Table
	case *DropIndex:
		return s.Table
	case *RenameIndex:
		return s.Table
	case *CreateSequence:
		return s.Name
	case *DropSequence:
		return s.Name
	case *CreateView:
		return s.Name
	case *DropView:
		return s.Name
	case *AlterSequence:
		return s.Name
	case *Insert:
		return s.Table
	case *Update:
		return s.Table
	case *Delete:
		return s.Table
	}
	return ""
}

type sysTableDef struct {
	desc *bytdb.TableDesc
	rows func(d *DB) [][]any // nil: the table is always empty

	// byVersion marks rows that are a function of the committed catalog
	// alone (descriptors, views, sequence options), so lookup builds
	// them once per catalog version and shares them (catmemo.go). Leave
	// it unset for anything that reads live state: sessions, settings,
	// sequence positions.
	byVersion bool

	// static marks rows that never change while the process runs: the
	// built-in functions, operators, casts and their descriptions, the
	// types, and the fixed namespaces, roles, databases and
	// tablespaces. lookup builds them once, on first use, and every
	// statement of every DB shares the slice (NP-46). pg_proc alone is
	// 999 rows of 29 columns, about 5,000 allocations and 120 µs per
	// query that names it, and drivers look types up in pg_type on
	// every connection. The builder is called with a nil DB, so one
	// that starts reading the DB fails loudly instead of freezing one
	// DB's state into every other's catalog (TestNP46StaticCatalogs
	// builds each one that way).
	static bool
	once   sync.Once // builds built, for static tables
	built  [][]any
}

// staticRows returns a static table's rows, building them on first
// use. They are shared the way catmemo.go's are: the executor never
// writes through a virtual table's rows.
func (st *sysTableDef) staticRows() [][]any {
	st.once.Do(func() {
		rows := st.rows(nil)
		if rows == nil {
			rows = [][]any{} // as sysRows normalizes, so a hit and a miss agree
		}
		st.built = rows
	})
	return st.built
}

func sysDesc(name string, cols ...bytdb.Column) *bytdb.TableDesc {
	return &bytdb.TableDesc{Name: name, Columns: cols}
}

func sysCol(name string, t bytdb.ColType) bytdb.Column { return bytdb.Column{Name: name, Type: t} }

// Namespace oids (Postgres's well-known values).
const (
	oidPGCatalog  = int64(11)
	oidPublic     = int64(2200)
	oidInfoSchema = int64(13000)
)

// Tablespace oids (Postgres's well-known values): the database and
// everything in it report pg_default.
const (
	oidPGDefaultTablespace = int64(1663)
	oidPGGlobalTablespace  = int64(1664)
)

// Access-method oids (Postgres's well-known values): every table
// reads as heap, every index as btree.
const (
	amHeap  = int64(2)
	amBtree = int64(403)
)

// typeOID is the pg_type oid a column type presents as.
func typeOID(t bytdb.ColType) int64 {
	switch t {
	case bytdb.TBool:
		return 16
	case bytdb.TBytes:
		return 17
	case bytdb.TInt:
		return 20
	case bytdb.TFloat:
		return 701
	case bytdb.TTimestamp:
		return 1184 // timestamptz: stored instants are UTC
	case bytdb.TTimestampNTZ:
		return 1114 // timestamp without time zone (N-124)
	case bytdb.TDate:
		return 1082
	case bytdb.TUUID:
		return 2950
	case bytdb.TTextArray:
		return 1009 // _text
	case bytdb.TJSONB:
		return 3802
	case bytdb.TNumeric:
		return 1700
	case bytdb.TInterval:
		return pgInterval
	case bytdb.TMoney:
		return 790
	case bytdb.TCIText:
		return bytdb.CITextOID
	case bytdb.TBit:
		return 1560
	case bytdb.TVarBit:
		return 1562
	}
	return 25 // text
}

// pgInterval is interval's pg_type oid.
const pgInterval = 1186

// typeLen is pg_type.typlen / pg_attribute.attlen.
func typeLen(t bytdb.ColType) int64 {
	switch t {
	case bytdb.TBool:
		return 1
	case bytdb.TInt, bytdb.TFloat, bytdb.TTimestamp, bytdb.TTimestampNTZ, bytdb.TMoney:
		return 8
	case bytdb.TDate:
		return 4
	case bytdb.TUUID, bytdb.TInterval:
		return 16
	}
	return -1
}

// sqlTypeName is information_schema.columns.data_type.
func sqlTypeName(t bytdb.ColType) string {
	switch t {
	case bytdb.TBool:
		return "boolean"
	case bytdb.TBytes:
		return "bytea"
	case bytdb.TInt:
		return "bigint"
	case bytdb.TFloat:
		return "double precision"
	case bytdb.TTimestamp:
		return "timestamp with time zone"
	case bytdb.TTimestampNTZ:
		return "timestamp without time zone"
	case bytdb.TDate:
		return "date"
	case bytdb.TUUID:
		return "uuid"
	case bytdb.TTextArray:
		return "ARRAY" // information_schema spells every array type this way
	case bytdb.TJSONB:
		return "jsonb"
	case bytdb.TNumeric:
		return "numeric"
	case bytdb.TInterval:
		return "interval"
	case bytdb.TMoney:
		return "money"
	case bytdb.TCIText:
		return "USER-DEFINED" // an extension type, as information_schema reports it
	case bytdb.TBit:
		return "bit"
	case bytdb.TVarBit:
		return "bit varying"
	}
	return "text"
}

// udtName is the pg_type name behind a column type
// (information_schema.columns.udt_name).
func udtName(t bytdb.ColType) string {
	switch t {
	case bytdb.TBool:
		return "bool"
	case bytdb.TBytes:
		return "bytea"
	case bytdb.TInt:
		return "int8"
	case bytdb.TFloat:
		return "float8"
	case bytdb.TTimestamp:
		return "timestamptz"
	case bytdb.TTimestampNTZ:
		return "timestamp"
	case bytdb.TDate:
		return "date"
	case bytdb.TUUID:
		return "uuid"
	case bytdb.TTextArray:
		return "_text" // pg_type's array-of-text name
	case bytdb.TJSONB:
		return "jsonb"
	case bytdb.TNumeric:
		return "numeric"
	case bytdb.TInterval:
		return "interval"
	case bytdb.TMoney:
		return "money"
	case bytdb.TCIText:
		return "citext"
	case bytdb.TBit:
		return "bit"
	case bytdb.TVarBit:
		return "varbit"
	}
	return "text"
}

// userDescs is the catalog snapshot the virtual tables render, in
// stable (sorted-name) order.
func (d *DB) userDescs() []*bytdb.TableDesc {
	var descs []*bytdb.TableDesc
	for _, name := range d.e.Tables() {
		if desc := d.e.TableShared(name); desc != nil {
			descs = append(descs, desc)
		}
	}
	return descs
}

// viewShape is one view's name and its derived output columns.
type viewShape struct {
	name string
	cols []bytdb.Column
}

// viewColumns is each view's output columns, in Views() order so index
// i pairs with viewOID(i). Names come back with the columns so callers
// never read Views() a second time and risk a list that shifted in
// between. A view stores only its SELECT text,
// so the columns are derived from that text's static shape. This is
// the describe path (staticView) that EXPLAIN and wire Describe use:
// nothing executes, so listing a view's columns never scans the
// tables behind it.
//
// The shapes come from a private copy of the DB:
//   - vtabs cleared: the running statement's CTEs must not shadow the
//     names a view's body refers to. A view resolves against the
//     catalog, not against the query that happens to be reading it.
//   - catalogShapes set: system tables in a view body resolve with no
//     rows (see the field's comment for the recursion this prevents).
//
// staticView registers every view it describes, including the views a
// body references, and the copy is threaded through the loop. So a
// view that others depend on is described once, not once per
// dependent.
//
// A view whose body no longer describes (a referenced table was
// dropped; bytdb has no dependency tracking to refuse that) gets nil
// columns. It still lists in pg_class, as it did before, just with no
// attributes, and the rest of the catalog is unaffected.
func (d *DB) viewColumns() []viewShape {
	return viewColumnsFn(d)
}

// viewColumnsFn holds viewColumnsImpl. The indirection exists only for
// Go's initialization-order check: sysTables' row builders call
// viewColumns, which reaches lookup and then sysLookup, which reads
// sysTables. A direct reference makes the map literal depend on
// itself, which the compiler rejects. Binding the function in init
// breaks the static edge. At run time the cycle is harmless, because
// catalogShapes stops row builders from running inside it.
var viewColumnsFn func(*DB) []viewShape

func init() { viewColumnsFn = (*DB).viewColumnsImpl }

func (d *DB) viewColumnsImpl() []viewShape {
	views := d.e.Views()
	if len(views) == 0 {
		return nil
	}
	sd := *d
	sd.vtabs = nil
	sd.catalogShapes = true
	dw := &sd
	out := make([]viewShape, len(views))
	for i, vd := range views {
		out[i].name = vd.Name
		next, err := dw.staticView(vd.Name, 0)
		if err != nil {
			continue
		}
		dw = next
		out[i].cols = next.vtabs[vd.Name].desc.Columns
	}
	return out
}

// indexOID is a secondary index's oid; the primary key's synthetic
// index is id 0.
func indexOID(tableID uint64, indexID uint64) int64 { return int64(tableID*1000 + indexID) }

// fkTables names the tables on either end of a foreign key. Postgres
// enforces a foreign key with triggers on both of its tables, so they are
// the ones whose relhastriggers (pg_class) and hastriggers (pg_tables)
// are true. psql up to 17 reads that flag before it lists foreign keys in
// \d, and printed none while it was false for every table (N-180).
// pg_trigger stays empty: Postgres marks these triggers internal, and
// psql leaves them out.
func (d *DB) fkTables() map[string]bool {
	out := map[string]bool{}
	for _, desc := range d.userDescs() {
		for i := range desc.ForeignKeys {
			out[desc.Name], out[desc.ForeignKeys[i].RefTable] = true, true
		}
	}
	return out
}

// attnumArray renders 0-based column ordinals as the int2[] text
// literal pg_constraint.conkey carries ({1,2}). This is the array form,
// unlike pg_index.indkey, which is an int2vector and space-separated.
// Clients that unnest it or test attnum = ANY(conkey) get what they
// expect.
func attnumArray(ords []int) string {
	parts := make([]string, len(ords))
	for i, o := range ords {
		parts[i] = strconv.Itoa(o + 1)
	}
	return "{" + strings.Join(parts, ",") + "}"
}

// refAttnums maps an FK's referenced column names to the parent's
// attnums, in FK column order, for confkey. A name the parent no
// longer has yields NULL rather than a partial array. That can only
// happen if the parent changed underneath the FK.
func refAttnums(parent *bytdb.TableDesc, names []string) any {
	ords := make([]int, len(names))
	for i, n := range names {
		ords[i] = -1
		for j, c := range parent.Columns {
			if c.Name == n {
				ords[i] = j
				break
			}
		}
		if ords[i] < 0 {
			return nil
		}
	}
	return attnumArray(ords)
}

// checkOID is the oid of a table's i-th check constraint, placed high
// in the table's oid block, above any realistic index ID.
func checkOID(tableID uint64, i int) int64 { return int64(tableID*1000+900) + int64(i) }

// fkOID is the oid of a table's i-th foreign-key constraint — its own
// slice of the table's oid block, above the check-constraint slice.
func fkOID(tableID uint64, i int) int64 { return int64(tableID*1000+950) + int64(i) }

// viewOID is the i-th view's synthetic pg_class oid (views store no
// ID; Views() is name-sorted, so the numbering is stable between DDL).
func viewOID(i int) int64 { return int64(3_000_000_000) + int64(i) }

// attrdefOID is the oid of a column default's pg_attrdef row: its own
// slice of the table's oid block, below the check-constraint slice.
func attrdefOID(tableID uint64, attnum int) int64 { return int64(tableID*1000+800) + int64(attnum) }

// seqTypeOID maps a sequence's declared type to its pg_type oid.
func seqTypeOID(t string) int64 {
	switch t {
	case "smallint":
		return 21
	case "integer":
		return 23
	}
	return 20 // bigint
}

var sysTables = map[string]*sysTableDef{
	"pg_catalog.pg_namespace": {
		static: true, // NP-46: built once per process (sysTableDef.static)
		// nspacl is NULL (default privileges), text[] for the same
		// reason as pg_class.relacl; psql's \dn+ reads it.
		desc: sysDesc("pg_namespace", sysCol("oid", bytdb.TInt),
			sysCol("nspname", bytdb.TString), sysCol("nspowner", bytdb.TInt),
			sysCol("nspacl", bytdb.TTextArray)),
		rows: func(*DB) [][]any {
			return [][]any{
				{oidPGCatalog, "pg_catalog", int64(10), nil},
				{oidPublic, "public", int64(10), nil},
				{oidInfoSchema, "information_schema", int64(10), nil},
			}
		},
	},
	"pg_catalog.pg_class": {
		byVersion: true,
		desc: sysDesc("pg_class",
			sysCol("oid", bytdb.TInt), sysCol("relname", bytdb.TString),
			sysCol("relnamespace", bytdb.TInt), sysCol("relkind", bytdb.TString),
			sysCol("relowner", bytdb.TInt), sysCol("relpersistence", bytdb.TString),
			sysCol("relhasindex", bytdb.TBool), sysCol("reltuples", bytdb.TFloat),
			sysCol("relpages", bytdb.TInt),
			// The columns \d reads and bytdb has no story for; constants.
			sysCol("relam", bytdb.TInt), sysCol("relchecks", bytdb.TInt),
			sysCol("relhasrules", bytdb.TBool), sysCol("relhastriggers", bytdb.TBool),
			sysCol("relrowsecurity", bytdb.TBool), sysCol("relforcerowsecurity", bytdb.TBool),
			sysCol("relispartition", bytdb.TBool), sysCol("reloftype", bytdb.TInt),
			sysCol("reltablespace", bytdb.TInt), sysCol("relreplident", bytdb.TString),
			// reloptions is text[], as in Postgres (always NULL here). psql's
			// \d+ concatenates it with ARRAY(SELECT ... unnest(tc.reloptions)),
			// which as text only worked while || was NULL-strict; with ||
			// over arrays as array_cat (N-088) the subquery runs, and
			// unnest(text) does not exist.
			sysCol("reltoastrelid", bytdb.TInt), sysCol("reloptions", bytdb.TTextArray),
			sysCol("relnatts", bytdb.TInt),
			// relacl is aclitem[] in Postgres, NULL for a relation that
			// still has its default privileges. bytdb has no GRANT, so
			// every relation is in that state. psql's \dp reads it
			// through array_length and array_to_string, which need an
			// array, so it is text[] and always NULL (N-089).
			sysCol("relacl", bytdb.TTextArray),
			// tableoid is pg_class's own oid on every row; \det+ joins
			// pg_description on it (see syscat_psql.go on why it is a
			// visible column, N-091).
			sysCol("tableoid", bytdb.TInt)),
		rows: func(d *DB) [][]any {
			var rows [][]any
			hasFK := d.fkTables()
			rel := func(oid int64, name, kind string, hasIdx bool, nChecks, natts int) {
				am := int64(0) // sequences have no access method
				switch kind {
				case "i":
					am = amBtree
				case "r":
					am = amHeap
				}
				rows = append(rows, []any{
					oid, name, oidPublic, kind, int64(10), "p", hasIdx, -1.0, int64(0),
					am, int64(nChecks), false, kind == "r" && hasFK[name], false, false, false, int64(0),
					int64(0), "d", int64(0), nil, int64(natts),
					nil, // relacl: default privileges
					oidPgClassRel,
				})
			}
			// relhasindex is true for every table: each has its primary
			// key's index (psql's \d gates its Indexes: footer on it; it
			// read false for a table with only a primary key). relnatts
			// counts a relation's attributes: columns, key columns for an
			// index, Postgres's three for a sequence.
			for _, desc := range d.userDescs() {
				rel(int64(desc.ID), desc.Name, "r", true, len(desc.Checks), len(desc.Columns))
				rel(indexOID(desc.ID, 0), bytdb.PKConstraintName(desc.Name), "i", false, 0, len(desc.PKCols))
				for _, ix := range desc.Indexes {
					rel(indexOID(desc.ID, ix.ID), ix.Name, "i", false, 0, len(ix.Cols))
				}
			}
			for _, sd := range d.e.Sequences() {
				rel(int64(sd.ID), sd.Name, "S", false, 0, 3)
			}
			// Views get synthetic oids well above the table-ID range;
			// they have no stored ID of their own (see viewOID).
			// One snapshot (NP-36): the names come from viewColumns'
			// own read of Views(). A second read could see a list that
			// DDL had shifted in between, pairing a view's name with
			// another's column count and oid.
			for i, v := range d.viewColumns() {
				rel(viewOID(i), v.name, "v", false, 0, len(v.cols))
			}
			return rows
		},
	},
	"pg_catalog.pg_attribute": {
		byVersion: true,
		desc: sysDesc("pg_attribute",
			sysCol("attrelid", bytdb.TInt), sysCol("attname", bytdb.TString),
			sysCol("atttypid", bytdb.TInt), sysCol("attlen", bytdb.TInt),
			sysCol("attnum", bytdb.TInt), sysCol("attnotnull", bytdb.TBool),
			sysCol("atthasdef", bytdb.TBool), sysCol("attisdropped", bytdb.TBool),
			sysCol("atttypmod", bytdb.TInt), sysCol("attcollation", bytdb.TInt),
			sysCol("attidentity", bytdb.TString), sysCol("attgenerated", bytdb.TString),
			sysCol("attstorage", bytdb.TString), sysCol("attcompression", bytdb.TString),
			sysCol("attstattarget", bytdb.TInt),
			// Column privileges, NULL as for relacl. \dp lists the
			// columns WHERE attacl IS NOT NULL, so it finds none.
			sysCol("attacl", bytdb.TTextArray)),
		rows: func(d *DB) [][]any {
			var rows [][]any
			attr := func(relid int64, num int, c bytdb.Column, notNull bool) {
				// atthasdef gates psql's pg_attrdef subquery; identity
				// reports through attidentity ('d': BY DEFAULT), as in
				// Postgres — not as a default.
				identity := ""
				if c.Identity {
					identity = "d"
				}
				// VARCHAR(n) reports as varchar with typmod n+4, so
				// format_type renders "character varying(n)" (it read as
				// text, -1).
				rows = append(rows, []any{
					relid, c.Name, colTypeOID(c), colTypeLen(c),
					int64(num), notNull, c.Default != "", false,
					colTypmod(c), int64(0), identity, "",
					"p", "", int64(-1),
					nil, // attacl
				})
			}
			for _, desc := range d.userDescs() {
				pk := map[int]bool{}
				for _, o := range desc.PKCols {
					pk[o] = true
				}
				for i, c := range desc.Columns {
					attr(int64(desc.ID), i+1, c, pk[i] || c.NotNull)
				}
				// Index relations list their key columns too (\d idx).
				for i, o := range desc.PKCols {
					attr(indexOID(desc.ID, 0), i+1, desc.Columns[o], false)
				}
				for _, ix := range desc.Indexes {
					for i, o := range ix.Cols {
						attr(indexOID(desc.ID, ix.ID), i+1, desc.Columns[o], false)
					}
				}
			}
			// View columns join to the synthetic view oids pg_class
			// lists. attnotnull stays false, as in Postgres, which never
			// marks a view column NOT NULL whatever its source.
			for i, v := range d.viewColumns() {
				for j, c := range v.cols {
					attr(viewOID(i), j+1, c, false)
				}
			}
			return rows
		},
	},
	"pg_catalog.pg_type": {
		static: true, // NP-46: built once per process (sysTableDef.static)
		// The columns after typcollation are the ones psql's \dT and
		// \dD read (N-091). Every type is in pg_catalog, a base type or
		// (N-093) one of the pseudo-types built-in functions are declared
		// with, so \dT (which hides pg_catalog) lists nothing, as on a fresh
		// Postgres database, and \dTS / \dT <pattern> list these rows.
		// typelem/typarray link text[] to text both ways: \dT leaves out
		// a type that is its element's array type (Postgres's rule for
		// not listing _int4 beside int4), so text[] must point back at
		// text and text at text[]. The other types' array types are not
		// listed, so their typarray is 0. typrelid is 0 (no composite
		// types), and the domain columns (typbasetype, typtypmod,
		// typnotnull, typdefault) hold a base type's values. typacl is
		// NULL text[] like relacl (N-089).
		desc: sysDesc("pg_type",
			sysCol("oid", bytdb.TInt), sysCol("typname", bytdb.TString),
			sysCol("typnamespace", bytdb.TInt), sysCol("typlen", bytdb.TInt),
			sysCol("typtype", bytdb.TString), sysCol("typcategory", bytdb.TString),
			sysCol("typcollation", bytdb.TInt),
			sysCol("typowner", bytdb.TInt), sysCol("typrelid", bytdb.TInt),
			sysCol("typelem", bytdb.TInt), sysCol("typarray", bytdb.TInt),
			sysCol("typbasetype", bytdb.TInt), sysCol("typtypmod", bytdb.TInt),
			sysCol("typndims", bytdb.TInt), sysCol("typnotnull", bytdb.TBool),
			sysCol("typdefault", bytdb.TString), sysCol("typacl", bytdb.TTextArray),
			sysCol("tableoid", bytdb.TInt)),
		rows: func(*DB) [][]any {
			var rows [][]any
			// elemOf and arrayOf are the one array pairing listed.
			elemOf := map[int64]int64{1009: 25}
			arrayOf := map[int64]int64{25: 1009}
			for _, t := range []struct {
				oid  int64
				name string
				len  int64
				cat  string
				typ  string // typtype: "b" base, "p" pseudo
			}{
				{16, "bool", 1, "B", "b"}, {17, "bytea", -1, "U", "b"}, {19, "name", 64, "S", "b"},
				{20, "int8", 8, "N", "b"}, {21, "int2", 2, "N", "b"}, {23, "int4", 4, "N", "b"},
				{25, "text", -1, "S", "b"}, {26, "oid", 4, "N", "b"}, {700, "float4", 4, "N", "b"},
				{701, "float8", 8, "N", "b"}, {1043, "varchar", -1, "S", "b"},
				{1009, "_text", -1, "A", "b"},
				{1082, "date", 4, "D", "b"}, {1114, "timestamp", 8, "D", "b"},
				{1184, "timestamptz", 8, "D", "b"}, {2950, "uuid", 16, "U", "b"},
				{3802, "jsonb", -1, "U", "b"}, {1700, "numeric", -1, "N", "b"},
				{pgInterval, "interval", 16, "T", "b"}, {790, "money", 8, "N", "b"},
				{bytdb.CITextOID, "citext", -1, "S", "b"},
				{1560, "bit", -1, "V", "b"}, {1562, "varbit", -1, "V", "b"},
				// The object-identifier types (N-092 gave them text input
				// and output). Their values are oids, bigint underneath.
				{24, "regproc", 4, "N", "b"}, {2202, "regprocedure", 4, "N", "b"},
				{2203, "regoper", 4, "N", "b"}, {2204, "regoperator", 4, "N", "b"},
				{2205, "regclass", 4, "N", "b"}, {2206, "regtype", 4, "N", "b"},
				{4089, "regnamespace", 4, "N", "b"}, {4096, "regrole", 4, "N", "b"},
				// The pseudo-types the catalogued built-in functions are
				// declared with (N-093): polymorphic arguments and
				// results, "any", record and void. They name no value
				// type, so no column or cast can take one, but
				// 'anyarray'::regtype resolves and regprocedure output
				// can print array_length(anyarray,integer).
				{2276, "any", 4, "P", "p"}, {2283, "anyelement", 4, "P", "p"},
				{2277, "anyarray", -1, "P", "p"}, {2776, "anynonarray", 4, "P", "p"},
				{5077, "anycompatible", 4, "P", "p"}, {5078, "anycompatiblearray", -1, "P", "p"},
				{2249, "record", -1, "P", "p"}, {2278, "void", 4, "P", "p"},
			} {
				rows = append(rows, []any{t.oid, t.name, oidPGCatalog, t.len, t.typ, t.cat, int64(0),
					int64(10), int64(0), elemOf[t.oid], arrayOf[t.oid],
					int64(0), int64(-1), int64(0), false, nil, nil,
					oidPgTypeRel})
			}
			return rows
		},
	},
	"pg_catalog.pg_index": {
		byVersion: true,
		desc: sysDesc("pg_index",
			sysCol("indexrelid", bytdb.TInt), sysCol("indrelid", bytdb.TInt),
			sysCol("indisunique", bytdb.TBool), sysCol("indisprimary", bytdb.TBool),
			sysCol("indnatts", bytdb.TInt), sysCol("indkey", bytdb.TString),
			sysCol("indisclustered", bytdb.TBool), sysCol("indisvalid", bytdb.TBool),
			sysCol("indisreplident", bytdb.TBool), sysCol("indnullsnotdistinct", bytdb.TBool),
			sysCol("indimmediate", bytdb.TBool), sysCol("indcheckxmin", bytdb.TBool),
			sysCol("indnkeyatts", bytdb.TInt), sysCol("indpred", bytdb.TString)),
		rows: func(d *DB) [][]any {
			var rows [][]any
			attnums := func(ords []int) string {
				parts := make([]string, len(ords))
				for i, o := range ords {
					parts[i] = fmt.Sprint(o + 1)
				}
				return strings.Join(parts, " ")
			}
			for _, desc := range d.userDescs() {
				rows = append(rows, []any{
					indexOID(desc.ID, 0), int64(desc.ID), true, true,
					int64(len(desc.PKCols)), attnums(desc.PKCols),
					false, true, false, false, true, false,
					int64(len(desc.PKCols)), nil,
				})
				for _, ix := range desc.Indexes {
					rows = append(rows, []any{
						indexOID(desc.ID, ix.ID), int64(desc.ID), ix.Unique, false,
						int64(len(ix.Cols)), attnums(ix.Cols),
						false, true, false, false, true, false,
						int64(len(ix.Cols)), nil,
					})
				}
			}
			return rows
		},
	},
	// Most tables below exist so psql's probes parse, bind, and return
	// zero rows (pg_constraint and pg_attrdef, among them, do carry
	// real rows): bytdb has no collations, inheritance, policies,
	// extended statistics, or publications.
	//
	// amhandler is regproc in Postgres, whose text form is the handler
	// function's name; psql's \dA+ prints it as the Handler column
	// (N-110). bytdb's other regproc columns hold oids (pg_proc's
	// prosupport), but the handlers (heap_tableam_handler, bthandler)
	// return pseudo-types, so pg_proc has no rows for them and an oid
	// could never print as a name: the column carries the name as text,
	// in Postgres's position, which is what a reader of it sees there.
	"pg_catalog.pg_am": {
		static: true, // NP-46: built once per process (sysTableDef.static)
		desc: sysDesc("pg_am",
			sysCol("oid", bytdb.TInt), sysCol("amname", bytdb.TString),
			sysCol("amhandler", bytdb.TString), sysCol("amtype", bytdb.TString)),
		rows: func(*DB) [][]any {
			return [][]any{{amHeap, "heap", "heap_tableam_handler", "t"}, {amBtree, "btree", "bthandler", "i"}}
		},
	},
	"pg_catalog.pg_attrdef": {
		byVersion: true,
		desc: sysDesc("pg_attrdef",
			sysCol("oid", bytdb.TInt), sysCol("adrelid", bytdb.TInt),
			sysCol("adnum", bytdb.TInt), sysCol("adbin", bytdb.TString)),
		rows: func(d *DB) [][]any {
			// One row per declared column default. adbin holds the
			// stored literal text rather than a Postgres expression
			// tree; pg_get_expr surfaces it as-is, which is exactly
			// what psql's \d Default column renders. Identity columns
			// are not defaults — they report via attidentity.
			var rows [][]any
			for _, desc := range d.userDescs() {
				for i, c := range desc.Columns {
					if c.Default != "" {
						rows = append(rows, []any{
							attrdefOID(desc.ID, i+1), int64(desc.ID),
							int64(i + 1), c.Default,
						})
					}
				}
			}
			return rows
		},
	},
	"pg_catalog.pg_sequence": {
		byVersion: true,
		desc: sysDesc("pg_sequence",
			sysCol("seqrelid", bytdb.TInt), sysCol("seqtypid", bytdb.TInt),
			sysCol("seqstart", bytdb.TInt), sysCol("seqincrement", bytdb.TInt),
			sysCol("seqmax", bytdb.TInt), sysCol("seqmin", bytdb.TInt),
			sysCol("seqcache", bytdb.TInt), sysCol("seqcycle", bytdb.TBool)),
		rows: func(d *DB) [][]any {
			var rows [][]any
			for _, sd := range d.e.Sequences() {
				rows = append(rows, []any{
					int64(sd.ID), seqTypeOID(sd.Type), sd.Start, sd.Increment,
					sd.Max, sd.Min, sd.Cache, sd.Cycle,
				})
			}
			return rows
		},
	},
	// pg_collation is empty: bytdb compares text bytewise (the C
	// collation) and has no CREATE COLLATION. Postgres's own
	// collations live in pg_catalog, which \dO hides, so \dO prints an
	// empty list there too. The columns after collnamespace are \dO's
	// (N-091), in Postgres 17's order.
	//
	// Locale column: 17 renamed colliculocale to colllocale, and psql
	// picks the name by server_version_num. bytdb advertises 17
	// (N-081), so psql 17 and later read colllocale; psql 15 and 16
	// (still the default client on common LTS distributions) read
	// colliculocale. Both are here, the 16 name trailing, so either
	// client's \dO runs. Real Postgres 17 has only the new name, so
	// `SELECT *` here shows one extra column; nothing compares it.
	"pg_catalog.pg_collation": {
		desc: sysDesc("pg_collation",
			sysCol("oid", bytdb.TInt), sysCol("collname", bytdb.TString),
			sysCol("collnamespace", bytdb.TInt), sysCol("collowner", bytdb.TInt),
			sysCol("collprovider", bytdb.TString), sysCol("collisdeterministic", bytdb.TBool),
			sysCol("collencoding", bytdb.TInt), sysCol("collcollate", bytdb.TString),
			sysCol("collctype", bytdb.TString), sysCol("colllocale", bytdb.TString),
			sysCol("collicurules", bytdb.TString), sysCol("collversion", bytdb.TString),
			// The Postgres 16 name of colllocale, for psql 15/16.
			sysCol("colliculocale", bytdb.TString)),
	},
	"pg_catalog.pg_constraint": {
		byVersion: true,
		desc: sysDesc("pg_constraint",
			sysCol("oid", bytdb.TInt), sysCol("conname", bytdb.TString),
			sysCol("connamespace", bytdb.TInt), sysCol("contype", bytdb.TString),
			sysCol("condeferrable", bytdb.TBool), sysCol("condeferred", bytdb.TBool),
			sysCol("convalidated", bytdb.TBool), sysCol("conrelid", bytdb.TInt),
			sysCol("contypid", bytdb.TInt), sysCol("conindid", bytdb.TInt),
			sysCol("conparentid", bytdb.TInt), sysCol("confrelid", bytdb.TInt),
			sysCol("confupdtype", bytdb.TString), sysCol("confdeltype", bytdb.TString),
			// The inheritance columns: \d+ in psql 18 reads them (N-180).
			// Every constraint is the table's own, and connoinherit is what
			// Postgres stores: false for a CHECK, which a child table would
			// inherit, and true for the rest.
			sysCol("conislocal", bytdb.TBool), sysCol("coninhcount", bytdb.TInt),
			sysCol("connoinherit", bytdb.TBool),
			sysCol("conkey", bytdb.TString), sysCol("confkey", bytdb.TString),
			// tableoid: \dd joins pg_description on it (N-091).
			sysCol("tableoid", bytdb.TInt)),
		rows: func(d *DB) [][]any {
			// All four kinds: PRIMARY KEY (p), UNIQUE (u), CHECK (c)
			// and FOREIGN KEY (f).
			//
			// Key rows reuse their backing index's oid as the
			// constraint oid, and point conindid at the same index.
			// Postgres gives the constraint its own oid, but a table's
			// oid block has no free slice (indexes, attrdefs, checks,
			// FKs fill it). The reuse is safe because an index oid
			// (tableID*1000 + index ID) never lands in the check or FK
			// slices, so oids stay unique within pg_constraint. The
			// join psql's \d uses (conindid = indexrelid) never
			// compares con.oid to a pg_class oid.
			//
			// Every unique index reports as a UNIQUE constraint, as in
			// table_constraints (see the note there): bytdb's UNIQUE
			// (cols) is sugar for a unique index, so the two cannot be
			// told apart.
			//
			// conkey holds the constrained columns' attnums as an int2[]
			// literal ({1,2}) for key and FK rows, and confkey the
			// referenced parent's attnums for FK rows. CHECK rows leave
			// conkey NULL. Postgres lists the columns the expression
			// mentions, which would mean parsing the stored text here.
			var rows [][]any
			for _, desc := range d.userDescs() {
				pkOID := indexOID(desc.ID, 0)
				rows = append(rows, []any{
					pkOID, bytdb.PKConstraintName(desc.Name), oidPublic, "p",
					false, false, true, int64(desc.ID),
					int64(0), pkOID, int64(0), int64(0),
					" ", " ",
					true, int64(0), true,
					attnumArray(desc.PKCols), nil, oidPgConstraintRel,
				})
				for _, ix := range desc.Indexes {
					// A bare CREATE UNIQUE INDEX is no constraint: Postgres
					// gives it no pg_constraint row, and clients key off
					// that (GORM's GetIndexes lists exactly the indexes with
					// no row here).
					if !ix.Unique || ix.IndexOnly {
						continue
					}
					ixOID := indexOID(desc.ID, ix.ID)
					rows = append(rows, []any{
						ixOID, ix.Name, oidPublic, "u",
						false, false, true, int64(desc.ID),
						int64(0), ixOID, int64(0), int64(0),
						" ", " ",
						true, int64(0), true,
						attnumArray(ix.Cols), nil, oidPgConstraintRel,
					})
				}
				for i, ck := range desc.Checks {
					rows = append(rows, []any{
						checkOID(desc.ID, i), ck.Name, oidPublic, "c",
						false, false, true, int64(desc.ID),
						int64(0), int64(0), int64(0), int64(0),
						" ", " ", // action chars are ' ' on non-FK rows, as in Postgres
						true, int64(0), false,
						nil, nil, oidPgConstraintRel,
					})
				}
				for i := range desc.ForeignKeys {
					fk := &desc.ForeignKeys[i]
					confrelid := int64(0)
					var confkey any
					if p := d.e.TableShared(fk.RefTable); p != nil {
						confrelid = int64(p.ID)
						confkey = refAttnums(p, fk.RefCols)
					}
					deltype := "a" // NO ACTION
					if fk.OnDelete == bytdb.FKCascade {
						deltype = "c"
					}
					rows = append(rows, []any{
						fkOID(desc.ID, i), fk.Name, oidPublic, "f",
						false, false, true, int64(desc.ID),
						int64(0), int64(0), int64(0), confrelid,
						"a", deltype,
						true, int64(0), true,
						attnumArray(fk.Cols), confkey, oidPgConstraintRel,
					})
				}
			}
			return rows
		},
	},
	"pg_catalog.pg_stat_activity": {
		desc: sysDesc("pg_stat_activity",
			sysCol("datname", bytdb.TString), sysCol("pid", bytdb.TInt),
			sysCol("usename", bytdb.TString), sysCol("application_name", bytdb.TString),
			sysCol("client_addr", bytdb.TString), sysCol("state", bytdb.TString),
			sysCol("query", bytdb.TString)),
		rows: func(d *DB) [][]any {
			// Fed by the serving layer's provider; an embedded DB with no
			// wire server has no backends to report.
			if d.activity == nil {
				return nil
			}
			var rows [][]any
			for _, a := range d.activity() {
				var addr any
				if a.ClientAddr != "" {
					addr = a.ClientAddr
				}
				rows = append(rows, []any{
					sysDatabase, int64(a.PID), a.User, a.AppName,
					addr, a.State, a.Query,
				})
			}
			return rows
		},
	},
	// pg_depend is empty. psql's \d <sequence> reads it for the
	// sequence's "Owned by" column, and bytdb refuses OWNED BY a
	// column, so there is no owner to report. The dependencies DROP
	// ... CASCADE follows (views over relations, foreign keys) are
	// worked out at drop time rather than stored (drop.go), and are
	// not listed here; nothing has asked for them.
	"pg_catalog.pg_depend": {
		desc: sysDesc("pg_depend",
			sysCol("classid", bytdb.TInt), sysCol("objid", bytdb.TInt),
			sysCol("objsubid", bytdb.TInt), sysCol("refclassid", bytdb.TInt),
			sysCol("refobjid", bytdb.TInt), sysCol("refobjsubid", bytdb.TInt),
			sysCol("deptype", bytdb.TString)),
	},
	"pg_catalog.pg_inherits": {
		desc: sysDesc("pg_inherits",
			sysCol("inhrelid", bytdb.TInt), sysCol("inhparent", bytdb.TInt),
			sysCol("inhseqno", bytdb.TInt), sysCol("inhdetachpending", bytdb.TBool)),
	},
	"pg_catalog.pg_policy": {
		desc: sysDesc("pg_policy",
			sysCol("oid", bytdb.TInt), sysCol("polname", bytdb.TString),
			sysCol("polrelid", bytdb.TInt), sysCol("polcmd", bytdb.TString),
			sysCol("polpermissive", bytdb.TBool), sysCol("polroles", bytdb.TString),
			sysCol("polqual", bytdb.TString), sysCol("polwithcheck", bytdb.TString)),
	},
	"pg_catalog.pg_statistic_ext": {
		desc: sysDesc("pg_statistic_ext",
			sysCol("oid", bytdb.TInt), sysCol("stxrelid", bytdb.TInt),
			sysCol("stxname", bytdb.TString), sysCol("stxnamespace", bytdb.TInt),
			sysCol("stxstattarget", bytdb.TInt), sysCol("stxkind", bytdb.TString)),
	},
	"pg_catalog.pg_publication": {
		desc: sysDesc("pg_publication",
			sysCol("oid", bytdb.TInt), sysCol("pubname", bytdb.TString),
			sysCol("puballtables", bytdb.TBool), sysCol("pubinsert", bytdb.TBool),
			sysCol("pubupdate", bytdb.TBool), sysCol("pubdelete", bytdb.TBool),
			sysCol("pubtruncate", bytdb.TBool), sysCol("pubviaroot", bytdb.TBool)),
	},
	"pg_catalog.pg_publication_rel": {
		desc: sysDesc("pg_publication_rel",
			sysCol("oid", bytdb.TInt), sysCol("prpubid", bytdb.TInt),
			sysCol("prrelid", bytdb.TInt), sysCol("prqual", bytdb.TString),
			sysCol("prattrs", bytdb.TString)),
	},
	// pg_database: the one database. Its locale column has both names,
	// as pg_collation's does: datlocale is Postgres 17's, which psql 17
	// and later read against the version bytdb advertises (N-081), and
	// daticulocale (trailing) is 16's, which psql 15 and 16 read for \l.
	"pg_catalog.pg_database": {
		static: true, // NP-46: built once per process (sysTableDef.static)
		desc: sysDesc("pg_database",
			sysCol("oid", bytdb.TInt), sysCol("datname", bytdb.TString),
			sysCol("datdba", bytdb.TInt), sysCol("encoding", bytdb.TInt),
			sysCol("datlocprovider", bytdb.TString), sysCol("datcollate", bytdb.TString),
			sysCol("datctype", bytdb.TString), sysCol("datlocale", bytdb.TString),
			// datacl is aclitem[] in Postgres; text[] here like relacl,
			// so \l's array_length/array_to_string see an array.
			sysCol("daticurules", bytdb.TString), sysCol("datacl", bytdb.TTextArray),
			sysCol("datistemplate", bytdb.TBool), sysCol("datallowconn", bytdb.TBool),
			// \l+ joins pg_tablespace on dattablespace for its
			// Tablespace column (N-089).
			sysCol("dattablespace", bytdb.TInt),
			// The Postgres 16 name of datlocale, for psql 15/16.
			sysCol("daticulocale", bytdb.TString)),
		rows: func(*DB) [][]any {
			// Both locale columns are NULL: a libc ("c") database has
			// no provider locale, in Postgres as here.
			return [][]any{{int64(1), sysDatabase, int64(10), int64(6), "c",
				"C", "C", nil, nil, nil, false, true, oidPGDefaultTablespace, nil}}
		},
	},
	// pg_tablespace lists the two tablespaces every Postgres cluster
	// has. bytdb stores everything in one file and has no CREATE
	// TABLESPACE, so the database sits in pg_default, and pg_global is
	// there because Postgres's shared catalogs live in it and listing
	// it costs nothing. pg_class.reltablespace stays 0, Postgres's
	// "the database's default" (N-089).
	"pg_catalog.pg_tablespace": {
		static: true, // NP-46: built once per process (sysTableDef.static)
		desc: sysDesc("pg_tablespace",
			sysCol("oid", bytdb.TInt), sysCol("spcname", bytdb.TString),
			sysCol("spcowner", bytdb.TInt), sysCol("spcacl", bytdb.TTextArray),
			sysCol("spcoptions", bytdb.TTextArray)),
		rows: func(*DB) [][]any {
			return [][]any{
				{oidPGDefaultTablespace, "pg_default", int64(10), nil, nil},
				{oidPGGlobalTablespace, "pg_global", int64(10), nil, nil},
			}
		},
	},
	"pg_catalog.pg_roles": {
		static: true, // NP-46: built once per process (sysTableDef.static)
		desc: sysDesc("pg_roles",
			sysCol("oid", bytdb.TInt), sysCol("rolname", bytdb.TString),
			sysCol("rolsuper", bytdb.TBool), sysCol("rolinherit", bytdb.TBool),
			sysCol("rolcreaterole", bytdb.TBool), sysCol("rolcreatedb", bytdb.TBool),
			sysCol("rolcanlogin", bytdb.TBool), sysCol("rolconnlimit", bytdb.TInt),
			sysCol("rolvaliduntil", bytdb.TString), sysCol("rolreplication", bytdb.TBool),
			sysCol("rolbypassrls", bytdb.TBool)),
		rows: func(*DB) [][]any {
			return [][]any{{int64(10), sysDatabase, true, true, true, true, true,
				int64(-1), nil, false, false}}
		},
	},
	"pg_catalog.pg_auth_members": {
		desc: sysDesc("pg_auth_members",
			sysCol("oid", bytdb.TInt), sysCol("roleid", bytdb.TInt),
			sysCol("member", bytdb.TInt), sysCol("grantor", bytdb.TInt),
			sysCol("admin_option", bytdb.TBool)),
	},
	"pg_catalog.pg_publication_namespace": {
		desc: sysDesc("pg_publication_namespace",
			sysCol("oid", bytdb.TInt), sysCol("pnpubid", bytdb.TInt),
			sysCol("pnnspid", bytdb.TInt)),
	},
	// pg_extension is always empty. CREATE EXTENSION is accepted and
	// ignored (what citext, pgcrypto and uuid-ossp provide is built
	// in), so there is never an extension object to list. Postgres
	// lists plpgsql in every database, but bytdb has no procedural
	// language, so leaving it out is the honest answer. A tool that
	// checks here before CREATE EXTENSION IF NOT EXISTS then runs the
	// no-op, which is what it would do on a fresh Postgres database
	// (N-089).
	"pg_catalog.pg_extension": {
		desc: sysDesc("pg_extension",
			sysCol("oid", bytdb.TInt), sysCol("extname", bytdb.TString),
			sysCol("extowner", bytdb.TInt), sysCol("extnamespace", bytdb.TInt),
			sysCol("extrelocatable", bytdb.TBool), sysCol("extversion", bytdb.TString),
			sysCol("extconfig", bytdb.TString), sysCol("extcondition", bytdb.TTextArray)),
	},
	"information_schema.tables": {
		byVersion: true,
		desc: sysDesc("tables",
			sysCol("table_catalog", bytdb.TString), sysCol("table_schema", bytdb.TString),
			sysCol("table_name", bytdb.TString), sysCol("table_type", bytdb.TString)),
		rows: func(d *DB) [][]any {
			var rows [][]any
			for _, desc := range d.userDescs() {
				rows = append(rows, []any{sysDatabase, "public", desc.Name, "BASE TABLE"})
			}
			// Views list as 'VIEW', as in Postgres, so a tool that
			// discovers relations here finds the same set that has rows
			// in information_schema.columns. Probes that filter on
			// table_type = 'BASE TABLE' (GORM's HasTable) still see only
			// tables.
			for _, vd := range d.e.Views() {
				rows = append(rows, []any{sysDatabase, "public", vd.Name, "VIEW"})
			}
			return rows
		},
	},
	"information_schema.sequences": {
		byVersion: true,
		desc: sysDesc("sequences",
			sysCol("sequence_catalog", bytdb.TString), sysCol("sequence_schema", bytdb.TString),
			sysCol("sequence_name", bytdb.TString), sysCol("data_type", bytdb.TString),
			sysCol("start_value", bytdb.TString), sysCol("minimum_value", bytdb.TString),
			sysCol("maximum_value", bytdb.TString), sysCol("increment", bytdb.TString),
			sysCol("cycle_option", bytdb.TString)),
		rows: func(d *DB) [][]any {
			// The numeric fields are character_data in the standard (and
			// in Postgres), so they render as text.
			var rows [][]any
			for _, sd := range d.e.Sequences() {
				cycle := "NO"
				if sd.Cycle {
					cycle = "YES"
				}
				rows = append(rows, []any{
					sysDatabase, "public", sd.Name, seqTypeName(sd.Type),
					fmtI(sd.Start), fmtI(sd.Min), fmtI(sd.Max), fmtI(sd.Increment),
					cycle,
				})
			}
			return rows
		},
	},
	// table_constraints and key_column_usage are the standard pair
	// ORMs join to introspect keys: the first names each constraint and
	// its kind, the second lists its columns in key order.
	//
	// Deliberate differences from Postgres:
	//   - Every unique index reports as a UNIQUE constraint. bytdb's
	//     UNIQUE (cols) is sugar for a unique index, so the two cannot be
	//     told apart; Postgres lists only constraint-backed ones.
	//   - NOT NULL columns do not appear as synthetic CHECK constraints
	//     (Postgres < 18 lists them as "<oid>_<oid>_<n>_not_null");
	//     nullability is already in information_schema.columns.
	"information_schema.table_constraints": {
		byVersion: true,
		desc: sysDesc("table_constraints",
			sysCol("constraint_catalog", bytdb.TString), sysCol("constraint_schema", bytdb.TString),
			sysCol("constraint_name", bytdb.TString), sysCol("table_catalog", bytdb.TString),
			sysCol("table_schema", bytdb.TString), sysCol("table_name", bytdb.TString),
			sysCol("constraint_type", bytdb.TString), sysCol("is_deferrable", bytdb.TString),
			sysCol("initially_deferred", bytdb.TString), sysCol("enforced", bytdb.TString),
			sysCol("nulls_distinct", bytdb.TString)),
		rows: func(d *DB) [][]any {
			var rows [][]any
			// nullsDistinct is only meaningful for UNIQUE; Postgres
			// reports NULL on the other kinds. bytdb unique indexes treat
			// NULLs as distinct (the Postgres default).
			add := func(desc *bytdb.TableDesc, name, kind string, nullsDistinct any) {
				rows = append(rows, []any{
					sysDatabase, "public", name, sysDatabase, "public", desc.Name,
					kind, "NO", "NO", "YES", nullsDistinct,
				})
			}
			// Kind order mirrors the key_column_usage rows below so a
			// join reads naturally without an ORDER BY.
			for _, desc := range d.userDescs() {
				add(desc, bytdb.PKConstraintName(desc.Name), "PRIMARY KEY", nil)
				for _, ix := range desc.Indexes {
					if ix.Unique && !ix.IndexOnly { // a bare unique index is not a constraint
						add(desc, ix.Name, "UNIQUE", "YES")
					}
				}
				for _, fk := range desc.ForeignKeys {
					add(desc, fk.Name, "FOREIGN KEY", nil)
				}
				for _, ck := range desc.Checks {
					add(desc, ck.Name, "CHECK", nil)
				}
			}
			return rows
		},
	},
	"information_schema.key_column_usage": {
		byVersion: true,
		desc: sysDesc("key_column_usage",
			sysCol("constraint_catalog", bytdb.TString), sysCol("constraint_schema", bytdb.TString),
			sysCol("constraint_name", bytdb.TString), sysCol("table_catalog", bytdb.TString),
			sysCol("table_schema", bytdb.TString), sysCol("table_name", bytdb.TString),
			sysCol("column_name", bytdb.TString), sysCol("ordinal_position", bytdb.TInt),
			sysCol("position_in_unique_constraint", bytdb.TInt)),
		rows: func(d *DB) [][]any {
			// Only key-shaped constraints (PRIMARY KEY, UNIQUE, FOREIGN
			// KEY) have rows; CHECK columns are not key columns.
			// position_in_unique_constraint is set on FK rows only: the
			// 1-based position of the referenced column in the parent's
			// key. RefCols are stored in the same order as the child
			// columns, so it equals ordinal_position.
			var rows [][]any
			add := func(desc *bytdb.TableDesc, name string, ords []int, isFK bool) {
				for i, o := range ords {
					var posInUnique any
					if isFK {
						posInUnique = int64(i + 1)
					}
					rows = append(rows, []any{
						sysDatabase, "public", name, sysDatabase, "public", desc.Name,
						desc.Columns[o].Name, int64(i + 1), posInUnique,
					})
				}
			}
			for _, desc := range d.userDescs() {
				add(desc, bytdb.PKConstraintName(desc.Name), desc.PKCols, false)
				for _, ix := range desc.Indexes {
					if ix.Unique && !ix.IndexOnly { // constraints only, as table_constraints
						add(desc, ix.Name, ix.Cols, false)
					}
				}
				for _, fk := range desc.ForeignKeys {
					add(desc, fk.Name, fk.Cols, true)
				}
			}
			return rows
		},
	},
	"information_schema.columns": {
		byVersion: true,
		desc: sysDesc("columns",
			sysCol("table_catalog", bytdb.TString), sysCol("table_schema", bytdb.TString),
			sysCol("table_name", bytdb.TString), sysCol("column_name", bytdb.TString),
			sysCol("ordinal_position", bytdb.TInt), sysCol("column_default", bytdb.TString),
			sysCol("is_nullable", bytdb.TString), sysCol("data_type", bytdb.TString),
			sysCol("udt_name", bytdb.TString),
			sysCol("character_maximum_length", bytdb.TInt),
			sysCol("numeric_precision", bytdb.TInt), sysCol("numeric_precision_radix", bytdb.TInt),
			sysCol("numeric_scale", bytdb.TInt), sysCol("datetime_precision", bytdb.TInt),
			sysCol("interval_type", bytdb.TString), sysCol("interval_precision", bytdb.TInt),
			sysCol("is_identity", bytdb.TString), sysCol("identity_generation", bytdb.TString),
			// The rest of Postgres's identity family, in its order. GORM's
			// Migrator.ColumnTypes (gorm.io/driver/postgres) selects
			// identity_increment by name on every AutoMigrate of an
			// existing table, and atlas reads identity_start and
			// generation_expression the same way, so a missing column
			// fails the whole statement (42703) rather than reading NULL.
			sysCol("identity_start", bytdb.TString), sysCol("identity_increment", bytdb.TString),
			sysCol("identity_maximum", bytdb.TString), sysCol("identity_minimum", bytdb.TString),
			sysCol("identity_cycle", bytdb.TString),
			sysCol("is_generated", bytdb.TString), sysCol("generation_expression", bytdb.TString),
			sysCol("is_updatable", bytdb.TString)),
		rows: func(d *DB) [][]any {
			// One row per column of every table: rows come from a slab
			// sized up front rather than one allocation each. A
			// table_name filter applies after the build, so the build
			// covers the whole catalog; byVersion makes that happen once
			// per schema change rather than once per query (catmemo.go).
			descs := d.userDescs()
			n := 0
			for _, desc := range descs {
				n += len(desc.Columns)
			}
			const width = 26
			slab := make([]any, 0, n*width)
			rows := make([][]any, 0, n)
			for _, desc := range descs {
				pk := map[int]bool{}
				for _, o := range desc.PKCols {
					pk[o] = true
				}
				for i, c := range desc.Columns {
					nullable := "YES"
					if pk[i] || c.NotNull || c.Identity {
						nullable = "NO"
					}
					// Identity columns report a serial-style default, which
					// is what introspecting clients key "omit on insert" off;
					// declared defaults report their stored literal text.
					var dflt any
					if c.Identity {
						dflt = serialDefault(desc.Name, c.Name)
					} else if c.Default != "" {
						dflt = c.Default
					}
					// A declared VARCHAR(n) limit reports as
					// character_maximum_length; unbounded types report NULL.
					var maxLen any
					if c.MaxLen > 0 {
						maxLen = int64(c.MaxLen)
					}
					// A serial-style column reports is_identity NO, as a
					// Postgres serial does: its default is the nextval above.
					// The identity_* sequence parameters are then NULL and
					// identity_cycle is NO, which is what Postgres's view
					// computes when no identity sequence is attached (its
					// CASE over a NULL seqcycle). GORM keys auto-increment
					// off either a nextval default or a non-empty
					// identity_increment, so the default alone suffices.
					// The numeric and datetime precisions describe the binary
					// types (int8: 64 bits, float8: 53; timestamps: 6).
					prec, radix, scale := colNumericPrecision(c)
					start := len(slab)
					slab = append(slab,
						sysDatabase, "public", desc.Name, c.Name,
						int64(i+1), dflt, nullable, colDataType(c), colUdtName(c),
						maxLen, prec, radix, scale, colDatetimePrecision(c), colIntervalType(c), nil,
						"NO", nil, nil, nil, nil, nil, "NO", "NEVER", nil, "YES",
					)
					rows = append(rows, slab[start:len(slab):len(slab)])
				}
			}
			// Views list their output columns too, as in Postgres. The
			// columns are always nullable with no default. There is no
			// length limit either, because a derived shape carries
			// only the type.
			for _, v := range d.viewColumns() {
				for j, c := range v.cols {
					prec, radix, scale := colNumericPrecision(c)
					rows = append(rows, []any{
						sysDatabase, "public", v.name, c.Name,
						int64(j + 1), nil, "YES", sqlTypeName(c.Type), udtName(c.Type),
						nil, prec, radix, scale, colDatetimePrecision(c), colIntervalType(c), nil,
						"NO", nil, nil, nil, nil, nil, "NO", "NEVER", nil, "NO",
					})
				}
			}
			return rows
		},
	},
}

// sysDatabase is the database name the catalog reports; the engine
// has no database concept, so it is a constant.
const sysDatabase = "bytdb"

// sysFuncs are the zero-argument functions clients probe; each folds
// to its constant at parse time (an optional pg_catalog. qualifier is
// accepted).
var sysFuncs = map[string]string{
	"version":          "PostgreSQL " + ServerVersion,
	"current_database": sysDatabase,
	"current_schema":   "public",
	"current_user":     sysDatabase,
	"session_user":     sysDatabase,
}

// bareSysWords are the functions SQL spells without parentheses, with
// their constants (sysFuncs' values where both exist).
var bareSysWords = map[string]string{
	"current_user":    sysDatabase,
	"session_user":    sysDatabase,
	"current_role":    sysDatabase,
	"user":            sysDatabase,
	"current_schema":  "public",
	"current_catalog": sysDatabase,
}
