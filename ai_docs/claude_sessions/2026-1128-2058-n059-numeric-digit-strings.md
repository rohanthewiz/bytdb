# N-059: numeric digit strings off the key and binary-wire paths

Session: `345eafbb-e782-4379-a392-9acd86c520d4`. The user pasted N-059
from the Next list. It asked for measurements first: a GROUP BY on a
numeric column and a pgx fetch. Then two changes. One was an
`AppendMantissa(buf)` in package decimal for the key path
(`sql/hashkey.go` → `tuple.Encode` → `Decimal.Mantissa`). The other was
pgwire's `appendNumericBinary` rendering through `AppendText` into a
stack buffer, using only released API so a GOWORK=off pgwire build is
unaffected. The work was done on 2026-11-28. Commit and push came with
this doc (`/sw`).

## Measurements

New benchmarks, measured before any change (Apple M4, `-count 6`,
means via a small awk script; benchstat isn't installed):

- `sql/numeric_workload_bench_test.go` runs on the 100k-row lineitem
  table (numeric(15,2), with the same rows in float8). It has
  `BenchmarkNumericGroupByFew` (GROUP BY discount, 11 groups),
  `…GroupByMany` (GROUP BY price, ~100k groups), `…Distinct`
  (count(DISTINCT price)) and `…HashJoin` (li a JOIN li b ON
  a.price = b.price), each with a `…Float` twin.
- `pgwire/numeric_bench_test.go` fetches 10k rows × 4 numeric(15,2)
  columns through pgx: `BenchmarkNumericWireFetchBinary` (pgx's default
  extended protocol, which asks for binary numeric), `…BinaryFloat` and
  `…Text` (the simple protocol).
- `pgwire/numeric_internal_test.go` has `BenchmarkAppendNumericBinary`
  and `BenchmarkAppendNumericText`, per value over 8 values (one of them
  wide).

The numbers before the change pointed at the wire:

| | before | after | allocs/row |
|---|---|---|---|
| pgx binary fetch | 7.03 ms | 3.60 ms | 22.6 → 7.0 |
| pgx text fetch | 3.12 ms | 3.16 ms | 7.0 → 7.0 |
| encoder, per value | 111 ns | 36 ns | 3 → 0 |
| GROUP BY, 11 groups | 24.0 ms | 21.5 ms | 7.0 → 5.2 |
| GROUP BY, ~100k groups | 53.0 ms | 49.2 ms | 12.0 → 9.0 |
| count(DISTINCT) | 30.9 ms | 27.6 ms | 8.0 → 5.0 |
| hash join | 64.8 ms | 63.6 ms | 14 → 12 |

Binary had been the slowest way to fetch a numeric, at 2.25× text.

The changes were measured one at a time on the sql side:

1. AppendMantissa alone cut one allocation per value on GroupByMany,
   Distinct and the join, but gave only 1–3% in time. GroupByFew didn't
   move at all. discount's mantissas are one digit, and Go converts a
   one-byte slice to a string without allocating (the static single-byte
   table).
2. `hashNorm` returning v instead of the unwrapped value (no re-box):
   about 1 more allocation per row on the grouping paths, ~5%.
3. `hashKey` copying the key slice only when a value changes: about 1
   more allocation per row, ~5%.

Q1, Q6, sum/avg, the filter and the text fetch were rerun at the end
and are unchanged, within noise and at the same allocation counts.

## Design

- **`decimal.AppendMantissa(buf) (out, neg, exp)`.** Standard append
  semantics: the digits are `out[len(buf):]`. The small form uses
  `strconv.AppendUint` into buf. The wide form calls
  `d.wide.Append(buf, 10)` and shifts the '-' out, which saves the
  `Abs` copy that `Text` needed. exp is taken from the full digit
  count, before `bytes.TrimRight` removes the trailing zeros. The trim
  can't eat into a prefix, because a nonzero coefficient's leading
  digit is nonzero. `Mantissa` is now a wrapper (stack `[20]byte`, then
  `string(out)`). Only tests call it now.
- **`tuple.appendDecimal`** passes a `[40]byte` stack array.
  `-gcflags=-m` shows buf leaking only to the result, so the array
  stays on the stack. Encoding a small decimal as a key, a stored value
  or a descending key allocates nothing (`TestDecimalEncodeNoAlloc`).
  This also helps index keys and row writes, not only hash keys.
- **`hashNorm(v) (norm any, changed bool)`.** An unchanged Decimal or
  float64 comes back as v itself. `hashKey` copies `vals` only on the
  first changed value, as it already did, but it no longer counts
  "is a float or decimal" as a change. Key bytes are identical, so
  grouping semantics can't move.
- **`appendNumericBinary`** writes `AppendText` into a `[64]byte`. The
  text's shape is `-? int . frac`, with exactly Scale digits in frac and
  at least "0" in int. The decimal point is a group boundary, so the
  integer part is left-padded to whole groups (the padding counts as
  digits already in the first group) and the fraction is right-padded.
  Groups are emitted through a non-escaping (inlined) closure that skips
  leading zero groups and lowers the weight for each. Trailing zero
  groups are trimmed off dst afterwards. The header is written with
  zeros first and patched at the end. Only released API is used
  (IsNaN, IsInf, Scale, IsZero, Sign, AppendText), and
  `git diff v0.25.0 HEAD -- '*.go'` was empty, so the pin is
  representative.

## Verification

- `pgwire/numeric_internal_test.go` keeps the original encoder as
  `appendNumericBinaryRef`. `TestNumericBinaryMatchesReference` checks
  every padding remainder each side of the point (1–9 digits), interior
  and trailing zero groups, values below 1, the int64 edge, 60-digit
  values and 20,000 random coefficients (up to 200 bits, scale 0–39).
  It writes after a 3-byte prefix so the header patch's offset is
  exercised too.
- `FuzzNumericBinaryMatchesReference` ran 60 s, 3.4M execs, clean. Two
  deliberate mutations were both caught: dropping the trailing-zero trim
  and forgetting the left pad. `TestNumericBinaryNoAlloc` pins zero
  allocations. Both encoders are pinned to Postgres 16's bytes
  (`TestNumericBinaryMatchesPostgres`).
- `decimal/small_test.go` checks AppendMantissa on the small and wide
  forms with a "p0" prefix, against Mantissa. `TestAppendMantissa`
  checks it against an oracle derived from `String()`, and
  `TestAppendMantissaNoAlloc` pins zero allocations.
- `go test ./...` passes on the root and pgwire modules, and `-race`
  passes on sql, decimal and tuple. `GOWORK=off` pgwire build, vet and
  numeric tests pass against v0.25.0. sql/difftest ran but skipped,
  because no Postgres is reachable (see Gotchas).
- `/verify` drove a scratch bytdbd with pgx. Binary results, decoded
  by the client's own numeric_send decoder, equal the simple protocol's
  text for stored, `* 3`, `/ 7` and `round(v, 1)` values, NaN and
  ±Infinity included. GROUP BY, DISTINCT, count(DISTINCT), IN and
  self-join counts are correct (21 groups out of 24 rows; 32 join
  pairs).
- The same client found the mixed-type UNION/VALUES failure (N-070). A
  bytdbd built from HEAD (GOWORK=off, in a temporary worktree, since
  removed) behaves identically, so it is not a regression.

## Files

- New: `pgwire/numeric_bench_test.go`.
- Changed: `decimal/decimal.go` (AppendMantissa, Mantissa wrapper),
  `decimal/small_test.go`, `tuple/tuple.go`, `tuple/tuple_test.go`,
  `sql/hashkey.go`, `sql/numeric_workload_bench_test.go`,
  `pgwire/numeric.go`, `pgwire/numeric_internal_test.go`,
  `ai_docs/todo/next-list.md`.

## Gotchas

- **No Postgres on this machine now.** The previous session's
  `bytdb-numeric-pg` container (port 55432) and
  `/opt/homebrew/opt/libpq/bin/psql` are gone, and docker isn't
  installed. The difftest corpus skips without `BYTDB_DIFF_PG_URL`.
  N-070's Postgres behaviour is stated from select_common_type rather
  than probed.
- **Building HEAD's pgwire in a worktree** fails under the workspace,
  because go.work names `../btypedb`, which is relative to the repo.
  `GOWORK=off` builds it against the pinned release, which equals HEAD
  when there are no Go changes since the tag.
- **One-byte digit strings don't allocate.** A benchmark whose values
  all have one-digit mantissas (0.05, 0.10) hides the cost of a
  per-value string.
- **`AppendMantissa` is new public API** in the root module. pgwire
  doesn't use it, so the released pin keeps building. It ships with the
  next release.

## Next

Closed: N-059. Declined: None. Raised: N-070. Deferred: None.
Promoted: None. Moved: None. Updated: None. Full list:
`ai_docs/todo/next-list.md`.
