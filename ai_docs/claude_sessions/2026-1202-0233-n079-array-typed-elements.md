# N-079: ARRAY[…] and ARRAY(SELECT …) render typed elements

Session: `14390da0-3f7f-4249-8192-39c9b2d65c31` (continued from
`2026-1202-0216-n085-n086-output-names`). The user handed over N-079
directly from `ai_docs/todo/next-list.md`. Every expected answer and
error was taken live from PG17 (docker `bytdb-pg17` :55433) before
coding.

## The bug

bytdb's only array type is text[], held as the array's text
(`{a,b}`). `ExArray` evaluation turned each element into text with
`valText`, which goes by the Go kind of the runtime value, and several
types share a kind:

| type      | runtime value       | was rendered as                       | Postgres                     |
|-----------|---------------------|---------------------------------------|------------------------------|
| timestamp | int64 microseconds  | `{1709634600000000}`                  | `{"2024-03-05 10:30:00+00"}` |
| date      | int64 days          | `{19787}`                             | `{2024-03-05}`               |
| uuid      | []byte (16)         | `{"\\xa0eebc99…"}`                    | `{a0eebc99-…}`               |
| money     | int64 cents         | `{150}`                               | `{$1.50}`                    |
| boolean   | bool                | `{true}`                              | `{t}` (array_out's spelling) |

`ARRAY(SELECT …)` had the same problem through the shared
`textArrayValue`. array_agg did not: its `accum.elemText` already used
`typedText` and printed booleans as t/f.

## The fix

New file `sql/arraytype.go`, which opens with a design header:

- **`typer.array`** (the typed bind pass) types each element, then
  picks one element type with **`arrayElemType`**. It follows the
  set-operation rules in `setoptype.go` (Postgres's
  select_common_type):
  - Text adopts. An untyped literal or placeholder is coerced to the
    element type with `coerceTo`. So `array[date '2024-03-05',
    '2024-3-6']` holds two dates, and Describe types `$1` beside a date
    as date.
  - Narrower elements widen through `widenArrayElem`: date to
    timestamp via `dateToTimestamp`, and `::numeric` / `::float8` casts
    for numbers.
  - Unrelated types are refused with 42804 `ARRAY types bigint and
    boolean cannot be matched`. pgwire already maps the
    "cannot be matched" suffix to that code.
  - Unlike a set-op column, an undetermined element (`""`) doesn't make
    the whole array undetermined. It just doesn't vote.
- **`ExArray.Types`** is new: the type of each element after that
  resolution. When no element is typed it is nil, so the shared parse
  tree's node isn't rebuilt on every execution. The window, SRF and
  bind tree copies (`window.go`, `srf.go`, `params.go`) now carry it,
  just as they carry `ExArith.Kind`.
- **`arrayElemText`** prints one element:
  - strings as they are, booleans as t/f
  - intervals by the session's IntervalStyle (interval_out does this
    inside arrays too)
  - a bound `time.Time` as its timestamp
  - everything else through `typedText(v, t)`

  `textArrayValue(env, vals, typ func(int) ColType)` moved here from
  `expr.go`.
- **`ARRAY(SELECT …)`**: `evalArraySub` now takes the `*ExSub`, so
  `runArraySub` gets `ExSub.Typ`. On the executor path it prefers
  `res.Types[0]`. The subquery memo stays keyed by the Select.
- `op ANY(ARRAY[…])` is untouched. `typer.anyAll` types those elements
  against the left operand, and evaluation compares the values, never
  the text.

A leniency was kept on purpose: a real text element beside a typed one
is left as it is (`array['x'::text, 1]` gives `{x,1}`, where Postgres
refuses). This matches setOpTypes' rule 1. The constructor is still
described as text (OID 25), not text[]. That part is N-084.

## Found and fixed along the way

- **`ARRAY(SELECT c …)` / `EXISTS (SELECT c …)` over a citext column**
  failed with `function array does not exist` (also at HEAD).
  `funcExpr` wraps citext arguments in `::text`, which hid the `*ExSub`
  from evaluation. `"array"` and `"exists"` now skip that cast, like
  coalesce and friends.
- **`array_length` was described as text**, even over a text[] column.
  It had no entry in `funcTypes`; it now has `TInt`. The corpus caught
  it: PG says int4.

## Probed but left alone

- **`||` on arrays concatenates their text**: `tags || tags` gives
  `{a,b}{a,b}`, where PG gives `{a,b,a,b}`. This affects real text[]
  columns too, so it is its own wrong answer. Raised as **N-088**.
- jsonb elements are compact (`{"{\"a\":1}"}`, where PG gives
  `{"a": 1}`). That is bytdb's documented canonical jsonb text
  everywhere, and the same as `::text`.
- `time '10:30'` doesn't parse (there is no time type; this is a
  documented gotcha).

## Tests and verification

- `sql/arraytype_test.go` covers:
  - typed columns and literals
  - common-type coercion, widening and refusals
  - ARRAY(SELECT) on both the inline and executor paths, with citext
  - Go-API params (untyped `time.Time`, `TypedArg`, Describe noting
    `$1` as date)
  - IntervalStyle via a session
  - `array_length`'s type
  - survival through the window, SRF, view, CTE and DML paths
- Mutation-checked: dropping `Types` from the window copy or from the
  SRF copy fails `TestArrayCtorTypesSurviveRewrites`. The SRF copy only
  happens when a set-returning call sits inside the constructor, so the
  test uses `array[d, unnest(array[1, 2])::text]`.
- New difftest corpus file `sql/difftest/corpus/91_array_ctor.sql`. Its
  array results are all `@notype` because of N-084. The whole corpus
  passes against PG17.
- All suites pass: root, `sql`, `pgwire`, difftest. gofmt and vet are
  clean.
- `/verify`: bytdbd driven with pgx v5.10.0 over both the simple and
  extended protocols. Typed elements print correctly, citext
  ARRAY/EXISTS works, `array_length` is OID 20, 42804 arrives as the
  SQLSTATE, and `array[$1, date …]` is described so that pgx encodes
  `$1` as a date.

## Docs

`docs/gotchas.md`: the "non-text arrays" row now says the elements
hold Postgres's text for them, the column is described as text, and
`unnest` returns text.

## Next

Closed: N-079. Declined: None. Raised: N-088. Deferred: None.
Promoted: None. Moved: None. Updated: N-084 (N-079's part done; the
text[] typing is what remains, and N-088 needs it for constructors).
Full list: `ai_docs/todo/next-list.md`.
