package replicate

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/rohanthewiz/btypedb"
	"github.com/rohanthewiz/bytdb"
)

// memStore is an in-memory Storage honoring the interface contract:
// atomic puts (a full []byte swap under lock) and lexicographically
// ordered listings.
type memStore struct {
	mu      sync.Mutex
	objects map[string][]byte
}

func newMemStore() *memStore { return &memStore{objects: map[string][]byte{}} }

func (m *memStore) Put(_ context.Context, key string, data []byte) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.objects[key] = append([]byte(nil), data...)
	return nil
}

func (m *memStore) Get(_ context.Context, key string) ([]byte, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	data, ok := m.objects[key]
	if !ok {
		return nil, fmt.Errorf("memStore: no such key %q", key)
	}
	return append([]byte(nil), data...), nil
}

func (m *memStore) List(_ context.Context, prefix string) ([]string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var keys []string
	for k := range m.objects {
		if strings.HasPrefix(k, prefix) {
			keys = append(keys, k)
		}
	}
	sort.Strings(keys)
	return keys, nil
}

func (m *memStore) Delete(_ context.Context, key string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.objects, key)
	return nil
}

func (m *memStore) count() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.objects)
}

// quietOpts returns Options tuned for tests: tiny chunks so multi-chunk
// paths are exercised, and a Logf that routes into the test log.
func quietOpts(t *testing.T) Options {
	t.Helper()
	return Options{
		MaxChunkBytes: 64, // force many chunks even for small datasets
		Logf:          func(format string, args ...any) { t.Logf(format, args...) },
	}
}

// TestEngineShipAndRestore is the end-to-end path the church-platform
// deployment will run: a relational engine takes writes, the replicator
// ships to object storage, and Restore + bytdb.Open on a fresh path
// yields the same rows.
func TestEngineShipAndRestore(t *testing.T) {
	dir := t.TempDir()
	e, err := bytdb.Open(filepath.Join(dir, "src.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer e.Close()

	if _, err := e.CreateTable("members", []bytdb.Column{
		{Name: "id", Type: bytdb.TInt},
		{Name: "name", Type: bytdb.TString},
	}, "id"); err != nil {
		t.Fatal(err)
	}
	if err := e.Insert("members", 1, "ada"); err != nil {
		t.Fatal(err)
	}

	store := newMemStore()
	r := New(e, store, quietOpts(t))
	ctx := context.Background()
	if err := r.ShipNow(ctx); err != nil {
		t.Fatal(err)
	}

	// Post-ship writes must ship incrementally on the next call.
	if err := e.Insert("members", 2, "grace"); err != nil {
		t.Fatal(err)
	}
	if err := r.ShipNow(ctx); err != nil {
		t.Fatal(err)
	}

	st := r.Status()
	if st.Generation == "" || st.Watermark == 0 || st.LastError != nil {
		t.Fatalf("bad status after ship: %+v", st)
	}

	restorePath := filepath.Join(dir, "restored.db")
	info, err := Restore(ctx, store, "", restorePath)
	if err != nil {
		t.Fatal(err)
	}
	if info.Chunks < 2 {
		t.Fatalf("expected multi-chunk restore with 64-byte chunks, got %d", info.Chunks)
	}
	if info.Bytes != st.Watermark {
		t.Fatalf("restored %d bytes, shipped watermark %d", info.Bytes, st.Watermark)
	}

	re, err := bytdb.Open(restorePath)
	if err != nil {
		t.Fatal(err)
	}
	defer re.Close()
	for id, wantName := range map[int]string{1: "ada", 2: "grace"} {
		row, ok, err := re.Get("members", id)
		if err != nil || !ok {
			t.Fatalf("restored row %d: ok=%v err=%v", id, ok, err)
		}
		if got := row.Col("name"); got != wantName {
			t.Fatalf("restored row %d name = %v, want %q", id, got, wantName)
		}
	}
}

// TestShipNowIdempotent verifies a ship with nothing new appended
// uploads nothing (object count stays flat).
func TestShipNowIdempotent(t *testing.T) {
	dir := t.TempDir()
	db, err := btypedb.Open(filepath.Join(dir, "src.db"), btypedb.StringCodec, btypedb.StringCodec)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := db.Set("k", "v"); err != nil {
		t.Fatal(err)
	}

	store := newMemStore()
	r := New(db, store, quietOpts(t))
	ctx := context.Background()
	if err := r.ShipNow(ctx); err != nil {
		t.Fatal(err)
	}
	before := store.count()
	if err := r.ShipNow(ctx); err != nil {
		t.Fatal(err)
	}
	if store.count() != before {
		t.Fatalf("idle ship changed object count: %d -> %d", before, store.count())
	}
}

// TestCompactionRollsGeneration drives a compaction between ships and
// verifies the replicator starts a new generation, that restore prefers
// it, and that pruning eventually drops old generations.
func TestCompactionRollsGeneration(t *testing.T) {
	dir := t.TempDir()
	db, err := btypedb.Open(filepath.Join(dir, "src.db"),
		btypedb.StringCodec, btypedb.StringCodec, btypedb.WithAutoCompactDisabled())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	store := newMemStore()
	opts := quietOpts(t)
	opts.RetainGenerations = 2
	r := New(db, store, opts)
	ctx := context.Background()

	if err := db.Set("a", "1"); err != nil {
		t.Fatal(err)
	}
	if err := r.ShipNow(ctx); err != nil {
		t.Fatal(err)
	}
	gen0 := r.Status().Generation

	if err := db.Set("b", "2"); err != nil {
		t.Fatal(err)
	}
	if err := db.Compact(); err != nil {
		t.Fatal(err)
	}
	if err := r.ShipNow(ctx); err != nil {
		t.Fatal(err)
	}
	gen1 := r.Status().Generation
	if gen1 == gen0 {
		t.Fatal("generation did not roll after compaction")
	}
	if !generationLess(gen0, gen1) || gen1 < gen0 {
		t.Fatalf("generation IDs not ordered: %s then %s", gen0, gen1)
	}

	restorePath := filepath.Join(dir, "restored.db")
	info, err := Restore(ctx, store, "", restorePath)
	if err != nil {
		t.Fatal(err)
	}
	if info.Generation != gen1 {
		t.Fatalf("restore used generation %s, want newest %s", info.Generation, gen1)
	}
	rdb, err := btypedb.Open(restorePath, btypedb.StringCodec, btypedb.StringCodec)
	if err != nil {
		t.Fatal(err)
	}
	defer rdb.Close()
	if v, ok := rdb.Get("b"); !ok || v != "2" {
		t.Fatalf("restored[b] = %q,%v", v, ok)
	}

	// A second compaction rolls a third generation; with
	// RetainGenerations=2, gen0 must be pruned once the roll happens.
	if err := db.Compact(); err != nil {
		t.Fatal(err)
	}
	if err := r.ShipNow(ctx); err != nil {
		t.Fatal(err)
	}
	keys, err := store.List(ctx, "gen/"+gen0+"/")
	if err != nil {
		t.Fatal(err)
	}
	if len(keys) != 0 {
		t.Fatalf("generation %s should have been pruned, still has %d objects", gen0, len(keys))
	}
}

// TestRestorePrefixIsolation verifies two databases sharing a bucket
// under different prefixes restore independently.
func TestRestorePrefixIsolation(t *testing.T) {
	dir := t.TempDir()
	store := newMemStore()
	ctx := context.Background()

	for _, site := range []string{"alpha", "beta"} {
		db, err := btypedb.Open(filepath.Join(dir, site+".db"), btypedb.StringCodec, btypedb.StringCodec)
		if err != nil {
			t.Fatal(err)
		}
		if err := db.Set("site", site); err != nil {
			t.Fatal(err)
		}
		opts := quietOpts(t)
		opts.Prefix = "sites/" + site // no trailing slash on purpose; must be normalized
		r := New(db, store, opts)
		if err := r.ShipNow(ctx); err != nil {
			t.Fatal(err)
		}
		db.Close()
	}

	for _, site := range []string{"alpha", "beta"} {
		restorePath := filepath.Join(dir, site+"-restored.db")
		if _, err := Restore(ctx, store, "sites/"+site+"/", restorePath); err != nil {
			t.Fatal(err)
		}
		rdb, err := btypedb.Open(restorePath, btypedb.StringCodec, btypedb.StringCodec)
		if err != nil {
			t.Fatal(err)
		}
		if v, ok := rdb.Get("site"); !ok || v != site {
			t.Fatalf("prefix %s restored wrong data: %q,%v", site, v, ok)
		}
		rdb.Close()
	}
}

// TestRestoreSkipsEmptyGeneration verifies restore falls back past a
// generation that never got a chunk at offset zero (source died before
// its first upload).
func TestRestoreSkipsEmptyGeneration(t *testing.T) {
	dir := t.TempDir()
	db, err := btypedb.Open(filepath.Join(dir, "src.db"), btypedb.StringCodec, btypedb.StringCodec)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := db.Set("k", "v"); err != nil {
		t.Fatal(err)
	}

	store := newMemStore()
	r := New(db, store, quietOpts(t))
	ctx := context.Background()
	if err := r.ShipNow(ctx); err != nil {
		t.Fatal(err)
	}
	goodGen := r.Status().Generation

	// A later, broken generation: its chain starts at a nonzero offset,
	// as if the first PUT never landed. Its sequence number is the next
	// one, so restore sees it first.
	brokenKey := fmt.Sprintf("gen/%s/%016x-%016x.wlog", newerGen(goodGen, "broken"), 64, 128)
	if err := store.Put(ctx, brokenKey, make([]byte, 64)); err != nil {
		t.Fatal(err)
	}

	restorePath := filepath.Join(dir, "restored.db")
	info, err := Restore(ctx, store, "", restorePath)
	if err != nil {
		t.Fatal(err)
	}
	if info.Generation != goodGen {
		t.Fatalf("restore picked %s, want fallback to %s", info.Generation, goodGen)
	}
}

// TestStartCloseLoop exercises the background loop: writes committed
// between ticks must be in the store after Close's final flush, with no
// explicit ShipNow call anywhere.
func TestStartCloseLoop(t *testing.T) {
	dir := t.TempDir()
	db, err := btypedb.Open(filepath.Join(dir, "src.db"), btypedb.StringCodec, btypedb.StringCodec)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	store := newMemStore()
	opts := quietOpts(t)
	opts.Interval = time.Hour // only Close's final flush can possibly ship
	r := New(db, store, opts)
	r.Start()

	if err := db.Set("committed-before-close", "yes"); err != nil {
		t.Fatal(err)
	}
	if err := r.Close(); err != nil {
		t.Fatal(err)
	}
	if err := r.Close(); err != nil { // Close is idempotent
		t.Fatal(err)
	}

	restorePath := filepath.Join(dir, "restored.db")
	if _, err := Restore(context.Background(), store, "", restorePath); err != nil {
		t.Fatal(err)
	}
	rdb, err := btypedb.Open(restorePath, btypedb.StringCodec, btypedb.StringCodec)
	if err != nil {
		t.Fatal(err)
	}
	defer rdb.Close()
	if v, ok := rdb.Get("committed-before-close"); !ok || v != "yes" {
		t.Fatalf("final flush lost data: %q,%v", v, ok)
	}
}

// TestRestoreNoReplica pins the empty-store behavior.
func TestRestoreNoReplica(t *testing.T) {
	_, err := Restore(context.Background(), newMemStore(), "", filepath.Join(t.TempDir(), "x.db"))
	if !errors.Is(err, ErrNoReplica) {
		t.Fatalf("err = %v, want ErrNoReplica", err)
	}
}

// TestRestoreChunkSizeMismatch verifies a corrupted chunk (size differs
// from its name's declared range) fails the restore loudly instead of
// silently splicing shifted bytes.
func TestRestoreChunkSizeMismatch(t *testing.T) {
	store := newMemStore()
	ctx := context.Background()
	key := fmt.Sprintf("gen/20990101t000000.000000000-dead/%016x-%016x.wlog", 0, 100)
	if err := store.Put(ctx, key, make([]byte, 60)); err != nil { // 40 bytes short
		t.Fatal(err)
	}
	_, err := Restore(ctx, store, "", filepath.Join(t.TempDir(), "x.db"))
	if err == nil || !strings.Contains(err.Error(), "chunk size mismatch") {
		t.Fatalf("err = %v, want chunk size mismatch", err)
	}
}

// Regression: retention used to count generations by name alone, so a
// run of incomplete (unmanifested) generations — restarts or
// compactions during slow shipping — could push the only complete,
// restorable generation past the horizon and delete it. The newest
// manifested generation must survive pruning wherever it falls.
func TestPruneKeepsNewestManifestedGeneration(t *testing.T) {
	store := newMemStore()
	ctx := context.Background()

	put := func(key string, body ...byte) {
		t.Helper()
		if len(body) == 0 {
			body = []byte("x")
		}
		if err := store.Put(ctx, key, body); err != nil {
			t.Fatal(err)
		}
	}
	putManifest := func(gen string, size int64) {
		t.Helper()
		man, err := json.Marshal(generationManifest{Generation: gen, Size: size})
		if err != nil {
			t.Fatal(err)
		}
		put(manifestKey("", gen), man...)
	}
	// genA: complete (chunk + manifest). genB, genC: partial ships that
	// died before catching up (chunks only). genD is current.
	put("gen/2026a/0000000000000000-0000000000000040.wlog")
	putManifest("2026a", 0x40)
	put("gen/2026b/0000000000000000-0000000000000010.wlog")
	put("gen/2026c/0000000000000000-0000000000000008.wlog")

	r := &Replicator{store: store, opt: Options{
		RetainGenerations: 3, // current + 2 prior by name — the window that used to evict genA
		Logf:              func(format string, args ...any) { t.Logf(format, args...) },
	}, gen: "2026d"}
	if err := r.pruneGenerations(ctx); err != nil {
		t.Fatal(err)
	}

	if keys, _ := store.List(ctx, "gen/2026a/"); len(keys) != 2 {
		t.Fatalf("the only manifested generation was pruned (has %d objects, want 2)", len(keys))
	}

	// And an old unmanifested generation is still prunable once a newer
	// manifested one exists: manifest genC, re-prune with a tight window.
	putManifest("2026c", 0x08)
	r.opt.RetainGenerations = 2 // keep only 1 prior by name (genC)
	if err := r.pruneGenerations(ctx); err != nil {
		t.Fatal(err)
	}
	if keys, _ := store.List(ctx, "gen/2026b/"); len(keys) != 0 {
		t.Fatalf("unmanifested generation should have been pruned, still has %d objects", len(keys))
	}
	if keys, _ := store.List(ctx, "gen/2026c/"); len(keys) != 2 {
		t.Fatalf("newest manifested generation was pruned (has %d objects, want 2)", len(keys))
	}
}

// TestAssembleCancelDoesNotDeadlockOrLeak (NP-03): canceling ctx before or
// during assemble must never block on <-slots and must wait for all in-flight
// fetch goroutines to finish before returning.
func TestAssembleCancelDoesNotDeadlockOrLeak(t *testing.T) {
	// Case 1: pre-canceled context (used to block forever on <-slots at i == 0).
	store := newMemStore()
	chain := []chunkRef{
		{key: "gen/g1/0000000000000000-0000000000000010.wlog", start: 0, end: 16},
		{key: "gen/g1/0000000000000010-0000000000000020.wlog", start: 16, end: 32},
	}
	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()

	done := make(chan error, 1)
	go func() {
		_, err := assemble(canceledCtx, store, "g1", chain, filepath.Join(t.TempDir(), "out.db"))
		done <- err
	}()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("pre-canceled assemble err = %v, want context.Canceled", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("assemble deadlocked on pre-canceled context")
	}

	// Case 2: cancellation mid-flight with blocked fetches must wait for
	// every fetch goroutine to exit before assemble returns.
	var inflight atomic.Int32
	started := make(chan struct{}, restoreWorkers)
	blockStore := &blockingGetStore{
		memStore: store,
		onGet: func(ctx context.Context, key string) ([]byte, error) {
			inflight.Add(1)
			defer inflight.Add(-1)
			select {
			case started <- struct{}{}:
			default:
			}
			<-ctx.Done()
			// Small delay after cancel to verify assemble waits via wg.Wait.
			time.Sleep(25 * time.Millisecond)
			return nil, ctx.Err()
		},
	}
	bigChain := make([]chunkRef, restoreWorkers+4)
	for i := range bigChain {
		bigChain[i] = chunkRef{
			key:   fmt.Sprintf("gen/g1/%016x-%016x.wlog", i*16, (i+1)*16),
			start: int64(i * 16),
			end:   int64((i + 1) * 16),
		}
	}
	midCtx, midCancel := context.WithCancel(context.Background())
	done2 := make(chan error, 1)
	go func() {
		_, err := assemble(midCtx, blockStore, "g1", bigChain, filepath.Join(t.TempDir(), "out2.db"))
		done2 <- err
	}()
	// Wait until at least one fetch is active, then cancel.
	select {
	case <-started:
	case <-time.After(3 * time.Second):
		t.Fatal("no fetch goroutine started")
	}
	midCancel()
	select {
	case err := <-done2:
		if err == nil {
			t.Fatal("expected error from canceled assemble")
		}
		if n := inflight.Load(); n != 0 {
			t.Fatalf("assemble returned with %d fetch goroutines still in flight", n)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("assemble deadlocked on mid-flight cancel")
	}
}

type blockingGetStore struct {
	*memStore
	onGet func(ctx context.Context, key string) ([]byte, error)
}

func (b *blockingGetStore) Get(ctx context.Context, key string) ([]byte, error) {
	return b.onGet(ctx, key)
}

// TestShipNowRetriesOnEpochChanged (NP-04): when compaction flips the log
// epoch between LogState and ReadLogRange, ShipNow must roll the generation
// and finish shipping in the same call (so Close's final flush never drops
// writes), and must return an error rather than nil if epoch flips persist.
func TestShipNowRetriesOnEpochChanged(t *testing.T) {
	store := newMemStore()
	src := &flakyEpochSource{
		flipsBeforeSuccess: 1,
		payload:            []byte("committed-data-after-compaction"),
	}
	r := New(src, store, Options{
		Interval: time.Hour,
		Logf:     func(format string, args ...any) { t.Logf(format, args...) },
	})
	if err := r.ShipNow(context.Background()); err != nil {
		t.Fatalf("ShipNow after single epoch flip: %v", err)
	}
	st := r.Status()
	if st.Watermark != int64(len(src.payload)) || !st.Sealed {
		t.Fatalf("after retry: watermark=%d sealed=%v, want %d true", st.Watermark, st.Sealed, len(src.payload))
	}

	// Persistent epoch flips past the bound must return an error, not nil.
	src2 := &flakyEpochSource{
		flipsBeforeSuccess: maxEpochFlips + 5,
		payload:            []byte("never-settled"),
	}
	r2 := New(src2, newMemStore(), Options{
		Interval: time.Hour,
		Logf:     func(format string, args ...any) { t.Logf(format, args...) },
	})
	err := r2.ShipNow(context.Background())
	if !errors.Is(err, btypedb.ErrEpochChanged) {
		t.Fatalf("persistent epoch flips err = %v, want ErrEpochChanged", err)
	}
}

type flakyEpochSource struct {
	epoch              uint64
	flipsBeforeSuccess int
	flips              int
	payload            []byte
}

func (s *flakyEpochSource) LogState() (uint64, int64, error) {
	if s.epoch == 0 {
		s.epoch = 1
	}
	return s.epoch, int64(len(s.payload)), nil
}

func (s *flakyEpochSource) ReadLogRange(epoch uint64, offset, maxBytes int64, dst io.Writer) (int64, error) {
	if s.flips < s.flipsBeforeSuccess {
		s.flips++
		s.epoch++
		return 0, btypedb.ErrEpochChanged
	}
	if epoch != s.epoch {
		return 0, btypedb.ErrEpochChanged
	}
	end := min(offset+maxBytes, int64(len(s.payload)))
	n, err := dst.Write(s.payload[offset:end])
	return int64(n), err
}

// TestPruneManifestFirstAndSkipBrokenManifest (NP-05):
//  1. Pruning a generation must delete manifest.json before any .wlog chunk.
//  2. A newer generation with a manifest whose chunk chain is missing or short
//     must not cause pruning to delete the only intact older generation.
func TestPruneManifestFirstAndSkipBrokenManifest(t *testing.T) {
	ctx := context.Background()
	base := newMemStore()
	var deleted []string
	store := &recordingDeleteStore{
		memStore: base,
		onDelete: func(key string) error {
			deleted = append(deleted, key)
			return nil
		},
	}

	putManifest := func(gen string, size int64) {
		t.Helper()
		man, err := json.Marshal(generationManifest{Generation: gen, Size: size})
		if err != nil {
			t.Fatal(err)
		}
		if err := base.Put(ctx, manifestKey("", gen), man); err != nil {
			t.Fatal(err)
		}
	}

	// genA: old, intact manifested generation (outside RetainGenerations window).
	_ = base.Put(ctx, "gen/2026a/0000000000000000-0000000000000040.wlog", make([]byte, 0x40))
	putManifest("2026a", 0x40)

	// genB: old generation that will be pruned (manifest + 2 chunks).
	_ = base.Put(ctx, "gen/2026b/0000000000000000-0000000000000010.wlog", make([]byte, 0x10))
	_ = base.Put(ctx, "gen/2026b/0000000000000010-0000000000000020.wlog", make([]byte, 0x10))
	putManifest("2026b", 0x40) // short of certified size -> broken, NOT protected!

	// genC: newer generation in keep window, ALSO broken (manifest says 0x40, chunk only 0x10).
	_ = base.Put(ctx, "gen/2026c/0000000000000000-0000000000000010.wlog", make([]byte, 0x10))
	putManifest("2026c", 0x40)

	r := &Replicator{store: store, opt: Options{
		RetainGenerations: 2, // keep 1 prior (genC) + current (genD)
		Logf:              func(format string, args ...any) { t.Logf(format, args...) },
	}, gen: "2026d"}

	if err := r.pruneGenerations(ctx); err != nil {
		t.Fatal(err)
	}

	// genA MUST survive because genB and genC are both short of their manifests.
	if keys, _ := base.List(ctx, "gen/2026a/"); len(keys) != 2 {
		t.Fatalf("intact older generation genA was pruned (has %d objects, want 2)", len(keys))
	}
	// genB MUST have been pruned with manifest.json deleted FIRST.
	if len(deleted) != 3 {
		t.Fatalf("deleted %v, want 3 keys from genB", deleted)
	}
	if deleted[0] != "gen/2026b/manifest.json" {
		t.Fatalf("first deleted key = %q, want manifest.json before chunks (%v)", deleted[0], deleted)
	}
}

type recordingDeleteStore struct {
	*memStore
	onDelete func(key string) error
}

func (s *recordingDeleteStore) Delete(ctx context.Context, key string) error {
	if err := s.onDelete(key); err != nil {
		return err
	}
	return s.memStore.Delete(ctx, key)
}
