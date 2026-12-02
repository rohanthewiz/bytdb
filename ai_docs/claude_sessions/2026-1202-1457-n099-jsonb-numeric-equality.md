# N-099: jsonb compares numbers by value

Session: `611cca13-d964-4664-a2b3-427dd5c99d9c`. The session took up one
item, N-099. bytdb compared jsonb by the stored canonical text, which keeps
each number as written, so `'1.0'::jsonb = '1'::jsonb` was false. Postgres
17 says true.

## The decision

Each option that actually fixes it changes either the Go API or stored
data, so the user was asked. The options were:

- (a) A jsonb runtime type, following citext. Postgres-faithful, and `1.50`
  still prints `1.50`. It breaks the Go API: values become `bytdb.JSONB`,
  not `string`.
- (b) Normalize the numbers in the stored text. Small, but `1.50` would
  print `1.5`, and old rows would need rewriting.
- (c) Document and close.

The user chose (a).

## What Postgres 17 does (probed on `bytdb-pg17`)

- `'1.0' = '1'`, `{"a":1e3} = {"a":1000}`, `[1.50] = [1.5]` and
  `-0 = 0` are all true.
- DISTINCT, GROUP BY and UNION keep one row (the first spelling seen).
- A jsonb primary key refuses `{"a":1.5}` after `{"a":1.50}`.
- `@>` already compared numerically in bytdb (`jsonbEqual` uses
  `big.Rat`), so the item's guess about it was wrong.
- Numeric range: `1e131071` is accepted and `1e131072` refused, and
  `1e-16383` is accepted and `1e-16384` refused, all with `value overflows
  numeric format`. bytdb accepts any exponent (raised as N-100).
- Ordering ranks by type (`[] < null < "a" < 9 < 10 < true < {}`). bytdb's
  is still bytewise. This is now listed in the gotchas.

## Implementation

### Leaf package `jsonb`

- `jsonb.Doc` is a named string type. The root aliases it as
  `bytdb.JSONB`.
- `Key()` is the document's text with only its numbers rewritten, one
  spelling per value:
  - No leading or trailing zero digits, and no sign on zero.
  - Plain form while padding stays at or under 20 zeros (`1e20` prints as
    21 digits).
  - Otherwise digits, `e`, exponent (`1e21`, `15e-40`).
  - Plain integers, plain decimals and the `e` form are told apart by `.`
    and `e`, so different values never collide.
  - A number whose exponent has more than 9 digits is copied as written.
- The fast scan normalizes each number into a stack buffer and compares
  it. A document already in key form costs 0 allocations (tested).
- `Key()` is idempotent.
- `Cmp` and `Equal` compare Keys, with a same-text shortcut.
- `FuzzKey`: two numbers have equal keys exactly when `big.Rat` says they
  are equal. Every key is a JSON number of the same value and is its own
  key. It ran 2.6M executions clean and was added to the nightly CI
  matrix.

### `tuple`

- Both forms stay under `tagString`:
  - A key (`Append`) holds `Key()`.
  - A stored value (`AppendValue`) holds the text.
- So every jsonb value and key written before N-099 is still valid bytes.
  Only keys of documents holding numbers like `1.0` differ.
- `DecodeOneJSONB` decodes a string element straight into a `Doc`, boxed
  once.
- `Compare` and `rank` handle `Doc`. A plain string meeting a `Doc`
  compares as itself, because that is how it encodes. Comparing it by its
  Key would break `Compare` agreeing with byte order.
- Tests: `TestJSONBForms`, plus fuzz seeds and boundary values. Both tuple
  fuzzers ran clean.

### Root

- `keyLossy` covers jsonb, so a primary-key jsonb is also written into
  the row value.
- `coerce`:
  - jsonb takes a `JSONB`, a string or `[]byte`, all canonicalized
    (helper `jsonbInputText`).
  - It canonicalizes a `JSONB` too, because a Go caller can wrap any text
    in the type.
- `decodeRowCols` decodes jsonb columns through `DecodeOneJSONB`.
  - The column-type check is written inline. A `decodeCol` helper would
    not inline (cost 158) and added a call per value.
  - A benchmark against HEAD, interleaved, showed text rows at about
    187 ns either way and jsonb rows at 194 vs 184 ns, with the same 8
    allocations.
- Descriptor versions are now per table.
  - `descFormatVersion` is 2, the newest this build reads.
  - `descVersionFor` stamps 2 only when jsonb is in a primary key or
    index (`hasJSONBKey`). Everything else, sequences included, stays at
    `descVersionBase` = 1, so older builds still open those databases.
- `jsonb_migrate.go`: Open upgrades each table that has jsonb in a key and
  a descriptor older than 2, one transaction per table.
  1. Scan. Build each row's key and entries in the old form (jsonb as a
     plain string) and the new form, and keep only rows that differ.
  2. Delete all their old keys first.
  3. Write the new keys and the row value, which now carries the
     primary-key text. An occupied key is a collision. Open then fails
     with a `KindErr` that keeps `ErrUniqueViolation` and says, in the
     message, to fix one of the rows with the previous release.
  4. Stamp the descriptor.
- Other root changes:
  - `ValueOutText`, `Row.String`, `NormalizeValue` and `castDefault`
    handle `JSONB`.
  - `castToText` now gives the jsonb output form, which matches
    Postgres's ALTER COLUMN jsonb to text.
- Tests in `jsonb_migrate_test.go` fabricate pre-N-099 data (raw keys, no
  primary-key copy, a version-1 descriptor) and check:
  - Reopening upgrades the table: equal-value lookups hit every index
    kind, and the spellings survive.
  - A collision fails Open, and a second Open fails the same way.
  - The version stamp is 1 or 2 as expected.

### SQL layer

- jsonb producers return a `JSONB`: casts, `coerceLit` (via
  `canonJSONBVal`), and the `-> #> || -` operators (`renderJSONBVal`).
- Consumers accept a `JSONB` or a string (`jsonbText`).
- `compareVals`:
  - `JSONB` against `JSONB` uses `Cmp`.
  - `JSONB` against a string reads the string as jsonb text. The typer
    lets jsonb and text meet.
- Other places that now handle `JSONB`:
  - `kindOf` and `litType`.
  - `valText` and `typedText`.
  - `textOf`, which gives the output form.
  - `bindArg`, which passes a `JSONB` through.
  - EXPLAIN's literal rendering.
- `hashKey` needed nothing: `tuple.Append` of a `Doc` is already the key
  form.
- Bug found on the way: `renderLit` had no `JSONB` case. A jsonb DEFAULT
  was stored as `null`, so the default never applied.

### pgwire, stdlib, CLI

- `pgwire/values.go`: `JSONB` passes the fit check and is rendered with
  `AppendJSONB` (text, and binary as `\x01` + text). It also renders in
  `appendByKind`.
- The stdlib driver still returns the output form.
- The CLI's `displayValue` and `jsonValue` show the stored text, as
  before.

## Tests and verification

- New tests:
  - `jsonb/jsonb_test.go`.
  - `sql/jsonb_equality_test.go`: equality, IN, bound arguments as
    string and as `JSONB`, grouping, joins, set operations, IS NOT
    DISTINCT FROM, primary key, unique, ON CONFLICT and foreign keys.
  - Corpus `9d_jsonb_numeric_equality.sql`. Against a HEAD worktree it
    produced about 50 diff lines. With the change it passes, as does the
    whole corpus against PG17.
- Updated expectations: jsonb results are now `bytdb.JSONB` in
  `jsonb_ops_test`, `jsonb_output_test`, `jsonb_test` (sql and root),
  `rowoverhead_test`, `default_backfill_test` and `catalog_test` (version
  1 for a table without a jsonb key).
- Cross-version check:
  - A database was written with the released v0.26.0 (module cache,
    `GOPROXY=off`, pgwire's `go.sum`) and opened with this build. It
    upgraded: lookups by an equal value hit, and the duplicate primary
    key was refused.
  - v0.26.0 then refused the upgraded file: `descriptor format version 2
    is newer than this bytdb supports (1); upgrade bytdb`.
- `/verify`: a scratch bytdbd on 127.0.0.1:5439 driven by pgx. It
  checked:
  - Equalities in the simple protocol.
  - 23505 on the duplicate key.
  - DISTINCT 2 and GROUP BY 1.
  - Output printed as written (`{"a": 1.50}`, `[1000]`).
  - An extended-protocol parameter `{"a": 15e-1}` and `$1::jsonb`
    matching.
  - Binary `\x01{"a": 1.50}`, OID 3802.
- Root, pgwire and difftest all pass. gofmt and vet are clean.

## Side effects and notes

- **Go API change:** query values for jsonb are `bytdb.JSONB`, no longer
  `string`. The release notes must say so. `Row.String`, the stdlib
  driver and the wire are unchanged.
- pgwire already used the unreleased root API (N-098), so a `GOWORK=off`
  pgwire build still waits on the next release.
- Docs updated: gotchas (the equality, the API change, the upgrade, and
  ordering), features (the type table and the jsonb section), README, the
  bytdb skill, and testing (`FuzzKey`).
- `FuzzFormatJSONB` (N-098) is not in the nightly CI fuzz matrix either.
  It was left as it was.

## Next

Closed: N-099. Declined: None. Raised: N-100. Deferred: None.
Promoted: None. Moved: None. Updated: None. Full list:
`ai_docs/todo/next-list.md`.
