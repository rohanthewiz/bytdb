# Session: /work-next-list, batch 2: N-138, N-146 (+N-118), N-133; N-127 needs the user

- **Session ID:** `69bfbdb9-54a6-41b1-9708-6d92e1a0f60f`
- **Date:** 2026-12-16
- **Base:** `a216914` (batch 1's session doc)
- **Machine:** Apple M1 Pro. A throwaway PG17 (17.11) runs on 127.0.0.1:55434,
  the same container as in batch 1.
- **Commits:** `24687d6` (N-138), `8041100` (N-146, N-118), `14976e1` (N-127's
  question), `e806d3f` (N-133), then this doc.

## Summary

This continues `/work-next-list`. Batch 1
(`2026-1216-1749-n140-n131-n147-defaults-describe-params`) holds the run's
triage.

- **N-138:** RETURNING under `UPDATE ... FROM` and `DELETE ... USING` now
  reads the joined tables, and `RETURNING *` lists every item's columns, as
  in PG17. A bare `*` may also sit anywhere in a RETURNING list now.
- **N-146 + N-118:** new public engine API `Txn.GetWith(table,
  GetOptions{Cols, MaskKey, ReuseVals, Scratch}, pk...)`. In a join, a
  point get past the first step takes the step's column mask and decodes
  into the step's slot. `DLIndexNLJoin` has 12.6% fewer allocations and
  18.8% fewer bytes. Point selects are unchanged.
  - The next release's notes must mention `GetWith`.
- **N-127:** not done. It needs a btypedb API (`Tx.ReadView`) and a
  btypedb release. The question is written into the item, which stays
  Open.
- **N-133:** to_char is a port of Postgres's formatting.c. Against PG17, a
  773-template harness over 10 timestamps and 8 intervals shows no
  differences.

## Changes

### N-138
- `sql/exec.go`: the new `prepareReturningJoined` projects over
  `targetJoinRows`' scope.
  - UPDATE builds each output row as the updated target row followed by
    the FROM items' values of its match, in one reused scratch slice.
  - DELETE projects the combined rows, which it collects before any
    delete.
  - RETURNING is prepared after the join and before any write, so a bad
    RETURNING still fails with nothing staged.
- `sql/typecheck.go`: RETURNING is typed in `targetScope` (the joined
  scope). `retTS` is gone.
- `sql/describe.go`: `dmlScopes` returns the joined scope for RETURNING
  when there are FROM / USING items.
- `sql/parser.go`: `returningClause` accepts a bare `*` anywhere, as SELECT
  lists do (N-108). A lone `*` is still `RetStar`.
- Tests and docs:
  - `TestN138ReturningJoined` checks exec and Describe.
  - `TestUpdateFromDeleteUsing` now expects the FROM column to resolve.
  - A `74_dml_forms.sql` block.
  - `docs/features.md` is updated.

### N-146 / N-118
- `txn.go`: `GetOptions` and `Txn.GetWith`. A mask of the wrong length is
  ignored, and `withKeyCols` applies unless MaskKey is set. ReuseVals takes
  effect only when Scratch is given. A miss leaves Scratch untouched.
  `Txn.Get` now calls `GetWith` with zero options.
- `sql/exec.go`: `scanPlanOne`'s get path calls `GetWith` with `p.cols`
  and the slot. `orderedScan`'s first-step get stays unmasked.
- `sql/join.go`, in `rec`:
  - A get gets the slot when `k > 0 || j.lend`.
  - It gets the step's mask only when `k > 0`, set the first time it runs.
    `rowPlan` no longer masks gets itself.
  - Why first-step gets stay unmasked: masking them made a lone point
    select 6.5% slower. `needCols` walks the statement's names on every
    execution, and saved only 2 allocations.
- The benchmark's mask is still off, because `orders.cust` has the same
  name as the `cust` table. That collision is N-117. The measured gain
  therefore comes from the reused slot alone.
- Tests: `TestTxnGetWith` (root), and 7 get-shaped queries in
  `TestColumnMasksDoNotChangeAnswers`.

### N-127 (left Open)
- The item now explains why the fix needs btypedb: there is no way to read
  a write transaction's state as of an earlier point. A `Savepoint` copy
  can only be used by `RollbackTo`, and N-046's snapshots read the
  committed head.
- It also proposes `Tx.ReadView()` and asks whether to cut a btypedb
  release for it. The alternative is a two-pass upsert done in bytdb
  alone.

### N-133
- `sql/tochar.go` (new):
  - `toCharPatterns` is DCH_keywords in Postgres's order. `toCharCanon`
    maps lowercase numeric spellings to the upper-case patterns.
  - Tokens carry `fm`, `tm`, `th` and `src` (the spelling as written).
  - Parsing follows `parse_format`: one prefix, then a keyword, then a
    suffix. Backslash escapes the next character inside quotes, and
    `\"` outside quotes is a quote.
  - `dchRender` holds DCH_to_char's rules over one `dchFields`.
  - `date2j`, `j2day`, `date2isoweek`, `date2isoyear`,
    `date2isoyearday` and `isoweek2j` are ported.
- `sql/funcs.go`: the old `toChar`, tokenizer, `toCharInterval`,
  `appendZeroPad` and `appendSpacePad` are removed. `calendarYear` stays,
  because other code uses it.
- Behaviour changes, both matching PG17: intervals accept AM/PM, and DD
  for negative interval days prints `-3`.
- TZ always prints `UTC`. Postgres prints an empty TZ for a timestamp
  without time zone; that gap is part of N-124.
- Tests:
  - `TestN133ToCharTemplates` pins PG17's answers.
  - A `9r_expr_funcs.sql` block.
  - `TestNP45ToCharMatchesOld` now uses a frozen
    `toCharPatternsNP45` list and skips templates that parse into
    anything else (`onlyNP45Patterns`).
  - `TestToCharInterval` was updated to PG17's behaviour.
- `docs/features.md`'s to_char text is updated.

## Verification

- For every item: `go vet`, the sql and pgwire test suites, the PG17
  difftest corpus, and staticcheck all pass. N-146 also ran the full root
  module.
- The N-133 harness is `tochar_cmp.py` in the session scratchpad. It
  sends the same statements through `bytdb -csv` and `psql --csv`, then
  diffs the parsed rows. Errors are normalized, because the two clients
  print them differently.

## Next

Closed: N-138, N-146, N-118 (merged into N-146), N-133. Declined: None.
Raised: None. Deferred: None. Promoted: None. Moved: None.
Updated: N-127 (needs the user: a btypedb read view and release).
Full list: `ai_docs/todo/next-list.md`.
