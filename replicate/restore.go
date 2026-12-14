package replicate

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/rohanthewiz/btypedb"
	"github.com/rohanthewiz/serr"
)

// ErrNoReplica is returned by Restore when the store holds no
// restorable generation under the given prefix. Test with errors.Is.
var ErrNoReplica = errors.New("replicate: no restorable generation found")

// ErrIncompleteReplica is returned by Restore when the store holds
// generations that were certified complete (they carry a manifest) but
// every one is now missing chunks below its certified size — the store
// has lost data. Restore refuses to silently roll back to a truncated
// fragment in that case; the operator must investigate the missing
// objects. Test with errors.Is.
var ErrIncompleteReplica = errors.New("replicate: all complete generations are missing chunks")

// RestoreInfo describes what a Restore produced.
type RestoreInfo struct {
	Generation string // generation the file was assembled from
	Bytes      int64  // size of the restored database file
	Chunks     int    // number of objects concatenated
}

// Restore assembles the newest complete generation under prefix into a
// database file at destPath, atomically (temp file + fsync + rename).
// Opening the result with bytdb.Open / btypedb.Open yields every
// transaction that had been shipped when the source last uploaded —
// the replay machinery treats the file exactly like a crash-recovered
// local one.
//
// "Complete" is authoritative, not inferred: the replicator writes a
// per-generation manifest the first time a generation is shipped in full,
// and refreshes it as the generation grows. Restore prefers the newest
// generation that carries a manifest and whose chunk chain still reaches
// its certified size, downloading nothing until the choice is made. This
// is what stops a barely-started generation from a fresh compaction — its
// chain begins at zero and so looks restorable — from silently shadowing
// a complete older one (a roll-backward).
//
// Selection, newest-first:
//
//   - A manifested generation whose contiguous-from-zero chain reaches at
//     least the certified size is restored (its full chain, which may
//     extend past the certified point with a valid torn tail).
//   - A manifested generation whose chain falls short of its certified
//     size has lost chunks; it is skipped for an older complete one.
//   - If manifests exist but every one is short, Restore fails with
//     ErrIncompleteReplica rather than restore a truncated fragment.
//   - If no generation carries a manifest at all (a store written before
//     manifests, or one where nothing has caught up yet), Restore falls
//     back to the legacy best-effort rule: the newest contiguous-from-zero
//     chain, which offers no completeness guarantee.
//
// destPath must not be a live database: Restore takes the database lock
// on it (btypedb.AcquireLock — the same lock Open holds) and fails with
// btypedb.ErrLocked (== bytdb.ErrLocked) if an engine has it open.
// Renaming the restored file over a live one would leave that engine
// appending to the unlinked original, so everything it wrote afterwards
// would vanish at its next open. The lock is taken before anything is
// downloaded, so a refusal is immediate, and held until the rename, so
// no engine can open destPath mid-restore and be swapped out from under.
func Restore(ctx context.Context, store Storage, prefix, destPath string) (*RestoreInfo, error) {
	lock, err := btypedb.AcquireLock(destPath)
	if err != nil {
		return nil, serr.Wrap(err, "op", "restore")
	}
	defer lock.Close()

	if prefix != "" && !strings.HasSuffix(prefix, "/") {
		prefix += "/"
	}
	// A restore can run while the source still replicates (restoring a
	// copy elsewhere, say). The replicator deletes objects — whole
	// generations when it prunes, merged-away chunks after a grace
	// period — so a chunk (or manifest) chosen from the listing can be
	// gone by the time it is fetched. The selection is then stale, not
	// the store broken: list again and choose afresh.
	//
	// A retry resumes what the failed pass downloaded (NP-34). The bytes
	// of a generation never change, so when the new listing picks the
	// same generation, assembly continues at the byte it stopped at
	// instead of discarding the temp file. A multi-GB restore that lost
	// one merged-away chunk near the end used to start over from zero.
	// A different generation starts over.
	var part *partialFile
	defer func() {
		if part != nil {
			part.discard() // the retries ran out, or a permanent error
		}
	}()
	for attempt := 1; ; attempt++ {
		info, err := restoreOnce(ctx, store, prefix, destPath, &part)
		var gone *chunkGetError
		if err != nil && errors.As(err, &gone) && attempt < maxRestoreAttempts && ctx.Err() == nil {
			continue
		}
		return info, err
	}
}

// maxRestoreAttempts bounds Restore's list-select-assemble passes. Each
// retry follows an object vanishing under a live replicator, and the
// S3 client has already retried the request itself, so a few passes
// are plenty. Resuming makes each one cheap.
const maxRestoreAttempts = 3

// listContext bounds one whole listing. A listing is many requests, one
// per page, and each page is bounded by the store client itself
// (s3.Config.PageTimeout, NP-34). This outer bound only keeps a store
// without per-request bounds from hanging forever, so it is generous: a
// listing used to share one 30s operation timeout across every page, and
// a large bucket could not finish listing at all.
func listContext(ctx context.Context, base time.Duration) (context.Context, context.CancelFunc) {
	if base < 0 {
		return ctx, func() {}
	}
	return context.WithTimeout(ctx, base*listTimeoutFactor)
}

// listTimeoutFactor scales the operation timeout into listContext's
// bound: 10 minutes at the default 30s.
const listTimeoutFactor = 20

// restoreOnce is one list-select-assemble pass of Restore. part carries
// a previous pass's partial download between passes (see Restore).
func restoreOnce(ctx context.Context, store Storage, prefix, destPath string, part **partialFile) (*RestoreInfo, error) {
	lctx, cancel := listContext(ctx, defaultOpTimeout)
	byGen, err := listGenerations(lctx, store, prefix)
	cancel()
	if err != nil {
		return nil, err
	}
	gens := make([]string, 0, len(byGen))
	for g := range byGen {
		gens = append(gens, g)
	}
	// Newest first, by sequence number (see newGenerationID): ordering by
	// name compared wall-clock timestamps, and a clock stepped backwards
	// made a stale generation look newest (deep-look D-34).
	sortGenerations(gens)
	slices.Reverse(gens)

	// Pass 1: the newest complete (manifested) generation.
	sawManifest := false
	for _, gen := range gens {
		keys := byGen[gen]
		if !slices.Contains(keys, manifestKey(prefix, gen)) {
			continue // never certified complete; considered only in pass 2
		}
		sawManifest = true
		man, err := loadManifest(ctx, store, prefix, gen)
		if err != nil {
			// A failed Get is retried with a fresh listing (NP-34). It is
			// usually a prune that deleted the generation after the
			// listing, which makes the selection stale, the same case as a
			// vanished chunk. It used to fail the restore outright. A
			// manifest that fetched but does not parse is a real fault
			// and is surfaced.
			return nil, serr.Wrap(err, "generation", gen)
		}
		// A manifest must describe its own generation and a non-empty
		// log (NP-34). The replicator writes it only after shipping
		// bytes, under its own generation's key. A size of zero would
		// certify any chain, and a foreign generation's manifest (a copied
		// directory, say) certifies nothing about this one. Such a
		// generation is skipped, but it still counts as manifested, so
		// Restore will not fall back to an uncertified chain because of it.
		if man.Size <= 0 || man.Generation != gen {
			continue
		}
		chain, ok := contiguousChain(keys)
		if !ok {
			continue // manifested but the chain no longer starts at zero
		}
		if end := chain[len(chain)-1].end; end < man.Size {
			// Certified to man.Size but the chain is short: chunks below the
			// certified point are gone. Prefer an older complete generation.
			continue
		}
		info, err := assembleFrom(ctx, store, gen, chain, destPath, part)
		if err != nil {
			return nil, serr.Wrap(err, "generation", gen)
		}
		return info, nil
	}

	// Pass 2: fallback only when nothing was ever certified complete.
	// With manifests present but all short, refuse rather than roll back.
	if !sawManifest {
		for _, gen := range gens {
			chain, ok := contiguousChain(byGen[gen])
			if !ok {
				continue
			}
			info, err := assembleFrom(ctx, store, gen, chain, destPath, part)
			if err != nil {
				return nil, serr.Wrap(err, "generation", gen)
			}
			return info, nil
		}
		return nil, serr.Wrap(ErrNoReplica, "prefix", prefix, "generationsSeen", strconv.Itoa(len(gens)))
	}
	return nil, serr.Wrap(ErrIncompleteReplica, "prefix", prefix, "generationsSeen", strconv.Itoa(len(gens)))
}

// chunkGetError marks a failed download of an object the listing named
// (a chunk or, since NP-34, a manifest): the one failure Restore retries
// with a fresh listing.
type chunkGetError struct {
	key string
	err error
}

func (e *chunkGetError) Error() string { return "get chunk " + e.key + ": " + e.err.Error() }
func (e *chunkGetError) Unwrap() error { return e.err }

// loadManifest downloads and parses a generation's completeness marker.
// Only called for generations whose listing already showed the manifest
// key, so a Get error here is a genuine store failure.
func loadManifest(ctx context.Context, store Storage, prefix, gen string) (*generationManifest, error) {
	ctx, cancel := opContext(ctx, defaultOpTimeout, defaultMinTransferRate, 0)
	defer cancel()
	key := manifestKey(prefix, gen)
	data, err := store.Get(ctx, key)
	if err != nil {
		return nil, &chunkGetError{key: key, err: serr.Wrap(err, "op", "get manifest")}
	}
	var man generationManifest
	if err := json.Unmarshal(data, &man); err != nil {
		return nil, serr.Wrap(err, "op", "parse manifest")
	}
	return &man, nil
}

// chunkRef is one parsed chunk key.
type chunkRef struct {
	key        string
	start, end int64
	// skip is how many leading bytes of this chunk the previous chunk in
	// the chain already covers; assemble writes data[skip:]. Non-zero
	// only when two shipped chunks overlap (see contiguousChain).
	skip int64
}

// contiguousChain parses the chunk keys of one generation and returns
// the chain that covers the log from offset zero as far as possible. A
// missing first chunk means the generation never became restorable
// (ok=false); a gap later in the chain truncates it there — everything
// before the gap is still a valid database prefix, exactly like a torn
// tail.
//
// Chunks of one generation can overlap. A chunk's key embeds its end
// offset, and the end depends on how much log existed when it was read.
// If a PUT is stored but the replicator sees an error (an ambiguous
// failure: timeout after the store committed), the watermark stays put;
// if the log grows before the retry, the retry ships [w, S2) beside the
// stored [w, S1). Both start at w. The chain used to break on the
// second chunk with the same start, so the generation restored short of
// its manifest and Restore silently fell back to an older generation
// (deep-look D-05). At each point the chain now takes, among the chunks
// starting at or before it, the one reaching furthest, and records how
// much of it is already covered:
//
//	stored:   [0 ──────── S1)            ambiguous PUT, really stored
//	          [0 ─────────────── S2)     retry after the log grew
//	                             [S2 ── S3)
//	chain:    [0 ─────────────── S2)[S2 ── S3)     ([0,S1) is redundant)
//
// Overlapping chunks of one generation are byte-identical over the
// overlap by construction — a generation is one log epoch, and the log
// is append-only within an epoch — so trimming is safe; assemble checks
// lengths, not content.
func contiguousChain(keys []string) (chain []chunkRef, ok bool) {
	refs := make([]chunkRef, 0, len(keys))
	for _, k := range keys {
		base := k[strings.LastIndexByte(k, '/')+1:]
		name, isChunk := strings.CutSuffix(base, ".wlog")
		if !isChunk {
			continue
		}
		startHex, endHex, found := strings.Cut(name, "-")
		if !found {
			continue
		}
		start, err1 := strconv.ParseInt(startHex, 16, 64)
		end, err2 := strconv.ParseInt(endHex, 16, 64)
		// ParseInt takes a sign, so "-10" parsed as a negative offset
		// (NP-34). The replicator never writes one. A key that has one
		// (a stray object, a hand-made name) would sort first, claim the
		// chain's start, and break the length arithmetic below.
		if err1 != nil || err2 != nil || start < 0 || end <= start {
			continue
		}
		refs = append(refs, chunkRef{key: k, start: start, end: end})
	}
	sort.Slice(refs, func(i, j int) bool { return refs[i].start < refs[j].start })

	var next int64
	i := 0
	for {
		// Every chunk starting at or before next is a candidate; the one
		// reaching furthest extends the chain. Chunks it covers entirely
		// are redundant and dropped.
		best := -1
		for ; i < len(refs) && refs[i].start <= next; i++ {
			if refs[i].end > next && (best < 0 || refs[i].end > refs[best].end) {
				best = i
			}
		}
		if best < 0 {
			break // gap (or end of chunks); the chain ends here
		}
		ref := refs[best]
		ref.skip = next - ref.start
		chain = append(chain, ref)
		next = ref.end
	}
	return chain, len(chain) > 0
}

// restoreWorkers is how many chunk downloads run at once. Downloads
// overlap; writes stay in chain order. Memory is bounded by the window:
// at most restoreWorkers chunks are fetched but not yet written.
const restoreWorkers = 6

// assemble downloads a validated chain into destPath via a temp file,
// fsyncing before the rename so a crash mid-restore never leaves a
// plausible-looking partial database — the same dance btypedb's own
// Backup and Compact do.
//
// Chunks download in parallel (deep-look D-34: a generation of
// thousands of small chunks restored one round trip at a time) and are
// written strictly in order:
//
//	dispatcher ──► slot (≤ restoreWorkers) ──► fetch goroutine ──► results[i]
//	writer:  results[0], results[1], ...  in order, releasing a slot per chunk
//
// A slot is released when the writer consumes chunk i, not when chunk i
// arrives, so a slow early chunk stalls new downloads instead of letting
// later chunks pile up in memory.
func assemble(ctx context.Context, store Storage, gen string, chain []chunkRef, destPath string) (*RestoreInfo, error) {
	return assembleFrom(ctx, store, gen, chain, destPath, nil)
}

// partialFile is a restore temp file a failed pass leaves for the next
// one: the bytes [0, total) of generation gen, written and in order.
type partialFile struct {
	gen    string
	path   string
	tmp    *os.File
	total  int64
	chunks int // objects written so far, across passes, for RestoreInfo
}

func (p *partialFile) discard() {
	p.tmp.Close()
	os.Remove(p.path)
}

// resumeChain trims a chain to what remains past offset total: the
// chunks that end beyond it, the first of them skipping the bytes it
// shares with what is written. nil when the chain does not reach past
// total, which means the partial file cannot be continued from it.
func resumeChain(chain []chunkRef, total int64) []chunkRef {
	for i, ref := range chain {
		if ref.end <= total {
			continue
		}
		if ref.start > total {
			return nil // a gap at total: nothing continues the file
		}
		out := slices.Clone(chain[i:])
		out[0].skip = total - out[0].start
		return out
	}
	return nil
}

// assembleFrom is assemble that can resume. part, when non-nil, carries
// a partial download between Restore's passes. A partial file of the
// same generation is continued from its end. Any other partial file is
// discarded and the download starts afresh. If a chunk download fails,
// what was written so far stays in *part for the next pass. Any other
// failure discards it.
func assembleFrom(ctx context.Context, store Storage, gen string, chain []chunkRef, destPath string, part **partialFile) (*RestoreInfo, error) {
	var p *partialFile
	if part != nil && *part != nil {
		if prev := *part; prev.gen == gen {
			if rest := resumeChain(chain, prev.total); rest != nil {
				p, chain = prev, rest
			}
		}
		if p == nil {
			(*part).discard()
		}
		*part = nil
	}
	if p == nil {
		tmpPath := destPath + ".restore-tmp"
		// 0600, not os.Create's 0666 (NP-34): the file is the whole
		// database, readable by any local user until the rename. The
		// restored file keeps the mode, and a database (encrypted or
		// not) has no reason to be world-readable.
		tmp, err := os.OpenFile(tmpPath, os.O_RDWR|os.O_CREATE|os.O_TRUNC, 0o600)
		if err != nil {
			return nil, serr.Wrap(err, "path", tmpPath)
		}
		p = &partialFile{gen: gen, path: tmpPath, tmp: tmp}
	}
	tmp, tmpPath := p.tmp, p.path
	discard := p.discard
	// keep hands the partial file to the next pass instead of discarding
	// it, when there is a next pass to take it.
	keep := func() {
		if part != nil {
			*part = p
			return
		}
		discard()
	}

	ctx, cancel := context.WithCancel(ctx)
	var wg sync.WaitGroup
	defer func() {
		cancel() // stops the dispatcher and in-flight downloads on any early return
		wg.Wait()
	}()
	type fetched struct {
		data     []byte
		err      error
		acquired bool
	}
	results := make([]chan fetched, len(chain))
	for i := range results {
		results[i] = make(chan fetched, 1) // buffered: a fetch never blocks on an abandoned writer
	}
	slots := make(chan struct{}, restoreWorkers)
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i, ref := range chain {
			if ctx.Err() != nil {
				results[i] <- fetched{err: ctx.Err()}
				return
			}
			select {
			case slots <- struct{}{}:
			case <-ctx.Done():
				// The writer is at chunk i at the latest; every earlier
				// result is filled by its fetch, so this one is all it
				// can still be waiting on.
				results[i] <- fetched{err: ctx.Err()}
				return
			}
			wg.Add(1)
			go func() {
				defer wg.Done()
				gctx, gcancel := opContext(ctx, defaultOpTimeout, defaultMinTransferRate, ref.end-ref.start)
				defer gcancel()
				data, err := store.Get(gctx, ref.key)
				results[i] <- fetched{data: data, err: err, acquired: true}
			}()
		}
	}()

	total := p.total
	for i, ref := range chain {
		f := <-results[i]
		if f.acquired {
			<-slots
		}
		data, err := f.data, f.err
		if err != nil {
			p.total = total // everything before this chunk is written
			keep()
			return nil, &chunkGetError{key: ref.key, err: err}
		}
		// The chunk's own name declares its size; a mismatch means the
		// object was corrupted or tampered with in the store, and
		// splicing it in would shift every later offset. Fail loudly
		// rather than silently restoring a fork.
		if got, want := int64(len(data)), ref.end-ref.start; got != want {
			discard()
			return nil, serr.New("chunk size mismatch",
				"key", ref.key, "declared", fmt.Sprint(want), "actual", fmt.Sprint(got))
		}
		// Overlap with the previous chunk is trimmed by position: the
		// bytes are the same log bytes (see contiguousChain), so the
		// length check above is the integrity check that matters, and
		// the running total must land exactly on this chunk's end.
		if ref.skip < 0 || ref.skip >= int64(len(data)) || total != ref.start+ref.skip {
			discard()
			return nil, serr.New("chunk does not continue the chain",
				"key", ref.key, "skip", fmt.Sprint(ref.skip), "assembled", fmt.Sprint(total))
		}
		if _, err := tmp.Write(data[ref.skip:]); err != nil {
			discard()
			return nil, serr.Wrap(err, "op", "write chunk", "key", ref.key)
		}
		total += int64(len(data)) - ref.skip
		p.chunks++
	}

	if err := tmp.Sync(); err != nil {
		discard()
		return nil, serr.Wrap(err, "op", "sync restored file")
	}
	if err := tmp.Close(); err != nil {
		discard()
		return nil, serr.Wrap(err, "op", "close restored file")
	}
	if err := os.Rename(tmpPath, destPath); err != nil {
		os.Remove(tmpPath)
		return nil, serr.Wrap(err, "op", "move restored file into place")
	}
	// Persist the directory entry too, so the rename survives a power
	// cut — best-effort, as some filesystems refuse directory fsync.
	if d, err := os.Open(filepath.Dir(destPath)); err == nil {
		d.Sync()
		d.Close()
	}
	return &RestoreInfo{Generation: gen, Bytes: total, Chunks: p.chunks}, nil
}
