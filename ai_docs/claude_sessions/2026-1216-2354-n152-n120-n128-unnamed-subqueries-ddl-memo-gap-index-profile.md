# Session: /work-next-list, batch 4 (final): N-152, N-120, N-128

- **Session ID:** `5a83f34b-e665-4772-96c1-90777669b86b`
- **Date:** 2026-12-16
- **Base:** `ef13b27` (batch 3)
- **Machine:** Apple M3. PG17 for the corpus: `bytdb-pg17` on :55433.
- **Commits:**
  - `3bee4a3` (N-152)
  - `9ee26b2` (N-120, gap fixed; residual needs the user)
  - then this doc, which also records N-128's profile and question

The run ends here: every Open item left needs the user.

## Summary

### N-152: unaliased FROM subqueries

A subquery in FROM may go without an alias, as in Postgres 16+. The
item keeps its synthetic name (`*derived*N`; LATERAL items are now
numbered `*lateral*N`), which no qualifier can spell. EXPLAIN shows
`unnamed_subquery` for an unnamed lateral item. 13 shapes match PG17;
only the qualifier error's wording differs, which is bytdb's existing
message.

### N-120: the DDL commit-to-bump window

A scratch build tagged each 0A000 site, and a pgx stress ran against it.
About 20% of reads failed, nearly all at the stream header check after
`revalidate` had passed. A DDL takes ~2.7 ms in `updateDDL`, and its
commit is visible before the version bump. In that window `TableShared`'s
memo served the old descriptor while Execute's snapshot read the new one.

`updateDDL` now marks itself in flight until after the bump
(`Engine.ddlInFlight`). While the mark is set, `TableShared` reads a
snapshot instead of the memo, and it re-checks the version after a memo
hit.

| | Reads failing |
|---|---|
| Before | ~2,400 of 11,700 (20%) |
| After | 8 of 11,700 (0.07%) |

`TestN120TableSharedDuringDDL` fails on the old code. Single-goroutine
point selects cost +0.9%.

The residual is a DDL landing between Describe and Execute. The item's
fixes for it (re-describe while unflushed, or DDL waiting like
Postgres's locks) are a design choice, so it stays Open with the
question.

### N-128: profiled

In `BenchmarkDLIndexScan`, btypedb's `Tx.Get` is 63% of per-entry work:
- the B-tree search;
- a `time.Now()` per `Get` for TTL, about 9% of all CPU.

The bytdb-side row-key string is about 4%. The item now records this and
asks whether to bundle the btypedb changes (skip the clock without TTL
entries, a `[]byte` get, ordered batch gets) into the btypedb release
N-127 would need.

## Notes

- Cleanup: the scratch bytdbd servers (:55440, :55441) are stopped. The
  scratch `n110` database is dropped from `bytdb-pg17`, which keeps
  running. The scratchpad keeps the stress clients
  (`n110/client/n120`, `n120b`) and the base trees.
- **Release notes, across this session:**
  - new SQL: LATERAL subqueries, unaliased FROM subqueries,
    `pg_partition_tree`, `pg_am.amhandler`, `pg_parameter_acl`;
  - behaviour: subquery name errors are now raised at statement start
    (N-113);
  - BC text and refusal of year 0000 (N-115);
  - `make_date`'s range error is 22008;
  - no new public Go API.

## Next

Closed: N-152. Declined: None. Raised: None. Deferred: None.
Promoted: None. Moved: None. Updated: N-120 (gap fixed; residual needs
the user), N-128 (profiled; needs the user).
Full list: `ai_docs/todo/next-list.md`.
