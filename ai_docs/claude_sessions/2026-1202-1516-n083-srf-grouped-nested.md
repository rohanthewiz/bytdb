# N-083 (rest): set functions in aggregate/window select lists, GROUP BY, and nested

Session: `9b38deab-9833-48b4-b35b-8e4c67a00873`. This session finished
N-083. Implicit LATERAL was done earlier the same day
(`2026-1202-1339-n083-srf-lateral`). Three placements were still refused
with 0A000 where Postgres allows them: the select list (and ORDER BY) of
an aggregate or window query, `GROUP BY`, and a set function nested in
another's arguments. All three now work and give the same answers as
Postgres 17.

## Semantics, probed on `bytdb-pg17` first

- **Aggregate/window select list:** ProjectSet sits above Agg and
  WindowAgg. Rows expand after grouping, HAVING and windows. ORDER BY,
  DISTINCT, OFFSET and LIMIT apply to the expanded rows. A window sees
  the unexpanded rows: `count(*) over ()` is 4 on every expanded row of a
  4-row table.
- **GROUP BY:** ProjectSet sits below Agg, so each input row expands
  before grouping. A select item equal to the GROUP BY expression is a
  key reference and does not expand again.
- **Nesting:** each call's depth is 1 plus the deepest call in its
  arguments. All calls of one depth step in lock-step together, wherever
  they sit in the list. `select gs(1,2) a, gs(1, gs(1,3)) b` gives
  `(1,1) (2,1) (2,2) (NULL,1) (NULL,2) (NULL,3)`.
- **Window definitions:** Postgres also allows a set function in a
  window's PARTITION BY or ORDER BY (it expands before the WindowAgg).
  It refuses one in a frame offset ("not allowed in window definitions")
  and in the window call's own arguments.

## Design: expand in the executor, not a parse-time rewrite

The item suggested turning the grouped query into a derived table and
expanding outside it. That wasn't used: derived tables are hoisted,
uncorrelated CTEs, so the rewrite would break a correlated subquery that
aggregates and expands. Expansion happens where each path already holds
its finished rows:

- **`srfSet` (`sql/srf.go`).** `selectSRFs(exprs)` now returns a
  `*srfSet`. `srfCollect.rewrite` replaces each call with an `exSRFRef`
  slot. It appends the call, arguments already rewritten, innermost first
  with its depth. `run(env, emit)` sets `env.srf` and steps level 0's
  calls in lock-step (the existing `srfRunner`), and for each of its rows
  steps the next level, recursing. The top level's rows are the output,
  and `env.srf` is cleared on return. `srfExpand(env, set, n, at, exprs)`
  collects the expanded rows for the aggregate and window paths. `at(i)`
  positions env and returns the leading columns. The rows are charged to
  the row budget.
- **`execSelect`:** the callback is now `func() bool`, since run sets
  `env.srf` itself.
- **`execSelectAgg` / `execSelectAggWindow`:** after HAVING (and
  windows), `q.groupSRFs()` builds the outputs plus any sort key that
  isn't an output. A key that is an output (ORDER BY 1, or by name)
  shares the output's Expr pointer, so it reads that column instead of
  stepping a second copy of the calls. Then `srfExpand`,
  `q.expandedLayout()` and `sortOffsetProject` produce the result.
- **`execSelectWindow`:** after `buildSortKeys`, `selectSRFs(exprs)` runs,
  and each base row expands with its window values in `env.win`.
- **`aggScanGroups`:** the key expressions are copied (`q.keys` keeps the
  written form for matching and EXPLAIN), their calls rewritten into
  `keySet`. Each joined row is run through it, and every step is grouped
  and accumulated as its own input row. Only groups are charged to the
  budget, so a GROUP BY expansion streams.
- **Placement (`checkSRFPlacement`):** the GROUP BY, aggregate/window and
  nesting refusals are gone, and GROUP BY expressions now get the
  CASE/COALESCE check. The new `windowSRF` sorts a call inside a window
  by where it sits:
  - args, offset or default: Postgres's refusal;
  - frame offset: `not allowed in window definitions`;
  - PARTITION BY or ORDER BY: `errSRFUnsupported("in a window's PARTITION BY or ORDER BY")`.
  The CASE, COALESCE, aggregate and window refusals carry Postgres's hint,
  "You might be able to move the set-returning function into a LATERAL
  FROM item." (`srfLateralHint`). pgwire maps all of these to 0A000
  already, by message prefix and suffix.
- **EXPLAIN:** `coreNodeInner` also returns the number of ProjectSet
  levels, and `coreNode` stacks that many. For an aggregate,
  `q.srfLevels()` counts after key matching. GROUP BY's levels go between
  the FROM node and the Aggregate.

Also fixed on the way: the header of `srf.go` still said FROM functions
can't read their left siblings ("bytdb has no LATERAL").

## Tests

- `sql/srf_test.go`: the new `TestSRFGroupedNested` checks 41 PG17
  answers, plus a prepared statement, a view and the hint (read through
  `serr.SErrFromErr(err).UserFields()`; `Error()` doesn't include
  fields). `TestSRFPlacement` swaps the old "not supported" cases for
  GROUP BY CASE, lag-argument and window PARTITION/ORDER BY cases.
  `TestSRFRowBudget` adds aggregate and window expansions that trip the
  cap, and a GROUP BY expansion of 5000 rows into 2 groups that doesn't.
- The corpus has a new `9e_srf_grouped_nested.sql` (58 statements). Six
  lines are `@notype` because bytdb has one array type, `text[]`, and one
  `@bytdb` line covers window PARTITION BY. `90_srf.sql` lost its two
  `@bytdb` lines. The whole corpus passes against PG17.
- `pgwire/errors_state_test.go`: the mapping cases now use the new
  messages.
- FuzzExec has three N-083 seeds and ran 90 seconds clean (2.4M execs).
- `go test ./...` passes at the root and in pgwire.
- `docs/features.md` describes the new placements. The gotchas row now
  covers only the window PARTITION BY/ORDER BY gap.

## Gaps found while probing (pre-existing, not SRF-related)

- **N-102:** `select x, (select count(*) from t t2 where t2.x = t.x) from
  t group by x` fails with "column is not yet available here". The group
  phase runs with `env.row` nil. PG17 answers it, and refuses an
  ungrouped outer column with 42803.
- **N-103:** a derived table inside a subquery can't read the outer query
  ("no such table in FROM"), because derived tables are hoisted CTEs.

## Things worth knowing next time

- A python `s[s.index(A):s.index(B)]` replace exploded `agg.go` to 4.7M
  lines. B occurred *before* A (an earlier `// aggItem` comment), so the
  slice was empty, and `str.replace('', new)` inserts between every
  character. Restored with `git checkout`. Assert `a < b` before slicing.
- `/verify` (pgx over pgwire) wasn't run separately. The pgwire suite and
  the in-process difftest corpus cover the change.

## Next

Closed: N-083. Declined: None. Raised: N-101, N-102, N-103.
Deferred: None. Promoted: None. Moved: None. Updated: None.
Full list: `ai_docs/todo/next-list.md`.
