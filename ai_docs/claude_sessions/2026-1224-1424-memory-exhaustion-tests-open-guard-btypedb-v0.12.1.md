# Session: what happens when memory runs out

- **Session ID:** `566532b3-8833-495d-b4f1-4e51dd4f4445`
- **Date:** 2026-12-24
- **Continues:** `2026-1223-1609-n186-insert-alias` (unrelated work)
- **Asked:** whether tests cover memory exhaustion. That grew into writing them,
  making table rewrites check memory as they go, refusing to open a database that does
  not fit, and fixing the part of that which was btypedb's.

## What changed

- **Tests (`b4902ce`).** The memory guard was only tested with the heap already over
  the ceiling. Now also: crossing it part-way through an index build, foreign key
  validation, a transaction, a multi-row statement and a `BEGIN` block; DROP, TRUNCATE
  and cascading DELETE over it; the collection a refusing guard forces; and two real
  child processes, one under a small `GOMEMLIMIT`, one killed mid-write.
- **Table rewrites poll the ceiling (`1e937a3`).** `ALTER COLUMN TYPE`, `SetPrimaryKey`
  and `ADD COLUMN` with a default or an identity checked it once, before starting. They
  now check every 1,024 rows (`Engine.pollMemory`, shared with index builds) and roll
  back whole with 53200.
- **`Open` refuses a database that does not fit (`87f1a94`, `openguard.go`).** Once
  loading takes the live heap past `GOMEMLIMIT` it fails with `ErrOutOfMemory`, and the
  file is unchanged.
- **btypedb `v0.12.1` (btypedb `2574c59`, bytdb `57940c2`).** Replay held a whole
  transaction in memory before applying any of it, so the guard saw a bulk load too
  late. Past 1 MiB it now checks the records without keeping them, then reads them
  again and applies them one by one.

## Decisions

- **The user chose** to refuse past `GOMEMLIMIT` everywhere (library, `database/sql`,
  `bytdbd`), over refusing in `bytdbd` only and over warning and loading anyway.
- **The limit for `Open` is 100% of `GOMEMLIMIT`, not the 90% that writes are held
  to.** A database that has filled up to its ceiling must open again, or nobody could
  delete from it. `SetMemoryCeiling` plays no part, and without a `GOMEMLIMIT` there is
  no check.
- **The guard sits in the codecs bytdb hands to btypedb**, so it needed no btypedb
  release. It does the codecs' one-line decoding itself: calling theirs made opening 6%
  slower, and this way there is no measurable cost.
- **Large transactions are read twice rather than applied to a snapshot**, so that a
  torn one, which a kill mid-commit leaves, costs no memory to discard.

## Behaviour changes to put in release notes

- A database that opened only by overshooting `GOMEMLIMIT` is refused until the limit is
  raised. That includes one that is mostly deleted rows, because the log still holds its
  history. Open it once with a higher limit and run `VACUUM`.
- A table rewrite that used to finish above the ceiling is refused.

## Evidence

| 200 MB of data, peak RSS | Before | After |
|---|---|---|
| Opened under `GOMEMLIMIT=64MiB` | 257 MiB, loaded | 79 MiB, refused |
| The same, written in one transaction | 248 MiB, refused | 79 MiB, refused |
| One transaction, no limit | 486 MiB | 254 MiB |
| One transaction, cut short | 255 MiB | 15 MiB |

- `ALTER COLUMN TYPE` on 40,000 rows of 1 KB under 96 MiB: it ran to a 307 MiB peak and
  left the server refusing inserts. Now it is refused in 28 ms and inserts still work.
- The cost in btypedb: opening one large uncompacted transaction takes 25% longer with
  2 KB values (8 ms per 100 MB) and 10% less with small ones. Ordinary transactions are
  unchanged.
- Each new check was broken on purpose through `go test -overlay`, and a test fails for
  each. That found two gaps, both filled: the forced collection, and codecs that keep
  their input.
- The held and the twice-read paths agreed on 48,000 random logs, whole and damaged.
- Every suite passes against the published `v0.12.1`, and `bytdbd` was driven over the
  wire before each code commit.
- CI passed for `1e937a3`, `87f1a94` and btypedb `v0.12.1`. For `57940c2` every job
  passed except macOS, which GitHub cancelled before it started for want of a runner.
  Its rerun was still queued when this was written (run 51657772475).

## For the next session

- **A heap reading taken while a writer runs is a few percent high**, because the
  collector counts what is allocated during a cycle as live. The pressure test failed on
  that under load until it measured after a collection with nothing else running.
- `TripHeap` (`memguard_midop_test.go`) goes over the ceiling at a chosen check. It
  sleeps out the guard's 2 ms cache, so every check takes a reading.
- **Compaction hides large transactions.** It rewrites them as single records, and it
  runs by itself past 32 MB of growth. A wire check of the btypedb fix passed at first
  without touching the new code. Build such files with `WithAutoCompactDisabled`.
- `docs/book/*.md` is generated. Edit `book/src` and run `go test -update` in `book`.
- btypedb's `FuzzOpenEncryptedFile` manages about 100 runs in 25 s on macOS, before and
  after this change, so a local run of it shows little. Its nightly CI failure on
  2026-12-23 was the fuzzer's own deadline, not a finding.
- The upgrade that rewrites jsonb keys at open (N-099) is not covered by the guard: it
  runs after the load and does not poll memory.

## Next

Closed: None. Declined: None. Raised: N-187, N-188, N-189. Deferred: None.
Promoted: None. Moved: None. Updated: None. Full list: `ai_docs/todo/next-list.md`.
