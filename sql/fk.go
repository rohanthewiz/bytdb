package sql

// fk.go: row-level foreign-key enforcement. The engine stores FKDesc
// on the child table and guards the schema side (see bytdb/fk.go);
// this file checks references as rows change, inside the statement's
// own transaction:
//
//	child INSERT/UPDATE  -> the referenced parent row must exist
//	parent DELETE        -> ON DELETE CASCADE children are deleted too;
//	                        for the rest, no child row may still
//	                        reference the old key
//	parent UPDATE        -> no child row may still reference the old key
//	TRUNCATE             -> a referenced table needs its children in the list
//
// Semantics are MATCH SIMPLE with NO ACTION checked at end of
// statement: a NULL in any child FK column satisfies the constraint,
// and parent-side checks run after the statement's writes — cascaded
// deletes included — so a statement that deletes both a row and
// everything referencing it is legal, as in Postgres.

import (
	"fmt"

	"github.com/rohanthewiz/bytdb"
	"github.com/rohanthewiz/serr"
)

// fkVerifyRow checks a stored child row's foreign keys: each fully
// non-NULL FK tuple must exist in its parent. Runs after the write —
// the transaction rolls the row back if this errors — which is what
// lets a self-referencing row (a node that is its own parent) insert.
func (d *DB) fkVerifyRow(tx *bytdb.Txn, desc *bytdb.TableDesc, vals []any) error {
	for i := range desc.ForeignKeys {
		fk := &desc.ForeignKeys[i]
		refVals := make([]any, len(fk.Cols))
		null := false
		for j, ord := range fk.Cols {
			if refVals[j] = vals[ord]; refVals[j] == nil {
				null = true // MATCH SIMPLE
				break
			}
		}
		if null {
			continue
		}
		found, err := d.fkRowExists(tx, fk.RefTable, fk.RefCols, refVals)
		if err != nil {
			return err
		}
		if !found {
			// The key is named by the child's own FK columns, as
			// ri_ReportViolation names it on the referencing side: Key
			// (pid)=(99), not the parent's (id). table and constraint
			// become the ErrorResponse's t and n fields (N-062); the
			// table is the referencing one, as Postgres reports it.
			childCols := make([]string, len(fk.Cols))
			for j, ord := range fk.Cols {
				childCols[j] = desc.Columns[ord].Name
			}
			return bytdb.KindErr(0, `insert or update on table "`+desc.Name+
				`" violates foreign key constraint "`+fk.Name+`"`, []error{bytdb.ErrForeignKey},
				"detail", bytdb.KeyDetail(desc, childCols, refVals)+` is not present in table "`+fk.RefTable+`".`,
				"table", desc.Name, "constraint", fk.Name)
		}
	}
	return nil
}

// childFKQueue defers a statement's child-side foreign-key checks to
// the end of the statement (deep-look D-31). NO ACTION constraints are
// checked at end of statement in Postgres, and sql/fk.go's contract
// always said so, but each written row used to be checked as it was
// written, so the outcome depended on row order:
//
//	INSERT INTO node VALUES (1, 2), (2, NULL)   -- row 1's parent arrives second
//	UPDATE node SET id = id + 10, parent = parent + 10
//
// both failed, where Postgres accepts them. The queue holds each row
// as stored and is checked after the last write; it is an in-memory row
// set, so it is charged against the row cap like any other.
type childFKQueue struct {
	desc   *bytdb.TableDesc
	rows   [][]any
	budget rowBudget
}

func (d *DB) newChildFKQueue(desc *bytdb.TableDesc) *childFKQueue {
	if len(desc.ForeignKeys) == 0 {
		return nil
	}
	return &childFKQueue{desc: desc, budget: d.budget()}
}

// add queues one stored row; a nil queue (no foreign keys) ignores it.
func (q *childFKQueue) add(vals []any) error {
	if q == nil {
		return nil
	}
	q.rows = append(q.rows, vals)
	return q.budget.check(len(q.rows))
}

// verify runs the queued checks; call it after the statement's last
// write.
func (q *childFKQueue) verify(d *DB, tx *bytdb.Txn) error {
	if q == nil {
		return nil
	}
	for _, vals := range q.rows {
		if err := d.fkVerifyRow(tx, q.desc, vals); err != nil {
			return err
		}
	}
	return nil
}

// fkVerifyReferenced checks, for one former parent-row image, that no
// child row still references it — the DELETE/UPDATE-side of every
// inbound constraint. refs comes from Txn.ReferencingFKsShared; oldVals is
// the parent row as it was before the statement's write.
//
// Run at end of statement, it first asks whether the old key still
// exists in the parent: a statement that moves keys around (UPDATE p
// SET id = CASE WHEN id = 1 THEN 2 ELSE 1 END) leaves every key it
// started with, so nothing can have been orphaned, though each row's
// own key changed (deep-look D-31).
func (d *DB) fkVerifyReferenced(tx *bytdb.Txn, desc *bytdb.TableDesc, refs []bytdb.FKRef, oldVals []any) error {
	for _, r := range refs {
		refVals, ok := fkRefTuple(desc, r.FK.RefCols, oldVals)
		if !ok {
			continue // a NULL key tuple can never be referenced
		}
		if still, err := d.fkRowExists(tx, desc.Name, r.FK.RefCols, refVals); err != nil {
			return err
		} else if still {
			continue
		}
		childCols := fkChildCols(&r)
		found, err := d.fkRowExists(tx, r.Child.Name, childCols, refVals)
		if err != nil {
			return err
		}
		if found {
			// Parent side: the key is the parent's referenced columns,
			// but the table Postgres reports (t, N-062) is still the
			// referencing child's, the constraint's owner.
			return bytdb.KindErr(0, `update or delete on table "`+desc.Name+
				`" violates foreign key constraint "`+r.FK.Name+`" on table "`+r.Child.Name+`"`, []error{bytdb.ErrForeignKey},
				"detail", bytdb.KeyDetail(desc, r.FK.RefCols, refVals)+` is still referenced from table "`+r.Child.Name+`".`,
				"table", r.Child.Name, "constraint", r.FK.Name)
		}
	}
	return nil
}

// fkRefTuple extracts a parent row's referenced-key tuple by column
// name. ok is false when any component is NULL (or the column is
// somehow gone): a NULL key tuple can never be referenced, so callers
// skip the row.
func fkRefTuple(desc *bytdb.TableDesc, refCols []string, vals []any) (refVals []any, ok bool) {
	refVals = make([]any, len(refCols))
	for i, name := range refCols {
		ord := desc.ColIndex(name)
		if ord < 0 || vals[ord] == nil {
			return nil, false
		}
		refVals[i] = vals[ord]
	}
	return refVals, true
}

// fkChildCols names the referencing columns of one inbound FK (they
// are stored as ordinals on the child descriptor).
func fkChildCols(r *bytdb.FKRef) []string {
	cols := make([]string, len(r.FK.Cols))
	for i, ord := range r.FK.Cols {
		cols[i] = r.Child.Columns[ord].Name
	}
	return cols
}

// fkAfterDelete is the parent side of DELETE, run after the
// statement's own deletes: first every ON DELETE CASCADE constraint
// is honored by deleting the referencing rows — transitively, since a
// cascaded row may itself be a parent — and then the remaining
// (NO ACTION/RESTRICT) inbound constraints are verified against every
// row the statement removed, cascaded rows included. Doing the checks
// last preserves the end-of-statement semantics: a NO ACTION
// grandchild whose parent was cascade-deleted blocks the whole
// statement, while a statement that deletes a row and everything
// referencing it stays legal.
//
// The worklist terminates even through FK cycles and self-references:
// a table is re-queued only when rows were actually deleted from it,
// rows are finite, and a revisited scan runs against the transaction's
// own view, so already-deleted rows are simply not found.
//
// Cascaded rows do not count toward the statement's RowsAffected and
// do not appear in RETURNING, matching Postgres.
//
// Memory (NP-19): every cascaded row's old image used to be kept to the
// end, for verification, even for tables no NO ACTION constraint
// points at — a cascade through a large child table held all of it. A
// level's rows are now kept only while they are needed: until their own
// cascades have run, and to the end only when the table has a
// non-cascade inbound constraint to verify. The rows held at once are
// charged to a row budget, and the loops poll for cancellation.
func (d *DB) fkAfterDelete(tx *bytdb.Txn, desc *bytdb.TableDesc, refs []bytdb.FKRef, rows [][]any) error {
	type deleted struct {
		desc     *bytdb.TableDesc
		refs     []bytdb.FKRef // all inbound FKs of desc
		restrict []bytdb.FKRef // the non-cascade ones, verified at the end
		rows     [][]any       // old images of rows this statement removed
	}
	restrictOf := func(refs []bytdb.FKRef) []bytdb.FKRef {
		var out []bytdb.FKRef
		for _, r := range refs {
			if r.FK.OnDelete != bytdb.FKCascade {
				out = append(out, r)
			}
		}
		return out
	}
	budget := d.budget()
	held := len(rows) // rows in pending and done together
	polls := 0
	pending := []deleted{{desc: desc, refs: refs, restrict: restrictOf(refs), rows: rows}}
	var done []deleted
	for len(pending) > 0 {
		cur := pending[0]
		pending = pending[1:]
		for _, r := range cur.refs {
			if r.FK.OnDelete != bytdb.FKCascade {
				continue
			}
			childCols := fkChildCols(&r)
			var childRows [][]any
			for _, old := range cur.rows {
				if err := pollCancel(d.ctx, &polls); err != nil {
					return err
				}
				refVals, ok := fkRefTuple(cur.desc, r.FK.RefCols, old)
				if !ok {
					continue
				}
				got, err := d.fkDeleteMatching(tx, r.Child, childCols, refVals)
				if err != nil {
					return err
				}
				childRows = append(childRows, got...)
				held += len(got)
				if err := budget.check(held); err != nil {
					return serr.Wrap(err, "op", "cascade delete", "table", r.Child.Name)
				}
			}
			if len(childRows) == 0 {
				continue
			}
			childRefs, err := tx.ReferencingFKsShared(r.Child.Name)
			if err != nil {
				return err
			}
			pending = append(pending, deleted{desc: r.Child, refs: childRefs,
				restrict: restrictOf(childRefs), rows: childRows})
		}
		// Its cascades are done; keep the level only if a NO ACTION /
		// RESTRICT constraint still has to be checked against it.
		if len(cur.restrict) > 0 {
			done = append(done, cur)
		} else {
			held -= len(cur.rows)
		}
	}
	// End-of-statement verification of the non-cascade constraints.
	// Cascade constraints need none: their referencing rows were just
	// deleted, which is the enforcement.
	for _, ds := range done {
		for _, old := range ds.rows {
			if err := pollCancel(d.ctx, &polls); err != nil {
				return err
			}
			if err := d.fkVerifyReferenced(tx, ds.desc, ds.restrict, old); err != nil {
				return err
			}
		}
	}
	return nil
}

// fkDeleteMatching deletes every row of desc whose cols equal vals and
// returns the old images of the rows actually removed. The lookup goes
// through the ordinary planner, so an index on the child FK columns
// makes each cascade probe a point get or bounded scan; without one it
// is a full scan per deleted parent key, the same cost the verify path
// already pays.
func (d *DB) fkDeleteMatching(tx *bytdb.Txn, desc *bytdb.TableDesc, cols []string, vals []any) ([][]any, error) {
	preds := make([]BoolExpr, len(cols))
	for i, name := range cols {
		preds[i] = &Pred{Item: SelectItem{Col: ColRef{Name: name}}, Op: OpEQ, Val: vals[i]}
	}
	pl, err := planScan(desc, desc.Name, &And{Exprs: preds})
	if err != nil {
		return nil, err
	}
	var rows [][]any
	pks, err := collectPKs(d.ctx, tx, desc.Name, desc, pl, d.tableEnv(tx, desc.Name, desc), d.budget(), func(rowVals []any) {
		rows = append(rows, rowVals)
	})
	if err != nil {
		return nil, err
	}
	removed := make([][]any, 0, len(rows))
	for i, pk := range pks {
		ok, err := tx.Delete(desc.Name, pk...)
		if err != nil {
			return nil, err
		}
		if ok {
			removed = append(removed, rows[i])
		}
	}
	return removed, nil
}

// fkRowExists reports whether table holds a row with cols = vals,
// through the ordinary planner: an equality conjunct per column, so a
// primary key or index on the columns makes this a point get or
// bounded scan rather than a full scan.
func (d *DB) fkRowExists(tx *bytdb.Txn, table string, cols []string, vals []any) (bool, error) {
	desc := tx.TableShared(table)
	if desc == nil {
		return false, noSuchTable(table)
	}
	preds := make([]BoolExpr, len(cols))
	for i, name := range cols {
		preds[i] = &Pred{Item: SelectItem{Col: ColRef{Name: name}}, Op: OpEQ, Val: vals[i]}
	}
	pl, err := planScan(desc, table, &And{Exprs: preds})
	if err != nil {
		return false, err
	}
	found := false
	// The row is never looked at, only whether one matched, so it is
	// lent (NP-39): a probe of an unindexed column scans with a residual
	// filter, and the rows it rejects then share one slice.
	var scratch []any
	var slot *[]any
	if lendRows {
		slot = &scratch
	}
	err = scanPlan(d.ctx, tx, table, pl, d.tableEnv(tx, table, desc), slot, func(bytdb.Row) bool {
		found = true
		return false
	})
	return found, err
}

// parentKeyRecheck is the parent side of NO ACTION for one statement
// that may change referenced keys: it remembers the former image of
// every parent row whose referenced columns changed, and verify then
// checks — once the statement's writes are all in — that no child still
// references any of them. Checking at end of statement is what lets an
// intra-statement key shuffle (swap two keys) pass.
//
// UPDATE and INSERT ... ON CONFLICT DO UPDATE both change existing rows
// and both go through this one type. The upsert path used to skip the
// step entirely, so DO UPDATE SET id = 100 left children pointing at a
// key that no longer existed (deep-look D-10); sharing the code keeps
// the two from drifting apart again.
type parentKeyRecheck struct {
	desc   *bytdb.TableDesc
	table  string
	loaded bool
	refs   []bytdb.FKRef
	old    [][]any
}

func newParentKeyRecheck(table string, desc *bytdb.TableDesc) *parentKeyRecheck {
	return &parentKeyRecheck{table: table, desc: desc}
}

// note records a changed row. The inbound references are resolved on
// first use, so a statement that never changes a row (an upsert whose
// every row inserts) never pays for the catalog walk.
func (p *parentKeyRecheck) note(tx *bytdb.Txn, oldVals, newVals []any) error {
	if !p.loaded {
		refs, err := tx.ReferencingFKsShared(p.table)
		if err != nil {
			return err
		}
		p.refs, p.loaded = refs, true
	}
	if len(p.refs) > 0 && fkRefColsChanged(p.desc, p.refs, oldVals, newVals) {
		p.old = append(p.old, oldVals)
	}
	return nil
}

// verify runs the deferred checks; call it after the statement's last
// write.
func (p *parentKeyRecheck) verify(d *DB, tx *bytdb.Txn) error {
	for _, old := range p.old {
		if err := d.fkVerifyReferenced(tx, p.desc, p.refs, old); err != nil {
			return err
		}
	}
	return nil
}

// fkRefColsChanged reports whether any column some inbound FK
// references differs between a parent row's old and new images —
// the trigger for re-checking references on UPDATE.
func fkRefColsChanged(desc *bytdb.TableDesc, refs []bytdb.FKRef, oldVals, newVals []any) bool {
	for _, r := range refs {
		for _, name := range r.FK.RefCols {
			ord := desc.ColIndex(name)
			if ord < 0 {
				continue
			}
			if c, ok := compareVals(oldVals[ord], newVals[ord]); !ok || c != 0 {
				// Incomparable covers NULL transitions: NULL -> value and
				// value -> NULL both change the key tuple.
				if !(oldVals[ord] == nil && newVals[ord] == nil) {
					return true
				}
			}
		}
	}
	return false
}

// resolveFKs maps a CREATE TABLE / ALTER TABLE foreign-key definition
// onto the engine's descriptor form, naming unnamed constraints
// table_col1_col2_fkey (numeric suffix on collision) per Postgres:
// every referencing column joins the name, as with a UNIQUE (a, b)
// constraint's t_a_b_key, so FOREIGN KEY (x, y) on ch is ch_x_y_fkey.
func resolveFK(desc *bytdb.TableDesc, def FKDef) (bytdb.FKDesc, error) {
	fkd := bytdb.FKDesc{Name: def.Name, RefTable: def.RefTable, RefCols: def.RefCols, OnDelete: def.OnDelete}
	for _, name := range def.Cols {
		ord := desc.ColIndex(name)
		if ord < 0 {
			return bytdb.FKDesc{}, noSuchColumn(desc.Name, name)
		}
		fkd.Cols = append(fkd.Cols, ord)
	}
	if fkd.Name == "" {
		taken := map[string]bool{}
		for _, c := range desc.Checks {
			taken[c.Name] = true
		}
		for _, f := range desc.ForeignKeys {
			taken[f.Name] = true
		}
		// Postgres's ChooseForeignKeyConstraintNameAddition joins all
		// the FK's columns with "_". Naming from the first column alone
		// (an earlier bytdb shape) gives a name a migration tool that
		// computes Postgres's default can't find to drop. Names already
		// stored in a descriptor are kept as they are; only new,
		// unnamed constraints pick up this form.
		// The name fits in 63 bytes by makeObjectName's rule, and a
		// collision numbers the label (fkey1), as ChooseConstraintName
		// does (N-063).
		cols := bytdb.NameAddition(def.Cols)
		fkd.Name = bytdb.MakeObjectName(desc.Name, cols, "fkey")
		for n := 1; taken[fkd.Name]; n++ {
			fkd.Name = bytdb.MakeObjectName(desc.Name, cols, fmt.Sprintf("fkey%d", n))
		}
	}
	return fkd, nil
}

// execAddFK handles ALTER TABLE ... ADD FOREIGN KEY: the engine
// validates the shape and every existing row in the transaction that
// publishes the constraint.
func (d *DB) execAddFK(s *AddFK) (*Result, error) {
	desc := d.e.TableShared(s.Table)
	if desc == nil {
		return nil, noSuchTable(s.Table)
	}
	fkd, err := resolveFK(desc, s.FK)
	if err != nil {
		return nil, err
	}
	if err := d.e.AddForeignKey(s.Table, fkd, true); err != nil {
		return nil, err
	}
	return &Result{}, nil
}
