package bytdb

import (
	"encoding/json"
	"errors"
	"path/filepath"
	"strings"
	"testing"

	"github.com/rohanthewiz/btypedb"
	"github.com/rohanthewiz/bytdb/tuple"
)

// writeLegacyJSONBTable rewrites table name in the layout a build before
// N-099 wrote: every jsonb key and index entry as its text as written
// (a plain string), a primary-key jsonb absent from the row value (it
// was not key-lossy then), and a descriptor at version 1. rows are the
// table's full rows, in column order, with jsonb as their text.
func writeLegacyJSONBTable(t *testing.T, e *Engine, name string, rows [][]any) {
	t.Helper()
	err := e.kv.Update(func(tx *btypedb.Tx[string, []byte]) error {
		desc, err := e.descForDDL(tx, name)
		if err != nil {
			return err
		}
		space := tableSpace(desc.ID)
		if _, err := tx.DeleteRange(string(space), string(tuple.PrefixEnd(space))); err != nil {
			return err
		}
		for _, r := range rows {
			key, err := rowKey(desc, pkValues(desc, r))
			if err != nil {
				return err
			}
			var val []byte
			for i, c := range desc.Columns {
				if r[i] == nil || desc.isPK(i) {
					continue
				}
				if val, err = tuple.AppendValue(val, int64(c.ID), r[i]); err != nil {
					return err
				}
			}
			if err := tx.Set(key, val); err != nil {
				return err
			}
			for i := range desc.Indexes {
				ek, ev, _, err := indexEntry(desc, &desc.Indexes[i], r)
				if err != nil {
					return err
				}
				if err := tx.Set(ek, ev); err != nil {
					return err
				}
			}
		}
		desc.FormatVersion = 1
		blob, err := json.Marshal(desc) // not marshalDesc, which would stamp 2
		if err != nil {
			return err
		}
		return tx.Set(descKey(desc.Name), blob)
	})
	if err != nil {
		t.Fatal(err)
	}
}

func jsonbMigrateTable(t *testing.T, e *Engine) {
	t.Helper()
	if _, err := e.CreateTable("docs", []Column{
		{Name: "k", Type: TJSONB},
		{Name: "body", Type: TJSONB},
		{Name: "tag", Type: TJSONB},
		{Name: "n", Type: TInt},
	}, "k"); err != nil {
		t.Fatal(err)
	}
	if _, err := e.CreateIndex("docs", "docs_body", false, "body"); err != nil {
		t.Fatal(err)
	}
	if _, err := e.CreateIndex("docs", "docs_n", true, "n"); err != nil {
		t.Fatal(err)
	}
	if _, err := e.CreateIndex("docs", "docs_tag", true, "tag"); err != nil {
		t.Fatal(err)
	}
}

// TestJSONBKeyMigration (N-099): a table written before jsonb keys held
// numbers in one spelling is upgraded on Open. Keys whose numbers were
// written 1.0 or 1e3 move to the new form, the text as written still
// reads back, lookups by an equal document find the row, and uniqueness
// now sees 1.0 and 1 as one value.
func TestJSONBKeyMigration(t *testing.T) {
	path := filepath.Join(t.TempDir(), "legacy.db")
	e := openEngine(t, path)
	jsonbMigrateTable(t, e)
	writeLegacyJSONBTable(t, e, "docs", [][]any{
		{`{"a":1.0}`, `[1e3]`, `"x"`, int64(1)},
		{`{"a":2}`, `[5]`, `2.50`, int64(2)}, // primary key already in key form
		{`{"a":3}`, `[7]`, `3`, int64(3)},    // nothing to change at all
	})
	if d := e.Table("docs"); d.FormatVersion != 1 {
		t.Fatalf("legacy descriptor version = %d", d.FormatVersion)
	}
	if err := e.Close(); err != nil {
		t.Fatal(err)
	}

	e = openEngine(t, path)
	defer e.Close()
	if d := e.Table("docs"); d.FormatVersion != descVersionJSONBKeys {
		t.Fatalf("upgraded descriptor version = %d, want %d", d.FormatVersion, descVersionJSONBKeys)
	}
	// The primary key, looked up in another spelling of the same value,
	// reads back as written.
	row, ok, err := e.Get("docs", `{"a":1}`)
	if err != nil || !ok {
		t.Fatalf("get {\"a\":1}: ok=%v err=%v", ok, err)
	}
	if row.Col("k") != JSONB(`{"a":1.0}`) || row.Col("body") != JSONB(`[1e3]`) {
		t.Fatalf("row read back as %#v", row.Vals)
	}
	// The secondary indexes: body by an equal document, the unique tag
	// index by 2.5, and the int index, whose entries carry the jsonb
	// primary key in their value.
	for _, c := range []struct {
		index string
		probe any
		want  JSONB
	}{
		{"docs_body", `[1000]`, `{"a":1.0}`},
		{"docs_tag", `2.5`, `{"a":2}`},
		{"docs_n", int64(1), `{"a":1.0}`},
		{"docs_n", int64(3), `{"a":3}`},
	} {
		// ScanIndex's upper bound is exclusive: scan from the probe and
		// take the first row, which is the probe's when it is there.
		var got any
		for r, err := range e.ScanIndex("docs", c.index, []any{c.probe}, nil) {
			if err != nil {
				t.Fatal(err)
			}
			got = r.Col("k")
			break
		}
		if got != c.want {
			t.Errorf("%s from %v: first row's k = %v, want %s", c.index, c.probe, got, c.want)
		}
	}
	n := 0
	for _, err := range e.Scan("docs") {
		if err != nil {
			t.Fatal(err)
		}
		n++
	}
	if n != 3 {
		t.Fatalf("%d rows after the upgrade, want 3", n)
	}
	// 1.00 is the same value as the stored 1.0: a duplicate key now.
	err = e.Insert("docs", `{"a":1.00}`, `[0]`, `"y"`, int64(9))
	if !errors.Is(err, ErrUniqueViolation) {
		t.Fatalf("insert of an equal primary key: %v", err)
	}
	err = e.Insert("docs", `{"a":9}`, `[0]`, `2.500`, int64(9))
	if !errors.Is(err, ErrUniqueViolation) {
		t.Fatalf("insert of an equal unique tag: %v", err)
	}
}

// TestJSONBKeyMigrationCollision: two documents the old build kept apart
// that are one jsonb value now cannot both stay in a unique key. Open
// fails, naming the table and the duplicate, and leaves the data as it
// was.
func TestJSONBKeyMigrationCollision(t *testing.T) {
	path := filepath.Join(t.TempDir(), "legacy.db")
	e := openEngine(t, path)
	jsonbMigrateTable(t, e)
	writeLegacyJSONBTable(t, e, "docs", [][]any{
		{`{"a":1.0}`, `[1]`, `"x"`, int64(1)},
		{`{"a":1}`, `[2]`, `"y"`, int64(2)},
	})
	if err := e.Close(); err != nil {
		t.Fatal(err)
	}
	_, err := Open(path)
	if err == nil {
		t.Fatal("Open upgraded a table holding {\"a\":1.0} and {\"a\":1} as primary keys")
	}
	msg := err.Error()
	for _, want := range []string{"N-099", "docs", "duplicated", "previous bytdb release"} {
		if !strings.Contains(msg, want) {
			t.Errorf("error lacks %q: %s", want, msg)
		}
	}
	if !errors.Is(err, ErrUniqueViolation) {
		t.Errorf("error is not a unique violation: %v", err)
	}
	// Nothing was committed: a second Open meets the same two rows.
	if _, err2 := Open(path); err2 == nil || err2.Error() != msg {
		t.Errorf("second Open: %v", err2)
	}
}

// TestJSONBKeyVersionStamp: a table gets descriptor version 2 only once
// it has jsonb in a key, so a database without one stays readable by
// builds before N-099.
func TestJSONBKeyVersionStamp(t *testing.T) {
	e := openEngine(t, filepath.Join(t.TempDir(), "v.db"))
	defer e.Close()
	if _, err := e.CreateTable("t", []Column{
		{Name: "id", Type: TInt}, {Name: "doc", Type: TJSONB},
	}, "id"); err != nil {
		t.Fatal(err)
	}
	if v := e.Table("t").FormatVersion; v != descVersionBase {
		t.Fatalf("jsonb outside any key: version %d, want %d", v, descVersionBase)
	}
	if _, err := e.CreateIndex("t", "t_doc", false, "doc"); err != nil {
		t.Fatal(err)
	}
	if v := e.Table("t").FormatVersion; v != descVersionJSONBKeys {
		t.Fatalf("jsonb in an index: version %d, want %d", v, descVersionJSONBKeys)
	}
}
