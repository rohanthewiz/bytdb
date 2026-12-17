package bytdb

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"iter"
	"reflect"
	"slices"
	"time"

	"github.com/rohanthewiz/btypedb"
	"github.com/rohanthewiz/bytdb/interval"
	"github.com/rohanthewiz/bytdb/tuple"
	"github.com/rohanthewiz/serr"
)

// Row is one decoded table row: values in declared column order.
type Row struct {
	Desc *TableDesc
	Vals []any
}

// Col returns the value of the named column, or nil if no such column
// — including on the zero Row a lookup miss returns.
//
// Row.Desc is the engine's shared descriptor, for reading only: use
// Desc.Clone (or Engine.Table / Txn.Table, which return copies) for one
// to modify. Copying per row would put an allocation-heavy deep copy on
// every Get and scanned row.
func (r Row) Col(name string) any {
	if r.Desc == nil {
		return nil
	}
	if i := r.Desc.ColIndex(name); i >= 0 {
		return r.Vals[i]
	}
	return nil
}

// Insert stores one row, vals in declared column order. Values are
// coerced to their column types (any Go int width into an int column,
// ints into float columns); nil is allowed in non-key columns. The
// primary key must not already exist. The row and its entry in every
// secondary index commit atomically.
//
// The descriptor is resolved inside the write transaction, so an
// insert serialized after a CreateIndex maintains the new index.
//
// An error does not guarantee the row was discarded: the kv store
// makes a commit visible to new snapshots before its WAL append and
// fsync, so a failure there can leave the row readable until the
// process restarts (replay then drops it). Treat an error as
// "durability unknown," not "definitely not applied."
func (e *Engine) Insert(table string, vals ...any) error {
	if err := e.checkReentrantWrite("insert"); err != nil {
		return err
	}
	err := e.kvUpdate(context.Background(), func(tx *btypedb.Tx[string, []byte]) error {
		desc, err := e.descFromView(tx, table)
		if err != nil {
			return err
		}
		_, err = insertRow(e, tx, nil, desc, vals)
		return err
	})
	if err != nil {
		return serr.Wrap(err, "op", "insert", "table", table)
	}
	return nil
}

// InsertReturning is Insert returning the row as stored: identity
// columns filled and values coerced to their column types. It is how
// an embedded caller learns the ID an identity column drew without
// opening a transaction.
func (e *Engine) InsertReturning(table string, vals ...any) (Row, error) {
	if err := e.checkReentrantWrite("insert"); err != nil {
		return Row{}, err
	}
	var row Row
	err := e.kvUpdate(context.Background(), func(tx *btypedb.Tx[string, []byte]) error {
		desc, err := e.descFromView(tx, table)
		if err != nil {
			return err
		}
		stored, err := insertRow(e, tx, nil, desc, vals)
		if err != nil {
			return err
		}
		row = Row{Desc: desc, Vals: stored}
		return nil
	})
	if err != nil {
		return Row{}, serr.Wrap(err, "op", "insert", "table", table)
	}
	return row, nil
}

// insertRow stages one row plus its index entries in tx, returning the
// row as stored — coerced, with identity columns filled — so callers
// that must report the final values (RETURNING) get engine truth
// rather than re-deriving it. Checks run before any write, so a failed
// insert leaves the transaction clean — except identity counter draws
// and bumps, which stay: they are harmless (at worst a gap) and, in
// serialized mode, roll back with the transaction anyway if it aborts
// (in concurrent-writes mode they are engine-level and always stand).
// ids is the calling Txn's identity-counter cache, nil for a one-shot
// write (see fillIdentity).
func insertRow(e *Engine, tx *btypedb.Tx[string, []byte], ids *idCounters, desc *TableDesc, vals []any) ([]any, error) {
	// Every insert path (one-shot, Txn, SQL single and multi-row,
	// INSERT ... SELECT, ON CONFLICT's insert arm) funnels through
	// here, so this one check refuses growth for all of them — and,
	// being per row, stops a long INSERT ... SELECT part-way when the
	// heap crosses the ceiling mid-statement, not only at its start.
	if err := e.CheckMemory(); err != nil {
		return nil, err
	}
	// Refuse a read-only transaction before fillIdentity: under
	// concurrent writes an identity draw is a durable, non-transactional
	// watermark write of its own, so an insert that was always going to
	// fail at tx.Set would first burn a value and write to the log
	// (deep-look D-19).
	if !tx.Writable() {
		return nil, btypedb.ErrTxNotWritable
	}
	vals, drawn, bumps, err := fillIdentity(e, tx, ids, desc, vals)
	if err != nil {
		return nil, err
	}
	row, err := coerceRow(desc, vals)
	if err != nil {
		return nil, err
	}
	key, err := rowKeyFromRow(desc, row)
	if err != nil {
		return nil, err
	}
	val, err := encodeRowValue(desc, row)
	if err != nil {
		return nil, err
	}
	// The duplicate probes here (this one and the unique-index ones
	// below) are NOT marked as serializable reads on success: on that
	// path the probed key is itself written, so write-write validation
	// already catches any concurrent writer of it — marking would only
	// bloat bulk loads' read sets. The FAILURE path is different: the
	// insert writes nothing, the transaction stays committable, and
	// "this key is taken" is information the caller may act on (an
	// application that inserts to test existence, then deletes some
	// other row). That is a read with no covering write, so the error
	// branches mark it; without the mark two SERIALIZABLE transactions
	// could each learn of the other's row this way, delete it, and both
	// commit — write skew (deep-look D-11).
	if tx.Contains(key) {
		// An occupant under a key the engine itself drew is a lost race
		// with concurrent counter movement, not bad caller data — report
		// it as the retryable conflict it is (see drawnRaced).
		if drawnRaced(e, desc.PKCols, drawn) {
			return nil, serr.Wrap(btypedb.ErrTxConflict,
				"reason", "identity draw raced a concurrent counter reset", "table", desc.Name)
		}
		tx.MarkRead(key) // failed probe: see above
		return nil, errUniqueViolation(desc, PKConstraintName(desc.Name), true, desc.PKCols, row)
	}
	type entry struct {
		key string
		val []byte
	}
	entries := make([]entry, len(desc.Indexes))
	for i := range desc.Indexes {
		ek, ev, enforced, err := indexEntry(desc, &desc.Indexes[i], row)
		if err != nil {
			return nil, err
		}
		if enforced && tx.Contains(ek) {
			// Same reclassification as the primary-key probe above: a
			// unique index over an identity column collides the same way
			// when its draw races a counter reset.
			if drawnRaced(e, desc.Indexes[i].Cols, drawn) {
				return nil, serr.Wrap(btypedb.ErrTxConflict,
					"reason", "identity draw raced a concurrent counter reset",
					"table", desc.Name, "index", desc.Indexes[i].Name)
			}
			tx.MarkRead(ek) // failed probe: see the primary-key probe above
			return nil, errUniqueViolation(desc, desc.Indexes[i].Name, false, desc.Indexes[i].Cols, row)
		}
		entries[i] = entry{ek, ev}
	}
	// The row is valid and its keys are free: only now may an explicit
	// identity value move its counter (NP-26; see fillIdentity).
	for _, b := range bumps {
		if err := bumpIdentity(e, tx, ids, desc, b.c, b.next); err != nil {
			return nil, err
		}
	}
	for _, en := range entries {
		if err := tx.Set(en.key, en.val); err != nil {
			return nil, err
		}
	}
	if err := tx.Set(key, val); err != nil {
		return nil, err
	}
	return row, nil
}

// Update modifies the row with the given primary-key values, setting
// the named columns, and reports whether the row existed. Changing a
// key column moves the row; every affected index entry moves with it,
// with uniqueness re-checked. All checks run before any write.
func (e *Engine) Update(table string, pkVals []any, set map[string]any) (bool, error) {
	if err := e.checkReentrantWrite("update"); err != nil {
		return false, err
	}
	// An update grows the heap too: copy-on-write clones the touched
	// tree nodes, and the old version stays reachable until every
	// snapshot holding it is released. See CheckMemory.
	if err := e.CheckMemory(); err != nil {
		return false, serr.Wrap(err, "op", "update", "table", table)
	}
	updated := false
	err := e.kvUpdate(context.Background(), func(tx *btypedb.Tx[string, []byte]) error {
		desc, err := e.descFromView(tx, table)
		if err != nil {
			return err
		}
		_, updated, err = updateRow(e, tx, nil, desc, pkVals, set)
		return err
	})
	if err != nil {
		return false, serr.Wrap(err, "op", "update", "table", table)
	}
	return updated, nil
}

// updateRow stages an in-place or key-moving row update in tx,
// returning the row as stored — every SET value coerced onto the old
// row — so callers reporting the final values (RETURNING) get engine
// truth. Phase 1 computes and validates everything; phase 2 writes —
// so any error leaves the transaction unmutated. A missing row is
// (nil, false, nil), not an error. ids is as for insertRow.
func updateRow(e *Engine, tx *btypedb.Tx[string, []byte], ids *idCounters, desc *TableDesc, pkVals []any, set map[string]any) ([]any, bool, error) {
	// Refused up front, as insertRow does: under concurrent writes the
	// identity bump below is a durable engine write of its own, so a
	// read-only Update used to advance the counter before failing at
	// tx.Set — and on a missing row it reported (false, nil) instead of
	// the read-only error (NP-26).
	if !tx.Writable() {
		return nil, false, btypedb.ErrTxNotWritable
	}
	oldKey, err := fullPKKey(desc, pkVals)
	if err != nil {
		return nil, false, err
	}
	// Marked for serializable validation on both outcomes: a hit
	// derives every new value from this row's contents, and a miss IS
	// the statement's result — a row inserted here concurrently must
	// conflict, not silently escape the update. (The newKey and
	// unique-probe reads below stay unmarked when they pass: each is
	// written on every committing path, so write-write validation
	// covers them. When they FAIL nothing is written and the
	// transaction stays committable, so they are marked then — the same
	// reasoning as insertRow's probes, deep-look D-11.)
	tx.MarkRead(oldKey)
	oldVal, ok := tx.Get(oldKey)
	if !ok {
		return nil, false, nil
	}
	oldRow, err := decodeRow(desc, oldKey, oldVal)
	if err != nil {
		return nil, false, err
	}

	// newVals is the row as SET leaves it. Index maintenance below
	// builds each changed index's old entry from oldRow.Vals, so with
	// secondary indexes the old row must survive the SETs. Without any,
	// nothing reads it again, and decodeRow's slice is this call's own,
	// so the SETs write straight into it: a row slice less per update
	// (NP-41).
	hasIdx := len(desc.Indexes) > 0
	newVals := oldRow.Vals
	if hasIdx {
		newVals = slices.Clone(oldRow.Vals)
	}
	// touched marks the columns SET names, so index maintenance below can
	// skip every index none of them is in (when the key is unchanged). A
	// bit set, allocation-free up to 64 columns (NP-41).
	var touched colSet
	if hasIdx {
		touched = newColSet(len(desc.Columns))
	}
	var nulled []int // SET columns that became NULL, checked below
	for col, v := range set {
		ord := desc.ColIndex(col)
		if ord < 0 {
			return nil, false, errNoSuchColumn(desc.Name, col)
		}
		if hasIdx {
			touched.add(ord)
		}
		cv, err := coerceColumn(v, &desc.Columns[ord])
		if err != nil {
			return nil, false, serr.Wrap(err, "table", desc.Name, "column", col)
		}
		if cv == nil {
			nulled = append(nulled, ord)
		}
		newVals[ord] = cv
	}
	// NULL checks come after every SET value is in, as in coerceRow, so
	// the error names the first offending column in column order (set is
	// a map, whose order would otherwise pick one at random) and its
	// DETAIL shows the whole new row.
	slices.Sort(nulled)
	for _, ord := range nulled {
		// Identity implies NOT NULL, and so does the key.
		if c := &desc.Columns[ord]; desc.isPK(ord) || c.NotNull || c.Identity {
			return nil, false, notNullErr(desc, c.Name, newVals)
		}
	}
	newKey, err := rowKeyFromRow(desc, newVals)
	if err != nil {
		return nil, false, err
	}
	newVal, err := encodeRowValue(desc, newVals)
	if err != nil {
		return nil, false, err
	}
	if newKey != oldKey && tx.Contains(newKey) {
		tx.MarkRead(newKey) // failed probe: see above
		return nil, false, errUniqueViolation(desc, PKConstraintName(desc.Name), true, desc.PKCols, newVals)
	}
	// Index entries that change: compute and uniqueness-check them all
	// before writing anything. An occupant of a changed unique key must
	// be another row — this row's own entry has the unchanged key.
	type move struct {
		oldKey, newKey string
		newVal         []byte
	}
	var moves []move
	samePK := newKey == oldKey
	for i := range desc.Indexes {
		idx := &desc.Indexes[i]
		// An entry is built from the index's columns and the primary
		// key; with the key unchanged and none of its columns in SET it
		// is the old entry exactly. Computing both entries anyway cost
		// two key encodings per index per row: 55 allocations and
		// 2052 ns for an UPDATE of an unindexed column on a table with
		// two indexes, against 31 and 1448 with none (deep-look D-45).
		if samePK && !touched.hasAny(idx.Cols) {
			continue
		}
		ok, ov, _, err := indexEntry(desc, idx, oldRow.Vals)
		if err != nil {
			return nil, false, err
		}
		nk, nv, enforced, err := indexEntry(desc, idx, newVals)
		if err != nil {
			return nil, false, err
		}
		if ok == nk && bytes.Equal(ov, nv) {
			continue
		}
		if enforced && nk != ok && tx.Contains(nk) {
			tx.MarkRead(nk) // failed probe: see above
			return nil, false, errUniqueViolation(desc, idx.Name, false, idx.Cols, newVals)
		}
		moves = append(moves, move{ok, nk, nv})
	}

	// Every check has passed. An identity column set to an explicit
	// value bumps its counter past it, exactly as an explicit value on
	// insert does (fillIdentity) — the documented rule that later draws
	// cannot collide with a value already in the table. Without it,
	// UPDATE t SET id = 3 left the counter at 2 and the next two draws
	// collided (deep-look D-19). Postgres does not bump here; bytdb's
	// identity contract is the stricter one and update now honors it.
	if err := bumpIdentityOnUpdate(e, tx, ids, desc, set, newVals); err != nil {
		return nil, false, err
	}

	for _, m := range moves {
		if _, err := tx.Delete(m.oldKey); err != nil {
			return nil, false, err
		}
		if err := tx.Set(m.newKey, m.newVal); err != nil {
			return nil, false, err
		}
	}
	if newKey != oldKey {
		if _, err := tx.Delete(oldKey); err != nil {
			return nil, false, err
		}
	}
	if err := tx.Set(newKey, newVal); err != nil {
		return nil, false, err
	}
	return newVals, true, nil
}

// colSet is a set of column ordinals: a bit set for tables of up to 64
// columns, so building one allocates nothing, and a bool slice for
// wider ones. The zero value is an empty set for a narrow table.
type colSet struct {
	bits uint64
	wide []bool // non-nil for a table over 64 columns
}

// newColSet returns an empty set for a table of n columns.
func newColSet(n int) colSet {
	if n > 64 {
		return colSet{wide: make([]bool, n)}
	}
	return colSet{}
}

func (s *colSet) add(ord int) {
	if s.wide != nil {
		s.wide[ord] = true
		return
	}
	s.bits |= 1 << uint(ord)
}

// hasAny reports whether any of ords is in the set.
func (s *colSet) hasAny(ords []int) bool {
	for _, ord := range ords {
		if s.wide != nil {
			if s.wide[ord] {
				return true
			}
		} else if s.bits&(1<<uint(ord)) != 0 {
			return true
		}
	}
	return false
}

// Get returns the row with the given primary-key values. Descriptor
// and row come from one snapshot, so the decode always matches the
// schema the row was stored under (as of that snapshot).
//
// Each call opens its own storage snapshot. Since btypedb v0.11.0,
// read-only transactions begun while nothing has committed share one
// snapshot, so opening and releasing it is a reference-count update
// with no lock and no copy, and one-shot Gets from many goroutines
// scale with cores (deep-look D-46, N-046). A ReadTxn around a loop of
// Txn.Get is still cheaper per row — it resolves the descriptor once
// rather than per call — at the price of one snapshot for the whole
// loop.
func (e *Engine) Get(table string, pkVals ...any) (Row, bool, error) {
	var row Row
	found := false
	err := e.kv.View(func(tx *btypedb.Tx[string, []byte]) error {
		desc, err := e.descFromView(tx, table)
		if err != nil {
			return err
		}
		key, err := fullPKKey(desc, pkVals)
		if err != nil {
			return err
		}
		val, ok := tx.Get(key)
		if !ok {
			return nil
		}
		row, err = decodeRow(desc, key, val)
		found = err == nil
		return err
	})
	return row, found, err
}

// Delete removes the row with the given primary-key values — and its
// secondary-index entries, atomically — reporting whether it existed.
func (e *Engine) Delete(table string, pkVals ...any) (bool, error) {
	if err := e.checkReentrantWrite("delete"); err != nil {
		return false, err
	}
	existed := false
	err := e.kvUpdate(context.Background(), func(tx *btypedb.Tx[string, []byte]) error {
		desc, err := e.descFromView(tx, table)
		if err != nil {
			return err
		}
		existed, err = deleteRow(tx, desc, pkVals)
		return err
	})
	if err != nil {
		return false, serr.Wrap(err, "op", "delete", "table", table)
	}
	return existed, nil
}

// deleteRow stages the removal of one row and its index entries in tx.
func deleteRow(tx *btypedb.Tx[string, []byte], desc *TableDesc, pkVals []any) (bool, error) {
	// A read-only Delete of a missing row reported (false, nil); it is
	// the read-only error whatever the row's state (NP-26).
	if !tx.Writable() {
		return false, btypedb.ErrTxNotWritable
	}
	key, err := fullPKKey(desc, pkVals)
	if err != nil {
		return false, err
	}
	// Marked for the miss outcome (serializable mode): "nothing to
	// delete" is a decision a concurrent insert of this key must
	// invalidate. The hit outcome deletes the key, which write-write
	// validation covers on its own.
	tx.MarkRead(key)
	val, ok := tx.Get(key)
	if !ok {
		return false, nil
	}
	if len(desc.Indexes) > 0 {
		row, err := decodeRow(desc, key, val)
		if err != nil {
			return false, err
		}
		for i := range desc.Indexes {
			ek, _, _, err := indexEntry(desc, &desc.Indexes[i], row.Vals)
			if err != nil {
				return false, err
			}
			if _, err := tx.Delete(ek); err != nil {
				return false, err
			}
		}
	}
	return tx.Delete(key)
}

// Scan iterates every row of the table in primary-key order. A decode
// failure is yielded once as the error and ends the sequence.
func (e *Engine) Scan(table string) iter.Seq2[Row, error] {
	return e.ScanRange(table, nil, nil)
}

// ScanRange iterates rows with fromPK <= pk < toPK in primary-key
// order. Bounds may be partial prefixes of a composite key (e.g. just
// the first key column); a nil bound is unbounded on that side. The
// scan runs on a consistent snapshot, descriptor included.
func (e *Engine) ScanRange(table string, fromPK, toPK []any) iter.Seq2[Row, error] {
	return func(yield func(Row, error) bool) {
		t, err := e.readSnapshot()
		if err != nil {
			yield(Row{}, serr.Wrap(err, "op", "begin scan"))
			return
		}
		defer t.Rollback()
		desc, err := t.desc(table)
		if err != nil {
			yield(Row{}, err)
			return
		}
		scanRows(t.tx, desc, fromPK, toPK, false, nil, nil)(yield)
	}
}

// scanRows iterates a table's rows from any kv view. need is the column
// mask (nil decodes every column); buf, when non-nil, is the slice every
// row is decoded into (ScanOptions.ReuseVals), so each yielded Row's
// Vals is lent for the yield only. nil gives every row its own slice.
func scanRows(v kvView, desc *TableDesc, fromPK, toPK []any, toIncl bool, need []bool, buf []any) iter.Seq2[Row, error] {
	return func(yield func(Row, error) bool) {
		prefix := tablePrefix(desc.ID)
		start := string(prefix)
		end := string(tuple.PrefixEnd(prefix))
		var err error
		if fromPK != nil {
			if start, err = boundKey(desc, prefix, fromPK); err != nil {
				yield(Row{}, err)
				return
			}
		}
		if toPK != nil {
			if end, err = boundKey(desc, prefix, toPK); err != nil {
				yield(Row{}, err)
				return
			}
			if toIncl { // include toPK's whole prefix group (NP-27)
				end = string(tuple.PrefixEnd([]byte(end)))
			}
		}
		// The whole [start, end) claim is marked even if the consumer
		// stops early (LIMIT): the kv layer cannot see where iteration
		// stopped, and over-claiming is merely conservative — a spurious
		// conflict, never a missed one (serializable mode only).
		markReadRange(v, start, end)
		for k, val := range v.Ascend(start) {
			if k >= end {
				return
			}
			row, err := decodeRowInto(desc, k, val, need, buf)
			if !yield(row, err) || err != nil {
				return
			}
		}
	}
}

// ScanRangeRev iterates rows with fromPK <= pk < toPK in descending
// primary-key order — ScanRange read backward. toIncl closes the upper
// bound instead: rows whose leading key columns equal toPK (the whole
// toPK prefix group) are included — a region a partial-prefix exclusive
// bound cannot express, and the natural upper edge when reversing a
// scan pinned by column equality.
func (e *Engine) ScanRangeRev(table string, fromPK, toPK []any, toIncl bool) iter.Seq2[Row, error] {
	return func(yield func(Row, error) bool) {
		t, err := e.readSnapshot()
		if err != nil {
			yield(Row{}, serr.Wrap(err, "op", "begin scan"))
			return
		}
		defer t.Rollback()
		desc, err := t.desc(table)
		if err != nil {
			yield(Row{}, err)
			return
		}
		scanRowsRev(t.tx, desc, fromPK, toPK, toIncl, nil, nil)(yield)
	}
}

// scanRowsRev iterates a table's rows in descending primary-key order,
// mirroring scanRows. Descend starts at the last key <= the exclusive
// upper bound: the first yield lands at or past it, so keys >= end are
// skipped, and the walk stops once it drops below the inclusive lower
// bound. toIncl widens the upper bound to the end of toPK's prefix
// group (every key with that prefix sorts below its PrefixEnd). need
// and buf are scanRows's.
func scanRowsRev(v kvView, desc *TableDesc, fromPK, toPK []any, toIncl bool, need []bool, buf []any) iter.Seq2[Row, error] {
	return func(yield func(Row, error) bool) {
		prefix := tablePrefix(desc.ID)
		start := string(prefix)
		end := string(tuple.PrefixEnd(prefix))
		var err error
		if fromPK != nil {
			if start, err = boundKey(desc, prefix, fromPK); err != nil {
				yield(Row{}, err)
				return
			}
		}
		if toPK != nil {
			if end, err = boundKey(desc, prefix, toPK); err != nil {
				yield(Row{}, err)
				return
			}
			if toIncl {
				end = string(tuple.PrefixEnd([]byte(end)))
			}
		}
		// See scanRows on why the full claim is marked (serializable).
		markReadRange(v, start, end)
		for k, val := range v.Descend(end) {
			if k >= end {
				continue
			}
			if k < start {
				return
			}
			row, err := decodeRowInto(desc, k, val, need, buf)
			if !yield(row, err) || err != nil {
				return
			}
		}
	}
}

// --- row/key plumbing ---

// coerceRow validates arity and coerces every value to its column
// type, rejecting nil in primary-key and NOT NULL columns.
//
// Every value is coerced before any is checked for NULL, the order
// Postgres follows (the whole new row is formed, then ExecConstraints
// checks NOT NULL column by column): a bad value anywhere in the row
// is reported before a missing one, and a NOT NULL violation's DETAIL
// can show the whole row (N-073).
func coerceRow(desc *TableDesc, vals []any) ([]any, error) {
	if len(vals) != len(desc.Columns) {
		return nil, serr.New("wrong number of values",
			"table", desc.Name, "want", fmt.Sprint(len(desc.Columns)), "got", fmt.Sprint(len(vals)))
	}
	out := make([]any, len(vals))
	for i, v := range vals {
		c := &desc.Columns[i]
		cv, err := coerceColumn(v, c)
		if err != nil {
			return nil, serr.Wrap(err, "table", desc.Name, "column", c.Name)
		}
		out[i] = cv
	}
	for i, cv := range out {
		// Identity implies NOT NULL (insert never gets here with one:
		// fillIdentity already drew the value), and so does the key.
		if c := &desc.Columns[i]; cv == nil && (desc.isPK(i) || c.NotNull || c.Identity) {
			return nil, notNullErr(desc, c.Name, out)
		}
	}
	return out, nil
}

// CoerceValues coerces a full-width row the way an insert or update
// would store it — column type, VARCHAR(n) length, numeric(p, s)
// rounding, integer width, interval modifiers — without the NOT NULL
// checks (a NULL identity column is a draw still to come) and without
// writing anything. The SQL layer judges CHECK constraints and probes
// ON CONFLICT arbiters on these values, so 1.004 into numeric(5,2) is
// judged as the 1.00 it becomes and upper('abc') into citext probes as
// citext (neon-relia-perf NP-23). It returns a new slice; vals is not
// modified. Coercing an already-coerced value is a no-op, so the write
// that follows coerces the same row to the same result.
func CoerceValues(desc *TableDesc, vals []any) ([]any, error) {
	if len(vals) != len(desc.Columns) {
		return nil, serr.New("wrong number of values",
			"table", desc.Name, "want", fmt.Sprint(len(desc.Columns)), "got", fmt.Sprint(len(vals)))
	}
	out := make([]any, len(vals))
	for i, v := range vals {
		c := &desc.Columns[i]
		cv, err := coerceColumn(v, c)
		if err != nil {
			return nil, serr.Wrap(err, "table", desc.Name, "column", c.Name)
		}
		out[i] = cv
	}
	return out, nil
}

// enforceMaxLen applies a string column's VARCHAR(n) character limit
// to an already-coerced value, with Postgres semantics: overflow is an
// error (SQLSTATE 22001's wording), except overflow that is entirely
// spaces, which truncates silently — the one concession the SQL
// standard makes, because trailing pad spaces are considered
// insignificant. The limit counts characters, not bytes, as Postgres
// does, so multi-byte text is not short-changed.
func enforceMaxLen(v any, c *Column) (any, error) {
	if c.Type == TBit || c.Type == TVarBit {
		// bit(n) takes exactly n bits, bit varying(n) at most n; neither
		// truncates on assignment (only an explicit cast does).
		if s, ok := v.(string); ok {
			if err := CheckBitsLen(s, BitColumnLen(c), c.Type == TVarBit); err != nil {
				return nil, err
			}
		}
		return v, nil
	}
	if c.MaxLen <= 0 || c.Type != TString {
		return v, nil
	}
	s, ok := v.(string)
	if !ok { // NULL, or a non-string headed for a type error elsewhere
		return v, nil
	}
	// Fast path: a byte count within the limit bounds the rune count.
	if len(s) <= c.MaxLen {
		return v, nil
	}
	runes := []rune(s)
	if len(runes) <= c.MaxLen {
		return v, nil
	}
	for _, r := range runes[c.MaxLen:] {
		if r != ' ' {
			return nil, serr.New(fmt.Sprintf(
				"value too long for type character varying(%d)", c.MaxLen))
		}
	}
	return string(runes[:c.MaxLen]), nil
}

// notNullErr is the NOT NULL violation, worded as Postgres words it
// and matching ErrNotNull, with the new row as its DETAIL ("Failing row
// contains (2, null)", N-073). A primary-key column reports the same
// way: Postgres's key columns are NOT NULL columns.
func notNullErr(desc *TableDesc, col string, row []any) error {
	return KindErr(1, `null value in column "`+col+`" of relation "`+
		desc.Name+`" violates not-null constraint`, []error{ErrNotNull},
		"detail", FailingRowDetail(desc, row), "table", desc.Name, "column", col)
}

// coerce maps v onto the canonical Go type for a column type.
//
// When v already holds the canonical type it is returned as is — the
// same interface value, not the typed variable a type switch extracted
// (NP-38). Returning the typed variable boxed it again: a fresh heap
// allocation for any int64 above 255, every string, []byte, Interval
// and Decimal, on every key lookup (coercePK), scan bound, and written
// column. That was 3.5–5% of all allocations in the point-read, join,
// indexed-insert and wire benchmarks. A case that converts (int32 ->
// int64, text -> timestamp, ...) still returns the new value.
func coerce(v any, t ColType) (any, error) {
	if v == nil {
		return nil, nil
	}
	switch t {
	case TBool:
		if _, ok := v.(bool); ok {
			return v, nil
		}
		// An integer 0 or 1 also fills a bool column, the same rule as
		// database/sql's driver.Bool converter. This exists for sources
		// that have no boolean type: SQLite returns a BOOLEAN column as
		// int64 0/1, so a table copied from SQLite (dbc's s.Copy) arrives
		// as integers. The TInt arm normalizes every integer kind to int64,
		// so the accepted kinds stay in one list. Any other integer is an
		// error rather than C-style truthiness, because 2 or -1 in a bool
		// column usually means the wrong column. One side effect: a SQL
		// literal (INSERT ... VALUES (1)) is accepted too, where Postgres
		// would refuse it (no implicit int-to-boolean cast). Bound
		// parameters and literals reach this point looking the same, so
		// the lenient rule covers both.
		if n, err := coerce(v, TInt); err == nil {
			switch n.(int64) {
			case 0:
				return false, nil
			case 1:
				return true, nil
			}
			return nil, serr.New("integer for a bool column must be 0 or 1",
				"value", fmt.Sprint(n))
		}
	case TInt:
		switch n := v.(type) {
		case int:
			return int64(n), nil
		case int8:
			return int64(n), nil
		case int16:
			return int64(n), nil
		case int32:
			return int64(n), nil
		case int64:
			return v, nil
		case uint8:
			return int64(n), nil
		case uint16:
			return int64(n), nil
		case uint32:
			return int64(n), nil
		}
	case TFloat:
		switch n := v.(type) {
		case float64:
			return v, nil
		case Decimal:
			// Postgres's assignment cast numeric -> float8: the nearest
			// float. Decimal literals are numeric (N-048), so this is
			// how `insert into t (f) values (1.5)` reaches a float column.
			return n.Float64(), nil
		case float32:
			return float64(n), nil
		case int:
			return float64(n), nil
		case int64:
			return float64(n), nil
		}
	case TString:
		if _, ok := v.(string); ok {
			return v, nil
		}
	case TBytes:
		if _, ok := v.([]byte); ok {
			return v, nil
		}
	case TTimestamp, TTimestampNTZ:
		// int64 is the canonical form (micros since the Unix epoch);
		// time.Time is accepted so embedded Go callers and wire drivers
		// can bind naturally, and text parses for the SQL literal path.
		//
		// A time.Time is an instant, so a timestamp without time zone
		// takes its UTC clock (N-124): the timestamptz -> timestamp
		// assignment cast under a UTC session, the same rule a date
		// column follows (its UTC day). Row.Time hands the value back in
		// UTC, so it round-trips. Text keeps its written clock there
		// (ParseTimestampNTZ ignores a zone, as Postgres does).
		switch x := v.(type) {
		case int64:
			return v, nil
		case time.Time:
			return x.UnixMicro(), nil
		case string:
			return ParseTimestampKind(x, t)
		}
	case TDate:
		switch x := v.(type) {
		case int64:
			return v, nil
		case time.Time:
			u := x.UTC()
			// Truncate to the UTC day; floor for pre-1970 instants, where
			// plain division would round toward the epoch.
			day := time.Date(u.Year(), u.Month(), u.Day(), 0, 0, 0, 0, time.UTC).Unix() / 86400
			return day, nil
		case string:
			return ParseDate(x)
		}
	case TUUID:
		switch x := v.(type) {
		case []byte:
			if len(x) == 16 {
				return v, nil
			}
			return nil, serr.New("uuid value must be 16 bytes", "got", fmt.Sprint(len(x)))
		case [16]byte:
			return x[:], nil
		case string:
			return ParseUUID(x)
		}
	case TTextArray:
		// Canonicalizing on every write is what makes '=' meaningful on
		// array columns: the stored text is the one spelling of the
		// value (see types.go). []string is the natural shape for
		// embedded Go callers; a string is the SQL/wire literal.
		switch x := v.(type) {
		case string:
			return CanonTextArray(x)
		case []string:
			elems := make([]any, len(x))
			for i, s := range x {
				elems[i] = s
			}
			return FormatTextArray(elems), nil
		}
	case TJSONB:
		// Same canonicalize-on-write contract as TTextArray. []byte is
		// json.RawMessage's underlying type, the natural shape for
		// embedded Go callers holding marshaled JSON. A JSONB is
		// canonicalized too: one the SQL layer made already is (the
		// rewrite is then the identity), but a Go caller can wrap any
		// text in the type, and the key form (JSONB.Key) assumes the
		// canonical one.
		if text, ok := jsonbInputText(v); ok {
			canon, err := CanonJSONB(text)
			if err != nil {
				return nil, err
			}
			return JSONB(canon), nil
		}
	case TNumeric:
		// The typmod (numeric(p, s)) is applied after coercion, by
		// enforceTypmod, with the column in hand.
		if _, ok := v.(Decimal); ok {
			return v, nil // already canonical: keep the caller's box
		}
		d, ok, err := coerceNumeric(v)
		if err != nil {
			return nil, err
		}
		if ok {
			return d, nil
		}
	case TBit, TVarBit:
		// The stored form is one '0'/'1' per bit; text input is bit_in's
		// (binary, or x-prefixed hex). The length is enforced with the
		// column in hand (enforceMaxLen).
		switch x := v.(type) {
		case string:
			return ParseBits(x)
		case []byte:
			return ParseBits(string(x))
		}
	case TCIText:
		switch x := v.(type) {
		case CIText:
			return v, nil
		case string:
			return CIText(x), nil
		case []byte:
			return CIText(x), nil
		}
	case TMoney:
		// The Go API's money value is cents (see money.go): a Go integer
		// is cents, a Decimal is currency units, text is money text. A
		// float has no money meaning that survives rounding (Postgres
		// has no float8-to-money cast either), so it is refused.
		switch x := v.(type) {
		case int64:
			return v, nil
		case Decimal:
			return MoneyFromDecimal(x)
		case string:
			return ParseMoney(x)
		case []byte:
			return ParseMoney(string(x))
		}
	case TInterval:
		// time.Duration is matched here, before NormalizeValue would
		// reduce it to a bare int64 (which no interval reads as: an
		// integer could be any unit, so it is refused, as Postgres has
		// no integer-to-interval cast).
		switch x := v.(type) {
		case Interval:
			return v, nil
		case time.Duration:
			return interval.FromMicros(x.Microseconds()), nil
		case string:
			return ParseInterval(x)
		case []byte:
			return ParseInterval(string(x))
		}
	}
	// The value is not one of the shapes above as is. A named type
	// (type UserID int64), a pointer, a driver.Valuer, an unsigned or
	// narrow integer reduces to one by NormalizeValue; retry with that.
	// Reaching here only on a mismatch keeps reflection off the common
	// path (deep-look D-56).
	nv, nerr := NormalizeValue(v)
	switch {
	case nerr == nil && reflect.TypeOf(nv) != reflect.TypeOf(v):
		return coerce(nv, t)
	case nerr != nil && !errors.Is(nerr, ErrUnsupportedValue):
		return nil, nerr // a Valuer's error, an unsigned overflow
	}
	return nil, serr.New("value does not fit column type",
		"type", string(t), "value_type", fmt.Sprintf("%T", v))
}

// jsonbInputText is the JSON text of a value written to a jsonb column,
// for the shapes taken as is: a JSONB, a string, a []byte.
func jsonbInputText(v any) (string, bool) {
	switch x := v.(type) {
	case JSONB:
		return string(x), true
	case string:
		return x, true
	case []byte:
		return string(x), true
	}
	return "", false
}

// pkValues extracts the key columns from a full coerced row, in key
// order.
func pkValues(desc *TableDesc, row []any) []any {
	pk := make([]any, len(desc.PKCols))
	for i, ord := range desc.PKCols {
		pk[i] = row[ord]
	}
	return pk
}

// fullPKKey coerces user-supplied PK values and builds the row key.
// All key columns are required (unlike scan bounds, which may be
// partial).
//
// Each value is coerced and encoded straight into a stack buffer
// (NP-38), so the key string is the call's only allocation: the old
// path collected the coerced values into a []any (coercePK) and handed
// them to rowKey, an extra slice per Get, Update and Delete.
func fullPKKey(desc *TableDesc, pkVals []any) (string, error) {
	if len(pkVals) != len(desc.PKCols) {
		return "", serr.New("wrong number of primary key values",
			"table", desc.Name, "want", fmt.Sprint(len(desc.PKCols)), "got", fmt.Sprint(len(pkVals)))
	}
	var kb [keyBufCap]byte
	buf := appendIndexPrefix(kb[:0], desc.ID, primaryIndexID)
	for i, v := range pkVals {
		cv, err := coercePKValue(desc, i, v)
		if err != nil {
			return "", err
		}
		if buf, err = tuple.Append(buf, cv); err != nil {
			return "", serr.Wrap(err, "op", "encode primary key")
		}
	}
	return string(buf), nil
}

// rowKeyFromRow builds a row's primary-index key from the full coerced
// row, encoding the key columns in place: rowKey(desc, pkValues(desc,
// row)) without the intermediate []any, and in a stack buffer, so the
// key string is the only allocation (NP-38). Every insert and update
// builds one.
func rowKeyFromRow(desc *TableDesc, row []any) (string, error) {
	var kb [keyBufCap]byte
	buf := appendIndexPrefix(kb[:0], desc.ID, primaryIndexID)
	var err error
	for _, ord := range desc.PKCols {
		if buf, err = tuple.Append(buf, row[ord]); err != nil {
			return "", serr.Wrap(err, "op", "encode primary key")
		}
	}
	return string(buf), nil
}

// boundKey encodes a possibly-partial PK tuple as a scan bound.
func boundKey(desc *TableDesc, prefix []byte, pkVals []any) (string, error) {
	if len(pkVals) > len(desc.PKCols) {
		return "", serr.New("too many primary key values in scan bound", "table", desc.Name)
	}
	coerced, err := coercePK(desc, pkVals)
	if err != nil {
		return "", err
	}
	buf, err := tuple.Append(prefix, coerced...)
	if err != nil {
		return "", serr.Wrap(err, "op", "encode scan bound")
	}
	return string(buf), nil
}

func coercePK(desc *TableDesc, pkVals []any) ([]any, error) {
	out := make([]any, len(pkVals))
	for i, v := range pkVals {
		cv, err := coercePKValue(desc, i, v)
		if err != nil {
			return nil, err
		}
		out[i] = cv
	}
	return out, nil
}

// coercePKValue coerces v for the i'th primary-key column, which may
// not be NULL. coercePK and fullPKKey share it, so a key built either
// way is checked the same way.
func coercePKValue(desc *TableDesc, i int, v any) (any, error) {
	c := &desc.Columns[desc.PKCols[i]]
	cv, err := coerce(v, c.Type)
	if err != nil {
		return nil, serr.Wrap(err, "table", desc.Name, "column", c.Name)
	}
	if cv == nil {
		return nil, serr.New("primary key value may not be NULL",
			"table", desc.Name, "column", c.Name)
	}
	return cv, nil
}

// encodeRowValue encodes the non-key columns as the row's stored
// value: a sparse sequence of (column ID, value) pairs, NULL columns
// omitted. Key columns live in the key alone. Tagging by stable ID —
// not position — is what lets AddColumn and DropColumn leave rows
// untouched.
//
// The value is built in a stack scratch buffer and copied out once at
// its exact length (NP-38). The kv store keeps the returned slice as
// the row's value for as long as the row lives, so its capacity is
// memory held per row: growing from empty took three or four
// reallocations for a typical row and left up to half the final
// buffer unused, and pre-sizing from a guess would trade those
// reallocations for permanent slack. Copying out costs one allocation
// of exactly the bytes needed. A row too wide for the scratch buffer
// grows on the heap first and is still copied out: returning the grown
// buffer directly would make the compiler move the scratch array to the
// heap on every call (escape analysis cannot tell the two cases apart),
// and the copy drops the growth slack from the stored value anyway.
func encodeRowValue(desc *TableDesc, row []any) ([]byte, error) {
	var scratch [rowValueScratch]byte
	buf := scratch[:0]
	var err error
	for i := range desc.Columns {
		// Key columns live in the key, except key-lossy ones (keyLossy):
		// a key collapses a decimal's display scale (1.50 and 1.5 are one
		// key) and an interval's fields ('1 mon' and '30 days' are one
		// key), so the row value carries the value as written too, and
		// decodeRow, which reads the value after the key, lets it win.
		if row[i] == nil || (desc.isPK(i) && !keyLossy(desc.Columns[i].Type)) {
			continue
		}
		// The column ID tag is an int element: AppendInt writes it
		// without boxing the ID into an interface.
		buf = tuple.AppendInt(buf, int64(desc.Columns[i].ID))
		// AppendValue, not Append: a stored float keeps -0's sign
		// (deep-look D-36); only keys collapse it.
		if buf, err = tuple.AppendValue(buf, row[i]); err != nil {
			return nil, serr.Wrap(err, "op", "encode row value", "column", desc.Columns[i].Name)
		}
	}
	// Non-nil even when empty: the stored value of a row whose every
	// non-key column is NULL is an empty slice, as it always was.
	return append(make([]byte, 0, len(buf)), buf...), nil
}

// rowValueScratch sizes encodeRowValue's stack buffer: room for a dozen
// short columns (an int column's ID tag and value are 18 bytes), so the
// common row is encoded without touching the heap until the final copy.
const rowValueScratch = 256

// decodeRow reassembles a full row from its key and value: key columns
// from the key tuple, the rest from the value's (column ID, value)
// pairs. Columns absent from the value read as NULL (never written, or
// added after the row was); pairs with unknown IDs are skipped (their
// column was dropped).
func decodeRow(desc *TableDesc, key string, val []byte) (Row, error) {
	return decodeRowCols(desc, key, val, nil)
}

// decodeRowCols is decodeRow that leaves a column nil unless need[ord]
// is set (need nil decodes every column). The mask covers key columns
// too (NP-38): a scan that never reads the key — SELECT sum(amount) —
// no longer pays a decode and, for most key types, an allocation per
// row for a value nobody looks at. Key columns used to be decoded
// whatever the mask said; Txn.ScanWith keeps that contract for its
// callers by marking them needed unless ScanOptions.MaskKey is set.
// Masked key columns are still walked (tuple.Skip), so the key's
// arity is checked exactly as before.
//
// Values are decoded element by element straight into the row (deep-
// look D-39). The old path decoded the key and the value into
// intermediate []any slices first — growing each geometrically, boxing
// every column tag — and built every string twice; decoding was 77% of
// an aggregate scan's time. Skipped columns cost a pass over their bytes
// and no allocation (tuple.Skip).
//
//	key:    <table id><index id><pk col 1>...<pk col k>
//	value:  <col id><value> <col id><value> ...      (NULL columns omitted)
//
// Decoding is typeless — each element's tag says what it is — with one
// exception: jsonb shares the string tag (see tuple's tagString, N-099),
// so a jsonb column's elements decode through tuple.DecodeOneJSONB,
// which yields a JSONB. The column-type check is a short string compare
// per value read.
//
// Per row, the fixed costs are now the row slice and nothing else
// (NP-38): the (table id, index id) header is stepped over by length
// rather than decoded; the key is walked in a stack copy rather than a
// []byte(key) conversion, which heap-allocates for keys over 32 bytes
// (a text or uuid key); and each column ID tag is read with
// tuple.DecodeInt rather than DecodeOne, whose interface result boxed
// every ID above 255.
func decodeRowCols(desc *TableDesc, key string, val []byte, need []bool) (Row, error) {
	return decodeRowInto(desc, key, val, need, nil)
}

// decodeRowInto is decodeRowCols decoding into dst instead of a fresh
// slice, when dst is non-nil and has exactly one slot per column; any
// other dst (nil included) gets a fresh slice, as decodeRowCols does.
// It is what a ScanOptions.ReuseVals scan decodes with (NP-39): the
// row slice was the one allocation left per row once masking took the
// rest (NP-38), a third of an aggregate scan's allocations.
//
// dst is cleared first. Every slot is written or left nil by the
// decode below — a column absent from the value is NULL, a masked one
// nil — so a slot must not carry the previous row's value into this
// one. The values themselves are never reused: each decoded string,
// byte string or boxed number is a fresh allocation exactly as before,
// so a consumer that keeps a value read from a lent row keeps it
// safely; only the slice is shared from row to row.
func decodeRowInto(desc *TableDesc, key string, val []byte, need []bool, dst []any) (Row, error) {
	// Every caller hands over a key it found under, or built from,
	// tablePrefix(desc.ID), so its first indexPrefixLen bytes are that
	// prefix; the length check only stops a foreign key from panicking.
	if len(key) < indexPrefixLen {
		return Row{}, serr.New("row key is shorter than its prefix", "table", desc.Name)
	}
	// The decoders return only sub-slices of their input (strings and
	// byte strings are copied out), so the copy never escapes and the
	// buffer stays on the stack unless the key outgrows it.
	var keyBuf [2 * keyBufCap]byte
	return decodeRowPKInto(desc, append(keyBuf[:0], key[indexPrefixLen:]...), val, need, dst)
}

// decodeRowPKInto is decodeRowInto for a caller that holds the row
// key's primary-key bytes already (the key past its indexPrefixLen
// prefix), as a byte slice: rowFromIndexEntry builds the row key in a
// stack buffer to fetch the row, and decodes the pk from that buffer
// without a string round trip. kb is only read, never kept.
func decodeRowPKInto(desc *TableDesc, kb []byte, val []byte, need []bool, dst []any) (Row, error) {
	vals := dst
	if vals == nil || len(vals) != len(desc.Columns) {
		vals = make([]any, len(desc.Columns))
	} else {
		clear(vals)
	}
	var err error
	for _, ord := range desc.PKCols {
		if len(kb) == 0 {
			return Row{}, serr.New("row key has wrong arity", "table", desc.Name)
		}
		switch {
		case need != nil && !need[ord]:
			kb, err = tuple.Skip(kb) // masked: walk past it, build nothing
		case desc.Columns[ord].Type == TJSONB:
			vals[ord], kb, err = tuple.DecodeOneJSONB(kb, false)
		default:
			vals[ord], kb, err = tuple.DecodeOne(kb, false)
		}
		if err != nil {
			return Row{}, serr.Wrap(err, "op", "decode row key", "table", desc.Name)
		}
	}
	if len(kb) != 0 {
		return Row{}, serr.New("row key has wrong arity", "table", desc.Name)
	}
	for len(val) > 0 {
		var id int64
		if id, val, err = tuple.DecodeInt(val); err != nil {
			// A tag that is not an int (or not an element at all) is
			// corruption: every stored column is preceded by its ID.
			return Row{}, serr.Wrap(err, "op", "decode row value column tag", "table", desc.Name)
		}
		if len(val) == 0 {
			return Row{}, serr.New("row value has dangling column tag", "table", desc.Name)
		}
		ord := desc.colOrdinalByID(uint32(id))
		if ord < 0 || (need != nil && !need[ord]) {
			if val, err = tuple.Skip(val); err != nil {
				return Row{}, serr.Wrap(err, "op", "decode row value", "table", desc.Name)
			}
			continue
		}
		// Inline rather than a helper: a helper would not inline (too
		// costly for the compiler's budget) and would add a call per
		// value read; this way a non-jsonb column pays one compare.
		if desc.Columns[ord].Type == TJSONB {
			vals[ord], val, err = tuple.DecodeOneJSONB(val, false)
		} else {
			vals[ord], val, err = tuple.DecodeOne(val, false)
		}
		if err != nil {
			return Row{}, serr.Wrap(err, "op", "decode row value", "table", desc.Name)
		}
	}
	return Row{Desc: desc, Vals: vals}, nil
}
