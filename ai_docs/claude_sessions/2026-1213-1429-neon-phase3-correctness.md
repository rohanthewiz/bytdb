# Session: neon-relia-perf Phase 3: silent wrong results, txn & isolation correctness

- **Session ID:** e0d4592c-96ea-42db-9036-e62c30492833
- **Date:** 2026-12-13
- **Plan:** `ai_docs/plans/neon-relia-perf.md` (Phase 3: NP-20 … NP-29)
- **Base:** `a820de0` (Phase 2, NP-10..19)

## Summary

Implemented Phase 3 of the neon reliability/perf plan. Each item was
reproduced first (temporary probe tests), then fixed and pinned by
regression tests. Where the stash setup allowed, the tests were checked
to fail before the fix (NP-23, NP-24, NP-27). Two plan items were
declined after checking them against Postgres semantics. One had
already been fixed by Phase 2. Root, sql, stdlib, jsonb, interval,
citext, tuple and decimal suites all pass. A full `-race` run (root
module plus pgwire through a scratch go.work) passed. `/verify` drove a
scratch bytdbd with pgx over both protocols. Ambiguous column (42702),
citext ON CONFLICT, HAVING FILTER, date IN timestamp, `::bool` refusal
(42846), the nextval view, RENAME with a qualified CHECK, and read-only
nextval (25006) all behaved as Postgres does.

## Changes by item

- **NP-20** `sql/session.go`: `isDDL`/`isWrite` see through
  `AlterIfExists`. A `SELECT` calling nextval/setval counts as a write,
  so `default_transaction_read_only` and READ ONLY blocks refuse it with
  Postgres's wording (`readOnlyRefusal`: "cannot execute nextval() …").
  `beginOverImplicit`: BEGIN inside a failed implicit block returns
  25P02 and stays implicit, so the unit's end rolls it back. BEGIN's
  READ ONLY / READ WRITE / isolation apply as SET TRANSACTION would.
  `sql/sequence.go`: the walker is generalized to
  `selectCalls(s, match)`, with `selectWritesSequences` and
  `selectCallsFunc` built on it.
- **NP-21** `lookupVal`, `decorrelate`, `corrTemplate` and
  `decorrelateSelect`: a scope that claims a reference but can't resolve
  it (ambiguous, or a missing column of an inner table) stops the climb
  outward. It now reports the error instead of binding the outer query's
  column.
- **NP-22**: the root cause (mixed runtime types under one CASE,
  COALESCE or GREATEST type) was already closed by NP-17's
  `widenBranch`, and every plan repro returns correct results. Added
  defense in depth: `hashJoinKey` folds `Decimal` onto the float64 line,
  with NaN mapped to `nanKey`.
- **NP-23**: new engine `bytdb.CoerceValues(desc, vals)` coerces a row
  the way it will be stored (type, VARCHAR, numeric typmod, int width,
  interval typmod), without NOT NULL checks. INSERT (when the table has
  CHECKs or ON CONFLICT), UPDATE's check row and DO UPDATE's check row
  all judge coerced values. The ON CONFLICT probe uses coerced keys
  (citext, numeric(5,2), varchar trim). ADD CHECK evaluates the typed
  expression: `validateCheckExpr` now returns it.
- **NP-24**: `simpleItem` uses `plainAgg()`, so HAVING keeps FILTER,
  ORDER BY and the separator. The DISTINCT qualified-ORDER BY rewrite
  copies `Nulls`. `assignAggFrame`'s UNBOUNDED PRECEDING fast path
  restarts when the frame end moves back (calendar-month RANGE offsets).
- **NP-25**:
  - `typer.sharedOperand` reconciles the shared left operand of IN,
    ANY(ARRAY[…]) and CASE-with-operand once, before the comparisons
    are typed: untyped becomes the common type, date becomes timestamp
    when any comparand is a timestamp, citext becomes text when any is
    text.
  - `::bool` accepts only bool, text, int and a jsonb boolean (new
    helper `runtimeTypeName`). Date and timestamp casts to
    numeric/money/bit/bool are refused.
  - Arithmetic: `satAdd` (now signed and saturating) fixes the
    substring and overlay overflows. `intArg` range-checks floats and
    accepts integral numerics. `to_timestamp` enforces Postgres's
    range. `signedInt` parses with the sign attached, so
    `MINVALUE -9223372036854775808` works.
  - `string_agg` accepts a citext delimiter. setval on an identity
    sequence goes through the new engine `Txn.RestartIdentityAfter`,
    so `setval(…, MaxInt64)` exhausts the column instead of wrapping.
- **NP-26** (engine): `fillIdentity` returns explicit-value `bumps`,
  which `insertRow` applies only after coercion and the uniqueness
  probes. `updateRow`/`deleteRow` refuse read-only transactions up
  front. All seven Txn sequence methods check `t.open()`, and
  `Sequence` returns nil on a closed Txn. Under OCC, `idCounters.occLocal`
  marks counters this txn restarted (RestartIdentity, TRUNCATE …
  RESTART IDENTITY); their draws and bumps go through the txn's own
  record until commit.
- **NP-27**: forward scans with stops pass `To`/`ToIncl = p.revEnd()`.
  `scanRows`/`scanIndexRows` honor `toIncl`. This removes SERIALIZABLE
  false conflicts on disjoint keys and the decode of one row past the
  region. `stopped()` stays as a backstop.
- **NP-28**: a bare DB gives each autocommit statement its own
  `sessState` (`DB.stmtState`, `sessState.base`). That state owns the
  xact advisory locks and the txid memo. Session-level locks go to
  `sessionOwner()`, which is the DB's shared state. `endXact` uses
  `Swap(0)`. `txid_current()` is stable within a FROM-less bare-DB
  statement too.
- **NP-29**:
  - (1) jsonb keys: a zero mantissa with a >9-digit exponent keys as
    `0`.
  - (2) declined (see Decisions).
  - (3) A narrowing int ALTER validates the default
    (`checkDefaultWidth`). `castDefault` writes date and timestamp
    defaults as quoted text and quotes NaN/±Infinity. `columnDefaultValue`
    reads a quoted numeric literal for float/numeric columns.
  - (4) `backfillIdentity` checks the column width before any write.
  - (5) The `AddForeignKey` closure works on its own copy of `fk`.
    `uniqueKeyCovers` refuses repeated referenced columns.
  - (6) New engine `RenameTableWith(old, new, rewrite)`. The SQL layer
    passes `requalifyCheck`, which uses the lexer to rewrite `old.`
    qualifiers in CHECK texts.
  - (7) declined (see Decisions).
  - (8) Views:
    - CREATE VIEW validates statically (staticViews, typing,
      staticWith, describeSelect) instead of running the body.
    - A view that writes sequences gets a writable txn
      (`viewsWriteSequences`).
    - A CTE name shadows a view of the same name during collection
      (`collectSelTablesIn`).
    - SELECT, UPDATE FROM and DELETE USING share `collectFromTables`,
      which skips function items and walks their arguments.

## Decisions / deviations from the plan

1. **NP-29 (2) declined:** ISO basic `PT010203.5`. The port mirrors
   Postgres's `AdjustFractMicroseconds(fval, 1, …)`, which appears to
   drop the fraction too. There was no psql to check against, so this
   became N-114 (Validate).
2. **NP-29 (7) declined:** Postgres evaluates an uncorrelated subquery
   once per statement (InitPlan), volatile functions included. The
   subquery memo matches that.
3. NP-23 keeps CHECK-before-write on coerced values. It does not move
   every check after the write: a failing row still writes nothing.
4. NP-28 adds one allocation per bare-DB autocommit statement. Session
   connections (wire, stdlib) are unaffected. A bare DB's statement
   xact lock and its session lock on the same key are different
   holders, like separate pooled connections.
5. CREATE VIEW no longer catches data-dependent errors (`select 1/0`).
   That matches Postgres.
6. Subquery name errors still surface only when a row is evaluated
   (pre-existing; N-113).

## Tests added

`sql/np_phase3_test.go` (NP-20 … NP-25, NP-27, NP-28, NP-29) and
`np_phase3_test.go` (engine NP-26).

## Environment notes

- As before, `go.work` lists the absent `../btypedb`. I used
  `GOWORK=off` for the root module and a scratch go.work for pgwire.
- Benchmarks on the touched hot paths (index NL join, prepared point
  select) were not re-run this session.

## Next

Closed: None. Declined: None. Raised: N-113, N-114.
Deferred: None. Promoted: None. Moved: None. Updated: N-112.
Full list: `ai_docs/todo/next-list.md`.
