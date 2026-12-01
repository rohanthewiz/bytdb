# btypedb nightly fuzz OOM: WAL bodies read as they arrive

Session: `b3ada870-f19a-4a78-93f3-51869f63c4ca`. The user reported CI
failing. bytdb's own CI was green. The failure was in btypedb's nightly
fuzz job. Fixed in btypedb `925a1af` (pushed, untagged), and a manual
CI run went green. Raised N-076 to ship it in the next release.

## What was red

- **btypedb `ci` (schedule):** `fuzz (FuzzOpenEncryptedFile)` failed on
  2026-11-23 and 2026-11-30, running 46 minutes each time instead of
  60 s (the other 6 nights in that week passed). The logs had already
  expired and no corpus artifact was uploaded, so the cause had to be
  reproduced.
- **bytdb `pgwire-released-pin`** (continue-on-error) is red on every
  push. That's expected and needs no fix. pgwire uses root API added
  after v0.25.0 (`Session.IntervalStyle`, `interval.StylePostgres`,
  `Interval.AppendStyle`, all N-069), and the GOWORK=off build compiles
  against the pinned v0.25.0. It goes green at the next release
  (v0.26.0).

## Cause

`readRecord` (`btypedb/wal.go`) sized the body buffer from the record
header's `klen+vlen` *before* the CRC had vouched for them.
`maxPartLen` is 1 GiB per part, so a 9-byte header could make `Open`
allocate 2 GiB for a file a few dozen bytes long. Both the fresh path
(`make([]byte, n)`) and the reused-scratch path
(`make(n, max(n, 2*cap))`) did it. The fuzzer finds the shape quickly:
the seed's valid v2 header followed by a mutated record header (the
captured input claimed ~360 MB). With 4 fuzz workers each allocating
that per input, the runner ran out of memory.

Reproduced on Linux only. On macOS a 5-minute local fuzz passed, since
fresh large allocations there are lazily zeroed mmaps. In docker
`golang:1.26.1 --cpus=4` (8 GiB VM), the old code failed in 23 s with
`fuzzing process hung or terminated unexpectedly while minimizing: EOF`
at a 7.7 GiB peak (`/sys/fs/cgroup/memory.peak`). The CI runner has
16 GiB, so it swapped for 46 minutes instead of dying.

## Fix (btypedb `925a1af`)

- **`readBody(br, buf, n)`** in `wal.go`: when `n <= bodyReadStep`
  (1 MiB, nearly every record), it allocates once up front as before,
  and a reused buffer still at least doubles. Past that, it fills
  existing capacity, then grows by doubling (`min(n, max(2*cap,
  step))`) only as bytes arrive. Every allocation beyond the first step
  is backed by bytes already read, so a short file costs about its own
  size. A zero-byte read on a later step returns `io.EOF`, and
  readRecord already treats EOF and ErrUnexpectedEOF alike as a torn
  body.
- **`wal_alloc_test.go`** (allocation is measured with the `TotalAlloc`
  delta, budget 16 MiB):
  - `TestReadRecordClaimedLengthPastEOF`, fresh and reused buffer.
    Before the fix it allocated 2,147,492,064 bytes for a 30-byte
    stream.
  - `TestReadRecordLargeBodyStillReads`, a ~13 MiB record round-trip
    through the growth path.
  - `TestOpenTornHugeRecordTail`: plaintext and encrypted, standalone
    and batch-member tail. Committed data survives, the tail is
    truncated, and `Open` stays under budget.

## Checks

- btypedb: `go test -race ./...`, vet, gofmt, and staticcheck v0.8.2
  (via `go run`) are all clean. `TestLiveLen` (15 ms TTL) failed once
  while the local fuzz run was saturating the CPU, then passed in the
  full suite and 20 repeat runs on an idle machine. It's a timing flake
  under load, unrelated to this change.
- Docker: the same 60 s fuzz on the fixed code passed, 63k execs,
  2.3 GiB peak.
- `/verify` through go.work: bytdbd restarted twice. 200 rows plus a
  ~3 MiB text value (a >1 MiB record, so the growth path) replayed
  intact, and the UPDATE and DELETE survived.
- bytdb `go test ./...` passed against the linked fix.
- GitHub: btypedb run 46679646717 (workflow_dispatch) passed all 5
  jobs, with `FuzzOpenEncryptedFile` taking 1m53s. The push run for
  `925a1af` was cancelled by the shared `ci-${{ github.ref }}`
  cancel-in-progress group when the dispatch started. The dispatch run
  covers the same test and lint jobs.

## Notes

- **v0.25.0 is already tagged** (2026-11-25, bytdb and pgwire). The
  auto-memory line still called it "the next release" and was
  corrected. 21 commits on main since then, with new API (N-069), so
  the next release is v0.26.0.
- Changed in btypedb: `wal.go`, `wal_alloc_test.go`. Changed in
  bytdb: `ai_docs/todo/next-list.md` (N-076, Next ID → N-077).

## Next

Closed: None. Declined: None. Raised: N-076. Deferred: None.
Promoted: None. Moved: None. Updated: None. Full list:
`ai_docs/todo/next-list.md`.
