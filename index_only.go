package bytdb

import (
	"iter"

	"github.com/rohanthewiz/bytdb/tuple"
	"github.com/rohanthewiz/serr"
)

// An index-only scan (N-158) answers a scan from its index entries
// alone, never fetching a row. An entry already holds the indexed
// values and the row's primary key:
//
//	pk-suffixed entry   [tableID|indexID] [indexed cols...] [pk cols...]   value: {}
//	unique-form entry   [tableID|indexID] [indexed cols...]                value: [pk cols...]
//
// so a scan that reads nothing else (count(*) where status = 'active',
// sum(k) where k between 1 and 9, given an index on status or k) can
// decode its columns from the entry and skip the row lookup, which is
// most of an index scan's cost: walking the entries of an equality
// holding 99% of 100k rows took 1.6 ms, fetching their rows by lookup
// 26.6 ms, in primary-key batches 10.9 ms (N-153), and a full scan of
// the table 7.9 ms. So a covered scan is cheaper than a full scan even
// over most of a table, which no row-fetching index scan is.
//
// When it applies (indexCovers): every column the scan decodes is one of
// the index's columns or of the primary key, and of a type whose key
// form decodes to exactly the value the row stores (keyLossless). Five
// types keep a different form in keys, so that values Postgres calls
// equal share a key, and read back differently from a key than from the
// row: numeric drops its display scale (1.0 and 1.00), interval keeps
// only its span ('30 days' reads back as '1 mon'), citext is lowercased,
// jsonb's numbers take one spelling, and a float's -0 is 0. A scan
// reading one of those, from the index or the pk, fetches its rows as
// before. The same goes for a scan that decodes every column (no mask)
// unless the index and the key hold them all.
//
// Two Txn scans take this path. Txn.ScanAnyOrder takes it by itself,
// so in SQL an order-free aggregate's first scan does (N-153's
// consumer); its rows come in index order, which is one of the orders
// ScanAnyOrder may give. Txn.ScanCovered (N-160) is the ordered form,
// in either direction, for a caller that has asked TableDesc.CoversScan
// first: in SQL, a plain SELECT's first scan. ScanWith, the ordered
// scans the planner runs for everything else, is unchanged: its
// iterator sits just under the compiler's inlining budget, and a branch
// to a scan this size would also make every caller's loop body escape
// (see ScanAnyOrder on both), so the caller chooses ScanCovered before
// it builds its loop, not inside ScanWith.
//
// Serializable mode marks only the index range. The ordered and batched
// scans also mark each row key they fetch, since an update to a
// non-indexed column rewrites the row without touching the index; an
// index-only scan reads no such column, so that update changes nothing
// it read and must not conflict. A write that changes a value it did
// read (an indexed column, the pk, a row entering or leaving the range)
// writes an entry inside the marked range: index maintenance deletes
// the old entry and writes the new one, so either key is in the range
// whenever the row was or now is in it. No visibility check is needed
// either, unlike Postgres's visibility map: entries and rows are written
// in the same transaction, so a snapshot sees them consistently.

// indexOnlyScans turns index-only scans on. It is a variable so that
// tests of the row-fetching any-order scan (index_anyorder.go) can keep
// that path under test with a mask an index would cover.
var indexOnlyScans = true

// keyLossless reports whether a column type's key encoding (tuple.Append,
// used for index entries and primary keys) decodes to exactly the value
// the row stores (tuple.AppendValue). For these the two encodings are
// the same bytes; for the rest see the file comment. A type added later
// is lossy until listed here, so it can only cost speed, never a value.
func keyLossless(t ColType) bool {
	switch t {
	case TBool, TInt, TString, TBytes, TTimestamp, TTimestampNTZ, TDate, TUUID,
		TTextArray, TMoney, TBit, TVarBit:
		return true
	}
	return false
}

// indexCovers reports whether idx's entries hold every column need
// asks for (nil: every column), each in a lossless key form. need is the
// scan's final mask, the key columns already added unless masked off.
// It runs once per scan, over a handful of columns.
func indexCovers(desc *TableDesc, idx *IndexDesc, need []bool) bool {
	if !indexOnlyScans {
		return false
	}
	for ord, c := range desc.Columns {
		if need != nil && !need[ord] {
			continue
		}
		if !keyLossless(c.Type) || !holdsCol(idx.Cols, ord) && !holdsCol(desc.PKCols, ord) {
			return false
		}
	}
	return true
}

// CoversScan reports whether a scan of the table with o is answered
// from its index's entries alone: o names a secondary index, and that
// index's columns and the primary key hold every column the scan
// decodes (o.Cols, with the key unless o.MaskKey; every column when
// o.Cols is nil), each of a type whose key reads back as the stored
// value (not numeric, interval, citext, jsonb or float). Txn.ScanCovered
// and Txn.ScanAnyOrder then fetch no row.
//
// It is the check those scans make, offered on its own because taking
// the covered scan has a price the caller pays whether or not the scan
// turns out covered: ScanCovered's loop body escapes to the heap, where
// ScanWith's is inlined and stays on the stack (see ScanAnyOrder). A
// caller asks CoversScan once, at plan time, and calls ScanCovered only
// when it says yes. It costs a pass over the table's columns and no
// allocation, unless o.Cols leaves a key column out without o.MaskKey
// (one copy of the mask). The answer holds for this descriptor; a
// scan through a transaction that sees another version of the table
// checks again, so a stale answer costs speed, never a wrong row.
func (d *TableDesc) CoversScan(o ScanOptions) bool {
	if o.Index == "" {
		return false
	}
	idx := d.Index(o.Index)
	return idx != nil && indexCovers(d, idx, scanNeed(d, o.Cols, o.MaskKey))
}

// scanNeed is the mask a scan decodes desc's rows with, from
// ScanOptions.Cols and MaskKey: nil (every column) when cols is nil or
// was built for another version of the table, with columns added or
// dropped since (it cannot be trusted); else cols with the primary-key
// columns set unless maskKey (Cols promises the key is decoded, and
// the scans apply the mask to key columns too). ScanWith keeps its own
// copy of these lines inline: a call would cost its iterator the
// inlining ScanAnyOrder describes.
func scanNeed(desc *TableDesc, cols []bool, maskKey bool) []bool {
	if cols != nil && len(cols) != len(desc.Columns) {
		return nil
	}
	if cols != nil && !maskKey {
		return withKeyCols(desc, cols)
	}
	return cols
}

// holdsCol reports whether ords lists ord.
func holdsCol(ords []int, ord int) bool {
	for _, o := range ords {
		if o == ord {
			return true
		}
	}
	return false
}

// scanIndexOnly is scanIndexRows for a covered scan (indexCovers): the
// same range, entries and order, with each row decoded from its entry
// instead of fetched. need and buf are scanRows's. Txn.ScanAnyOrder and
// Txn.ScanCovered run it for a covered forward scan.
func scanIndexOnly(v kvView, desc *TableDesc, idx *IndexDesc, from, to []any, toIncl bool, need []bool, buf []any) iter.Seq2[Row, error] {
	return func(yield func(Row, error) bool) {
		start, end, err := indexScanRange(desc, idx, from, to, toIncl)
		if err != nil {
			yield(Row{}, err)
			return
		}
		// The entries' range, as every index scan claims; and nothing
		// else (see the file comment).
		markReadRange(v, start, end)
		pkNeed := indexOnlyPKNeed(desc, idx, need)
		for k, val := range v.Ascend(start) {
			if k >= end {
				return
			}
			row, err := rowFromIndexOnly(desc, idx, k, val, need, pkNeed, buf)
			if !yield(row, err) || err != nil {
				return
			}
		}
	}
}

// scanIndexOnlyRev is scanIndexOnly read backward (N-160): the range
// scanIndexRowsRev reads, entries last to first, each row decoded from
// its entry. Txn.ScanCovered runs it for a covered reverse scan (in
// SQL, an ORDER BY ... DESC the index answers).
func scanIndexOnlyRev(v kvView, desc *TableDesc, idx *IndexDesc, from, to []any, toIncl bool, need []bool, buf []any) iter.Seq2[Row, error] {
	return func(yield func(Row, error) bool) {
		start, end, err := indexScanRange(desc, idx, from, to, toIncl)
		if err != nil {
			yield(Row{}, err)
			return
		}
		// The range alone, as scanIndexOnly marks it.
		markReadRange(v, start, end)
		pkNeed := indexOnlyPKNeed(desc, idx, need)
		// Descend starts at its bound inclusive, and end is exclusive,
		// so an entry equal to end is skipped (as scanIndexRowsRev does).
		for k, val := range v.Descend(end) {
			if k >= end {
				continue
			}
			if k < start {
				return
			}
			row, err := rowFromIndexOnly(desc, idx, k, val, need, pkNeed, buf)
			if !yield(row, err) || err != nil {
				return
			}
		}
	}
}

// indexOnlyPKNeed marks, per primary-key column, whether a covered scan
// decodes it from the entry's pk: the needed ones the indexed values
// have not given already (a pk column may be indexed too, and decoding
// it twice would only allocate twice). One small slice per scan, not
// per entry.
func indexOnlyPKNeed(desc *TableDesc, idx *IndexDesc, need []bool) []bool {
	pkNeed := make([]bool, len(desc.PKCols))
	for i, ord := range desc.PKCols {
		pkNeed[i] = (need == nil || need[ord]) && !holdsCol(idx.Cols, ord)
	}
	return pkNeed
}

// rowFromIndexOnly decodes a covered scan's row from one index entry:
// the needed indexed values from the key, each in its column's
// direction, then the needed pk columns from the entry's pk, which ends
// the key (pk-suffixed) or is the value (unique form), as indexEntryPK
// reads it. Columns not needed stay nil. The pk is walked to its end
// whatever is needed, so a corrupt entry fails as it does on the other
// index scans (wrong arity, a malformed element).
//
// buf, when non-nil, is the slice the row is decoded into (see
// decodeRowInto); nil decodes into a fresh one.
func rowFromIndexOnly(desc *TableDesc, idx *IndexDesc, key string, val []byte, need, pkNeed []bool, buf []any) (Row, error) {
	// The key copied to a stack buffer, as rowFromIndexEntry does and for
	// the same reason: []byte(key) would allocate for nearly every key,
	// and the decoders only return sub-slices of it (strings and byte
	// strings are copied out), so it stays on the stack.
	var entryBuf [2 * keyBufCap]byte
	data := append(entryBuf[:0], key...)
	if len(data) < indexPrefixLen {
		return Row{}, serr.New("index entry key is shorter than its prefix", "table", desc.Name, "index", idx.Name)
	}
	data = data[indexPrefixLen:]
	vals := buf
	if vals == nil || len(vals) != len(desc.Columns) {
		vals = make([]any, len(desc.Columns))
	} else {
		clear(vals) // no slot may carry the previous row's value
	}
	var err error
	for i, ord := range idx.Cols {
		if need == nil || need[ord] {
			vals[ord], data, err = tuple.DecodeOne(data, idx.DescAt(i))
		} else {
			data, err = tuple.SkipOne(data, idx.DescAt(i))
		}
		if err != nil {
			return Row{}, serr.Wrap(err, "op", "decode index entry", "index", idx.Name)
		}
	}
	pk, op := data, "decode index entry"
	if len(pk) == 0 { // unique form: the pk is the value
		pk, op = val, "decode index entry value"
	}
	for i := range desc.PKCols {
		if len(pk) == 0 {
			return Row{}, serr.New("index entry primary key has wrong arity", "table", desc.Name, "index", idx.Name)
		}
		if pkNeed[i] {
			vals[desc.PKCols[i]], pk, err = tuple.DecodeOne(pk, false)
		} else {
			pk, err = tuple.Skip(pk)
		}
		if err != nil {
			return Row{}, serr.Wrap(err, "op", op, "index", idx.Name)
		}
	}
	if len(pk) != 0 {
		return Row{}, serr.New("index entry primary key has wrong arity", "table", desc.Name, "index", idx.Name)
	}
	return Row{Desc: desc, Vals: vals}, nil
}
