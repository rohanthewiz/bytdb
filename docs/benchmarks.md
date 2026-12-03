# Benchmarks

How does bytdb compare to an in-memory PostgreSQL, DuckDB, and Redis? The
short version: **for point operations, embedded bytdb is the fastest thing
here by a wide margin — because there is no wire.** Over its own
Postgres protocol it still beats Redis and Dockerized Postgres on point
operations. For analytical scans, DuckDB is in a different league,
by design.

Numbers below are real, from the harness in `bench/` — not synthetic claims.
Rerun them yourself with `bench/run.sh`. This page measures single-client
latency; for the multi-writer concurrency comparison (bytdb's OCC mode vs
Badger, SQLite, Bolt, Redis, and DuckDB under 8 parallel writers) see the
README's "Concurrent writes" section, reproducible with `bench/head2head.sh`.

## Results

Latency per operation (lower is better), single client, sequential:

| Target | insert (durable single row) | insert (batched ×1000) | point read | point update | full-scan aggregate (100k rows) |
|---|---:|---:|---:|---:|---:|
| **bytdb** embedded, `SyncAlways` | 2,336.0 µs | 4.9 µs/row | 3.0 µs | 2,117.6 µs | 11.7 ms |
| **bytdb** embedded, `SyncEverySecond` | **13.5 µs** | 1.6 µs/row | **2.5 µs** | **18.0 µs** | 10.5 ms |
| **bytdb** over pgwire (TCP loopback) | 41.0 µs | 1.8 µs/row | 25.5 µs | 47.3 µs | 10.6 ms |
| **PostgreSQL 16** (Docker, data dir on tmpfs) | 110.6 µs | 3.1 µs/row | 115.1 µs | 119.7 µs | 3.6 ms |
| **DuckDB** (in-memory, Go driver) | 114.1 µs | 8.1 µs/row | 73.1 µs | 89.8 µs | **0.22 ms** |
| **Redis 7** (local server, no persistence) | 87.8 µs | **0.9 µs/row** | 86.4 µs | 88.5 µs | n/a — no SQL |

Same data as throughput, for the ops/sec-minded:

| Target | durable single inserts | batched insert rows/s | point reads |
|---|---:|---:|---:|
| bytdb embedded, `SyncAlways` | 428/s | 203k/s | 329k/s |
| bytdb embedded, `SyncEverySecond` | 74.3k/s | 612k/s | 397k/s |
| bytdb over pgwire | 24.4k/s | 571k/s | 39.2k/s |
| PostgreSQL 16 (tmpfs) | 9.0k/s | 328k/s | 8.7k/s |
| DuckDB (in-memory) | 8.8k/s | 124k/s | 13.7k/s |
| Redis 7 | 11.4k/s | 1.16M/s | 11.6k/s |

## Read the durability column first

These systems are **not offering the same guarantee**, and that dominates the
single-insert column:

| Target | If the machine loses power right after an acknowledged write... |
|---|---|
| bytdb `SyncAlways` | **Nothing is lost.** Every ack means fsynced (macOS `F_FULLFSYNC` here — the honest, expensive kind). |
| bytdb `SyncEverySecond` | Up to ~1 s of writes lost; file always recovers to a consistent transaction boundary. |
| Postgres on tmpfs | **The entire database is gone** — tmpfs is RAM. "In-memory Postgres" trades away all durability. |
| DuckDB in-memory | The entire database is gone. |
| Redis (as run: `--save ''`, no AOF) | The entire dataset is gone. (Its default RDB config would lose everything since the last snapshot — minutes.) |

So the one configuration in this lineup that survives a power cut is bytdb
`SyncAlways` — at 2.3 ms per solo commit on a Mac (Apple's `F_FULLFSYNC`
pushes through the drive cache; Postgres doing genuinely durable commits on
this hardware would pay the same price). Batching amortizes it: 1,000-row
transactions bring `SyncAlways` down to 4.9 µs/row. And group commit means
concurrent writers share one fsync — the 2.3 ms is a *solo* worst case.

## What the numbers say

**Point reads: embedded beats every server by an order of magnitude.**
2.5 µs vs 115 µs for Postgres and 86 µs for Redis is not bytdb
out-engineering either — it is the absence of a network round-trip, protocol
encode/decode, and syscalls. That is the embedded value proposition in one
number. The same query through bytdb's own wire protocol costs 25 µs —
~4.5× faster than the Dockerized Postgres.

Treat the Redis gap with care: on this host a single-client Redis 7.2 round
trip measured ~80 µs even with Redis's own `redis-benchmark -c 1` (about
12k GETs/s), so the harness is reporting the server's latency faithfully —
but the same harness measured 29 µs on an Apple M1 Pro with Redis 7.0 in
August 2026. Redis's single-client latency is the most host-sensitive number
on this page; the bytdb pgwire figure over the same loopback (25 µs) shows
it is not the loopback itself.

**Writes without per-commit fsync: bytdb leads.** At `SyncEverySecond`
(a stronger guarantee than Redis's default), embedded single-row inserts run
at 13.5 µs vs Redis's 88 µs and tmpfs-Postgres's 111 µs. Batched inserts
are the one column Redis wins (0.9 µs/row): a pipeline of 1,000 `SET`s
does no parsing, planning, or index maintenance.

**Analytical scans: DuckDB wins by ~45×, as it should.** `SELECT count(*),
sum(amount)` over 100k rows: DuckDB 0.22 ms (columnar, vectorized), Postgres
3.6 ms, bytdb 10.5 ms. DuckDB is columnar and vectorized; bytdb reads a B-tree
row by row with no parallelism. If your workload is scanning millions of rows
to aggregate, use DuckDB — or feed it from bytdb.

Where bytdb's scan time went is worth stating precisely. A profile of this
query (deep-look D-39) put **77% of statement time in row decoding** — every
column of every row decoded into fresh slices, every string built twice — and
the expression interpreter at a few percent. Since then rows decode straight
into place, a string costs one allocation, and a `SELECT` decodes only the
columns the statement names (`bytdb.ScanOptions.Cols`). The table above
includes that work: this aggregate measured 26.4 ms on the earlier
(August 2026, Apple M1 Pro) run and 10.5 ms now; the in-repo
`BenchmarkDLCountSum100k`, on a wider five-column table, went from 31.4 ms to
14.5 ms on the same machine across the fix. The gap to Postgres is now about
3×, down from 6×.

**The wire tax is visible and honest.** Embedded 2.5 µs → pgwire 25 µs for the
identical query on the identical engine: ~23 µs is what TCP loopback plus
Postgres protocol framing costs anyone.

## Methodology

- **Harness**: `bench/main.go` — one process, one connection/session, one
  operation in flight (latency measurement, not saturation throughput).
  Prepared statements for point ops everywhere; batch inserts as literal
  1,000-row `INSERT ... VALUES` statements for all SQL systems, pipelines of
  1,000 `SET`s for Redis.
- **Workloads**: 5,000 single-row autocommit inserts · 100,000 rows batch-inserted
  · 20,000 random point reads by PK · 5,000 random point updates · 20 repetitions
  of `count(*)+sum` over the 100k rows. Fixed RNG seed.
- **Schema**: `(id INT PRIMARY KEY, name TEXT, amount FLOAT)`; Redis stores the
  same payload as `SET k:<id> "<name>|<amount>"`.
- **Environment** (run 2026-12-03): Apple M3, 24 GB, macOS 26.2, Go 1.26.1.
  PostgreSQL 16.6 (`postgres:16-alpine`, Docker VM, `PGDATA` on tmpfs, stock
  config). DuckDB via `go-duckdb` v2.4.3. Redis 7.2.6 local,
  `--save '' --appendonly no`. bytdb WAL on the local SSD (APFS). The suite
  was run twice back to back; the published run agreed with the first within
  a few percent everywhere except fsync-bound `SyncAlways` commits (2.3 vs
  2.7 ms), which vary with the drive.

```mermaid
flowchart LR
    subgraph host [bench process]
        b[bench runner] --> e1[bytdb embedded<br/>in-process]
        b -->|TCP :55439| w[bytdb pgwire<br/>same process]
        b -->|TCP :63799| r[redis-server]
        b --> d[DuckDB in-process]
    end
    b -->|TCP :54329| p[(Postgres 16<br/>Docker VM · tmpfs)]
```

### Caveats, freely admitted

- Micro-benchmark: tiny rows, uniform access, no concurrency, no contention.
  Concurrent writers would shift things (bytdb serializes writers; Postgres
  runs them in parallel — with real fsync each, plus group commit of its own).
- Postgres pays a Docker-VM network hop on macOS that the others don't;
  on Linux bare metal expect its point-op numbers to improve severalfold
  (and bytdb `SyncAlways` inserts too — Linux `fsync` is far cheaper than
  macOS `F_FULLFSYNC`).
- Each system runs its stock configuration; all are tunable.
- 100k-row scans fit any cache; this says nothing about datasets larger than
  RAM — which bytdb does not support anyway ([Gotchas](gotchas.md)).

## Reproducing

```sh
cd bench
./run.sh          # needs Docker, redis-server, Go; writes results.json
```

The harness prints the markdown table above; `results.json` carries the raw
µs/op per workload.
