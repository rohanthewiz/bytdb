# Session: /work-next-list, batch 5: btypedb v0.12.0, then N-128, N-127, N-149

- **Session ID:** `ce783c11-7b19-4000-a443-b9dbe1218ff3`
- **Date:** 2026-12-17
- **Base:** `55a8be8` (batch 4). btypedb at `925a1af` (v0.11.1).
- **Machine:** Apple M1 Pro. PG17 for the corpus: a throwaway `postgres:17`
  container on :55434, since stopped. This machine's :55433 is another
  app's PG16 and was not used.
- **Commits:**
  - btypedb `d944e19`: read views, `GetBytes`, `TracksReads`, the clock read
    only for deadlines. Tagged **v0.12.0**.
  - btypedb `9b18129`: drops the now-unused `dbState.get`, which failed
    the lint job, and fixes a hammer-test flake.
  - bytdb `6bd6ad6`: N-128, with the btypedb pin at v0.12.0 in all four
    modules.
  - bytdb `75db475`: N-127.
  - bytdb `05bec5f`: CI lint, gofmt on two test comments, red since NP-42.
  - bytdb `5c6bf07`: N-149.
  - then this doc.

## Summary

The run began with every Open item needing the user. They pulled, then
answered N-127's and N-128's question: **"release a new btypedb
version"**. That unblocked three items: N-127 (`Tx.ReadView`), N-128
(btypedb's `Get` work), and N-149 (taken with N-127).

### btypedb v0.12.0

- **`Tx.ReadView()`.** A read-only `Tx` over a transaction's current
  state, its own uncommitted writes included and later ones excluded.
  - Cost: an O(1) COW copy, the same as a savepoint's.
  - Structure: the copy is wrapped as a one-holder `sharedRead`, so
    Commit, Rollback and Savepoint on the view take the read-only paths.
  - Lifetime: it stays valid after the parent finishes.
  - Read tracking: `readsTo` sends a view's MarkRead and MarkReadRange to a
    writable parent, nested views included, so serializable validation
    covers reads made through the view.
- **`GetBytes(tx, []byte)`.** Reads with a borrowed key through
  `unsafe.String`; Get stores nothing, so the caller can reuse the buffer
  as soon as it returns. **`Tx.TracksReads()`** tells a caller when a key
  must be owned instead.
- **Clock reads.** Point reads (`Tx.Get`, `DB.Get`, `Delete`'s
  visibility check) read the clock only for a key that has a deadline.
  - In-order `Tx.Get` over 100k keys: 162 → 135 ns (-16.5%).
  - The same with deadlines elsewhere in the store: 174 → 147 ns.
- **Version.** v0.12.0, not the v0.11.2 named in N-127's text: the
  release adds API, as v0.10.0 and v0.11.0 did.
- **CI.** The lint job failed on the tagged commit: staticcheck U1000
  flagged `dbState.get`, which had no callers left. Tests passed on macOS
  and Ubuntu. `9b18129` fixes the lint, and CI is green.
  - The tag was not moved: a published Go module version is cached by
    the proxy. The unused function is harmless in v0.12.0.

### N-128: index-scan row fetches

`rowFromIndexEntry` builds each row key in a buffer the scan reuses. It
reads through `getMarked`, which borrows that buffer with `GetBytes`
unless the transaction tracks reads. It decodes the pk from the same
buffer (`decodeRowPKInto`, split out of `decodeRowInto`).

A stack buffer was tried first. It made the scan 10% faster but used 25%
*more* bytes. btype's search runs through a function value, so the key
escapes and the buffer moves to the heap once per entry. One heap buffer
per scan costs nothing per entry.

| `BenchmarkDLIndexScan`, vs v0.11.1 | Change |
|---|---|
| time (geomean) | -16.8% |
| allocs | 39.7k → 29.7k |
| bytes | -25% |

`TestNP37IndexEntryAllocs` now requires zero allocations beyond the
row's own. The third lever, batched key-order gets, is **N-153**: it
changes the scan's output order, so it needs a consumer the planner
marks as not caring about order.

### N-127: statement snapshots in DML

These clauses run per row, in between the statement's writes:
- DO UPDATE's SET and WHERE;
- RETURNING, in INSERT, UPDATE and DELETE, including the FROM and USING
  forms;
- VALUES rows.

Their subqueries now read a view of the transaction taken before the
statement's first write (`Txn.ReadView`, and `sql/stmtview.go`).
- The view is taken lazily, and only for a clause that contains a
  subquery: an open view makes every write copy the path it shares.
- `Txn.ReadView` fails row writes. nextval, setval and identity restarts
  go to the parent transaction (`seqTo`).
- Those memos are no longer `writesBetween`, so NP-44's kept hash tables
  apply there again.
- `TestNP44NoKeptTablesAcrossWrites` used to pin the old answers. It now
  asserts Postgres's.

The item's upsert answers 2, as PG17 does, where bytdb gave 3. The new
corpus file `9x_statement_snapshot.sql` and the full corpus pass against
PG17 17.11.

### N-149: cursors for row-limited Execute

`Session.OpenCursor` runs the streamable shape (`DB.streamable`, and not
FOR UPDATE) as an `iter.Pull2` coroutine over the NP-49 RowSink.
- It reads a view of the block's transaction taken at the first Execute,
  or a snapshot in autocommit. It reads through the new `DB.rtx`
  override; `DB.tx` still names the block.
- statement_timeout and CancelRequest apply per Execute.
- An error fails the block the cursor opened in.

pgwire stores the cursor on the portal and closes it wherever a portal is
dropped. The item's pipeline now answers `D D s D E(22012) Z`, as
Postgres does, where it was `E(22012) Z`.

| 100k rows, pages of 1000 | Time | Peak heap |
|---|---|---|
| cursor | 58.0 ms | 37 MB |
| materialized | 53.6 ms | 48 MB |

The +8% is a coroutine switch per row.

## Verification

- **btypedb:** `go test -race ./...`, `go vet`, staticcheck v0.8.2 (the
  CI version, installed in the scratchpad, since the local one predates
  Go 1.26).
- **bytdb, each commit in a clean worktree with `-dropuse=../btypedb`,
  as CI builds it:**
  - N-128: build and vet, root tests, pgwire tests.
  - N-127: root and sql tests.
  - N-149: race on root and pgwire, staticcheck on root and pgwire,
    gofmt, and the difftest corpus against PG17.
- **The tests catch the bugs:** with the fixes disabled, the N-127 tests
  fail ([[2 3]]), and so does `TestN149CursorErrorAfterRows` (E alone).

## Notes

- **CI state.** bytdb's `pgwire-released-pin` keeps failing until the
  next bytdb release, by design: it is continue-on-error, and pgwire uses
  root API newer than the pinned bytdb. The lint job is fixed by
  `05bec5f`.
- **Release notes for the next bytdb release:**
  - DML subqueries read the statement's snapshot. This is a behaviour
    change, toward Postgres.
  - Row-limited Execute streams plain SELECTs. A mid-scan error now
    arrives after rows already sent.
  - New Go API: `Txn.ReadView`, `sql.Cursor` and `Session.OpenCursor`.
  - Requires btypedb v0.12.0.
- **Cleanup.** The PG17 container `bytdb-pg17-n127` is stopped (it ran
  with `--rm`). The scratch worktrees are removed. The scratchpad keeps
  `difftest.work` and the benchmark outputs.

## Next

Closed: N-128, N-127, N-149. Declined: None. Raised: N-153. Deferred:
None. Promoted: None. Moved: None. Updated: None.
Full list: `ai_docs/todo/next-list.md`.
