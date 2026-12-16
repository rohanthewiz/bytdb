package main

// Tests behind NP-50's shell pieces: batched .import (against the same
// import run one record per statement, and the exact line of a bad
// record inside a batch), the batch sizing and SQL, the once-compiled
// view-order matchers, and the streamed export modes.

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/rohanthewiz/bytdb"
)

// np50CSV writes a CSV of n records (id, name, score, flag, note), with
// empty fields (NULL) and quoting sprinkled through, and returns its
// path.
func np50CSV(t *testing.T, dir, name string, n int, bad map[int]string) string {
	t.Helper()
	var b strings.Builder
	b.WriteString("id,name,score,flag,note\n")
	for i := 1; i <= n; i++ {
		score := fmt.Sprintf("%d.25", i)
		if i%7 == 0 {
			score = ""
		}
		if v, ok := bad[i]; ok {
			score = v
		}
		note := ""
		if i%5 == 0 {
			note = fmt.Sprintf("\"has, comma %d\"", i)
		}
		fmt.Fprintf(&b, "%d,n%d,%s,%v,%s\n", i, i, score, i%2 == 0, note)
	}
	p := filepath.Join(dir, name)
	if err := os.WriteFile(p, []byte(b.String()), 0o644); err != nil {
		t.Fatal(err)
	}
	return p
}

// TestNP50ImportBatchedMatchesSingle: the batched import stores exactly
// what one INSERT per record stores (two full batches and a tail, into
// a new table and into an existing one), and its count is right.
func TestNP50ImportBatchedMatchesSingle(t *testing.T) {
	dir := t.TempDir()
	db := filepath.Join(dir, "app.bytdb")
	csv := np50CSV(t, dir, "rows.csv", 300, nil)
	defer func(n int) { importBatchRows = n }(importBatchRows)

	dump := func(table string) string {
		out, errOut, code := runShell(t, ".mode list\nSELECT * FROM "+table+" ORDER BY id;\n", db)
		if code != 0 {
			t.Fatalf("%s: %s", table, errOut)
		}
		return out
	}
	var outs []string
	for _, batch := range []int{128, 1} {
		importBatchRows = batch
		table := fmt.Sprintf("t%d", batch)
		existing := table + "_e"
		out, errOut, code := runShell(t, "CREATE TABLE "+existing+
			" (id int primary key, name text, score float, flag bool, note text);\n"+
			".import "+csv+" "+table+"\n.import "+csv+" "+existing+"\n", db)
		if code != 0 {
			t.Fatalf("batch %d: %s", batch, errOut)
		}
		mustContain(t, out, "imported 300 rows into "+table+" (created; primary key id)",
			"imported 300 rows into "+existing+"\n")
		outs = append(outs, dump(table), dump(existing))
	}
	if outs[0] != outs[2] || outs[1] != outs[3] {
		t.Fatalf("batched and single-record imports differ:\n%.500s\n---\n%.500s", outs[0], outs[2])
	}
	if !strings.Contains(outs[0], "300|n300|300.25|true|has, comma 300\n") ||
		!strings.Contains(outs[0], "7|n7||false|\n") {
		t.Fatalf("unexpected rows:\n%.400s", outs[0])
	}
}

// TestNP50ImportBadRecordInBatch: a record that fails inside a full
// batch is reported by its own line, the whole import rolls back, and
// nothing of it stays in the existing table it ran into.
func TestNP50ImportBadRecordInBatch(t *testing.T) {
	dir := t.TempDir()
	db := filepath.Join(dir, "app.bytdb")
	good := np50CSV(t, dir, "good.csv", 50, nil)
	// Record 200 is file line 201 (the header is line 1); it falls in the
	// second batch of 128.
	bad := np50CSV(t, dir, "bad.csv", 300, map[int]string{200: "not-a-number"})
	out, errOut, code := runShell(t, `
.import `+good+` t
DELETE FROM t;
INSERT INTO t (id, name) VALUES (-1, 'kept');
.import `+bad+` t
.mode list
SELECT 'count=' || count(*) FROM t;
`, db)
	if code != 1 {
		t.Fatalf("code %d, want 1; %s", code, errOut)
	}
	mustContain(t, errOut, "line 201:")
	if strings.Contains(errOut, "line 129") || strings.Contains(errOut, "line 257") {
		t.Fatalf("error names the batch's first line, not the record's:\n%s", errOut)
	}
	mustContain(t, out, "count=1\n") // only the row from before the import
}

// TestNP50ImportInUserBlock: batches run under savepoints inside the
// user's own block, which then commits them; a user savepoint of the
// same name survives the import.
func TestNP50ImportInUserBlock(t *testing.T) {
	dir := t.TempDir()
	db := filepath.Join(dir, "app.bytdb")
	first := np50CSV(t, dir, "first.csv", 5, nil)
	rows := np50CSV(t, dir, "rows.csv", 300, nil)
	out, errOut, code := runShell(t, `
.import `+first+` t
DELETE FROM t;
BEGIN;
INSERT INTO t (id, name) VALUES (1000, 'before');
SAVEPOINT bytdb_import_batch;
.import `+rows+` t
ROLLBACK TO SAVEPOINT bytdb_import_batch;
COMMIT;
.mode list
SELECT 'count=' || count(*) FROM t;
`, db)
	if code != 0 {
		t.Fatalf("code %d: %s", code, errOut)
	}
	// ROLLBACK TO the user's savepoint undid the import, keeping the row
	// inserted before it: the import's own savepoints never replaced it.
	mustContain(t, out, "imported 300 rows into t", "count=1\n")
}

// TestNP50ImportBatchSizing: batches shrink for wide tables so one
// INSERT stays under 65,535 parameters, never below one record.
func TestNP50ImportBatchSizing(t *testing.T) {
	for _, tc := range []struct{ cols, want int }{
		{0, 1}, {1, 128}, {4, 128}, {512, 127}, {1000, 65}, {65_535, 1}, {70_000, 1},
	} {
		if got := importBatch(tc.cols); got != tc.want {
			t.Errorf("importBatch(%d) = %d, want %d", tc.cols, got, tc.want)
		}
	}
	got := importInsertSQL("t", []string{"a", "B c"}, 2)
	if want := `INSERT INTO t (a, "B c") VALUES ($1, $2), ($3, $4)`; got != want {
		t.Errorf("importInsertSQL = %q, want %q", got, want)
	}
}

// TestNP50OrderViews: with the matchers compiled once, views still come
// out after everything they mention, a dependency chain declared in
// reverse included.
func TestNP50OrderViews(t *testing.T) {
	views := []bytdb.ViewDesc{
		{Name: "v3", Query: "select * from v2 join \"v1\" using (id)"},
		{Name: "v2", Query: "SELECT * FROM V1"},
		{Name: "v1", Query: "select id from t"},
		{Name: "v10", Query: "select 'v3' as s"}, // a name inside a literal: harmless
	}
	var got []string
	for _, v := range orderViews(views) {
		got = append(got, v.Name)
	}
	pos := map[string]int{}
	for i, n := range got {
		pos[n] = i
	}
	for _, v := range views {
		for _, o := range views {
			if o.Name != v.Name && mentions(v.Query, o.Name) && pos[o.Name] > pos[v.Name] {
				t.Errorf("%s comes before %s, which it mentions (order %v)", v.Name, o.Name, got)
			}
		}
	}
	if len(got) != len(views) {
		t.Fatalf("order %v", got)
	}
}

// countingWriter counts Write calls.
type countingWriter struct {
	strings.Builder
	writes int
}

func (w *countingWriter) Write(p []byte) (int, error) {
	w.writes++
	return w.Builder.Write(p)
}

// TestNP50ExportsStream: the export modes write a large result in
// buffer-sized pieces rather than one string at the end, and the pieces
// add up to the same output a small buffer-free result shows.
func TestNP50ExportsStream(t *testing.T) {
	rs := &resultSet{cols: []string{"id", "name"}, types: []bytdb.ColType{bytdb.TInt, bytdb.TString}}
	for i := range 20_000 {
		rs.rows = append(rs.rows, []any{int64(i), fmt.Sprintf("name-%d", i)})
	}
	for _, mode := range []string{"markdown", "list", "line", "json", "jsonlines", "html", "insert"} {
		w := &countingWriter{}
		o := renderOpts{mode: mode, headers: true, null: "NULL", colSep: "|", rowSep: "\n", insertTable: "t"}
		if err := render(w, rs, o); err != nil {
			t.Fatal(err)
		}
		if w.writes < 2 {
			t.Errorf("%s: %d bytes in %d write(s), want them streamed", mode, w.Len(), w.writes)
		}
		if !strings.Contains(w.String(), "19999") {
			t.Errorf("%s: the last row is missing", mode)
		}
		// One row rendered alone is a prefix-compatible piece of the same
		// format: check the last row's rendering appears verbatim.
		one := &resultSet{cols: rs.cols, types: rs.types, rows: rs.rows[len(rs.rows)-1:]}
		var b strings.Builder
		if err := render(&b, one, o); err != nil {
			t.Fatal(err)
		}
		if mode == "list" || mode == "insert" || mode == "jsonlines" {
			last := b.String()
			if mode == "list" {
				last = last[strings.Index(last, "\n")+1:] // drop the header
			}
			if !strings.HasSuffix(w.String(), last) {
				t.Errorf("%s: the streamed output does not end with %q", mode, last)
			}
		}
	}
}
