# Session: /work-next-list, batch 3: N-122, N-123; N-149 needs the user

- **Session ID:** `5a83f34b-e665-4772-96c1-90777669b86b`
- **Date:** 2026-12-16
- **Base:** `1111d45` (batch 2)
- **Machine:** Apple M3. PG17 for the corpus: `bytdb-pg17` on :55433.
- **Commits:**
  - `7bf7184` (N-122)
  - `04b74bd` (N-123)
  - then this doc, which also records N-149's question

## Summary

### N-122: column IDs past 4096

Past the direct-index cap, `buildOrdByID` now gives a wide table (more
than `nameIndexMin` columns) a map, `TableDesc.ordBySparseID`.
`colOrdinalByID` tries the direct table, then the map, then the scan. A
narrow table keeps the scan.

`BenchmarkN122DecodeHighIDs` decodes one row:
- 40 columns: 480 -> 352 ns;
- 200 columns: 7.5 -> 1.9 us;
- direct table, for reference: 246 ns and 1.2 us.

### N-123: lent join combinations

`stepNext` builds each match past the first step in the step's reused
slice (`joinRun.comboFor`) and flags it lent like a scan row:
- a reading consumer takes the row as is;
- a keeping consumer copies it at the yield, so it pays only for rows
  the WHERE keeps.

The scan and combo slot arrays share one allocation (`slots`), which
kept a correlated subquery's per-outer-row join from paying more.
`lendRows=false` restores fresh slices, so the NP-39 answers test
compares old and new; it gained 8 multi-step joins. A not-lent mutant
breaks 14 statements.

Measured against `7bf7184`:

| Benchmark | Allocations | Time |
|---|---|---|
| `DLHashJoin` (and BuildLeft) | -44% (-81% bytes) | -20% |
| `DLIndexNLJoin` | -25% | -5.7% |
| `DLExprJoinQualified` | -17% | -5.1% |

### N-149: needs the user

Paging clients (JDBC with a fetch size, psycopg named cursors, asyncpg
cursors) only suspend portals inside transaction blocks. There, `DB.read`
reads through the block's own write transaction. A portal streaming
across Executes would keep a walk open on a transaction the next
statements write through.

Postgres cursor semantics need a read view of the writer's state at
cursor open: N-127's proposed `Tx.ReadView`. The item now records that,
the planned design (an `iter.Pull` adapter over `ExecStmtStream` on that
view), and the question: take it with N-127, or move it to Roadmap.

## Notes

- benchstat came from the scratchpad build described in batch 2. The
  base binaries were rebuilt from a `git archive` of `7bf7184` for N-123.
- No public API changed in this batch.

## Next

Closed: N-122, N-123. Declined: None. Raised: None. Deferred: None.
Promoted: None. Moved: None. Updated: N-149 (needs the user: waits on
N-127's `Tx.ReadView`). Full list: `ai_docs/todo/next-list.md`.
