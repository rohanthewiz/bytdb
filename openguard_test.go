package bytdb

// openguard_test.go: opening a database that does not fit in memory.
// The decisions are tested with a fake heap; TestOpenMemoryProcess then
// opens a real one, several times the size of its GOMEMLIMIT, in a child
// process (see memguard_process_test.go for why).

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/rohanthewiz/btypedb"
)

// savedUsers writes a closed database of n small rows and returns its
// path and the file's bytes.
func savedUsers(t *testing.T, n int) (string, []byte) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "test.db")
	e, err := Open(path, WithSyncNever())
	if err != nil {
		t.Fatal(err)
	}
	usersTable(t, e)
	seedUsers(t, e, n)
	if err := e.Close(); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return path, b
}

// TestOpenRefusedPastLimit: an Open that takes the heap over GOMEMLIMIT
// fails with an error an operator can act on, and costs nothing: the
// file is byte for byte what it was, the lock is free, and the same
// process can open it once there is room.
func TestOpenRefusedPastLimit(t *testing.T) {
	const n = 5 * openCheckRecords
	path, before := savedUsers(t, n)

	readings := 0
	g := newOpenGuard()
	g.sample = func() (live, limit uint64) {
		// Room for the first two checks, so that the refusal comes part-
		// way through the log; over from the third on, collection or not.
		if readings++; readings <= 2 {
			return 10 << 20, 64 << 20
		}
		return 65 << 20, 64 << 20
	}
	_, err := open(path, g)
	if !errors.Is(err, ErrOutOfMemory) {
		t.Fatalf("open: err = %v, want ErrOutOfMemory", err)
	}
	for _, want := range []string{path, "GOMEMLIMIT, 64.0 MiB", "The file is unchanged"} {
		if !strings.Contains(ErrText(err), want) {
			t.Errorf("error does not mention %q:\n%s", want, ErrText(err))
		}
	}
	// Two checks passed and a third, with its confirming reading, did not.
	if readings != 4 {
		t.Errorf("%d heap readings, want 4", readings)
	}
	if g.loaded <= 0 || g.loaded >= int64(len(before)) {
		t.Errorf("loaded = %d of %d bytes, want part of the file", g.loaded, len(before))
	}

	after, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(before, after) {
		t.Fatal("the refused open changed the file")
	}
	e, err := Open(path)
	if err != nil {
		t.Fatalf("open with room: %v", err)
	}
	defer e.Close()
	if got := len(collect(t, e.Scan("users"))); got != n {
		t.Errorf("opened with %d rows, want %d", got, n)
	}
}

// TestOpenAllowed: the cases that must not be refused.
func TestOpenAllowed(t *testing.T) {
	const limit = 100 << 20
	path, _ := savedUsers(t, 5*openCheckRecords)
	small, _ := savedUsers(t, 5)
	readings := 0
	for _, tc := range []struct {
		name string
		path string
		read func() (live, limit uint64)
	}{
		// Under the limit but over the ceiling writes are held to: the
		// operator has to get in to delete something.
		{"between the ceiling and the limit", path, func() (uint64, uint64) { return limit - 1, limit }},
		// Garbage counted as live, gone in the confirming reading.
		{"over until collected", path, func() (uint64, uint64) {
			if readings++; readings%2 == 1 {
				return limit + 1, limit
			}
			return limit - 1, limit
		}},
		{"no limit set", path, func() (uint64, uint64) { return 1 << 40, 1<<63 - 1 }},
		// The process may be full of other things; a tiny database is not
		// what would tip it over.
		{"small database, full process", small, func() (uint64, uint64) { return 2 * limit, limit }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := newOpenGuard()
			g.sample = tc.read
			e, err := open(tc.path, g)
			if err != nil {
				t.Fatalf("open: %v", err)
			}
			e.Close()
		})
	}
}

// TestOpenConfirmsSparingly: hovering at the limit does not run a full
// collection at every reading, only once per 1% of the limit loaded.
func TestOpenConfirmsSparingly(t *testing.T) {
	const limit = 100 << 20 // so 1% is 1 MiB of log
	readings, confirms := 0, 0
	inAdmit := 0 // readings taken by the current admit call
	g := newOpenGuard()
	g.sample = func() (live, gomemlimit uint64) {
		if inAdmit++; inAdmit == 1 {
			readings++
			return limit + 1, limit
		}
		confirms++ // only a confirmation reads a second time
		return limit - 1, limit
	}
	// 4 MiB of 64-byte records, so a reading every 64 KiB.
	value, decode := make([]byte, 64), g.valueCodec().Decode
	for range 4 << 20 / len(value) {
		inAdmit = 0
		if _, err := decode(value); err != nil {
			t.Fatal(err)
		}
	}
	if readings != 64 {
		t.Errorf("%d readings, want 64 (one per %d records)", readings, openCheckRecords)
	}
	if confirms != 4 {
		t.Errorf("%d confirming collections, want 4 (one per MiB)", confirms)
	}
}

// TestOpenMemoryProcess: for real, under GOMEMLIMIT.
func TestOpenMemoryProcess(t *testing.T) {
	const (
		limit   = 32 << 20
		payload = 3 * limit
		rows    = payload / memHelperRowBytes
	)
	// saved writes a database of payload bytes, perTx rows at a time.
	// Compaction is off so that the log keeps the transactions as they
	// were committed instead of being rewritten as single records.
	saved := func(t *testing.T, perTx int) string {
		path := filepath.Join(t.TempDir(), "test.db")
		e, err := Open(path, WithSyncNever(), btypedb.WithAutoCompactDisabled())
		if err != nil {
			t.Fatal(err)
		}
		usersTable(t, e)
		for id := 0; id < rows; id += perTx {
			if err := insertBatch(e, id, perTx); err != nil {
				t.Fatal(err)
			}
		}
		if err := e.Close(); err != nil {
			t.Fatal(err)
		}
		return path
	}
	path := saved(t, memHelperBatch)

	// Far too big: refused, having used little more than the limit. The
	// bound leaves room for the runtime's overshoot on a busy machine and
	// is still well under the 150 MiB or so that loading it all takes.
	//
	// The same goes for a bulk load that was one transaction. That one
	// also has to be checked whole before any of it counts, which must
	// not mean holding it: that alone would take three times the limit.
	for name, path := range map[string]string{
		"many transactions": path,
		"one transaction":   saved(t, rows),
	} {
		r := runMemHelper(t, "open", path, strconv.Itoa(limit))
		if !strings.HasPrefix(r.Err, "open: out of memory opening "+path) {
			t.Fatalf("%s: open under %d: %q, want the out of memory refusal", name, limit, r.Err)
		}
		if r.PeakTotal > limit*2 {
			t.Errorf("%s: process memory reached %d before a refusal at %d", name, r.PeakTotal, limit)
		}
	}

	// With room, to learn what it takes on this machine; then with a
	// limit 5% above that, which is under the limit but over the 90%
	// that writes are held to.
	r := runMemHelper(t, "open", path, "off")
	if r.Err != "" {
		t.Fatalf("open without a limit: %s", r.Err)
	}
	r = runMemHelper(t, "open", path, fmt.Sprint(r.Settled*105/100))
	if r.Err != "" {
		t.Fatalf("open just under the limit: %s", r.Err)
	}
	if !r.InsertRefused || !r.Deleted {
		t.Errorf("just under the limit: insert refused = %v, delete worked = %v, want both", r.InsertRefused, r.Deleted)
	}
}
