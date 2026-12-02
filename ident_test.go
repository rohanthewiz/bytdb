package bytdb

// N-063: generated names follow Postgres's makeObjectName, so they fit
// in 63 bytes the way Postgres shortens them. Expected names are worked
// out by hand from makeObjectName's loop, not by calling it.

import (
	"strings"
	"testing"

	"github.com/rohanthewiz/btypedb"
)

func TestMakeObjectName(t *testing.T) {
	a60, a40, b40 := strings.Repeat("a", 60), strings.Repeat("a", 40), strings.Repeat("b", 40)
	e40 := strings.Repeat("é", 40) // 80 bytes
	cases := []struct {
		n1, n2, label, want string
	}{
		{"orders", "", "pkey", "orders_pkey"},
		{"orders", "customer_id", "fkey", "orders_customer_id_fkey"},
		{"t", "a_b", "key", "t_a_b_key"},
		{"t", "", "", "t"},
		// overhead 5 (_c, _key): 58 bytes for the names, so the longer
		// one shrinks to 57.
		{a60, "c", "key", strings.Repeat("a", 57) + "_c_key"},
		// Both long: shrink the longer each step, so they meet at 29+29.
		{a40, b40, "idx", strings.Repeat("a", 29) + "_" + strings.Repeat("b", 29) + "_idx"},
		// A uniquifying digit lives in the label and costs the names a byte.
		{a60, "c", "idx1", strings.Repeat("a", 56) + "_c_idx1"},
		// UTF-8: truncated to 62 bytes first (31 é; byte 63 would split
		// one), then to 58, which is 29 é exactly.
		{e40, "", "pkey", strings.Repeat("é", 29) + "_pkey"},
		// 57 bytes for one name would end mid-character: clip to 56.
		{e40, "c", "key", strings.Repeat("é", 28) + "_c_key"},
	}
	for _, c := range cases {
		got := MakeObjectName(c.n1, c.n2, c.label)
		if got != c.want {
			t.Errorf("MakeObjectName(%q, %q, %q) = %q (%d bytes), want %q", c.n1, c.n2, c.label, got, len(got), c.want)
		}
		if len(got) > MaxIdentLen {
			t.Errorf("%q is %d bytes", got, len(got))
		}
	}
}

func TestTruncateIdentAndNameAddition(t *testing.T) {
	if got := TruncateIdent(strings.Repeat("x", 70)); got != strings.Repeat("x", 63) {
		t.Errorf("ascii: %q", got)
	}
	if got := TruncateIdent(strings.Repeat("é", 40)); got != strings.Repeat("é", 31) {
		t.Errorf("utf-8: %d bytes", len(got))
	}
	if got := TruncateIdent("short"); got != "short" {
		t.Errorf("short: %q", got)
	}
	if got := NameAddition([]string{"a", "b", "c"}); got != "a_b_c" {
		t.Errorf("join: %q", got)
	}
	// Names stop once the join reaches 64 bytes: the third is never added.
	long := strings.Repeat("x", 63)
	if got := NameAddition([]string{long, "y", "z"}); got != long+"_y" {
		t.Errorf("cap: %q", got)
	}
}

// resolveIdent's three steps (N-063): exact, then the truncation of a
// long identifier, then the one legacy name over 63 bytes that shares
// the truncation; two such legacy names resolve to neither.
func TestResolveIdent(t *testing.T) {
	x := func(p string, n int) string { return p + strings.Repeat("x", n-len(p)) }
	a63, a70, a80 := x("a", 63), x("a", 70), x("a", 80)
	cases := []struct {
		names []string
		name  string
		want  int
	}{
		{[]string{"id", "name"}, "name", 1},                             // exact
		{[]string{"id", "name"}, "nam", -1},                             // no prefix matching for short names
		{[]string{"id", a70}, a63, 1},                                   // legacy, by its truncation
		{[]string{"id", a70}, a80, 1},                                   // legacy, by another long spelling
		{[]string{a63, a70}, a63, 0},                                    // exact wins over legacy
		{[]string{a70, a63}, a80, 1},                                    // the truncated name Postgres would store wins
		{[]string{a70, a70 + "b"}, a63, -1},                             // two legacy candidates: ambiguous
		{[]string{x("a", 62), a70}, x("a", 62), 0},                      // exact
		{[]string{strings.Repeat("é", 40)}, strings.Repeat("é", 31), 0}, // UTF-8: the 62-byte truncation
	}
	for i, c := range cases {
		got := resolveIdent(c.name, len(c.names), func(j int) string { return c.names[j] })
		if got != c.want {
			t.Errorf("case %d: resolveIdent(%.10q..., %d names) = %d, want %d", i, c.name, len(c.names), got, c.want)
		}
	}
}

// The catalog lookups resolve a truncated name to a legacy long-named
// table, view or sequence; the relation namespace is searched as one;
// and a truncation two legacy relations share resolves to neither.
func TestCatalogResolvesLegacyLongNames(t *testing.T) {
	e := openEngine(t, t.TempDir()+"/x.db")
	defer e.Close()
	x := func(p string, n int) string { return p + strings.Repeat("x", n-len(p)) }
	tbl, seq := x("tbl_", 70), x("seq_", 70)
	cols := []Column{{Name: "id", Type: TInt}, {Name: x("col_", 70), Type: TString}}
	if _, err := e.CreateTable(tbl, cols, "id"); err != nil {
		t.Fatal(err)
	}
	if err := e.CreateSequence(&SeqDesc{Name: seq, Start: 1, Increment: 1, Min: 1, Max: 100, Cache: 1}); err != nil {
		t.Fatal(err)
	}
	if err := e.CreateView(x("view_", 70), "select 1", false); err != nil {
		t.Fatal(err)
	}

	d := e.Table(TruncateIdent(tbl))
	if d == nil || d.Name != tbl {
		t.Fatalf("table by truncation: %+v", d)
	}
	if d.ColIndex(TruncateIdent(x("col_", 70))) != 1 || d.ColIndex(x("col_", 75)) != 1 {
		t.Error("column by truncation")
	}
	if s := e.Sequence(TruncateIdent(seq)); s == nil || s.Name != seq {
		t.Errorf("sequence by truncation: %+v", s)
	}
	if v := e.View(TruncateIdent(x("view_", 70))); v == nil || v.Name != x("view_", 70) {
		t.Errorf("view by truncation: %+v", v)
	}
	// A truncation that belongs to a view is not a table.
	if e.Table(TruncateIdent(x("view_", 70))) != nil {
		t.Error("view resolved as a table")
	}
	// The Go API still reaches a legacy name by its exact spelling, and a
	// short name never takes the fallback.
	if e.Table(tbl) == nil || e.Table("tbl_") != nil {
		t.Error("exact or short lookup")
	}

	// A second table sharing the truncation is refused: it would make
	// both unreachable from SQL.
	if _, err := e.CreateTable(tbl+"b", cols, "id"); err == nil {
		t.Error("ambiguous create accepted")
	}
	// Built behind the guard's back (as two pre-N-063 tables could be),
	// the pair resolves to neither by the shared truncation.
	if _, err := e.CreateTable("other", cols, "id"); err != nil {
		t.Fatal(err)
	}
	err := e.updateDDL(func(tx *btypedb.Tx[string, []byte]) error {
		desc, err := e.descForDDL(tx, "other")
		if err != nil {
			return err
		}
		if _, err := tx.Delete(descKey("other")); err != nil {
			return err
		}
		desc.Name = tbl + "b"
		return writeDescIn(tx, desc.Name, desc)
	})
	if err != nil {
		t.Fatal(err)
	}
	if e.Table(TruncateIdent(tbl)) != nil {
		t.Error("ambiguous truncation resolved")
	}
	if e.Table(tbl) == nil || e.Table(tbl+"b") == nil {
		t.Error("exact names lost")
	}
}

// An exact name wins across the whole relation namespace: with a view
// named exactly <63 bytes> and a legacy table whose name begins with
// those bytes (a pair only a pre-N-063 catalog can hold, built here
// behind the guards), the 63-byte name is the view, never the table.
// The same holds within a table's constraint namespace.
func TestExactNameWinsAcrossNamespace(t *testing.T) {
	e := openEngine(t, t.TempDir()+"/x.db")
	defer e.Close()
	tbl := "tbl_" + strings.Repeat("x", 66)
	t63 := TruncateIdent(tbl)
	cols := []Column{{Name: "id", Type: TInt}}
	if _, err := e.CreateTable(tbl, cols, "id"); err != nil {
		t.Fatal(err)
	}
	if err := e.CreateView("tmpv", "select 1", false); err != nil {
		t.Fatal(err)
	}
	err := e.updateDDL(func(tx *btypedb.Tx[string, []byte]) error {
		if _, err := tx.Delete(viewKey("tmpv")); err != nil {
			return err
		}
		return tx.Set(viewKey(t63), []byte(`{"name":"`+t63+`","query":"select 1"}`))
	})
	if err != nil {
		t.Fatal(err)
	}
	if d := e.Table(t63); d != nil {
		t.Errorf("the view's exact name resolved to the legacy table %q", d.Name)
	}
	if v := e.View(t63); v == nil || v.Name != t63 {
		t.Errorf("view: %+v", v)
	}
	if d := e.Table(tbl); d == nil {
		t.Error("legacy table lost its exact name")
	}

	// Constraints: a CHECK named exactly c63 and a legacy foreign key
	// whose name begins with c63. Dropping c63 drops the CHECK.
	c70 := "con_" + strings.Repeat("y", 66)
	c63 := TruncateIdent(c70)
	d := &TableDesc{Checks: []CheckDesc{{Name: c63}}, ForeignKeys: []FKDesc{{Name: c70}}}
	if d.checkIndex(c63) != 0 || d.foreignKeyIndex(c63) != -1 {
		t.Errorf("exact CHECK: check %d, fk %d", d.checkIndex(c63), d.foreignKeyIndex(c63))
	}
	if d.foreignKeyIndex(c70) != 0 {
		t.Error("legacy foreign key by its exact name")
	}
	// Without the exact CHECK, the truncation reaches the foreign key.
	d.Checks = nil
	if d.foreignKeyIndex(c63) != 0 || !d.hasConstraint(c63) {
		t.Error("legacy foreign key by truncation")
	}
}

// Invalid UTF-8 (SQL text is not validated) clips at the byte limit
// instead of backing up through continuation bytes to an empty name.
func TestTruncateIdentInvalidUTF8(t *testing.T) {
	junk := strings.Repeat("\x80", 70)
	if got := TruncateIdent(junk); len(got) != MaxIdentLen {
		t.Errorf("continuation bytes only: %d bytes", len(got))
	}
	// A valid character straddling the cut is still dropped whole.
	s := strings.Repeat("a", 62) + "€" // 62 + 3 bytes
	if got := TruncateIdent(s); got != strings.Repeat("a", 62) {
		t.Errorf("straddling character: %q", got)
	}
}
