# N-078: wire parameters keep their type

Session: `9312b16a-48ee-4691-9227-6837177c6c09`. One item: the user
pasted N-078 from the Next list, then asked for /sess-wrap at the end.

## The problem, measured

pgwire decodes a timestamptz/timestamp parameter to int64 microseconds,
a date to int64 days and a uuid to its 16 bytes (`pgwire/values.go`
`decodeParamStyle`). `bindParams` substituted the bare value, so the
typed bind pass typed it by Go kind: bigint for both temporal types and
bytea for uuid. A throwaway probe (`pgconn.ExecParams` with declared
OIDs, both formats) ran 30 select shapes against bytdb and PG16
(`bytdb-numeric-pg`, :55432). Before the fix:

- `extract(epoch from $1)`, `date_part`, `date_trunc`, `to_char`,
  `age` with a bound timestamp: 42883 `function …(…, bigint) does not
  exist`. `$1 + interval '1 day'`: 42883 `bigint + interval`.
  `$1 between '2024-01-01' and …`, `$1 in ('…')`: 22P02 invalid input
  for type int.
- `select $1` declared timestamptz: `"1709548200000000"`, OID 25.
  `$1::text` printed the micros, and `$1::date` gave
  `4388158669-02-24`. A uuid's `$1::text` was `\x550e…`.
- **Silent corruption in raw positions.** `insert into t (d) values ($1)`
  with $1 declared timestamptz (psycopg sends every datetime that way)
  stored the date `4388158669-02-24`. A date into a timestamptz column
  stored `1970-01-01 00:00:00.019787+00`, and `where d = $1` matched
  nothing. This is the same root cause as the item, so it went in scope.

## Design

Option (b) from the item. The type has to travel with the value,
because only the wire knows that an int64 is a decoded timestamp. The
embedded API's int64 must stay a bigint, and its `time.Time` already
adapts to context.

```
pgwire Bind ── decode(oid) ──► sql.TypedArg{Val, Type: typeForOID(paramOID(i))}
                                   │
bindParams ── declaredValue ──► binder{vals, typs}
                                   │
         ┌─────────────────────────┼──────────────────────────────┐
  ExLit leaf (binder.lit)   bare select $1 (litItem)     raw: Pred.Val, INSERT,
  Typ = t                   → Ex item, ExLit{Typ: t}     SET (binder.sub): finite
                                                         ts/date → time.Time,
                                                         coerceLit converts per column

pgwire Parse ── declaredTypes(oids) ──► Stmt.DescribeParams(types)
                                          └─ declareParams: same binder, vals =
                                             the Params themselves, keep=true
```

- **`sql.TypedArg{Val any; Type bytdb.ColType}`** (new exported API).
  Val is normalized by `bindArg`, then has to be the type's runtime
  form: int64 for timestamp/date (a `time.Time` converts), a 16-byte
  `[]byte` for uuid, a '0'/'1' string for bit, and so on. nil is a
  typed NULL. A mismatch is the error `parameter value does not fit its
  declared type`.
- **`fixesType`** is a positive list: int, float, numeric, bool, bytea,
  uuid, timestamp, date, interval, citext, bit and varbit. Text-form
  types (text, jsonb, money, text[]) never fix a type, so those values
  stay adapting literals. That keeps bytdb's leniency, which Npgsql and
  JDBC need since they declare strings as text/varchar. It also keeps
  jsonb canonicalization and money's text form working.
- **Raw positions use `time.Time`** rather than a typed Pred/INSERT
  slot. coerceLit already converts a `time.Time` for timestamp and date
  columns (the embedded API's path), and index pushdown sees the same
  micros after typing. Infinities stay int64 sentinels: a same-type
  column reads them correctly, and no `time.Time` denotes them.
- **`Stmt.DescribeParams(types)`** (new exported API; `Describe()`
  delegates with nil) presets `info.Params` with the declarations and
  types the statement through `declareParams`. That function reuses the
  binder with `vals[i] = Param(i+1)`, so raw positions keep their
  Params for `note`, and `keep` skips LIMIT/OFFSET resolution. With no
  type that fixes, the statement comes back as is, so pgx's flow (no
  declarations) costs nothing.
- **pgwire**: `typeForOID` (int2/4/8 → TInt, json → TJSONB, varchar →
  ""); `prepared.declTypes` from the Parse OIDs, used at Parse and in
  `revalidate`; Bind wraps every value, NULL included, in a TypedArg of
  `paramOID(i)` (the declared OID, else the inferred one).
- **`branchType`** (`sql/expr.go`) now skips an untyped `Param` leaf as
  it skips NULL and string literals. Before, Describe typed
  `coalesce($1, now())` as text (and `coalesce($1, 5)` too) while
  inferring $1 as a timestamp. That predates N-078 but only showed once
  execution worked: rows carried timestamps under a text RowDescription,
  and pgx failed `cannot scan text (OID 25) into *time.Time`. /verify
  found it.

## Tests and evidence

- `sql/typed_arg_test.go`: 20 expression cases (extract/date_part/
  date_trunc/to_char/interval and date arithmetic/casts/coalesce/CASE/
  between, infinity, time.Time under a date declaration, uuid, varbit,
  text-declared stays adapting, typed NULL); a plain int64 still 42883;
  select-list and RETURNING types and names; raw positions (INSERT,
  ON CONFLICT, UPDATE, comparisons, infinity); EXPLAIN; four mismatch
  errors; DescribeParams (12 cases incl. LIMIT, INSERT…RETURNING,
  declaration-over-inference, and the coalesce/CASE fix). A mutation
  check (raw-position conversion disabled) reproduced the
  year-4388158669 date, so the test catches the bug.
- `pgwire/typed_param_test.go`: pgx's inferred flow, declared OIDs
  (15 shapes, both formats, RowDescription OIDs, typed NULL, named
  statement Describe), and column targets. Run on the old code it
  fails with the item's 42883.
- The probe after the fix matched PG16 on 27 of 30 select shapes. The
  other three: `date - date` is int8 (OID 20) against Postgres's int4,
  which is bytdb's one integer type; `$1 > 5` is accepted (N-080); and
  `array[$1]` renders micros (N-079). Both of those predate the item and
  reproduce with `now()` and no parameter.
- **/verify**: bytdbd served a scratch db on :5439 to a standalone pgx
  v5.10.0 client. It ran pgx's cache, describe, exec and simple modes
  over extract/date_part/date_trunc/coalesce, plus raw `ExecParams` with
  declared timestamptz/date/uuid/text in both formats (select $1 OIDs,
  arithmetic, casts, cross-type INSERT, WHERE, NULL, named Describe).
  The first run turned up the coalesce Describe bug and two mistakes in
  the client. The rerun passed all 32 checks.
- vet clean, gofmt clean; full suites green: root, sql, pgwire, both
  CLIs, and `sql/difftest` against PG16.

Learned: pgx's `QueryExecModeExec` sends **no** parameter OIDs
(`ExecParams(…, nil, …)`). It is not a declared-type client, so use
raw `pgconn.ExecParams` to imitate psycopg. And an untyped `$1 +
interval '1 day'` resolves $1 as an interval in Postgres too.

## Docs

`docs/features.md` § Parameters: a paragraph on Go kinds, `TypedArg`,
`DescribeParams`, the text-form leniency, and what the wire server now
does.

## Release note material (v0.26.0, N-076)

New exported API: `sql.TypedArg`, `sql.Stmt.DescribeParams`. pgwire
calls both, so the `GOWORK=off` pgwire build waits on the release, as
it already did for `Stmt.Notice`. Behavior: wire parameters are typed
by their declared or described OID, so `select $1` with a declared
type now describes that type, a declared timestamptz written to a date
column stores its day, and a typed NULL is NULL of its type.

## Next

Closed: N-078. Declined: None. Raised: N-079, N-080. Deferred: None.
Promoted: None. Moved: None. Updated: None. Full list:
`ai_docs/todo/next-list.md`.
