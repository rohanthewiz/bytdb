package bytdb

// N-063: generated names follow Postgres's makeObjectName, so they fit
// in 63 bytes the way Postgres shortens them. Expected names are worked
// out by hand from makeObjectName's loop, not by calling it.

import (
	"strings"
	"testing"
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
