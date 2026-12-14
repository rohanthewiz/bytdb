package bytdb

// fk.go: foreign-key constraints at the engine level — storing FKDesc
// on the child descriptor, validating shape (and optionally existing
// rows) when one is added, and guarding schema changes that would
// orphan a constraint. Row-level enforcement on INSERT/UPDATE/DELETE
// belongs to the SQL layer; see FKDesc.

import (
	"slices"

	"github.com/rohanthewiz/btypedb"
	"github.com/rohanthewiz/bytdb/tuple"
	"github.com/rohanthewiz/serr"
)

// AddForeignKey appends a foreign-key constraint to the child table.
// fk.RefCols empty means the parent's primary key. The referenced
// columns must be the parent's primary key or the columns of one of
// its unique indexes, and each child column's type must match its
// referenced column's. With validateRows, every existing child row is
// checked against the parent inside the transaction that publishes
// the descriptor — a dangling reference aborts the add.
func (e *Engine) AddForeignKey(table string, fk FKDesc, validateRows bool) error {
	if fk.Name == "" {
		return serr.New("foreign key constraint name is required", "table", table)
	}
	if len(fk.Cols) == 0 {
		return serr.New("foreign key needs at least one column", "table", table)
	}
	if fk.OnDelete != "" && fk.OnDelete != FKCascade {
		// The descriptor is persisted; an unknown action stored today
		// would read as a silent NO ACTION later, so refuse it here.
		return serr.New("unsupported ON DELETE action", "table", table, "action", fk.OnDelete)
	}
	err := e.alterDesc(table, func(tx *btypedb.Tx[string, []byte], old *TableDesc) (*TableDesc, error) {
		// The closure re-runs on an OCC conflict, and it rewrites
		// RefTable and fills RefCols from the parent's key. Writing
		// those into the captured fk made a retry start from the first
		// attempt's results — a default RefCols resolved against a
		// primary key a concurrent DDL then replaced (NP-29). Each
		// attempt works on its own copy, slices included.
		fk := fk
		fk.Cols = slices.Clone(fk.Cols)
		fk.RefCols = slices.Clone(fk.RefCols)
		// hasConstraint counts a legacy long constraint name as taking
		// its truncation (N-063).
		if old.hasConstraint(fk.Name) {
			return nil, serr.New(`constraint "` + fk.Name + `" for relation "` + table + `" already exists`)
		}
		for _, ord := range fk.Cols {
			if ord < 0 || ord >= len(old.Columns) {
				return nil, serr.New("foreign key column ordinal out of range", "table", table)
			}
		}
		// A self-reference resolves to the pre-change descriptor, which
		// is fine: the FK does not change columns or keys.
		//
		// Both table names may be truncations of legacy long ones
		// (N-063), so they are compared as stored. The foreign key then
		// records the parent's stored name and its columns' stored
		// names, because everything that reads RefTable and RefCols
		// later (referencingFKs, RENAME, DROP COLUMN) compares them with
		// stored names.
		parent := old
		if ref := storedRelName(tx, fk.RefTable); ref != old.Name {
			p, err := e.tableFromView(tx, ref)
			if err != nil {
				return nil, err
			}
			if p == nil {
				return nil, errNoSuchTable(fk.RefTable)
			}
			parent = p
		}
		fk.RefTable = parent.Name
		if len(fk.RefCols) == 0 {
			for _, ord := range parent.PKCols {
				fk.RefCols = append(fk.RefCols, parent.Columns[ord].Name)
			}
		}
		if len(fk.RefCols) != len(fk.Cols) {
			return nil, serr.New("number of referencing and referenced columns for foreign key disagree",
				"table", table, "constraint", fk.Name)
		}
		// A private copy: the stored spellings go in below, and the
		// caller's slice must not change (the closure may also re-run).
		fk.RefCols = slices.Clone(fk.RefCols)
		for i, name := range fk.RefCols {
			pOrd := parent.ColIndex(name)
			if pOrd < 0 {
				return nil, errNoSuchColumn(fk.RefTable, name)
			}
			fk.RefCols[i] = parent.Columns[pOrd].Name
			ct, pt := old.Columns[fk.Cols[i]].Type, parent.Columns[pOrd].Type
			if ct != pt {
				return nil, serr.New("foreign key column types do not match",
					"table", table, "column", old.Columns[fk.Cols[i]].Name,
					"type", string(ct), "referenced_type", string(pt))
			}
		}
		if !uniqueKeyCovers(parent, fk.RefCols) {
			// Postgres's wording: uniqueness is what makes "the
			// referenced row" a well-defined thing.
			return nil, serr.New(`there is no unique constraint matching given keys for referenced table "` +
				fk.RefTable + `"`)
		}
		if validateRows {
			if err := validateExistingRefs(tx, old, parent, &fk, e.CheckMemory); err != nil {
				return nil, err
			}
		}
		desc := old.clone()
		desc.ForeignKeys = append(desc.ForeignKeys, fk)
		return desc, nil
	})
	if err != nil {
		return serr.Wrap(err, "op", "add foreign key", "table", table, "constraint", fk.Name)
	}
	return nil
}

// uniqueKeyCovers reports whether cols is exactly the column set of
// the table's primary key or of one of its unique indexes (order-
// insensitive: uniqueness of a column set is order-free).
func uniqueKeyCovers(d *TableDesc, cols []string) bool {
	want := map[string]bool{}
	for _, c := range cols {
		want[c] = true
	}
	// A repeated referenced column is never a key: REFERENCES p (a, a)
	// collapsed to {a} and matched a unique index on a alone (NP-29).
	// Postgres refuses the list the same way.
	if len(want) != len(cols) {
		return false
	}
	sameSet := func(ords []int) bool {
		if len(ords) != len(want) {
			return false
		}
		for _, ord := range ords {
			if !want[d.Columns[ord].Name] {
				return false
			}
		}
		return true
	}
	if sameSet(d.PKCols) {
		return true
	}
	for i := range d.Indexes {
		if d.Indexes[i].Unique && sameSet(d.Indexes[i].Cols) {
			return true
		}
	}
	return false
}

// validateExistingRefs checks every existing child row against the
// parent within the DDL transaction. The parent's referenced tuples
// are materialized into a set first, so the pass is one scan of each
// table instead of a parent probe per child row. The set grows with
// the parent, so it polls checkMem (the engine's memory ceiling) as it
// grows: it was the one unpoliced in-memory set of ADD FOREIGN KEY
// (NP-19).
//
// Each scan decodes only the key's columns (the referenced ones in the
// parent, the referencing ones in the child) into one lent slice, and
// each row's key tuple is encoded into one reused buffer (NP-41). Both
// scans used to decode every column into a fresh slice and encode into
// a fresh buffer per row. Only a new set member allocates now: the
// map's string key. The child's lookup converts in the index
// expression, which Go does without copying.
func validateExistingRefs(tx *btypedb.Tx[string, []byte], child, parent *TableDesc, fk *FKDesc, checkMem func() error) error {
	refOrds := make([]int, len(fk.RefCols))
	for i, name := range fk.RefCols {
		refOrds[i] = parent.ColIndex(name)
	}
	vals := make([]any, max(len(refOrds), len(fk.Cols)))
	var kb []byte
	keys := map[string]bool{}
	need, scratch := keyColsMask(parent, refOrds)
	for row, err := range scanRows(tx, parent, nil, nil, false, need, scratch) {
		if err != nil {
			return err
		}
		vals := vals[:len(refOrds)]
		skip := false
		for i, ord := range refOrds {
			if vals[i] = row.Vals[ord]; vals[i] == nil {
				skip = true // a NULL key tuple can never be referenced
				break
			}
		}
		if skip {
			continue
		}
		if kb, err = tuple.Append(kb[:0], vals...); err != nil {
			return err
		}
		keys[string(kb)] = true // the referenced columns are unique: each tuple is new
		if len(keys)%indexMemCheckEvery == 0 {
			if err := checkMem(); err != nil {
				return serr.Wrap(err, "op", "add foreign key", "table", child.Name)
			}
		}
	}
	need, scratch = keyColsMask(child, fk.Cols)
	for row, err := range scanRows(tx, child, nil, nil, false, need, scratch) {
		if err != nil {
			return err
		}
		vals := vals[:len(fk.Cols)]
		null := false
		for i, ord := range fk.Cols {
			if vals[i] = row.Vals[ord]; vals[i] == nil {
				null = true // MATCH SIMPLE: any NULL satisfies the FK
				break
			}
		}
		if null {
			continue
		}
		if kb, err = tuple.Append(kb[:0], vals...); err != nil {
			return err
		}
		if !keys[string(kb)] {
			// Postgres's wording for ADD FOREIGN KEY over a row with no
			// parent: the first such row's key, named by the child's FK
			// columns. table and constraint feed the ErrorResponse's t
			// and n fields (N-062).
			names := make([]string, len(fk.Cols))
			for i, ord := range fk.Cols {
				names[i] = child.Columns[ord].Name
			}
			// Values as their type's output prints them, and the
			// sentence's closing period, as Postgres writes it (N-073).
			return KindErr(0, `insert or update on table "`+child.Name+
				`" violates foreign key constraint "`+fk.Name+`"`, []error{ErrForeignKey},
				"detail", KeyDetail(child, names, vals)+` is not present in table "`+fk.RefTable+`".`,
				"table", child.Name, "constraint", fk.Name)
		}
	}
	return nil
}

// keyColsMask returns a column mask that decodes only ords, and a
// scratch row for a scan to lend its rows in (scanRows's need and buf).
func keyColsMask(desc *TableDesc, ords []int) (need []bool, scratch []any) {
	need = make([]bool, len(desc.Columns))
	for _, ord := range ords {
		need[ord] = true
	}
	return need, make([]any, len(desc.Columns))
}

// DropForeignKey removes the named foreign-key constraint, reporting
// whether it existed.
func (e *Engine) DropForeignKey(table, name string) (bool, error) {
	existed := false
	err := e.alterDesc(table, func(_ *btypedb.Tx[string, []byte], old *TableDesc) (*TableDesc, error) {
		existed = false                // the closure may re-run; see DropCheck
		i := old.foreignKeyIndex(name) // a legacy long name answers to its truncation (N-063)
		if i < 0 {
			return nil, nil // absent: a no-op, not an error
		}
		existed = true
		desc := old.clone()
		desc.ForeignKeys = slices.Delete(desc.ForeignKeys, i, i+1)
		return desc, nil
	})
	if err != nil {
		return false, serr.Wrap(err, "op", "drop foreign key", "table", table, "constraint", name)
	}
	return existed, nil
}

// FKRef is one inbound reference: a foreign key on Child pointing at
// some parent table.
type FKRef struct {
	Child *TableDesc
	FK    *FKDesc
}

// referencingFKs collects, from the view's catalog, every foreign key
// on any table that references the named table. skipSelf drops the
// table's references to itself (a table being dropped takes its own
// FKs with it).
//
// The descriptor reads here are deliberately not marked for
// serializable validation: only DDL writes descriptors, and every DDL
// commit conflicts every overlapping transaction wholesale (see
// updateDDL), which subsumes per-key catalog read tracking.
func (e *Engine) referencingFKs(v kvView, table string, skipSelf bool) ([]FKRef, error) {
	// Foreign keys store the parent's stored name. table may be the
	// truncation of a legacy long one (N-063), say from Txn.ReferencingFKs
	// with a name the SQL lexer truncated; matching it as given would
	// find no children and skip their enforcement.
	table = storedRelName(v, table)
	prefix := descTablePrefix()
	end := string(tuple.PrefixEnd([]byte(prefix)))
	var refs []FKRef
	// Every SQL DELETE, and every UPDATE that changes a row, walks this
	// loop once per transaction for its target table, referenced or not
	// (Txn.ReferencingFKsShared memoizes per transaction, not across
	// them), over every table in the catalog. Each step used to
	// decode the name out of the key (a tuple.Decode), rebuild the key
	// from the name, and Get the bytes Ascend had just yielded. It now
	// slices the name out of the key and resolves the yielded bytes
	// directly (NP-40). For a cached table the step allocates nothing.
	for k, blob := range v.Ascend(prefix) {
		if k >= end {
			break
		}
		name, ok := descNameFromKey(k)
		if !ok {
			// Not a descriptor key. Only corruption could put one here,
			// and the old lookup by its undecodable name found nothing,
			// so it is skipped as before.
			continue
		}
		desc, err := e.descFromBlob(name, blob)
		if err != nil {
			return nil, err
		}
		if skipSelf && desc.Name == table {
			continue
		}
		for i := range desc.ForeignKeys {
			if desc.ForeignKeys[i].RefTable == table {
				refs = append(refs, FKRef{Child: desc, FK: &desc.ForeignKeys[i]})
			}
		}
	}
	return refs, nil
}
