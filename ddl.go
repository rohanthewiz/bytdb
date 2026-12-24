package bytdb

import (
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/rohanthewiz/btypedb"
	"github.com/rohanthewiz/bytdb/tuple"
	"github.com/rohanthewiz/serr"
)

var validTypes = map[ColType]bool{
	TBool: true, TInt: true, TFloat: true, TString: true, TBytes: true,
	TTimestamp: true, TTimestampNTZ: true, TDate: true, TUUID: true, TTextArray: true,
	TJSONB: true, TNumeric: true, TInterval: true, TMoney: true, TCIText: true,
	TBit: true, TVarBit: true,
}

// CreateTable registers a table. pk names the primary-key columns in
// key order; every name must be a declared column. The descriptor
// write and table-ID allocation commit atomically.
func (e *Engine) CreateTable(name string, cols []Column, pk ...string) (*TableDesc, error) {
	return e.CreateTableWithChecks(name, cols, nil, pk...)
}

// CreateTableWithChecks is CreateTable with CHECK constraints stored
// in the descriptor. The engine treats each check's expression as
// opaque text (see CheckDesc); names must be non-empty and distinct.
func (e *Engine) CreateTableWithChecks(name string, cols []Column, checks []CheckDesc, pk ...string) (*TableDesc, error) {
	if name == "" {
		return nil, serr.New("table name is required")
	}
	if len(cols) == 0 {
		return nil, serr.New("at least one column is required", "table", name)
	}
	if len(pk) == 0 {
		return nil, serr.New("a primary key is required", "table", name)
	}
	desc := &TableDesc{Name: name, Columns: slices.Clone(cols), Checks: slices.Clone(checks)}
	// Names are compared by their 63-byte truncation (N-063). SQL can
	// only ever name an object by that form, so two names over 63 bytes
	// that agree in it (possible only through this Go API, which keeps
	// names whole) would leave both columns, or both CHECKs, unreachable
	// from SQL. For names of 63 bytes or less this is plain equality.
	seenCheck := map[string]bool{}
	for _, ck := range checks {
		if ck.Name == "" {
			return nil, serr.New("check constraint name is required", "table", name)
		}
		if seenCheck[TruncateIdent(ck.Name)] {
			return nil, serr.New("duplicate check constraint name", "table", name, "constraint", ck.Name)
		}
		seenCheck[TruncateIdent(ck.Name)] = true
	}
	seen := map[string]bool{}
	for _, c := range cols {
		if c.Name == "" {
			return nil, serr.New("column name is required", "table", name)
		}
		if seen[TruncateIdent(c.Name)] {
			return nil, serr.New("duplicate column", "table", name, "column", c.Name)
		}
		seen[TruncateIdent(c.Name)] = true
		if !validTypes[c.Type] {
			return nil, serr.New("unknown column type", "table", name, "column", c.Name, "type", string(c.Type))
		}
		if c.Identity && c.Type != TInt {
			return nil, serr.New("identity column must be an int column",
				"table", name, "column", c.Name, "type", string(c.Type))
		}
		if err := validMaxLen(c); err != nil {
			return nil, serr.Wrap(err, "table", name)
		}
	}
	for i := range desc.Columns {
		desc.Columns[i].ID = uint32(i + 1)
	}
	desc.NextColID = uint32(len(desc.Columns) + 1)
	for _, p := range pk {
		ord := desc.ColIndex(p)
		if ord < 0 {
			return nil, serr.New("primary key column not declared", "table", name, "column", p)
		}
		if slices.Contains(desc.PKCols, ord) {
			return nil, serr.New("duplicate primary key column", "table", name, "column", p)
		}
		desc.PKCols = append(desc.PKCols, ord)
	}

	err := e.updateDDL(func(tx *btypedb.Tx[string, []byte]) error {
		// The existence check lives inside the transaction: the kv
		// writer lock serializes DDL, so racing CreateTables see each
		// other's committed descriptor, never a stale catalog.
		if tx.Contains(descKey(name)) {
			return errRelationExists(name)
		}
		// Sequences and views share the relation namespace, as in
		// Postgres.
		if tx.Contains(sqlSeqKey(name)) || tx.Contains(viewKey(name)) {
			return errRelationExists(name)
		}
		// A relation stored under a longer name before N-063 answers to
		// this one. A new table here would shadow it, and SQL could never
		// name the old one again.
		if _, ok := resolveCatalogName(tx, name, relKeys...); ok {
			return errRelationExists(name)
		}
		// Allocate the next table ID from the sequence key.
		next, err := nextFromCounter(tx, seqKey(), firstUserTableID, "table-id")
		if err != nil {
			return err
		}
		desc.ID = next
		return writeDescIn(tx, name, desc)
	})
	if err != nil {
		return nil, serr.Wrap(err, "op", "create table", "table", name)
	}
	return desc, nil
}

// validMaxLen checks a column's declared VARCHAR(n) limit: only string
// columns take one, and n must be positive (a zero-or-negative length
// admits no value at all — Postgres rejects it at parse too). It also
// checks a numeric(p, s) declaration (validTypmod), since every caller
// validating one declared limit must validate the other.
func validMaxLen(c Column) error {
	if err := validTypmod(c); err != nil {
		return err
	}
	if c.MaxLen == 0 {
		return nil
	}
	if c.Type != TString && c.Type != TBit && c.Type != TVarBit {
		return serr.New("length limit is only valid on string and bit columns",
			"column", c.Name, "type", string(c.Type))
	}
	if c.MaxLen < 0 {
		return serr.New("length limit must be positive", "column", c.Name)
	}
	if c.Type == TBit || c.Type == TVarBit {
		typ := "bit"
		if c.Type == TVarBit {
			typ = "bit varying"
		}
		if err := CheckBitLen(c.MaxLen, typ); err != nil {
			return serr.Wrap(err, "column", c.Name)
		}
	}
	return nil
}

// DropTable removes a table — descriptor, rows, and every index —
// atomically, as DROP TABLE without CASCADE does. A table referenced by
// another table's foreign key cannot be dropped (ErrDependentObjects);
// its own foreign keys go with it. Views are not consulted: the engine
// cannot read their SQL text. DropTables is the full form (several
// tables, CASCADE, view dependencies).
func (e *Engine) DropTable(name string) error {
	_, err := e.DropTables([]string{name}, DropOptions{})
	return err
}

// AddColumn appends a column to a table. Without a DEFAULT no rows
// are rewritten: existing rows read the new column as NULL.
// Subsequent inserts must supply the new arity.
//
// With a DEFAULT, existing rows are backfilled with its value in the
// same transaction that publishes the descriptor, so the column reads
// back the way Postgres would read it — the whole statement is atomic,
// and a failure part-way leaves neither the rows nor the descriptor
// changed. That makes NOT NULL DEFAULT x legal on a non-empty table
// too; NOT NULL without a (non-NULL) default still requires an empty
// table, since existing rows would read as NULL.
//
// The backfill costs one rewrite per row. It is skipped entirely when
// the default evaluates to NULL, which is what stored rows already
// read.
func (e *Engine) AddColumn(table string, col Column) error {
	if col.Name == "" {
		return serr.New("column name is required", "table", table)
	}
	if !validTypes[col.Type] {
		return serr.New("unknown column type", "table", table, "column", col.Name, "type", string(col.Type))
	}
	if col.Identity {
		// Same rules CreateTable applies: the counter is an int64
		// source, and it is the column's only value source.
		if col.Type != TInt {
			return serr.New("identity column must be an int column",
				"table", table, "column", col.Name, "type", string(col.Type))
		}
		if col.Default != "" {
			return serr.New("conflicting DEFAULT for identity column",
				"table", table, "column", col.Name)
		}
	}
	if err := validMaxLen(col); err != nil {
		return serr.Wrap(err, "table", table)
	}
	// Only the backfilling forms grow the heap (a DEFAULT rewrites every
	// row, an identity column draws a value for every row); a bare ADD
	// COLUMN is a descriptor change and stays allowed at any heap size.
	if col.Default != "" || col.Identity {
		if err := e.CheckMemory(); err != nil {
			return serr.Wrap(err, "op", "add column", "table", table, "column", col.Name)
		}
	}
	err := e.alterDesc(table, func(tx *btypedb.Tx[string, []byte], old *TableDesc) (*TableDesc, error) {
		if old.ColIndex(col.Name) >= 0 {
			// Postgres's wording, shared with RenameColumn: pgwire keys
			// SQLSTATE 42701 (duplicate_column) off this shape, which is
			// what a migration catching the duplicate checks for.
			return nil, serr.New(`column "`+col.Name+`" of relation "`+table+`" already exists`,
				"table", table, "column", col.Name)
		}
		desc := old.clone()
		col.ID = desc.NextColID
		desc.NextColID++
		desc.Columns = append(desc.Columns, col)
		if col.Identity {
			if err := e.backfillIdentity(tx, desc, &col); err != nil {
				return nil, err
			}
			return desc, nil
		}
		// The default's value is wanted twice over: to decide whether
		// existing rows can satisfy NOT NULL, and to write into them.
		// A default the engine cannot evaluate (see default.go) fails
		// the statement here rather than leaving rows reading NULL
		// while new inserts get the default.
		var fill any
		if col.Default != "" {
			var err error
			// One instant for the entire statement, so every backfilled
			// row shares a single now() — the same granularity a
			// multi-row INSERT gets.
			if fill, err = columnDefaultValue(&col, time.Now().UTC()); err != nil {
				return nil, err
			}
		}
		if fill == nil && col.NotNull && hasRows(tx, desc.ID) {
			return nil, notNullValueErr(table, col.Name)
		}
		if fill != nil {
			// Refuse before rewriting anything. The backfill's cost is
			// live memory held to the commit, so a table far over the
			// cap does not fail slowly — it OOM-kills the process
			// part-way through. Counting stops at limit+1, so the
			// guard costs a bounded scan even on a huge table, and the
			// "+1" is what distinguishes "exactly at the cap" (allowed)
			// from "over it".
			var rows int64 // the row count when the guard counted them
			if limit := e.backfillLimit.Load(); limit > 0 {
				if rows = countRowsUpTo(tx, desc.ID, limit+1); rows > limit {
					return nil, backfillTooLargeErr(table, col.Name, limit)
				}
			}
			var next func() (any, error) // nil: every row gets fill
			if strings.TrimSpace(col.Default) == defaultRandomUUIDText {
				// A volatile default: every existing row gets its own value,
				// as Postgres's ADD COLUMN ... DEFAULT gen_random_uuid() does.
				next = func() (any, error) { return columnDefaultValue(&col, time.Now().UTC()) }
			}
			if err := e.backfillColumn(tx, desc, col.ID, fill, next, rows); err != nil {
				return nil, err
			}
		}
		return desc, nil
	})
	if err != nil {
		return serr.Wrap(err, "op", "add column", "table", table, "column", col.Name)
	}
	return nil
}

// backfillColumn writes val into every existing row of the table as
// the new column's value. Rows are stored as a sparse sequence of
// (column ID, value) pairs (see encodeRowValue), and the column ID is
// freshly allocated, so no row can already carry a pair for it: the
// new pair is appended to the stored value as-is, with no decode and
// re-encode of the columns already there. Appending also keeps the
// pairs in column order, which is how encodeRowValue writes them,
// though decodeRow does not depend on that.
//
// No index maintenance is needed: the column is brand new, so no
// index can cover it, and no other column's value moves.
//
// Keys are collected before any write rather than written during the
// scan, so the iteration is never walking a tree it is mutating.
// fill is the value every row gets, unless next is non-nil: then next
// yields each row's own value, for a volatile default
// (gen_random_uuid()). rows, when positive, is the table's row count,
// which sizes the collection once.
//
// The appended (column ID, value) pair is the same bytes for every row
// of a constant fill, so it is encoded once, and each row's new value
// is one exact-size allocation: the old bytes, then the pair (NP-41).
// It used to copy the old bytes into a fresh slice and append the pair
// to it, which regrew the copy: two allocations per row, plus the
// pair's encoding through the boxing variadic encoder.
//
// The write loop polls the memory ceiling (see pollMemory): every new
// value stays live until the commit. The collection before it does not,
// as it holds a key and a slice header per row, both pointing at bytes
// the store already has, a small share of what the writes then cost.
func (e *Engine) backfillColumn(tx *btypedb.Tx[string, []byte], desc *TableDesc, colID uint32, fill any, next func() (any, error), rows int64) error {
	prefix := tablePrefix(desc.ID)
	end := string(tuple.PrefixEnd(prefix))
	// suffix is the pair every row gets: the column ID tag alone (tagLen
	// bytes) when next makes each row's value, the whole pair otherwise.
	suffix := tuple.AppendInt(nil, int64(colID))
	tagLen := len(suffix)
	if next == nil {
		var err error
		if suffix, err = tuple.AppendValue(suffix, fill); err != nil {
			return serr.Wrap(err, "op", "backfill column default", "table", desc.Name)
		}
	}
	// The iterator's values may alias storage: they are only read (into
	// each new value), never appended to in place.
	pending := make([]backfillRow, 0, rows)
	for k, v := range tx.Ascend(string(prefix)) {
		if k >= end {
			break
		}
		pending = append(pending, backfillRow{k, v})
	}
	for i, r := range pending {
		if err := e.pollMemory(i); err != nil {
			return err
		}
		pair := suffix
		if next != nil {
			val, err := next()
			if err != nil {
				return serr.Wrap(err, "op", "backfill column default", "table", desc.Name)
			}
			// Re-encoded after the tag in suffix's own buffer, which
			// keeps any growth for the next row; the bytes are copied out
			// below before the buffer is reused.
			if pair, err = tuple.AppendValue(suffix[:tagLen], val); err != nil {
				return serr.Wrap(err, "op", "backfill column default", "table", desc.Name)
			}
			suffix = pair
		}
		buf := make([]byte, len(r.val)+len(pair))
		copy(buf[copy(buf, r.val):], pair)
		if err := tx.Set(r.key, buf); err != nil {
			return serr.Wrap(err, "op", "backfill column default", "table", desc.Name)
		}
	}
	return nil
}

// backfillRow is one row a backfill rewrites: its key and its stored
// value as the scan found it.
type backfillRow struct {
	key string
	val []byte
}

// backfillIdentity numbers the existing rows of a table for a newly
// added identity column and leaves its counter just past the last
// number, so the next insert draws n+1 — Postgres's ADD COLUMN ...
// GENERATED AS IDENTITY, which fills existing rows from the new
// sequence. Rows are numbered 1..n in primary-key order, bytdb's
// physical order (Postgres uses heap order, which is no more stable).
//
// Each row gets the (column ID, value) pair appended to its stored
// value, as backfillColumn does: the column ID is fresh, so no row can
// already carry it, and no index can cover a column that did not exist.
//
// The counter is written straight into tx in both modes. Under
// concurrent writes, identity draws normally go through the in-memory
// allocators (seqalloc.go), but none can exist yet for this key — it
// is (tableID, fresh column ID), and column IDs are never reused — and
// DDL commits exclusively, so the first allocator to load the key sees
// this committed value.
//
// Each row's new value is one exact-size allocation, the old bytes then
// two int elements written with tuple.AppendInt (NP-41), where the copy
// used to be regrown by the variadic encoder, which also boxed every
// row number above 255.
//
// The write loop polls the memory ceiling, as backfillColumn's does.
func (e *Engine) backfillIdentity(tx *btypedb.Tx[string, []byte], desc *TableDesc, col *Column) error {
	var rows int64 // the row count when the guard counted them
	if limit := e.backfillLimit.Load(); limit > 0 {
		if rows = countRowsUpTo(tx, desc.ID, limit+1); rows > limit {
			return serr.New("adding an identity column would rewrite more rows than the backfill "+
				"limit allows in one transaction; raise Engine.SetBackfillLimit",
				"table", desc.Name, "column", col.Name,
				"backfillLimit", strconv.FormatInt(limit, 10))
		}
	}
	prefix := tablePrefix(desc.ID)
	end := string(tuple.PrefixEnd(prefix))
	pending := make([]backfillRow, 0, rows)
	for k, v := range tx.Ascend(string(prefix)) {
		if k >= end {
			break
		}
		pending = append(pending, backfillRow{k, v})
	}
	// The last value drawn is len(pending): a smallint identity over
	// 40,000 rows wrote values its column cannot hold, which then failed
	// every update of those rows (NP-29). Checked before any write.
	if n := len(pending); n > 0 {
		if _, err := enforceIntWidth(int64(n), col); err != nil {
			return serr.Wrap(err, "op", "backfill identity column", "table", desc.Name, "column", col.Name)
		}
	}
	const pairLen = 2 * 9 // two int elements: tag byte + 8 bytes each
	for i, r := range pending {
		if err := e.pollMemory(i); err != nil {
			return err
		}
		buf := make([]byte, len(r.val), len(r.val)+pairLen)
		copy(buf, r.val)
		buf = tuple.AppendInt(tuple.AppendInt(buf, int64(col.ID)), int64(i+1))
		if err := tx.Set(r.key, buf); err != nil {
			return serr.Wrap(err, "op", "backfill identity column", "table", desc.Name)
		}
	}
	// bumpCounterTo treats a target of 1 (an empty table) as the
	// counter's implicit start and writes nothing.
	return bumpCounterTo(tx, identitySeqKey(desc.ID, col.ID), uint64(len(pending))+1,
		desc.Name+"."+col.Name)
}

// hasRows reports whether the table's primary index holds any row in
// tx's view.
func hasRows(tx *btypedb.Tx[string, []byte], tableID uint64) bool {
	return countRowsUpTo(tx, tableID, 1) > 0
}

// countRowsUpTo counts the table's rows in tx's view, stopping as soon
// as the count reaches limit. The early exit is the whole point: both
// callers only need to compare the count against a bound (is it
// non-empty? is it over the backfill cap?), so neither should pay for
// a full scan of a table that is obviously past the bound.
//
// A limit of 0 or less counts nothing and returns 0.
func countRowsUpTo(tx *btypedb.Tx[string, []byte], tableID uint64, limit int64) int64 {
	if limit <= 0 {
		return 0
	}
	prefix := tablePrefix(tableID)
	end := string(tuple.PrefixEnd(prefix))
	var n int64
	for k := range tx.Ascend(string(prefix)) {
		if k >= end {
			break
		}
		if n++; n >= limit {
			break
		}
	}
	return n
}

// DropColumn removes a column from a table, as ALTER TABLE ... DROP
// COLUMN without CASCADE does: indexes over the column and the table's
// own foreign keys over it go with it, while a foreign key that
// references the column refuses the drop (ErrDependentObjects). A
// primary-key column cannot be dropped. CHECK constraints are left
// alone, since the engine cannot read their SQL text. DropColumnWith
// is the full form, documented there (CASCADE, CHECKs).
func (e *Engine) DropColumn(table, name string) error {
	_, err := e.DropColumnWith(table, name, DropOptions{})
	return err
}

// SetColumnDefault sets or replaces a column's DEFAULT, given as the
// SQL literal text the descriptor stores (what CREATE TABLE's DEFAULT
// clause renders to: 'a string', 42, true, or the evaluated markers
// now() / current_date). Passing "" is the same as DropColumnDefault.
//
// Existing rows are not touched, as in Postgres — a DEFAULT only
// supplies values for inserts that omit the column. Backfilling old
// rows is AddColumn's job, or an explicit UPDATE.
//
// The literal is validated against the column type here rather than
// at the first insert, so a typo fails the DDL statement. That means
// only defaults the engine can evaluate (see default.go) are
// accepted.
func (e *Engine) SetColumnDefault(table, column, literal string) error {
	if literal == "" {
		return e.DropColumnDefault(table, column)
	}
	err := e.alterDesc(table, func(tx *btypedb.Tx[string, []byte], old *TableDesc) (*TableDesc, error) {
		ord := old.ColIndex(column)
		if ord < 0 {
			return nil, errNoSuchColumn(table, column)
		}
		if old.Columns[ord].Identity {
			// The identity counter is the column's value source; a
			// DEFAULT alongside it would be a second, conflicting one.
			return nil, serr.New("conflicting DEFAULT for identity column",
				"table", table, "column", column)
		}
		desc := old.clone()
		desc.Columns[ord].Default = literal
		probe := desc.Columns[ord]
		if _, err := columnDefaultValue(&probe, time.Now().UTC()); err != nil {
			return nil, err
		}
		return desc, nil
	})
	if err != nil {
		return serr.Wrap(err, "op", "set column default", "table", table, "column", column)
	}
	return nil
}

// DropColumnDefault clears a column's DEFAULT. Like Postgres's DROP
// DEFAULT it succeeds whether or not one was set, and leaves stored
// rows alone: columns already written keep their values, and later
// inserts that omit the column get NULL (which a NOT NULL column then
// rejects).
func (e *Engine) DropColumnDefault(table, column string) error {
	err := e.alterDesc(table, func(tx *btypedb.Tx[string, []byte], old *TableDesc) (*TableDesc, error) {
		ord := old.ColIndex(column)
		if ord < 0 {
			return nil, errNoSuchColumn(table, column)
		}
		if old.Columns[ord].Default == "" {
			return nil, nil // nothing to publish; alterDesc skips the write
		}
		desc := old.clone()
		desc.Columns[ord].Default = ""
		return desc, nil
	})
	if err != nil {
		return serr.Wrap(err, "op", "drop column default", "table", table, "column", column)
	}
	return nil
}

// SetColumnNotNull marks a column NOT NULL, validating every existing
// row inside the transaction that publishes the flag: a single NULL
// aborts the statement with Postgres's wording (SQLSTATE 23502), and
// no write can slip in between the check and the publish.
//
// This is the cheap half of the "add a required column" migration on
// a large table: the scan is read-only, so unlike AddColumn's DEFAULT
// backfill it rewrites nothing and holds nothing but the descriptor
// in memory. The usual sequence is ADD COLUMN (O(1)) -> SET DEFAULT
// (O(1)) -> fill the rows in batches -> SET NOT NULL.
func (e *Engine) SetColumnNotNull(table, column string) error {
	err := e.alterDesc(table, func(tx *btypedb.Tx[string, []byte], old *TableDesc) (*TableDesc, error) {
		ord := old.ColIndex(column)
		if ord < 0 {
			return nil, errNoSuchColumn(table, column)
		}
		if old.Columns[ord].NotNull {
			return nil, nil // already set; nothing to publish
		}
		// A key column is non-NULL by construction (coercePK rejects
		// NULL), so the scan has nothing to find.
		if !old.isPK(ord) {
			ok, err := columnHasNoNulls(tx, old, old.Columns[ord].ID)
			if err != nil {
				return nil, err
			}
			if !ok {
				return nil, notNullValueErr(table, column)
			}
		}
		desc := old.clone()
		desc.Columns[ord].NotNull = true
		return desc, nil
	})
	if err != nil {
		return serr.Wrap(err, "op", "set not null", "table", table, "column", column)
	}
	return nil
}

// DropColumnNotNull clears a column's NOT NULL flag. Descriptor-only
// and always cheap. A primary-key column cannot lose it (the key
// encoding has no NULL to encode), nor can an identity column, whose
// counter is what guarantees a value.
func (e *Engine) DropColumnNotNull(table, column string) error {
	err := e.alterDesc(table, func(tx *btypedb.Tx[string, []byte], old *TableDesc) (*TableDesc, error) {
		ord := old.ColIndex(column)
		if ord < 0 {
			return nil, errNoSuchColumn(table, column)
		}
		if old.isPK(ord) {
			return nil, serr.New(`column "`+column+`" is in a primary key`,
				"table", table, "column", column)
		}
		if old.Columns[ord].Identity {
			return nil, serr.New("an identity column is always NOT NULL",
				"table", table, "column", column)
		}
		if !old.Columns[ord].NotNull {
			return nil, nil // nothing to publish
		}
		desc := old.clone()
		desc.Columns[ord].NotNull = false
		return desc, nil
	})
	if err != nil {
		return serr.Wrap(err, "op", "drop not null", "table", table, "column", column)
	}
	return nil
}

// backfillTooLargeErr refuses a one-shot ADD COLUMN ... DEFAULT that
// would rewrite more rows than the engine's backfill cap allows.
//
// The message names the alternative rather than only the refusal: the
// batched path (ADD COLUMN without a DEFAULT, then SET DEFAULT, then
// an UPDATE in chunks, then SET NOT NULL) reaches the same end state
// with memory bounded by the chunk size, and SET NOT NULL's validating
// scan rewrites nothing at all. A caller who means it raises the cap
// with Engine.SetBackfillLimit.
func backfillTooLargeErr(table, column string, limit int64) error {
	return serr.New("adding a column with a DEFAULT would rewrite more rows "+
		"than the backfill limit allows in one transaction; add the column "+
		"without a DEFAULT, then ALTER COLUMN SET DEFAULT, UPDATE in batches, "+
		"and ALTER COLUMN SET NOT NULL — or raise Engine.SetBackfillLimit",
		"table", table, "column", column,
		"backfillLimit", strconv.FormatInt(limit, 10))
}

// notNullValueErr is the "existing rows violate the new constraint"
// error, worded as Postgres words it (SQLSTATE 23502, the same
// wording AddColumn uses for the equivalent case).
func notNullValueErr(table, column string) error {
	return KindErr(1, `column "`+column+`" of relation "`+table+
		`" contains null values`, []error{ErrNotNull})
}

// columnHasNoNulls reports whether every row in the table holds a
// value for the column with the given stable ID.
//
// It reads the stored value tuples directly rather than going through
// decodeRow: a NULL column is simply omitted from a row's value
// (encodeRowValue), so the presence of a pair tagged with this column
// ID is exactly what "not NULL" means. That keeps the validation scan
// to one walk of each row's value and no row materialization at all —
// which is the point of SET NOT NULL on a table too large to rewrite.
//
// The walk reads each column ID with tuple.DecodeInt, tests the
// matching value with tuple.IsNull and steps over every value with
// tuple.Skip, so it allocates nothing per row (NP-41). It used to
// tuple.Decode the whole value: a slice per row and a boxed value per
// column, every string copied, to inspect one pair.
//
// The answer is what decodeRow would read, pair for pair: a tag that is
// not an int is corruption (the old walk skipped the pair), and should
// a value hold two pairs for the column, which encodeRowValue never
// writes, the last one decides, as the last one decoded wins in a row
// (the old walk passed the row if any pair held a value).
func columnHasNoNulls(tx *btypedb.Tx[string, []byte], desc *TableDesc, colID uint32) (bool, error) {
	prefix := tablePrefix(desc.ID)
	end := string(tuple.PrefixEnd(prefix))
	for k, v := range tx.Ascend(string(prefix)) {
		if k >= end {
			break
		}
		found := false
		for rest := v; len(rest) > 0; {
			id, val, err := tuple.DecodeInt(rest)
			if err != nil {
				return false, serr.Wrap(err, "op", "validate not null", "table", desc.Name)
			}
			if len(val) == 0 {
				return false, serr.New("row value has dangling column tag", "op", "validate not null", "table", desc.Name)
			}
			if uint32(id) == colID {
				// A stored NULL pair is not written by encodeRowValue,
				// but it reads as NULL, so it is checked for, as before.
				found = !tuple.IsNull(val)
			}
			if rest, err = tuple.Skip(val); err != nil {
				return false, serr.Wrap(err, "op", "validate not null", "table", desc.Name)
			}
		}
		if !found {
			return false, nil
		}
	}
	return true, nil
}

// AddCheck appends a CHECK constraint to a table. The engine treats
// the expression as opaque text (see CheckDesc); validate, when
// non-nil, is called for every existing row inside the transaction
// that publishes the descriptor — its error aborts the add — so the
// caller can verify the constraint holds with no write slipping in
// between. The name must be non-empty and unused.
func (e *Engine) AddCheck(table string, ck CheckDesc, validate func(Row) error) error {
	if ck.Name == "" {
		return serr.New("check constraint name is required", "table", table)
	}
	err := e.alterDesc(table, func(tx *btypedb.Tx[string, []byte], old *TableDesc) (*TableDesc, error) {
		// Checks and foreign keys share one constraint namespace per
		// table, as in Postgres — AddForeignKey already checks both
		// lists, and this side used to check only its own (D-19).
		if old.hasConstraint(ck.Name) {
			return nil, serr.New(`constraint "` + ck.Name + `" for relation "` + table +
				`" already exists`)
		}
		desc := old.clone()
		desc.Checks = append(desc.Checks, ck)
		if validate != nil {
			for row, err := range scanRows(tx, old, nil, nil, false, nil, nil) {
				if err != nil {
					return nil, err
				}
				if err := validate(row); err != nil {
					return nil, err
				}
			}
		}
		return desc, nil
	})
	if err != nil {
		return serr.Wrap(err, "op", "add check", "table", table, "constraint", ck.Name)
	}
	return nil
}

// DropCheck removes the named CHECK constraint, reporting whether it
// existed.
func (e *Engine) DropCheck(table, name string) (bool, error) {
	existed := false
	err := e.alterDesc(table, func(_ *btypedb.Tx[string, []byte], old *TableDesc) (*TableDesc, error) {
		// updateDDL may run this closure more than once (an optimistic
		// attempt that lost, then the escalation); the outcome must be
		// the last run's, not a stale true from a lost attempt.
		existed = false
		i := old.checkIndex(name) // a legacy long name answers to its truncation (N-063)
		if i < 0 {
			return nil, nil // absent: a no-op, not an error
		}
		existed = true
		desc := old.clone()
		desc.Checks = slices.Delete(desc.Checks, i, i+1)
		return desc, nil
	})
	if err != nil {
		return false, serr.Wrap(err, "op", "drop check", "table", table, "constraint", name)
	}
	return existed, nil
}

// RenameTable renames a table. Rows never move — the key space is
// owned by the table ID, and only the descriptor (keyed by name)
// changes. A table referenced by another table's foreign key cannot
// be renamed (RefTable is stored by name; drop the constraint first);
// a self-reference renames along. Views are not tracked: one whose
// stored text names the old table fails at its next use.
func (e *Engine) RenameTable(oldName, newName string) error {
	return e.RenameTableWith(oldName, newName, nil)
}

// RenameTableWith is RenameTable with a rewriter for the table's CHECK
// constraint texts, applied in the same DDL transaction: checks are
// stored as SQL text, and one that qualifies its columns with the table
// name (CHECK (t.a > 0)) stops resolving once the table is renamed —
// every later write then failed (NP-29). The engine does not parse SQL,
// so the SQL layer, which does, supplies rewrite(text, stored old name,
// new name); nil leaves the texts alone.
func (e *Engine) RenameTableWith(oldName, newName string, rewrite func(text, from, to string) (string, error)) error {
	if newName == "" {
		return serr.New("new table name is required", "table", oldName)
	}
	stored := oldName // the old name as stored; see below
	err := e.updateDDL(func(tx *btypedb.Tx[string, []byte]) error {
		desc, err := e.descForDDL(tx, oldName) // persisted below: build on the stored bytes
		if err != nil {
			return err
		}
		// oldName may be the truncation of a legacy long name (N-063);
		// from here on everything keys on and compares with the name the
		// table is stored under.
		stored = desc.Name
		if tx.Contains(descKey(newName)) || tx.Contains(sqlSeqKey(newName)) || tx.Contains(viewKey(newName)) {
			return errRelationExists(newName)
		}
		if s, ok := resolveCatalogName(tx, newName, relKeys...); ok && s != stored {
			// A legacy relation answers to newName: taking the name would
			// shadow it. Renaming a legacy table to its own truncation is
			// the one exception, and the way to migrate it.
			return errRelationExists(newName)
		}
		refs, err := e.referencingFKs(tx, stored, true)
		if err != nil {
			return err
		}
		if len(refs) > 0 {
			return serr.New("cannot rename a table referenced by a foreign key",
				"table", oldName, "constraint", refs[0].FK.Name,
				"referencing_table", refs[0].Child.Name)
		}
		next := desc.clone()
		next.Name = newName
		for i := range next.ForeignKeys {
			if next.ForeignKeys[i].RefTable == stored { // self-reference follows
				next.ForeignKeys[i].RefTable = newName
			}
		}
		if rewrite != nil && len(next.Checks) > 0 {
			// A fresh slice: next.Checks may share its array with the
			// cached descriptor (clone is shallow for it).
			checks := slices.Clone(next.Checks)
			for i := range checks {
				text, err := rewrite(checks[i].Expr, stored, newName)
				if err != nil {
					return serr.Wrap(err, "constraint", checks[i].Name)
				}
				checks[i].Expr = text
			}
			next.Checks = checks
		}
		if _, err := tx.Delete(descKey(stored)); err != nil {
			return err
		}
		return writeDescIn(tx, newName, next)
	})
	if err != nil {
		return serr.Wrap(err, "op", "rename table", "table", oldName, "to", newName)
	}
	e.cacheEvict(stored)
	return nil
}

// RenameColumn renames a column: descriptor-only, since row values are
// tagged by column ID. Columns that CHECK constraints mention (their
// expressions are stored as text) or that a foreign key references
// from another table (RefCols are names) cannot be renamed while the
// constraint stands; the caller enforces the check side, which owns
// the expression language — this guards the FK side.
func (e *Engine) RenameColumn(table, oldName, newName string) error {
	if newName == "" {
		return serr.New("new column name is required", "table", table, "column", oldName)
	}
	err := e.alterDesc(table, func(tx *btypedb.Tx[string, []byte], old *TableDesc) (*TableDesc, error) {
		ord := old.ColIndex(oldName)
		if ord < 0 {
			return nil, errNoSuchColumn(table, oldName)
		}
		// The table and column may be legacy long names reached by their
		// truncations (N-063). Foreign keys store names as they are
		// stored, so compare with those spellings, not the ones given.
		table, oldName := old.Name, old.Columns[ord].Name
		if i := old.ColIndex(newName); i >= 0 && (i != ord || oldName == newName) {
			// i == ord with a different stored name is a legacy column
			// renamed to its own truncation, the way to migrate it. A
			// rename to the very same name is refused, as in Postgres.
			return nil, serr.New(`column "` + newName + `" of relation "` + table + `" already exists`)
		}
		refs, err := e.referencingFKs(tx, table, false)
		if err != nil {
			return nil, err
		}
		for _, r := range refs {
			if slices.Contains(r.FK.RefCols, oldName) {
				if r.Child.Name == table {
					// The table's own inbound reference renames along below.
					continue
				}
				return nil, serr.New("cannot rename a column referenced by a foreign key",
					"table", table, "column", oldName,
					"constraint", r.FK.Name, "referencing_table", r.Child.Name)
			}
		}
		desc := old.clone()
		desc.Columns[ord].Name = newName
		for i := range desc.ForeignKeys {
			if desc.ForeignKeys[i].RefTable != table {
				continue
			}
			cols := slices.Clone(desc.ForeignKeys[i].RefCols)
			for j, n := range cols {
				if n == oldName {
					cols[j] = newName
				}
			}
			desc.ForeignKeys[i].RefCols = cols
		}
		return desc, nil
	})
	if err != nil {
		return serr.Wrap(err, "op", "rename column", "table", table, "column", oldName)
	}
	return nil
}

// alterDesc runs one descriptor-rewriting DDL: it resolves the current
// descriptor inside the transaction, applies mutate, and persists the
// result — all under the kv writer lock, so concurrent DDL serializes
// and each mutation builds on the committed descriptor before it.
// mutate returning (nil, nil) means "nothing to change": the
// transaction commits without a descriptor write.
func (e *Engine) alterDesc(table string, mutate func(tx *btypedb.Tx[string, []byte], old *TableDesc) (*TableDesc, error)) error {
	return e.updateDDL(func(tx *btypedb.Tx[string, []byte]) error {
		old, err := e.descForDDL(tx, table)
		if err != nil {
			return err
		}
		desc, err := mutate(tx, old)
		if err != nil || desc == nil {
			return err
		}
		// old.Name, not table: table may be the truncation of a legacy
		// long name (N-063), and the descriptor lives under the stored
		// one. A mutation never renames (RenameTable does that itself).
		return writeDescIn(tx, old.Name, desc)
	})
}

// writeDescIn stages the descriptor write within a DDL transaction.
// Committing it is what publishes the schema change: any reader or
// writer serialized after the commit resolves the new descriptor from
// its own snapshot.
func writeDescIn(tx *btypedb.Tx[string, []byte], table string, desc *TableDesc) error {
	blob, err := marshalDesc(desc)
	if err != nil {
		return err
	}
	return tx.Set(descKey(table), blob)
}

// Tables returns the names of all tables, sorted, as of the committed
// state at the call.
func (e *Engine) Tables() []string {
	var names []string
	e.kv.View(func(tx *btypedb.Tx[string, []byte]) error {
		prefix := descTablePrefix()
		end := string(tuple.PrefixEnd([]byte(prefix)))
		// Descriptor keys are tuple-encoded by name, so key order is
		// name order — no re-sort needed.
		for k := range tx.Ascend(prefix) {
			if k >= end {
				break
			}
			names = append(names, descKeyName(k))
		}
		return nil
	})
	return names
}

// Table returns the descriptor for a table name, or nil if absent —
// resolved from the committed state at the call. Transactions should
// use Txn.Table, which resolves from their own snapshot. The result is
// the caller's own copy: modifying it changes nothing in the engine.
func (e *Engine) Table(name string) *TableDesc {
	var desc *TableDesc
	e.kv.View(func(tx *btypedb.Tx[string, []byte]) error {
		var err error
		desc, err = e.tableFromView(tx, name)
		return err
	})
	return desc.Clone()
}

// maxLatestNames caps Engine.latest; see TableShared.
const maxLatestNames = 4096

// TableShared is Table without the copy: it returns the engine's shared,
// cached descriptor, which the caller must treat as read-only — modifying
// it would change the schema every transaction sees. It exists for
// read-only callers on hot paths, the SQL layer above all, which resolves
// a descriptor per statement and paid ~6% of a point read for a copy it
// never writes to (deep-look D-19).
//
// Lookups are memoized per catalog version (Engine.latest): until the
// next DDL commits, a name resolves without opening a snapshot. While a
// DDL is in flight (ddlInFlight) the memo is skipped and every lookup
// reads a snapshot, so it sees the DDL's commit as soon as the commit is
// visible rather than once the version is bumped, which comes after the
// commit's WAL sync (N-120). A memo hit is also checked against the
// version once more, which catches a DDL that started, committed and
// bumped between the two loads at the top. What remains is a DDL
// committing within a lookup's own nanoseconds, which returns the
// descriptor from just before it, as a lookup a moment earlier would
// have. The DDL's own caller sees the new one, since updateDDL bumps
// the version before returning.
func (e *Engine) TableShared(name string) *TableDesc {
	ver := e.catalogVer.Load()
	inFlight := e.ddlInFlight.Load() > 0
	if !inFlight {
		e.latestMu.RLock()
		if e.latest != nil && e.latestVer == ver {
			if desc, ok := e.latest[name]; ok {
				e.latestMu.RUnlock()
				if e.catalogVer.Load() == ver {
					return desc
				}
				return e.tableSnapshot(name) // a DDL finished meanwhile
			}
		}
		e.latestMu.RUnlock()
	}

	var desc *TableDesc
	err := e.kv.View(func(tx *btypedb.Tx[string, []byte]) error {
		var err error
		desc, err = e.tableFromView(tx, name)
		return err
	})
	if err != nil || inFlight {
		// Not memoized: a failed read is not an answer, and during a DDL
		// the version this read would be filed under may be the old one
		// while the read already holds the new descriptor.
		return desc
	}
	e.latestMu.Lock()
	switch {
	case e.latest == nil || ver > e.latestVer:
		e.latest = map[string]*TableDesc{name: desc}
		e.latestVer = ver
	case ver == e.latestVer:
		if len(e.latest) >= maxLatestNames {
			// Absent names are memoized too, so a stream of lookups for
			// distinct names that do not exist would grow the map until
			// the next DDL; start over instead.
			clear(e.latest)
		}
		e.latest[name] = desc
	} // ver < latestVer: a newer catalog is already cached; keep it
	e.latestMu.Unlock()
	return desc
}

// tableSnapshot resolves name from a fresh snapshot, unmemoized.
func (e *Engine) tableSnapshot(name string) *TableDesc {
	var desc *TableDesc
	_ = e.kv.View(func(tx *btypedb.Tx[string, []byte]) error {
		var err error
		desc, err = e.tableFromView(tx, name)
		return err
	})
	return desc
}
