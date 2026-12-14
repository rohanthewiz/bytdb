package bytdb

// Regression tests for the engine-level parts of neon-relia-perf Phase
// 4's NP-36 polish bundle: Compact's reentrancy guard, allocator
// cleanup after a failed bump, sequence descriptor decoding, index
// names that collide with the primary key or a constraint, negative
// interval typmods, zone names in dates, and the memory guard's first
// forced GC.

import (
	"errors"
	"path/filepath"
	"strings"
	"testing"

	"github.com/rohanthewiz/btypedb"
)

// TestNP36CompactReentrant: Compact from the goroutine holding an open
// writable transaction is refused instead of deadlocking the engine.
func TestNP36CompactReentrant(t *testing.T) {
	e := openEngine(t, filepath.Join(t.TempDir(), "db"))
	defer e.Close()
	tx, err := e.Begin(true)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if err := e.Compact(); err == nil || !strings.Contains(err.Error(), "would deadlock") {
		t.Fatalf("Compact inside the goroutine's own write transaction: %v", err)
	}
	tx.Rollback()
	if err := e.Compact(); err != nil {
		t.Fatalf("Compact afterwards: %v", err)
	}
}

// TestNP36FailedBumpDropsAllocator: a bump that fails with nothing
// cached does not leave its allocator in the engine's map (the D-20
// rule nextCounterAlloc already followed).
func TestNP36FailedBumpDropsAllocator(t *testing.T) {
	e := openOCCEngine(t, filepath.Join(t.TempDir(), "db"))
	defer e.Close()
	gone := errors.New("owner gone")
	for i := range 20 {
		key := "np36-bump-" + string(rune('a'+i))
		if err := e.bumpCounterAllocTo(key, 100, "x", func(kvView) error { return gone }); !errors.Is(err, gone) {
			t.Fatalf("bump with a failing owner: %v", err)
		}
	}
	e.seqMu.Lock()
	n := len(e.seqAllocs)
	e.seqMu.Unlock()
	if n != 0 {
		t.Fatalf("%d allocators left behind by failed bumps", n)
	}
}

// TestNP36SequenceDescriptors: an unreadable sequence descriptor no
// longer truncates the listing at itself. Sequences lists every readable
// one, and ListSequences names the bad one. A descriptor from a newer
// format version is refused rather than misread.
func TestNP36SequenceDescriptors(t *testing.T) {
	e := openEngine(t, filepath.Join(t.TempDir(), "db"))
	defer e.Close()
	for _, name := range []string{"a_seq", "m_bad", "z_seq"} {
		if err := e.CreateSequence(&SeqDesc{Name: name, Start: 1, Increment: 1, Min: 1, Max: 100, Cache: 1}); err != nil {
			t.Fatal(err)
		}
	}
	corrupt := func(blob string) {
		t.Helper()
		if err := e.kv.Update(func(tx *btypedb.Tx[string, []byte]) error {
			return tx.Set(sqlSeqKey("m_bad"), []byte(blob))
		}); err != nil {
			t.Fatal(err)
		}
	}
	for _, blob := range []string{`{not json`, `{"name":"m_bad","format_version":99}`} {
		corrupt(blob)
		var names []string
		for _, sd := range e.Sequences() {
			names = append(names, sd.Name)
		}
		if strings.Join(names, ",") != "a_seq,z_seq" {
			t.Fatalf("%s: Sequences = %v, want a_seq,z_seq", blob, names)
		}
		seqs, err := e.ListSequences()
		if len(seqs) != 2 || err == nil || !strings.Contains(err.Error(), "m_bad") {
			t.Fatalf("%s: ListSequences = %d, %v", blob, len(seqs), err)
		}
	}
	if _, err := e.LookupSequence("m_bad"); err == nil || !strings.Contains(err.Error(), "newer than this bytdb") {
		t.Fatalf("future-format descriptor read: %v", err)
	}
}

// TestNP36IndexNameCollisions: an index cannot take the primary key's
// name, and a constraint-backed unique index cannot take a CHECK's.
// A plain (or IndexOnly unique) index may share a constraint's name, as
// in Postgres.
func TestNP36IndexNameCollisions(t *testing.T) {
	e := openEngine(t, filepath.Join(t.TempDir(), "db"))
	defer e.Close()
	if _, err := e.CreateTable("t", []Column{{Name: "id", Type: TInt}, {Name: "n", Type: TInt}}, "id"); err != nil {
		t.Fatal(err)
	}
	if err := e.AddCheck("t", CheckDesc{Name: "n_pos", Expr: "n > 0"}, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := e.CreateIndexSpec("t", IndexSpec{Name: "t_pkey", Cols: []IndexCol{{Name: "n"}}}); !errors.Is(err, ErrRelationExists) {
		t.Fatalf("index named t_pkey: %v", err)
	}
	if _, err := e.CreateIndexSpec("t", IndexSpec{Name: "n_pos", Unique: true, Cols: []IndexCol{{Name: "n"}}}); err == nil ||
		!strings.Contains(err.Error(), `constraint "n_pos" for relation "t" already exists`) {
		t.Fatalf("unique constraint named like a check: %v", err)
	}
	if _, err := e.CreateIndexSpec("t", IndexSpec{Name: "n_pos", Cols: []IndexCol{{Name: "n"}}}); err != nil {
		t.Fatalf("plain index named like a check: %v", err)
	}
}

// TestNP36NegativeIntervalTypmod: a negative interval type modifier is
// refused at CREATE TABLE.
func TestNP36NegativeIntervalTypmod(t *testing.T) {
	e := openEngine(t, filepath.Join(t.TempDir(), "db"))
	defer e.Close()
	_, err := e.CreateTable("t", []Column{{Name: "id", Type: TInt}, {Name: "d", Type: TInterval, IntervalTypmod: -5}}, "id")
	if err == nil || !strings.Contains(err.Error(), "must be positive") {
		t.Fatalf("negative interval typmod: %v", err)
	}
}

// TestNP36ParseDateZoneName: a date accepts and drops a trailing zone
// name, as a timestamp does.
func TestNP36ParseDateZoneName(t *testing.T) {
	want, err := ParseDate("2024-01-02")
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range []string{"2024-01-02 UTC", "2024-01-02 America/New_York", "2024-01-02 23:30:00 Europe/Paris"} {
		got, err := ParseDate(s)
		if err != nil || got != want {
			t.Errorf("ParseDate(%q) = %d, %v; want %d", s, got, err, want)
		}
	}
}

// TestNP36FirstForcedGC: a fresh engine's guard may force a collection
// at once. Its throttle reads as a full interval ago, not as one forced
// at process start.
func TestNP36FirstForcedGC(t *testing.T) {
	e := openEngine(t, filepath.Join(t.TempDir(), "db"))
	defer e.Close()
	if last := e.mem.lastForcedGC.Load(); monoNow()-last < int64(memForceGCInterval) {
		t.Fatalf("throttle %d blocks a forced GC now (%d)", last, monoNow())
	}
}
