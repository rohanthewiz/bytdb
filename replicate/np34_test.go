package replicate

// np34_test.go: NP-34 (neon-relia-perf Phase 4) regression tests for
// Restore (resume, manifest checks, offsets, file mode) and the
// Replicator (final flush, lifecycle, first ship, progress status,
// cancellable deletes).

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/rohanthewiz/btypedb"
)

// countingStore counts Gets per key and can fail chosen Gets once.
type countingStore struct {
	*memStore
	mu       sync.Mutex
	gets     map[string]int
	failOnce map[string]bool
}

func newCountingStore() *countingStore {
	return &countingStore{memStore: newMemStore(), gets: map[string]int{}, failOnce: map[string]bool{}}
}

func (s *countingStore) Get(ctx context.Context, key string) ([]byte, error) {
	s.mu.Lock()
	s.gets[key]++
	fail := s.failOnce[key]
	delete(s.failOnce, key)
	s.mu.Unlock()
	if fail {
		return nil, fmt.Errorf("injected: %q vanished", key)
	}
	return s.memStore.Get(ctx, key)
}

// shipSource writes rows into a fresh btypedb and ships it, returning
// the store and the chunk keys in log order.
func shipSource(t *testing.T, store Storage, rows int) {
	t.Helper()
	db, err := btypedb.Open(filepath.Join(t.TempDir(), "src.db"), btypedb.StringCodec, btypedb.StringCodec)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	for i := range rows {
		if err := db.Set(fmt.Sprintf("k%04d", i), "value"); err != nil {
			t.Fatal(err)
		}
	}
	opts := quietOpts(t)
	opts.MergeChunks = -1 // keep every shipped chunk, so the chain is long
	r := New(db, store, opts)
	if err := r.ShipNow(context.Background()); err != nil {
		t.Fatal(err)
	}
}

// TestRestoreResumesAfterVanishedChunk: a chunk that fails to download
// mid-restore makes Restore list again and continue from the bytes it
// already wrote. It used to discard the temp file and fetch everything
// again.
func TestRestoreResumesAfterVanishedChunk(t *testing.T) {
	store := newCountingStore()
	shipSource(t, store, 60)
	keys, _ := store.memStore.List(context.Background(), "gen/")
	gens, _ := listGenerations(context.Background(), store.memStore, "")
	var gen string
	for g := range gens {
		gen = g
	}
	chain, ok := contiguousChain(gens[gen])
	if !ok || len(chain) < 2*restoreWorkers+4 {
		t.Fatalf("chain of %d chunks from %d keys: too short for the test", len(chain), len(keys))
	}
	// Fail a chunk past the first download window, so everything before
	// it has certainly been written when it fails.
	victim := chain[restoreWorkers+2].key
	store.failOnce[victim] = true

	dest := filepath.Join(t.TempDir(), "restored.db")
	info, err := Restore(context.Background(), store, "", dest)
	if err != nil {
		t.Fatal(err)
	}
	if info.Chunks != len(chain) {
		t.Fatalf("RestoreInfo.Chunks = %d, want %d", info.Chunks, len(chain))
	}
	for _, ref := range chain[:restoreWorkers+2] {
		if n := store.gets[ref.key]; n != 1 {
			t.Fatalf("chunk %s before the failure was fetched %d times, want 1 (not resumed)", ref.key, n)
		}
	}
	if store.gets[victim] != 2 {
		t.Fatalf("failed chunk fetched %d times, want 2", store.gets[victim])
	}
	rdb, err := btypedb.Open(dest, btypedb.StringCodec, btypedb.StringCodec)
	if err != nil {
		t.Fatal(err)
	}
	defer rdb.Close()
	if v, ok := rdb.Get("k0059"); !ok || v != "value" {
		t.Fatalf("restored database lacks the last row: %q %v", v, ok)
	}
	// The temp file is not world-readable, and neither is the result.
	if fi, err := os.Stat(dest); err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("restored file mode %v (%v), want 0600", fi.Mode().Perm(), err)
	}
}

// TestResumeChain: trimming a chain to what is past a written offset.
func TestResumeChain(t *testing.T) {
	chain := []chunkRef{{start: 0, end: 10}, {start: 10, end: 20}, {start: 15, end: 30, skip: 5}}
	got := resumeChain(chain, 10)
	if len(got) != 2 || got[0].start != 10 || got[0].skip != 0 {
		t.Fatalf("resume at a boundary: %+v", got)
	}
	got = resumeChain(chain, 22)
	if len(got) != 1 || got[0].start != 15 || got[0].skip != 7 {
		t.Fatalf("resume inside a chunk: %+v", got)
	}
	if got := resumeChain(chain, 30); got != nil {
		t.Fatalf("resume at the end: %+v", got)
	}
	if got := resumeChain([]chunkRef{{start: 0, end: 10}, {start: 12, end: 20}}, 11); got != nil {
		t.Fatalf("resume across a gap: %+v", got)
	}
	// The input chain is not modified.
	if chain[2].skip != 5 {
		t.Fatal("resumeChain changed its input")
	}
}

// TestRestoreRetriesManifestGet: a manifest that fails to download (a
// prune racing the listing) is retried with a fresh listing, like a
// vanished chunk. It used to fail the restore.
func TestRestoreRetriesManifestGet(t *testing.T) {
	store := newCountingStore()
	shipSource(t, store, 5)
	gens, _ := listGenerations(context.Background(), store.memStore, "")
	for g := range gens {
		store.failOnce[manifestKey("", g)] = true
	}
	if _, err := Restore(context.Background(), store, "", filepath.Join(t.TempDir(), "r.db")); err != nil {
		t.Fatalf("restore with a flaky manifest: %v", err)
	}
}

// TestRestoreRejectsInvalidManifest: a manifest for another generation,
// or of size zero, certifies nothing. The generation is skipped, and
// Restore does not fall back to an uncertified chain because of it.
func TestRestoreRejectsInvalidManifest(t *testing.T) {
	for _, man := range []generationManifest{
		{Generation: "g0000000000000001-x", Size: 0},
		{Generation: "someone-else", Size: 16},
	} {
		store := newMemStore()
		ctx := context.Background()
		gen := "g0000000000000001-x"
		store.Put(ctx, "gen/"+gen+"/0000000000000000-0000000000000010.wlog", make([]byte, 16))
		data, _ := json.Marshal(man)
		store.Put(ctx, manifestKey("", gen), data)
		_, err := Restore(ctx, store, "", filepath.Join(t.TempDir(), "r.db"))
		if !errors.Is(err, ErrIncompleteReplica) {
			t.Fatalf("manifest %+v: %v, want ErrIncompleteReplica", man, err)
		}
	}
}

// TestChainIgnoresNegativeOffsets: a key with a signed hex offset is
// not a chunk. It used to parse as a negative start and claim the head
// of the chain.
func TestChainIgnoresNegativeOffsets(t *testing.T) {
	chain, ok := contiguousChain([]string{
		"gen/g/-000000000000010-0000000000000010.wlog",
		"gen/g/0000000000000000-0000000000000010.wlog",
	})
	if !ok || len(chain) != 1 || chain[0].start != 0 {
		t.Fatalf("chain %+v", chain)
	}
}

// TestFinalFlushSkipsMaintenance: the shutdown flush ships and
// certifies but deletes nothing (no prune, no merged-away deletes).
func TestFinalFlushSkipsMaintenance(t *testing.T) {
	ctx := context.Background()
	base := newMemStore()
	var deletes atomic.Int32
	store := &recordingDeleteStore{memStore: base, onDelete: func(string) error {
		deletes.Add(1)
		return nil
	}}
	// Six old manifested generations: far past the retention window.
	for i := 1; i <= 6; i++ {
		gen := fmt.Sprintf("g%016d-old", i)
		base.Put(ctx, "gen/"+gen+"/0000000000000000-0000000000000010.wlog", make([]byte, 16))
		data, _ := json.Marshal(generationManifest{Generation: gen, Size: 16})
		base.Put(ctx, manifestKey("", gen), data)
	}
	db, err := btypedb.Open(filepath.Join(t.TempDir(), "src.db"), btypedb.StringCodec, btypedb.StringCodec)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	db.Set("a", "b")
	r := New(db, store, quietOpts(t))
	if err := r.ship(ctx, true); err != nil {
		t.Fatal(err)
	}
	if n := deletes.Load(); n != 0 {
		t.Fatalf("final flush deleted %d objects", n)
	}
	if !r.Status().Sealed {
		t.Fatal("final flush did not certify the generation")
	}
	// An ordinary ship of a new process does prune.
	r2 := New(db, store, quietOpts(t))
	if err := r2.ShipNow(ctx); err != nil {
		t.Fatal(err)
	}
	if deletes.Load() == 0 {
		t.Fatal("ordinary ship pruned nothing")
	}
}

// TestStartShipsAtOnceAndLifecycleIsSafe: Start ships without waiting a
// whole Interval, a second Start is a no-op, and concurrent Closes are
// safe (run under -race).
func TestStartShipsAtOnceAndLifecycleIsSafe(t *testing.T) {
	db, err := btypedb.Open(filepath.Join(t.TempDir(), "src.db"), btypedb.StringCodec, btypedb.StringCodec)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	db.Set("a", "b")
	store := newMemStore()
	opts := quietOpts(t)
	opts.Interval = time.Hour
	r := New(db, store, opts)
	r.Start()
	r.Start() // no second Run
	deadline := time.Now().Add(5 * time.Second)
	for store.count() == 0 {
		if time.Now().After(deadline) {
			t.Fatal("nothing shipped within 5s of Start under a 1h interval")
		}
		time.Sleep(10 * time.Millisecond)
	}
	var wg sync.WaitGroup
	for range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			r.Close()
		}()
	}
	wg.Wait()
	r.Start() // a stopped replicator can start again
	r.Close()
}

// failingPutStore fails Puts while fail is set.
type failingPutStore struct {
	*memStore
	fail atomic.Bool
}

func (s *failingPutStore) Put(ctx context.Context, key string, data []byte) error {
	if s.fail.Load() {
		return errors.New("injected put failure")
	}
	return s.memStore.Put(ctx, key, data)
}

// TestStatusProgress: ConsecutiveErrors counts failed ships since the
// last success, and LastProgressTime moves only when the replica does.
func TestStatusProgress(t *testing.T) {
	db, err := btypedb.Open(filepath.Join(t.TempDir(), "src.db"), btypedb.StringCodec, btypedb.StringCodec)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	store := &failingPutStore{memStore: newMemStore()}
	r := New(db, store, quietOpts(t))
	ctx := context.Background()
	db.Set("a", "b")
	if err := r.ShipNow(ctx); err != nil {
		t.Fatal(err)
	}
	st := r.Status()
	if st.ConsecutiveErrors != 0 || st.LastProgressTime.IsZero() {
		t.Fatalf("after a good ship: %+v", st)
	}
	progressed := st.LastProgressTime
	store.fail.Store(true)
	db.Set("c", "d")
	for range 2 {
		if err := r.ShipNow(ctx); err == nil {
			t.Fatal("ship succeeded against a failing store")
		}
	}
	st = r.Status()
	if st.ConsecutiveErrors != 2 || st.LagBytes == 0 || !st.LastProgressTime.Equal(progressed) {
		t.Fatalf("after two failed ships: errors %d lag %d progress moved %v",
			st.ConsecutiveErrors, st.LagBytes, !st.LastProgressTime.Equal(progressed))
	}
	store.fail.Store(false)
	if err := r.ShipNow(ctx); err != nil {
		t.Fatal(err)
	}
	if st = r.Status(); st.ConsecutiveErrors != 0 || !st.LastProgressTime.After(progressed) {
		t.Fatalf("after recovery: %+v", st)
	}
}

// TestPruneStopsOnCanceledContext: a canceled ship issues no deletes,
// rather than one doomed request per object.
func TestPruneStopsOnCanceledContext(t *testing.T) {
	ctx := context.Background()
	base := newMemStore()
	var deletes atomic.Int32
	store := &recordingDeleteStore{memStore: base, onDelete: func(string) error {
		deletes.Add(1)
		return nil
	}}
	for i := 1; i <= 5; i++ {
		gen := fmt.Sprintf("g%016d-old", i)
		for c := range 4 {
			base.Put(ctx, fmt.Sprintf("gen/%s/%016x-%016x.wlog", gen, c*16, (c+1)*16), make([]byte, 16))
		}
	}
	byGen, _ := listGenerations(ctx, base, "")
	r := &Replicator{store: store, opt: Options{RetainGenerations: 2, OpTimeout: time.Second,
		Logf: func(string, ...any) {}}, gen: "g0000000000000009-new"}
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	if err := r.pruneListed(canceled, byGen); !errors.Is(err, context.Canceled) {
		t.Fatalf("prune under a canceled context: %v", err)
	}
	if n := deletes.Load(); n != 0 {
		t.Fatalf("%d deletes issued under a canceled context", n)
	}
}
