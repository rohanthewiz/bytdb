package bytdb

// seqkey_test.go: the stack-built catalog keys (N-121) are byte for byte
// the keys the variadic encoder made, which every stored sequence and
// view is filed under.

import (
	"strings"
	"testing"
)

func TestNameKeyMatchesEncode(t *testing.T) {
	names := []string{"", "s", "orders_id_seq", "Mixed Case", "naïve", "a\x00b", "\x00\x00",
		strings.Repeat("x", MaxIdentLen), strings.Repeat("y", MaxIdentLen+40)}
	for _, n := range names {
		if got, want := sqlSeqKey(n), string(mustEncode(int64(sysSeqTableID), int64(sqlSeqIndexID), n)); got != want {
			t.Errorf("sqlSeqKey(%q) = %x, want %x", n, got, want)
		}
		if got, want := viewKey(n), string(mustEncode(int64(sysViewTableID), int64(primaryIndexID), n)); got != want {
			t.Errorf("viewKey(%q) = %x, want %x", n, got, want)
		}
	}
}
