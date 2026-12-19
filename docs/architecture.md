# Architecture

bytdb is four layers, each of which is useful on its own. The relational layer
(`bytdb`) turns tables into ordered key ranges; the SQL layer (`bytdb/sql`)
turns statements into engine calls; the wire layer (`bytdb/pgwire`) turns
Postgres clients into SQL-layer sessions; and everything bottoms out in
`btypedb`, an ordered key-value store with a write-ahead log. Two optional
pieces ride alongside: `bytdb/stdlib`, a `database/sql` driver that serves
the same SQL-layer sessions in-process ([its own page](stdlib.md)), and
`bytdb/replicate`, which tails the log to an object store
([its own page](replication.md)).

```mermaid
flowchart LR
    subgraph wire ["pgwire"]
        proto[protocol 3.0<br/>simple + extended query<br/>trust or SCRAM · TLS]
    end
    subgraph sqlpkg ["sql"]
        parse[parser] --> plan[planner] --> exec[executor]
        syscat[pg_catalog /<br/>information_schema<br/>virtual tables]
        vt[CTEs · derived tables ·<br/>views — virtual tables]
    end
    subgraph engine ["bytdb engine"]
        ddl[DDL] & dml[DML] & idx[secondary indexes] & fk[foreign keys] --> txn[Txn: snapshot reads;<br/>single writer, or OCC under<br/>WithConcurrentWrites]
    end
    subgraph kvstore ["btypedb"]
        cow[COW B-trees<br/>in memory] <--> wal[WAL — single file,<br/>optionally encrypted]
    end
    rep[replicate<br/>log shipping]
    proto --> parse
    exec --> ddl & dml & idx & fk
    txn --> cow
    wal -.->|LogState / ReadLogRange| rep
```

## One ordered keyspace

Every row and every index entry is a key in a single ordered `btypedb` keyspace.
The [tuple](#tuple-encoding-the-load-bearing-trick) encoding preserves order, so
"scan the `users` table" and "range-scan an index" are both just ordered key scans:

```
tuple(tableID, indexID, pk...)  ->  tuple(non-pk columns as (colID, value) pairs)
```

System state lives at reserved table IDs — **the catalog is data**, stored in the
same keyspace it describes:

| Table ID | Contents |
|---|---|
| `0` | The table-ID sequence: a single key holding the next ID to allocate |
| `1` | Table descriptors: `(name) -> JSON TableDesc` |
| `2` | Sequences, in separate index spaces: identity-column counters (`(tableID, colID) -> uint64`, `identity.go`) and standalone sequence objects (`(name) -> JSON SeqDesc`, `seqobj.go`) |
| `3` | Views: `(name) -> JSON ViewDesc` — a name bound to stored SELECT text (`view.go`) |
| `100+` | User tables |

Because descriptors live in the kv keyspace, every transaction resolves schema
from **its own snapshot** — the schema a transaction sees is exactly the schema
of the data it sees, by construction. There is no separate in-memory catalog to
keep coherent; the only cache is a descriptor parse cache validated by blob
identity (`engine.go`). It also means DDL is transactional: a
`CREATE INDEX` backfill and its descriptor write commit or roll back as one
atomic kv transaction — an index exists complete, or not at all.

```mermaid
flowchart TD
    subgraph keyspace ["ordered keyspace (one btypedb file)"]
        direction TB
        seq["(0) → next table ID"]
        desc["(1, 1, 'users') → TableDesc JSON<br/>(1, 1, 'orders') → TableDesc JSON"]
        seqs["(2, 1, tableID, colID) → identity counter<br/>(2, 3, 'order_ids') → SeqDesc JSON"]
        views["(3, 1, 'londoners') → ViewDesc JSON"]
        rows["(100, 1, 1) → row: ada, 36<br/>(100, 1, 2) → row: bob, 41"]
        idx2["(100, 2, 'ada', 1) → ()<br/>(100, 2, 'bob', 2) → ()   ← secondary index"]
    end
    seq --- desc --- seqs --- views --- rows --- idx2
```

## Tuple encoding: the load-bearing trick

`bytdb/tuple` provides an order-preserving binary encoding:
`bytes.Compare(Encode(a), Encode(b)) == Compare(a, b)`. That single property is
what makes B-tree key scans implement relational scans.

- **Type tags** (persistent, never renumbered) give a total cross-type order:
  `NULL < false < true < ints < floats < bytes < strings`.
- **Ints** encode as big-endian uint64 with the sign bit flipped, so signed
  order survives byte comparison. **Floats** flip all bits when negative, set
  the top bit when positive. Timestamps (µs) and dates (days) ride the int
  encoding, so time-typed keys order chronologically.
- **Strings/bytes** escape `0x00` as `0x00 0xFF` and terminate with `0x00 0x01`,
  so `"a" < "a\x00" < "ab"` and encodings are prefix-free.
- **Descending index columns** XOR the ascending encoding with `0xFF` byte-for-byte,
  which exactly reverses order and stays self-delimiting — ascending and
  descending elements mix freely in one key (`tuple/tuple.go`).

## Storage engine: memory-resident, log-durable

`btypedb` keeps the entire dataset in memory as **copy-on-write B-trees**
(`tidwall/btype`, version-pinned) and makes it durable through a single
append-only WAL file. The in-memory state is four trees that always change
together:

- `data` — key → value
- `ttl` — key → expiry deadline
- `exp` — (deadline, key), earliest-first, for the expiry sweeper
- `idx` — registered runtime indexes

Copying all four is **O(1)** (COW tree copy), which is what makes snapshots,
transactions, and savepoints cheap.

### The write-ahead log

```
op    1 byte   (1=set, 2=delete, 3=batch header, 4=set with TTL)
klen  4 bytes  little-endian
vlen  4 bytes  little-endian
key   klen bytes
val   vlen bytes
crc   4 bytes  CRC-32 (IEEE) over op..val
```

A **batch header** (klen 0, vlen 8, val = op count) marks the next N records as
one atomic transaction: replay applies them all or discards the whole group.
A **set-with-TTL** record prefixes its value with the absolute expiry deadline
(8 bytes, unix nanos), so replay at any later time reconstructs the same
expiration.

When the database is opened with `WithEncryptionKey`, each record's *value* is
sealed with AES-256-GCM while this framing (and the key bytes) stay cleartext —
so torn-tail detection and crash recovery need no key, and the CRC still
catches bit-rot. Details and diagrams on the
[Encryption & Security](security.md) page.

### Commit path and group commit

Under the default `SyncAlways` policy, a commit is acknowledged only after its
bytes are fsynced — but concurrent committers coalesce into one fsync
(group commit): every append takes a sequence number, and the first committer
to arrive while no fsync is in flight becomes the leader and syncs once for
every append so far.

```mermaid
sequenceDiagram
    participant W1 as Writer A
    participant W2 as Writer B
    participant WAL as WAL file
    participant GC as group commit
    W1->>WAL: append records (seq 41)
    W2->>WAL: append records (seq 42)
    W1->>GC: waitDurable(41)
    Note over GC: A becomes leader
    W2->>GC: waitDurable(42) — waits
    GC->>WAL: one fsync covers seq ≤ 42
    GC-->>W1: durable ✓
    GC-->>W2: durable ✓
    Note over W1,W2: commit publishes state with a single pointer swap
```

Three sync policies (`WithSyncPolicy`):

| Policy | Guarantee | Cost |
|---|---|---|
| `SyncAlways` (default) | Every acknowledged write is on disk | One (group) fsync per commit |
| `SyncEverySecond` | Lose at most ~1 s on power loss | Background ticker fsync |
| `SyncNever` | OS decides | None |

### Startup recovery

On `Open`, the file is replayed from the beginning into fresh trees. The first
torn or CRC-failing record marks the end of the valid log; everything past it
is truncated away. A batch torn partway through is discarded entirely, keeping
multi-op transactions atomic across a crash. Encrypted files reconcile the key
against the header *before* any record is read — a wrong key fails fast, never
mid-replay.

```mermaid
flowchart TD
    open([Open]) --> tmp{leftover .compact<br/>temp file?}
    tmp -- yes --> rm[delete it — never live] --> hdr
    tmp -- no --> hdr{header: encrypted?<br/>key supplied?}
    hdr -- mismatch --> keyerr([ErrKeyRequired / ErrWrongKey /<br/>ErrNotEncrypted — before any record])
    hdr -- ok --> read[read next record]
    read --> valid{CRC ok &<br/>complete?}
    valid -- no --> trunc[truncate torn tail<br/>position for appends] --> catalog
    valid -- yes --> batch{batch header?}
    batch -- no --> apply[decrypt if sealed,<br/>apply set / delete / setTTL] --> read
    batch -- yes --> group{all N records<br/>intact?}
    group -- yes --> applyAll[apply whole group] --> read
    group -- no --> trunc
    catalog[bytdb: validate every table descriptor<br/>fail open on any unreadable one] --> ready([ready])
```

The relational layer adds one step: `loadCatalog` parses every table descriptor,
refusing to open on any unreadable or newer-format-version descriptor —
silently skipping one would hide that table's rows and let a re-`CREATE` reuse
key space an existing table owns (`engine.go`).

## Transactions

The default concurrency model is **single writer, many lock-free readers**:

- A read transaction is an O(1) COW snapshot, frozen at `Begin`, and takes no
  locks while iterating.
- A write transaction holds the single writer lock for its lifetime and works
  on a **private copy** invisible to readers until commit.
- Commit appends the batch to the WAL, then publishes with a **single pointer
  swap** — data, TTLs, and indexes change atomically for every future snapshot.
- This is serializable isolation by construction (there is only ever one writer).

Opening with `bytdb.WithConcurrentWrites()` trades the writer lock for
optimistic concurrency control: write transactions overlap on private
snapshots, validate at commit (first committer wins, the loser retries), and
run at snapshot isolation with per-transaction opt-up to SERIALIZABLE. See
[Concurrency & Isolation](concurrency.md).

```mermaid
flowchart LR
    subgraph readers ["readers (any number)"]
        r1[snapshot @ t1] & r2[snapshot @ t2]
    end
    live[(live state)] -- "O(1) COW copy" --> r1 & r2
    live -- "O(1) COW copy" --> priv[writer's private copy]
    priv -- "WAL append + fsync,<br/>then pointer swap" --> live
```

**Savepoints** are the same trick one level down: an O(1) snapshot of the
transaction's private state plus the pending-log length. `ROLLBACK TO` restores
both; savepoints nest, and rewinding destroys later ones — Postgres semantics.

**Reentrancy guard:** the writer lock is not reentrant, so a one-shot write or
DDL issued from the goroutine that already holds the open write transaction
would deadlock the entire engine forever. The engine tracks the writer's
goroutine ID and turns that programming error into an error return instead
(`engine.go`).

## Secondary indexes

Two entry shapes share one index key range (`index.go`):

| Form | Key | Value |
|---|---|---|
| Non-unique | `tuple(tableID, indexID, indexed..., pk...)` | empty |
| Unique | `tuple(tableID, indexID, indexed...)` | `tuple(pk...)` |

Uniqueness is enforced by key collision. A row with NULL in any indexed column
takes the **non-unique form even in a unique index**, so NULLs never conflict —
SQL semantics. Descending columns use the tuple `Desc` encoding; the PK suffix
always ascends. `CREATE INDEX` backfills, checks uniqueness, and writes the
descriptor in one atomic kv transaction.

## Foreign keys

Foreign-key metadata lives in the table descriptor (`fk.go`); *enforcement*
lives in the SQL layer (`sql/fk.go`) and goes through the ordinary planner —
no dedicated machinery:

- A child INSERT/UPDATE probes for the referenced parent row (point get or
  bounded scan when the parent key is the PK or a unique index — which it must
  be, by rule).
- A parent DELETE/UPDATE checks for referencing children **at end of
  statement** — so deleting a parent and its children in one statement is
  legal — and `ON DELETE CASCADE` runs a transitive worklist that terminates
  through cycles and self-references. Cascaded rows never bypass a stricter
  NO ACTION constraint further down.
- Checks run inside the statement's transaction; a violation rolls the whole
  statement back with Postgres wording and SQLSTATE 23503.

Because the child-side probe is just a planned scan, an **unindexed FK column
means a child-table scan per parent-key check** — index your FK columns, as in
Postgres. Schema guards refuse to drop or rename anything a foreign key
depends on.

Each probe is planned once per statement, not once per row (NP-47,
`sql/fklookup.go`). A statement's lookup for one table and column list keeps
its equality predicates and plan, and each row only rebinds the values, as a
nested-loop join's inner scan does. When the equalities are exactly the
parent's primary key, the probe asks whether the key is present
(`Txn.Exists`) and decodes no row. A DELETE skips the "is the old key still
there" re-check that an UPDATE needs for key rotations: its rows are gone,
and their keys were unique.

## The SQL layer

`bytdb/sql` is a hand-rolled pipeline with zero dependencies: lexer →
recursive-descent parser → planner → executor, plus a session layer for
transaction blocks and a virtual-table mechanism that serves the system
catalog, CTEs, derived tables, and views through one door.

```mermaid
flowchart TD
    txt[SQL text + $n params] --> lex[lexer] --> prs[recursive-descent parser<br/>BETWEEN/IN desugar here] --> ast[AST]
    ast --> vtabs{names a CTE, derived<br/>table, or view?}
    vtabs -- yes --> mat[materialize once per statement<br/>→ register as virtual table]
    vtabs -- no --> plnr
    mat --> plnr[planner: predicate pushdown,<br/>path + order selection]
    plnr --> ex[executor over one<br/>engine transaction]
    ex --> eng[engine: Get / Scan / ScanIndex /<br/>Insert / Update / Delete]
    ex --> chk[re-check full WHERE per row —<br/>pushdown only narrows, never decides]
```

Two caches keep the per-statement front half cheap (deep-look D-40). A
**parse cache** (per `sql.DB`, shared by its sessions) hands every
repeat of a `SELECT`/`INSERT`/`UPDATE`/`DELETE` text the same parsed tree —
execution binds parameters into a copy and typing rebuilds only what it
changes, so the shared tree is never written (a test deep-compares cached
trees after execution). And `Engine.TableShared` memoizes descriptors per
**catalog version**, so resolving the tables a statement names no longer
opens a storage snapshot per name; the next DDL commit invalidates it all.
The typed tree itself is not cached: typing runs after parameters are bound,
because it converts their values (a text `$1` compared with a `uuid` column
becomes 16 bytes), so it is redone per execution.

The parse cache's hits take no lock (NP-46). It keeps two generations of 512
texts in `sync.Map`s, like the expression caches below: a hit is an atomic
load and a map lookup, so sessions on different cores never contend for it.
It used to be an LRU list behind a mutex that every hit locked to move its
entry, and with eight goroutines on one text a hit cost 95 ns instead of 12.
A working set of up to 512 texts stays cached; at most about 1,024 trees
are held. Stored view bodies are parsed through it too, so reading a view
no longer parses its text on every statement.

What DML derives from a table's descriptor is kept per descriptor (NP-46):
its CHECK constraints parsed and typed, and its literal defaults parsed and
coerced. The key is the `*TableDesc` pointer, which DDL replaces, so a
changed table misses. `now()` and `current_date` defaults are still taken
per statement, and a default whose value could be written through (a
`[]byte`) is still built per statement. This took a prepared single-row
insert into a table with three checks and six defaults from 115 to 57
allocations.

### The planner's decision ladder

For each table access, using only predicates that are top-level `AND`
conjuncts (anything under `OR`/`NOT` stays filter-only):

```mermaid
flowchart TD
    q[WHERE conjuncts] --> pg{equality on every<br/>primary-key column?}
    pg -- yes --> point["Point Get (O(1))"]
    pg -- no --> pre{equality prefix + ≤1 range column<br/>of the PK or an index?}
    pre -- yes --> scan[bounded ordered scan,<br/>early termination]
    pre -- no --> full[filtered full scan]
    scan --> ord{scan order serves<br/>ORDER BY?}
    ord -- "yes (forward or reversed)" --> nosort[sort elided — under LIMIT,<br/>stops early]
    ord -- no --> sort[explicit Sort node]
```

Ties between equally-selective paths break toward the one whose order also
serves `ORDER BY`. The whole WHERE is re-checked row by row regardless, so
pushdown is purely an optimization — correctness never depends on it.

A conjunct pushes when it compares a key column with a constant of the
column's own type: integer, float, numeric, text, citext, boolean, money,
interval, bit string, timestamp, date, uuid and bytea keys all qualify
(timestamp, date and uuid since deep-look D-37, bytea since NP-44; they used
to be full scans). A typed literal of the column's type — `id = 5::int4`,
`name = 'a'::text`, `id = '…'::uuid`, `day >= '2024-01-01'::date` — is
folded to the constant by the bind pass and pushes like a bare one (every
type since NP-44, timestamp, date and uuid before). A cast on the *column*
side (`day < '…'::timestamptz`, where Postgres compares the date as a
timestamp) is an expression, not a key range, and filters instead.

`col IS NULL` on a nullable index column counts as an equality beside a
value equality or a range on the same index: the key encoding keeps a
column's NULLs together (first ascending, last descending), so
`deleted_at IS NULL AND user_id = 5` on `(deleted_at, user_id)` scans just
that group's slice (NP-44). Alone it stays a filter on a full scan. With no
statistics a NULL group's size is unknown, and a soft delete's covers
nearly every row, which an index scan reads several times slower than a
full scan does. When several bounds constrain one column (`x > 5 AND x > 10`,
or a LIKE prefix beside `x >= 'b'`), the tightest pushes and the others
filter.

`col LIKE 'abc%'` on a text column bounds the scan to `[abc, abd)` — the
pattern's literal prefix and its successor — and the LIKE itself filters
within that range (`ILIKE` and patterns starting with a wildcard cannot).

**IN lists run as key probes** (deep-look D-38). One conjunct of the form
`col IN (constants)`, `col = ANY(ARRAY[…])` / `= ANY('{…}')` (including an
array bound as one parameter), or `col = k1 OR col = k2 …` counts as an
equality on its column when choosing the path. Its constants are converted
to the column's key form, NULLs dropped (they match nothing), then sorted in
the path column's direction and de-duplicated; execution runs the plan once
per key, rebinding the bound each time, so `id IN (…)` on a primary key is a
handful of point gets. Because the keys run in scan order, the probes visit
rows in the order a single scan of the path would, and a path that serves
`ORDER BY` still does — with the probed column treated as ordered, not
pinned. `EXPLAIN` shows the probe as `Index Cond: (col = ANY (ARRAY[…]))`.
Only one such conjunct drives probes; others, and `NOT IN`, stay filters,
and a constant list in a filter is checked through a hash set built once per
statement rather than walked per row.

**An aggregate reads a long index range in primary-key batches** (N-153).
An index scan fetches each entry's row with a lookup from the primary tree's
root, which made a range holding most of a table 3-7x slower than a full
scan. When nothing downstream needs the index's order, the scan
(`Txn.ScanAnyOrder`) fetches its first 64 entries in index order, then
gathers up to 65,536 entries' primary keys, sorts them, and reads their rows
in one ascending walk of the primary tree, as Postgres's bitmap heap scan
reads the heap in page order. The walk gives up on a sparse batch (more than
16 rows passed for each one fetched, after a slack of 64) and fetches the
rest with lookups; an unsorted batch is sorted only when a walk over a
32-key sample of it pays. Only an aggregate whose every call ignores its
input's order takes this, for the first table of its `FROM`, a scalar
subquery's included: `count`, `sum`, `avg`, `min`, `max`, and the boolean
and bitwise aggregates, with `DISTINCT`, `FILTER` or `GROUP BY` (groups come
out sorted by key). `string_agg` and `array_agg` keep the index's order. On
100k rows, `count(*)` over an equality holding 99% of them went from 26.6 ms
to 10.9 ms (a full scan: 7.9 ms), and 10% from 3.8 to 2.9 ms. A range of
1% runs about 4% slower, the batch's own cost, which a walk over so sparse a
span cannot win back. Rows arrive in no particular order, so, as across Postgres
plans, a float `sum` can differ in its last digits from an ordered read, and
of two equal values (numeric `1.0` and `1.00`) `min` may return the other.

**An aggregate that reads only indexed columns fetches no rows** (N-158).
An index entry holds its indexed values and the row's primary key, so when
such an aggregate's first scan reads nothing else (`count(*) WHERE a = 0`
over an index on `a`, `sum(k) WHERE k < 50000` over one on `k`, `GROUP BY a`
over one on `a`), the scan decodes those columns from the entries and never
looks a row up: an index-only scan, chosen per scan by `Txn.ScanAnyOrder`
from the columns the statement reads. On the 100k-row benchmark table, the
count over 90% of it went from 12.4 ms to 6.5 ms (a full scan there: about
11.5 ms), `sum(k)` over a scattered half from 18.2 to 4.7 ms, and a 1% count
from 432 to 84 µs. It does not apply when the scan reads a column outside the
index and the key, or one of the five types whose index key does not read
back as the stored value: numeric (the key drops the display scale),
interval (the span), citext (lowercased), jsonb (numbers in one spelling)
and float (-0 as 0). Those fetch their rows as before. Under `SERIALIZABLE`
it records only the index range it read, not each row: an update of a
column outside the index changes nothing it read and no longer conflicts
with it, while any write to an indexed value, the key, or the range's
membership writes an entry inside that range. No visibility check is needed,
unlike Postgres's visibility map, since entries and rows are written by the
same transaction.

**So does a `SELECT` of indexed columns** (N-160). `SELECT k FROM t WHERE k
BETWEEN 1000 AND 1999` over an index on `k` reads the entries in index order,
forward or backward, and decodes each row from its entry
(`Txn.ScanCovered`), so the order the plan promised (an `ORDER BY` it
skipped, a `LIMIT`) holds; that range of 1000 rows went from 390 to 147 µs, and
the same range read backward from 452 to 202 µs. `SELECT *` qualifies when the index and the key
hold every column. The SQL layer makes the choice, not the engine: the
ordered scan everything else runs is inlined into its caller's loop, and a
branch inside it to a scan this size would make every caller's loop body
escape to the heap, the inner side of each nested-loop join included
(+12-15% per outer row, measured for N-153). So the check
(`TableDesc.CoversScan`, from the statement's column mask) runs once per
run, before the join builds its state, and only a covered first step takes
the separate path, which costs it a few allocations per run (a one-row
range: about 0.1 µs, 4-6%; from two rows on it wins, 5 rows -16%, 10 rows
-27%). So an equality on every column of a unique index, which reads one row
at most, keeps fetching it. It covers the first step of a `SELECT`, a window's or
an order-sensitive aggregate's input, a derived table and a view; a later
join step's scans still fetch, as do `EXISTS` and a non-aggregate scalar
subquery, which read one row. `SELECT ... FOR UPDATE` always fetches the rows it
locks, a derived table's or a view's included: its promise is the rows',
and a covered read claims only the index range. A scalar subquery's lone
aggregate now decodes only the columns it reads, so
`(SELECT count(*) FROM c WHERE a = 0)` is answered from the entries too,
per outer row when correlated: that count over 1000 rows went from 337 to
67 µs, and a one-row count per outer row over 1000 outer rows from 2.98 to
2.49 ms. The nested-loop join and point-select benchmarks did not move.
The subqueries that collect a whole value set, `x IN (SELECT ...)` (and
`= ANY`, `< ALL`) and `ARRAY(SELECT ...)`, decode only the columns they
read too (N-163), so `x IN (SELECT id FROM cust WHERE region = 3)` over an
index on `region` collects its set from the entries: a 1000-value set went
from 428 to 169 µs, as an `ARRAY` from 477 to 219 µs, and a one-value set
per outer row over 1000 outer rows ran 3-4% faster, with ten allocations
more per run. Inside a `FOR UPDATE` statement they still fetch, as all its
reads do (`DB.lockRows`), though Postgres locks no subquery row there.
`EXPLAIN` labels a covered first scan `Index Only Scan [Backward]`, as
Postgres does (N-161). It asks the run's own checks (`fromPlan.firstCovered`:
`coveredFirst` for the `SELECT` executors, `anyOrderFirst` and `planCovers`
for an order-free aggregate, whose one-row lookup the engine covers too)
over a FROM plan set up as execution sets it, column analysis included, so
the label and the run cannot disagree; a later join step, a write and
`FOR UPDATE` keep `Index Scan`.

Collection stops as soon as the answer is known (NP-47). `SELECT DISTINCT`
over a plain select list drops repeats as rows arrive, so it holds only the
distinct rows (the row cap applies to those), and with a LIMIT and no ORDER
BY it stops at the limit. A chain of `UNION ALL` arms under a LIMIT runs each
arm only for the rows still missing; arms past the limit run under `LIMIT 0`,
which skips the scan but still gives their column types. A grouped
`ORDER BY ... LIMIT` keeps the best groups in a bounded heap. Postgres's Limit
stops pulling from its input in the same way, so a volatile select list
(`nextval`) is evaluated only for the rows returned.

Join steps choose between index nested loop and hash join per step (decision
diagram on the [Features](features.md#joins) page). A two-table inner hash
join hashes whichever table holds fewer rows: when the right table holds at
least twice the left's (and at least 1,024), the left is built and the right
streamed through it (NP-44). The sizes come from capped key counts
(`Txn.CountUpTo`), each walked only as far as the decision needs, which
costs about 1% of the join and records no serializable read. A correlated
subquery keeps a hash step's table across outer rows when the build reads
nothing of the outer row. `EXPLAIN` prints the
Postgres-shaped plan tree (`Point Get`, `Index [Only] Scan [Backward]`, `Seq Scan`,
`Nested Loop`, `Hash Join`, `HashAggregate`, `WindowAgg`, `Sort`, `Unique`,
`Limit`, `Append`) without invented costs.

### Evaluating expressions

Expressions are evaluated by walking the shared parsed tree once per row;
nothing is compiled. The per-row costs are kept down without writing to that
tree, which the parse cache shares between sessions (NP-45):

- **Column references** resolve by name once. The statement's scope keeps a
  small memo from each column node to the row position it found (up to 32
  nodes), so later rows skip the name search. Outer references, which a
  correlated subquery reads from another scope, are never remembered.
- **Process-wide bounded caches** hold what depends only on a constant:
  LIKE matchers and `~` regexes (512 for each case mode), regexp function
  patterns (256, each with its compiled form per flag set), citext
  needles (256), time zones (256, in `internal/tz`, shared with timestamp
  input), parsed `to_char` templates (128), and
  decoded jsonb constants and text-array paths (256 each). The caches
  read on every row are keyed by the text alone, one cache per flag
  combination, because `sync.Map` hashes a struct key about seven times
  slower than a string. Each cache keeps two generations: when the
  current one fills, it becomes the previous, and a hit there moves
  back. A pattern used on every row stays compiled while a column-driven
  `LIKE` passes thousands of one-off patterns through.
- **LIKE** splits the pattern at its `%` wildcards and matches the pieces
  with substring searches: exact, prefix, suffix and ordered middle pieces.
  `ILIKE` and citext fold ASCII by hand. Patterns with `_` or invalid UTF-8
  go to the regex. So does a folded `k` or `s` matched against non-ASCII
  text, because their Unicode fold partners (K, the Kelvin sign, and ſ)
  are not ASCII.
- **jsonb operators** read the stored text, which is canonical (keys sorted
  and unique, compact, no HTML escaping), instead of decoding it. `->`,
  `->>`, `#>`, `#>>`, `jsonb_typeof`, `jsonb_array_length`, `@>`, `?`,
  `?|` and `?&` skip over the values they don't need. A chain like
  `doc->'a'->>'b'` walks the document once, and only the final result is
  copied. `<@`, and documents that are not stored jsonb, decode as before.

### Virtual tables: one mechanism, four users

CTEs, derived tables (desugared into synthetic CTEs at parse), persistent
views (stored SELECT text, materialized per statement), and the synthesized
`pg_catalog` / `information_schema` tables all register as in-memory virtual
tables and flow through the ordinary join/aggregate machinery. Joins against
them are hash joins automatically, since they can have no indexes.
`Prepare`/`Describe`/`EXPLAIN` resolve shapes statically without executing
anything.

A catalog table built from the schema (`information_schema.columns`,
`pg_attribute`, `pg_indexes`, ...) is memoized per catalog version and
shared by every session of the DB (deep-look D-47). Since NP-46 that
includes statements inside transaction blocks, which used to rebuild the
rows each time, and the rows are always built from the latest catalog, the
one the version names. Tables whose rows never change (`pg_proc`,
`pg_operator`, `pg_cast`, `pg_description`, `pg_type`, the fixed
namespaces, roles and tablespaces) are built once per process and shared by
every DB.

## Compaction

There is no separate data file — **the WAL *is* the database file**. Every
write appends a record to one append-only log, and `Open` reconstructs the
in-memory trees by replaying it from the top. A file that only ever grows
accumulates dead weight: a key overwritten 100 times has 100 records but only
the last one matters, and deleted or expired keys still occupy space as stale
records.

**Compaction is what "resetting" or "snapshotting" the WAL means here.**
`Compact()` rewrites the log down to its minimal equivalent — one set-record
per live key (TTL deadlines preserved, already-expired keys dropped entirely) —
so the log doubles as a snapshot. There is no separate checkpoint file and no
in-place truncation: the snapshot lives as the head of the freshly rewritten
log, and replaying the new file reconstructs identical state. The rewrite
pauses writers only twice, briefly:

```mermaid
flowchart TD
    trigger{"log ≥ 32 MB and<br/>grown ≥ 100% since<br/>last compaction?"} -- yes --> p1
    p1["pause A: freeze O(1) snapshot,<br/>note tail offset"] --> stream["stream snapshot to path.compact<br/>(writers run concurrently)"]
    stream --> p2["pause B: splice in tail written meanwhile,<br/>fsync temp"] --> ren["atomic rename over the live file,<br/>sync dir, swap handle"]
    ren --> done([old or new complete log —<br/>never a mix · file epoch++ →<br/>replication rolls a generation])
```

The compacted file is literally *snapshot + recent tail*: writers keep
appending to the live log while the snapshot streams, and pause B splices those
records onto the end of the temp file before the atomic rename swaps it into
place. A crash at any point leaves either the old complete log or the new one —
never a mix; a leftover `.compact` temp is discarded at next open, since it
only ever becomes live via the rename. On an encrypted database, compaction
re-seals every record with a fresh nonce.

Auto-compaction runs in the background once the log is ≥ 32 MB **and** has
grown ≥ 100% past its post-last-compaction size — roughly whenever the log
doubles. Both thresholds are tunable, auto-compaction can be disabled, and
`Compact()` can be called manually at any time.

One design consequence: because compaction rewrites the entire live dataset,
its cost is proportional to **data size, not garbage size** — fine for the
single-file embedded use case, and the reason the growth-percentage trigger
exists (compact only when there's enough garbage to make the rewrite
worthwhile).

## Replication hooks

Because the log is append-only between compactions, replication needs only two
engine primitives: `LogState()` (the log's epoch and safe-to-ship size) and
`ReadLogRange(epoch, from, max, w)` (copy immutable bytes, holding off only
compaction). Compaction bumps the epoch, which tells a follower to restart
from offset zero. The full design — generations, manifests, restore — is on
the [Replication & Backup](replication.md) page.

## TTL

`SetTTL` stores an absolute deadline alongside the value. Expiry is enforced
**lazily at read time** (an expired key reads as absent immediately), and a
background sweeper (every 500 ms, ≤512 keys per transaction) walks the
deadline-ordered `exp` tree to reclaim memory and log space. Deadlines survive
restart because they are absolute timestamps in the WAL record itself.

## The wire server

`pgwire` implements PostgreSQL protocol 3.0: simple query, and the full extended
flow (`Parse`/`Bind`/`Describe`/`Execute`/`Close`/`Sync`/`Flush`) with named
prepared statements and portals, text and binary formats for every column
type, real transaction status in `ReadyForQuery`, structured errors with
Postgres SQLSTATEs and 1-based error positions, out-of-band query cancellation
via real `BackendKeyData`, and a stack of timeouts (statement,
idle-in-transaction, idle session, startup, I/O) plus connection caps and
per-connection panic fences. Auth is trust by default or SCRAM-SHA-256(-PLUS),
with TLS via the standard `SSLRequest` upgrade — details on the
[Encryption & Security](security.md) page.

```mermaid
sequenceDiagram
    participant C as pgx / psql
    participant S as pgwire
    participant Q as sql.Session
    C->>S: SSLRequest (optional) → TLS handshake
    C->>S: StartupMessage
    opt credentials registry configured
        S-->>C: AuthenticationSASL → SCRAM exchange
    end
    S-->>C: AuthenticationOk, ParameterStatus(server_version 16.0 bytdb),<br/>BackendKeyData, ReadyForQuery(I)
    C->>S: Parse("SELECT ... WHERE id = $1")
    C->>S: Bind(params) · Describe · Execute · Sync
    S->>Q: execute with bound args (statement_timeout armed)
    Q-->>S: rows / command tag / structured error
    S-->>C: RowDescription, DataRow*, CommandComplete, ReadyForQuery(I | T | E)
```

**Results stream when their order is the scan's (NP-49).** A `SELECT` with
no sort the executor must do, and no `DISTINCT`, aggregate, window, set
operation, `WITH`, view or sequence write, runs through
`Session.ExecStmtStream` with a `sql.RowSink`. The executor sends
each row to the sink as its join yields it, so the connection encodes the
row straight into its 64 KiB write buffer. The whole result is never held
as `[][]any`: a 100k-row scan allocated 37.8 MB before its first `DataRow`,
and now allocates about 6 MB, most of it the rows' own values. Everything
else (sorts, groups) still collects a `*Result` first. An `Execute` with a
row limit streams the same shape through a `sql.Cursor` (N-149): the scan
runs as a coroutine (`iter.Pull2`) that each `Execute` resumes for its page
and leaves suspended, reading a read view of the block's transaction
(`Txn.ReadView`) taken at the first `Execute`, so the block's later
statements neither disturb nor show in it. Streaming changes three things,
all as in Postgres:

- Rows can reach the client before an error that comes later in the
  scan, so a client may see rows, then an `ErrorResponse`.
  `RowDescription` goes out with the first row (or with
  `CommandComplete` for an empty result), so a statement that fails
  before its first row still answers with the error alone.
- Streamed rows are not counted against `MaxResultRows`, because they are
  never held.
- A statement that has sent rows is not retried on a serialization
  conflict.

```
 scan ─► join ─► emit (OFFSET skip, project, LIMIT stop) ─► RowSink.Row
                                                         └► sendDataRow ─► bufio.Writer ─► TCP
```

The connection also reuses its buffers for each frame (NP-48). A frame
body up to 16 KiB is read into one retained buffer. A frame that is
already fully buffered sets no read deadline. Outgoing messages are built
in one retained send buffer, and `Bind`'s temporary slices are reused. A
pipelined batch of 16 `Bind`/`Execute` pairs went from 1,059 allocations
to 753.

**A DDL racing a pipelined statement changes its result, not its outcome
(N-120).** Rows must match the `RowDescription` the client decodes them by,
so a prepared statement whose result a DDL changed is refused with 0A000
(`revalidate`, and the header check before the first row). Postgres avoids
the race for a one-round-trip `Parse`/`Bind`/`Describe 'P'`/`Execute`
pipeline, because its locks make the `ALTER` wait. bytdb defers the
`Describe 'P'` answer instead, for a statement the client was never told a
shape for (`prepared.told`). Nothing is flushed before `Sync` or `Flush`,
so the answer can wait for the next message. When that message is the
portal's `Execute`, the `RowDescription` goes out with the shape the
execution produced. Any other message first gets the answer `Describe`
would have given. A statement the client did get a `Describe 'S'` for
keeps its 0A000, which Postgres also answers when the DDL lands between
round trips.

```
 Describe 'P' ─► owed ─┬─ Execute (same portal) ─► RowDescription(actual shape), rows
                       └─ any other message     ─► RowDescription(statement's), then it
```

What makes ORMs work is less the protocol than the **system catalog emulation**:
`pg_class` (tables, indexes, sequences, and views), `pg_attribute`,
`pg_attrdef`, `pg_type`, `pg_index`, `pg_constraint` (primary keys,
unique constraints, checks, and foreign keys), `pg_sequence`, `pg_stat_activity`, `information_schema.tables` /
`columns` / `sequences` / `table_constraints` / `key_column_usage`, and a dozen more are synthesized on the fly from
table descriptors (`sql/syscat.go`), enough for `psql`'s `\dt` and `\d`,
GORM's `HasTable`, and SQLAlchemy/ActiveRecord introspection queries to run
verbatim.
