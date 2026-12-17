# Session: /work-next-list, batch 2: N-117, N-119 (declined), N-121

- **Session ID:** `5a83f34b-e665-4772-96c1-90777669b86b`
- **Date:** 2026-12-16
- **Base:** `14b146d` (batch 1)
- **Machine:** Apple M3. PG17 for the corpus: `bytdb-pg17` on :55433.
- **Commits:**
  - `dcaa275` (N-117)
  - `3d4734c` (N-119, declined after measuring)
  - `2cb4f8e` (N-121)
  - then this doc, with the list's session stems filled in

## Summary

### N-117: column masks resolve names by level and qualifier

The mask walk used to collect bare column names from the whole statement.
`colUse` (`sql/colneed.go`) now resolves every reference the way
`exEnv.lookupIn` does: at the innermost query level whose FROM claims it,
by qualifier when it has one and by column when bare. Only a reference
that can land on the statement's own FROM marks a step, and only the step
its qualifier names.

This went beyond the item's qualifier-only plan. A bare `id` inside
`IN (SELECT id FROM cust)` binds to cust, which was what
`DLInSubquery` needed.

Everything uncertain marks:
- an unknown shape claims nothing;
- FROM-function arguments and LATERAL bodies skip their own level (a
  non-lateral function sees only outer levels);
- WITH bodies count as nested;
- unclaimed names and stars mark.

The first version cost point selects 4 allocations and 5%: it built the
analysis and a shape lookup eagerly. A second version cost views 6
allocations: per-level maps. The final one:
- lives in `fromPlan.use`;
- makes its `DB.shapeLookup` only when a nested level needs it;
- answers claims from the plan's scope and the descriptors' `ColIndex`.

Measured on the M3, 8 alternated rounds against `14b146d`:

| Benchmark | Allocations | Time |
|---|---|---|
| `DLIndexNLJoin` | -43% | -8.5% |
| `DLInSubquery` | -50% | -9.9% |
| `DLExprJoinQualified` | -33.5% | -7.1% |
| point selects | 40, unchanged (+64 B) | flat |
| `DLViewPointSelect` | unchanged | +1.0% |

Everything else was flat. `TestColumnMasksDoNotChangeAnswers` gained 19
collision queries and mask assertions (`masksOf`). Two mutants were
caught.

### N-119: measured, declined

`BenchmarkDLPointSelectPreparedParallel` is new: about 735 ns/op and 40
allocs. In its profile the RWMutex under `Engine.TableShared` is about
0.5% of samples, and the allocator and GC about 70%. Moved to Non-goals
with the numbers; the benchmark stays.

### N-121: nextval

- `sqlSeqKey` and `viewKey` now build through the new stack-buffer
  `nameKey`. `TestNameKeyMatchesEncode` checks them against `mustEncode`.
- `allocSeqObj`'s `defer` inside its retry loop heap-allocated a record
  on every draw. The locked draw moved into its own method,
  `drawSeqObj`, so the defer is open-coded.
- `BenchmarkDLNextValOCC`: 120 -> 38 ns, 6 -> 1 allocs.

## Notes

- benchstat is not installed here. It was built from the module cache
  into the scratchpad (`bstat/benchstat`): a throwaway module requiring
  `golang.org/x/perf` at the cached version, with `GOTOOLCHAIN=go1.26.1
  GOPROXY=off`.
- The base tree for the comparisons was a `git archive` export with its
  `go.work` pointed at the absolute btypedb path.
- Release notes: none of these three adds public API. N-117 and N-121 are
  performance changes only.

## Next

Closed: N-117, N-121. Declined: N-119. Raised: None. Deferred: None.
Promoted: None. Moved: None. Updated: None.
Full list: `ai_docs/todo/next-list.md`.
