# Session: N-124, timestamp without time zone as its own type

- **Session ID:** `3a77eaca-72a0-498f-b25c-98b6916c58ed`
- **Date:** 2026-12-17
- **Base:** `bab6b4a` (N-120's session doc). Origin had nothing new.
- **Machine:** Apple M1 Pro. PG17 ran in a throwaway container
  (`postgres:17`, 17.11, on 127.0.0.1:55434), never the :55433 app-pg.
- **Commits** (pushed to origin/main with `/sw`):
  - `c6fa86c`: the code, tests and corpus: `timestamp without time
    zone` as its own type, plus the LAG/LEAD default fix found on the
    way;
  - `475ff36`: the docs (`docs/features.md`, `docs/gotchas.md`, the
    bytdb skill);
  - `f48b569`: this doc, with the next-list update, then `bb7f691`,
    which filled in these hashes;
  - `05c5167`: N-156, regexp_replace sizes its output before building
    it (the macOS `-race` timeout);
  - `73c5e85`: this doc and the next-list for N-156, then the commit
    that added these two hashes.
- **CI note:** `pgwire-released-pin` (allowed to fail) will fail until
  the next release: pgwire now uses new root API (`TTimestampNTZ`,
  `IsTimestamp`, `AppendTimestampNTZ`, `ParseTimestampNTZ`).

The user pasted N-124, which was marked "Needs the user": add a real
`timestamp without time zone` kind, or keep one timestamp type and move
the item to Non-goals. They chose the recommended answer, **add the real
type**, with existing columns staying timestamptz and the driver-visible
change accepted.

## Design

| SQL type | ColType (persisted) | int64 µs (storage, keys, binary wire) | text out | zone in text input | OID |
|---|---|---|---|---|---|
| timestamptz | `TTimestamp` (`timestamp`) | the instant | `2024-02-29 12:00:00+00` | applied | 1184 |
| timestamp | `TTimestampNTZ` (`timestamp_ntz`) | the clock read as UTC | `2024-02-29 12:00:00` | dropped | 1114 |

- **A new ColType, not a flag.** The item suggested a persisted column
  flag like `IntBytes`, but the kind must also live on expressions,
  parameters and literals, which carry a `ColType` and nothing else. So
  the kind is a type. Its persisted name is `timestamp_ntz` because old
  descriptors already say `timestamp` for `TTimestamp`, and those
  columns must keep reading as timestamptz.
- **Same microseconds.** bytdb computes in UTC whatever `TimeZone` is set
  to (`SET time zone` is stored for SHOW only, `sql/session.go`). Under a
  UTC session, Postgres's casts between the kinds are the identity, so
  storage, keys, joins, hash keys, comparison and the binary wire form
  are all shared. Only the static type, text I/O and the zone-aware
  functions differ. `bytdb.IsTimestamp` covers both kinds where the old
  code tested `== TTimestamp`.
- **`time.Time` into a timestamp column takes its UTC clock.** It is an
  instant, and this is the timestamptz → timestamp cast under a UTC
  session, the same rule a date column follows with its UTC day.
- **AT TIME ZONE** gets Postgres's two directions. A timestamptz gives
  the wall clock in the zone, now typed `timestamp` (the existing
  computation). A timestamp is read as wall time in the zone and gives
  the instant (`timezone~ntz`, `tz.Zone.Instant`, the DST rule that
  input already used).
- **Function variants.** `date_part`, `extract`, `to_char` and `timezone`
  dispatch on the kind through `funcCall.variant` (`~ntz`), so the eval
  functions see one kind each. Args of type date or unknown are still
  read as timestamptz, the category's preferred type.
- **Resolution rules**, all checked against PG17: timestamptz wins beside
  a timestamp; a date widens to the other side's kind (`dateToTimestamp`
  now takes the target kind); `date ± interval` is a timestamp;
  `date_trunc` keeps the kind (a date gives timestamptz); and
  `generate_series` takes the timestamp overload only with a timestamp
  bound and no timestamptz one. The typer (`typecheck.go`) and
  `exprType` (`expr.go`) both carry the kind, since the second
  describes result columns.
- **`localtimestamp`** (no parens) lowers to `now()::timestamp`.

## Found on the way

- **LAG/LEAD with an untyped default failed for every type.** `lead(id,
  1, '7') over (…)` reached the wire as a string in an int column (XX000,
  "result value does not match its column type"). It was the same on
  base, run against a `bab6b4a` build. The default now coerces to the
  value's type, and a date default widens to a timestamp value.
- **`timestamp - date` and `date - timestamp`** were refused; PG17 gives
  an interval. The date is now widened first.
- **`extract(timezone from timestamp 'infinity')`** is NULL in PG17, not
  0A000, so the refusal comes after the infinity check.
- Raised **N-154** (`timestamp(3) '…'` typed literals don't parse) and
  **N-155** (`pg_typeof` over an SRF folds to one row, N-094's shape).

## Tests and checks

- `n124_test.go` (root): parse/format of both kinds (zones, BC,
  infinities), the `…Kind` helpers, an engine column with `time.Time`
  and text, `Row.Time`, and the assignment casts.
- `sql/n124_test.go`: declared kinds, text I/O, the kind through
  aggregates, windows, CASE/COALESCE/GREATEST, arithmetic, casts and
  UNION; AT TIME ZONE both ways with the DST gap and overlap; to_char and
  extract zone fields; generate_series overloads; the LAG/LEAD default;
  a pre-N-124 column (made through the Go API with `TTimestamp`) that
  reads as timestamptz and converts with ALTER; Go value binding.
- `pgwire/n124_test.go`: OIDs 1114/1184 in RowDescription, text and
  binary results, pgx's typed parameters, and Describe's parameter and
  result OIDs.
- Corpus `9y_timestamp_kinds.sql` (47 statements) and a BC timestamp
  line in `9w_bc_dates.sql`. The `@bytdb` lines in `20_typing.sql` and
  `75_functions.sql` now match PG17 and lost their annotation. Lines that
  hit documented gaps compare by value: arrays are `text[]` (`@notype`)
  and `pg_typeof` returns text (`::text`).
- Twelve existing tests asserted the old single-type output (`+00` on a
  timestamp, `timestamp with time zone` in a catalog row, the
  `TIMESTAMP` driver name). They were updated to PG17's answers.
- Difftest against PG17 17.11 passes. The root and pgwire suites pass,
  with and without `-race`. gofmt, vet and staticcheck v0.8.2 (CI's pin,
  installed in the scratchpad; the one in `~/go/bin` is too old for Go
  1.26) are clean.

## Behaviour changes for users

- A `timestamp` column created from now on is OID 1114 and prints no
  zone: psycopg returns naive datetimes, node-postgres reads it in the
  client's local time, and pgx and database/sql return the clock as UTC.
- Columns created before keep timestamptz. `ALTER TABLE … ALTER COLUMN
  … TYPE timestamp` converts one. `docs/gotchas.md` says so, and also
  that timestamps are computed in UTC whatever `SET time zone` says,
  which the old one-type gotcha used to cover.
- `date + interval`, `localtimestamp` and `x AT TIME ZONE z` over a
  timestamptz are now typed `timestamp`, as in Postgres.

## N-156: the macOS `-race` timeout

After the push, CI's `test (macos-latest)` failed on
`TestNP16StringBombs` ("did not finish within 20s"), as it had on
N-120's push, so it was not from N-124. The user asked to record it as
N-156 and find the slow query. A throwaway probe test timed each
statement under `-race`. The probe was deleted afterwards.
`regexp_replace(repeat('a', 100000), 'a', repeat('b', 10000), 'g')` took
8.7 s of 10.4 s. Matching cost 0.6 s; writing the replacement cost the
rest. `expandPGRepl` wrote it one `WriteByte` per byte and the size cap
was checked after each match, so 256 MiB was built before the refusal.

The fix, in `sql/regexp_funcs.go`:
- `pgRepl` parses the replacement once into literal runs and
  references.
- The output size is summed from the matches first, with the same
  refusal rule as before.
- The output is built once into a pre-sized buffer.

The query now refuses in 0.016 s, and the test takes 2.6 s under
`-race`. `sql/n156_test.go` keeps the old expander as an oracle over
112,347 cases. Its SQL expectations were checked on a second throwaway
PG17 (stopped afterwards), and difftest passes.

## Housekeeping

- A scratch bytdbd (`-db probe.bytdb`, 127.0.0.1:55499) and a `bab6b4a`
  build (127.0.0.1:55498) served the probes. Both were stopped by PID,
  and the PG17 container was stopped.
- The scratchpad keeps the probe SQL files.

## Next

Closed: N-124, N-156. Declined: None. Raised: N-154, N-155, N-156.
Deferred: None.
Promoted: None. Moved: None. Updated: N-130, N-133 (notes).
Full list: `ai_docs/todo/next-list.md`.
