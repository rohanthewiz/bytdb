package main

// np35_test.go: NP-35 (neon-relia-perf Phase 4) regression tests for the
// bytdb shell: dollar quotes in the statement scanner, .describe inside
// a transaction block, duplicate .import header columns, and ~ in
// .backup.

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestScanDollarQuotes: a ';' inside $$...$$ or $tag$...$tag$ does not
// end the statement, an unterminated one keeps the statement open, and
// $1 and a$b are not quotes.
func TestScanDollarQuotes(t *testing.T) {
	for _, tc := range []struct {
		src   string
		stmts []string
		open  bool
	}{
		{"select $$a;b$$; select 2;", []string{"select $$a;b$$", "select 2"}, false},
		{"select $fn$ x; $$ y; $fn$;", []string{"select $fn$ x; $$ y; $fn$"}, false},
		{"select $$a;\nb", nil, true},
		{"select $1; select a$b;", []string{"select $1", "select a$b"}, false},
		{"select $a b; x;", []string{"select $a b", "x"}, false},
	} {
		r := scanSQL(tc.src)
		if strings.Join(r.stmts, "|") != strings.Join(tc.stmts, "|") || r.open != tc.open {
			t.Errorf("%q: stmts %q open %v, want %q open %v", tc.src, r.stmts, r.open, tc.stmts, tc.open)
		}
	}
	// History flattening keeps a dollar body's newlines and spaces.
	if got := historyLine("select $$a\n  b$$,\n  1"); got != "select $$a\n  b$$, 1" {
		t.Errorf("historyLine: %q", got)
	}
}

// TestDollarQuotedStatementRuns: a dollar-quoted string spanning lines
// with ';' inside reaches the engine whole.
func TestDollarQuotedStatementRuns(t *testing.T) {
	out, errOut, code := runShell(t, ".mode list\nselect $$one;\ntwo$$ as v;\n")
	if code != 0 || !strings.Contains(out, "one;\ntwo") {
		t.Fatalf("code %d out %q err %q", code, out, errOut)
	}
}

// TestDescribeTypoKeepsBlock: a mistyped .describe inside BEGIN does
// not fail the open transaction block.
func TestDescribeTypoKeepsBlock(t *testing.T) {
	db := filepath.Join(t.TempDir(), "d.bytdb")
	out, errOut, _ := runShell(t, `
create table t (id int primary key);
begin;
insert into t values (1);
\d nosuch
insert into t values (2);
commit;
.mode list
select count(*) from t;
`, db)
	if !strings.Contains(errOut, "no such table or view: nosuch") {
		t.Errorf("missing describe error: %q", errOut)
	}
	if strings.Contains(errOut, "aborted") || !strings.HasSuffix(strings.TrimSpace(out), "2") {
		t.Fatalf("block did not survive the typo:\nout %q\nerr %q", out, errOut)
	}
}

// TestImportDuplicateHeaderColumn: two header fields naming one column
// are refused rather than one silently winning.
func TestImportDuplicateHeaderColumn(t *testing.T) {
	dir := t.TempDir()
	csvPath := filepath.Join(dir, "dup.csv")
	os.WriteFile(csvPath, []byte("id,Name,name\n1,a,b\n"), 0o644)
	_, errOut, _ := runShell(t, "create table p (id int primary key, name text);\n.import "+csvPath+" p\n",
		filepath.Join(dir, "i.bytdb"))
	if !strings.Contains(errOut, `both name column name`) {
		t.Fatalf("duplicate header column not refused: %q", errOut)
	}
}

// TestBackupExpandsHome: .backup takes ~/ like the other FILE arguments.
func TestBackupExpandsHome(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	_, errOut, code := runShell(t, "create table t (id int primary key);\n.backup ~/copy.bytdb\n",
		filepath.Join(t.TempDir(), "b.bytdb"))
	if code != 0 {
		t.Fatalf("code %d: %s", code, errOut)
	}
	if _, err := os.Stat(filepath.Join(home, "copy.bytdb")); err != nil {
		t.Fatalf("backup not written under HOME: %v", err)
	}
}

// TestCloseIsIdempotent: the SIGINT handler and run's deferred close may
// both call close; the second is a no-op.
func TestCloseIsIdempotent(t *testing.T) {
	s := newShell(os.Stdout, os.Stderr)
	if err := s.open(""); err != nil {
		t.Fatal(err)
	}
	dir := s.tempDir
	s.close()
	s.close()
	if dir != "" {
		if _, err := os.Stat(dir); !os.IsNotExist(err) {
			t.Fatalf("transient database directory left behind: %v", err)
		}
	}
}
