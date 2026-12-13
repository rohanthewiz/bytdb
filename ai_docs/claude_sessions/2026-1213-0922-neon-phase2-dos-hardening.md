# Session: neon-relia-perf Phase 2 — remote kills, panics & DoS/OOM bombs

- **Session ID:** e0d4592c-96ea-42db-9036-e62c30492833
- **Date:** 2026-12-13
- **Plan:** `ai_docs/plans/neon-relia-perf.md` (Phase 2: NP-10 … NP-19)
- **Base:** `de93906` (Phase 1, NP-01..09)

## Summary

Implemented every Phase 2 item of the neon reliability/perf plan, with
regression tests (hang tests under deadlines), Phase-2 fuzz seeds, a ~75s
live fuzz run, and a full `-race` run across all modules — all green.
Benchmarks on the touched hot paths (hash join, index NL join, prepared
point select) show no regression: identical allocs, timings within noise.

## Changes by item

- **NP-10** `sql/parser.go`: `EXPLAIN EXPLAIN …` rejected (Postgres does
  too), which bounds explainStmt→statement recursion; `defaultLiteral`
  paren recursion goes through `p.enter()/leave()`.
- **NP-11** new AST nodes `ExBetween` / `ExDistinct` (`sql/ast.go`).
  - `betweenTail` still desugars when the duplicated operands are leaves
    (`ExCol`/`ExLit`, helper `dupSafe`), so `col BETWEEN a AND b` keeps index
    range pushdown; anything else is one node. `isDistinct` always builds
    `ExDistinct`.
  - Evaluation (`evalBetween`, `evalDistinct`, Kleene `tri.and/or/notIf`
    in `exec.go`) evaluates each operand once, keeping the desugared form's
    short circuit and 3VL.
  - Typing (`typer.between`): each bound's comparison resolved by `cmpPair`;
    a conversion of E is stored as a cast template (`LoConv`/`HiConv`) applied
    to E's single value; literal fallback via `betweenDesugared`.
  - Wired into walkExpr, bindExpr, agg key/rewrite, explain text (printed as
    written, not expanded), srf, srf_window, window rewrite, colneed,
    exprType.
  - citext `translate` → `translate~ci` evaluator (no argument duplication).
  - Row `IN` lowering guarded by `logicalSize` (memoized DAG path count)
    with budget `maxLogicalNodes + 4*ntoks` → "statement too complex".
- **NP-12** `sqlFuncForm`: substring/overlay continue from the parsed first
  arg (`funcCallRest`, `funcArg`); position memoizes misses (`noPosForm`) and
  rewinds `p.ctes`/`p.nDerived`.
- **NP-13** `decimal`: `rescale` clamps scale to MaxScale and short-circuits
  far-left rounding to 0 (no int32 wrap); `New(nil)` is zero; `FromMantissa*`
  check limits before `pow10`. SQL `checkNumericTypmod` (parser + cast path);
  root `*big.Int` input limited to MaxIntDigits.
- **NP-14** `bits.go`: `BitsShift` range check before negation, `IntToBits`
  n<=0 → "", `MaxBitLen = 83,886,080` (Postgres's) enforced in parser,
  `bitCastSpec`, `validMaxLen`; FitBits/IntToBits clamp defensively.
- **NP-15** jsonb containment numbers compare via `Doc.Key()` (no big.Rat);
  interval `strtodPrefix` lowers only 8 bytes; `FailingRowDetail` slices a
  bytea before hex-encoding.
- **NP-16** shared `maxStringBytes = 1<<28` for repeat (division check),
  lpad/rpad (Builder, byte-capped), format (cumulative), replace (pre-counted;
  empty search string now returns input, as Postgres), replace~ci and
  regexp_replace (capped as they grow).
- **NP-17** `unifyTypes(construct, …)` now returns Postgres's "X types A and
  B cannot be matched"; `commonType` + `widenBranch` cast compatible branches
  (numeric widening, date→timestamp, citext→text). The 8 unchecked
  assertions in funcs.go use generic `argAs[T]`. `NormalizeValue` handles
  nil pointers before `driver.Valuer` and caps depth at 32.
- **NP-18** pgwire: `rbuf.count(minSize)` validates counts before `make` in
  Parse/Bind; `decodeNumericBinary` validates digits and weight first, int64
  fast path, `FromMantissa` for wide values; `appendNumericBinary` now
  returns `([]byte, error)` and refuses >int16 group counts/weights.
- **NP-19** `pollCancel` (exec.go) + `exEnv.ctx()`; polls in join
  `stepNext`, window frame accumulation, INSERT/UPDATE/DELETE loops,
  intersect/except/dedup, VACUUM (VERIFY), FK cascades. Budgets: query-wide
  `aggHeld` for DISTINCT sets and string_agg/array_agg items; UPDATE SET maps;
  DELETE keys (`collectPKs` takes a budget); runScalarSub DISTINCT set; verify
  findings. `fkAfterDelete` keeps a level's rows only if it has non-cascade
  inbound FKs. Engine: index backfill keeps row keys (re-reads the row to
  name a duplicate) and polls CheckMemory; FK validation polls CheckMemory.

## Decisions / deviations from the plan

1. **CREATE INDEX has no backfillLimit row cap** — an index can't be built in
   batches and the cap would break pg_restore's load-then-index; memory
   ceiling polls are the guard. ADD FOREIGN KEY likewise only polls memory.
2. DELETE's collected keys now count against MaxResultRows (as DELETE …
   USING already did) — behavior change above 10M rows by default.
3. CASE/COALESCE incompatibility errors follow Postgres (e.g.
   `coalesce(money, 0)` now errors); citext+text unifies to text.
4. EXPLAIN shows non-leaf BETWEEN/DISTINCT as written (expansion would be
   exponential text).
5. Bit-length cap uses Postgres's 83,886,080, not the plan's 1<<20.
6. No separate byte budget for string_agg/array_agg (query-wide count +
   memory polls cover it); logical-size budget only on row IN.

## Tests added

`sql/np_phase2_parser_test.go`, `sql/np_phase2_values_test.go`,
`np_phase2_test.go`, `decimal/bounds_test.go`, `pgwire/np18_test.go`;
updated `pgwire/numeric_internal_test.go` (`mustNumericBinary`), fuzz seeds
in `sql/fuzz_test.go` and `sql/exec_fuzz_test.go`. Verified the NP-19
cancel test fails (6–16s runaways) with `pollCancel` neutered.

## Environment notes

- `go.work` lists `../btypedb`, which is absent locally. Used `GOWORK=off`
  for the root module and a scratch go.work (root + `./pgwire`, btypedb
  v0.11.1 from the module cache) for pgwire.
- `replicate/replicator_test.go` is not gofmt-clean (from Phase 1; left as is).

## Next

Closed: None. Declined: None. Raised: N-112. Deferred: None.
Promoted: None. Moved: None. Updated: None.
Full list: `ai_docs/todo/next-list.md`.
