package bytdb

// memguard_process_test.go: memory pressure for real, in a child
// process. The other memory guard tests fake the heap reading, because
// filling the test binary's own heap would make every test thrash; they
// show what the guard decides, not that it decides in time. Here:
//
//	TestMemoryPressureProcess  a writer under a small GOMEMLIMIT and the
//	                           default settings is refused before its
//	                           reachable heap reaches the limit, stays
//	                           under it while it keeps trying, and
//	                           resumes after a DELETE
//	TestOpenMemoryProcess      (openguard_test.go) a database too big for
//	                           the limit is refused by Open
//	TestMemoryKillRecovers     a writer killed the way the kernel's OOM
//	                           killer does it (SIGKILL) loses nothing it
//	                           had been told was committed
//
// The kill is sent by the test rather than provoked: exhausting the
// machine to summon the real OOM killer is not something a test suite
// should do. The database cannot tell the difference, as it gets no
// chance to run anything either way. The same goes for the runtime's
// own "fatal error: out of memory", which skips every defer.

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"runtime/metrics"
	"strconv"
	"strings"
	"testing"
	"time"
)

const (
	// memHelperEnv turns TestMemoryHelperProcess into the child; its
	// value is "<mode>:<database path>".
	memHelperEnv = "BYTDB_MEM_HELPER"

	// memHelperLimit is the pressure child's GOMEMLIMIT: far above what
	// an idle test binary uses (so the data is what fills it), and small
	// enough to fill in about a second.
	memHelperLimit = 64 << 20

	memHelperRowBytes = 2 << 10 // payload per row
	memHelperBatch    = 100     // rows per pressure transaction
	memKillBatch      = 500     // rows per kill transaction, ~1 MB of log
)

// memReport is what the pressure and open children print, as JSON, when
// done.
type memReport struct {
	RowsAtRefusal int    // committed when the first insert was refused
	Rows          int    // committed at exit
	Attempts      int    // transactions tried after the first refusal
	Ceiling       uint64 // Stats.MemCeiling
	Settled       uint64 // reachable heap once the retries had stopped
	PeakTotal     uint64 // highest figure GOMEMLIMIT governs
	Resumed       bool   // inserts went through again after the DELETE
	InsertRefused bool   // open child: an insert got ErrOutOfMemory
	Deleted       bool   // open child: a delete went through
	Err           string // anything that went wrong
}

// TestMemoryHelperProcess is not a test on its own: the tests below
// re-run this binary with memHelperEnv set.
func TestMemoryHelperProcess(t *testing.T) {
	mode, path, ok := strings.Cut(os.Getenv(memHelperEnv), ":")
	if !ok {
		t.Skip("helper for the memory pressure tests")
	}
	report := func(r memReport) {
		out, _ := json.Marshal(r)
		fmt.Printf("\nreport %s\n", out)
	}
	switch mode {
	case "pressure":
		report(memPressureChild(path))
	case "open":
		report(memOpenChild(path))
	case "kill":
		memKillChild(path) // returns only on error
		os.Exit(1)
	}
	os.Exit(0)
}

// insertBatch commits rows [id, id+n), each with a memHelperRowBytes
// payload derived from its id (requireIntact checks it).
func insertBatch(e *Engine, id, n int) error {
	return e.WriteTxn(func(tx *Txn) error {
		for i := range n {
			blob := bytes.Repeat([]byte{byte(id + i)}, memHelperRowBytes)
			if err := tx.Insert("users", int64(id+i), strconv.Itoa(id+i), 1.0, true, blob); err != nil {
				return err
			}
		}
		return nil
	})
}

// governedMemory is the figure GOMEMLIMIT applies to: everything the
// runtime has mapped, less what it has handed back to the OS.
func governedMemory() uint64 {
	s := []metrics.Sample{{Name: "/memory/classes/total:bytes"}, {Name: "/memory/classes/heap/released:bytes"}}
	metrics.Read(s)
	return sampleUint64(s[0]) - sampleUint64(s[1])
}

// memOpenChild opens path, tries to insert a row and to delete the
// first one, and closes.
func memOpenChild(path string) (r memReport) {
	// Sampled from the side, because Open does not return until it has
	// finished loading.
	stop, done := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(done)
		for {
			r.PeakTotal = max(r.PeakTotal, governedMemory())
			select {
			case <-stop:
				return
			case <-time.After(time.Millisecond):
			}
		}
	}()
	e, err := Open(path, WithSyncNever())
	close(stop)
	<-done
	if err != nil {
		r.Err = "open: " + ErrText(err)
		return r
	}
	defer e.Close()
	runtime.GC()
	r.Settled = e.Stats().HeapMarked
	r.InsertRefused = errors.Is(e.Insert("users", int64(-1), "n", 1.0, true, nil), ErrOutOfMemory)
	for row, err := range e.Scan("users") {
		if err != nil {
			r.Err = "scan: " + ErrText(err)
			return r
		}
		ok, err := e.Delete("users", row.Vals[0])
		r.Deleted = ok && err == nil
		break
	}
	return r
}

func memPressureChild(path string) (r memReport) {
	fail := func(what string, err error) memReport {
		r.Err = fmt.Sprintf("%s: %v", what, err)
		return r
	}
	e, err := Open(path, WithSyncNever())
	if err != nil {
		return fail("open", err)
	}
	defer e.Close()
	if _, err := e.CreateTable("users", []Column{
		{Name: "id", Type: TInt}, {Name: "name", Type: TString}, {Name: "score", Type: TFloat},
		{Name: "active", Type: TBool}, {Name: "blob", Type: TBytes},
	}, "id"); err != nil {
		return fail("create table", err)
	}
	if _, err := e.CreateIndex("users", "users_name", false, "name"); err != nil {
		return fail("create index", err)
	}
	r.Ceiling = e.Stats().MemCeiling

	sample := func() { r.PeakTotal = max(r.PeakTotal, governedMemory()) }

	// Fill until refused. The bound is what keeps a broken guard from
	// taking the machine down: it ends the child at four times the limit.
	const maxRows = 4 * memHelperLimit / memHelperRowBytes
	next := 0
	for ; ; next += memHelperBatch {
		if next >= maxRows {
			return fail("fill", fmt.Errorf("%d rows in and never refused", next))
		}
		err := insertBatch(e, next, memHelperBatch)
		sample()
		if errors.Is(err, ErrOutOfMemory) {
			break
		}
		if err != nil {
			return fail("fill", err)
		}
	}
	r.RowsAtRefusal = next

	// Keep trying, as a client with a retry loop would. Batches may get
	// in while the reading hovers around the ceiling; the heap must not
	// creep past the limit that way.
	for stop := time.Now().Add(500 * time.Millisecond); time.Now().Before(stop); {
		r.Attempts++
		err := insertBatch(e, next, memHelperBatch)
		sample()
		if err == nil {
			next += memHelperBatch
		} else if !errors.Is(err, ErrOutOfMemory) {
			return fail("retry", err)
		}
	}

	// What the store really holds. The guard's own reading is no measure
	// of that while a writer runs: the collector counts everything
	// allocated during a cycle as reachable, so on a loaded machine,
	// where cycles are slow, the reading floats a few percent high with
	// garbage. A collection with no writer beside it has none of that.
	runtime.GC()
	r.Settled = e.Stats().HeapMarked

	// Free half, then wait for the guard to notice. It forces a
	// collection at most once a second, so this can take that long.
	kept := next / 2
	if err := e.WriteTxn(func(tx *Txn) error {
		for id := kept; id < next; id++ {
			if _, err := tx.Delete("users", int64(id)); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		return fail("delete over the ceiling", err)
	}
	r.Rows = kept
	for stop := time.Now().Add(15 * time.Second); time.Now().Before(stop); time.Sleep(5 * time.Millisecond) {
		err := insertBatch(e, kept, memHelperBatch)
		if err == nil {
			r.Rows += memHelperBatch
			r.Resumed = true
			break
		}
		if !errors.Is(err, ErrOutOfMemory) {
			return fail("insert after delete", err)
		}
	}
	sample()
	return r
}

// memKillChild commits batches until killed, printing the row total
// after each commit returns. It carries on from whatever an earlier,
// killed child left.
func memKillChild(path string) {
	e, err := Open(path) // default sync policy: acknowledged means fsynced
	if err != nil {
		fmt.Println("error", err)
		return
	}
	e.SetMemoryCeiling(-1) // nothing between this process and the OOM killer
	n := 0
	for _, err := range e.Scan("users") {
		if err != nil {
			fmt.Println("error", err)
			return
		}
		n++
	}
	// A backstop, should the parent die without killing this process.
	for range 1000 {
		if err := insertBatch(e, n, memKillBatch); err != nil {
			fmt.Println("error", err)
			return
		}
		n += memKillBatch
		fmt.Println("rows", n)
	}
}

// memHelper builds the child command. The runtime settings are fixed
// here so that the caller's environment cannot change what is tested.
func memHelper(t *testing.T, mode, path, limit string) *exec.Cmd {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	t.Cleanup(cancel) // also kills a child that is still running
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestMemoryHelperProcess$")
	cmd.Env = append(os.Environ(), memHelperEnv+"="+mode+":"+path, "GOMEMLIMIT="+limit, "GOGC=100")
	cmd.Stderr = os.Stderr
	return cmd
}

// runMemHelper runs a reporting child to its end.
func runMemHelper(t *testing.T, mode, path, limit string) (r memReport) {
	t.Helper()
	out, err := memHelper(t, mode, path, limit).Output()
	if err != nil {
		t.Fatalf("child: %v\n%s", err, out)
	}
	_, line, ok := strings.Cut(string(out), "\nreport ")
	if err := json.NewDecoder(strings.NewReader(line)).Decode(&r); !ok || err != nil {
		t.Fatalf("child printed no report (%v):\n%s", err, out)
	}
	t.Logf("%s under %s: %+v", mode, limit, r)
	return r
}

// requireIntact reopens path and checks that ids run [0, n) without a
// gap, each with its whole payload, in the table and in the index.
func requireIntact(t *testing.T, path string) (n int) {
	t.Helper()
	e, err := Open(path)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer e.Close()
	for r, err := range e.Scan("users") {
		if err != nil {
			t.Fatal(err)
		}
		if id := r.Vals[0].(int64); id != int64(n) {
			t.Fatalf("row %d has id %d", n, id)
		}
		if want := bytes.Repeat([]byte{byte(n)}, memHelperRowBytes); !bytes.Equal(r.Vals[4].([]byte), want) {
			t.Fatalf("row %d: payload damaged", n)
		}
		n++
	}
	indexed := 0
	for _, err := range e.ScanIndex("users", "users_name", nil, nil) {
		if err != nil {
			t.Fatal(err)
		}
		indexed++
	}
	if indexed != n {
		t.Fatalf("index holds %d rows, table %d", indexed, n)
	}
	return n
}

func TestMemoryPressureProcess(t *testing.T) {
	path := filepath.Join(t.TempDir(), "test.db")
	r := runMemHelper(t, "pressure", path, strconv.Itoa(memHelperLimit))
	if r.Err != "" {
		t.Fatalf("child: %s", r.Err)
	}

	// The default ceiling follows GOMEMLIMIT with nothing configured.
	if want := effectiveCeiling(0, memHelperLimit); r.Ceiling != want {
		t.Errorf("ceiling = %d, want %d", r.Ceiling, want)
	}
	// Neither too early (half the limit in payload got in) nor too late.
	if got := r.RowsAtRefusal * memHelperRowBytes; got < memHelperLimit/2 {
		t.Errorf("refused at %d payload bytes, under half the %d limit", got, memHelperLimit)
	}
	if r.Settled >= memHelperLimit {
		t.Errorf("reachable heap reached %d, past the %d limit", r.Settled, memHelperLimit)
	}
	// GOMEMLIMIT is a soft limit, and the runtime overshoots it by up to
	// a fifth here when the machine is busy. Without the guard the child
	// would end at several times the limit.
	if r.PeakTotal > memHelperLimit*3/2 {
		t.Errorf("process memory reached %d under a %d limit", r.PeakTotal, memHelperLimit)
	}
	if r.Attempts == 0 {
		t.Error("no attempts made after the refusal")
	}
	if !r.Resumed {
		t.Error("inserts still refused 15s after deleting half the rows")
	}
	if n := requireIntact(t, path); n != r.Rows {
		t.Errorf("reopened with %d rows, child had committed %d", n, r.Rows)
	}
}

func TestMemoryKillRecovers(t *testing.T) {
	path := filepath.Join(t.TempDir(), "test.db")
	e := openEngine(t, path)
	usersTable(t, e)
	if _, err := e.CreateIndex("users", "users_name", false, "name"); err != nil {
		t.Fatal(err)
	}
	if err := e.Close(); err != nil {
		t.Fatal(err)
	}

	// Three kills of one database, each a little later into the batch
	// after the last acknowledged one, so that they land at different
	// points of building, logging and syncing it. Each round also has
	// to recover what the previous kill left.
	for round, delay := range []time.Duration{0, 2 * time.Millisecond, 6 * time.Millisecond} {
		cmd := memHelper(t, "kill", path, "off")
		stdout, err := cmd.StdoutPipe()
		if err != nil {
			t.Fatal(err)
		}
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		acked, acks := 0, 0
		lines := bufio.NewScanner(stdout)
		for lines.Scan() {
			var n int
			if _, err := fmt.Sscanf(lines.Text(), "rows %d", &n); err != nil {
				if strings.HasPrefix(lines.Text(), "error") {
					t.Errorf("child: %s", lines.Text())
				}
				continue
			}
			acked = n
			// The loop goes on after the kill: commits acknowledged
			// before it landed are still in the pipe, and count.
			if acks++; acks == 5 {
				time.Sleep(delay)
				cmd.Process.Kill()
			}
		}
		if err := cmd.Wait(); err == nil {
			t.Fatal("child exited by itself instead of being killed")
		}
		if acks < 5 {
			t.Fatalf("child died after %d commits, before the kill", acks)
		}

		// Everything acknowledged is there. At most one more batch is:
		// one that committed but was killed before saying so. Never part
		// of a batch.
		n := requireIntact(t, path)
		if n != acked && n != acked+memKillBatch {
			t.Fatalf("round %d: %d rows after the kill, want %d or %d", round, n, acked, acked+memKillBatch)
		}
		t.Logf("round %d: killed after %d rows acknowledged, %d recovered", round, acked, n)
	}
}
