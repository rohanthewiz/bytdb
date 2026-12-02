package bytdb

// jsonb_migrate.go: the one-time upgrade of jsonb keys written before
// N-099.
//
// Before N-099 a jsonb value was a plain string, and a primary key or
// index over a jsonb column held each document's text as written. Now a
// key holds JSONB.Key: that text with its numbers in one spelling per
// value. The two agree for most documents (every number an integer, or
// a decimal without trailing zeros) and differ for the rest: {"a":1.0}
// was keyed as written and is now keyed {"a":1}. Left alone, such a key
// would be invisible to lookups, which probe with the new form. A WHERE
// on the key would miss the row, and a unique index would admit a
// duplicate.
//
// Open finds every table whose descriptor predates the change
// (FormatVersion below descVersionJSONBKeys) and has jsonb in a key,
// and upgrades each in one transaction:
//
//	scan     decode each row, and build its row key and index entries in
//	         both forms: as the old build wrote them (a jsonb encoded as
//	         its plain string) and as keyed now. A row whose keys and
//	         entries all match needs nothing.
//	delete   the old row key and old entries of every row that differs,
//	         all of them first, so that a collision found next is real.
//	write    each such row under its new key (its value now carries the
//	         primary-key jsonb as written, as keyLossy requires) and its
//	         new entries. An occupied key here means two documents the
//	         old build kept apart are one value now, a duplicate under
//	         Postgres's jsonb equality. Open fails and names them.
//	stamp    the descriptor, at descVersionJSONBKeys.
//
// A row that matches costs its share of the scan and nothing else, and
// only rows that differ are held in memory. The common upgrade, with no
// document holding such a number in a key, is a read of the affected
// tables. The stamp makes it happen once; a crash before the commit
// leaves the table as it was, and the next Open upgrades it.

import (
	"bytes"
	"context"
	"errors"
	"fmt"

	"github.com/rohanthewiz/btypedb"
	"github.com/rohanthewiz/bytdb/tuple"
	"github.com/rohanthewiz/serr"
)

// jsonbKeyMigrations lists the tables Open must upgrade: a descriptor
// older than descVersionJSONBKeys with jsonb in a key.
func jsonbKeyMigrations(descs []*TableDesc) []string {
	var names []string
	for _, d := range descs {
		if d.FormatVersion < descVersionJSONBKeys && d.hasJSONBKey() {
			names = append(names, d.Name)
		}
	}
	return names
}

// migrateJSONBKeys upgrades each named table (see the file comment), one
// transaction per table.
func (e *Engine) migrateJSONBKeys(names []string) error {
	for _, name := range names {
		err := e.kvUpdate(context.Background(), func(tx *btypedb.Tx[string, []byte]) error {
			desc, err := e.descForDDL(tx, name)
			if err != nil {
				return err
			}
			if desc.FormatVersion >= descVersionJSONBKeys {
				return nil // upgraded since the catalog was read
			}
			if err := rekeyJSONB(tx, desc); err != nil {
				return err
			}
			return writeDescIn(tx, desc.Name, desc) // stamps descVersionJSONBKeys
		})
		if err != nil {
			return jsonbUpgradeErr(name, err)
		}
	}
	return nil
}

// jsonbUpgradeErr reports a failed upgrade of table name. As with
// loadCatalog's errors, what an operator needs goes in the message
// itself, wherever it ends up logged. A collision (the only failure the
// data can cause) keeps matching ErrUniqueViolation and says how to
// resolve it; anything else (I/O) stays wrapped as it is.
func jsonbUpgradeErr(name string, err error) error {
	if !errors.Is(err, ErrUniqueViolation) {
		return serr.Wrap(err, "op", "upgrade jsonb keys (N-099)", "table", name)
	}
	return KindErr(1, fmt.Sprintf("upgrade jsonb keys of table %q (N-099): %s. "+
		"Two rows hold jsonb documents that are one value under Postgres's jsonb equality, "+
		"which compares numbers by value (1.0 = 1, 1e3 = 1000), and a unique key holds both; "+
		"open the database with the previous bytdb release and change or delete one of them",
		name, ErrText(err)), []error{ErrUniqueViolation}, "table", name)
}

// rekeyed is one row whose keys change under the new jsonb key form.
type rekeyed struct {
	oldKey     string
	oldEntries []string
	vals       []any
}

// rekeyJSONB rewrites the row keys and index entries of desc's rows
// whose jsonb key form differs from the text as written.
func rekeyJSONB(tx *btypedb.Tx[string, []byte], desc *TableDesc) error {
	prefix := tablePrefix(desc.ID)
	end := string(tuple.PrefixEnd(prefix))
	var changed []rekeyed
	for k, v := range tx.Ascend(string(prefix)) {
		if k >= end {
			break
		}
		row, err := decodeRow(desc, k, v)
		if err != nil {
			return err
		}
		// The old form: every JSONB back to the plain string the old
		// build encoded, which tuple writes as written (tagString).
		oldVals := make([]any, len(row.Vals))
		for i, x := range row.Vals {
			if d, ok := x.(JSONB); ok {
				oldVals[i] = string(d)
			} else {
				oldVals[i] = x
			}
		}
		newKey, err := rowKey(desc, pkValues(desc, row.Vals))
		if err != nil {
			return err
		}
		differs := newKey != k
		oldEntries := make([]string, len(desc.Indexes))
		for i := range desc.Indexes {
			idx := &desc.Indexes[i]
			oldK, ov, _, err := indexEntry(desc, idx, oldVals)
			if err != nil {
				return err
			}
			nk, nv, _, err := indexEntry(desc, idx, row.Vals)
			if err != nil {
				return err
			}
			oldEntries[i] = oldK
			// A unique entry's value is the row's primary key, which
			// changes form when the primary key is jsonb, even where
			// the indexed values do not.
			if oldK != nk || !bytes.Equal(ov, nv) {
				differs = true
			}
		}
		if differs {
			changed = append(changed, rekeyed{oldKey: k, oldEntries: oldEntries, vals: row.Vals})
		}
	}
	if len(changed) == 0 {
		return nil
	}

	for _, r := range changed {
		if _, err := tx.Delete(r.oldKey); err != nil {
			return err
		}
		for _, ek := range r.oldEntries {
			if _, err := tx.Delete(ek); err != nil {
				return err
			}
		}
	}

	for _, r := range changed {
		key, err := rowKey(desc, pkValues(desc, r.vals))
		if err != nil {
			return err
		}
		if tx.Contains(key) {
			return duplicateKeyErr(desc, PKConstraintName(desc.Name), desc.PKCols, r.vals)
		}
		val, err := encodeRowValue(desc, r.vals)
		if err != nil {
			return err
		}
		if err := tx.Set(key, val); err != nil {
			return err
		}
		for i := range desc.Indexes {
			idx := &desc.Indexes[i]
			ek, ev, enforced, err := indexEntry(desc, idx, r.vals)
			if err != nil {
				return err
			}
			if enforced && tx.Contains(ek) {
				return duplicateKeyErr(desc, idx.Name, idx.Cols, r.vals)
			}
			if err := tx.Set(ek, ev); err != nil {
				return err
			}
		}
	}
	return nil
}
