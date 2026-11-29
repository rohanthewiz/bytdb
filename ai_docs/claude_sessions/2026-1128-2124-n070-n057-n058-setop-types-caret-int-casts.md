# N-070, N-057, N-058: set-operation types, `^`, narrowing int casts

Session: `9dfe0b51-d960-4ae5-aa1e-3bae21f2f8c3`. `/work-next-list` over
the whole Open section of `ai_docs/todo/next-list.md`, run unattended on
2026-11-28. This doc covers the first batch of three items. Each was
committed and pushed on its own. The stem is the time the batch started
(21:24), so the `raised` lines written during it point here.

## Triage (whole run)

Doable, in run order: N-070 (medium), N-057, N-058, N-062 + N-066 (both
in `pgwire/errors.go`), N-061 + N-064 (window RANGE frames), N-063,
N-067, N-068, N-069 (all but PG17's infinity), N-055 last (largest,
"no consumer has asked").

Needs the user:

- **N-065**: EXTRACT → numeric changes the Go type embedded callers read
  (float64 → Decimal). The user declined that trade for `round(int)` in
  N-052.
- **N-033** (Validate): a Windows terminal pass by hand.

## N-070: UNION / VALUES resolve a common type (`a820623`)

**Problem.** Each arm was typed alone. The output column took the first
arm's type, and the wire encoder refused a later arm's row of another
type after the first row had already gone out (XX000). Describe, a CTE's
static shape and a view's shape used only the first arm.

**Design: one resolver, three callers.** `sql/setoptype.go`:

```
execUnion ────────┐   result Types per arm, from execution
describeSelect ───┼──▶ setOpTypes ──▶ one type per column
typer.sel ────────┘   static types (may be "" = undetermined)
```

The rules, column by column:

1. Text is adoptable. An untyped literal or NULL types as text, and so
   does a real text column; both take the others' type. This
   generalizes the old `unionCoerceArm` (later arms only) to every arm,
   so `SELECT '5' UNION SELECT 1` is two integers.
2. Equal types stay.
3. int → numeric → float8, date → timestamp, bit → varbit.
4. Anything else is refused: "UNION types X and Y cannot be matched",
   mapped to 42804.

A real text column against an int stays lenient (it parses as the
other type). Postgres would refuse it, but bytdb has never told the two
apart at this level. This is documented in `docs/features.md`.

`convertSetOpArm` casts through `castValFrom`. It copies rows and the
Rows slice before changing them, because an arm's rows can be a CTE's
materialized rows, shared with another reference to the same CTE.

`execUnion` now runs every arm before combining, so dedup and
INTERSECT/EXCEPT compare converted values. `describeSelect` is split
into `describeSelect` (the chain) and `describeCore` (one core), and it
checks arm widths. The typer resolves non-strictly: undetermined or
mismatched columns become "", so it never refuses on a guess.

**Result.** Every case in the item works. The seven-arm UNION returns 3
rows.

## N-057: the `^` operator (`ffc06c6`)

- **Lexer.** A `^` token.
- **Parser.** A new `exprPow` level between `exprMul` and `exprUnary`:
  left-associative, tighter than `* / %`, looser than unary minus
  (`-2 ^ 2` = 4, `2 ^ 3 ^ 2` = 64).
- **Node.** It stays an ExArith, so the column is `?column?`. A
  `power()` ExFunc would have been named `power`. ExFunc is also rebuilt
  field by field in several places, so a flag on it would get lost.
- **Typing.** `typer.powArith` follows power's pickMathVersion: float8
  if either operand is float8 or both are integers, numeric if a
  numeric is present and no float. An untyped literal takes the chosen
  type. A non-number is refused with 42883.
- **Evaluation.** `arith` calls `powerOp`, which is power()'s own
  evaluator, so `^` and `power()` cannot disagree. exprType mirrors the
  typing for Describe.
- **The item text was off.** `2.5::numeric ^ 2` is `6.2500000000000000`,
  not `6.25`. That is numeric_power's scale, already validated through
  power() in N-052.

## N-058: narrowing integer casts (`04f70f4`)

- **Range checks.** castVal's integer branch range-checks `int`,
  `integer` and `int4` against int32, and `int2`/`smallint` against
  int16. It does this for int, float, numeric and text sources. The
  value stays int64.
- **Wording.** Postgres's: `integer out of range`, `smallint out of
  range`, and from text `value "…" is out of range for type integer`.
  All are 22003, and text past int64 into bigint is now 22003 too. A
  malformed string says `invalid input syntax for type integer`.
- **The second half's premise was wrong.** bytdb never describes an
  integer as int4. Every integer is int8 (OID 20, 8 bytes), so clients
  decode correctly. That is the one-integer-type design (see the
  difftest harness's `typeClass` comment), now stated in the features
  type table.
- **Raised N-072.** Columns declared INT or SMALLINT accept any int64,
  because the declared width isn't recorded.

## Verification

- `go test ./...` passed on the root and pgwire modules after each item,
  and the difftest module parses its corpus (it skips without
  `BYTDB_DIFF_PG_URL`). gofmt, vet and staticcheck v0.8.2 are clean.
- New tests:
  - `sql/setoptype_test.go`, `sql/pow_op_test.go` and
    `sql/int_cast_range_test.go`.
  - `pgwire/setop_types_test.go` (pgx in both protocols: OIDs and
    values) and `pgwire/int_cast_test.go`.
- **Mutation check for N-070.** Making setOpTypes return the first
  arm's types fails the wire test with the original XX000.
- **`/verify` for each item.** A scratch bytdbd on port 5439, driven by
  a pgx client in the scratchpad (`wire.sh` starts a fresh db per run).
  The wire behaviour matched the tests.
- **Difftest corpus.** It gained cases for `^` (in
  `30_lexer_parser.sql`, `@todo` removed) and for the int casts (in
  `20_typing.sql`). They are unrun, because no Postgres is reachable on
  this machine.

## Files

- New: `sql/setoptype.go`, `sql/setoptype_test.go`,
  `sql/pow_op_test.go`, `sql/int_cast_range_test.go`,
  `pgwire/setop_types_test.go`, `pgwire/int_cast_test.go`.
- Changed:
  - sql: `exec.go`, `describe.go`, `typecheck.go`, `lexer.go`,
    `parser.go`, `expr.go`, `funcs.go` and `cast_cover_test.go`.
  - pgwire: `errors.go`.
  - Corpus: `sql/difftest/corpus/20_typing.sql` and
    `30_lexer_parser.sql`.
  - Docs and list: `docs/features.md`, `ai_docs/todo/next-list.md`.

## Gotchas

- **zsh globs.** An unmatched glob (`rm -f test.bytdb*`) aborts the whole
  command chain. The scratch wire script runs under bash for that
  reason.
- **Slow first runs.** The first `go test ./sql` after editing
  `expr.go` can take minutes to compile. A 120 s foreground timeout
  pushed one probe into the background, and it looked like a hang when
  it wasn't.
- **Arms can be shared rows.** Never write into an arm's rows in place
  (see N-070).

## Next

Closed: N-070, N-057, N-058. Declined: None. Raised: N-071, N-072.
Deferred: None. Promoted: None. Moved: None. Updated: None. Full list:
`ai_docs/todo/next-list.md`.
