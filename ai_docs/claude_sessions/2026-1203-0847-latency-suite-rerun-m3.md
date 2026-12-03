# Latency suite re-run on Apple M3 (N-109)

Session: `b3ada870-f19a-4a78-93f3-51869f63c4ca`
Date: 2026-12-03
Follows: 2026-1203-0834-benchmark-rerun-m3-readme-refresh.md (same session)

## What happened

The user asked for the `bench/run.sh` latency suite (bytdb
always/lazy/pgwire vs tmpfs Postgres 16, DuckDB, Redis) to be re-run and
`docs/benchmarks.md` updated. That closes N-109, raised earlier in this
session when the README tables were refreshed.

## Harness fix: port clash with the difftest Postgres

`bench/main.go` hard-coded the in-process pgwire listener on
`127.0.0.1:55433`. Since N-069, that is the host port of the difftest
reference container `bytdb-pg17`, and it was running. Docker binds the
wildcard address, so a 127.0.0.1 listen can still succeed on macOS. The
bench would then race the container for connections, and might measure
Postgres 17 as "bytdb over pgwire", without any error. The listener moved
to **:55439**, which was free and is used nowhere else in the repo. A
comment explains the choice, and the mermaid diagram in
`docs/benchmarks.md` shows the new port. The user's containers were not
touched.

## Runs

- Two back-to-back runs. The first overlapped a `go build ./...` I ran to
  confirm that some LSP diagnostics in `sql/` were stale (they were; the
  build was clean). The second ran clean and is the one published
  (`bench/results.json`).
- The runs agreed within a few percent, except fsync-bound `SyncAlways`
  commits (2.7 vs 2.3 ms).
- Environment: Apple M3 24 GB, macOS 26.2, Go 1.26.1, Postgres **16.6**
  (the local `postgres:16-alpine` image is 2 years old; the docs had said
  16.14), go-duckdb v2.4.3, Redis **7.2.6** (the docs had said 7.0.0).
- `run.sh` tore down `bytdb-bench-pg` and the throwaway Redis (:63799) as
  usual. A `docker ps` taken right after the run caught the container
  mid-removal; it was gone a moment later.

## Results (published run)

| target | durable insert | batched | point read | point update | scan agg |
|---|---:|---:|---:|---:|---:|
| bytdb SyncAlways | 2,336 µs | 4.9 µs/row | 3.0 µs | 2,118 µs | 11.7 ms |
| bytdb SyncEverySecond | 13.5 µs | 1.6 | 2.5 | 18.0 | 10.5 ms |
| bytdb pgwire | 41.0 | 1.8 | 25.5 | 47.3 | 10.6 ms |
| Postgres 16.6 tmpfs | 110.6 | 3.1 | 115.1 | 119.7 | 3.6 ms |
| DuckDB | 114.1 | 8.1 | 73.1 | 89.8 | 0.22 ms |
| Redis 7.2.6 | 87.8 | 0.9 | 86.4 | 88.5 | — |

- The scan aggregate is now **10.5 ms** (26.4 ms on the M1 Pro in
  August). The D-39 decode work is part of the table now, so the paragraph
  saying "the table above predates a fix" was rewritten. The gap to
  Postgres is ~3×.
- **The Redis anomaly:** a point op takes ~86 µs, against 29 µs on the M1
  Pro. This was checked independently: `redis-benchmark -p 63799 -c 1 -t
  get` gives ~12.1k req/s, p50 0.079 ms. bytdb pgwire over the same
  loopback takes 25 µs, so the slowness is the Redis server on this host,
  not loopback. The doc now says so. Claims that depended on the old Redis
  number were reworded: "~5× faster than Redis" became "an order of
  magnitude faster than every server", and the intro now says pgwire
  "still beats Redis and Dockerized Postgres on point operations".
  Redis wins the batched-insert column (0.9 µs/row), and the doc now says
  so in one sentence.
- DuckDB's scan lead is now ~45× (was ~80×). The wire tax is 2.5 → 25 µs
  (~23 µs).

## Doc corrections made along the way

- The Redis row said "RDB persistence", but `run.sh` runs `--save ''
  --appendonly no`. The label is now "no persistence", and the durability
  table's Redis row now says the dataset is lost entirely as run (and
  explains what default RDB would lose).
- `docs/index.md`: point reads "~5 µs" → "~3 µs".
- The Environment bullet in `docs/benchmarks.md` now gives the run date,
  the machine, the two-run note and the corrected versions.

## Files

`bench/main.go` (port and comment), `bench/results.json` (regenerated),
`bench/go.work.sum` (+4 lines from the run), `docs/benchmarks.md`,
`docs/index.md`, `ai_docs/todo/next-list.md` (N-109 closed).

## Next

Closed: N-109. Declined: None. Raised: None. Deferred: None. Promoted:
None. Moved: None. Updated: None. Full list: `ai_docs/todo/next-list.md`.
