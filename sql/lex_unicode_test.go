package sql

import (
	"strings"
	"testing"
)

// TestN137UnicodeLiterals: U& strings and identifiers lex as Postgres's
// scanner reads them, and each malformed form fails with Postgres's
// message (checked against PG17; every one is 42601 there).
func TestN137UnicodeLiterals(t *testing.T) {
	d := openDB(t)
	vals := []struct{ q, want string }{
		{`select U&'d\0061t\+000061'`, "data"},
		{`select u&'d!0061t' uescape '!'`, "dat"},
		{`select U&'d#0061t' /* c */ UESCAPE -- c
			'#'`, "dat"},
		{`select U&'\\'`, `\`},
		{`select U&'!!' uescape '!'`, "!"},
		{`select U&'\D83D\DE00'`, "😀"},
		{`select U&'\+00D83D\+00DE00'`, "😀"},
		{`select U&'it''s'`, "it's"},
		{"select U&'a'\n'\\0062'", "ab"},
		{`select U&'\0041' uescape E'\\'`, "A"},
		{`select U&'plain'`, "plain"},
	}
	for _, c := range vals {
		if got := exec(t, d, c.q).Rows[0][0]; got != c.want {
			t.Errorf("%s = %q, want %q", c.q, got, c.want)
		}
	}
	if r := exec(t, d, `select 1 as U&"d\0061T"`); r.Cols[0] != "daT" {
		t.Errorf("identifier: %q (a delimited identifier keeps its case)", r.Cols[0])
	}
	errs := []struct{ q, want string }{
		{`select U&'\0000'`, "invalid Unicode escape value"},
		{`select U&'\+110000'`, "invalid Unicode escape value"},
		{`select U&'\XYZW'`, "invalid Unicode escape"},
		{`select U&'a\'`, "invalid Unicode escape"},
		{`select U&'\D83D'`, "invalid Unicode surrogate pair"},
		{`select U&'\D83D\0041'`, "invalid Unicode surrogate pair"},
		{`select U&'\D83D\\'`, "invalid Unicode surrogate pair"},
		{`select U&'\DE00'`, "invalid Unicode surrogate pair"},
		{`select U&'x' UESCAPE 'ab'`, "invalid Unicode escape character"},
		{`select U&'x' UESCAPE 'F'`, "invalid Unicode escape character"},
		{`select U&'x' UESCAPE '"'`, "invalid Unicode escape character"},
		{`select U&'x' UESCAPE`, "UESCAPE must be followed by a simple string literal"},
		{`select U&""`, "zero-length delimited identifier"},
	}
	for _, c := range errs {
		_, err := d.Exec(c.q)
		if err == nil || !strings.HasPrefix(err.Error(), c.want) {
			t.Errorf("%s: %v, want %q", c.q, err, c.want)
		}
	}
	// Only at a token's start: an identifier ending in u is not one.
	exec(t, d, `create table u (menu int primary key)`)
	if _, err := d.Exec(`select menu&'x' from u`); err == nil || strings.Contains(err.Error(), "Unicode") {
		t.Errorf("menu&'x': %v", err)
	}
}
