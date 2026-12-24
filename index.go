package bytdb

import (
	"iter"
	"slices"

	"github.com/rohanthewiz/btypedb"
	"github.com/rohanthewiz/bytdb/tuple"
	"github.com/rohanthewiz/serr"
)

// Secondary indexes are key ranges, CRDB-style. Two entry forms share
// an index's key space:
//
//	tuple(tableID, indexID, indexed..., pk...) -> ()          non-unique
//	tuple(tableID, indexID, indexed...)        -> tuple(pk...) unique, all indexed values non-NULL
//
// A unique index enforces uniqueness by key collision. Rows with NULL
// in any indexed column take the non-unique form even in a unique
// index, so NULLs never conflict — SQL semantics. Entry arity tells
// the two forms apart on decode.

// IndexCol names one index key column and its direction.
type IndexCol struct {
	Name string
	Desc bool
}

// CreateIndex registers a secondary index over table (all key columns
// ascending) and backfills it from existing rows. The backfill, any
// uniqueness check, and the descriptor update commit atomically:
// either the index exists complete, or not at all.
func (e *Engine) CreateIndex(table, name string, unique bool, cols ...string) (*IndexDesc, error) {
	keys := make([]IndexCol, len(cols))
	for i, c := range cols {
		keys[i] = IndexCol{Name: c}
	}
	return e.CreateIndexCols(table, name, unique, keys)
}

// CreateIndexCols is CreateIndex with per-column directions: a Desc
// key column orders descending in the index's key space.
func (e *Engine) CreateIndexCols(table, name string, unique bool, cols []IndexCol) (*IndexDesc, error) {
	return e.CreateIndexSpec(table, IndexSpec{Name: name, Unique: unique, Cols: cols})
}

// IndexSpec is the full shape of an index for CreateIndexSpec,
// including the settings the positional CreateIndex forms leave at their
// defaults.
type IndexSpec struct {
	Name   string
	Cols   []IndexCol
	Unique bool
	// IndexOnly records that a unique index is a bare index, not a
	// UNIQUE constraint (see IndexDesc.IndexOnly). The positional forms
	// leave it false, so their unique indexes read as constraints, which
	// is what they always did. The SQL layer sets it for CREATE UNIQUE
	// INDEX.
	IndexOnly bool
}

// ddlMemCheckEvery is how many rows pass between memory-ceiling polls
// in DDL that works through a whole table: index builds, foreign key
// validation and table rewrites. CheckMemory is cheap, so this only
// keeps it off every row.
const ddlMemCheckEvery = 1024

// pollMemory is CheckMemory for the row loops of DDL: called with each
// row's position, it checks once per ddlMemCheckEvery rows. The check
// comes at the end of each group, not at row 0, because every such
// statement has already checked once before it started.
//
// A loop that returns the error loses nothing but the work done so far:
// DDL runs in one transaction, which rolls back whole, so a refused
// statement can simply be run again once memory has been freed.
func (e *Engine) pollMemory(row int) error {
	if row%ddlMemCheckEvery != ddlMemCheckEvery-1 {
		return nil
	}
	return e.CheckMemory()
}

// CreateIndexSpec registers the index spec describes and backfills it
// from existing rows, atomically, as CreateIndex does.
func (e *Engine) CreateIndexSpec(table string, spec IndexSpec) (*IndexDesc, error) {
	name, unique, cols := spec.Name, spec.Unique, spec.Cols
	if name == "" {
		return nil, serr.New("index name is required", "table", table)
	}
	if len(cols) == 0 {
		return nil, serr.New("at least one indexed column is required", "table", table, "index", name)
	}
	// The backfill below holds every entry of the new index in memory
	// until commit; refuse before starting it rather than part-way.
	if err := e.CheckMemory(); err != nil {
		return nil, serr.Wrap(err, "op", "create index", "table", table, "index", name)
	}
	var created *IndexDesc
	err := e.alterDesc(table, func(tx *btypedb.Tx[string, []byte], old *TableDesc) (*TableDesc, error) {
		// The primary key's index is a relation named PKConstraintName
		// (t_pkey), listed in pg_class as one. RenameIndex refuses that
		// name and CREATE INDEX did not (NP-36), so a table could end up
		// with two t_pkey relations, and DROP INDEX t_pkey with a choice.
		if old.Index(name) != nil || name == PKConstraintName(old.Name) {
			return nil, errRelationExists(name)
		}
		// A unique index that is a constraint (not IndexOnly) also takes
		// a name in the table's constraint namespace, which CHECK and
		// foreign-key constraints share. Postgres refuses the clash with
		// this message (42710), and AddCheck and AddForeignKey refuse it
		// the other way round.
		if unique && !spec.IndexOnly && old.hasConstraint(name) {
			return nil, serr.New(`constraint "` + name + `" for relation "` + table + `" already exists`)
		}
		// IndexOnly means nothing without Unique: a non-unique index is
		// never a constraint, so the flag is kept off it.
		idx := IndexDesc{Name: name, Unique: unique, IndexOnly: unique && spec.IndexOnly, ID: primaryIndexID + 1}
		for _, x := range old.Indexes {
			if x.ID >= idx.ID {
				idx.ID = x.ID + 1
			}
		}
		anyDesc := false
		for _, c := range cols {
			ord := old.ColIndex(c.Name)
			if ord < 0 {
				return nil, serr.New("indexed column not declared", "table", table, "index", name, "column", c.Name)
			}
			if slices.Contains(idx.Cols, ord) {
				return nil, serr.New("duplicate indexed column", "table", table, "index", name, "column", c.Name)
			}
			idx.Cols = append(idx.Cols, ord)
			anyDesc = anyDesc || c.Desc
		}
		if anyDesc {
			idx.Desc = make([]bool, len(cols))
			for i, c := range cols {
				idx.Desc[i] = c.Desc
			}
		}
		desc := old.clone()
		desc.Indexes = append(desc.Indexes, idx)

		// Backfill: collect entries in one stable pass over the rows,
		// then write. The backfill and the descriptor commit atomically —
		// either the index exists complete, or not at all.
		//
		// Memory (NP-19): an entry keeps the row's key, not its decoded
		// values. Every row's values were held to the end only so a
		// duplicate could be named — the whole table, decoded, for an
		// error most builds never raise; the one row needed is re-read
		// from its key then. The collection polls the memory ceiling as
		// it grows, as the SQL layer's row sets do, rather than only
		// once before the build. There is deliberately no row-count cap
		// (the backfill limit ADD COLUMN ... DEFAULT honors): an index
		// cannot be built in batches, and refusing CREATE INDEX over a
		// large table would break the load-then-index pattern pg_restore
		// and bulk loads depend on. The memory ceiling is the guard.
		type entry struct {
			key    string
			val    []byte
			rowKey string // the row's own key, to name a duplicated key
		}
		var entries []entry
		prefix := tablePrefix(desc.ID)
		end := string(tuple.PrefixEnd(prefix))
		// An entry is built from the indexed columns and the primary key
		// (indexEntry), so only those are decoded, into one reused
		// slice: indexEntry encodes the values and keeps none of them
		// (NP-41). Every column of every row used to be decoded, each
		// into a fresh slice.
		need := make([]bool, len(old.Columns))
		for _, ord := range idx.Cols {
			need[ord] = true
		}
		for _, ord := range old.PKCols {
			need[ord] = true
		}
		scratch := make([]any, len(old.Columns))
		for k, v := range tx.Ascend(string(prefix)) {
			if k >= end {
				break
			}
			if err := e.pollMemory(len(entries)); err != nil {
				return nil, err
			}
			// Decoded with old, not the clone: the rows' layout is the
			// same, and old carries the ID->ordinal table the clone
			// drops, which turned every column of every row into a
			// linear scan of the columns (deep-look D-45).
			row, err := decodeRowInto(old, k, v, need, scratch)
			if err != nil {
				return nil, err
			}
			ek, ev, _, err := indexEntry(desc, &idx, row.Vals)
			if err != nil {
				return nil, err
			}
			entries = append(entries, entry{ek, ev, k})
		}
		for _, en := range entries {
			if idx.Unique && tx.Contains(en.key) {
				// Postgres's wording for a unique build over duplicates,
				// naming the key (N-073): Key (a)=(x) is duplicated. The
				// row is re-read and decoded for the message (see entry).
				v, ok := tx.Get(en.rowKey)
				if !ok {
					return nil, serr.New("index backfill row vanished", "table", table, "index", name)
				}
				row, err := decodeRow(old, en.rowKey, v)
				if err != nil {
					return nil, err
				}
				return nil, duplicateKeyErr(desc, name, idx.Cols, row.Vals)
			}
			if err := tx.Set(en.key, en.val); err != nil {
				return nil, err
			}
		}
		created = desc.Index(name)
		return desc, nil
	})
	if err != nil {
		return nil, serr.Wrap(err, "op", "create index", "table", table, "index", name)
	}
	return created, nil
}

// DropIndex removes a secondary index and its entries atomically, as
// DROP INDEX without CASCADE does. A unique index whose uniqueness a
// foreign key depends on cannot be dropped (ErrDependentObjects) unless
// another unique key still covers the referenced columns.
// DropIndexWith adds CASCADE.
func (e *Engine) DropIndex(table, name string) error {
	_, err := e.DropIndexWith(table, name, DropOptions{})
	return err
}

// RenameIndex renames a secondary index on table. It only rewrites the
// descriptor: index entries are keyed by the index's numeric ID
// (indexPrefix(tableID, indexID)), never by its name, so nothing in the
// key space moves and the rename costs the same on any table size.
//
// The new name must be free among table's indexes, the same per-table
// scope CreateIndex checks (bytdb names indexes per table, unlike
// Postgres's schema-wide relation namespace), and must not be the
// table's primary-key name, which pg_indexes and table_constraints
// already list. The primary key's own index has no IndexDesc, so it
// cannot be renamed here and reads as "no such index".
//
// Renaming a unique index also renames the UNIQUE constraint it backs,
// because the catalog lists every unique index as a constraint under the
// index's name. That matches Postgres, where ALTER INDEX on a
// constraint's index renames the constraint too.
func (e *Engine) RenameIndex(table, oldName, newName string) error {
	if newName == "" {
		return serr.New("new index name is required", "table", table, "index", oldName)
	}
	err := e.alterDesc(table, func(tx *btypedb.Tx[string, []byte], old *TableDesc) (*TableDesc, error) {
		ix := old.Index(oldName)
		if ix == nil {
			return nil, serr.New("no such index", "table", table, "index", oldName)
		}
		// oldName may be the truncation of a legacy long name (N-063):
		// compare and key with the stored one.
		stored := ix.Name
		if newName == stored {
			return nil, nil // nothing to change; Postgres accepts it too
		}
		// newName is taken unless the index it resolves to is this one,
		// which is a legacy index renamed to its own truncation: the way
		// to migrate it.
		if x := old.Index(newName); (x != nil && x.Name != stored) || newName == PKConstraintName(old.Name) {
			return nil, errRelationExists(newName)
		}
		desc := old.clone() // clone() copies Indexes, so the write below is private
		desc.Index(stored).Name = newName
		return desc, nil
	})
	if err != nil {
		return serr.Wrap(err, "op", "rename index", "table", table, "index", oldName, "to", newName)
	}
	return nil
}

// ScanIndex iterates rows in the named index's order (ties broken by
// primary key), optionally bounded by from <= indexed values < to.
// Bounds may be partial prefixes of the indexed columns; nil is
// unbounded. The scan runs on a consistent snapshot.
func (e *Engine) ScanIndex(table, index string, from, to []any) iter.Seq2[Row, error] {
	return func(yield func(Row, error) bool) {
		// A snapshot keeps the entry -> row lookup consistent and
		// lock-free while we iterate — and the descriptor resolves from
		// that same snapshot, so it can never describe an index whose
		// backfill the data predates.
		t, err := e.readSnapshot()
		if err != nil {
			yield(Row{}, serr.Wrap(err, "op", "begin index scan"))
			return
		}
		defer t.Rollback()
		desc, err := t.desc(table)
		if err != nil {
			yield(Row{}, err)
			return
		}
		idx := desc.Index(index)
		if idx == nil {
			yield(Row{}, serr.New("no such index", "table", table, "index", index))
			return
		}
		scanIndexRows(t.tx, desc, idx, from, to, false, nil, nil)(yield)
	}
}

// ScanIndexRev iterates rows in descending order of the named index —
// ScanIndex read backward. toIncl closes the upper bound: rows whose
// leading indexed columns equal to (the whole prefix group) are
// included (see ScanRangeRev). See ScanIndex on the snapshot caveat.
func (e *Engine) ScanIndexRev(table, index string, from, to []any, toIncl bool) iter.Seq2[Row, error] {
	return func(yield func(Row, error) bool) {
		t, err := e.readSnapshot()
		if err != nil {
			yield(Row{}, serr.Wrap(err, "op", "begin index scan"))
			return
		}
		defer t.Rollback()
		desc, err := t.desc(table)
		if err != nil {
			yield(Row{}, err)
			return
		}
		idx := desc.Index(index)
		if idx == nil {
			yield(Row{}, serr.New("no such index", "table", table, "index", index))
			return
		}
		scanIndexRowsRev(t.tx, desc, idx, from, to, toIncl, nil, nil)(yield)
	}
}

// scanIndexRowsRev iterates an index's rows in descending order,
// mirroring scanIndexRows (and scanRowsRev's bound handling, including
// toIncl's prefix-group upper bound). need and buf are scanRows's.
func scanIndexRowsRev(v kvView, desc *TableDesc, idx *IndexDesc, from, to []any, toIncl bool, need []bool, buf []any) iter.Seq2[Row, error] {
	return func(yield func(Row, error) bool) {
		start, end, err := indexScanRange(desc, idx, from, to, toIncl)
		if err != nil {
			yield(Row{}, err)
			return
		}
		// See scanRows on why the full claim is marked (serializable).
		markReadRange(v, start, end)
		var rk []byte // row-key buffer, reused per entry (see rowFromIndexEntry)
		for k, val := range v.Descend(end) {
			if k >= end {
				continue
			}
			if k < start {
				return
			}
			row, err := rowFromIndexEntry(v, desc, idx, k, val, need, buf, &rk)
			if !yield(row, err) || err != nil {
				return
			}
		}
	}
}

// scanIndexRows iterates an index's rows from any kv view. The view
// serves both the entry scan and the entry -> row lookups, so it must
// be a snapshot or transaction (never the bare DB, whose iteration
// holds a read lock that the inner lookups would re-enter). need and
// buf are scanRows's: buf, when non-nil, receives every row the entries
// resolve to (ScanOptions.ReuseVals).
func scanIndexRows(v kvView, desc *TableDesc, idx *IndexDesc, from, to []any, toIncl bool, need []bool, buf []any) iter.Seq2[Row, error] {
	return func(yield func(Row, error) bool) {
		start, end, err := indexScanRange(desc, idx, from, to, toIncl)
		if err != nil {
			yield(Row{}, err)
			return
		}
		// See scanRows on why the full claim is marked (serializable).
		markReadRange(v, start, end)
		var rk []byte // row-key buffer, reused per entry (see rowFromIndexEntry)
		for k, val := range v.Ascend(start) {
			if k >= end {
				return
			}
			row, err := rowFromIndexEntry(v, desc, idx, k, val, need, buf, &rk)
			if !yield(row, err) || err != nil {
				return
			}
		}
	}
}

// indexScanRange is the key range [start, end) an index scan reads:
// the whole index, narrowed by from and to (partial prefixes of the
// indexed columns; nil is unbounded). toIncl extends end over to's
// whole prefix group (NP-27), so rows whose leading indexed columns
// equal to are included. Every index scan, in either direction and in
// any order, reads exactly this range.
func indexScanRange(desc *TableDesc, idx *IndexDesc, from, to []any, toIncl bool) (start, end string, err error) {
	prefix := indexPrefix(desc.ID, idx.ID)
	start = string(prefix)
	end = string(tuple.PrefixEnd(prefix))
	if from != nil {
		if start, err = indexBound(desc, idx, prefix, from); err != nil {
			return "", "", err
		}
	}
	if to != nil {
		if end, err = indexBound(desc, idx, prefix, to); err != nil {
			return "", "", err
		}
		if toIncl { // include to's whole prefix group (NP-27)
			end = string(tuple.PrefixEnd([]byte(end)))
		}
	}
	return start, end, nil
}

// appendDirected appends vals to buf, each with its key column's
// direction.
func appendDirected(buf []byte, idx *IndexDesc, vals []any) ([]byte, error) {
	var err error
	for i, v := range vals {
		if idx.DescAt(i) {
			buf, err = tuple.AppendDesc(buf, v)
		} else {
			buf, err = tuple.Append(buf, v)
		}
		if err != nil {
			return nil, err
		}
	}
	return buf, nil
}

// indexEntry builds one row's entry for one index from a coerced row.
// enforced reports whether the entry participates in uniqueness (and
// so must be collision-checked before writing).
//
// Columns are encoded straight from the row into one pre-sized buffer.
// The entry used to gather the indexed values and the primary key into
// slices of their own and append to a prefix with no spare capacity —
// several allocations per index per written row (deep-look D-45).
func indexEntry(desc *TableDesc, idx *IndexDesc, row []any) (key string, val []byte, enforced bool, err error) {
	hasNull := false
	buf := appendIndexPrefix(make([]byte, 0, keyBufCap), desc.ID, idx.ID)
	for i, ord := range idx.Cols {
		v := row[ord]
		if v == nil {
			hasNull = true
		}
		if idx.DescAt(i) {
			buf, err = tuple.AppendDesc(buf, v)
		} else {
			buf, err = tuple.Append(buf, v)
		}
		if err != nil {
			return "", nil, false, serr.Wrap(err, "op", "encode index entry", "index", idx.Name)
		}
	}
	if idx.Unique && !hasNull {
		// The key is the indexed values alone; the row's primary key is
		// the entry's value.
		var pkVal []byte
		for _, ord := range desc.PKCols {
			if pkVal, err = tuple.Append(pkVal, row[ord]); err != nil {
				return "", nil, false, serr.Wrap(err, "op", "encode index entry pk", "index", idx.Name)
			}
		}
		return string(buf), pkVal, true, nil
	}
	for _, ord := range desc.PKCols {
		if buf, err = tuple.Append(buf, row[ord]); err != nil {
			return "", nil, false, serr.Wrap(err, "op", "encode index entry pk", "index", idx.Name)
		}
	}
	return string(buf), []byte{}, false, nil
}

// indexBound encodes a possibly-partial tuple of indexed values as a
// scan bound.
func indexBound(desc *TableDesc, idx *IndexDesc, prefix []byte, vals []any) (string, error) {
	if len(vals) > len(idx.Cols) {
		return "", serr.New("too many values in index scan bound", "table", desc.Name, "index", idx.Name)
	}
	coerced := make([]any, len(vals))
	for i, v := range vals {
		c := desc.Columns[idx.Cols[i]]
		cv, err := coerce(v, c.Type)
		if err != nil {
			return "", serr.Wrap(err, "table", desc.Name, "column", c.Name)
		}
		coerced[i] = cv
	}
	buf, err := appendDirected(prefix, idx, coerced)
	if err != nil {
		return "", serr.Wrap(err, "op", "encode index scan bound")
	}
	return string(buf), nil
}

// rowFromIndexEntry resolves an index entry to its full row. The entry
// form is recognized by arity: pk-suffixed keys carry the primary key
// themselves; unique-form keys carry it in the value. Indexed values
// are skipped each with its key column's direction; the pk is always
// ascending.
//
// The row key is assembled from the entry's own primary-key bytes, never
// from decoded values (NP-37):
//
//	pk-suffixed entry   [tableID|indexID] [indexed cols...] [pk cols...]   value: {}
//	unique-form entry   [tableID|indexID] [indexed cols...]                value: [pk cols...]
//	                                                         \________________/
//	                                                                 | pkBytes, copied as is
//	row key             [tableID|1      ] [pk cols...]  <------------+   (1 = primaryIndexID)
//
// Both the entry's pk and the row key are written by tuple.Append from
// the same coerced values (indexEntry, rowKey), so the bytes are equal
// by construction — the key forms of jsonb, decimal, interval and
// citext, and -0's collapse to 0, included; the one-way jsonb key
// migration rewrites row keys and index entries together, keeping it
// so. The old path decoded the header and indexed columns into
// discarded values, decoded the pk into a fresh []any (boxing each
// value), and re-encoded it with rowKey, only for decodeRowCols to
// decode the pk once more — about four allocations per entry before the
// row was even fetched. Skipping and copying left one: the row key
// string. N-128 removed that too, outside serializable mode: the row
// key is built in rk, a buffer the scan reuses for every entry, and
// fetched with the buffer borrowed (getMarked). A string is still made
// when the read is recorded, since markRead keeps its key in the
// transaction's read set.
//
// rk is the scan's, not a stack array of this function: any key handed
// to btype's lookup escapes (the search runs through a function value
// that escape analysis cannot see into), so a stack buffer would move
// to the heap and allocate once per entry anyway. One heap buffer per
// scan, grown at most a few times, costs nothing per entry.
//
// buf, when non-nil, is the slice the row is decoded into (see
// decodeRowInto); nil decodes into a fresh one.
func rowFromIndexEntry(v kvView, desc *TableDesc, idx *IndexDesc, key string, val []byte, need []bool, buf []any, rk *[]byte) (Row, error) {
	// The skips below need []byte, and key is a string. Converting with
	// []byte(key) heap-allocates for any key over 32 bytes — nearly every
	// index entry (18 header bytes plus at least one indexed value and
	// the pk). Copying into a stack buffer instead costs a short memcpy:
	// data never escapes (SkipOne only returns sub-slices of it, and the
	// pk bytes are copied out below), so the buffer stays on the stack
	// unless the entry outgrows it, when append moves it to the heap —
	// no worse than the conversion. 2*keyBufCap leaves room for a text
	// index's value as well as the header and pk.
	var entryBuf [2 * keyBufCap]byte
	data := append(entryBuf[:0], key...)
	pkBytes, _, err := indexEntryPK(desc, idx, data, val)
	if err != nil {
		return Row{}, err
	}
	// Row key = primary-index prefix + the pk bytes verbatim, assembled
	// in the scan's reused buffer. getMarked fetches the row without
	// turning the key into a string unless the read must be recorded
	// (N-128: that string was the one allocation per entry an index
	// scan made beyond the row's own values), and the pk is decoded
	// from the same buffer.
	//
	// The scan's range claim covers only the index entries; the row
	// fetched through one is a separate read — an update to a
	// non-indexed column rewrites the row key without ever entering
	// the index range, and must still conflict (serializable mode).
	// getMarked records it whenever the view records reads.
	*rk = append(appendIndexPrefix((*rk)[:0], desc.ID, primaryIndexID), pkBytes...)
	rv, ok := getMarked(v, *rk)
	if !ok {
		return Row{}, serr.New("index entry points at a missing row", "table", desc.Name, "index", idx.Name)
	}
	return decodeRowPKInto(desc, (*rk)[indexPrefixLen:], rv, need, buf)
}

// indexEntryPK returns the primary-key bytes an index entry points at,
// validated: data is the entry's key as bytes, val its value. The
// result is a sub-slice of data (a pk-suffixed entry: the pk ends the
// key) or of val (a unique-form entry: inVal), never a copy, so it is
// valid as long as they are.
//
// rowFromIndexEntry and the any-order scan's batches (index_anyorder.go)
// share it, so a corrupt entry fails the same way on either path.
func indexEntryPK(desc *TableDesc, idx *IndexDesc, data, val []byte) (pk []byte, inVal bool, err error) {
	// Skip the (tableID, indexID) header by length: the scan found this
	// key inside indexPrefix(desc.ID, idx.ID)'s range, so those are its
	// first indexPrefixLen bytes. The check only guards against a
	// caller handing over a key from somewhere else.
	if len(data) < indexPrefixLen {
		return nil, false, serr.New("index entry key is shorter than its prefix", "table", desc.Name, "index", idx.Name)
	}
	data = data[indexPrefixLen:]
	// Skip the indexed values, each in its column's direction.
	for i := range idx.Cols {
		if data, err = tuple.SkipOne(data, idx.DescAt(i)); err != nil {
			return nil, false, serr.Wrap(err, "op", "decode index entry", "index", idx.Name)
		}
	}
	pkBytes, op := data, "decode index entry"
	if len(pkBytes) == 0 { // unique form: pk in the value
		pkBytes, op, inVal = val, "decode index entry value", true
	}
	// Validate the pk by walking it: exactly one well-formed element per
	// primary-key column, and nothing after. The previous decode checked
	// the same (a malformed element was a decode error, a short or long
	// pk an arity error), so corrupt entries still fail here rather than
	// becoming a lookup of a key that cannot exist.
	rest := pkBytes
	for range desc.PKCols {
		if len(rest) == 0 {
			return nil, false, serr.New("index entry primary key has wrong arity", "table", desc.Name, "index", idx.Name)
		}
		if rest, err = tuple.Skip(rest); err != nil {
			return nil, false, serr.Wrap(err, "op", op, "index", idx.Name)
		}
	}
	if len(rest) != 0 {
		return nil, false, serr.New("index entry primary key has wrong arity", "table", desc.Name, "index", idx.Name)
	}
	return pkBytes, inVal, nil
}
