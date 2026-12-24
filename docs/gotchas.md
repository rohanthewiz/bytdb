# Considerations & Gotchas

bytdb makes deliberate trade-offs. This page is the honest list — what to know
before choosing it, and the sharp edges to avoid once you have.

## Sizing: the dataset lives in memory

The entire keyspace is memory-resident (copy-on-write B-trees); the file on
disk is a log, not a paging store. That is where the microsecond reads come
from, and it means **your working set must fit in RAM**. There is no buffer
pool, no spill-to-disk. Budget memory for the data plus a transient second
copy of hot tree nodes during writes/snapshots.

Rough figures to budget with (deep-look D-48, D-49):

- **About 280 bytes of heap per row** for a ~45-byte row with one secondary
  index (measured: 284 B/row). Every key and every value is its own
  allocation, and each B-tree node entry carries some 40 bytes of headers,
  so small rows cost several times their encoded size. Wider rows add
  roughly their encoded size; each further index adds an entry of about the
  indexed columns plus the primary key, plus the same per-entry overhead. A
  million such rows is roughly 0.3 GB before the transient copies above.
- **Startup replays the log:** about 0.8 s per million rows with one index
  on an Apple M3 with btypedb v0.9.0 (`BenchmarkDLOpen500k`: 389 ms for 500k
  rows and their index entries, a 78 MB file), single-threaded — a 50M-row
  database is most of a minute of downtime per restart. btypedb's main
  branch replays the same file in 104 ms (about 0.2 s per million rows:
  a reused read buffer and in-order appends, deep-look D-48); bytdb picks
  that up with the next btypedb release. Compacted files replay fastest;
  see the operational notes below.

Three guards stand between a growing heap and an OOM kill. All are on by
default. The **memory ceiling** applies once `GOMEMLIMIT` is set: past it,
inserts, updates, index builds and large reads fail with SQLSTATE 53200,
while DELETE, DROP and TRUNCATE still work. The **result row cap** (10M
rows) applies to every row set a single query holds in memory, and
breaching it fails with SQLSTATE 54000. The **transaction write cap** (10M
row inserts and updates) applies to everything one transaction stages
before commit, and breaching it also fails with SQLSTATE 54000. Edges
worth knowing:

- An unindexed `ORDER BY x LIMIT n OFFSET m` keeps only the best `n + m`
  rows as it scans (a bounded heap), so only those count against the cap —
  a top 10 over a huge table is fine. A large `LIMIT` still holds that many
  rows; an index on `x` avoids even that by reading in order and stopping.
  Without a `LIMIT`, `ORDER BY` holds every matching row.
- The cap is per row set, not per statement. A query can hold several
  capped sets at once, and the memory ceiling is what bounds their total.
- `Open` refuses a database that takes the live heap past `GOMEMLIMIT`
  while loading (`ErrOutOfMemory`; the file is unchanged). It loads the
  log's history, not just what is left at the end, so a database that was
  mostly deleted can need far more memory to open than to run. Open it once
  with a higher `GOMEMLIMIT`, run `VACUUM`, and the next open needs only
  the live data. A single transaction is read whole before any of it is
  counted, so one that is itself larger than memory (a bulk load in one
  commit, not yet compacted) can overshoot before it is refused.
- The ceiling reads the heap as of the last GC. With an explicit
  `SetMemoryCeiling` and no `GOMEMLIMIT`, the process can briefly hold up
  to about twice that figure between collections (GOGC=100), so leave the
  room.
- The write cap counts row writes, not distinct rows. Updating the same
  row twice in one transaction counts twice, because each update stages
  its own WAL record. DELETE and TRUNCATE are exempt. A delete stages
  about a tenth of what an insert does, and it is how you free space.
- A whole-table `UPDATE` over the write cap fails during its scan, before
  it writes anything. Batch it by key range and commit between batches.
  10M staged writes is still 3.5 to 10 GB, so on a smaller host either
  set `GOMEMLIMIT` (the ceiling then stops the transaction first) or
  lower the cap with `SetMaxTxnWrites` / `bytdbd -max-txn-writes`.

## Concurrency model

- **One writer at a time — by default.** Out of the box, a writable transaction
  holds the engine-wide writer lock from `BEGIN` to `COMMIT`/`ROLLBACK`; other
  writers queue behind it. Readers never wait — they run on lock-free
  snapshots. The upside of the queue: every transaction is serializable for
  free.
- **Concurrent writers are opt-in.** Opening with
  `bytdb.WithConcurrentWrites()` switches the engine to optimistic
  concurrency: writers build transactions in parallel against COW snapshots
  and validate at commit, and a losing commit surfaces as
  `bytdb.ErrTxConflict` (SQLSTATE **40001** on the wire). Isolation levels,
  retry responsibilities, and sequence semantics all change with it — read
  [Concurrency & Isolation](concurrency.md) before turning it on.
- **Keep write transactions short.** In the default mode a long-running write
  block stalls every other writer in the process (and every other wire
  connection) — which is why the wire server ships with a 5-minute
  idle-in-transaction timeout *on by default*. Under concurrent writes a
  long block doesn't stall anyone, but it widens its own conflict window.
- **Reentrancy trap (guarded):** calling a one-shot write, DDL, or a second
  writable transaction *from the goroutine that already holds the open write
  transaction* would deadlock the engine forever, because the writer lock is
  not reentrant. The engine detects this and returns an error telling you to
  use the `Txn` methods instead (`engine.go`). Structure code so
  everything inside `WriteTxn` goes through the `tx` it is given.
- **DDL cannot run inside a transaction block** — every schema change gets its
  own transaction.
- **A multi-statement Query or a pipeline is one implicit transaction**, as in
  Postgres: `UPDATE ...; INSERT ...` sent as one simple-protocol Query, or
  queued in one `pgx.Batch`, commits as a whole, and a failure rolls back the
  statements before it. The one difference is DDL, which cannot join a
  block: a DDL statement inside such a unit commits the writes before it and
  runs on its own, and the writes after it start a fresh implicit
  transaction. Keep schema changes out of batches whose writes must be atomic
  with them. (The implicit transaction opens at the unit's first write, so a
  read-only batch never takes the writer lock; a single statement still
  autocommits, with its optimistic-conflict retry.)
- **Advisory locks have no deadlock detector.** `pg_advisory_lock` waits until
  the lock frees, the statement times out, or the client cancels; two
  sessions waiting on each other's locks wait for a timeout, where Postgres
  would break the cycle. Taking an advisory lock inside a writable block in
  the default mode also holds the writer lock while waiting. Set
  `statement_timeout` (or use `pg_try_advisory_lock`) where that matters. The
  lock table belongs to one `DB` value, shared by its sessions — every
  connection of one wire server.
- **Don't write from inside DB-level iteration.** `DB.Ascend`/`All`/etc. hold a
  read lock for the whole loop; a write inside the loop deadlocks. Transaction
  iterators (`Tx.Ascend`, engine `Scan`) are snapshot-based and lock-free —
  prefer them.

## Durability nuances

- **Visibility slightly precedes durability.** A commit becomes visible to new
  snapshots before its WAL fsync completes; the *writer* is not acknowledged
  until the bytes are on disk. A reader can therefore briefly observe a write
  that a power cut would lose. Consequence: a commit error means "durability
  unknown," not "not applied" — replay drops it on restart.
- **`SyncEverySecond` loses up to ~1 s** of acknowledged writes on power loss.
  `SyncAlways` (the default) never loses an acknowledged write, at the cost of
  a (group-committed) fsync per commit — on macOS that is `F_FULLFSYNC`,
  measured at ~4 ms; on Linux server hardware typically far cheaper. See
  [Benchmarks](benchmarks.md).
- **Sticky write errors.** After a failed WAL append the store refuses further
  writes (reads keep working) — fail-stop beats silently diverging from disk.
  Background sync/compaction/sweep errors surface on `Close`; check its error.
- **Replication is asynchronous.** The ship interval is the data-loss window
  for a lost disk; call `ShipNow` after critical commits if that matters. See
  [Replication & Backup](replication.md).

## SQL that is deliberately not there

Parse-time rejections with pointed errors:

| Not supported | Use instead / note |
|---|---|
| `ALTER INDEX` other than `RENAME TO` (`SET TABLESPACE`, storage parameters, `ATTACH PARTITION`) | bytdb has no physical storage settings to tune |
| `ADD UNIQUE USING INDEX`, `UNIQUE NULLS NOT DISTINCT` | `ADD [CONSTRAINT n] UNIQUE (cols)` |
| A lone `ALTER TABLE ... ADD PRIMARY KEY` (every table already has one) | Replace it: `DROP CONSTRAINT t_pkey, ADD PRIMARY KEY (...)` — the only multi-action `ALTER TABLE` accepted |
| `ALTER COLUMN TYPE` on a foreign-key column (either side), other than between integer widths | Drop the constraint, change the type on both sides, re-add it |
| `RIGHT` / `FULL` / `NATURAL` joins | Rewrite as `LEFT`/`INNER` |
| An alias on a parenthesised join, `(a JOIN b ON ...) j` | Alias the tables inside, or join a derived table: `(SELECT ... FROM a JOIN b ON ...) j`. Parenthesised joins without an alias work |
| `SELECT *` over `JOIN … USING` listing the USING column once | Both tables' copies are listed; name the columns you want (an unqualified USING column is the merged one) |
| `CREATE TABLE ... AS SELECT` | `CREATE TABLE` with a primary key, then `INSERT ... SELECT` |
| `LOCK TABLE` as mutual exclusion under `WithConcurrentWrites` | It parses and does nothing; in the default mode writes serialize anyway, but under concurrent writes use a row both sessions update, or `SERIALIZABLE` |
| Type modifiers on casts (`'abc'::varchar(2)`, `timestamp(3)`) and typed literals (`varchar(2) 'abc'`, `char(1) 'xy'`) | They parse and are not applied: the cast converts to the base type, without truncating. `numeric(p, s)` is the exception: it rounds and range-checks as in Postgres; so is a bit length (`bit(2) '101'` is `10`), and interval's fields and precision |
| `WITH RECURSIVE`; `WITH` on INSERT/UPDATE/DELETE; data-modifying CTEs | CTEs are SELECT-only and non-recursive |
| Writable or materialized views; `WITH CHECK OPTION` | Views are read-only, materialized per statement |
| FK `MATCH FULL/PARTIAL`, `ON UPDATE CASCADE`, `ON DELETE/UPDATE SET NULL/DEFAULT` | `MATCH SIMPLE` with `NO ACTION`/`RESTRICT`/`ON DELETE CASCADE` only — rejected rather than silently weakened |
| Postgres's order-dependent answer when one child row references the same parent row through a `NO ACTION` key and an `ON DELETE CASCADE` key | bytdb runs every cascade, then checks the `NO ACTION` keys at the statement's end, so deleting the parent row succeeds (the cascade removes the child) whichever key was created first. Postgres fires its foreign-key triggers in creation order: if the `NO ACTION` key is older, its check runs while the child still exists and the delete fails with 23503; created the other way round, it succeeds as in bytdb. Give both keys the same action if the answer matters (N-148) |
| `TRUNCATE ... CASCADE` | Name every referencing table: `TRUNCATE parent, child` (the error's HINT lists them) |
| `ON CONFLICT ON CONSTRAINT name`, index predicates in the conflict target | Name the columns: `ON CONFLICT (col, ...)` |
| Time-of-day, `CHAR(n)` | `TIME` → use `TIMESTAMP` |
| Backward-compatible tzdata names (`AT TIME ZONE 'Japan'`, `'NZ'`, `'US/Pacific'`) | Which of them exist depends on the system's tzdata, in Postgres and in bytdb alike (some Linux distributions ship them separately), so they can work on one machine and not another. Zone names match in any case on every platform, as in Postgres (`'america/new_york'`), and so do abbreviations (`'pst'`) and POSIX strings (`'utc+3'`) |
| Backreferences and lookaround in patterns, and basic-syntax patterns (flag `b`); `citext[]` arrays | Patterns are RE2 syntax, with Postgres's character classes and `\m \M \y \Y \Z` escapes translated (see the class row below) |
| `ARRAY[…]` / `ARRAY(SELECT …)` of non-text elements, and `unnest(ARRAY[1, 2])` | bytdb's arrays are `text[]`: the elements hold the text Postgres prints for them (`ARRAY[now()]` is `{"2024-03-05 10:30:00+00"}`, booleans `{t,f}`), and the column is described as `text[]` where Postgres names the element type's array (`ARRAY[1]` and `ARRAY[1] \|\| 2` are `integer[]` there), and `unnest` returns text where Postgres returns the element type; cast the result (`unnest(…)::int`). `ARRAY[1] \|\| '{x}'` keeps `x` where Postgres refuses it as an integer. Such arrays also order by that text, element by element: `ARRAY[10] > ARRAY[9]` is false here and true in Postgres |
| Case-insensitive matching (`~*`, `ILIKE`, citext, flag `i`) of a few non-ASCII letters | Folding follows Unicode's case orbits, not the locale's `lower()`: ſ (U+017F) matches `s`, the Kelvin sign matches `k` and ς matches σ, where Postgres says no; İ (U+0130) does not match `i`, where Postgres's ILIKE says yes. ASCII and ordinary letters of every script fold the same in both |
| Regex classes and word boundaries under a locale other than `en_US.utf8` (glibc) | `\w`, `\s` and the POSIX classes (`[[:alpha:]]`, `[[:upper:]]`, ...) match non-ASCII text by glibc's `en_US.UTF-8` tables, whatever the database's collation; `\d` is ASCII, as there. The word-boundary escapes `\m`, `\M`, `\y`, `\Y` see ASCII word characters only (`\m` and `\M` are any boundary), so next to a non-ASCII letter they can find a boundary Postgres does not. `\b` and `\B` are word boundaries here, where ARE reads them as a backspace and a backslash |
| A regex with a non-greedy quantifier and greedy ones (`(.*?)(\d+)(.*)`) | RE2 picks Perl's match (`{abc,01234,xyz}`) where Postgres's mixed-greediness rule gives `{abc,0,""}`; an all-greedy pattern matches as in Postgres |
| `money` in another locale (`lc_monetary`), and `avg(money)` (Postgres has none either) | money prints as `$1,234.56` (en_US/C); cast to `numeric` for other formats or an average |
| `sum()` over a bigint column of a CTE, derived table or view | `sum(bigint)` is numeric, as in Postgres, for a stored bigint column, a `::bigint` cast, a literal past int4 and arithmetic over them; a CTE's, derived table's or view's columns carry no integer width, so a sum over one stays bigint (and raises `bigint out of range` past 2^63-1). Cast it: `sum(n::numeric)` or `sum(n::bigint)` |
| `to_hex` of a negative integer expression | Postgres gives the two's complement at the argument's width: `to_hex(-1)` is `ffffffff` for an integer, `ffffffffffffffff` for a bigint. bytdb's integers are all bigint at run time, so it reads the width from the argument's form: a literal in integer range, a cast to `int`/`smallint`, or an `integer`/`smallint` column gives the 32-bit form, and arithmetic or `generate_series` (integer in Postgres) the 64-bit one. Cast the argument (`to_hex((a + b)::int)`) to get Postgres's answer |
| `round(int)`, `ceil(int)`, `trunc(int)`, `sign(int)` result type | bigint here, double precision in Postgres (values agree); `round(int, n)` is numeric in both |
| Array types other than `TEXT[]`; multi-dimensional arrays; array `@>`/`&&`; slices (`a[1:2]`) | One-dimensional text arrays with `= ANY(col)`, subscripts (`a[1]`, 1-based, NULL out of bounds), `\|\|` (concatenate, append, prepend), `array_cat`/`array_append`/`array_prepend`, `array_remove`, `array_position`, `cardinality`, `array_to_string`, `array_length`, `unnest` |
| `jsonb_set`, `jsonb_build_*`, `jsonb_agg`, `to_jsonb`, jsonpath (`@?` `@@`), `#-`, jsonb indexes | Read-modify-write with `\|\|` and `-`; the operator family covers reads |
| Expression column defaults beyond the clock markers | Constants plus `DEFAULT now()` / `current_date` only; `nextval(...)` as DEFAULT → use `SERIAL` or put `nextval('s')` in VALUES |
| `NULLS FIRST/LAST` in `CREATE INDEX` | NULL placement follows the key encoding: ascending columns put NULLs first, descending last |
| `EXPLAIN ANALYZE` | `EXPLAIN` only — execution is not instrumented |
| Aggregates, window functions, set-returning functions, subqueries, or placeholders inside `CHECK` (or `ALTER COLUMN ... TYPE ... USING`) | — (refused at definition, as in Postgres) |
| `SELECT DISTINCT ON (...)` | Plain `DISTINCT` works; keep-first-per-group needs application code |
| `SELECT DISTINCT ... ORDER BY <expression>` | Order by output column names or positions — a sort key the projection dropped would decide which duplicate survives |
| `DROP SEQUENCE ... CASCADE`, `OWNED BY table.column` | Nothing can depend on a sequence yet; `OWNED BY NONE` parses |
| `COPY` | — |
| Streaming every result through portal suspension | A plain `SELECT` (the shape that streams: no sort, aggregate, window, `DISTINCT`, set operation, `WITH`, view, sequence write or `FOR UPDATE`) pages as in Postgres: its scan stays suspended between row-limited `Execute`s and holds no rows (N-149). Any other statement is computed (and held) whole on the first `Execute`; paging it saves round trips, not server memory |

Out-of-band query cancellation **works**: the server issues real
BackendKeyData secrets, honors `CancelRequest` (SQLSTATE 57014), and
`SET statement_timeout` bounds every statement — a runaway query no
longer wedges the global writer lock. `SET`/`RESET` parse; parameters
other than `statement_timeout`, `search_path`, and `time zone` are accepted
and ignored (`time zone` is remembered for `SHOW`, but timestamps are still
computed in UTC: see below), and `SET LOCAL` degrades to session scope.

Deliberate Postgres *divergences* to know about:

- **Timestamps are computed in UTC whatever `TimeZone` says.** `SET time
  zone` is accepted and `SHOW` reports it, but a `timestamptz` prints with
  `+00`, zone-less `timestamptz` input reads as UTC, and the casts between
  `timestamp` and `timestamptz`, which Postgres makes through the session
  time zone, keep the microseconds as a UTC session does.
- **Columns created before N-124 are `timestamptz` whatever their DDL
  said.** `timestamp` and `timestamptz` are two types as in Postgres since
  then (a `timestamp` is OID 1114, prints no zone and drops one from its
  input), but earlier versions folded `WITHOUT TIME ZONE` away and stored
  one type, so an existing `ts timestamp` column keeps describing itself as
  `timestamptz` and printing `+00`. `ALTER TABLE t ALTER COLUMN ts TYPE
  timestamp` converts it, keeping the stored clock. The same schema run
  fresh creates a `timestamp` column, which drivers read as a naive
  datetime (psycopg) or, in node-postgres, as the client's local time.
- **`JSON` is an alias for `JSONB`.** Documents canonicalize on write
  (compact, keys sorted) — Postgres's verbatim-text `json` behavior (key
  order, duplicate keys, whitespace) is not preserved. A `json` value also
  takes jsonb's number range: `'1e131072'::json` is refused with 22003,
  where Postgres's `json` keeps any number's text.
- **jsonb is stored compact but printed as Postgres prints it.** The stored
  value is compact text with keys sorted lexically and numbers kept as
  written (`{"a":2,"bb":1,"c":1e3}`). Wherever a jsonb becomes text (the
  wire, `::text`, `->>`/`#>>` of a container, `concat`/`format`, assignment
  to a text column, the `database/sql` driver, error DETAIL), it is rendered
  as Postgres's jsonb output: `{"a": 2, "c": 1000, "bb": 1}`, with spaces,
  keys by length then bytes, and numbers as numeric prints them. The Go
  API's query results carry the stored compact text (as a `bytdb.JSONB`);
  `bytdb.FormatJSONB` renders it. A number with an exponent past ±1000
  prints as written rather than expanding to a thousand-odd digits (a
  zero prints `0` whatever its positive exponent, as in Postgres).
- **jsonb compares numbers by value, as Postgres does** (N-099):
  `'1.0'::jsonb = '1'::jsonb`, `'[1e3]' = '[1000]'`, `'-0' = '0'`, and a
  jsonb primary key, unique constraint, join, `DISTINCT`, `GROUP BY` or
  `UNION` treats them as one value while each row keeps its spelling.
  The Go API returns jsonb as `bytdb.JSONB` (a named string type; it was
  a plain `string` before N-099), so `v.(string)` on a jsonb value no
  longer matches: use `v.(bytdb.JSONB)` or `Row.String`. A database
  written before N-099 with jsonb in a primary key or index has those
  keys rewritten once when it is opened (only documents with numbers like
  `1.0` or `1e3` change), after which the table's descriptor is version 2
  and older bytdb builds refuse to open the database. If two such rows
  are one value now, Open fails and names them: open with the previous
  release and change or delete one.
- **jsonb ordering is not Postgres's.** `ORDER BY` and index order are
  bytewise on the document text with its numbers in one spelling, so
  `10` sorts before `9` and documents of different kinds interleave;
  Postgres ranks by kind (object > array > boolean > number > string >
  null) and compares numbers by value. Equal documents still sort
  together.
- `DISTINCT` inside a window aggregate (`COUNT(DISTINCT x) OVER (...)`)
  **works** here — Postgres rejects it ("DISTINCT is not implemented for
  window functions"); DuckDB supports it the same way.
- A **bare column name in `ON CONFLICT DO UPDATE`** (`SET n = n + 1`, or in
  its `WHERE`) reads the existing row here. It is an extension: Postgres
  refuses the name as ambiguous (42702), because `excluded` has the column
  too. Qualify it (`SET n = t.n + 1`) in SQL that must also run on Postgres.
  In a subquery of the clause bytdb refuses it as well.
- Sequence allocation is **transactional** in the default single-writer mode:
  a `nextval` in a rolled-back transaction is not consumed, so the value is
  handed out again later. Postgres burns it. Code that relies on rolled-back
  values staying burned (rare, but it exists) will see reuse. Under
  `WithConcurrentWrites` allocation switches to Postgres's non-transactional
  behavior — a rollback leaves a gap
  ([Concurrency & Isolation](concurrency.md)).
- Identity columns use **MySQL's collision rule**: an explicit insert bumps
  the counter past itself, so draws after a restore never collide.
- A subquery's reference to an **ungrouped column** of the aggregate query
  around it (`SELECT x, (SELECT t.n) FROM t GROUP BY x`) fails with 42803
  when the reference is evaluated, not when the query is parsed. A
  reference that never evaluates, because the subquery's `WHERE` drops
  every row or there are no groups, returns a result where Postgres
  refuses the query.

Five semantic notes that surprise people (all Postgres-faithful):

- **`NaN` is a value, and it sorts last.** A float column stores `'NaN'`, in
  a key too; every NaN equals every other, and NaN sorts above every number,
  `Infinity` included, so `ORDER BY f` puts it last and `GROUP BY f` makes one
  group of them. A stored `-0` keeps its sign (`'-0'::float8` reads back as
  `-0`) but compares equal to `0`.

- `x NOT IN (...)` with a NULL in the list matches **zero rows** — three-valued
  logic, same as Postgres.
- Text-vs-number comparison errors with `operator does not exist` rather than
  coercing; a *quoted untyped literal* against a typed column still adapts
  (`'42'` works where `42` does). That adaptation happens everywhere a
  literal has a typed neighbor (comparisons, `IN`, `ANY`, `BETWEEN`, `CASE`,
  `COALESCE`, arithmetic, `CHECK`, subqueries, CTEs and views), and a
  literal that cannot take the type is `invalid input syntax` (22P02).
  Pairings Postgres has no operator for are refused the same way:
  `1 = true`, `timestamp + 1` (write `timestamp + interval '1 day'`, or use
  dates: `date + 1` is the next day), and `integer || integer`.
  Two pairings Postgres refuses are accepted on purpose: an integer bound
  to a placeholder against a `date` or `timestamp` (compared as the day or
  microsecond count, which is how the Go API may bind one; an integer
  written in the SQL is refused, `now() > 5` is 42883), and raw 16-byte
  `bytea` against a `uuid`. Any value assigned to a `text` column stores
  its text output, as Postgres's assignment cast does (`now()` stores the
  timestamp's text).
- `LAST_VALUE(v) OVER (ORDER BY k)` returns the current row's last *peer*,
  not the partition's last row — the default frame ends at the current row's
  peer group, exactly as in Postgres. The fix is Postgres' usual one, an
  explicit frame: `OVER (ORDER BY k RANGE BETWEEN UNBOUNDED PRECEDING AND
  UNBOUNDED FOLLOWING)`. `NTH_VALUE` is frame-limited the same way.
- **A month `RANGE` offset never moves a frame back at a month end.**
  `ts - interval '1 mon'` clamps the day to the shorter month, so a later
  row can reach back further than the one before it: `2024-03-29 22:00`
  reaches `02-29 22:00`, but `03-30 00:00` reaches `02-29 00:00`.
  Postgres starts each row's frame where the previous row's started or
  later, and bytdb does the same (N-125), so `03-30 00:00`'s frame starts
  at `02-29 22:00`: it leaves out the rows from `02-29 00:00` to
  `02-29 22:00` that the offset itself names. Frame ends behave the same
  way, so an end can take in rows past its own threshold. Month
  offsets over `date` keys, or over timestamps at midnight, never step
  back. For the exact window, use a correlated subquery or a self-join
  on `u.ts BETWEEN t.ts - interval '1 mon' AND t.ts`.

## Performance edges

- **Index your foreign-key columns.** FK enforcement goes through the
  ordinary planner: unindexed child FK columns turn every parent
  DELETE/UPDATE check into a child-table scan. Same advice as Postgres.
- **Views and CTEs materialize per statement.** The whole result set is
  computed and held in memory each time a statement names them — there is no
  predicate pushdown into a view and no index on a view. Joins against them
  are hash joins (linear), but a view over a huge table is still a huge
  materialization.
- **Hash joins need hash-compatible types.** Integers, floats and numerics
  hash together; so does an integer with a date or timestamp. An equality
  whose operands need dynamic coercion (text against a non-text) cannot be a
  hash key: when the join has another equality that can, the join hashes on
  that one and checks the odd one per bucket row (NP-44); when it has none,
  it falls back to a nested loop, as non-equality joins do.
- **A condition that matches most of a table still takes the index.** With
  no statistics the planner uses an index whenever a condition can bound it,
  and an index scan fetches each row by a primary-key lookup: over a range
  holding 99% of 100k rows it costs about 3.4x a full scan. An aggregate
  that ignores row order (`count`, `sum`, `min`, `max`, … but not
  `string_agg` or `array_agg`) reads such a range in primary-key batches
  instead, at about 1.4x (N-153), and one that reads only the index's
  columns and the primary key (`count(*)`, `sum(k)` over an index on `k`)
  from the index entries alone, at about half a full scan (N-158; not for a
  numeric, interval, citext, jsonb or float column). So does a `SELECT` of
  just those columns (`SELECT k FROM t WHERE k > 10`, N-160), unless it is
  `FOR UPDATE`, which fetches the rows it locks, and so does an `IN`, `ANY`,
  `ALL` or `ARRAY` subquery's set (N-163). `EXPLAIN` shows a scan
  answered from the entries as `Index Only Scan` (N-161). Where a condition is
  known to be non-selective, writing it on an expression (`status || '' =
  'active'`, `a + 0 = 0`) keeps it a filter on a full scan.

## Schema-change edges

- `ADD COLUMN ... NOT NULL` without a `DEFAULT` is allowed **only on an empty
  table** — existing rows would read NULL. With a non-NULL `DEFAULT` the rows
  are backfilled, so `NOT NULL DEFAULT x` is fine on a non-empty table (at
  O(rows), unlike the O(1) defaultless `ADD COLUMN`).
- `ALTER COLUMN ... SET DEFAULT` does **not** touch existing rows (as in
  Postgres). Only `ADD COLUMN ... DEFAULT` backfills.
- `ALTER COLUMN TYPE`, the primary-key replacement, and `ADD COLUMN` of an
  identity column **rewrite the whole table in one transaction** (the type
  change and key replacement also rebuild every index). They share the
  one-shot backfill's memory profile and its `DefaultBackfillLimit` refusal;
  on a table over the cap, copy into a new table in batches instead.
- On a **large** table, prefer `ADD COLUMN` (no DEFAULT) + `ALTER COLUMN SET
  DEFAULT` + a batched `UPDATE` + `ALTER COLUMN SET NOT NULL` over the one-shot
  `ADD COLUMN ... NOT NULL DEFAULT x`. The one-shot form is atomic, so every
  rewritten row stays live in memory until the commit — measured at roughly
  +0.7–1 KB of transient heap *per row* (on top of the table itself) for a
  ~60-byte row. The batched path bounds that by the chunk size, and
  `SET NOT NULL`'s validating scan rewrites nothing at all.
- The engine **refuses** a one-shot backfill over `DefaultBackfillLimit`
  (1M rows) rather than letting it run into an OOM kill part-way through
  the migration. The error names the batched recipe above. Raise or
  disable the cap with `Engine.SetBackfillLimit(n)` — `0` or less means no
  limit. The defaultless `ADD COLUMN` rewrites nothing and is never
  capped, however low the limit is set.
- The limit counts rows, not bytes, so wide rows can fill memory below it.
  With a memory ceiling in force, the rewrites above also check it every
  1,024 rows and fail with SQLSTATE 53200 if they cross it part-way. The
  whole statement rolls back and the table is left as it was.
- `DROP COLUMN` cannot drop a primary-key column: a bytdb table always has a
  primary key. Postgres drops the key with the column. Every other dependent
  follows Postgres: the column's indexes, CHECKs and own foreign keys go
  with it, and a foreign key referencing it needs CASCADE.
- Views are not tracked per column. Postgres refuses `DROP COLUMN` (or, with
  CASCADE, drops the view) when a view reads the column. bytdb resolves a
  view's columns when the view runs, so the drop goes through and the view
  fails when next queried. `DROP TABLE` and `DROP VIEW` do track the views
  that read them.
- A cascading drop sends one `drop cascades to …` NOTICE per dropped object.
  Postgres sends one notice, "drop cascades to N other objects", with the
  list in its DETAIL, when there is more than one.
- **A schema change under a prepared statement answers 0A000 as in Postgres**
  ("cached plan must not change result type"). That happens when the client
  holds the statement's description from an earlier round trip (pgx's
  statement cache, `QueryExecModeDescribeExec`). pgx then re-prepares. The
  one-round-trip pipeline `Parse`/`Bind`/`Describe`/`Execute`/`Sync` (pgx's
  `QueryExecModeExec`, libpq's `PQexecParams`) runs with the new shape
  instead (N-120). Postgres gets that by holding locks from Parse to Sync,
  which makes the `ALTER` wait. bytdb doesn't make the DDL wait. It
  answers the `Describe` with the shape the `Execute` produced, which is
  what Postgres would send had the DDL committed first.
- Dropped-column data is not rewritten out of existing rows — it lingers under
  a retired column ID (invisible, but occupying space) until rows are updated
  or compaction-adjacent rewrites happen. Re-adding the same name gets a fresh
  ID; old data can never resurface.
- **Names over 63 bytes stored before identifiers were truncated.** bytdb
  once kept long identifiers whole, and the engine's Go API still does.
  SQL now truncates every identifier to 63 bytes, so it names such an
  object by its first 63 bytes. The engine resolves that form to the
  stored name: it tries the exact name first, then (for a name over 63
  bytes, from a string or the Go API) its truncation, then the one
  longer stored name with those first 63 bytes. Reads, writes, CHECK and
  foreign-key enforcement, views, sequences and DDL all keep working. A new
  object may not take a name a stored long one answers to (42P07), since
  it would hide the old one from SQL for good. Two long names that share
  their first 63 bytes resolve to neither, and the engine refuses to
  create a second one. Catalogs (`pg_class`, `information_schema`) show
  the stored long name. To migrate, rename each table, column and index
  to its own truncation (`ALTER TABLE <name> RENAME TO <name>`, `RENAME
  COLUMN`, `ALTER INDEX … RENAME TO`); the rename is allowed because the
  name resolves to that same object. A long constraint name can only be
  dropped and re-added, since bytdb has no `RENAME CONSTRAINT`.
- **Index names are scoped to their table**, not to the schema as in
  Postgres. Two tables can each have an index `idx_id`, and an index can share
  a name with a table, view or sequence. A collision within one table is
  still Postgres's `relation "x" already exists` (42P07,
  `bytdb.ErrRelationExists`), as is any collision among tables, views and
  sequences, which share one namespace.

## Two different "index" features

Easy to confuse:

- **Engine/SQL indexes** (`CREATE INDEX`, `e.CreateIndex`) are persisted in the
  catalog and maintained transactionally. These are the ones you want.
- **btypedb runtime indexes** (`kv.CreateIndex(name, compareFn)`) take arbitrary
  Go comparator functions and therefore **cannot be persisted** — they must be
  re-registered after every `Open`, and creation does a full O(n log n) build
  with writers paused.

## TTL behavior

- Expiry is exact at read time (an expired key reads as absent immediately) but
  **reclamation is lazy**: the sweeper runs every 500 ms and removes ≤512 keys
  per pass, so memory and log space trail expiry under heavy TTL churn.
- `Len` counts expired-but-unswept keys; `LiveLen` excludes them (and costs
  O(expired) to answer).

## Encryption caveats

- **Value-only scope**: the tuple-encoded primary key stays cleartext on
  disk. Aimed at surrogate-ID/UUID primary keys — PK column values are not
  protected. See [Encryption & Security](security.md).
- **No online key rotation or in-place conversion** — migrate by copying rows
  into a fresh database opened with the new key.
- **Lose the key, lose everything**: replicas and backups are ciphertext
  under the same key.

## Operational notes

- **The WAL grows until compaction.** Auto-compaction triggers at ≥32 MB *and*
  ≥100% growth since the last compaction (both tunable via
  `btypedb.WithAutoCompact`, or disable with `btypedb.WithAutoCompactDisabled`
  and run `Engine.Compact()` / SQL `VACUUM` yourself; `Stats().LogBytes -
  LogBaseBytes` is the growth it measures). Startup replays the whole file
  (about 0.8 s per million rows, see Sizing); a huge uncompacted log means a
  slow open. Compaction also rolls the replication generation — see
  [Replication & Backup](replication.md).
- **One engine per file, enforced.** `Open` takes an exclusive lock on a
  `<path>.lock` sidecar and fails fast with `bytdb.ErrLocked` (carrying the
  holder's `holder_pid`) if another engine — in another process, or an
  unclosed one in this process — already has the file. `Close` releases it,
  and the OS releases it if the holder dies, so a crash never leaves a stale
  lock to clean up; the sidecar file itself stays on disk by design (deleting
  it would race a concurrent `Open`). The wire server is the intended way to
  share a database across processes. Within one process, sharing is free:
  every `*sql.DB` the [`stdlib` driver](stdlib.md) opens on a path reuses the
  same engine. The lock is btypedb's, so a raw `btypedb.Open` of the file is
  refused too (`bytdb.ErrLocked` and `btypedb.ErrLocked` are the same error).
  It is advisory `flock` (share-mode on Windows): it does not stop a copy
  tool, and on network filesystems without working `flock` (older NFS) it
  may not exclude other hosts.
- **Online backup**: `Engine.Backup(destPath)` writes a consistent
  point-in-time copy without blocking readers or writers;
  `Engine.BackupTo(w)` streams the same bytes. Restoring is just `Open` on
  the copy. Never copy the live file by hand while the process runs — a raw
  copy can catch a torn tail mid-append. `Backup` and `replicate.Restore`
  refuse with `ErrLocked` to write over a live database (the engine's own
  path included): the holder would keep appending to the replaced file and
  lose those writes at its next open. Close the engine first.
- **The log refuses to open past mid-file corruption.** A torn tail
  (crash mid-append) is repaired silently, as always; but if an intact
  record survives *after* a corrupt one (bitrot), `Open` fails with
  `ErrCorrupt` instead of silently discarding everything past the
  damage. `WithTruncateAtCorruption()` is the explicit salvage
  override. The file begins with a magic + format-version header;
  pre-header files still open and are upgraded on their next
  compaction.
- **`server_version` is advertised as `17.0 (bytdb)`** (`server_version_num`
  170000) — version-sniffing clients will believe they talk to Postgres 17,
  the version bytdb's behavior is checked against. Features they then assume
  may not exist (see the table above): MERGE (Postgres 15) and the SQL/JSON
  constructors (16) are absent, as are 17's JSON_TABLE and MERGE … RETURNING.
  psql 17 and later, and psql 15 and 16, can all run `\l` and `\dO`: the
  catalogs carry both 17's `datlocale`/`colllocale` and 16's
  `daticulocale`/`colliculocale`. An interactive psql 16 still warns at
  startup ("psql major version 16, server major version 17. Some psql
  features might not work."), as it would against a real Postgres 17.
- **Auth is trust by default** — bind to loopback or a trusted network, or
  configure SCRAM-SHA-256 and TLS (both supported; see
  [Encryption & Security](security.md)).
