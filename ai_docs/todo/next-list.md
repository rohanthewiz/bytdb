# Next list

The project's single list of open follow-ups. Sessions **edit this file in
place**. They don't copy a list forward into each session doc. A session doc's
`## Next` becomes a short summary instead: `Closed: N-… · Raised: N-…`.

Seeded 2026-09-24 by `/next-list seed` from the 15 session docs
`2026-0805-1603` → `2026-0916-1611`, with each item's `raised` traced back
through all 74 docs.

## Conventions

- **IDs are permanent** (`N-001`, `N-002`, …) and never reused, even after an
  item closes.
- **`raised`** is the stem of the session doc where the item first appeared
  (`ai_docs/claude_sessions/<stem>.md`).
- **Age is computed, never stored**: the number of session docs written after
  `raised`. `/next-list` works it out from the directory listing.
- **Value** measures payoff, not effort:
  - **high**: something is being worked around today, or a second independent
    consumer has arrived.
  - **medium**: it blocks one named thing, or it is a visible defect that
    nobody has to route around yet.
  - **low**: a gap nobody has hit, or it depends on something that doesn't
    exist yet.
- **Open** holds what we plan to pick up next. **Roadmap** holds what we want
  to do later, not soon. **Non-goals** holds what we probably won't do.
- **Nothing leaves Open or Roadmap without a line in another section.** A
  finished item moves to Closed with its date and the evidence. A declined
  item moves to Non-goals with the reason. Merged items go to Closed as
  `merged into N-xxx`. Moving an item between Open and Roadmap is fine.
- Open and Roadmap stay in ID order.

**Next ID:** N-192

## Open

N-045 to N-047 and N-049 come from one audit and share one plan,
`ai_docs/todo/2026-1109-deep-look-remediation-plan.md`; the `D-xx` numbers
are that plan's item IDs. The user asked for the plan to be implemented as
written, so its six decisions (Q1–Q6) are taken at the plan's
recommendations. Every phase of it (0–9) is on main and released in
`v0.23.0` (N-044, closed). The pieces deliberately deferred are settled
too: N-045 was declined after measuring (see Non-goals), and N-046, N-047
and N-049 are closed.

## Validate

- **N-033** · raised `2026-1104-1337-bytdb-cli-shell` · value low
  **Run the `bytdb` shell interactively on a Windows terminal.**
  Interactive mode (liner line editing, raw/cooked terminal handoff
  around `.shell` / `.edit`, Ctrl-C cancelling a running query, Tab
  completion, history, width fitting) was exercised through a pty on
  macOS in `2026-1104-1337`. **Linux done 2026-11-14** (`2026-1114-1610-n033-linux-pty-n049-orm-capture`):
  `pgwire/cmd/bytdb/testdata/ptydrive.py` drove the shell through a pty
  in docker (`golang:1.26.1` on arm64 natively, `python:3.13-slim` on
  amd64 under emulation), and all 23 checks passed on both. The checks
  cover arrow/Ctrl-E/Backspace editing, the continuation prompt, history Up
  and the history file, Ctrl-C at the prompt, Tab completion, Ctrl-C
  cancelling a 100M-row cross join, `.shell` and `.edit` (whose children
  saw cooked mode, and whose editor did a canonical-mode read), editing
  after each, Ctrl-D exiting 0, `stty -g` the same before and after, and
  box output fitting 40 columns. **Still open: Windows**
  (cross-compiled only, and the script doesn't apply). In Windows
  Terminal and in a plain `cmd.exe` console, check prompt editing, Ctrl-C
  mid-query, `.shell` (`cmd /C`), `.edit` (notepad by default), and that
  the console is sane after exit.

## Roadmap

Wanted, but not soon. Promote an item to Open when the thing it waits for
arrives.

- **N-001** · raised `2026-0722-1303-wal-encryption-at-rest` · value low
  **btypedb encryption deferred set:** online key rotation, a
  plaintext↔encrypted migration helper, key+value scope, and
  ChaCha20-Poly1305. None of these exist yet. `btypedb/encrypt.go:40-41`
  reserves flag bits 1..4, and `compact.go:138-139` names the re-encrypt seam.
  Rotation first needs a v3 wrapped-DEK header, because `Compact`'s raw
  tail-copy is invalid across keys. Restated at `2026-0730-1924`,
  `2026-0907-2325`, `2026-0907-2339`, `2026-0916-1511`, `2026-0916-1557` and
  `2026-0916-1611`, and kept open by decision each time. **Trigger:** a
  deployment needs to rotate a key. *Restored 2026-10-03 by `/next-list`:
  commit `dd7a25d` (closing N-022) deleted the whole Roadmap and Non-goals
  sections with no closing line. Premise re-checked against btypedb then:
  still absent, and both citations still hold.*
- **N-055** · raised `2026-1114-1610-n033-linux-pty-n049-orm-capture` · value low
  **atlas schema inspection.** atlas v1.3.0 (`ariga.io/atlas/sql/postgres`)
  connects and locks against bytdb (`TestAtlasVerbatim`), but every inspect
  query it sends fails, each on different catalog surface (probed
  2026-11-14). `schemasQuery` and `tablesQuery` need `pg_depend` and
  `pg_partitioned_table`. `columnsQuery` needs `information_schema.columns`
  `character_set_name`/`collation_name` (`interval_type` exists since
  N-053), plus
  `col_description`, `pg_get_serial_sequence` and `quote_ident`. `fksQuery`
  needs set-returning functions in the select list (`generate_series`,
  `unnest` over `conkey`). `checksQuery` needs `array_position` over the
  int2[] text form. The indexes query needs row-value comparison
  `(a, b) = (c, d)`, `jsonb_object_agg`, `pg_get_expr`, three-argument
  `pg_get_indexdef`, `pg_index_column_has_property`, `pg_opclass`,
  `regnamespace` casts and `indclass[...]` subscripts. `enumsQuery` needs
  `pg_enum`. The queries are in atlas's `sql/postgres/inspect.go` and
  `driver.go`. No consumer has asked.
  *Moved to Roadmap 2026-12-01 by `/work-next-list` (`2026-1201-1133-n055-n069-n072-sqlstd-interval-input-int-widths`)*: it is several
  sessions of catalog work (set-returning functions in the select list,
  row-value comparison, int2vector subscripts, `regnamespace`, five more
  catalogs), and no consumer has asked. **Trigger:** someone wants
  `atlas schema inspect` (or a tool built on it) against bytdb.
  *N-077 (`2026-1202-0152-n077-set-returning-functions`) added set-returning functions in a plain SELECT's
  select list and in FROM; one in an aggregate query's select list is
  still refused (N-083). fksQuery not re-probed.*
  *N-083 (`2026-1202-1516-n083-srf-grouped-nested`) added them in
  aggregate and window select lists, GROUP BY and nested calls.
  fksQuery not re-probed.*

- **N-111** · raised `2026-1209-1305-n081-server-version-17` · value low
  **pg_dump cannot dump a bytdb database.** pg_dump 17 (`-s`) stops at its
  first catalog query, `SELECT x.tableoid, x.oid, x.extname, ... FROM
  pg_extension x JOIN pg_namespace n ON n.oid = x.extnamespace`: bytdb's
  pg_extension has no `tableoid`. Found during N-081, the same at advertised
  version 16 and 17. That column is a one-line fix (as on the N-091
  catalogs), but pg_dump reads dozens of catalogs after it, so expect a run
  of gaps like N-089's and N-091's. Nobody routes around this today: the
  CLI's `.dump` (`docs/cli.md`) writes a portable SQL script. **Trigger:**
  someone needs Postgres's own tooling to move data out of bytdb, or a tool
  that shells out to pg_dump.
- **N-190** · raised `2026-1225-0840-ci-linux-only-flaky-ttl-tests` · value low
  **Bring macOS back to CI.** Dropped for now in both repos: GitHub's macOS
  runners were so scarce that the job was cancelled before it started, which
  marked good runs as failed. Until then the release steps run the same
  commands on a Mac. Adding `macos-latest` to the `test` job's `os` list in
  each `ci.yml` restores it; the release skill's step 2 and `docs/testing.md`
  say Linux only and need changing with it. **Trigger:** macOS runners are
  readily available again, or someone without a Mac makes a release.

## Non-goals

*Restored 2026-10-03 by `/next-list` after commit `dd7a25d` deleted this
section. The entries below are the text as of `3b603e9`, unchanged.*

- **N-005** · declined `2026-0730-2350-occ-stage2-sequences`: **Embedded
  Engine one-shot writes surface `ErrTxConflict` raw.** The caller writes the
  retry loop, the same contract as `WriteTxn`. Documented in
  `docs/concurrency.md`.
- **N-006** · declined `2026-0805-1603-correlated-subquery-index-pushdown`:
  **Correlated ON conjuncts and function-wrapped correlated predicates
  evaluate per row.** Full Postgres-style decorrelation was considered and
  rejected. For large outer sets, rewrite as a JOIN.
- **N-007** · declined `2026-0805-1603-correlated-subquery-index-pushdown`:
  **Statement paths that never seed a `subMemo` re-prepare correlated
  subqueries on each invocation.** This errs on the safe side, and they still
  get pushdown within one invocation. It was recorded as "known remaining
  (deliberate)" and never appeared in a Next list. Filed here so it stays
  visibly declined.
- **N-008** · declined `2026-0907-2325-next-list-rebuild-backlog-drain`:
  **Unindexed FK columns scan the child table on each check.** FK enforcement
  is planner-driven and doesn't require an index. The skill's gotchas document
  the workaround ("index the child FK columns").
- **N-009** · declined `2026-0907-2325-next-list-rebuild-backlog-drain`:
  **`WriteString` lint hints in test files.** Test readability is worth more
  than the allocation.
- **N-010** · declined `2026-0916-1511-next-list-rebuild-and-drain`:
  **General multi-action `ALTER TABLE`.** Only the `DROP CONSTRAINT t_pkey,
  ADD PRIMARY KEY` pairing is accepted, because it is the one pairing that must
  be atomic in bytdb. Other actions can run as separate statements.
- **N-011** · declined `2026-0916-1511-next-list-rebuild-and-drain`:
  **`ALTER COLUMN TYPE` on foreign-key columns.** Both sides would have to
  change together. Instead, drop the constraint, alter both columns, and re-add
  it.
- **N-012** · declined `2026-0916-1511-next-list-rebuild-and-drain`:
  **pgwire `v0.10.0` / `v0.11.0` tags stay unbackfilled.** The lockstep tag
  line resumes at `v0.12.0`.
- **N-014** · declined `2026-0916-1557-sqlstate-gaps-constraint-catalog`:
  **Synthetic NOT NULL CHECK rows in `table_constraints`.** Nullability is
  already in `information_schema.columns`.
- **N-015** · declined `2026-0916-1611-license-and-release-v0.15.0`:
  **License file in `bench/`.** It is an internal harness module and nothing
  imports it.
- **N-045** · raised `2026-1110-0555-deep-look-phase7-part2-phase8-start` ·
  declined `2026-1113-2328-n045-measured-declined-typer-copy-trim` by the
  user after measuring (trim in `0e02458`):
  **Cache the typed tree on prepared statements (D-40 step 3).** Measured
  on `BenchmarkDLPointSelectPrepared` (Apple M-series): the prepared point
  read is now 2.27 µs and 75 allocations (the plan's 3.9–4.9 µs and
  117–128 allocations predate D-40's other steps), and typing is about 6.5%
  of its CPU (~145 ns) and 9 of its allocations. A cache saves at most that
  in-process and under 1% over the wire (a point read is 11–27 µs), yet it
  must key on the Go types of the bound arguments as well as the catalog
  version (a string `$1` is untyped and takes its column's type, an
  `int64` is int, and refusals such as `1 = true` depend on it) and replay
  every conversion and error exactly: correctness risk in the D-23 pass
  for ~145 ns. The profile's cheap part landed instead: `typer.sel` and
  `typer.core` copy the 224-byte `Select` only when something changed (75
  → 73 allocations, 4,680 → 4,232 B/op). Revisit only if a profile shows
  typing well above this share of a hot statement.
- **N-052** · raised `2026-1111-1759-numeric-type-n048` · declined
  2026-11-14 by the user: **`round(int)`'s result type stays bigint.**
  `round/ceil/floor/trunc/sign` of an integer return bigint here and
  double precision in Postgres (values agree; `docs/gotchas.md`).
  Switching would change the type embedded callers read (int64 →
  float64) for no change in value, and a client written for Postgres
  already reads the bigint. The item's other half, exact numeric
  `sqrt/exp/ln/log/power`, was done in
  `2026-1114-1640-n052-exact-numeric-math` (`94be4da`).
- **N-119** · raised `2026-1214-1043-neon-np40-desc-cache` · declined
  2026-12-16, `2026-1216-2324-n117-n119-n121-level-masks-tableshared-seqkeys`, after measuring, as the item asked:
  **`Engine.TableShared`'s memo keeps its RWMutex.** The new
  `BenchmarkDLPointSelectPreparedParallel` (8 goroutines, M3) runs at
  ~735 ns/op and 40 allocs. In its CPU profile (6.2 s, 34.8 s of
  samples), `RWMutex.RLock` and `RUnlock` under `Engine.TableShared` are
  0.17 s, about 0.5%. About 70% is the allocator and GC (`usleep`,
  `madvise`, `pthread_cond_wait`, `mallocgc`). Removing the lock would
  gain at most that 0.5%, and the memo does not fit a plain
  copy-on-write map (it grows name by name after each DDL and memoizes
  absent names), so the rewrite would cost more than it saves.
  Allocations per statement are the parallel lever, as N-144 found.
  Revisit if a profile shows the lock well above this. Original entry:
  **`Engine.TableShared`'s memo still takes an RWMutex per call.** NP-40
  made the descriptor parse cache lock-free (`atomic.Pointer` to a
  copy-on-write map of per-name slots), which took `cacheMu.RLock` off
  every one-shot `Get`/`Insert`/`Delete` (`BenchmarkDLEngineGetParallel`
  -20%). The SQL layer mostly resolves through `TableShared` instead, whose
  per-catalog-version memo (`latest`, D-40) does `latestMu.RLock()` on
  every statement for every table it names: the same shared cache line
  bouncing between cores under parallel SQL load. Nothing measures it
  yet. Every SQL benchmark runs on one goroutine. First add a
  `BenchmarkDLPointSelectPreparedParallel`, and convert only if
  `RWMutex.RLock` shows in its profile. A plain copy-on-write map does
  not fit this memo, because it is rebuilt name by name after every DDL
  and also memoizes absent names (capped at `maxLatestNames`, 4096), so
  each new name would copy up to 4096 entries. Publish one immutable
  `{ver, map}` per version that only grows by slots, or use a
  `sync.Map` per version.

## Closed

- **N-191** · raised `2026-1225-0840-ci-linux-only-flaky-ttl-tests` · closed 2026-12-25, `2026-1225-0840-ci-linux-only-flaky-ttl-tests`.
  **Done: both repos use checkout v7, setup-go v7 and upload-artifact v7**
  (btypedb `510bdb6`, bytdb `441170b`), and the Node 20 warnings are gone.
  Tried first on a temporary branch with one fuzz job failing on purpose, so
  that the upload of a failing input ran too. setup-go now sets
  `GOTOOLCHAIN=local`: a tool or module that needs a newer Go than `go.mod`
  names fails in CI instead of downloading it.

- **N-188** · raised `2026-1224-1424-memory-exhaustion-tests-open-guard-btypedb-v0.12.1` · closed 2026-12-24, `2026-1224-1613-release-v0.28.0`.
  **Done: btypedb's `TestLiveLen` runs on `testing/synctest`'s fake clock**
  (btypedb `5b38b04`), so a slow fsync no longer uses up its key's TTL. It
  failed 27 of 48 runs under load, and 0 of 3,200 since.
  `TestTTLExpiryHidesKey` had the same fault and got the same fix. Tests
  only, so btypedb stays at v0.12.1.

- **N-189** · raised `2026-1224-1424-memory-exhaustion-tests-open-guard-btypedb-v0.12.1` · closed 2026-12-24, `2026-1224-1613-release-v0.28.0`.
  **Done: `docs/gotchas.md` states one replay figure, measured again.** 82 ms
  for 500k rows and their index entries on an Apple M5 with btypedb v0.12.1
  (`BenchmarkDLOpen500k`), about 0.16 s per million rows. The old text gave
  0.8 s and called the faster replay unreleased.

- **N-187** · raised `2026-1224-1424-memory-exhaustion-tests-open-guard-btypedb-v0.12.1` · closed 2026-12-24, `2026-1224-1613-release-v0.28.0`.
  **Done: released as `v0.28.0`** (on `a43882e`) and `pgwire/v0.28.0` (on
  `f42c536`), with btypedb v0.12.1. The tag notes list what is refused from
  now on, the memory limits included, and the two wrong answers in v0.27.0
  that this fixes (N-165, N-167). v0.27.0 and v0.28.0 open each other's
  files.

- **N-186** · raised `2026-1223-1554-n185-do-update-bare-names` · closed 2026-12-23, `2026-1223-1609-n186-insert-alias`.
  **Done: `INSERT INTO t AS q ...` works as in Postgres.** `ON CONFLICT DO
  UPDATE` and `RETURNING` name the target row by the alias, which hides the
  table's name (42P01) and needs its `AS`. `DO UPDATE`'s scope is built in
  one place now (`conflictScope`, `sql/upsert.go`). A target called
  `excluded`, by alias or by its own name, made `SET y = excluded.y` change
  nothing; it is refused as Postgres does (42P09), and so is a bare name
  there. Tests: `sql/n186_test.go`, corpus 9zg.

- **N-185** · raised `2026-1223-1545-n184-expression-names-up-front` · closed 2026-12-23, `2026-1223-1554-n185-do-update-bare-names`.
  **Decided: a bare name in `ON CONFLICT DO UPDATE` keeps reading the target
  row**, as a documented bytdb extension. Postgres refuses it as ambiguous
  (42702), and `README.md`, `docs/features.md` and three code comments said
  otherwise; they are corrected, and `docs/gotchas.md` lists it. No behavior
  changed. It covers the clause's `SET` and `WHERE`. In a subquery there a
  bare name is ambiguous in both, which N-185 had left uncompared. Tests:
  `sql/n184_test.go`; corpus 9zf has it as `@bytdb`, so the run fails if the
  two ever agree.

- **N-184** · raised `2026-1223-1507-n183-comma-target-join-scope` · closed 2026-12-23, `2026-1223-1545-n184-expression-names-up-front`.
  **Done: a name that does not resolve is refused when the statement is
  typed**, in every clause, whatever the data (42703, 42702, 42P01), and at
  Describe and in EXPLAIN. `typer.colRef` checks every column the pass
  types; the check was limited to subqueries (N-113) and ON (N-183).
  `tscope.resolve` finds the type and the error in one search. Catalog
  queries keep their leniency. The same hole was open, and is closed, in a
  statement with no FROM (`select nosuch + 1 where false`), a function or
  `LATERAL` item and a star body inside a subquery, and `INSERT ... VALUES`,
  which could name the target's columns. Fixed with it: a derived table in
  a subquery whose column is computed from an outer one
  (`coalesce(t.x, u.y)`) was typed as text, so `d.k + 1` was refused.
  Weighed: 26,000 random statements against PG17, old code and new: 1,826
  that wrongly ran are refused, 7 wrongly refused run, and none that ran
  correctly changed. The 16 that still wrongly run are the ungrouped
  columns `docs/gotchas.md` lists. No measurable cost on point reads.
  Tests: `sql/n184_test.go`, corpus 9zf.

- **N-183** · raised `2026-1223-1436-n181-using-ambiguous-name` · closed 2026-12-23, `2026-1223-1507-n183-comma-target-join-scope`.
  **Done: a comma, and an UPDATE or DELETE target, are not the left side of
  a later join.** `fromClause` gives each comma operand its own chain, and
  `targetFrom` puts the target beside its FROM as one operand; both use
  `FromItem.Span`. A span with no condition to judge (`FromItem.grouped`)
  costs the run nothing. An ON that names a table across the comma, or the
  target, is refused as in Postgres (42P01, "invalid reference to
  FROM-clause entry"), before any row. Found with it: the ON conditions of
  an UPDATE or DELETE were never typed, so `on e.ts = '2020-01-01'` failed
  and a uuid in capitals matched nothing; they are typed as a SELECT's now.
  Weighed: 14,100 random statements against PG17, old code and new: 981
  that were wrongly refused agree, 206 that Postgres refuses are refused,
  and none that agreed changed. No bytdb app on this machine is affected;
  a stored view that relied on it fails when read until it is replaced
  (`TestStoredViewWithCommaJoin`). Tests: `sql/n183_test.go`, corpus 9zc.

- **N-181** · raised `2026-1222-1617-n176-n180-nested-joins-psql18` · closed 2026-12-23, `2026-1223-1436-n181-using-ambiguous-name`.
  **Done: a bare `USING` column is ambiguous (42702) when a table the
  `USING` did not join has the name too**, as in Postgres. `scope.resolve`
  has no case for merged columns now; `hides` leaves each one candidate.
  Weighed: 6,000 random join statements against PG17 changed only where
  Postgres refuses them (369), and none it accepts is newly refused; no
  bytdb app on this machine uses such a join. A stored view that relied
  on it fails when read, and only there, until it is replaced
  (`TestStoredViewWithAmbiguousUsing`). Corpus 9zc.

- **N-182** · raised `2026-1222-1617-n176-n180-nested-joins-psql18` · closed 2026-12-22, `2026-1222-1627-n177-n179-n182-error-details-check-names`.
  **Done: an unnamed CHECK is named as Postgres names it**: after the one
  column its expression reads (`k_id_check`), else `k_check`, wherever it
  was written, in CREATE TABLE and ALTER TABLE (`checkName`). So a
  column-level check over another column changed too. Stored names stay;
  a script that drops a constraint by its old generated name needs the new
  one on a fresh database. Corpus 9ze against PG17.

- **N-179** · raised `2026-1222-1515-bytdb-book` · closed 2026-12-22, `2026-1222-1627-n177-n179-n182-error-details-check-names`.
  **Done: `mkdocs build --strict` passes.** The link in `docs/stdlib.md`
  points at the README on GitHub now, as the site does not hold it. Checked
  with a strict build.

- **N-177** · raised `2026-1222-1515-bytdb-book` · closed 2026-12-22, `2026-1222-1627-n177-n179-n182-error-details-check-names`.
  **Done: an error's details appear once.** `bytdb.ErrText` (and so the
  shell) and the wire server's DETAIL drop an exact repeat of a key and
  value; the error itself keeps every field, for loggers. Found with it: a
  value too long for `varchar(n)` went out as XX000 and is 22001 now, as in
  Postgres. Tests: `TestErrText`, `TestContextDetailOnce`; six book pages
  regenerated.

- **N-180** · raised `2026-1222-1553-bytdb-book-test` · closed 2026-12-22, `2026-1222-1617-n176-n180-nested-joins-psql18`.
  **Done: psql 18's `\d TABLE` and `\d+ TABLE` work.** The first needed
  `pg_partition_ancestors`, the second `pg_constraint`'s `conislocal`,
  `coninhcount` and `connoinherit`. Found with it: psql 16 and 17 never
  listed a table's foreign keys in `\d`, because `relhastriggers` was
  false; it is true now for both ends of a foreign key, as in Postgres
  (`pg_tables.hastriggers` too). Checked by running about 60 `\` commands
  through psql 16, 17 and 18 against `bytdbd` with no error, and `\d`
  against PG17's output. Tests: `TestPsql18Describe`, corpus 9zd. Chapter
  22 lost its note.

- **N-176** · raised `2026-1222-1515-bytdb-book` · closed 2026-12-22, `2026-1222-1617-n176-n180-nested-joins-psql18`.
  **Done: parenthesised joins work**, `a LEFT JOIN (b JOIN c ON p) ON q`,
  nested to any depth, in SELECT, UPDATE ... FROM, DELETE ... USING, views
  and correlated subqueries. The FROM list stays flat and the first item of
  the parentheses records how many it covers (`FromItem.Span`), so the
  inner tables keep their index and hash access per outer row
  (`joinNest`). An alias on the parentheses is refused (0A000, gotchas).
  Two bugs in the same code went with it: `a JOIN b USING (x) JOIN c USING
  (x)` was refused, and a bare name in an ON expression was looked up among
  tables joined later. Tests: `sql/n176_test.go` (600 random trees against
  their derived-table form, with hash joins and row lending on and off),
  corpus 9zc against PG17, and 1,500 random queries against PG17 with no
  difference. No cost to a point select (same bytes and allocations).

- **N-178** · raised `2026-1222-1515-bytdb-book` · closed 2026-12-22, `2026-1222-1553-bytdb-book-test`.
  **Done: the book's examples run as a test.** `book/` is a module of its
  own with the annotated chapters in `book/src`; `go test` there fails when
  a page in `docs/book` differs from what its examples print, and `-update`
  writes the pages. CI job `book`.

- **N-173** · raised `2026-1222-0108-n169-n172-target-funcs-outer-stars` · closed
  2026-12-22, `2026-1222-0112-n173-n175-derived-table-columns`. **Done: `sum` and `avg` over a
  derived table's plain outer column work.** `select k, (select sum(e.k)
  from (select t.k) e) from t` failed with `sum requires a numeric
  column`. The typing pass keeps the types it resolved on the entry
  (`CTE.colTypes`), and `materializeDeferred` uses them for a column whose
  run reports none (it read as `text`). Tests: `TestDeferredDerivedColumnTypes`.
  N-173 to N-175 are one commit, as they change the same functions:
  corpus 9m (51 new entries) against PG17; root, sql, pgwire and
  corpus suites, race, vet, staticcheck, FuzzExec 45 s; `/verify` over
  pgx in three modes.

- **N-174** · raised `2026-1222-0108-n169-n172-target-funcs-outer-stars` · closed
  2026-12-22, `2026-1222-0112-n173-n175-derived-table-columns`. **Done: a derived table's or WITH
  entry's column list may rename only the first columns**, as Postgres
  allows (`from (select 1 x, 2 y) e(a)` has columns a, y). A longer list
  is 42P10 in Postgres's words, naming the alias or the WITH query
  (`cteColNames`, `cteDesc`). Test: `TestPartialColumnList`.

- **N-175** · raised `2026-1222-0108-n169-n172-target-funcs-outer-stars` · closed
  2026-12-22, `2026-1222-0112-n173-n175-derived-table-columns`. **Done: a wrong number of columns
  in a subquery or a set operation's arm is 42601**, in Postgres's words.
  Found with it: a scalar, `IN`, `ANY` or `ARRAY` subquery written as a
  star was refused even over a one-column table (`k in (select * from
  ids)`), and as `u.*` it failed on a column named `""`. The reduced
  runners now leave a star to the executor, which counts its columns. One
  cosmetic difference stays (`@bytdb` in corpus 9m): the result column of
  such a scalar subquery is named `?column?`. Tests:
  `TestSubqueryColumnCount`, five rows in `TestSQLStateMapping`.

- **N-171** · raised `2026-1222-0059-n165-n168-moved-aggs-column-masks` ·
  closed 2026-12-22, `2026-1222-0108-n169-n172-target-funcs-outer-stars`. **Done: an enclosing
  query's `t.*` in a subquery's select list expands to t's columns**, in a
  derived table too (`select k, (select count(*) from (select t.*) d) from
  t`, which was `no such table in FROM`). `typer.items` replaces such a
  star by plain references (`outerStars`), so a grouped query's ungrouped
  columns are refused (42803) as Postgres refuses them. Done in one change
  with N-172, which lists the tests.

- **N-172** · raised `2026-1222-0059-n165-n168-moved-aggs-column-masks` ·
  closed 2026-12-22, `2026-1222-0108-n169-n172-target-funcs-outer-stars`. **Done: a set operation
  over `u.*` and an enclosing query's column has a shape as a derived
  table**, with the types resolved across its arms. `typer.items` now
  gives a star one type per column it expands to (it gave one unknown
  type, which also shifted the types after it against the other arms'),
  and `lateralShape` reads the list by output column. With this no shape
  is known that leaves an outer aggregate's level in doubt, so the 0A000
  refusal (`ExAgg.pinned`) is a guard only; its gotcha and the two of
  N-168 are gone from `docs/gotchas.md`. Tests:
  `TestOuterStarAndSetOpShapes` (8 values with types, 2 refusals), one
  FuzzExec seed; corpus 9m (27 new entries) against PG17; root, sql,
  pgwire and corpus suites, race, vet, staticcheck, FuzzExec 45 s;
  `/verify` over pgx in three modes on the four corpora this run touched.

- **N-169** · raised `2026-1222-0059-n165-n168-moved-aggs-column-masks` ·
  closed 2026-12-22, `2026-1222-0108-n169-n172-target-funcs-outer-stars`. **Done: a function in
  UPDATE ... FROM or DELETE ... USING reads the items to its left**,
  directly or from a subquery in its argument, as a SELECT's does.
  `typer.typeFuncOver` now holds the scope and lateral decision for both
  (moved out of `typer.core`), and `fromFuncScan.streamAt` hides the
  target table from a function's arguments as it did from a LATERAL
  body. The target stays out of scope: `generate_series(1, t.k)` is
  42P10, and so is a bare name the target shares with an item to the
  left, as in Postgres. An aggregate over the left items there is 42803
  (it was 0A000). One difference kept: inside a subquery such a shared
  bare name reads the left item, where Postgres refuses it (`@bytdb` in
  corpus 9b). `lateralRef` is gone; pgwire keeps the mapping of its
  message, since pgwire built against v0.27.0 can still meet it. Tests:
  `TestTargetFromFuncReadsLeft` (6 values, 8 refusals), `TestSRFStatements`,
  one FuzzExec seed; corpus 9b (26 new entries) against PG17; root, sql,
  pgwire and corpus suites, race, vet, staticcheck, FuzzExec 45 s;
  `/verify` over pgx in three modes, 93/93.

- **N-170** · raised `2026-1222-0059-n165-n168-moved-aggs-column-masks` ·
  closed 2026-12-22, `2026-1222-0108-n169-n172-target-funcs-outer-stars`. **Done: a scalar
  subquery with a second row reports 21000**, `cardinality_violation`, in
  Postgres's words ("more than one row returned by a subquery used as an
  expression"; it said "by a scalar subquery" under XX000). The upsert
  that meets one target row twice had no code either and is 21000 too.
  Tests: two rows in `TestSQLStateMapping`; corpus 10 (seven new entries:
  the reduced runner, the executor, correlated, in WHERE and UPDATE, the
  upsert) and 9b against PG17.

- **N-168** · raised `2026-1222-0059-n165-n168-moved-aggs-column-masks` ·
  closed 2026-12-22, same session. **Done: a derived table selecting `u.*`
  beside an enclosing query's column or aggregate has a shape.**
  `starPending` described such a body in its own FROM only, so an outer
  item made the description fail and the columns stayed unknown: results
  described as `text`, `y > kk + 4` over them refused (`text + bigint`),
  an aggregate whose argument read one refused (0A000). It now falls back
  to `lateralShape` over the typed body: the star expanded, every other
  item with the type the pass found. A set operation is left out
  (raised as N-172), as `lateralShape` would take a star's types from the
  first arm alone. Found alongside: an enclosing query's `t.*` in a
  derived table with no FROM is refused (raised as N-171). Tests:
  `TestStarBesideOuterColumnShape`; corpus 9m (25 new entries, two of
  them `@todo`) against PG17; suites, race, vet, staticcheck, fuzz,
  `/verify` over pgx in three modes. `docs/gotchas.md` narrowed.

- **N-166** · raised `2026-1221-0945-n164-outer-aggs-derived-and-subquery-args` ·
  closed 2026-12-22, `2026-1222-0059-n165-n168-moved-aggs-column-masks`. **Done: a subquery in a FROM
  function's argument reads the items to the function's left, as
  Postgres's implicit LATERAL does.** `select k, g from t,
  generate_series(1, (select t.k)) g` failed to type (`function
  generate_series(bigint, ) does not exist`). `typer.core` now types a
  function whose arguments hold a subquery with the left items in scope,
  under a `levelFrame` (N-164), and marks it lateral only if something in
  there, at any depth (a derived table, a nested FROM function, a LATERAL
  body), resolved at that level; one that reads its own tables alone still
  runs once. `generate_series(1, (select sum(t.n)::int))` is now
  Postgres's 42803 ("not allowed in functions in FROM"). SELECT only:
  UPDATE ... FROM and DELETE ... USING are N-169. Tests:
  `TestFromFuncSubqueryArgReadsLeft` (13 values, 3 refusals),
  `TestFromFuncSubqueryArgLateral` (which ones run per row), one FuzzExec
  seed; corpus 9b (54 new entries) against PG17; suites, race, vet,
  staticcheck, fuzz, `/verify` over pgx in three modes. The gotcha is
  gone from `docs/gotchas.md`.

- **N-165** · raised `2026-1221-0945-n164-outer-aggs-derived-and-subquery-args` ·
  closed 2026-12-22, `2026-1222-0059-n165-n168-moved-aggs-column-masks`. **Done: a call moved
  to a query in between keeps the call of a level further out that it
  holds, and that query takes it from there, as in Postgres 17.** `select
  x, (select (select sum(t2.y + max(t.n))) from t2 limit 1) from t group
  by x` is 106 | 146 | NULL, and so is the form with the held call in a
  subquery. The item's plan was to re-level the held calls by the
  distance moved. Instead `take` records the distance (`ExAgg.moved`) and
  the outer hoist walks each query's `OuterAggs` that much deeper
  (`aggHoist.upCalls`), so no level is ever rewritten, whatever sits
  between (a subquery, a derived table's body, a `LATERAL` body, a third
  owner). A moved call that gives one up is rewritten in place, so its
  `exUpAgg` still finds it. `pinned` now means only a level in doubt.
  Three gaps next to it, found by probing and fixed: (1) an aggregate
  around a derived table that holds another one reading an enclosing
  query was typed against no scope: `select (select s from (select
  sum((select m from (select t.n m) e)) s) d) from t` gave 10 | 20 | 30 |
  NULL, a **wrong answer released in v0.27.0** (Postgres 60). Naming a
  pending entry now makes the body pending too. (2) A deferred body
  holding an aggregate was typed again per run, where the derived tables
  under it are names only, and refused a call it could not place; it now
  runs as the statement's pass typed it (`CTE.settled`, 1260 → 1107
  allocations for such a query). (3) A derived table in a subquery of a
  written WITH entry or a derived table of the statement was never typed
  against its scopes (0A000 for an outer call, `text` for its columns);
  `typer.inWith` now covers InSub entries only. No new exported API.
  Still refused: a call over a subquery bytdb cannot describe (raised as
  N-168). Tests: `TestMovedCallHoldsOuterCall` (21 values, 7 refusals, a
  prepared statement), `TestOuterAggsUnderNestedDerived` (10, with
  types), three FuzzExec seeds; corpus 9zb (the two `@todo N-165` lines
  now plain, about 95 new entries) against PG17; root, sql, pgwire and
  corpus suites, race, vet, staticcheck, FuzzExec 45 s; `/verify` over
  pgx in three modes, 561/561. Allocations elsewhere unchanged.

- **N-167** · raised `2026-1222-0059-n165-n168-moved-aggs-column-masks` · closed
  2026-12-22, same session. **Done: a column read only by a derived table
  inside a subquery is no longer masked out of the scan.** Found while
  probing N-165. The parser lifts such a derived table to a WITH entry of
  the statement (N-103), and the column-mask walk (`colUse`, D-39/N-117)
  reached its body only through the statement's own `WITH`. A query that
  scans apart from that body (a UNION arm, a WITH entry, a derived table,
  a subquery or `LATERAL` body scanning its own table) therefore never
  decoded the column, and the derived table read it as NULL: a **wrong
  answer with no error, released in v0.27.0**. `select 1, 2 union all
  select k, (select s from (select t.n s) e) from t` gave NULL for every
  `n`, and `select sum((select s from (select t2.y s) e)::int) from t2`
  as a subquery gave NULL. `colUse.deferredBodies` now walks the bodies of
  the deferred entries a FROM names, through the DB it runs on, at the
  level they see. Tests: seven queries in
  `TestColumnMasksDoNotChangeAnswers` (masks on vs off),
  `TestColumnMasksSeeDeferredDerivedTables` (nine values), corpus 9m (12
  new entries, against PG17). All of them failed before the fix. Root,
  sql, pgwire and corpus suites, vet, staticcheck; `/verify` over pgx in
  three protocol modes, 114/114.

- **N-164** · raised `2026-1221-0012-n105-outer-level-aggregates` · closed
  2026-12-21, `2026-1221-0945-n164-outer-aggs-derived-and-subquery-args`. **Done: the N-105 move reaches into
  the subquery's FROM, and a call whose parts hold a subquery counts what
  that subquery reads toward its level, as in Postgres 17.** (1) A
  derived table inside the subquery (nested, under EXISTS, a UNION arm,
  a star body), a FROM function's argument and a LATERAL body:
  `aggHoist.sel` walks `FromItem.fn` (`fromFunc`) and the derived table's
  body (`derivedBody`), which `typePending` now keeps as typed against its
  real scopes (`CTE.scoped`, `typer.derived`). The hoist rewrites it on the
  CTE, which is the typed statement's own With element, and marks it
  `hoisted`. A hoisted entry is always deferred (`execSelectWith`) and
  runs its rewritten body (`deferredBody`) instead of typing the bound
  one again. `(select s from (select sum(t.n) s) d)` is 30 per group.
  `typer.inWith` holds pending entries back while the With pass types the
  entries (a derived table in a derived table was typed there with no
  scope and spent); `starPending` types a `select *` body in place and
  describes its shape. A body holding an aggregate that reads an outer
  column only inside a nested subquery describes fine, so the With pass
  probes it (`probeOuter`/`readsOuter`, `anyAggIn`) and makes it pending.
  HEAD answered `select (select s from (select sum((select t.n)) s) d)
  from t` per row (10 | 20 | 30 | NULL, Postgres 60), and a no-row body
  1 instead of 0. (2) `typer.aggCall` (the ExAgg case, moved to a method)
  opens a `levelFrame` while typing the parts of a call that holds a
  subquery. Every column (`colRef`, `noteKeyCol` for legacy GROUP BY /
  ORDER BY names) and call (`noteAgg`) typed inside is noted by its level
  counted from the call, so `sum(t.n + (select t.k))` is the outer
  query's (33 per group) and `sum(t.n + (select t2.y)) from t2` the
  subquery's own. A part left untyped marks the frame unsure, and a call
  whose level then came out above 0 is pinned (`ExAgg.pinned`, still
  0A000), as is one holding a further-out call (raised as N-165).
  `ExAgg.deepLevel` stops `outerOnly` from overruling the level. Found
  and fixed along the way: a subquery's `ORDER BY <its own AS alias>`
  failed with `column "w" does not exist` (decorrelation took the alias
  for an outer column). Raised N-166 (a subquery in a FROM function's
  argument cannot see the items to its left). No new exported API
  (unexported `CTE.scoped/hoisted`, `ExAgg.deepLevel/pinned`). Allocations
  (`AllocsPerRun`, `git archive HEAD` base vs head): prepared point read
  33 / 33, point 28 / 28, GROUP BY 132 / 132, join 89 / 89, correlated
  subquery 416 / 416, expression aggregates 112 / 112, N-105 outer call
  132 / 131, derived table in a subquery 1009 / 1011, a call over a
  subquery argument 80 / 82. Tests: `TestOuterAggsInSubqueryFrom`,
  `TestOuterAggsOverSubqueryArgs`, `TestOuterLevelAggregatesStillRefused`
  (now the N-165 shapes), `TestDerivedInDerivedShapes`,
  `TestSubqueryOrderByAlias`, three FuzzExec seeds; corpus 9zb (the two
  `@todo N-164` lines now plain, 42 new entries, 2 of them `@todo
  N-165`) and 9m
  (8 new); full corpus passes against PG17; root, sql and pgwire suites,
  race, vet, staticcheck v0.8.2, gofmt clean; FuzzExec 90 s (3.36M
  execs); `/verify` over pgx, three protocol modes, 66/66.

- **N-105** · raised `2026-1202-1857-n102-grouped-subquery` · closed
  2026-12-21, `2026-1221-0012-n105-outer-level-aggregates`. **Done: an aggregate in a subquery that reads
  only an enclosing query's columns belongs to that query, as in Postgres
  17.** `select x, (select sum(t.n)) from t group by x` is 1 30 | 2 30 |
  3 NULL, and `select (select sum(t.n)) from t` makes the outer query an
  aggregate (one row, 60). The typing pass gives every call its level
  (`ExAgg.LevelsUp`, `aggLevel`: Postgres's min of column and held-call
  levels), and each core moves the calls of its level out of its
  subqueries into `Select.OuterAggs` (`hoistOuterAggs`, new
  `sql/outer_agg.go`), leaving an `exUpAgg` that climbs the env chain to
  the owner's group phase (`exEnv.gq`) and reads its accumulator
  (`aggQuery.upCalls/upAccs`, registered in `resolveAgg`; one accumulator
  with an equal call of the owner's own). Inside the subquery the call
  may sit anywhere (WHERE, FILTER, GROUP BY, HAVING, ORDER BY, another
  aggregate's argument), so the parser's refusals of an aggregate in
  WHERE / ON / FILTER and of nested calls moved to the typer, which
  refuses only a call of the clause's own level (`typer.noAgg`,
  `aggNesting`); the parser now keeps a WHERE/ON aggregate in a Cond leaf
  (never a Pred, which would read the column). Refused with Postgres's
  42803 and words: the owner's WHERE, GROUP BY, JOIN conditions, FROM
  functions and LATERAL, nesting, UPDATE / DELETE / RETURNING / ON
  CONFLICT; the message changed from `aggregates are not allowed in
  WHERE; use HAVING` to Postgres's, and pgwire maps every `aggregate
  functions are not allowed in …` and the nesting error to 42803 (was
  XX000). Not reached, still 0A000: raised as N-164. Allocations on a
  prepared point read, a GROUP BY, a join and a correlated subquery are
  unchanged (the hoist only runs while `typer.upAggs` > 0). New exported
  AST fields `ExAgg.LevelsUp` and `Select.OuterAggs`. Tests:
  `sql/outer_agg_test.go`, `TestAggregatePlacementErrors`, FuzzExec seeds;
  corpus `9zb_outer_level_aggregates.sql` (the three `@todo N-105` lines
  in 9g / 9i deleted); `/verify` over pgx, three protocol modes, 60/60.
  Docs: features.md (Subqueries), gotchas.md.

- **N-163** · raised `2026-1218-2048-n161-explain-index-only` · closed
  2026-12-18, `2026-1218-2105-n163-subquery-set-covered`. **Done: an `IN`
  / `ANY` / `ALL` or `ARRAY(SELECT ...)` value set its index covers is
  read from the entries alone.** New
  `fromPlan.readSubColumnsOf(sel, env)` (colneed.go) sets the column
  analysis once per kept plan, as N-160 did inline in `runScalarSub`
  (which now calls it too, same behaviour); `runSubColumn` and
  `runArraySub` call it, so `runJoinLent` → `coveredFirst` takes a
  covered first scan, correlated sets included (their outer references
  are bound into the step's static Preds, not join templates). EXISTS and
  the non-aggregate scalar runner still read whole rows (one row). FOR
  UPDATE, the subquery's own or its statement's (`DB.lockRows`), still
  fetches; the latter is conservative, since PG locks no subquery row.
  Bench (100k rows, base vs head, 6 alternating rounds): a 1000-value IN
  set 428 -> 169 us, as ARRAY 477 -> 219 us; a one-value set per outer row
  x 1000 -4% (IN) / -2.8% (ARRAY) in time, +10 allocs and ~+30% bytes per
  run; N-160's scalar and correlated counts even. `-gcflags=-m`: additions
  only. Tests: `sql/n163_test.go` (scan modes, answers vs no-mask and
  covered-off twins incl. NULLs, correlated sets and a DELETE, SERIALIZABLE
  range-only claim), `sql/bench_n163_test.go`; wire check over pgx, simple
  and extended. Docs: architecture.md, gotchas.md, colneed.go header.

- **N-161** · raised `2026-1218-2005-n160-covered-selects` · closed
  2026-12-18, `2026-1218-2048-n161-explain-index-only`. **Done: EXPLAIN
  says `Index Only Scan [Backward]` where the run reads its first scan
  from index entries alone.** The label asks the
  executors' own checks: `fromPlan.firstCovered(anyOrder)` is
  `coveredFirst` for the SELECT executors (with its `uniqueLookup`, FOR
  UPDATE and `coverSelects` rules), and for an order-free aggregate
  (`aggQuery.anyOrder`) the any-order path's new `anyOrderFirst` (factored
  out of `runJoinAnyOrder`, same decisions) plus `planCovers` (the
  `CoversScan` call `coveredPlan` made, now shared), since the engine
  covers an aggregate's one-row unique lookup too. EXPLAIN now sets the
  column analysis (`readColumnsOf`) as `execSelectMode`, the window paths
  and `execSelectAgg` do, keeps an order-eliminating plan in step 0 as
  execution does, and resolves an aggregate (and its windows' accumulators)
  before its FROM node, which also puts a grouping error ahead of a scan's,
  as the run meets them. Only step 0 can be labelled; writes and later join
  steps keep `Index Scan`. Eleven older tests' plans changed to the new
  label, in five files (order_test, inlist_test, rowoverhead_test,
  semantic_gaps_test, update_expr_test): each reads only indexed columns
  and was already covered at run time. `-gcflags=-m` before/after: `runJoinAnyOrder`
  unchanged; additions in the new functions and EXPLAIN only. Tests:
  `sql/n161_test.go` (plans; EXPLAIN vs. `scanModes` on 32 statements);
  wire check over pgx, simple and extended. The other half of the item
  stays as was, by choice: a join's later steps fetch (per-outer-row
  setup), as do `EXISTS` and the non-aggregate scalar runner (one row);
  the `IN`/`ANY` runner, which reads a whole set, is raised as N-163.
  Docs: architecture.md, features.md, gotchas.md.

- **N-162** · raised `2026-1218-2005-n160-covered-selects` · closed
  2026-12-18, `2026-1218-2023-n162-locking-shapes`. **Done: a locking
  clause on a query whose rows are not table rows is refused, in PG 17's
  words, 0A000.** New `sql/locking.go`: `checkLocking` runs at the end of
  a parse only when `parser.locks > 0` (no cost otherwise) and applies
  `CheckSelectLocking`'s order (set op, DISTINCT, GROUP BY, HAVING,
  aggregate, window, target-list SRF) to every block with its own clause,
  then follows each clause (each in order; its OF list by reference name)
  into derived tables and LATERAL bodies. WITH queries, VALUES lists,
  functions and expression subqueries are skipped unless OF names them
  (`cannot be applied to a WITH query / VALUES / a function`); an
  unmatched OF name is 42P01 `relation "x" in FOR UPDATE clause not found
  in FROM clause` (bytdb used to ignore OF). A set operand with its own
  clause (asArm's `*set*` wrapper) is refused. Names that may be views
  ride on the statement (`lockViews`) and `dispatch` checks them via
  `DB.lockedViews`; a view body's own refs are checked in
  `materializeView`, since PG accepts `CREATE VIEW v AS SELECT * FROM
  vagg FOR UPDATE` and refuses it when read. AST: `Select.Locks
  []LockClause{Strength, Of}` (ForUpdate kept), `valuesRows` on a
  lowered VALUES head. pgwire maps the refusals (`lockingRefusal`) to
  0A000 and the OF miss to 42P01. Tests: `sql/locking_test.go` (55
  cases, each checked against bytdb-pg17), difftest
  `9za_locking_shapes.sql` (SQLSTATEs pinned), wire check over pgx
  (simple, extended, in a block). Docs: concurrency.md, features.md.

- **N-160** · raised `2026-1218-1802-n158-index-only-scans` · closed
  2026-12-18, `2026-1218-2005-n160-covered-selects`. **Done: a plain SELECT and a scalar subquery's
  aggregate read a covering index's entries alone.** Engine
  (`index_only.go`, `txn.go`): `TableDesc.CoversScan(o)`, the coverage
  check with no allocation, and `Txn.ScanCovered(table, o)`: ScanWith's
  rows in ScanWith's order, either direction, decoded from the entries
  when covered (`scanIndexOnly`, new `scanIndexOnlyRev`), else ScanWith's
  index scans; it re-checks per scan, so a stale answer costs speed, not
  a row. `ScanWith` untouched (iterator still cost 792). SQL:
  `runJoinWith` asks `fp.coveredFirst()` before it builds its joinRun
  and hands a covered first step to `runJoinCovered` (heap joinRun;
  `firstApart` now shared with `runJoinAnyOrder`, and
  `scanPlanApart`/`scanApartOne` with the any-order scan; a covered
  forward scan keeps the stop backstop). It needs a column analysis (the
  SELECT executors: plain, aggregate, window, derived table, view), no
  `FOR UPDATE` (the statement's own, or `DB.lockRows`, stamped by
  dispatch so a FOR UPDATE's derived tables and views fetch too), a
  stored-table first step rec would scan as is, `coveredPlan` (CoversScan
  of the plan's mask) and not a `uniqueLookup` (equality on every column
  of a unique index: one row at most, below the measured break-even of
  two). `runScalarSub`'s aggregate branch sets `readColumnsOf` on its
  memoized plan once. `testScanHook` reports a `scanMode`
  (`ord`/`any`/`only`). `-gcflags=-m` before/after: lines added only in
  the new functions, none changed in `scanPlanOne`, `rec` or
  `runJoinWith` (whose joinRun still does not escape). Measured (n153's
  100k rows, base vs head, n=10, rerun head-first): `SELECT k` over 1000
  rows 390 → 147 µs, backward 452 → 202 µs, one row 2.16 → 2.28 µs
  (+5.6%, +12 allocs), a subquery count over 1000 rows 337 → 67 µs, a
  one-row correlated count × 1000 outer rows 2.98 → 2.49 ms; NLJoin,
  PointSelect, PointSelectPrepared even (p = 0.39 / 0.59 / 0.33, allocs
  equal). By range size (one binary, toggle): 1 row +3.7%, 2 −4%, 5
  −16%, 10 −27%. A first run's +23% on two N-158 benchmarks was ordering
  (head always second): head-first they were even. Tests:
  `index_covered_test.go`; `sql/n160_test.go` (scan mode per shape,
  answers in order against the row-fetching twin and a full scan, the
  scalar subqueries against no masks, SERIALIZABLE: a covered SELECT
  and a subquery count commit past an update of an unindexed column,
  the row-fetching SELECT and FOR UPDATE, its own FROM or a derived
  table's, conflict); dropping the subquery's mask fails two of them.
  Race (root, sql), vet, staticcheck v0.8.2, gofmt, pgwire's tests
  clean. `/verify` (bytdbd `-concurrent-writes`, pgx): seven covered
  shapes equal their full-scan twins in simple, extended and prepared
  modes; a SERIALIZABLE covered SELECT and subquery count commit past an
  update of an unindexed column, FOR UPDATE (own FROM, derived table) and
  an update of the indexed column get 40001. Docs: `architecture.md`, `gotchas.md`. Not done, raised as
  N-161 (EXPLAIN's label, later join steps, the EXISTS/IN runners);
  raised N-162 (FOR UPDATE with aggregates, PG's 0A000).
  Original entry:
  **More consumers for index-only scans.** N-158 answers an aggregate's
  first scan from the index entries when the entries hold every column it
  reads; two shapes that could be covered still fetch their rows:
  - A plain SELECT of indexed columns (`select k from t where k between
    …`, the item's own example). Its scan is the ordered one,
    `Txn.ScanWith` through `scanPlanOne`, and N-153 found that path
    sensitive: `ScanWith`'s iterator inlines at cost 792 of 800, and any
    branch to a call that leaks the consumer (as `scanIndexOnly` would)
    makes every caller's loop body escape, +12-15% on
    `BenchmarkDLIndexNLJoin`. It would need its own method (a
    `ScanIndexOnly`) chosen in SQL from the plan's mask, and a check
    with `-gcflags=-m` and the NLJoin/PointSelect benchmarks that the
    ordered path did not move.
  - A scalar subquery's lone aggregate (`(select count(*) from c where
    a = 0)`): `runScalarSub` takes the any-order scan but passes no
    column mask, since colneed's masks are set only for the SELECT
    executors ("the reduced subquery runners read whole rows"), so
    nothing is covered.
  Nobody has asked; the aggregate case was the measured one.

- **N-158** · raised `2026-1218-1339-n153-any-order-index-scan` · closed
  2026-12-18, `2026-1218-1802-n158-index-only-scans`. **Done for aggregates: a covered scan reads
  no rows.** `index_only.go`: `Txn.ScanAnyOrder` checks per scan
  whether the index's columns and the pk hold every column the scan
  decodes (`indexCovers`, over the final mask), each of a type whose key
  reads back as the stored value (`keyLossless`, an allowlist: numeric,
  interval, citext, jsonb and float are lossy, as their key forms are).
  If so, `scanIndexOnly` walks the range and decodes the row from each
  entry (`rowFromIndexOnly`: descending columns, both entry forms, a pk
  column that is also indexed decoded once, the pk always walked for
  arity), and serializable mode marks only the index range. The choice
  is the engine's, from the mask the SQL plan already passes
  (`p.cols`), so SQL needed no change: every order-free aggregate's
  first index scan gets it. `ScanWith` is untouched (its iterator still
  inlines at cost 792). Measured (SQL, 100k rows, n=6, index-only off
  vs on in one build): `count(*)` over 90% 12.4 → 6.5 ms (a full scan
  there 11.5 ms), `sum(k)` over a scattered 50% 18.2 → 4.7 ms, a 1%
  count 432 → 84 µs, `GROUP BY a` 20.1 → 8.2 ms; uncovered shapes even
  (`SumDense` p=0.39 at n=9). Tests: `index_only_test.go` (same rows as
  the ordered scan per entry shape and mask; a missing row fails every
  fetching scan and not a covered one; each lossy type reads back as
  stored, which fails with the allowlist opened; serializable: an
  update outside the index, or of a row outside the range, does not
  conflict, and the four writes into what it read (an indexed value, a
  row joining, an insert, a delete) do; corrupt entries; stop; 22
  allocations for 4.5k
  rows), `sql/n158_test.go` (answers against full scans, lossy columns
  as stored). `TestN153AnyOrderAllocs` now turns index-only off
  (`setIndexOnly`) so it still measures the batch. Race, vet,
  staticcheck, all modules' tests clean. `/verify` over the wire
  (bytdbd `-concurrent-writes`): covered answers equal their full-scan
  twins in three protocol modes, and a SERIALIZABLE covered count
  commits past an update to a non-indexed column (it used to conflict)
  and gets 40001 for one to the indexed column. Docs: `architecture.md`,
  `gotchas.md`. Not done, raised as N-160: a plain SELECT (the ordered
  path) and a scalar subquery (no mask). EXPLAIN does not say
  "Index Only Scan": the engine decides at run time.
  Original entry:
  **Answer a query from its index entries alone (an index-only scan).**
  An index entry holds the indexed values and the pk, so a query that
  reads nothing else (`count(*) where status = 'active'`, `min(k)`,
  `select k from t where k between …`) needs no row. Every entry still
  fetches its row today, by a lookup or (N-153) a batched walk. Measured
  for N-153 on 100k rows, `count(*)` over an equality holding 99%:
  walking the index range alone took 1.6 ms, a full scan 7.9 ms, the
  ordered index scan 26.6 ms, the any-order one 10.9 ms. It would make
  a non-selective count cheaper than a full scan, which N-153 cannot.
  It needs the plan to know the columns it reads are covered (colneed's
  mask against the index's columns and the pk), the scan to decode those
  values from the entry (descending columns are stored inverted; a
  unique-form entry keeps the pk in its value), and serializable mode to
  mark only the index range. That last should be sound: a write that
  changes a covered value changes the entry, and one that doesn't
  changes nothing the query read. No visibility map is needed, unlike
  Postgres: the snapshot is consistent. Nobody has asked for it.

- **N-159** · raised `2026-1218-1717-n154-typed-literal-modifiers` · closed
  2026-12-18, `2026-1218-1739-n155-n157-n159-srf-typeof-window-sqlstate-typed-literals`. **Fixed: the rest of the cast's type names
  are typed literals.** `typedLitCastTypes` (`sql/parser.go`) adds
  int2/int4/int8, dec, float, double precision, char, character, bpchar,
  name, bit, varbit, oid and the reg* types; `castType` always reads
  their spelling, so the literal is exactly its cast. The lookahead
  takes two-word names (`double precision`, `character varying`, `char
  varying`, `bit varying`, the modifier after the second word); `double`
  alone stays a syntax error, as Postgres has no such type. A bare `bit
  '101'` is the constant `B'101'` named bit (its own length; a bad digit
  is 22P02), where `'101'::bit` is bit(1). A fixed list rather than
  Postgres's "any type name, then a string": bytdb keeps no reserved-word
  list to tell a type from `case`, and an unknown type would say
  "unsupported cast". Two cast fixes came with it, both as in Postgres:
  `char varying` is varchar (it read as char with `varying` an alias),
  and `float(p)` is float4 to 24 bits, float8 to 53, refused outside
  (22023; it was any p, always float8). Not done: qualified names
  (`pg_catalog.int4 '5'`), `time '…'` (no time type), `national
  character`. Checked on PG 17 (throwaway container): values and column
  names match; `character(2) 'x'` pads there, the documented unapplied
  modifier. Tests: `sql/n159_test.go`; seven corpus entries in
  `97_output_names.sql`, all failing with the old parser; the whole
  corpus passes. `/verify` over both protocols (binary results, bound
  parameters, 22023 and 22P02) clean. Docs: `features.md`'s cast
  bullet; the gotcha row now names bit's length as applied.
  Original entry:
  **More type names should read as typed literals.** `typedLitTypes`
  (`sql/parser.go`) is a fixed list, so `int4 '5'`, `int8 '5'`, `dec
  '1.5'`, `float '1.5'`, `double precision '1.5'`, `char 'x'`, `char(1)
  'x'`, `character varying(2) 'ab'`, `bpchar 'x'`, `name 'x'` and `bit
  '101'` are syntax errors in bytdb (checked); their casts work.
  Postgres's grammar reads them all: the keyword types through
  ConstTypename, any other type name through `func_name Sconst` (not run
  against PG17). Two need care: a bare `bit 'x'` constant takes the
  string's length in Postgres (`::bit` is `bit(1)`), and the
  multi-word spellings need N-154's lookahead to cover them before
  castType reads them. Found closing N-154.

- **N-157** · raised `2026-1217-1926-n125-range-frame-monotone` · closed
  2026-12-18, `2026-1218-1739-n155-n157-n159-srf-typeof-window-sqlstate-typed-literals`. **Fixed: the refusal goes out as 0A000.**
  `pgwire/errors.go` classifies the message as feature_not_supported,
  beside "an aggregate whose arguments are all outer-query columns is
  not supported", as the item guessed; `TestSQLStateMapping` pins it.
  `9n_window_distribution.sql` already had this refusal as a bare
  `@error` (any code); it is now `@error 0A000`, with the item's
  `string_agg(s, ',' order by id) over (partition by g)` beside it. Both
  pass against PG 17 (throwaway container) and fail without the mapping
  (XX000); the whole corpus passes. It was the only `not implemented`
  message in `sql/` without a code. The sibling Postgres refusal,
  DISTINCT in a window aggregate, does not apply: bytdb runs it, a
  documented extension.
  Original entry:
  **`aggregate ORDER BY is not implemented for window functions` goes
  out as XX000.** `string_agg(x, ',' order by id) over (...)` is refused
  by both engines with the same message, but PG17 sends 0A000
  (feature_not_supported) and bytdb's pgwire sends XX000: the message
  (`sql/parser.go`, the window-call parse) matches none of
  `pgwire/errors.go`'s classifications. Likely one more case beside
  "an aggregate whose arguments are all outer-query columns is not
  supported", plus an `@error 0A000` corpus line. Found by N-125's wire
  check.

- **N-155** · raised `2026-1217-1736-n124-timestamp-without-time-zone` · closed
  2026-12-18, `2026-1218-1739-n155-n157-n159-srf-typeof-window-sqlstate-typed-literals`. **Fixed: `pg_typeof` over a set-returning
  call keeps the call.** The typing pass's `pg_typeof` case now takes the
  `pg_typeof~static` form when the argument holds a set-returning call
  (`exprHasSRF`), as it did for aggregate and window calls, so the
  select-list SRF rewrite finds and steps it:
  `pg_typeof(generate_series(1, 3))` gives three rows, an empty set none,
  lock-step and stacked levels work, and a padded row still names the
  type (pg_typeof is not strict; PG 17 agrees). A side effect, also as
  in Postgres: `where pg_typeof(generate_series(…))::text = …` and the
  same inside COALESCE are now refused (0A000) instead of running as a
  constant. Tests: `sql/n155_test.go`; six corpus lines in
  `90_srf.sql` (cast to text: Postgres's pg_typeof is regtype), which
  pass against PG 17 (throwaway container); five fail without the fix,
  and the sixth pins the padded row.
  Original entry:
  **`pg_typeof` over a set-returning function returns one row.**
  `select pg_typeof(generate_series(1, 3))` gives one row (`bigint`),
  where PG17 gives three (`integer`). It is N-094's shape: the typing pass
  folds the call to a literal and the SRF vanishes. `pg_typeof~static`
  keeps an aggregate or window call; an SRF needs the same. (bigint vs
  integer is the documented int-width gap.) Found writing N-124's corpus.

- **N-154** · raised `2026-1217-1736-n124-timestamp-without-time-zone` · closed
  2026-12-18, `2026-1218-1717-n154-typed-literal-modifiers`. **Fixed: a
  typed literal may carry a type modifier, as in Postgres.**
  `typedLiteral` looks ahead for `name ( number [, number]… ) [WITH|WITHOUT
  TIME ZONE] 'string'` and, on a match, reads the type with `castType`,
  so the literal is exactly its `'…'::type(n)` cast: numeric's modifier
  rounds and range-checks, the others parse and are ignored. The types
  are those Postgres gives a modifier, of the typed-literal names:
  timestamp, timestamptz, varchar, numeric, decimal. Checked on PG 17
  (throwaway container): every form reads, and the numeric results
  match. Tests: `sql/n154_test.go`; corpus lines in
  `97_output_names.sql`, whose stale pre-N-124 comment on plain timestamp
  was corrected; difftest passes. Wire check (`/verify`, both protocols)
  clean. Raised N-159.
  Original entry:
  **A typed literal with a type modifier doesn't parse.** `timestamp(3)
  '2024-01-01 12:00:00.1234'` and `timestamp(3) without time zone '…'`
  are syntax errors in bytdb; Postgres reads them, as it reads
  `varchar(2) 'abc'`. The cast spelling (`'…'::timestamp(3)`) and column
  DDL work. The modifier itself would still be ignored, as for every
  cast but numeric's (docs/gotchas.md, "Type modifiers on casts").
  Found writing N-124's corpus.

- **N-153** · raised `2026-1217-1421-n128-n127-n149-btypedb-readview-cursors` · closed
  2026-12-18, `2026-1218-1339-n153-any-order-index-scan`. **Done for aggregates, in bytdb alone (no
  btypedb release).** An aggregate whose every call ignores its input's
  order reads its first table's index range in primary-key batches.
  Measured against a full scan first, as the item asked
  (`BenchmarkN153AnyOrder`, 100k rows, one column read, M1 Pro, n=6;
  `eq` is an equality, whose pks come in order, `rng` a range over a
  column uncorrelated with the pk):

  | rows in range | ordered index | any order | full scan |
  |---|---|---|---|
  | eq 99% | 26.6 ms | 10.9 ms | 7.9 ms |
  | eq 50% | 14.3 ms | 7.2 ms | 8.3 ms |
  | eq 10% | 3.8 ms | 2.9 ms | 7.9 ms |
  | eq 1% | 329 µs | 343 µs | 7.6 ms |
  | rng 99% | 53.0 ms | 27.1 ms | 7.8 ms |
  | rng 50% | 28.9 ms | 13.7 ms | 8.4 ms |
  | rng 10% | 5.1 ms | 3.8 ms | 8.2 ms |
  | rng 1% | 356 µs | 369 µs | 8.0 ms |

  The 1% and rng 10% rows are n=10 in one process, ordered and any-order
  interleaved, at low load: a sparse range pays about 4% (14 ns an
  entry) for a batch the walk can't win back. Telling a sparse span
  apart up front would need the primary tree's rank of a key (btype's
  `IndexOf`, not exposed by btypedb); not worth a release for 4% on a
  short query. A full scan still wins over a range holding most of a
  table: without statistics the planner can't tell. Reading the index
  alone would win by far (1.6 ms at eq 99%): raised as N-158.
  - **Engine**: `Txn.ScanAnyOrder(table, ScanOptions)`, a new method
    (`index_anyorder.go`; the release notes must list it). It fetches
    the first 64 entries in index order, so a short range (an IN-list
    probe, a nested loop's inner side) costs what it did. Then it
    gathers up to 65,536 entries' pks (or 4 MiB of unique-form pks),
    sorts them, and reads their rows with one `Ascend` of the primary
    tree, as Postgres's bitmap heap scan reads the heap. The walk gives
    up past 16 rows skipped per row matched (after a slack of 64), and
    lookups fetch the rest; an unsorted batch is sorted only when a
    32-pk sample walked across two gaps says the walk pays. So no
    btypedb batch-get API, nor `IndexOf`, was needed: the walk's skip
    budget chooses between merging and lookups as it goes. The
    serializable reads are the ordered scan's (the index range, then
    each row key). A pk-suffixed entry's pk is held as a substring of
    its key, not copied, and the batch grows by doubling (append's
    1.25x growth copied it about five times over: 6.3 MB down to 2.9 MB
    per 90k-row scan).
  - **SQL**: `aggQuery.anyOrder` holds when every call is order-free
    (`AggFunc.orderFree`, an allowlist: all but `string_agg` and
    `array_agg`, which stay out even with their own ORDER BY, since
    rows that tie keep arrival order; `TestN153OrderFreeAggregates`
    makes a new aggregate take a side). GROUP BY qualifies: groups come
    out sorted by key. The aggregate then runs `runJoinAnyOrder`, whose
    first step, when it is a forward secondary-index scan (IN-list
    probes included), runs `scanPlanAnyOrder`; later steps keep their
    order. A scalar subquery's lone aggregate (`runScalarSub`) too. The
    differences no order promises, as across Postgres plans: a float
    sum's last digits, and which of two equal values `min`/`max`
    returns (numeric `1.0` and `1.00`).
  - **Why separate functions, not a flag**: escape analysis. A
    `ScanOptions.AnyOrder` field pushed `ScanWith`'s iterator over the
    inlining budget, and even within it, the any-order call made every
    caller's range-loop body escape, since escape analysis ignores
    which branch runs: `BenchmarkDLIndexNLJoin` +12-15%, +4 allocations
    per outer row. So `ScanAnyOrder` is its own method,
    `scanPlanAnyOrder` its own function, and `runJoinAnyOrder` runs the
    first step itself (`firstAnyOrder`, one heap `joinRun` per run).
    `ScanWith`, `scanIndexRows`, `runJoinWith` and `rec` are as they
    were; `scanPlanOne` gained only a nil test-hook check.
    `joinRun.prepare` copies `runJoinWith`'s setup rather than being
    called from it: the call cost `BenchmarkDLPointSelect` 1.2%.

  SQL, benchstat n=8 alternating against `6d0f93a`:
  `DLAnyOrderSumDense` -48.8%, `CountDense` -51.7%, `SumScattered`
  -43.4%, `GroupScatter` -44.2%, and the existing `DLTightBounds`
  (`count(*) … k > 99000`, a sorted 1000-row batch) -60.5%;
  `SumSelective` +2.5% (p=0.04, ±12%), `SumFull` even. Unchanged in
  time and allocations: `DLIndexNLJoin`, `DLHashJoin`, `DLCountSum100k`,
  `DLGroupBy100k`, `DLStringAgg100k`, `DLInSubquery`, `DLInList10PK`,
  `DLCorrSubHashJoin`, `DLIsNullIndex`, `DLPointSelect`. Tests:
  `index_anyorder_test.go` (the ordered scan's rows under small and
  default batch caps, the walk and its give-up, `walkPays`, missing and
  corrupt entries, serializable conflicts through the walk and the
  lookups, stop, allocations), `sql/n153_test.go` (which scans take any
  order, and answers against full scans). Docs: `docs/architecture.md`
  (the planner section), `docs/gotchas.md` (performance edges: a
  non-selective condition still takes the index, and writing it on an
  expression keeps a full scan).

  Not done: the item's other consumers, an unordered SELECT and a hash
  join's build side. Both would change an order users see (a SELECT's
  rows without ORDER BY, a probe row's matches), which Postgres doesn't
  promise but which applications and the difftest corpus read. Left for
  a consumer that asks. Original entry:
  **Fetch a long index range's rows in key order, in batches, where the
  order doesn't matter.** N-128's third lever. A long, non-selective
  index range (`count(*)` over `status = 'active'` where most rows are
  active) fetches each row with a B-tree search from the root, about
  135 ns in order and more when the index order scatters the pks.
  Sorting a batch of entries' pks and walking the primary tree once
  would cut that. It could merge, or use btype's `IndexOf` to choose
  between a merge and point gets by how many keys the span holds. But it
  yields rows in pk order, not index order. Only a consumer that doesn't
  need the index's order may use it: an aggregate, a count, a hash
  join's build side, or an unordered SELECT whose plan picked the index
  for its filter. The planner has to say so, and btypedb needs a
  batch-get API (another release), shaped by that consumer. Measure
  against a full scan first: NP-44 measured an index scan at 4.6x a
  full scan per row, and N-128 took about a sixth off that.

- **N-125** · raised `2026-1214-2127-neon-np43-window-frames` · closed
  2026-12-17, `2026-1217-1926-n125-range-frame-monotone`. **Fixed: a RANGE offset frame's head and tail never move
  back, as in Postgres.** The user chose to follow Postgres rather than
  keep the exact per-row edges and list a gotcha. Checked on PG 17.11
  first: both edges are running maxima of the exact ones, for PRECEDING
  and FOLLOWING, ASC and DESC, EXCLUDE, sum / max / string_agg and
  first / last / nth_value (`update_frametailpos` also only advances, and
  master's `eval_windowaggregates` still says "the frame head should
  never move backwards"). So NP-24's "start over when hi < done" had
  made bytdb's tail differ from Postgres too: its pinned row 3 is 1 in
  PG17, not NULL. `newFramer` now resolves each partition's RANGE offset
  edges once (`framer.rangeEdges`), walking each row's edge forward from
  the previous row's as nodeWindowAgg does. That replaces the per-row
  binary search (`rangeEdge`) and makes the edges O(rows); `bounds` reads
  `heads` / `tails`. `BenchmarkWindowRangeFrame` (50k rows, M1 Pro, n=6
  against `2ea3727`): int -42.5% time, float -42.8%, allocations equal,
  bytes +3.5% (the two edge slices). The anchored path's restart stays,
  as a guard that no longer fires. In bytdb only month offsets at month ends with a time
  of day step back: timestamptz is computed in UTC, so the DST case
  Postgres has with `'1 day'` across fall-back cannot arise. Tests:
  `sql/n125_test.go` keeps the binary search as an oracle and checks the
  walk against its running maximum over 600 random partitions (int keys
  with ties, month-end timestamps, both orders, NULLs at either end,
  every offset-bound pair; it asserts the timestamp partitions stepped
  back and the int ones never did), and pins PG17's values for eight
  frames. New corpus file `9z_range_frame_monotone.sql` (13 queries; all
  differed before the fix) and the whole corpus match PG17. The value
  functions there return `ts`, not `id`, because the tied NULL keys sort
  in each engine's own order. Docs: a fifth Postgres-faithful note in
  `docs/gotchas.md`, and a sentence in `docs/features.md`.

- **N-156** · raised `2026-1217-1736-n124-timestamp-without-time-zone` · closed
  2026-12-17, `2026-1217-1736-n124-timestamp-without-time-zone`. **Fixed: regexp_replace sizes its output before
  building it, and writes its replacement in runs.** CI's `test
  (macos-latest)` failed on two runs in a row (N-120's push and N-124's) on
  `TestNP16StringBombs`: "did not finish within 20s", in the `-race`
  step only. Timing each of its statements under `-race` on the M1 Pro:
  `regexp_replace(repeat('a', 100000), 'a', repeat('b', 10000), 'g')`
  took 8.7 s of the test's 10.4 s (0.7 s without `-race`); finding the
  100,000 matches cost 0.6 s of that. The expander wrote the
  replacement one `WriteByte` per byte and checked the size only after
  each match, so the refusal came after building 256 MiB, about 268M
  instrumented calls. Plain `replace` refuses the same request in 1 ms,
  because it computes the size first. The replacement is now parsed
  once per call (`pgRepl`: literal runs and `\&`/`\1`..`\9`
  references). Each match's size is summed before anything is written,
  with the same rule as before (refuse once the text written up to a
  match's end passes `maxStringBytes`), and the output is built once
  into a pre-sized buffer. That query now refuses in 0.016 s; the test
  takes 2.6 s under `-race` (`format` and citext `replace` are the rest).
  Tests: `sql/n156_test.go` keeps the old expander as an oracle and
  checks all 37,449 replacement strings of up to five symbols from an
  alphabet that hits every escape case, over three match shapes
  (112,347 cases); and
  checks the N'th-match forms, an exact-cap result (2^28 bytes) and the
  refusal one byte past it. The expected values match PG17. Root and
  pgwire suites, difftest against PG17, vet, gofmt and staticcheck pass.

- **N-124** · raised `2026-1214-2127-neon-np43-window-frames` · closed
  2026-12-17, `2026-1217-1736-n124-timestamp-without-time-zone`. **Fixed: `timestamp without time zone` is its
  own type, as in Postgres.** The user chose the recommended answer:
  add a real type (not opt-in, and not a Non-goal). The new ColType is
  `bytdb.TTimestampNTZ` (persisted as `timestamp_ntz`, because an old
  descriptor's `timestamp` names `TTimestamp`, which stays timestamptz).
  It is the same int64 microseconds, the wall clock read as UTC, so
  storage, keys, binary wire form and comparison are shared. What
  differs:
  - **Wire and text**: OID 1114 and no `+00` (`AppendTimestampNTZ`);
    text input keeps the written clock and drops a zone or offset
    (`ParseTimestampNTZ`, Postgres's `timestamp_in`). Parameters declared
    1114 parse the same way; the catalog, `pg_typeof`, `format_type`,
    `information_schema`, `.dump` and the database/sql driver name it.
  - **Casts**: bytdb computes in UTC whatever `TimeZone` is set to
    (`SET time zone` only feeds SHOW), so timestamp ↔ timestamptz keeps
    the microseconds; date ↔ either is the midnight, as before.
  - **AT TIME ZONE**: a `timestamp` is read as wall time in the zone and
    gives the instant (new `timezone~ntz`, `tz.Zone.Instant`, Postgres's
    DST-gap and overlap rule); a timestamptz gives the wall clock, now
    typed `timestamp`. This is N-130's note.
  - **Typing**: both inference paths (`typecheck.go`, `exprType`) carry
    the kind through min/max, the window value functions, CASE,
    COALESCE, GREATEST, UNION, arrays, `IN` and subqueries. Postgres's
    resolution: timestamptz wins beside a timestamp, a date widens to
    the other side's kind, `date ± interval` is a timestamp,
    `date_trunc` keeps the kind, `generate_series` takes the timestamp
    overload only when a timestamp bound is given and no timestamptz.
    `localtimestamp` is a timestamp.
  - **Zone fields**: `to_char`'s TZ/tz are empty for a timestamp (N-133's
    note); `extract(timezone…)` of one is refused, 0A000, as in PG17.
  - **Go values**: a `time.Time` is an instant, so a timestamp column
    takes its UTC clock, as a date takes its UTC day; `Row.Time` and the
    driver return the clock in UTC.

  Columns created before this keep reading as timestamptz; `ALTER COLUMN
  … TYPE timestamp` converts one, keeping the microseconds (docs/gotchas.md).
  Found on the way and fixed: an untyped LAG/LEAD default
  (`lead(x, 1, '7')`) reached the result as a string, refused on the wire
  as XX000 for any type (base `bab6b4a` too); and `timestamp - date`,
  which Postgres allows, was refused. Tests: `n124_test.go`,
  `sql/n124_test.go`, `pgwire/n124_test.go`; corpus
  `9y_timestamp_kinds.sql` (new) and a BC line in
  `9w_bc_dates.sql`. The `@bytdb` lines in `20_typing.sql` and
  `75_functions.sql` now match and lost their annotation. Difftest against
  PG17 17.11 passes; root and pgwire suites, vet, gofmt and staticcheck
  v0.8.2 are clean. Raised N-154 and N-155.
  Original entry:
  **An aggregate or window value over a `timestamp` column is described,
  and rendered, as timestamptz.** Against PG17 (found writing the NP-43
  corpus): `select max(ts) from t`, `max(ts) over ()`, `first_value(ts)
  over ()` and `lag(ts) over ()`, grouped or not, all describe OID 1184
  where Postgres says 1114. The text form carries the zone too
  (`2024-02-29 12:00:00+00`, Postgres `2024-02-29 12:00:00`), so a driver
  hands back an aware datetime where the column is naive. A bare `ts`
  column reads right. `pgwire/values.go` `oidForType` maps every
  `TTimestamp` to timestamptz ("stored instants are UTC"). Only a column
  read carries the "without time zone" refinement, and a derived
  expression loses it, the way `int` columns' width survives a column
  read but not `max(id)` (int8 there, a type-class match difftest
  accepts). Carry the column's timestamp kind through min/max, the value
  functions, CASE/COALESCE and casts, as typecheck does for `TInt`
  widths, and add the lines the 9p corpus left out (it has no timestamp
  aggregate for this reason).
  *N-130 (2026-12-15) found the same root under AT TIME ZONE.* On a
  `timestamp` (without time zone) column or literal, `t at time zone
  'America/New_York'` should read t as New York wall time and give an
  instant (`2024-01-01 00:00` gives `05:00+00` in PG17). bytdb converts it
  as if it were already an instant (`2023-12-31 19:00+00`), and so does
  `timezone(z, t)`. `(ts at time zone z)::text` also renders `+00`, with
  `pg_typeof` timestamptz, where Postgres gives a timestamp. The gotchas
  document one timestamp type, so this is the documented divergence, but
  carrying the column's kind as this item proposes would let AT TIME ZONE
  take Postgres's direction for a `timestamp` column. The common idiom
  `t at time zone 'UTC' at time zone 'X'` gives the right wall time with
  the wrong type. base `08ce005` behaves the same.
  **Needs the user (2026-12-16, `2026-1216-1902-n136-n126-n132-like-escape-encode-jsonb`).** The premise that "a bare
  `ts` column reads right" does not hold. bytdb has no
  without-time-zone kind anywhere. `bytdb.Column` has no flag for it,
  and the parser folds `WITHOUT TIME ZONE` away. A plain
  `ts timestamp` column is described as timestamptz (1184) and renders
  `2024-02-29 12:00:00+00`, where PG17 gives 1114 and
  `2024-02-29 12:00:00` (checked over the wire). So this item asks for
  a second timestamp type, not for carrying an existing refinement.
  That means:
  - a persisted column flag, like `IntBytes` (old descriptors read as
    timestamptz)
  - 1114 on the wire, and rendering without the zone
  - casts between the two kinds
  - AT TIME ZONE reading a naive value as wall time
  - carrying the kind through aggregates, CASE and the value functions

  This changes what drivers return for existing `timestamp` columns
  (naive datetimes instead of aware ones). It contradicts the
  documented one-type design (`docs/features.md`, `docs/gotchas.md`).
  **Question:** add a real `timestamp without time zone` kind along
  those lines? Or keep one timestamp type and move N-124 to Non-goals
  with the gotchas row as its record? The recommendation is the flag,
  because it makes the common `t at time zone 'UTC' at time zone 'X'`
  idiom and naive-datetime drivers behave as on Postgres. But it is a
  visible change for current users.

- **N-120** · raised `2026-1214-1043-neon-np40-desc-cache` · closed
  2026-12-17, `2026-1217-1628-n120-owed-describe-ddl-race`. **Fixed: a one-round-trip Parse/Bind/Describe/Execute no
  longer fails when a DDL races it.** The user asked for the item to be
  done. The first fix the item named was taken in a form that needs no
  buffer surgery. The `Describe 'P'` answer is not written and then
  rewritten. It is held back (`conn.owedDesc`) until the next message:
  - when that is the portal's `Execute`, it describes the shape the
    execution produced, from the stream's or the cursor's header, or
    from the materialized result;
  - any other message (Flush, Sync, Close, another portal's Execute)
    first gets the answer Describe would have given (`describePortal`).

  Nothing is flushed before Sync or Flush, so the client never sees the
  difference. The reply is what Postgres would send had the DDL committed
  before Parse. Only statements the client was never told a shape for
  defer (`prepared.told`: no Describe 'S', no earlier Describe 'P'). The
  same rule lets Bind adopt a new result shape for such a statement, but
  a changed parameter inference is still refused, because Postgres fixes
  parameter types at Parse (`TestBindRefusesChangedParamType` holds).
  A told statement keeps its 0A000, as Postgres answers when the DDL
  lands between round trips. An owed Execute that fails still sends
  RowDescription then the error. Per-column result formats that no
  longer fit the new column count are refused with 0A000.
  The second fix (DDL waits for statements, as Postgres's locks do) was
  not taken: it adds DDL-behind-long-transaction queueing and deadlock
  risk with the single writer, for a low-value item.
  Stress (4 pgx readers of `SELECT * FROM hot WHERE id = $1` against 30
  rounds of 4 DDLs, M1 Pro), failures in about 12k reads per run:

  | pgx mode | base `e976889` | now |
  |---|---|---|
  | exec (one round trip) | 10-14 | 0 in ~52k over 4 runs (one with 8 readers, 60 rounds) |
  | describe-exec (two) | 55-62 | 63, as Postgres |
  | cache statement | not measured | 120 = 30 ADD COLUMNs x 4 readers, as Postgres |
  | simple | not measured | 0 |

  No row ever decoded under a description it did not match. `TestN120*`
  (`pgwire/n120_owed_desc_test.go`) cover the stream, cursor and
  materialized paths, an error after an owed Describe, per-column
  formats, a told statement's refusal, Bind adoption, and the answer
  before Flush, Sync, Close and another portal's Execute. The adoption
  tests fail with the deferral switched off. Wire benchmarks
  (DLWirePointRead, NP48ExtendedRaw, NP48PipelinedRaw) are flat.
  `docs/gotchas.md` and `docs/architecture.md` updated. Original entry:
  **Extended-protocol statements racing a concurrent `ALTER` fail with
  `0A000` 5–7% of the time; Postgres would make the `ALTER` wait.**
  Seen in NP-40's wire check: 4 pgx connections reading `SELECT * FROM
  hot WHERE id = $1` (`QueryExecModeExec`, one round trip) while a fifth
  ran 30 `ALTER TABLE hot ADD COLUMN` (each among 4 create/rename/drop
  DDLs) got 376 `cached plan must not change result type` in 7,048 reads
  (a rerun on the final tree: 484 in 7,080).
  The baseline build (`28251e3`) gives the same 365 in 7,039, so it
  predates NP-40. pgwire's refusal is deliberate (D-16 and NP-30: never
  send rows under a RowDescription they don't match). In Postgres the
  race barely exists, because parse analysis takes `AccessShareLock`,
  and the implicit transaction holds it from Parse to Sync, so `ALTER`
  (`AccessExclusiveLock`) waits for in-flight statements. The rate also
  looks higher than a Parse-to-Execute window alone explains. One
  candidate is the gap between a DDL's commit and its `catalogVer` bump:
  there `TableShared`'s memo still serves the old descriptor to Describe
  while Execute's snapshot has the new one. Investigate before fixing.
  Possible fixes: re-describe and retry once inside Execute when nothing
  has been sent yet, or have DDL wait for statements described under an
  older version. Low value, because it takes a DDL storm under load to
  show, but an online migration under traffic is exactly that.
  **Investigated, and the gap fixed (2026-12-16, `2026-1216-2354-n152-n120-n128-unnamed-subqueries-ddl-memo-gap-index-profile`).** A
  scratch bytdbd tagged each refusal site, and a pgx stress ran: 4 readers
  doing `SELECT * FROM hot WHERE id = $1` in `QueryExecModeExec`, a writer
  doing 30 rounds of 4 DDLs (one an ADD COLUMN on `hot`), M3. Results:
  - About 20% of reads failed (2,300-2,600 of ~11,700). All but a handful
    failed at the stream header check, after `revalidate` had passed, and
    none failed once the DDL stopped.
  - The suspected window is real and long: a DDL took ~2.7 ms in
    `updateDDL`, and its commit is visible to new snapshots before the
    version bump (the WAL sync sits between). Describe and typing got the
    old descriptor from `TableShared`'s memo, while Execute's snapshot
    read the new one.
  - Skipping the memo while a DDL is in flight cut failures to 13.
  The fix: `updateDDL` counts itself in flight (`Engine.ddlInFlight`)
  from start until after its bump. `TableShared` skips the memo then
  (reads a snapshot, memoizes nothing) and re-checks the version after a
  memo hit. The real tree's stress then fails 8 of ~11,700 (0.07%).
  `TestN120TableSharedDuringDDL` commits through `runDDL` without the bump
  and fails on the old code. Single-goroutine point selects are +0.9%
  (two atomic loads per lookup), parallel ones flat.
  **Still open, and the user's call:** the 0.07% left is a DDL committing
  between a statement's Describe and its Execute snapshot. Postgres has no
  such window, because parse analysis holds `AccessShareLock` until Sync.
  The two fixes the item names are a design choice:
  - re-describe and retry inside Execute when the RowDescription is
    still unflushed in the send buffer;
  - make DDL wait for statements described under an older version, which
    is Postgres's lock behaviour, with its DDL-behind-long-transactions
    queueing.
  **Question:** take one of them, or close this at the gap fix (moving
  the residual to Non-goals)?

- **N-149** · raised `2026-1216-1519-neon-np48-50-wire-streaming` · closed
  2026-12-17, `2026-1217-1421-n128-n127-n149-btypedb-readview-cursors`. **Fixed: a row-limited Execute of a plain
  SELECT runs as a cursor.** The user took it together with N-127's
  btypedb release (2026-12-17). `sql.Cursor` (`Session.OpenCursor`)
  runs the shape that streams (`DB.streamable`, and not FOR UPDATE)
  through the NP-49 row sink as an `iter.Pull2` coroutine. Each Execute
  resumes the scan for its page and leaves it suspended inside the
  sink's Row.
  - It reads a view of the block's transaction (`Txn.ReadView`) taken
    at the first Execute, or a snapshot in autocommit, through the new
    `DB.rtx` read override. `DB.tx` still names the block, for
    `txid_current` and the like.
  - `statement_timeout` and CancelRequest apply per Execute (the
    query's context delegates to the current one).
  - An error fails the block it opened in.

  pgwire keeps the cursor on the portal (`portal.cur`). Every path that
  drops a portal closes it: Close, rebinding the unnamed one, `ready`
  at a transaction's end, `finishPortal`, and connection teardown.
  Other statements materialize as before. The item's case now answers
  `D D s D E(22012)`, as Postgres does (it was `E(22012)` alone).
  `TestN149*` (race-clean) cover it in a block and in an autocommit
  pipeline, the snapshot against the block's later inserts, deletes
  and updates, the per-Execute timeout, and closing mid-scan.
  Paging 100k rows 1000 at a time costs 58 ms against 54 ms
  materialized (a coroutine switch per row), and the server no longer
  holds the result. `docs/gotchas.md` and `docs/architecture.md`
  updated. Original entry:
  **A suspended portal that fails mid-scan sends no rows before the
  error.** `Execute` with maxRows 2 on `select id, 100 / a from t where
  id >= 147` (division by zero at 150): Postgres sends 2 DataRows,
  PortalSuspended, the next row, then the ErrorResponse; bytdb sends
  the ErrorResponse alone, because an `Execute` with a row limit still
  materializes the whole result first (NP-49 streams only `Execute`
  without one). Same on `18b8b33`. Found by NP-48..50's wire check.
  Fix: let a suspended portal hold an open stream (a cursor over the
  join) instead of `pt.rows`, which would also drop the result's memory
  for JDBC-style fetch sizes. The open snapshot then lives as long as
  the portal.
  **Needs the user (2026-12-16, `2026-1216-2341-n122-n123-n149-sparse-ids-lent-combos-portal-question`): it waits on N-127's question.**
  The clients that page through Execute row limits do it inside a
  transaction block: PG JDBC uses a fetch size only with autocommit off,
  and psycopg named cursors and asyncpg cursors need a transaction too.
  Inside a block, a SELECT reads through the block's own write transaction
  (`DB.read` uses `d.tx`). A suspended stream would therefore keep a B-tree
  walk open on a transaction that the block's next statements write
  through, between Executes, and nothing makes that safe. Postgres gives a
  cursor the snapshot from when it opened (the transaction's earlier
  writes included, later ones not). That is N-127's proposed `Tx.ReadView`
  in btypedb: a read-only COW view of the writer's state. With it, the
  portal would stream on a view taken at its first Execute, through a pull
  adapter over `Session.ExecStmtStream` (`iter.Pull`: a coroutine
  handoff, so the session is never touched from two goroutines). Without
  it, streaming could only cover autocommit, where no paging client
  works. **Question:** is this item taken with N-127 (the btypedb release
  for `Tx.ReadView`), or moved to Roadmap until then?

- **N-127** · raised `2026-1214-2319-neon-np44-planner-joins` · closed
  2026-12-17, `2026-1217-1421-n128-n127-n149-btypedb-readview-cursors`. **Fixed, through btypedb v0.12.0's
  `Tx.ReadView`.** The user chose the btypedb release (2026-12-17). A
  DML statement's per-row clauses now read a view of the transaction
  taken before the statement's first write: DO UPDATE's SET and WHERE,
  RETURNING (INSERT, UPDATE, DELETE, and the FROM / USING forms), and
  VALUES rows (a later row's subquery saw the earlier rows' inserts too).
  - `Txn.ReadView` wraps btypedb's view. Row writes fail, and
    nextval/setval/identity restarts go to the transaction the view came
    from. Under SERIALIZABLE, btypedb records the view's reads on that
    transaction.
  - `sql/stmtview.go` takes one view per statement, and only for a clause
    that has a subquery. An open view makes each write copy the B-tree
    path it shares, like a savepoint, so a plain INSERT pays nothing.
  - The memos of those clauses are no longer `writesBetween`, so NP-44's
    kept hash tables apply there again. The answers match a build per
    run (`TestNP44NoKeptTablesAcrossWrites` now asserts Postgres's
    answers).

  Checked against PG17 with the new `9x_statement_snapshot.sql` (the
  item's case gives 2, as Postgres does, where bytdb gave 3), and the
  whole corpus passes. `TestN127*` cover blocks, nextval beside a
  subquery, the serializable read set, and the engine API, with hash
  tables both kept and rebuilt. `docs/features.md` (RETURNING) says so.
  Original entry:
  **Subqueries in ON CONFLICT DO UPDATE and RETURNING see the statement's
  own earlier writes; Postgres's don't.** `insert into t values (1, ...),
  (3, ...), (2, ...) on conflict (id) do update set v = (select count(*)
  from u join t t2 on t2.k = u.k where u.id = excluded.id)`, with rows 1
  and 2 already present: bytdb counts row 3 (inserted between the two
  conflicts) for row 2's update, giving 3 where PG17 gives 2. Postgres
  runs every subquery of the statement under its snapshot, which excludes
  the statement's own writes. bytdb evaluates DO UPDATE per conflicting
  row and RETURNING per affected row, each after the rows before it were
  written. The uncorrelated subquery memo already freezes at its first
  run (so it sees the writes before that run only), and NP-44 keeps no
  hash table under these statements (`subMemo.writesBetween`) so as not
  to change their answers. A fix would run these subqueries against a
  snapshot taken at statement start (btypedb's shared read snapshots,
  N-046), as UPDATE's pass 1 does by evaluating before writing (D-29).
  **Needs the user (2026-12-16, `2026-1216-1814-n138-n146-n133-returning-getwith-tochar`):** btypedb has no way to read
  a write transaction's state as of an earlier point. `Savepoint` copies
  that state in O(1), but only `RollbackTo` can use the copy, and N-046's
  snapshots are read transactions over the committed head, which would
  miss the transaction's earlier statements. The fix would add
  `Tx.ReadView()` to btypedb: a read-only `Tx` over a COW copy of the
  writer's current state, released by Rollback, built the way `Savepoint`
  copies its state. bytdb would add a matching `Txn` (the same catalog,
  reads forwarded to the parent's read set under SERIALIZABLE), and DO
  UPDATE and RETURNING would evaluate with it. bytdb's go.mod pins
  btypedb v0.11.1 and CI builds without the sibling checkout, so this
  only lands after a btypedb release. **Question: add `Tx.ReadView` to
  btypedb and cut a btypedb release (v0.11.2) for it?** Or rewrite the
  upsert as two passes in bytdb alone: find every conflict, evaluate DO
  UPDATE and RETURNING, then write. That is larger, and riskier for
  ON CONFLICT's per-row semantics.

- **N-128** · raised `2026-1214-2319-neon-np44-planner-joins` · closed
  2026-12-17, `2026-1217-1421-n128-n127-n149-btypedb-readview-cursors`. **Done through btypedb v0.12.0.** On
  2026-12-17 the user chose to release a new btypedb version, covering
  N-127, N-128 and N-149 together. An index scan now fetches each row
  with no allocation of its own:
  - btypedb's `Get` reads the clock only for a key that has a deadline.
    In-order `Tx.Get` over 100k keys went from 162 to 135 ns.
  - btypedb's `GetBytes` reads with a borrowed `[]byte` key, and
    `Tx.TracksReads` says when a key must be owned instead (`MarkRead`
    keeps it until Commit). bytdb's `getMarked` uses both.
    `rowFromIndexEntry` builds the row key in a buffer the scan reuses,
    and decodes the pk from that buffer (`decodeRowPKInto`). It makes a
    string only under SERIALIZABLE.
  - A stack buffer would not have worked. btype's search runs through a
    function value, so any key passed to it escapes, and the buffer
    moved to the heap once per entry. One heap buffer per scan costs
    nothing per entry.

  `BenchmarkDLIndexScan` (M1 Pro, against v0.11.1), on all four
  indexes: time -16.8%, allocations 39.7k to 29.7k, bytes -25%.
  `TestNP37IndexEntryAllocs` now requires no allocation beyond the
  row's own. The third lever, batched gets in key order for long ranges,
  is N-153: it changes the scan's output order, so it needs a consumer
  that doesn't care, and its btypedb API should be shaped by that
  consumer. The release is v0.12.0, not the v0.11.2 that N-127 named:
  it adds API, as v0.10.0 and v0.11.0 did. Original entry:
  **A secondary-index scan costs about 4.6x a full scan per row.**
  Measured for NP-44: 100k rows, 99% in the scanned group, `count(*)`:
  index 22 ms and 99k allocations, full scan 4.7 ms and 1.1k. Each entry
  becomes a row-key string (`rowFromIndexEntry`, `index.go:571`, one
  allocation) and a B-tree `Get`, and the serializable read mark takes
  the same string. A non-selective value equality on an indexed column
  (`status = 'active'` where most rows are active) pays this today, and
  it is why NP-44 pushes IS NULL only beside another condition. Look at
  a `[]byte` get in btypedb (no string), skipping the mark outside
  serializable mode, and fetching rows in key order (sorted pk batches)
  for long index ranges.
  **Profiled (2026-12-16, `2026-1216-2354-n152-n120-n128-unnamed-subqueries-ddl-memo-gap-index-profile`), and the big parts are in btypedb.**
  `BenchmarkDLIndexScan/by_k` (M3): 2.5 ms, 39.7k allocs for 40k entries.
  `rowFromIndexEntry` is 55% of CPU. Within it:
  - btypedb's `Tx.Get`: 63%. Of that, the B-tree search
    (`dbState.get`, `strSearch`/`cmpbody`) is 1.13 s, and a `time.Now()`
    on every `Get`, for its TTL check, is 0.39 s: about 9% of all CPU.
  - `decodeRowInto`: 28%.
  - The row-key string (`slicebytetostring`): 4%, plus its share of GC.
  - `markRead`: under 1% (btypedb records nothing unless `TrackReads`).
  So the item's bytdb-only part, a reused key buffer read through an
  unsafe string outside serializable mode (btypedb has no
  `TracksReads()` accessor, so bytdb would plumb its own flag), buys about
  4-5%. The larger levers need btypedb changes:
  - skip `time.Now()` in `Get` while the tx has no TTL entries;
  - a `[]byte`-keyed get;
  - batched gets in key order, for long ranges.
  They reach bytdb only through a btypedb release, the same question as
  N-127's `Tx.ReadView`. **Question:** bundle these btypedb changes into
  that release, or keep N-128 low and do only the bytdb-side key buffer?

- **N-152** · raised `2026-1216-2256-n110-n113-n115-lateral-subquery-names-bc-dates` · closed
  2026-12-16, `2026-1216-2354-n152-n120-n128-unnamed-subqueries-ddl-memo-gap-index-profile`. **Fixed: a subquery in FROM may go without an
  alias, as since Postgres 16.** `tableRef` and `lateralRef` no longer
  refuse it. The item keeps its synthetic name (`*derived*N`, and now
  `*lateral*N` for every LATERAL item, so two unnamed ones do not
  collide), which no qualifier can spell, so it is read through
  unqualified names only. Postgres's `unnamed_subquery` cannot be named
  either. EXPLAIN shows `Subquery Scan on unnamed_subquery` for an unnamed
  lateral item. Checked against PG17 (13 shapes side by side; only the
  qualifier-error wording differs, bytdb's existing message), by the
  updated `TestDerivedTables` and `TestN110*`, and by three lines added to
  `9u_lateral_subqueries.sql`. `docs/features.md` updated. Original entry:
  **A subquery in FROM needs an alias here; Postgres 16 and later don't.**
  `select * from (select 1 a)` and `select * from t, lateral (select 1
  b)` are refused with `subquery in FROM must have an alias` (the wording
  Postgres used before 16); PG17 runs both. Its unaliased subquery can't
  be named by a qualifier (`unnamed_subquery.a` fails there too), so it
  only needs a name no identifier can take. `parser.tableRef` and
  `parser.lateralRef` raise the refusal. Give the item a synthetic
  name instead. `docs/features.md` ("the alias is mandatory, as in
  Postgres") then needs rewording. Found by N-110's PG17 comparison.

- **N-123** · raised `2026-1214-1504-neon-np42-hash-keys` · closed
  2026-12-16, `2026-1216-2341-n122-n123-n149-sparse-ids-lent-combos-portal-question`. **Fixed: a step's combined rows are built in
  one reused slice per step and run (`joinRun.comboFor`), flagged lent
  like a scan row.** A consumer that only reads (`runJoinLent`) takes it
  as is. One that keeps rows gets a copy at the yield, so it now pays per
  row the WHERE keeps rather than per match. The item's checklist holds:
  - a later step copies the combination;
  - `rowPlan` and `subPrep.bind` copy values out of it;
  - LEFT JOIN NULL extension builds a fresh slice;
  - lateral functions and subqueries read it only while they run;
  - the slice is overwritten only after `rec` for the previous match has
    returned.
  The scan-scratch and combo slot arrays are one allocation (`slots`),
  so a correlated subquery's join, run per outer row, costs nothing
  extra. `lendRows=false` restores fresh combinations, so
  `TestNP39LendingDoesNotChangeAnswers` compares old and new; it gained
  8 multi-step join queries. A not-lent mutant breaks 14 of its
  statements. Measured on the M3 against `7bf7184` (n=6-8):
  - `DLHashJoin`: 227.4k -> 127.4k allocs (-44%), -81% bytes, -20% time
    (`DLHashJoinBuildLeft` the same);
  - `DLIndexNLJoin`: 395k -> 295k (-25%), -5.7%;
  - `DLExprJoinQualified`: -17%, -5.1%;
  - `DLHashJoinNumericKey`: -17%, -4%;
  - `DLCatalogColumns200`: -3.8% time;
  - `DLCatalogAttributes200`: +2 of 189 allocs, time flat;
  - the rest flat.
  The PG17 corpus passes. Original entry:
  **Every matching join combination is a fresh slice, even for a
  consumer that only reads it.** `stepNext` copies the outer row and
  the inner row into a new `[]any` for each match past the first table.
  NP-39 made a scan's own rows lent, but a combined row is always
  fresh, so `runJoinLent`'s consumers (aggregates, subqueries) pay one
  allocation per match. After NP-42 that is 100k of `DLHashJoin`'s
  227.4k allocations and most of its 16.9 MiB, and the same in
  `DLIndexNLJoin`. A per-step scratch slice, flagged lent like a scan
  row (rec copies it at the yield for a consumer that keeps rows), would
  remove it. Check that nothing below a step keeps `partial`: a later
  step's combination copies it, `rowPlan` reads values out of it, LEFT
  JOIN null-extension copies it, and a lateral function reads it while
  it runs.

- **N-122** · raised `2026-1214-1415-neon-np41-algo-ddl-wins` · closed
  2026-12-16, `2026-1216-2341-n122-n123-n149-sparse-ids-lent-combos-portal-question`. **Fixed: past the 4096 ID cap, a wide table's
  column IDs go in a map** (`TableDesc.ordBySparseID`, sized by the column
  count, built by `buildOrdByID`, dropped by `clone`). `colOrdinalByID`
  tries the direct table, then the map, then the scan. A narrow table
  (8 columns or fewer, `nameIndexMin`) keeps the scan, the fastest lookup
  at that size. The cap still keeps a corrupt descriptor's absurd ID from
  sizing a direct table. `BenchmarkN122DecodeHighIDs` (M3), decoding one
  row past the cap:
  - 40 columns: 480 ns by scan, 352 ns by map (-27%);
  - 200 columns: 7.5 us by scan, 1.9 us by map (-75%);
  - direct table, for reference: 246 ns and 1.2 us.
  `TestN122SparseColumnIDs` covers the three tiers, dropped IDs, clone,
  and a row decoded through the map. Original entry:
  **Past column ID 4096 a table decodes rows with a linear column
  scan.** `buildOrdByID` caps its direct ID -> ordinal table at ID 4096
  to guard against a corrupt descriptor. NP-41 kept the name index
  (`ordByName`) past the cap, but `colOrdinalByID`, which `decodeRowInto`
  calls for every stored value, falls back to scanning the columns. IDs
  only grow (`NextColID`), so a table reaches the cap legitimately after
  about 4,000 ADD/DROP COLUMN cycles, and row decoding then costs
  O(columns) per value. A sparse fallback (a map, or a cap relative to
  the column count) would fix it. Nobody has hit it.

- **N-121** · raised `2026-1214-1415-neon-np41-algo-ddl-wins` · closed
  2026-12-16, `2026-1216-2324-n117-n119-n121-level-masks-tableshared-seqkeys`. **Fixed: `sqlSeqKey` (and `viewKey`, which had
  the same shape) build in a stack buffer through the new `nameKey`,
  as NP-40's `descKey` does.** `TestNameKeyMatchesEncode` pins the bytes
  against `mustEncode`, NULs and over-long names included. The profile
  then showed allocSeqObj's other allocation: `defer a.mu.Unlock()`
  inside its retry loop could not be open-coded, so it heap-allocated a
  record per draw. The locked draw is now its own method (`drawSeqObj`),
  with the same lock scope. `BenchmarkDLNextValOCC` (M3, n=6): 120.4 ->
  38.1 ns (-68%), 6 -> 1 allocs (the key string), 116 -> 28 B.
  Serialized-mode `Txn.NextVal` reads and writes through the same key.
  The sequence tests pass under `-race`. Original entry:
  **`sqlSeqKey` builds every sequence key through the variadic encoder.**
  After NP-41 took the empty WriteTxn off `Engine.NextVal` under
  concurrent writes (13 -> 6 allocs, 324 -> 122 ns), its profile is all
  key building: `sqlSeqKey` -> `mustEncode` -> `tuple.Append` (4 of the
  6 allocations: boxing, slice growth, the string) and `allocSeqObj` (2).
  SQL `nextval()` pays the same through `Txn.NextVal`. NP-40's `descKey`
  fix applies: a stack buffer, `appendIndexPrefix` and
  `tuple.AppendString`, one allocation for the string. Or cache the key on
  the allocator. Measure with `BenchmarkDLNextValOCC`.

- **N-117** · raised `2026-1214-0917-n116-np38-measured` · closed
  2026-12-16, `2026-1216-2324-n117-n119-n121-level-masks-tableshared-seqkeys`. **Fixed: column references resolve by level and
  qualifier, as evaluation resolves them.** `colUse` (`sql/colneed.go`)
  replaces the name-only walk. Each reference binds at the innermost query
  level that claims it: by qualifier when it has one, by column when bare
  (`exEnv.lookupIn`'s rule). Only one that can land on the statement's own
  FROM marks a step, and only the step its qualifier names. That goes
  further than the item asked: a bare `id` inside `IN (SELECT id FROM
  cust)` binds to cust and no longer decodes `orders.id`. Doubt marks
  every time:
  - unknown shapes claim nothing;
  - FROM-function arguments and LATERAL bodies skip their own level (a
    non-lateral function sees only outer levels);
  - WITH bodies count as nested;
  - unclaimed names and stars keep marking.
  The analysis lives in `fromPlan.use`, and its shape lookup
  (`DB.shapeLookup`) is made only when a nested level needs it, so plans
  that never ask for a mask pay nothing. Measured on the M3 (8 alternated
  rounds against `14b146d`):
  - `DLIndexNLJoin`: 694.7k -> 395.0k allocs (-43%), -8.5% time;
  - `DLInSubquery`: 199.6k -> 99.9k (-50%), -9.9%;
  - `DLExprJoinQualified`: -33.5% allocs, -7.1%;
  - point selects 40 allocs as before (+64 B, the larger plan);
  - `DLViewPointSelect` +1.0% time;
  - everything else flat.
  `TestColumnMasksDoNotChangeAnswers` gained 19 collision queries
  (self-joins, aliases that shadow table names, correlated outer names,
  a function argument named like an inner column, lateral, union arms,
  windows, USING, a CTE) and mask assertions (`masksOf`). Two mutants
  (function arguments at their own level; no marking on the top) are
  caught. The whole PG17 corpus passes. Original entry:
  **Column masks match names whatever their qualifier, so a join on
  `x.id` decodes every scanned table's `id`.** `nameSet.selectNames`
  (`sql/colneed.go`) collects bare column names from the whole
  statement, so `c.id = o.cust` marks `orders.id` needed as well as
  `cust.id`. N-116's measurement showed the cost: `BenchmarkDLInSubquery`
  (`... FROM orders WHERE cust IN (SELECT id FROM cust ...)`) kept all
  of its 501.1k allocations under NP-38's key masking, and
  `BenchmarkDLIndexNLJoin` (`... JOIN cust c ON c.id = o.cust`) still
  boxes each of 100k `orders.id` values it never reads. Confirmed with a
  throwaway probe: the same two queries against a copy of `cust` whose
  key is `k` (so nothing names `id`) allocate 99.7k less each (501.1k ->
  401.4k, 894.8k -> 795.0k). Fix: record a qualified reference against its
  qualifier, and let a bare name (or one whose qualifier is not a FROM
  item of this level, such as a correlated subquery's outer reference)
  keep marking every table, as now. Keep the walk's rule that anything
  it does not understand turns the mask off, and extend
  `TestColumnMasksDoNotChangeAnswers` with qualified-name collisions
  (self-joins, aliases that shadow table names, correlated subqueries
  reading an outer `t.id`). Not part of the neon plan, but it moves the
  plan's IndexNLJoin target (40–60% fewer allocs).

- **N-115** · raised `2026-1213-2241-neon-phase4-hardening` · closed
  2026-12-16, `2026-1216-2256-n110-n113-n115-lateral-subquery-names-bc-dates`. **Fixed in both directions.** Output:
  `AppendTimestamp` and `AppendDate` (every text path goes through them:
  casts, the wire's text format, the CLI, defaults, `.dump`) print a year
  at or before astronomical 0 as Postgres does, counting back from 1 BC
  with ` BC` after the zone (`0050-01-01 12:00:00+00 BC`). Input:
  `ParseTimestamp` and `ParseDate` take a trailing `BC`/`AD` word in any
  case (`splitEra`), also right after a digit or before a zone name. A BC
  year is parsed as the year in 1200..1599 congruent to it mod 400
  (`bcYearText`), so Go validates leap days by the BC calendar (1 BC and
  5 BC are leap years). The value then moves back by whole 400-year
  cycles, and a zone name reads local mean time, as Postgres does for BC.
  As in Postgres, year 0000 is refused (22008), and so is anything before
  4714-11-24 BC (`date/timestamp out of range`, 22008). Also BC-aware now:
  `date_trunc` century and millennium (`timestamp_trunc`'s formulas; Go's
  division gave 0001 AD), and `make_date` with a negative year (-50 is
  50 BC; year 0 refused, its error now 22008 on the wire). extract and
  to_char already handled BC. Checked by `TestN115BCText` and
  `TestN115BCRefusals`, both round-trip fuzz targets from 4714 BC
  (`FuzzDateRoundTrip` is new; 30 s each, about 1.8M executions), and a new
  `9w_bc_dates.sql` passing against PG17 with the whole corpus.
  **Release notes:** BC values print differently (were `-0049-01-01`),
  and `'0000-...'` input is now refused. Original entry:
  **BC timestamps print as negative years.** `('0001-01-01'::timestamp -
  interval '50 years')::text` is `-0049-01-01 00:00:00+00` here, where
  Postgres prints `0050-01-01 00:00:00 BC`; dates likewise. NP-36 fixed
  `to_char`'s YYYY/YY for BC years (it prints `0050 50`, as Postgres
  does), but the timestamp and date output functions
  (`bytdb.AppendTimestamp` / `AppendDate` and the text casts) still use
  Go's astronomical year. Input has the matching gap: `'0050-01-01
  BC'::timestamp` is refused as invalid syntax. Fix both directions
  together, so a BC value round-trips through its text form (a dump
  and restore, the wire's text format).

- **N-113** · raised `2026-1213-1429-neon-phase3-correctness` · closed
  2026-12-16, `2026-1216-2256-n110-n113-n115-lateral-subquery-names-bc-dates`. **Fixed: the typing pass refuses a name in a
  subquery that resolves nowhere, before any row.** `typer.subNameErr`
  resolves each column reference inside an expression subquery, a LATERAL
  body or a derived table inside a subquery the way evaluation does
  (innermost first, the scope that claims the name deciding). It checks
  against the scope chain the pass already holds, at all five resolution
  points: ExCol, plain select items, Pred leaves and both aggregate-column
  forms. `typePending` now raises such an error for a deferred derived
  table instead of leaving it unknown. The error is `scope.resolve`'s own,
  so the wording and SQLSTATE (42703, 42702) are the executor's, and it
  comes from Exec, Prepare and Describe alike. One deliberate exception:
  while a system catalog is in the chain, the check stays silent, because
  client tools send catalog queries whose unused branches name catalog
  columns bytdb lacks (`docs/features.md` says so). Checked by
  `TestN113*` (17 refusals with empty data, each also through Describe;
  18 shapes that must still run), a new `9v_subquery_name_errors.sql`
  (codes match PG17, and the whole corpus still passes), psql over the
  wire, and pgx in all four modes. Original entry:
  **A subquery's name errors only surface when a row is evaluated.**
  `select (select nosuch from e) from t` returns NULL when `e` is empty
  (and the same for an ambiguous column, now that NP-21 stops it
  resolving outward); Postgres refuses both at parse/analysis. The
  subquery bodies are prepared lazily per run, so nothing resolves them
  when no row reaches them. Fix: resolve each subquery's references
  against its scope when the enclosing statement is typed or prepared,
  so the error comes at statement start whatever the data.

- **N-110** · raised `2026-1209-1305-n081-server-version-17` · closed
  2026-12-16, `2026-1216-2256-n110-n113-n115-lateral-subquery-names-bc-dates`. **Fixed: `LATERAL` subqueries,
  `pg_partition_tree`, `pg_am.amhandler` and `pg_parameter_acl`.** `\dP+`
  failed because bytdb had no explicit `LATERAL` at all: only the implicit
  one for functions (N-083). A `LATERAL (query) alias [(cols)]` item now
  parses (`parser.lateralRef`) into a function item whose one argument is
  the subquery (`FromItem.Lateral`). It is typed with the items to its left
  in scope (`typeLateralSub`, `lateralShape`) and run per combined row
  through `runSubSelect` (`fromFuncScan.lateralRows`). Every walker over
  function arguments (parameters, column masks, view dependencies,
  correlation) reaches the body through its `*ExSub` case. It works in
  comma, CROSS, INNER and LEFT joins, in `UPDATE ... FROM` and `DELETE ...
  USING` (the body never sees the target, as in Postgres), nested, and
  inside subqueries and views. `LATERAL f(...)` is the existing implicit
  lateral, and a table named `lateral` still works. `pg_partition_tree`
  is a composite function that is always empty (bytdb has no partitions,
  and Postgres returns no rows for a plain relation). `pg_am` gained
  `amhandler` as text (`bthandler`, `heap_tableam_handler`; the handlers
  have no pg_proc rows, so an oid could not print as their names), and
  pg_description gained Postgres's two access-method descriptions. The
  empty `pg_parameter_acl` catalog is added. psql 17 runs all three
  commands over the wire; `\dA+` matches PG17's rows for btree and heap.
  Checked by `TestN110*` (`sql/lateral_test.go`), the three queries added
  to `psql17_catalog_lists.sql`, and a new `9u_lateral_subqueries.sql`
  passing against PG17 along with the rest of the corpus.
  `docs/features.md` has a LATERAL entry under Joins. Original entry:
  **psql 17's `\dP+`, `\dA+` and `\dconfig+` fail against bytdbd.** Found
  by the N-081 sweep (100 meta-commands, psql 17.11 and 16.15), the same at
  advertised version 16 and 17. `\dP+` is a syntax error (`want ')', got
  'pg_catalog'`) at `LATERAL (SELECT pg_catalog.pg_size_pretty(sum(CASE
  WHEN ppt.isleaf AND ppt.level = 1 THEN pg_catalog.pg_table_size(ppt.relid)
  ELSE 0 END)) AS dps, ... FROM pg_catalog.pg_partition_tree(c.oid) ppt) s`,
  comma-joined after two LEFT JOINs; not yet narrowed to which construct
  fails, and `pg_partition_tree` may be missing too. `\dA+` reads
  `pg_am.amhandler` (regproc in Postgres), which bytdb's pg_am lacks.
  `\dconfig+` LEFT JOINs `pg_catalog.pg_parameter_acl`, which does not
  exist (an empty catalog would do, `paracl` as text[] like the other
  ACLs). Get each query with `psql -E` against a scratch bytdbd and add it
  to `sql/testdata/psql17_catalog_lists.sql`.

- **N-148** · raised `2026-1215-1908-neon-np47-streaming-fk` · closed
  2026-12-16, `2026-1216-1959-n145-n151-n148-empty-setop-tz-case-fk-order`. **Documented, not matched.** Matching would mean
  reproducing Postgres's per-row, name-ordered RI trigger interleaving for
  this one shape. bytdb's answer doesn't depend on the order the
  constraints were created and equals Postgres's for the other order, so I
  kept it. A `docs/gotchas.md` row explains the difference and advises
  giving both keys the same action. Re-checked against PG17: with the NO
  ACTION key created first PG fails with 23503 and bytdb succeeds; the
  other order succeeds in both. Original entry:
  **Two foreign keys from one child to one parent with different ON
  DELETE actions: Postgres's answer depends on their creation order.**
  `wc (pid references wp(id), pcode references wp(code) on delete
  cascade)`: deleting a referenced `wp` row succeeds in bytdb (the
  cascade removes the child, then the NO ACTION check at end of
  statement finds nothing) but fails in Postgres with 23503. Postgres
  fires its RI triggers by name, so by creation order, and the NO ACTION
  trigger here was created before the cascade's, so it fires while the
  child still exists. Created the other way round, Postgres succeeds as
  bytdb does. Found by NP-47's wire check; on `fe8c437` too.
  `docs/gotchas.md` could say so, or bytdb could order its checks by
  creation order to match.

- **N-151** · raised `2026-1216-1844-n134-n135-n129-regex-classes-zones` · closed
  2026-12-16, `2026-1216-1959-n145-n151-n148-empty-setop-tz-case-fk-order`. **Fixed.** When `time.LoadLocation` misses,
  `tz.Load` now falls back to `foldZone` (`internal/tz/fold.go`). It
  searches Go's own tzdata sources in Go's order (`$ZONEINFO`, the
  platform directories, GOROOT's zoneinfo.zip) ignoring case: directories
  one path component at a time with an exact match first, as Postgres's
  `scan_directory_ci` does, and the zip by its member names. It then loads
  the file found under its canonical spelling. It refuses absolute, `..`
  and backslash names, and caches directory listings and zip names.
  Checked with `TestN151FoldedZoneNames` (test-owned directory and zip
  sources, so the case-sensitive path runs on every OS), in a Linux
  container (Go refuses `america/new_york` there and `Load` resolves it,
  offset -4h in July), and a corpus line against PG17. The gotchas row now
  covers backward names only. Original entry:
  **tzdata zone names are case-sensitive on Linux.** Postgres's
  `pg_tzset` finds a tzdata file case-insensitively, so `AT TIME ZONE
  'america/new_york'` works there. bytdb resolves names through Go's
  `time.LoadLocation` (`internal/tz` `Load`), which matches case as the
  file system does. That means refused on Linux and accepted on macOS's
  case-insensitive APFS. `docs/gotchas.md` documents it. A fix would build a
  lower-case index of zone names once, on the first miss, from the same
  sources Go reads (`$ZONEINFO`, `/usr/share/zoneinfo`, Go's
  `zoneinfo.zip`), and retry with the canonical spelling. Found by
  N-135's PG17 probe.

- **N-145** · raised `2026-1215-1908-neon-np47-streaming-fk` · closed
  2026-12-16, `2026-1216-1959-n145-n151-n148-empty-setop-tz-case-fk-order`. **Fixed.** The cause was not scoping. A set
  operation that keeps nothing (an empty INTERSECT or EXCEPT) returns nil
  rows, and a vtab holding nil rows reads as a stored table, so the scan
  planned a point get against the engine, which has no such relation. The
  arm's WHERE only mattered because it emptied the result. The same
  failure hit user CTEs and views over an empty set operation. Now
  `materialized` (`sql/sql.go`) builds every CTE, view and
  deferred-subquery vtab with a non-nil row slice.
  `TestNP47UnionAllMatchesWholeArms` no longer skips the shape. Checked
  with `TestN145EmptySetOpTables` and lines in `9t_executor_streaming.sql`
  against PG17. Original entry:
  **A set operation nested in a UNION chain sometimes can't find its
  derived arm.** `select a from se union all select a from sd where id < 0
  intersect all select count(*) from sd` fails with `relation
  "*derived*1" does not exist` (on `fe8c437` too, so older than NP-47).
  Other shapes: `select a from sd union all select null::int intersect all
  (select 2 limit 1)`, and the same INTERSECT chain as a derived table in
  FROM. Postgres runs all of them. Some neighbours work: `select 1 union
  all select 2 intersect all select 2`, and the chain without the arm's
  WHERE. The parser wraps such a chain as a synthetic CTE (`asArm`,
  `wrapDerived`); `subDepth` is restored correctly, so the CTE is probably
  lost or registered under the wrong scope somewhere else. Since NP-47 a
  UNION ALL under a LIMIT that is met before such an arm returns rows
  without running it. `TestNP47UnionAllMatchesWholeArms` skips the shape
  for now.

- **N-150** · raised `2026-1216-1519-neon-np48-50-wire-streaming` · closed
  2026-12-16, `2026-1216-1937-n139-n137-n150-array-order-uescape-zero-col`. **Fixed.** The parser accepts an empty select
  list after SELECT [ALL] (`emptyTargetList`), but not after DISTINCT or a
  trailing comma, which are 42601 as in PG. One token of lookahead keeps
  bytdb's unquoted keyword columns working (`select order from t`, `select
  offset, id from t`). The wire layer was not ready after all: it sent a
  bare CommandComplete, which clients read as no rows. Now Describe
  answers a query with a zero-field RowDescription (not NoData), and each
  row goes out as an empty DataRow, via the new `Stmt.ReturnsRows`;
  `wireStream.silent` is gone. Checked with `TestN150ZeroColumnSelect`,
  `TestN150ZeroColumnWire` (all four pgx modes), psql (`--` and `(3 rows)`
  as in PG), and corpus lines in `30_lexer_parser.sql` against PG17.
  Original entry:
  **`SELECT FROM t` (a zero-column select) is a syntax error.** bytdb
  reads `from` as a column (42703 `column "from" does not exist`);
  Postgres returns one empty row per table row (`SELECT 3`). The wire
  layer already handles a zero-column result (`wireStream.silent`), so
  only the parser and planner need it. Rarely written by hand; some
  `EXISTS`-style generators and `SELECT FROM ... WHERE` probes emit it.
  Same on `18b8b33`. Found by NP-48..50's wire check.

- **N-137** · raised `2026-1215-1407-n130-np45-pg17-checks` · closed
  2026-12-16, `2026-1216-1937-n139-n137-n150-array-order-uescape-zero-col`. **Fixed.** The lexer now reads `U&'…'` strings
  and `U&"…"` identifiers (`sql/lex_unicode.go`), only at a token's start
  as in Postgres. It handles `\XXXX` and `\+XXXXXX` escapes, surrogate
  pairs, a doubled escape character, and an optional `UESCAPE` clause
  after whitespace or comments, whose operand may be a plain or E string.
  String continuation is joined before the escapes are read. The checks,
  messages and their order port `str_udeescape` and `check_uescapechar`,
  and every error is 42601 with Postgres's hint. The plain-string
  continuation loop moved into a shared `joinContinuations`. Checked with
  `TestN137UnicodeLiterals`, 32 probes against PG17 (values and messages),
  psql over the wire (42601, caret, HINT), and a block in
  `30_lexer_parser.sql`. Original entry:
  **`U&'...'` Unicode-escape string literals don't lex.** `select
  U&'d\0061t\+000061'` is 42703 here, read as a column `U`; PG17 gives
  `data`. `UESCAPE` and `U&"..."` identifiers are missing too. They are
  rare in application SQL, but some SQL generators emit them for
  non-ASCII text. Found by N-130.

- **N-139** · raised `2026-1215-1407-n130-np45-pg17-checks` · closed
  2026-12-16, `2026-1216-1937-n139-n137-n150-array-order-uescape-zero-col`. **Fixed.** text[] values still ride as their
  literal text, so ordering is chosen from the static type, with one
  comparator: `textArrayKey` (`sql/array_order.go`), an order-preserving
  key that encodes array_cmp. It covers:
  - the ordering operators: the typer wraps both sides of a text[]
    `< <= > >=` in `array_key~text`, and a WHERE leaf becomes a `Cond`,
    so it cannot push into an index range in text order;
  - `sortKey.arr` / `aggSortKey.arr` for plain, top-N, DISTINCT, set-op,
    grouped, window and in-aggregate sorts; `orderedScan` refuses a
    text[] key;
  - `accum.arr` for min/max, plain and over a sliding window;
  - `greatest~arr` / `least~arr`.

  Equality is unchanged. EXPLAIN shows the operand, not the wrapper.
  Checked by `TestN139KeyMatchesArrayCmp` (20k random pairs against a
  direct array_cmp), `TestN139Queries`, and a new `94_array_order.sql`
  against PG17. features.md has an ordering paragraph; the gotchas
  non-text-arrays row now notes `ARRAY[10] > ARRAY[9]` is false here.
  Original entry:
  **text[] values compare as their text form.** `array['a b'] <
  array['a']` is true here and false in Postgres, which compares element
  by element, so `{a}` sorts before `{"a b"}` because "a" is a prefix of
  "a b". `max()` and ORDER BY over a text[] follow the same wrong order:
  - here: `{"a b"}`, `{"i "}`, `{ac}`, `{a}`;
  - PG17: `{a}`, `{"a b"}`, `{ac}`, `{"i "}`.

  Both use C collation. The quoting and braces of the output form decide
  the order. Compare decoded elements in `compareVals`
  (`sql/exec.go:538`), with a shorter prefix first and NULL elements
  last, as `array_cmp` does. Found by N-130, through `regexp_matches`
  ordered by its text[] result.

- **N-143** · raised `2026-1215-1705-neon-np46-caches-catalog` · closed
  2026-12-16, `2026-1216-1911-n114-n141-n142-n143-interval-indexdef-settings`. **Fixed.** `settingName` (`sql/vars.go`) gives
  Postgres's spelling of the three mixed-case parameters (`DateStyle`,
  `IntervalStyle`, `TimeZone`, the full list from PG17's pg_settings). It
  is used for pg_settings' name column, SHOW ALL's rows, and SHOW's column
  label (`show datestyle` is headed `DateStyle` in PG). Lookups stay
  lower-case and fold case, and sorting the lower-case keys gives
  Postgres's case-insensitive order. Checked with `TestN143SettingNames`
  and a `9s_catalog_caches.sql` line against PG17. Original entry:
  **`pg_settings` lists every name in lower case.** Postgres lists
  `DateStyle`, `IntervalStyle` and `TimeZone` in mixed case, so
  `select setting from pg_settings where name = 'DateStyle'` finds a row
  there and none here (`SHOW` and `current_setting` fold case and
  work). Found by NP-46's wire check. Fix: keep the canonical spelling
  for the listing (in `showDefaults` or a name map), lower case only for
  lookup.

- **N-142** · raised `2026-1215-1705-neon-np46-caches-catalog` · closed
  2026-12-16, `2026-1216-1911-n114-n141-n142-n143-interval-indexdef-settings`. **Fixed.** `funcTypes` now types every catalog
  function that `evalFunc`'s legacy switch serves as text. That covers
  `pg_get_indexdef`, `_constraintdef`, `_viewdef`, `_expr`, `_partkeydef`,
  `_triggerdef`, `_ruledef` and `_statisticsobjdef_columns`, plus
  `format_type`, `pg_get_userbyid`, `col_description`,
  `shobj_description`, `pg_size_pretty` and `array_to_string`. All are
  text in PG17 (`pg_get_userbyid` is name there, carried as text like the
  catalogs' names). `regexp_replace(pg_get_indexdef(oid), ...)` now
  resolves. The corpus `@todo N-142` line is removed and checked against
  PG17. Original entry:
  **Catalog functions like `pg_get_indexdef` have no result type, so
  `regexp_replace(pg_get_indexdef(oid), ...)` fails with 42883.** The
  typer finds no `funcTypes` entry (`sql/expr.go`) for
  `pg_get_indexdef`, `pg_get_constraintdef`, `pg_get_viewdef` or
  `pg_get_expr` (it has `pg_indexes_size` and the other size
  functions), so their result is untyped and overload resolution for
  an enclosing function fails: `function regexp_replace(, unknown,
  unknown) does not exist`. Postgres types them text. Pinned `@todo
  N-142` in `9s_catalog_caches.sql`; casting to text works around it.
  Fix: add the catalog functions' result types and sweep `funcs.go`'s
  list for others missing.

- **N-141** · raised `2026-1215-1705-neon-np46-caches-catalog` · closed
  2026-12-16, `2026-1216-1911-n114-n141-n142-n143-interval-indexdef-settings`. **Fixed.** `indexdef`'s per-column branch now
  returns `quoteIdent` of the key column, as `pg_get_indexdef_worker`
  prints a column key. `TestNP46PgIndexesMatchesIndexdef` now expects
  `"Odd Col"`. The corpus `@todo N-141` line is removed, so the line is
  checked against PG17. Over the wire, psql's `\d "Ia Odd"` shows
  Definition `"Odd Col"` as Postgres does, and `\d ia`'s Indexes listing
  is unchanged. Original entry:
  **`pg_get_indexdef(oid, n, true)` returns a key column's name
  unquoted.** For an index on `("Odd Col" desc, id)`, column 1 is `Odd
  Col` here and `"Odd Col"` in Postgres, which prints the column as an
  identifier. The full form quotes correctly. `indexdef`
  (`sql/expr.go`, the `colNo > 0` branch) returns the bare name, which
  its comment calls deliberate. Pinned `@todo N-141` in
  `9s_catalog_caches.sql`. Fix: `quoteIdent` the name there, and check
  that psql's `\d` index listing still reads right.

- **N-114** · raised `2026-1213-1429-neon-phase3-correctness` · closed
  2026-12-16, `2026-1216-1911-n114-n141-n142-n143-interval-indexdef-settings`. **Checked: parity confirmed.** PG17 17.11 prints
  `'PT010203.5'::interval` as `01:02:03` too, and the same for `.25` and
  the basic date-time form `P00010203T040506.5`. Postgres's
  `AdjustFractMicroseconds(fval, 1, ...)` drops the fraction just as the
  port does. No code change. A line in `81_interval.sql` pins it against
  Postgres. Original entry:
  **Check `'PT010203.5'::interval` against psql.** bytdb gives
  `01:02:03` (the fraction lost) because `interval/parse.go`'s basic
  hhmmss branch calls `adjustFractMicros(fval, 1, itm)`, ported from
  Postgres's `DecodeISO8601Interval`, where `AdjustFractMicroseconds(fval,
  1, itm_in)` appears to drop it the same way. The neon plan (NP-29 (2))
  called it a bug; kept for parity until a Postgres 17 run settles it.
  If Postgres prints `01:02:03.5`, use `MicrosPerSecond`.

- **N-132** · raised `2026-1215-1407-n130-np45-pg17-checks` · closed
  2026-12-16, `2026-1216-1902-n136-n126-n132-like-escape-encode-jsonb`. **Fixed.** With an integer key, `jsonbStep` (the
  walk) and `jsonbGet` (the decode path) now read a jsonb scalar as a
  one-element array: index 0 and -1 return the scalar, and others miss.
  `#>`/`#>>` are unchanged. `jsonb_array_element` and
  `jsonb_array_element_text` are added, and pg_proc is regenerated with
  their two rows. Checked against PG17 with `TestN132ScalarElement` on
  both paths (`jsonbWalk` on and off). The corpus `@todo N-132` line is
  now checked, and a second line covers null, chains, `#>` and the
  functions. Original entry:
  **`->` and `->>` with an integer return NULL on a jsonb scalar, where
  Postgres returns the scalar for 0 and -1.** Found by N-130's PG17 run
  and pinned `@todo N-132` in `9r_expr_funcs.sql`. Postgres stores a
  scalar as a one-element raw-scalar array, and `jsonb_array_element`
  only checks `JB_ROOT_IS_ARRAY`. So `'"s"'::jsonb -> 0` and `-> -1` are
  `"s"`, `->> 0` is `s`, `-> 1` is NULL, `'null'::jsonb -> 0` is jsonb
  `null`, and a chained `'{"a":"s"}'::jsonb -> 'a' -> 0` is `"s"` too.
  The path forms don't do this: `#> '{0}'` on a scalar is NULL, because
  `get_jsonb_path_all` treats a raw scalar as a scalar. bytdb returns
  NULL on both the NP-45 walk (`jsonbAccess`, `sql/jsonb_walk.go:305`)
  and the decode path (`jsonbArith`, `sql/jsonb_ops.go:105`), and did
  before NP-45. Fix both paths, leave `#>`/`#>>` as they are, and delete
  the corpus `@todo` line. Also missing: `jsonb_array_element(jsonb,
  int)` and `jsonb_array_element_text`, the functions behind the
  operators (42883 here).

- **N-126** · raised `2026-1214-2319-neon-np44-planner-joins` · closed
  2026-12-16, `2026-1216-1902-n136-n126-n132-like-escape-encode-jsonb`. **Fixed.** `sql/encode.go` ports encode.c: hex
  (lowercase, whitespace skipped between pairs), base64 (wrapped at 76
  characters with Postgres's newline placement, padding read as
  `pg_base64_decode` reads it) and escape (`\ooo` for NUL and high-bit
  bytes). Errors carry Postgres's text, with 22023 and 22P02 mapped in
  pgwire. `to_hex` is 32-bit when the argument is visibly an integer (a
  literal in range, an int/smallint cast or column; `int4Shaped`) and
  64-bit otherwise, which a gotchas row documents. pg_proc lists the four
  rows after regeneration. Checked against PG17 with `TestN126Functions`,
  randomized round trips against Go's base64 (`TestN126EncodeRoundTrips`),
  and a `9r_expr_funcs.sql` block with five coded errors. Original entry:
  **`to_hex`, `encode` and `decode` don't exist.** Found writing the NP-44
  corpus: `to_hex(g % 7)` fails 42883 (and generate_series yields bigint
  where Postgres's yields int, so even an int-only `to_hex` would need the
  bigint variant), and `decode(text, 'hex')` / `encode(bytea, 'hex')` are
  missing too. The corpus builds bytea values as `('\x' || ...)::bytea`
  instead. Postgres has `to_hex(int)` and `to_hex(bigint)`, and
  `encode`/`decode` with `hex`, `base64` and `escape`. They are common in
  application SQL (tokens, digests) and in dump/restore scripts.

- **N-136** · raised `2026-1215-1407-n130-np45-pg17-checks` · closed
  2026-12-16, `2026-1216-1902-n136-n126-n132-like-escape-encode-jsonb`. **Fixed.** All four parts:
  - The zone error went out with N-135 (22023).
  - `'abc' like 'a\'` and the new `invalid escape string` map to 22025.
  - A non-default `ESCAPE` is now supported rather than refused:
    `likeTail` rewrites the pattern through a ported `like_escape`
    (`sql/like_escape.go`), as Postgres's grammar does. A literal pattern
    and escape fold at parse time. `like_escape` is also a function, and
    it is in the regenerated pg_proc.
  - An argument column that resolves nowhere now reports its own
    42702/42703 instead of 42883 (`funcExpr` wraps `funcExprTyped`). This
    applies only when the call already failed to match.

  Checked against PG17 with `TestN136LikeEscape`, the error-state rows,
  and `9r_expr_funcs.sql` lines (two with codes, the ESCAPE cases, and
  split_part's 42702). The gotchas bullet on ESCAPE is gone. Original
  entry:
  **Three error messages go out as XX000, and an ambiguous column inside
  a function call gets a misleading message.** From N-130's runs against
  PG17:
  - A LIKE pattern ending in its escape (`'abc' like 'a\'`) is 22025 in
    Postgres.
  - ~~An unknown zone in AT TIME ZONE (`'Nowhere/Land'`,
    `'posix/Europe/Berlin'`) is 22023.~~ Done with N-135 (2026-12-16):
    pgwire maps `time zone "..." not recognized` to 22023, and the
    corpus line carries the code.
  - A non-default `ESCAPE` is refused by design (`parser.go:4635`,
    documented) and should be 0A000, like the other unsupported features.

  pgwire's map (`pgwire/errors.go`) has none of these messages.
  Separately, `select split_part('a.b', c.n, n) from (values ('.')) c(n),
  generate_series(1, 2) n` is 42883 `function split_part(unknown, text, )
  does not exist` here. Postgres says 42702 `column reference "n" is
  ambiguous`, as bytdb does for the same column outside a call. Once
  these are fixed, the bare LIKE `@error` line in `9r_expr_funcs.sql` can
  carry its code (the zone one already does).

- **N-129** · raised `2026-1215-1253-neon-np45-expr-funcs` · closed
  2026-12-16, `2026-1216-1844-n134-n135-n129-regex-classes-zones`. **Fixed with N-135.** `splitZoneName` resolves
  the word through `tz.ForInput`, whose tzdata names go through
  `tz.Lookup`'s two-generation cache (the design of `sql/boundcache.go`;
  the sql `zoneCache` moved there, shared with AT TIME ZONE).
  Abbreviations are a stack-lowered map lookup.
  `TestZoneHitsDoNotAllocate` covers the hit, the abbreviation and the
  offset paths. Original entry:
  **Timestamp text ending in a zone name loads the zone on every value.**
  `splitZoneName` (`types.go:115`) calls `time.LoadLocation` for each
  timestamp literal ending in an IANA name (`'2024-01-02 03:04
  America/New_York'`). That reads and parses the zone's file every time:
  NP-45 measured about 12 µs per call (on an M5) for the same call in
  `AT TIME ZONE`, which it now caches (`sql/funcs.go` `zoneLocation`,
  128.9 ms → 1.5 ms over 10k rows). A bulk INSERT or COPY of such text
  still pays it per value. The sql package's `boundedCache` is unexported,
  and root can't import sql. Either move the cache to an internal package
  both import, or give root its own small cache. Cache only successes, as
  `zoneLocation` does.

- **N-135** · raised `2026-1215-1407-n130-np45-pg17-checks` · closed
  2026-12-16, `2026-1216-1844-n134-n135-n129-regex-classes-zones`. **Fixed.** The new `internal/tz` package resolves
  a zone name in Postgres's order. First come its 195 `Default`
  abbreviations (generated table, `abbrevs.go`): 145 fixed, so `CET` is
  +01 all year, and 50 dynamic, read in the zone's history as
  `pg_interpret_timezone_abbrev` does, so `MSK` is +04 in 2012. Then
  tzdata. Then POSIX strings, parsed to tzparse's grammar and limits
  (empty std, hours up to 167, `:60`, J/n/M rules, US default rules) and
  evaluated by Go through a built TZif footer. Wall times in DST gaps and
  overlaps resolve per `DetermineTimeZoneOffsetInternal` (the later
  instant). `sql` `zoneLocation` and root `splitZoneName`/`ParseTimestamp`
  use it, and `''`/`Local`/` UTC` are now refused as in Postgres. Checked
  against PG17 17.11: 92 AT TIME ZONE spellings × 4 instants and 45 input
  texts give no differences beyond system tzdata (macOS backward links,
  Amsterdam before 1940). Pinned in `internal/tz/zone_test.go` and
  `zone_input_test.go`, plus a `9r_expr_funcs.sql` block. Also found and
  fixed: Go reports a rule-derived zone bound in leap years as December
  31, which would stall a transition walk (`nextBound`). Original entry:
  **AT TIME ZONE ignores Postgres's time zone abbreviations and POSIX
  zone strings, and timestamp text in a DST gap or overlap resolves to a
  different instant.**
  - **Abbreviations:** Postgres looks a zone name up in its abbreviation
    table first and in tzdata second (`timestamptz_zone`), so `'CET'` is
    a fixed +01 there. bytdb loads tzdata's `CET` with its DST, so
    summer values come out an hour later, silently. `'PST'` and `'MSK'`
    are refused here (XX000 `time zone "PST" not recognized`).
  - **POSIX strings:** `'UTC+3'` and `'<+0330>-03:30'` are refused too.
  - **DST overlap and gap on input:**
    - `'2024-11-03 01:30 America/New_York'::timestamptz` (the repeated
      hour) is `05:30+00` here and `06:30+00` in PG17, which takes
      standard time.
    - `'2024-03-10 02:30 America/New_York'` (the skipped hour) is
      `06:30+00` here and `07:30+00` in PG17, which uses the offset
      before the transition.

  Code: `zoneLocation`/`loadZone` (`sql/funcs.go:1819`) and
  `splitZoneName` (`types.go:104`). An abbreviation table needs
  Postgres's `Default` set (`timezonesets/Default`), which is separate
  data, not tzdata. Found by N-130; base `08ce005` behaves the same.
  Related: N-129 (a zone loaded per value on input).

- **N-134** · raised `2026-1215-1407-n130-np45-pg17-checks` · closed
  2026-12-16, `2026-1216-1844-n134-n135-n129-regex-classes-zones`. **Fixed: classes (1) and escapes (2); case
  folding (3) documented.** `translateARE` (`sql/regex_classes.go`)
  rewrites `\w \W \s \S`, `[\w]`, `[\s]` and every POSIX class into
  explicit RE2 classes before a `~` or `regexp_*` pattern compiles.
  Members follow glibc's `en_US.UTF-8` generator rules (alpha = Alphabetic
  plus non-ASCII Nd; `\d` stays ASCII; `[:blank:]` is space and tab).
  Case-insensitive `[:upper:]`/`[:lower:]` read as `[:alpha:]`, as in
  regcomp.c. `\y`/`\Y` become `\b`/`\B`, `\m`/`\M` become `\b`, and
  `\Z` becomes `\z`. Checked against PG17 17.11: 78 code points × 23
  class tests give 0 differences (pinned by
  `TestN134ClassesMatchPostgres`). Escapes and functions are covered by
  `TestN134EscapesAndText` and a `9r_expr_funcs.sql` block. The gotchas
  now list case folding (ſ, K, ς, İ), ASCII-only boundaries, and that
  `\b` here is a word boundary where ARE reads a backspace. Original
  entry:
  **Regex character classes are ASCII-only, and case-insensitive
  matching folds by Go's rules, not the database locale's.** Patterns
  run on RE2. `docs/gotchas.md` documents that for backreferences and
  lookaround, but three more differences aren't written down:
  1. **ASCII-only classes.** `\w`, `\d`, `\s` and the POSIX classes
     (`[[:alpha:]]`, `[[:upper:]]`, ...) match ASCII only in RE2, where
     Postgres under `en_US.utf8` matches by locale.
     `regexp_match('héllo wörld', '(\w+) (\w+)')` is `{llo,w}` here and
     `{héllo,wörld}` in PG17, and `'ωΩ' ~ '[[:upper:]]'` is false here.
     That is a silent wrong answer on non-ASCII text. Rewriting the
     classes when the pattern is translated fixes most of it
     (`buildRegexp`, `sql/expr.go:1004`): `\w` to `[\p{L}\p{N}_]`,
     `[[:upper:]]` to `\p{Lu}`, and so on.
  2. **ARE-only escapes.** `\m`, `\M`, `\y` and `\Y` fail with 2201B.
  3. **Case folding.** `~*`, ILIKE and citext fold by Go's Unicode
     orbits: ſ (U+017F) matches s, the Kelvin sign matches k and ς
     matches σ, while İ (U+0130) does not match i. Postgres lowercases
     both sides with the locale's `lower()` for ILIKE (İ becomes i; ſ and
     ς stay), and for `~*` it takes case variants of the pattern only (so
     the Kelvin sign does not match k). This depends on the database's
     collation provider, so (3) wants a gotchas line rather than a fix.

  Found by N-130's 30,251-pair LIKE/ILIKE cross and 4,225-pair regex
  cross. Every differing pair involves one of these characters or
  classes, and base `08ce005` answers the same.

- **N-133** · raised `2026-1215-1407-n130-np45-pg17-checks` · closed
  2026-12-16, `2026-1216-1814-n138-n146-n133-returning-getwith-tochar`. **Fixed: to_char ports Postgres's formatting.c.**
  It uses the `DCH_keywords` table in Postgres's order (case-sensitive;
  lowercase numeric patterns render as their upper-case selves), the FM/TM
  prefixes, the TH/th/SP suffixes, `parse_format`'s quoting and backslash
  rules, and `DCH_to_char`'s switch. Postgres's `date2j` and `date2iso*`
  are ported for J, IW, IDDD and the ISO years. Timestamps and intervals
  share one renderer (`sql/tochar.go`). Checked against PG17 17.11 by a
  scratch harness of 773 templates (every keyword plain, FM, TH, th,
  FM+th, TM, SP, plus mixed templates): 10 timestamps (7,730 rows, BC and
  year 12345 included) and 8 intervals (6,184 rows, errors included) gave
  0 differences. Pinned by `TestN133ToCharTemplates` and a
  `9r_expr_funcs.sql` block. `TestNP45ToCharMatchesOld` keeps the old
  renderer as oracle for templates made of the old patterns only. Two
  behaviour changes follow Postgres: AM/PM are now accepted for an
  interval, and a negative interval day prints `-3` for DD, not `-03`. TZ
  prints `UTC` for every value, since bytdb can't yet tell a timestamp
  without time zone, which prints an empty TZ in Postgres (N-124).
  *Since N-124 (2026-12-17) a timestamp prints an empty TZ, as there.*
  Original entry:
  **`to_char` prints unsupported template patterns as literal text, and
  doesn't recognize lowercase patterns.** `to_char(ts, 'yyyy-mm-dd
  hh24:mi:ss')` returns the template unchanged, where Postgres reads
  lowercase patterns. `toCharPatterns` (`sql/funcs.go:2205`) knows
  MONTH/Month/month, HH24, HH12, YYYY, DAY/Day/day, MON/Mon/mon, DDD,
  DY/Dy/dy, YY, MM, DD, HH, MI, SS, MS, US, AM/PM/am/pm, Q and D.
  Everything else passes through as text or is misread:
  - `FM` (`FMMonth` gives `F03onth`), `TH`/`th`;
  - `IYYY`/`IYY`/`IY`/`I`, `IW`, `ID`, `WW`, `W`, `J`, `CC`;
  - `Y,YYY`, `YYY`, `Y`, `RM`/`rm`;
  - `SSSS`/`SSSSS` (`0707S`), `FF1`..`FF6`;
  - `A.M.`/`a.m.`/`P.M.`/`p.m.` (only some are read);
  - lowercase `hh`/`mi`/`ss`/`yyyy`/`mm`/`dd`;
  - `TZ`/`tz`/`OF`.

  Interval `to_char` has the same gaps (`FMDD`). Found by N-130's wire
  check: 13 of 22 templates differ, and base `08ce005` gives the same
  output. Postgres's own table is `DCH_keywords` in `formatting.c`. Port
  it with its longest-match order and the FM/TH modifiers, and keep
  `TestNP45ToCharMatchesOld` for the patterns that exist today.

- **N-118** · raised `2026-1214-0959-neon-np39-lent-rows` · closed
  2026-12-16, `2026-1216-1814-n138-n146-n133-returning-getwith-tochar`. **Merged into N-146** (same fix: `Txn.GetWith`
  with Cols, MaskKey, ReuseVals and Scratch, and the get path passing the
  mask and the join step's slot). Lent get rows reuse rec's existing
  `lent` flag: a get given a slot is flagged lent like a scan row.
  Original entry:
  **A point get decodes every column into a fresh row, whatever the
  plan's mask.** `scanPlanOne`'s get path calls `tx.Get`, which decodes
  the whole row (`decodeRow`, no mask) into a new slice. The plan's
  `cols` mask is documented as ignored by point gets, and NP-39's row
  lending cannot reach them. That is the inner side of every primary-key
  nested-loop join and of every correlated subquery on a key, once per
  outer row. `BenchmarkDLIndexNLJoin` (`... JOIN cust c ON c.id =
  o.cust`) is ~7.9 allocations per outer row after NP-39. Each `cust` get
  pays its row slice and the boxed `name` string (two allocations) for a
  count that reads only `c.id`: an estimated ~2–3 of those 7.9, not yet
  measured. Fix: add a `Txn.GetWith(table, opts, pk...)` taking `Cols`,
  `MaskKey`, `ReuseVals` and `Scratch` as `ScanWith` does, and have the
  get path pass the plan's mask and the join step's slot. Lent rows then
  need the same `lent` flag at the yield as scans (`rec`). New public
  API, so it belongs in the release notes.

- **N-146** · raised `2026-1215-1908-neon-np47-streaming-fk` · closed
  2026-12-16, `2026-1216-1814-n138-n146-n133-returning-getwith-tochar`. **Fixed: new `Txn.GetWith(table, GetOptions{Cols,
  MaskKey, ReuseVals, Scratch}, pk...)`. A point get past a join's first
  step takes the step's column mask and decodes into the step's slot.**
  This is new public API, so the next release's notes must mention it.
  `Txn.Get` now calls `GetWith` with zero options. In the SQL layer:
  `scanPlanOne`'s get path passes `p.cols` and the slot. `joinRun.rec`
  gives a get the slot when it is past the first step or its consumer only
  reads rows (`j.lend`), and gives it the mask, computed once per step,
  past the first step. A first-step get (a lone point select) keeps
  decoding the whole row into a fresh slice, because computing the mask
  per statement made `DLPointSelect` 6.5% slower for 2 fewer allocations.
  Measured on the M1 Pro (x6): `DLIndexNLJoin` -12.6% allocations (794.7k
  -> 694.7k), -18.8% bytes, -3.7% time; point selects unchanged. That
  benchmark's mask is still off, because `orders.cust` shares the `cust`
  table's name (N-117's collision), so its saving is the reused slot
  alone. Checked by `TestTxnGetWith` (root) and 7 get-shaped queries added
  to `TestColumnMasksDoNotChangeAnswers`. N-118 is merged into this item.
  Original entry:
  **A point get decodes every column, even ones the query never reads.**
  `SELECT amount FROM orders WHERE id = $1` decodes `cust`, `status` and
  `note` too: 5 of the prepared point select's 39 allocations after
  NP-47. Scans take a column mask (`ScanOptions.Cols`, NP-38), but
  `Txn.Get` has none, and `joinStep.rowPlan` skips the mask for a get
  ("not worth computing"). Fix: an engine API for a masked get (for
  example `Txn.GetWith(table, GetOptions{Cols}, pk...)`), with
  `scanPlanOne` passing `p.cols` and the step computing the mask once per
  plan. That is new public API, so it waits for a release note.

- **N-138** · raised `2026-1215-1407-n130-np45-pg17-checks` · closed
  2026-12-16, `2026-1216-1814-n138-n146-n133-returning-getwith-tochar`. **Fixed: RETURNING resolves against the joined
  scope under UPDATE ... FROM and DELETE ... USING.** The new
  `prepareReturningJoined` (`sql/exec.go`) projects over `targetJoinRows`'
  scope. Each output row is the target row (post-update, or pre-delete)
  followed by the FROM items' values of its match. The typer
  (`targetScope` for RETURNING) and Describe (`dmlScopes`) use the same
  scope, so `RETURNING *` lists the target's columns and then every FROM
  item's, as in PG17. Also, a bare `*` may now sit anywhere in a RETURNING
  list (`RETURNING *, b.tag`), as in SELECT; before, it was accepted only
  as the whole list. Checked by `TestN138ReturningJoined` (exec and
  Describe), `TestUpdateFromDeleteUsing` (now expects the FROM column to
  resolve), and a `74_dml_forms.sql` block that passes against PG17.
  `docs/features.md` is updated. Original entry:
  **RETURNING cannot read the tables of `UPDATE ... FROM` or `DELETE ...
  USING`.** Both of these fail with `no such table in FROM` (42P01),
  where Postgres returns the joined columns:
  - `update p set v = v + b.w from b where b.id = p.id returning p.id,
    b.w`;
  - `delete from a using b where b.id = a.id returning a.id, b.w`.

  `prepareReturning` (`sql/exec.go:1184`) builds its scope from the
  target table alone (`d.tableEnv`), so the FROM/USING rows the write
  joined to are out of reach. The executor has them when it writes each
  row. RETURNING needs the combined row and a scope with the FROM items,
  in both statements and in Describe (`describeReturning`,
  `sql/describe.go:290`). Found by N-130's DML checks; base `08ce005`
  behaves the same.

- **N-147** · raised `2026-1215-1908-neon-np47-streaming-fk` · closed
  2026-12-16, `2026-1216-1749-n140-n131-n147-defaults-describe-params`. **Fixed: every LIMIT/OFFSET placeholder is
  described as bigint wherever its SELECT sits.** The new
  `noteNestedLimitParams` (`sql/describe.go`) walks the statement with
  `eachSelect` before the typing pass (derived tables, CTEs, UNION arms,
  subqueries, INSERT queries, UPDATE/DELETE WHERE and SET subqueries) and
  notes each count as bigint, so drivers send an int8 and binding takes
  it. `TestNestedLimitParams` (pgwire, pgx: 5 query shapes plus UPDATE and
  DELETE) fails on the old code with 6 unknown descriptions; psql's
  `\bind 3` on the derived-table shape answers 3 against a scratch
  bytdbd. A parameter the client declares as text is still refused, as
  Postgres refuses it. Original entry:
  **`LIMIT $n` inside a derived table, a CTE or a UNION chain gets a
  text parameter, so the extended protocol refuses the bound value.**
  `select count(*) from (select distinct v from wp limit $1) x` with `3`
  fails with `LIMIT requires a non-negative integer` (detail `got: 3
  (string)`, SQLSTATE XX000); the same with `with c as (select v from wp
  limit $1) ...` and `(select ... union all select ... limit $1 offset
  $2)` in FROM. A top-level `LIMIT $1` works. Postgres types the
  parameter as bigint everywhere. Found by NP-47's wire check through
  psql's `\bind` and pgx; on `fe8c437` too. ORMs paginate subqueries
  this way. Fix: type LIMIT/OFFSET parameters as bigint wherever the
  query sits (the describe pass and `bindSelect` for nested selects),
  and coerce a text value as the top level does.

- **N-131** · raised `2026-1215-1253-neon-np45-expr-funcs` · closed
  2026-12-16, `2026-1216-1749-n140-n131-n147-defaults-describe-params`. **Fixed: Describe types the right side of `?` as
  text and of `?|`/`?&` as text[].** `inferPredParams` (`sql/describe.go`)
  switches on the operator for a WHERE leaf, and the typer's `ExCmp` arm
  (`sql/typecheck.go`, new `keyOp`) does the same for the operators inside
  a general expression. `TestJSONBKeyOperatorParams` (pgwire, pgx) checks
  the described OIDs (25, 1009, and 3802 still for `@>`) and that each
  query runs with an uncast argument; it fails on the old code with 22P02.
  No corpus line: the harness has no parameters. Original entry:
  **`doc ? $1`, `?|` and `?&` describe their placeholder as jsonb.**
  Found by NP-45's wire check: `select id from xf where doc ? $1` with
  pgx (extended protocol, args encoded by the described OID) fails with
  `invalid input syntax for type json` (22P02), on base `08ce005` too.
  `inferPredParams` (`sql/describe.go:513`) gives any placeholder in a
  leaf predicate the left item's type, whatever the operator. Postgres
  types the right side of `?` as text, and of `?|` and `?&` as text[].
  `@>` and `<@` are right as jsonb. Workaround: cast it, as in
  `doc ? $1::text`. Fix: switch on `pr.Op` there, and pin it with a
  pgwire Describe test, plus a corpus line if the harness gains
  parameters.

- **N-140** · raised `2026-1215-1705-neon-np46-caches-catalog` · closed
  2026-12-16, `2026-1216-1749-n140-n131-n147-defaults-describe-params`. **Fixed: a quoted DEFAULT on a uuid, bytea or
  citext column is stored as its quoted output text and applied; timestamp
  and date defaults are stored as text too.** `renderDefault`
  (`sql/sql.go`) renders the coerced value through the new
  `typedDefaultText`; the engine's `columnDefaultValue` reads `'\x..'`
  text into bytea for ADD COLUMN backfills, and `castDefault` carries
  bytea and uuid defaults across ALTER COLUMN TYPE. Old descriptors
  holding `null` keep meaning no default. Checked by
  `TestN140TypedLiteralDefaults` and a `9s_catalog_caches.sql` block (PG17
  17.11 on the M1 Pro passes). `column_default` still omits Postgres's
  `::type` suffix, as for every literal default. Original entry:
  **A string-literal DEFAULT on a uuid, bytea or citext column is stored
  as `null`, so inserts silently get NULL.** `create table t (id int
  primary key, u uuid default '00000000-0000-4000-8000-000000000001', b
  bytea default '\x0102', c citext default 'Q')` stores the text `null`
  as each column's `Default`, and `insert into t (id) values (1)` gives
  three NULLs, where Postgres stores and applies the values. CREATE
  TABLE renders the coerced default with `renderLit`
  (`sql/parser.go:1480`), which has no case for the engine's form of
  uuid and bytea (`[]byte`) or for `bytdb.CIText`, and falls through to
  `"null"`. N-099 fixed the same gap for jsonb. Found by NP-46 while
  listing the Go types defaults coerce to; base `e21f4cb` does the same.
  Fix: render `[]byte` by the column's type (uuid text, bytea `'\x..'`
  hex) and CIText quoted; check ALTER COLUMN SET DEFAULT and ADD COLUMN
  ... DEFAULT take the same path; a descriptor already holding `null`
  keeps meaning no default. Add a corpus line (`9s_catalog_caches.sql`
  has the shape). `TestNP46MutableDefaultsNotShared` builds its bytea
  and uuid defaults by hand because of this. **Same root, visible in the
  catalog:** a timestamp or date literal default is stored as the
  engine's integer (`created timestamp default '2024-01-01 00:00:00'`
  stores `1704067200000000`), so inserts are right but
  `information_schema.columns.column_default` and `pg_attrdef` show the
  raw microseconds, where Postgres shows `'2024-01-01
  00:00:00'::timestamp without time zone` (NP-46's wire check, base the
  same). Rendering by column type fixes both; old descriptors keep their
  integer text, which reads back correctly.

- **N-112** · raised `2026-1213-0922-neon-phase2-dos-hardening` · closed
  2026-12-16, `2026-1216-1519-neon-np48-50-wire-streaming`. **The plan is finished: Phase 7 (NP-48..50)
  was its last phase, and each phase ran its Phase 8 gates as it
  landed.** Original entry, with the phases as they closed:
  **Finish the `neon-relia-perf` plan: Phases 3–8 (NP-20 … NP-50 and the
  verification gates).** Plan: `ai_docs/plans/neon-relia-perf.md`. Phase 1
  (NP-01..09) landed in `de93906`; Phase 2 (NP-10..19) in this session.
  Next is Phase 3, silent wrong results and transaction/isolation
  correctness (NP-20..29), then wire/driver/replication hardening (4),
  performance (5–7) and the benchstat/difftest/fuzz gates (8). Decisions
  Q1–Q5 are taken at the plan's recommendations. Deviations already made
  in Phase 2, worth keeping in mind: CREATE INDEX deliberately has no
  backfill row cap (memory-ceiling polls instead, so load-then-index keeps
  working); DELETE's collected keys now count against MaxResultRows.
  *Phase 3 (NP-20..29) done 2026-12-13 (`2026-1213-1429-neon-phase3-correctness`)*, with two plan items declined after checking them
  against Postgres: NP-29 (2), the ISO 8601 basic-format fraction, ports
  Postgres's own `AdjustFractMicroseconds(fval, 1, ...)` (see N-114),
  and NP-29 (7), because Postgres evaluates an uncorrelated subquery
  once per statement (InitPlan), volatile functions included, so the
  subquery memo is right to cache `random()` and the like. NP-22's root
  cause had already been closed by NP-17's `widenBranch`.
  *Phase 4 (NP-30..36) done 2026-12-13 (`2026-1213-2241-neon-phase4-hardening`)*,
  with Q1 (portal suspension, implemented) and Q2/Q3 (stdlib reset,
  ±infinity as text) at the plan's recommendations. Two NP-36 items were
  declined after checking them against Postgres 17: `sign('NaN'::float8)`
  is 0 there too, and an octal escape above 0377 keeps its low byte
  (`E'\500'` is `@`), so only the NUL it can produce is refused (22021).
  Next is Phase 5 (NP-37..41), core engine and tuple hot-path
  performance.
  *Phase 5 started 2026-12-13 (`2026-1213-2325-neon-phase5-np37-np38`)*:
  NP-37 (`ed4bd2a`, index entries resolve from their raw pk bytes,
  -14..-24% on the new BenchmarkDLIndexScan) and NP-38 (`738abe4`, hot-path
  boxing, SIMD escaping, key masking) are on main. NP-38 was measured and
  fuzzed 2026-12-14 (N-116, closed; numbers in the plan's Phase 8
  "Measured" section): CountSum100k -16.5% and 300k -> 200k allocs,
  HashJoin -14%/-22% allocs, IndexNLJoin -10%/-18% allocs, the sql suite
  -9.7% geomean. The plan's NP-37 evidence (BenchmarkDLIndexNLJoin)
  was wrong: that join probes a primary key and never touches an index
  entry. The next release notes must list the new public API:
  `ScanOptions.MaskKey` (opt-in; `Cols` still always decodes the key
  without it), `tuple.SkipOne`, `tuple.DecodeInt`. Next is NP-39 (borrowed
  scan rows), then NP-40 and NP-41.
  *NP-39 done 2026-12-14 (`2026-1214-0959-neon-np39-lent-rows`)*: scans
  lend their rows (`ScanOptions.ReuseVals`, plus `ScanOptions.Scratch` to
  carry the reused slice across scans). The SQL layer lends to aggregates,
  subqueries, windows, top-N, the hash build and the FK probe. It hands
  rows over as before where a consumer keeps every row, and for point
  gets. Measured against `aa91c35`: CountSum100k 200.1k -> 100.1k allocs
  (-66.6% with NP-38, as the plan predicted), -20% time and -91% bytes.
  TopN, InSubquery, HashJoin, IndexNLJoin, GroupBy and StringAgg each
  lose 100k allocs; the sql suite is -5.8% time, -12.4% allocs and -37%
  bytes, and nothing regressed. Numbers are in the plan's Phase 8
  "Measured". The next release notes must also list `ReuseVals` and
  `Scratch`. Next is NP-40, then NP-41.
  *NP-40 done 2026-12-14 (`2026-1214-1043-neon-np40-desc-cache`)*: the
  descriptor cache reads without a lock (`atomic.Pointer` to a
  copy-on-write map of per-name slots, each slot swapping its entry in
  place). A cached table resolves with no allocation, because the slot
  keeps its key and the hit compares the stored slice by pointer.
  `descKey` itself costs 1 allocation. Catalog walks use the bytes
  `Ascend` yields, and the SQL layer's FK enforcement reads shared
  descriptors (`Txn.ReferencingFKsShared`). Measured against `28251e3`:
  EngineGet 11 -> 6 allocs and -15% (-18% parallel); every point select,
  insert and wire point read lost 5 allocs. The new
  BenchmarkDLUpdateFKParent200 (UPDATE of a referenced parent in a
  203-table schema) went 1,719 -> 79 allocs, -71% time. CountSum100k and
  GroupBy100k read +0.9% / +0.7% over 16 samples with nothing changed
  per row (likely layout). The next release notes must also list
  `Txn.ReferencingFKsShared` and `tuple.AppendString`. Raised N-119
  (TableShared's RWMutex) and N-120 (0A000 under concurrent ALTER,
  predates NP-40). Next is NP-41.
  *NP-41 done 2026-12-14 (`2026-1214-1415-neon-np41-algo-ddl-wins`); Phase 5
  is complete.* FormatJSONB is linear: in-place reorders get a move
  budget, and past it out-of-order objects are recorded and rearranged in
  one pass (the 117 KB, 9,000-level document 28.5 -> 2.3 ms). DDL over
  10k rows: SET NOT NULL -74% (70k -> 169 allocs), ADD FOREIGN KEY -55%,
  CREATE INDEX -20%, ADD COLUMN identity/DEFAULT -19%/-15% (one
  allocation per row). Engine.NextVal under concurrent writes skips the
  empty WriteTxn (-62%); ParseTimestamp picks its layout by shape
  (-78..-95%, 0 allocs); memGuard samples single-flight into a reused
  buffer; updateRow skips the row copy without indexes; ordByName
  survives the 4096 column-ID cap. Two plan fixes were replaced after
  checking them: "sort member spans first" is still O(N*D), and a stack
  `[2]metrics.Sample` escapes anyway. Existing suites flat; numbers in the
  plan's Phase 8 "Measured". The next release notes must list
  `tuple.IsNull` and two behaviour notes: SET NOT NULL now judges a
  malformed row as decodeRow reads it (non-int tag = corruption; of two
  pairs for one column the last decides), and under concurrent writes a
  NextVal from a reserved range can succeed after Close (as NextSeq
  already did). Raised N-121, N-122. Next is Phase 6 (NP-42..47).
  *NP-42 done 2026-12-14 (`2026-1214-1504-neon-np42-hash-keys`)*: hash
  keys are built without allocating (`appendHashKey`, `appendJoinKey`
  through the new `tuple.AppendFloat`) for hash joins, GROUP BY,
  count(DISTINCT), DISTINCT, set operations and the IN probes; the build
  table files rows by bucket index; GROUP BY without a GROUP BY clause
  skips the map; one-key GROUP BYs key by the int64 or string itself and
  one-column int joins by the int64, both falling back to the generic
  keys on any other value; string_agg without ORDER BY streams into a
  builder and one ORDER BY key is kept inline. Measured against
  `6920170`: HashJoin -30% time / -66% allocs, CatalogAttributes200
  -55% / 5,026 -> 223, GroupBy100k -24% / -55%, InSubquery -21% / -50%,
  StringAgg100k -18% / -43%, a running window string_agg over 2k rows
  -93%; the sql suite -24.9% time, -39.7% allocs. DLCatalogColumns200
  reads +0.8..1.2% with nothing per row changed (layout). PG17 difftest
  (new `9o_hash_keys.sql`) and a 41-check wire check equal. The next
  release notes must list `tuple.AppendFloat`. Raised N-123. Next is
  NP-43.
  *NP-43 done 2026-12-14 (`2026-1214-2127-neon-np43-window-frames`)*:
  window execution evaluates each per-row expression in one reused
  environment. Partitions come from a counting sort with in-place key
  lookups. The window ORDER BY is evaluated once and its values shared by
  the sort, rank, the peer groups and the RANGE framer; the sort is
  pdqsort with a row-index tiebreak, which is the old stable order.
  Aggregate frames (new `sql/window_agg.go`) retract instead of
  recomputing: count, int/numeric sum and avg, money, bool_and/or/every
  and bit_xor slide in O(rows), EXCLUDE included (retract the hole, read,
  add back). min/max use a monotonic deque. Everything else (floats,
  string_agg, array_agg, DISTINCT) recomputes as before, with memoized
  inputs. Any retraction that would not leave exactly the fresh state
  (int64 overflow, a numeric NaN/infinity or the last value at the
  total's scale, floats) rebuilds the frame. A volatile argument is
  neither memoized nor moved. Measured against `6876098`: sliding int
  sum and max -97% time and allocs, EXCLUDE CURRENT ROW over 2k rows
  166.6 -> 0.81 ms, float sliding sum -82%, rank over 10k partitions
  -60%, row_number over 100k -42%; the sql suite -49.3% time, -56.2%
  allocs, non-window benchmarks flat. A 1,500-query random oracle
  against the old computation, PG17 difftest (new
  `9p_window_frames.sql`) and a 19-check wire check are all equal. No
  new API. Raised N-124 (timestamp aggregates described as timestamptz)
  and N-125 (Postgres never moves a calendar-month RANGE frame head back;
  decision needed). Next is NP-44.
  *NP-44 done 2026-12-14 (`2026-1214-2319-neon-np44-planner-joins`)*: typed literals of
  every pushable type fold to key bounds (`id = 5::int4`, `$1::uuid`,
  `name = 'a'::text`); bytea keys push; the tightest of several bounds on
  a column pushes; IS NULL is an equality beside a value equality or a
  range on the same index (alone it stays a filter: an index scan over a
  99%-NULL group was 4.6x slower than the full scan). Numeric joins hash
  with int and float; an index blocks the hash join only if the outer
  values can probe it; an incompatible equality is checked per bucket
  row instead of forcing the nested loop. A two-table inner hash join
  builds the smaller table, from capped key counts (new
  `Txn.CountUpTo`, no read recorded). A correlated subquery keeps an
  uncorrelated hash step's table across outer rows, except where the
  statement writes between runs (ON CONFLICT DO UPDATE, RETURNING).
  Measured against `24dd014`: cast point select 11.9 ms -> 1.9 us, small-
  first join -18% time / -45% bytes, correlated subquery over a 10k
  build -99.4%, IS NULL + range -98.7%, stacked bounds -98.5%, bytea key
  -99.8%, numeric and skipped-key joins -99.7%; existing benchmarks flat
  (+16 B a statement: subMemo crossed a size class). PG17 difftest (new
  `9q_planner_pushdown.sql`) and a 51-check wire check equal. The next
  release notes must list `Txn.CountUpTo`. Raised N-126, N-127, N-128.
  Next is NP-45.
  *NP-45 done 2026-12-15 (`2026-1215-1253-neon-np45-expr-funcs`)*: per-row expression and
  function costs. A statement's scope remembers which row position
  each column node resolved to (the plan's `*exOrd` rewrite would have
  written the tree the parse cache shares). Zones, LIKE matchers,
  regexes (with each regexp function pattern's forms per flag set),
  citext needles, `to_char` templates and decoded jsonb constants sit
  in two-generation bounded caches, keyed by text: a struct key cost
  42.6 ns a hit in `sync.Map` against 6.1 ns. LIKE matches the pieces
  between `%` wildcards without a regex. The regexp functions stop at
  the occurrence asked for and compile their offset form on first use.
  jsonb accessors, `jsonb_typeof`, `jsonb_array_length`, `@>`, `?`,
  `?|` and `?&` walk the stored canonical text instead of decoding it.
  `to_char`, `translate` and the lexer's quoted literals lost their
  per-call allocations. Measured against `08ce005` on an M5: AT TIME
  ZONE -98.8% (named zone) and -99.2% (offset), jsonb accessors -80% to
  -86%, `jsonb_typeof` on 10 KB documents -98.5%, `@>` -82%, `?` -88%,
  LIKE -37% to -73% (`_` patterns -23%, `~` -25%), `to_char` -74%,
  citext replace -49%, the lexer -43%, column arithmetic -13%; the sql
  suite -32.3% time. No existing benchmark slower. A statement that
  reads a column through an expression makes one more allocation
  (160 B). Oracles against every old path, two fuzz targets and 36
  mutants pass. **The PG17 difftest (new `9r_expr_funcs.sql`) and wire
  check did not run: no Postgres on this machine (N-130).** No new API.
  Declined: stack `[4]any` arguments (they escape through the function
  value). A bytdbd wire check of base against head (139 checks, both
  protocols) is equal. Raised N-129, N-130, N-131. Next is NP-46.
  *NP-45's PG17 gates ran 2026-12-15 (N-130, closed;
  `2026-1215-1407-n130-np45-pg17-checks`)*: the whole corpus passes
  against PG17 (one older difference pinned `@todo N-132`), and a
  three-way wire check of head, base `08ce005` and PG17 found head equal
  to base on all 539 runs, so NP-45 changed no answer. Every difference
  from PG17 predates NP-45 and is now N-132..N-139 or a note on N-124.
  *NP-46 done 2026-12-15 (`2026-1215-1705-neon-np46-caches-catalog`)*: caches,
  catalog builds and multicore scaling. A transaction block's DB is now
  a full copy of the session's, so it keeps the catalog memo and the
  parse cache (both were dropped); memo rows are always built from the
  latest catalog. `pg_indexes` formats each index from its descriptor
  (O(T*I), was O(T^2*I)); `pg_settings` computes its live values once;
  twelve constant catalogs (`pg_proc`, `pg_type`, `pg_description`, ...)
  are built once per process. Typed CHECKs and literal defaults are kept
  per descriptor (`desccache.go`; `now()` and mutable values per
  statement). View bodies parse through the parse cache, which is now
  lock-free (NP-45's two-generation `boundedCache`, not the plan's
  RWMutex). Measured against `e21f4cb` (M3, per-run alternation x6):
  catalog queries in a block -85% / -76%, `pg_indexes` build -96%,
  `pg_proc` -84%, `pg_type` -45%, view point select -34%, insert with
  checks and defaults -15% (115 -> 58 allocs), update -9%, contended
  parse-cache hit 83 -> 2.5 ns; the 85 existing sql benchmarks and
  pgwire flat. **One regression: the unprepared point select from 8
  goroutines is +4..15% on the M3 (N-144, kept by decision).** PG17 difftest (new
  `9s_catalog_caches.sql`) passes; a three-way wire check (head, base,
  PG17; 333 steps, 567 runs) has head equal to base everywhere, and a
  16-connection stress found no mismatch. 27 mutants, 23 caught, 4
  equivalent. No new API. Raised N-141..N-144; N-140 found on the way.
  *NP-47 done 2026-12-15 (`2026-1215-1908-neon-np47-streaming-fk`)*:
  executor streaming, foreign-key fast paths and the point select's
  allocations. Foreign-key probes are planned once per statement and
  rebound per row (`sql/fklookup.go`); an exact primary-key parent is
  checked with `Txn.Exists`; DELETE skips the parent re-check. SELECT
  DISTINCT (plain shape) dedups as rows arrive and stops at OFFSET+LIMIT
  without ORDER BY. UNION ALL arms run only for the rows a LIMIT still
  needs. LIMIT 0 skips the join. A grouped ORDER BY ... LIMIT uses a
  bounded heap. Top-N charges its budget only when it grows. UPDATE
  copies lent scan rows into a chunked arena and reuses its key slice.
  For the point select: lazy subquery-memo maps, a one-table descriptor
  slot on `Txn`, single-allocation one-table scope and plan, an inline
  `binds` small-set, and conjunct lists in stack buffers. Measured
  against `fe8c437` (M3, per-run alternation x6): the prepared point
  select 2.00 -> 1.57 us (-21.5%, 64 -> 39 allocs), 8-goroutine point
  select -15.6% (N-144 closed), FK inserts -30% / -34%, FK child update
  -37%, cascade delete -17%, parent key move -45%, DISTINCT over 100k
  -25% (28 -> 3.8 MiB), DISTINCT/UNION ALL under LIMIT -99.99%, grouped
  top-N -27%; sql geomean -25.6% time, -29.2% allocations; pgwire point
  read -25% allocations. Small costs: catalog-column queries +2.2%,
  `DLEngineGetParallel` +1.8%. PG17 difftest (new
  `9t_executor_streaming.sql`, 57 files) passes. Three-way wire check
  (head, base, PG17; 120 steps, 209 runs): head = base on all but LIMIT 0,
  which no longer evaluates rows (base: division by zero; head and PG17:
  no rows); 16-connection stress clean. 36 mutants, 30 caught, 6
  equivalent. No new public API; three unexported test switches
  (`fkPlanOnce`, `streamDistinct`, `unionArmLimits`). Raised
  N-145..N-148. Next is Phase 7 (NP-48).
  *Phase 7 (NP-48..50) done 2026-12-16 (`2026-1216-1519-neon-np48-50-wire-streaming`)*:
  wire, driver, replication and CLI performance. NP-48: frame bodies up
  to 16 KiB are read into a per-connection buffer, no read deadline is
  armed when the next frame is already wholly buffered, messages are
  built in one retained send buffer, Bind's temporaries are reused, the
  session opens after auth and the cancel context is reused; text[]
  binary encoding walks the literal (new `bytdb.EachTextArrayElem`) and
  `AppendFloat` formats once. NP-49: a SELECT the executor need not sort
  or collect streams over the wire through the new `sql.RowSink` /
  `Session.ExecStmtStream`, RowDescription going out with the first
  row; an Execute with maxRows keeps the materialized path. NP-50: S3
  `MaxIdleConnsPerHost: 16` and exact-size Get bodies, the replicator
  drops leading full chunks before each merge scan, stdlib opens and
  closes under per-path locks (`enginesMu` covers only the maps), skips
  SplitScript without a `;` and drops handed-out rows, and the CLI's
  `.import` samples 2 rows for an existing table (16 MiB cap otherwise)
  and inserts 128 records per statement under a savepoint, replaying a
  failed batch singly so the error names its line; exporters stream
  through a 64 KiB writer and `orderViews` compiles each matcher once.
  Measured against `18b8b33` (M1 Pro, three-way rotation): 100k-row wire
  scans -13.6% (text) / -19.7% (binary) and 36.0 -> 6.1 MiB allocated,
  16-query pipeline -23.4% (1,059 -> 753 allocs), prepared query 70 -> 48
  allocs, 2k-row float and text[] scans -24% / -51%; pgwire geomean
  -20.1% time, -45.8% allocs; `.import` of 100k rows -25..30%. One small
  cost: +2.6 KiB per connection (the 4 KiB handshake writer). PG17
  difftest (57 files) passes; a three-way wire check (head, base, PG17;
  26 steps, 66 runs, 1,600 concurrent streams) has head = base except
  scans that fail mid-way, where head now sends the rows before the
  error as PG17 does. Mutants 17 of 17 caught; four fuzz targets 60 s
  each. New public API for the release notes: `bytdb.EachTextArrayElem`,
  `bytdb.TextArrayElem`, `sql.RowSink`, `Session.ExecStmtStream`;
  streamed wire SELECTs are not charged to `MaxResultRows`. Raised
  N-149, N-150.

- **N-144** · raised `2026-1215-1705-neon-np46-caches-catalog` · closed
  2026-12-15, `2026-1215-1908-neon-np47-streaming-fk`. **Re-measured after
  NP-47: the regression is gone.** `DLPointSelectParallel` (unprepared,
  8 goroutines, M3) went from 917.8 to 774.5 ns (-15.6%, p=0.002, per-run
  alternated A/B against `fe8c437`, x6). That is below NP-46's base
  (796.5 ns, before the lock-free parse cache). NP-47 cut the statement
  from 70 to 45 allocations, which is what the runtime's allocator locks
  were queuing on. Not re-run on Linux hardware. Original entry:
  NP-46's lock-free parse cache made this benchmark 4-15% slower on the
  M3 (797 -> 914 ns), with the time in runtime-internal locks; the user
  kept the cache on 2026-12-15 because the statement's allocations were
  the bottleneck NP-47 would cut.

- **N-130** · raised `2026-1215-1253-neon-np45-expr-funcs` · closed
  2026-12-15, `2026-1215-1407-n130-np45-pg17-checks`. **NP-45's Postgres
  17 checks ran**, on the Apple M3 against `bytdb-pg17` (PG 17.11).
  **The difftest corpus:** 54 of 55 files passed at once.
  `9r_expr_funcs.sql` differed on one row: a jsonb scalar's integer
  subscript, which is older than NP-45 (the walk and the decode path both
  give NULL). That row is now pinned `@todo N-132` while the rest of the
  line is still compared, and the whole corpus passes. **The wire
  check:** a scratch pgx client sent 192 statements to three servers:
  head bytdbd (`7b683e7`), base bytdbd (`08ce005`, before NP-45) and
  PG17. Each statement ran in up to three modes: the simple protocol,
  the extended protocol with text results, and the extended protocol
  with binary results (539 runs). Each run compared values, column names
  and type classes. The statements covered:
  - the whole `9r` file;
  - 30,251 LIKE/ILIKE/NOT LIKE subject x pattern pairs (169 subjects, 179
    segment-shape, escape, non-ASCII and random patterns), and 4,225
    `~`/`~*` pairs;
  - regexp functions at every start 1-9 and occurrence 1-3 on multibyte
    text, under 14 flag sets;
  - 508 instants x 16 zones (DST edges, Lord Howe, Chatham, POSIX
    offsets, Etc/GMT), and 22 `to_char` templates;
  - 400 random jsonb documents (escaped, empty and non-ASCII keys)
    through every accessor, path, typeof and predicate, plus 31 constant
    needles and keys;
  - citext `replace`/`split_part` with regex metacharacters;
  - the column memo through joins, windows, grouping and DML;
  - the lexer: doubled quotes, a 10.8 KB literal and a 600-row VALUES;
  - 27 `$n`-parameter queries.

  **Head equals base on all 539 runs: no NP-45 regression.** 421 runs
  match PG17. The other 118 predate NP-45 and became N-132..N-139, plus
  a note on N-124 (AT TIME ZONE on a `timestamp`; fixed with N-124,
  2026-12-17). The three lines this
  item expected to differ all match PG17: the POSIX offset sign, `?` on
  a scalar string, and citext `split_part` past the end. The client was
  `/private/tmp/claude-501/s/146282618568/scratchpad/n130/client/main.go`
  (the scratchpad may be cleared).

- **N-116** · raised `2026-1213-2325-neon-phase5-np37-np38` · closed
  2026-12-14, `2026-1214-0917-n116-np38-measured`. **NP-38 measured and
  its tuple fuzz run finished.** Fuzz on `738abe4`: `FuzzTupleOrder` 60 s
  (21.8M execs) and `FuzzTupleRoundTrip` 60 s (3.2M execs), both clean,
  with no new crashers in `testdata`. benchstat n=6, `ed4bd2a` against
  `738abe4` on the Apple M3: the base tree was extracted with `git
  archive`, both sides' test binaries were built once, and they ran
  alternately in two rounds of `-count=3`. The baseline saved on
  2026-12-13 agreed with that fresh base within 1.5% (IndexScan 2.8%).
  pgwire's four `DLWire*` benchmarks were added to the item's list. The
  sql suite is -9.7% geomean time and -11.9% allocations. The plan's
  expectation held exactly: CountSum100k 299.9k -> 200.1k allocs (-16.5%
  time), GroupBy100k 747.4k -> 647.7k (-12.9%). HashJoin is 987.1k ->
  767.4k (-14.3%): 110k unread keys plus 110k fewer float boxes in
  `hashJoinKey`'s encode. IndexNLJoin is 1,092k -> 895k (-9.8%),
  CatalogAttributes200 6,236 -> 5,035 (-11.4%), and the point selects
  71 -> 69 allocs (-3.2%). TopN, StringAgg, InSubquery and the wire scans
  kept their allocation counts, because each names its key column. Their
  time fell 3–11%. Root: EngineGet -8.9% and 12 -> 11 allocs; the
  write paths lost 2–4 allocs each, with time flat to -2%. IndexScan
  -5.5..-7.2%. The full tables are in
  `ai_docs/plans/neon-relia-perf.md`, Phase 8 "Measured". Raised N-117:
  InSubquery's key is only named as `cust.id`, but the column mask
  ignores qualifiers.

- **N-081** · raised `2026-1201-2357-n069-interval-infinity-pg17` · closed
  2026-12-09, `2026-1209-1305-n081-server-version-17`. **bytdb advertises
  Postgres 17: `17.0 (bytdb)`, `server_version_num` 170000** (was 16).
  The user chose 17 and asked that
  16's catalog column names stay as aliases. Evidence came first: two scratch
  bytdbd builds, one reporting 16 and one reporting 17, each swept with psql
  17 over 100 meta-commands (plain and `+` forms). psql sent different
  queries for only five: `\l`, `\l+`, `\dO`, `\dO+` and `\dRs+`. `\dRs+`
  adds `pg_subscription.subfailover`, which bytdb already had. `\l` and `\dO`
  read 17's renamed `pg_database.datlocale` and `pg_collation.colllocale` and
  failed. Both catalogs now carry the 17 name in 17's position and the 16 name
  (`daticulocale`, `colliculocale`) as a trailing column, so psql 15 and 16
  (16 is Ubuntu 24.04's default client) still run `\l` and `\dO`. Against the
  rebuilt bytdbd, psql 17.11 and psql 16.15 each pass 93 of 100, the same as
  before. Four of the remaining seven are psql's "Did not find any ..." exits
  for empty `+` listings; the other three are older gaps, now N-110.
  Interactive psql 16 prints its "server major version 17" warning, as it
  would against a real 17. pg_dump 17 fails the same way at both versions
  (N-111). The case against 17 proved weak: bytdb already lacks MERGE (a 15
  feature) and the SQL/JSON constructors and IS JSON (16 features), so
  reporting 16 already overstated what bytdb supports. Tests:
  `sql/psql_test.go` runs `\l` and `\l+` in both spellings;
  `sql/testdata/psql17_catalog_lists.sql`
  recaptures `\dO`, `\dO+` and `\dRs+` at 17 and keeps their 16 forms as
  "(psql 16)" blocks (59 blocks); `sessinfo_test` expects 170000.
  `docs/gotchas.md` and `docs/features.md` name 17.

- **N-109** · raised `2026-1203-0834-benchmark-rerun-m3-readme-refresh` · closed
  2026-12-03, `2026-1203-0847-latency-suite-rerun-m3`. **`bench/run.sh` latency suite
  re-run on the Apple M3; `docs/benchmarks.md` and `docs/index.md` refreshed.**
  Run twice back to back (agreed within a few percent; `SyncAlways` fsync
  2.7 vs 2.3 ms). Published: embedded point read 2.5 µs, pgwire 25.5 µs,
  scan aggregate 10.5 ms (was 26.4 ms on the M1 Pro), Postgres 16.6 tmpfs
  115 µs reads, Redis 7.2.6 86 µs (host-sensitive: `redis-benchmark -c 1`
  confirms ~80 µs here). The harness pgwire listener moved off :55433 (the
  difftest `bytdb-pg17` port) to :55439; the Redis row label corrected to
  "no persistence" to match `run.sh`.
- **N-104** · raised `2026-1202-1534-n101-srf-window-definition` · closed
  2026-12-02, `2026-1202-2001-n103-n104-derived-tables-window-functions`. **ntile, percent_rank, cume_dist, and every aggregate
  as a window function.** `ntile(n)` reads n once, at the partition's
  first row (NULL makes the partition NULL; n < 1 is 22014, `argument of
  ntile must be greater than zero`), and gives the first rows%n buckets
  one row more, as `window_ntile` does. `percent_rank` and `cume_dist`
  read the row's peer group, double precision. All three ignore the
  frame. `string_agg`, `array_agg`, `bool_and/or`, `every` and `bit_*`
  now run as windows, and `FILTER` works with `OVER`: `ExWindow` carries
  `Sep` and `Filter` through the parser, walkExpr, binding, typing (with
  the grouped form's argument checks and FILTER's boolean check), the
  group-phase rewrite, the SRF check and EXPLAIN, and `assignAggFrame`
  gives the frame accumulators the grouped form's spec. An ORDER BY
  inside a window aggregate is still refused, with Postgres's own
  wording. The integer window slots (LAG/LEAD's offset, NTH_VALUE's n,
  ntile's count) now read an untyped literal as integer, as Postgres
  does. That also fixed `lag(v, $1)` under pgx's simple protocol, which
  sends a bound integer as `'2'` and got XX000 "window function offset
  must be an integer" (checked against the HEAD build). `pg_proc` lists
  the three new functions (`builtins_gen.go` regenerated against
  `bytdb-pg17`). Checked with `sql/window_dist_test.go`, the new corpus
  `9n_window_distribution.sql` against `bytdb-pg17`, FuzzExec seeds and a
  60 s run, the full suites, and `/verify` 13/13. Two pinned tests
  changed: TestAggregateErrors' window refusals became argument-check
  cases, and `lag(age, 'x')` now fails as Postgres does (invalid input
  syntax).

- **N-103** · raised `2026-1202-1516-n083-srf-grouped-nested` · closed
  2026-12-02, `2026-1202-2001-n103-n104-derived-tables-window-functions`. **A derived table inside a subquery reads the
  outer query.** `select x, (select count(*) from (select t2.n from t t2
  where t2.x = t.x) s) from t` now answers 1 2 | 1 2 | 2 1 | 3 1, as
  Postgres 17 does, in scalar, EXISTS, IN and ARRAY subqueries, through a
  derived table over a derived table, in a UNION arm, two levels down,
  in a view and in INSERT ... SELECT. Derived tables still hoist to
  statement CTEs at parse, but one hoisted from an expression subquery is
  marked `CTE.InSub` (`parser.subSelect`). When such a CTE fails to
  materialize with the statement's others, it is deferred
  (`vtab.deferred`) rather than failing the query. Each run of the
  subquery that reads it materializes it into its own copy of vtabs
  (`DB.withDeferred`, routed through `runSubSelect`), with the run's
  outer row, typed against the real enclosing scopes from its bound body
  (`CTE.Untyped`, `deferredBody`, cached per statement) and decorrelated
  as a subquery body is. Uncorrelated ones still materialize once. The
  typer derives a deferred CTE's shape where the subquery's FROM names it
  (`typer.typePending`), so Describe types `sum(s.y)` as bigint, and
  Describe's and EXPLAIN's `staticWith` skip a shape it cannot derive.
  One difference is left: Postgres does not compute a derived-table
  column the subquery never reads (`count(*)` over `select y / 0`),
  where bytdb computes every column. That holds for uncorrelated derived
  tables too. Checked with `sql/corr_derived_test.go` (shapes, the
  missing-column error, view, INSERT ... SELECT, prepared with a
  parameter, Describe, EXPLAIN), the new corpus
  `9m_correlated_derived_tables.sql` against `bytdb-pg17` (types
  included), FuzzExec seeds and a 60 s run, the full suites, and
  `/verify` 11/11 (column OIDs in extended mode).

- **N-100** · raised `2026-1202-1457-n099-jsonb-numeric-equality` · closed
  2026-12-02, `2026-1202-1930-n107-n108-n100-stars-jsonb-range`. **jsonb refuses numbers outside numeric's
  range.** `'1e131072'::jsonb`, `'{"a": [1e-16384]}'` and the like are now
  `value overflows numeric format` (22003), as in Postgres 17, on every
  write and cast path (`CanonJSONB` walks the decoded document). The check
  reads the limits off the text (`jsonNumberOverflows`, types.go) rather
  than building a 131072-digit value. Three limits apply: the exponent
  past INT_MAX/2, the scale as written past 16383 (trailing zeros count,
  so `1.0e-16383` and `100e-16385` overflow), and more than 131072 integer
  digits. 28 boundary cases were probed on `bytdb-pg17`. Probing turned up
  three related bugs, fixed here: `decimal.Parse` refused a zero with a
  large exponent (`'0e131073'::numeric` is 0 in Postgres; new
  `decimal.MaxExponent`); `jsonb_typeof`/`jsonb_array_length` decoded
  numbers as float64 and failed past 1e308 with "invalid input syntax";
  and a zero with a positive exponent printed as written past the ±1000
  output bound (now `0`). The decimal `FuzzParseString` harness also
  failed on `nAn` (NaN + -NaN is NaN, not 0, since N-051); it now skips
  non-finite values, and the crasher is kept as a seed. Checked with
  `jsonb_range_test.go` (the 28 cases, nested too; text check against
  `decimal.Parse`; a differential fuzz `FuzzJSONNumberRange`, 40 s),
  `TestParseZeroExponent`, `sql/jsonb_range_test.go`, the new corpus
  `9l_jsonb_number_range.sql` against `bytdb-pg17`, the full suites,
  short runs of `FuzzJSONBCanon`, `FuzzFormatJSONB` and `FuzzParseString`,
  and `/verify` 18/18 (wire 22003, a bound parameter too). Rows stored
  before the check keep their text. `docs/gotchas.md` notes that `json`,
  an alias here, takes the same range.

- **N-108** · raised `2026-1202-1930-n107-n108-n100-stars-jsonb-range` · closed 2026-12-02, `2026-1202-1930-n107-n108-n100-stars-jsonb-range`.
  **A bare `*` beside other select items parses.** `select *, count(*)
  over () as total from t limit 10`, `select 1, * from t`, `select *, *`
  and `select t2.*, * from ...` now answer as Postgres 17 does, column
  names included. The SELECT list parser takes `*` as an item anywhere
  (`SelectItem{Star: true}` with no table) and folds a lone `*` back into
  `Select.Star`, the form every consumer already reads. RETURNING, which
  shares `selectListItem`, still takes `*` only as its whole list.
  `scope.starTables` expands a star item over the table it names or,
  bare, over every FROM table, for `projectSelect` (plain, window, SRF,
  RETURNING and Describe paths) and `expandAggStars` (aggregates, N-107).
  The other star readers already treated any star item as unaligned. A
  FROM-less `select *, 1` keeps bytdb's `SELECT * requires a FROM clause`
  (Postgres: `SELECT * with no tables specified is not valid`). Checked
  with `sql/star_item_test.go` (values, column names, Describe, the
  lone-star parse), the new corpus `9k_bare_star_items.sql` against
  `bytdb-pg17`, FuzzExec seeds and a 45 s run, the full suites, and
  `/verify` 13/13.

- **N-107** · raised `2026-1202-1914-n106-n105-group-by-pk-outer-aggregates` · closed
  2026-12-02, `2026-1202-1930-n107-n108-n100-stars-jsonb-range`. **`*` and `t.*` work in an aggregate query.**
  `select u.*, count(o.oid) from u left join o on o.uid = u.id group by
  u.id` and `select * from u group by id` now answer as Postgres 17
  does, and `select * from u group by name` is 42803 for `u.id`.
  `expandAggStars` (agg.go) expands every star into table-qualified
  column items before `resolveAgg`, in `execSelectAgg`,
  `execSelectAggWindow`, describe and EXPLAIN, so GROUP BY and ORDER BY
  positions count the expanded columns, and the described columns match
  the rows. resolveAgg's own star refusals stay as a backstop.
  `TestSQLJoinErrors` pinned the old blanket refusal with `o.* ... group
  by o.id`, which is valid now; it uses `group by o.user_id` instead.
  Checked with `sql/group_star_test.go` (values with column names,
  errors, Describe, EXPLAIN), the new corpus `9j_aggregate_star.sql`
  against `bytdb-pg17`, FuzzExec seeds and a 45 s run, the full suites,
  and `/verify` 13/13 (field names checked in both modes). Raised N-108
  (bare `*` beside other items).

- **N-106** · raised `2026-1202-1857-n102-grouped-subquery` · closed
  2026-12-02, `2026-1202-1914-n106-n105-group-by-pk-outer-aggregates`. **GROUP BY a primary key makes the table's other
  columns readable.** `select u.id, u.name, count(o.oid) from u join o
  on o.uid = u.id group by u.id` now answers as in Postgres 17.
  `resolveAgg` appends, after the written keys, a dependent key for
  every column of a stored table whose whole primary key is among the
  plain-column GROUP BY keys (`aggQuery.addDependentKeys`); rewrite,
  `colKeys` (a subquery's outer reference) and the window-over-groups
  row read it like any key. Dependent keys stay out of the group's hash
  (`aggQuery.grouping`), take their value from the group's first row,
  and are not listed in EXPLAIN's Group Key. Postgres's limits hold and
  are pinned: a UNIQUE column, part of a composite key, `GROUP BY id+0`,
  a view or derived table, and a key equal through a join leave the
  columns ungrouped (42803). Checked with `sql/group_pk_test.go`, the
  new corpus file `9h_group_by_primary_key.sql` against `bytdb-pg17`
  (the two `@todo N-106` lines in `9g` now pass), FuzzExec seeds and a
  45 s run, the full root/pgwire/difftest suites, and `/verify` (23/23,
  simple and extended). Raised N-107 (`*` in an aggregate query).

- **N-102** · raised `2026-1202-1516-n083-srf-grouped-nested` · closed
  2026-12-02, `2026-1202-1857-n102-grouped-subquery`. **A subquery in an
  aggregate query reads the grouped columns.** `select x, (select
  count(*) from t t2 where t2.x = t.x) from t group by x` now answers
  1 2 | 2 1 | 3 1, as Postgres 17 does. The fix is a key map rather than
  a synthetic row: `aggScanGroups` ends by setting `exEnv.gkeys`
  (`aggQuery.colKeys`, each FROM ordinal to the GROUP BY key that is
  exactly that column, or -1), and `lookupVal` sends any read of that
  env's scope to `groupColVal`. That reads the key from `env.grp` in the
  plain group phase, or from the group row's key prefix in the
  window-over-groups phase. An ungrouped column, including one only an
  expression key covers (`group by x+1`), is Postgres's
  `subquery uses ungrouped column "t.n" from outer query`. The fix also
  closed two **silent wrong answers** in the window-over-groups path,
  which gave subqueries the group row (keys then aggregates) indexed by
  FROM ordinals. `select n, count(*), (select t.n), row_number() over ()
  from t group by n` read the count, and an ungrouped `(select t.x)` read
  the key. Along the way:
  the top-level grouping error now names the column as Postgres does
  (`column "t.n" must appear ...`, `scope.qualName`). pgwire maps both
  messages to 42803; the top-level one used to go out as XX000. The
  difftest `@todo` directive accepts N- IDs as well as D- IDs. One
  difference stays, documented in `docs/gotchas.md` and pinned `@bytdb`
  in the new corpus file `9g_grouped_subquery.sql`: the error is raised
  when the reference evaluates, so one that never evaluates (zero
  groups, a WHERE that drops every row) does not fail. Raised N-105 and
  N-106.

- **N-101** · raised `2026-1202-1516-n083-srf-grouped-nested` · closed
  2026-12-02, `2026-1202-1534-n101-srf-window-definition`. **Set functions in a window's PARTITION BY or
  ORDER BY.** They now expand the rows before any window runs, as
  Postgres's ProjectSet below the WindowAgg does, so every window of the
  query sees the expanded rows. `winSRFInputs` (new `sql/srf_window.go`)
  collects the distinct definition expressions that hold a set function,
  appends one column per expression to each expanded row, and rewrites
  the definitions to read those columns (`exOrd`), so `computeWindow`
  needed no change. Matching follows Postgres's `split_pathtarget_at_srfs`:
  a select-list or ORDER BY subexpression equal to a *whole* definition
  expression reads its column (`generate_series(1, 2) + 1` beside
  `PARTITION BY generate_series(1, 2)` stays 8 rows over 4), and a call
  of its own expands again above the windows (beside `PARTITION BY
  generate_series(1, 2) + x`, a bare `generate_series(1, 2)` item makes
  16). Matching is by `exprKey`, then structural equality. The
  aggregate-with-window path expands the group rows HAVING kept, between
  the Agg and the WindowAgg, and rewrites `q.outs`/`q.sorts` keeping
  their pointer sharing (`matchWindowInputs`). The placement check no
  longer counts a set function in a window's definition as sitting
  under the CASE/COALESCE/aggregate around the window call
  (`srfOutsideWindows`). The frame-offset refusal stays, as in Postgres.
  `errSRFUnsupported` lost its last caller and was removed (staticcheck);
  pgwire still maps its message to 0A000, because the pinned release
  produces it. EXPLAIN draws the definitions' ProjectSet levels below the
  WindowAgg and counts the levels above after matching. Tests:
  `TestSRFWindowDefinition` (34 PG17 answers plus 6 EXPLAIN shapes,
  a prepared statement run three times, a view, and column names and
  types), new `TestSRFPlacement` cases (frame offsets, CASE around and
  inside a definition), `TestSRFRowBudget` (row and group expansions are
  charged), two FuzzExec seeds (90s clean, 2.7M execs). New corpus
  `9f_srf_window_definition.sql` (53 statements); `9e`'s `@bytdb` line
  now passes. The whole corpus passes against PG17. Raised N-104.

- **N-083** · raised `2026-1202-0152-n077-set-returning-functions` · closed
  2026-12-02, `2026-1202-1516-n083-srf-grouped-nested` (implicit LATERAL earlier the same day,
  `2026-1202-1339-n083-srf-lateral`). **Set-returning functions where
  Postgres allows them and bytdb refused them (0A000).** All four of
  N-077's placements now work. The derived-table rewrite this item
  suggested was not used, because derived tables are hoisted
  uncorrelated CTEs and the rewrite would break a correlated subquery
  that aggregates and expands. Expansion happens in the executor
  instead. `srfSet` (srf.go) rewrites the calls of a list of
  expressions into `exSRFRef` slots and stacks them by nesting depth.
  Each depth steps in lock-step, the innermost first, and each of its
  rows runs the next level (Postgres's stacked ProjectSet; PG17 confirms
  that calls of one depth share a level wherever they sit). The
  aggregate path (`execSelectAgg`), the aggregate-with-window path and
  the window path expand their finished rows (after HAVING and windows)
  through `srfExpand`. ORDER BY, OFFSET and LIMIT then apply to the
  expanded rows, as `sortOffsetProject` already did for plain SELECT.
  A sort key that is an output (`ORDER BY 1`) reads that column rather
  than stepping a second copy (`aggQuery.groupSRFs`). GROUP BY's calls
  expand each joined row before grouping (`aggScanGroups`), and a select
  item equal to the key reads the key. EXPLAIN draws one ProjectSet per
  level, above Agg/WindowAgg, or below the Agg for GROUP BY. The
  CASE/COALESCE/aggregate/window refusals now carry Postgres's "move it
  into a LATERAL FROM item" hint. A set function in a window's frame
  offset is refused as Postgres refuses it ("not allowed in window
  definitions"). One in a window's PARTITION BY or ORDER BY is still
  refused (raised as N-101). Tests: `TestSRFGroupedNested` (41
  statements, each PG17's answer, plus prepared, view and hint checks),
  `TestSRFPlacement`, `TestSRFRowBudget` (expanded aggregate and window
  rows are charged; a GROUP BY expansion streams), FuzzExec seeds (90s
  clean). New corpus `9e_srf_grouped_nested.sql` (58 statements);
  `90_srf.sql` lost its two `@bytdb` lines. The whole corpus passes
  against PG17. Raised N-101, N-102 and N-103 (the last two are
  unrelated gaps hit while probing correlated cases).

- **N-099** · raised `2026-1202-1322-n097-n082-n098-subscripts-window-jsonb` · closed
  2026-12-02, `2026-1202-1457-n099-jsonb-numeric-equality`. **jsonb numbers
  compared as text.** The user chose the citext approach (a runtime type)
  over normalizing the stored numbers (which would print `1.50` as `1.5`)
  and over documenting the gap. A new leaf package `jsonb` holds `Doc`
  (root alias `bytdb.JSONB`): the canonical text with numbers as written,
  compared by `Key`, which rewrites only the numbers, one spelling per
  value. `Key` is a single scan that allocates nothing when the numbers
  are already in that form. It is fuzzed against `big.Rat` (`FuzzKey`,
  now in the nightly CI matrix). The tuple encoding keeps `tagString` for
  both forms: keys hold `Key`, stored values the text. So every jsonb
  value written before N-099, and every key whose numbers were already in
  key form, reads back byte for byte. jsonb is key-lossy now (a
  primary-key jsonb is also written into the row value), and
  `decodeRowCols` decodes jsonb columns through `tuple.DecodeOneJSONB`,
  with the same allocations and no measurable cost. **Persisted data:**
  descriptor versions are now per table (`descVersionFor`). A table with
  jsonb in a primary key or index is version 2, and Open rewrites such a
  table's changed keys once (`jsonb_migrate.go`). A collision fails Open
  and names both rows. Checked against a database written by the released
  v0.26.0, and v0.26.0 refuses the upgraded file with "upgrade bytdb".
  Sequences and tables without a jsonb key stay at version 1. **API
  change:** Go query values for jsonb are `bytdb.JSONB`, no longer
  `string`. `Row.String`, the stdlib driver and the wire are unchanged.
  `@>` already compared numbers numerically (`jsonbEqual`), so the
  item's guess about it was wrong. Also fixed on the way: a jsonb
  DEFAULT stored as `null` (`renderLit`), a jsonb-to-jsonb ALTER default,
  and ALTER COLUMN jsonb to text now gives the output form. Tests:
  `jsonb/jsonb_test.go`, tuple `TestJSONBForms` and fuzz seeds,
  `jsonb_migrate_test.go` (upgrade, collision, version stamp),
  `sql/jsonb_equality_test.go` (including bound arguments and foreign
  keys), and corpus `9d_jsonb_numeric_equality.sql`, which differs on
  most lines against the old code and passes against PG17, as does the
  whole corpus. Checked over the wire with pgx. jsonb ordering is still
  bytewise, now listed in the gotchas. Raised N-100.

- **N-098** · raised `2026-1202-1301-n087-n084-n080-names-arrays-ts` · closed
  2026-12-02, `2026-1202-1417-n098-jsonb-output-form`. **jsonb printed
  compact; Postgres puts spaces in.** The user chose option (a): render
  Postgres's form only on output. The stored canonical text, its
  equality and index keys, and the Go API's values are unchanged, so
  nothing persisted needs migrating. New root API
  `bytdb.AppendJSONB` / `FormatJSONB` (`jsonb_out.go`): a single-pass
  scanner over the canonical text that adds a space after `:` and `,`,
  orders keys by byte length then bytes, prints numbers as numeric does
  (`1e3` is `1000`, `-0.0` is `0.0`, `1.50` stays) and escapes strings
  as escape_json does (U+2028 raw, other control characters as lowercase
  `\u00xx`). It allocates nothing once the caller's buffer has grown
  (about 550 ns for a 300-byte record that needs reordering). Wired in at
  pgwire text and binary, `typedText` (`::text`, assignment to text,
  array elements, aggregates), `textArg` (concat, format), `->>` and
  `#>>` of a container or number, `ValueOutText` (DETAIL) and the stdlib
  driver. The CLI keeps its own display. A number whose exponent is past
  ±1000 prints as written, so a few stored bytes cannot expand into
  thousands on every read. Tests: `jsonb_out_test.go` (PG17-confirmed
  cases, plus `FuzzFormatJSONB` against a decode-and-re-encode
  reference), `sql/jsonb_output_test.go`, and corpus `9c_jsonb_output.sql`,
  which fails with the change stashed. Checked over the wire with pgx
  (text, and binary forced) and with psql 17 from `bytdb-pg17`. pgwire
  now calls the new root API, so a `GOWORK=off` pgwire build waits on
  the next release. Docs: gotchas, features, stdlib, testing.

- **N-082** · raised `2026-1201-2357-n069-interval-infinity-pg17` · closed
  2026-12-02, `2026-1202-1322-n097-n082-n098-subscripts-window-jsonb`. **No named
  `WINDOW` clause.** It now parses. `selectCore` pre-scans its own depth-0
  tokens for `WINDOW name AS (…)`, parses the definitions first (later
  ones may build on earlier ones) into `parser.windows`, and skips the
  clause when the parse reaches it, so `OVER w` and `OVER (w …)` resolve
  while the select list parses and the frame is validated against the
  merged ORDER BY. The named window's expressions are shared with every
  call that uses it, so nothing downstream changed. PG17's rules and
  SQLSTATEs apply: an unknown window is 42704; overriding PARTITION BY or
  ORDER BY, copying a window with a frame through `OVER (w)`, and a
  duplicate name are 42P20. `selectStmt` and `queryExpr` restore the
  enclosing query's windows, so a subquery's names don't leak and the
  core's ORDER BY sees its own. Views and placeholders in a definition
  work. Tests: `sql/window_named_test.go`, corpus
  `9a_named_windows.sql`; docs/features.md has a paragraph. Found on the
  way, while checking it over the wire: **an untyped frame offset was
  refused** (`rows '1' preceding`: "frame starting offset must be an
  integer"), and pgx's simple protocol sends a bound integer exactly that
  way. The typing pass now types frame offsets: an untyped one reads as
  bigint for ROWS/GROUPS and as the ORDER BY key's type for RANGE (an
  interval for a date or timestamp key), as Postgres reads them
  (`TestFrameOffsetLiteral`).

- **N-097** · raised `2026-1202-1235-n093-builtin-catalog` · closed
  2026-12-02, `2026-1202-1322-n097-n082-n098-subscripts-window-jsonb`. **No array
  subscripts.** `e[i]` now evaluates (`sql/subscript.go`). The typing pass
  decides how a subscript indexes and records it on `ExIndex` (new `Kind`
  and `Elem`). A text[] value is 1-based, an index out of bounds or NULL
  gives NULL, and a constructor's element type comes back
  (`(array[1,2])[1] + 1` is 2). The catalog's oidvector/int2vector
  columns (`pg_proc.proargtypes`, `pg_index.indkey`, `pg_trigger.tgattr`)
  are 0-based and space-separated, and its int2[]/oid[] columns
  (`conkey`, `confkey`, `proallargtypes`) are 1-based; all of them give
  bigint, from a registry keyed by system-table column, so a stored table
  with the same names doesn't match. Subscripting any other type is
  42804 `cannot subscript type text because it does not support
  subscripting`, as in PG17, and a non-integer index is 42804 too. The
  column takes the subscripted expression's name (`a[1]` is `a`). The
  window/srf/bind rewrites keep the decision. psql 17's `\dfS abs
  bigint` now matches PG17 and is pinned in
  `sql/testdata/psql17_catalog_lists.sql`. Tests: `sql/subscript_test.go`,
  corpus `99_subscripts.sql`; three tests that pinned the old error now
  assert values.

- **N-080** · raised `2026-1201-1933-n078-typed-wire-params` · closed
  2026-12-02, `2026-1202-1301-n087-n084-n080-names-arrays-ts`. **Timestamp/integer
  mixes went the other way from Postgres.** (1) `now() > 5` is now 42883
  (`operator does not exist: timestamp with time zone > bigint`), and so
  is any date or timestamp against an integer written in the SQL, an
  integer expression or a CASE operand. The deliberate allowance for
  embedded callers, who bind a timestamp as int64 microseconds and a
  date as int64 days, is kept for values a placeholder was bound to:
  new `ExLit.Bound` and `Pred.Bound`, set by the binder, and a `bound`
  parameter on `compatible`. (2) Any value assigned to a text column now
  stores its text output, as Postgres's assignment cast does. The item
  was about timestamptz, but every non-text value was refused with
  "value does not fit column type": `5`, `true`, dates, numerics, uuid,
  interval, money, arrays. This covers INSERT VALUES and UPDATE SET (an
  `ExCast` to text for an expression, a constant converted at typing
  time), INSERT … SELECT (converted per column after the query, beside
  the money conversion), a `time.Time` argument, and a client-declared
  timestamptz parameter (checked over the wire with OID 1184).
  docs/gotchas.md is updated. Tests: `sql/assign_text_test.go`, corpus
  `98_assign_compare.sql`. Raised N-098 (jsonb spacing) on the way.

- **N-084** · raised `2026-1202-0152-n077-set-returning-functions` · closed
  2026-12-02, `2026-1202-1301-n087-n084-n080-names-arrays-ts`. **ARRAY expressions
  had no static type in the typing pass.** `typer.array` and `exprType`
  now type `ARRAY[…]` as text[], and `funcTypes["array"]` does the same
  for `ARRAY(SELECT …)`, which used to describe as text (OID 25). Both
  are OID 1009 on the wire now. Errors print the type
  (`function unnest(text[], text[]) does not exist`), `length(array[…])`
  is refused as in Postgres, and `pg_typeof` says text[]. Constructors of
  text, NULL and untyped elements now match PG17's type exactly, so two
  corpus `@notype` marks went (90_srf, 91_array_ctor). Non-text element
  types stay `@notype`, because Postgres says integer[], date[] and so
  on; docs/gotchas.md says so. `unnestTyp` still accepts `""` for
  untyped trees, and `arrayOperand`'s shape check was left in place
  (it is now redundant with the type check, and harmless). Tests:
  `TestArrayConstructorType`; checked over the wire.

- **N-087** · raised `2026-1202-0216-n085-n086-output-names` · closed
  2026-12-02, `2026-1202-1301-n087-n084-n080-names-arrays-ts`. **Implicit column
  names differed from Postgres, and difftest never compared names.**
  difftest now compares every column's `FieldDescription.Name`. Turned on,
  it found 85 differing statements, and none remain. `exprName` now
  follows Postgres's FigureColnameInternal: each rule gives a name and a
  strength (`figureName`, `sql/colnames.go`). A cast falls back to its
  type's grammar name (`castName`: int4, float8, bool, numeric, interval,
  timestamptz, varchar, bpchar, text for text[]) unless its operand has a
  real name. CASE takes its ELSE's real name, else `case`. A scalar
  subquery takes its output's name, and `ARRAY[…]` is `array`. The
  operators that lower to CASE (`IS [NOT] TRUE/FALSE`, `IS [NOT] DISTINCT
  FROM`, new `ExCase.OpLowered`) are `?column?`, and so is `-1::int`
  (new `ExCast.SignFold`; Postgres reads it as `-(1::int)`). Functions
  keep the name they were written with: `POSITION(a IN b)` parses to
  `position`, an alias of strpos (pg_proc gains position(text, text) and
  position(bit, bit)), `every` is a new `AggEvery` that runs as bool_and,
  and bit_length/octet_length over a bit resolve to internal `~bit`
  variants instead of being rewritten. `::timestamp with time zone` and
  `timestamp with time zone '…'` now record `timestamptz`. Tests:
  `sql/colnames_test.go` (Exec and Describe, RETURNING, views, ORDER BY
  by name), corpus `97_output_names.sql`; checked over the wire.

- **N-096** · raised `2026-1202-1235-n093-builtin-catalog` · closed
  2026-12-02, `2026-1202-1249-n094-n095-n096-sum-bytea-like-ops`. **The LIKE
  operators `~~ !~~ ~~* !~~*` lexed as two operators.** `scanOp` now
  reads them whole (longest operator first, as Postgres's lexer does),
  and `predOpFor` maps them to LIKE, NOT LIKE, ILIKE and NOT ILIKE, so
  they plan, push down and EXPLAIN as LIKE does. `~ ~5` (spaced) is
  still two bitwise NOTs. Found on the way, when regenerating let the
  generator probe `bytea ~~`: **bytea LIKE typed but failed at run
  time** ("pattern match requires text operands"). It now matches byte
  by byte (each byte a Latin-1 rune, so `_` is one byte), an untyped or
  placeholder pattern beside a bytea is bytea, and bytea ILIKE, the
  regex operators and `bytea LIKE text` are 42883 at prepare time with
  PG17's message (`patternPair`, `bytePatternPred`). pg_operator gains
  1207–1210, 1625–1628, 2016 and 2017; psql 17's `\doS ~~` lists them.
  Tests: `sql/like_ops_test.go`, corpus `30_lexer_parser.sql` and
  `75_functions.sql`; checked over the wire with pgx.

- **N-095** · raised `2026-1202-1235-n093-builtin-catalog` · closed
  2026-12-02, `2026-1202-1249-n094-n095-n096-sum-bytea-like-ops`. **`bytea ||
  bytea` concatenated the hex text.** It now joins the bytes and is
  bytea (`\x01 || \x02` is `\x0102`, OID 17), as Postgres's byteacat.
  The evaluator joins two `[]byte` (safe by runtime kind, because typing
  casts a bytea beside typed text to text), and `exprType` says bytea.
  An untyped literal, NULL or placeholder beside a bytea reads as bytea
  (`'\x01'::bytea || 'a'` is `\x0161`, `'abc' || bytea` is
  `\x61626301`, `$1` describes as bytea), while a typed text operand
  keeps text concatenation (`bytea || 'a'::text` is `\x01a`), all as
  PG17 gives them. Operator 2018 is in pg_operator after regenerating.
  Tests: `sql/bytea_concat_test.go`, corpus `75_functions.sql`; checked
  over the wire with pgx in both protocols.

- **N-094** · raised `2026-1202-1235-n093-builtin-catalog` · closed
  2026-12-02, `2026-1202-1249-n094-n095-n096-sum-bytea-like-ops`. **`sum(bigint)`
  was bigint, not numeric.** A SUM whose argument is known to be int8
  now totals as numeric, as Postgres's sum(int8) does, so it describes
  as numeric and sums past 2^63-1 (`sql/sumint8.go`). bytdb has one
  integer type in expressions, so "known int8" means a stored bigint
  column, a `::bigint`/`int8()` cast, a literal outside int4's range,
  or arithmetic, CASE, coalesce/abs/mod… and nextval over one of those.
  sum(int), sum(smallint), sum(1) and anything of unknown width keep
  the bigint total and its overflow. A CTE's, derived table's or view's
  columns carry no width (docs/gotchas.md, corpus `@bytdb`). The
  accumulator keeps adding int64s and folds into the exact total only
  on overflow. The legacy column item, the expression argument,
  HAVING, window frames, the correlated single-aggregate path and the
  typing pass all go through `sumArgType`. Found on the way:
  **`pg_typeof(sum(x))` returned one row per input row**, because the
  typing pass folded the whole call to a literal and the aggregate
  vanished; over an aggregate or window call it now becomes
  `pg_typeof~static`, which keeps the call. `sum(bigint)` (oid 2107) is
  in pg_proc after regenerating. Tests: `sql/sumint8_test.go`,
  `TestSumOverflow` (now through a CTE), corpus `85_int_width.sql`;
  difftest against PG17 passes.

- **N-093** · raised `2026-1202-1127-n091-psql-catalog-lists` · closed
  2026-12-02, `2026-1202-1235-n093-builtin-catalog`. **Built-in functions, casts and operators
  were not catalogued.** The user chose all three (functions, operators,
  casts). `pg_proc`, `pg_operator` and `pg_cast` now list Postgres 17's
  own rows for what bytdb accepts: 456 functions (aggregates and window
  functions included), 389 operators, 137 casts, in a generated
  `sql/builtins_gen.go`. `TestGenerateBuiltins`
  (`BYTDB_GEN_BUILTINS=bytdb-pg17`) reads PG17's candidates through
  `docker exec psql` (1665 functions, 430 operators, 137 casts over
  types bytdb's pg_type lists). It probes each one in bytdb (a call on
  typed NULLs, polymorphic positions bound to text or bigint) and keeps
  it when it types with the same result type class. A review run with
  sample values led to 8 hand exclusions (text[] `@>`/`<@` run jsonb
  containment; the 6 record operators: bytdb has no record values).
  `TestBuiltinCatalog` re-probes every row on each test run.
  pg_get_functiondef renders from the row (`functionDef`), and the
  generator checks that against PG17's text for every function, keeping
  SQL-standard bodies verbatim. pg_get_function_arguments,
  _identity_arguments and _result are Postgres's strings. Also:
  pg_language (internal, c, sql), pg_description (functions',
  operators' and languages' descriptions; `obj_description` moved into
  the typed registry so `$1` binds as bigint), pg_type gains the 8 reg*
  types and 8 pseudo-types, `format_type` prints them and `format_type(0)`
  is `-`, regproc/regprocedure/regoper/regoperator resolve and print names
  (ambiguous names 42725; output qualified when overloaded, as in PG17),
  and pg_get_functiondef of an aggregate raises 42809. Found on the way:
  **function-style casts** did not exist (`date(ts)`, `int8(x)`,
  `"numeric"(5)`; a one-argument call named after a pg_type name, column
  named after the call), nor **quoted function names** (`"int8"(x)`), and
  **quote_ident skipped the 63 column-name keywords** (`overlay`, `time`,
  `values` ...), which Postgres quotes. psql 17 against bytdbd: `\sf now`,
  `\df now`, `\dfS abs`, `\dfS+ now`, `\dLS`, `\doS ?&`, `\dC` match PG17. A
  67-command sweep passes everything except `\dfS abs bigint` (N-097).
  `\dfS` (456 rows) and `\doS` (389) are line for line PG17's. `\dC` (137)
  is too, except the 9 casts whose function applies a typmod
  (`numeric(numeric, integer)`), which bytdb cannot call: their
  Function is empty. Tests: `sql/builtins_test.go`,
  `sql/builtins_gen_test.go`, the psql listing file (new `@row`/`@has`
  directives), difftest `96_builtin_catalog.sql` (matches PG17), pgx
  /verify in three modes. Raised N-094 to N-097 from the generator's drops.
  Commit `5943dcc`.

- **N-092** · raised `2026-1202-1127-n091-psql-catalog-lists` · closed
  2026-12-02, `2026-1202-1152-n092-reg-types-io`. **Text input and output of the `reg*` types other than
  regclass.** New `sql/regtypes.go`: `regIn` and `regOut` for all eight
  types, resolved against the rows `pg_type`, `pg_namespace` and
  `pg_roles` list (built once, so a name resolves exactly when the
  catalog shows it). regtype input follows Postgres's type grammar,
  reusing the SQL lexer: pg_type names, SQL's keywords only when
  unquoted and unqualified (`'"integer"'` and `'pg_catalog.integer'`
  miss, as in Postgres), `double precision`,
  `character varying`, `bit varying`, `timestamp [(p)] with[out] time
  zone`, `float(p)` (real up to 24 bits), `interval <fields>`, typmods
  dropped, `[]`/`[n]` bounds, `[db.]schema.` qualifiers. regnamespace,
  regrole, regproc and regoper split names like SplitIdentifierString,
  and regprocedure/regoperator use parseNameAndArgTypes's rules
  (parentheses, argument types, NONE, operator arity). pg_proc and
  pg_operator are empty (N-093), so those four parse and then report
  the name missing. `-` is oid 0 on input, and oid 0 prints as `-`
  (`0` for the operator types). That also fixes `0::regclass`, which
  printed `0`. The top-level output rewrite (`regclassOutputs` ->
  `regOutputs`) covers every reg* cast and the `to_reg*` calls, so
  `select to_regclass('t')` prints `t` and no longer an oid. New
  `to_regtype`, `to_regnamespace`, `to_regrole`, `to_regproc`,
  `to_regprocedure`, `to_regoper`, `to_regoperator` (`to_regclass` now
  shares their code): NULL for soft errors, but grammar and
  too-many-dots errors raise (`errRegHard`), as PG17 does. pgwire maps
  the new wordings: 42704 type/role, 3F000 schema, 42601, 42602, 22P02,
  42P02, 54023, 0A000, 22023. Found by /verify: `$1::regtype` (and
  `$1::regclass` since D-51) described `$1` as bigint, so a bound name
  failed with 22P02 `bad integer parameter`. A placeholder under a reg*
  cast is now untyped (OID 0, as in D-25), so drivers send a name or an
  int in its text form, as they do for Postgres's reg* OIDs. Tests:
  `sql/regtypes_test.go` (expectations from PG17), the SQLSTATE table,
  difftest `95_regtypes.sql` (matches PG17), /verify over pgx in simple
  and extended modes, and psql 17's `\sf now` (now Postgres's 42883),
  `\dX` and `\dT` against bytdbd. The column name of a cast on a
  literal (`?column?` vs `regtype`) is N-087's group (1). Commit
  `d508e3d`.

- **N-091** · raised `2026-1202-1036-n089-psql-catalog-gaps` · closed
  2026-12-02, `2026-1202-1127-n091-psql-catalog-lists`. **More psql 17 meta-commands failed on catalog
  gaps.** All of them print an empty list now, as on a fresh Postgres
  database: `\df \da \dT \dD \do \dC \dc \dL \dF \dFd \dFp \dFt \dy \dRs
  \des \dew \det \deu \drds \dl \lo_list \ddp \dX \dd \dO \dAc \dAf \dAo
  \dAp` and their `+` forms; `\dTS` and `\dT int*` list bytdb's types.
  25 empty catalogs (`sql/syscat_psql.go`, Postgres's oids); pg_type
  gains `typrelid`, `typelem`/`typarray` (text[] ↔ text) and the domain
  columns; pg_collation gains `\dO`'s columns. `tableoid` is an ordinary
  last column on pg_class, pg_type, pg_constraint and nine empty
  catalogs (no hidden columns; it shows in `SELECT *`). New functions:
  the `*_is_visible` family, `getdatabaseencoding`,
  `pg_char_to_encoding` (`pg_encoding_to_char` now uses the same
  table), `pg_get_function_*` (NULL), `pg_options_to_table` (two
  lock-step calls, `compositeSRFs`). Found on the way: **`format()` did
  not exist** (added with `quote_literal`/`quote_nullable`, Postgres's
  errors), **`pg_catalog.`-qualified aggregates and window functions
  failed** (`pg_catalog.string_agg` in `\dAf`, `pg_catalog.count(*)` a
  syntax error), and `concat` rendered money as cents. The 55 queries
  are pinned in `sql/testdata/psql17_catalog_lists.sql` with PG17's
  headers (`TestPsqlCatalogLists`, Describe checked too); difftest
  `94_format.sql` matches PG17; psql 17 sweep 88/89 (only `\sf`, now
  N-092/N-093); /verify over pgx in three modes. Commit `9d10ea4`.

- **N-090** · raised `2026-1202-1024-n088-array-concat` · closed
  2026-12-02, `2026-1202-1059-n090-array-funcs`. **No array functions beyond `array_to_string` and
  `array_length`.** Added `array_cat`, `array_append`, `array_prepend`,
  `array_remove`, `array_position` (with its optional start) and
  `cardinality`, typed by `typer.arrayFunc` (`sql/arrayfuncs.go`) with
  Postgres's polymorphic rules: each position takes an array or an
  element, one element type is resolved across them with ||'s widening,
  and an untyped argument is an array literal in an array position and
  an element of the array's type in an element position (text when both
  are untyped). So `array_append(tags, 'c')` is `{…,c}` and
  `array_append(tags, NULL)` appends a NULL, where `tags || 'c'` and
  `tags || NULL` read them as arrays. The concatenating three type into
  the N-088 `ExArith` array kinds; the new `ExArith.Fn` keeps the call's
  name for the column, EXPLAIN and re-typing (`arrayConcat` was split
  into `arrayArg`/`unifyArrayArgs`/`concatArrays` to share it).
  `array_remove`/`array_position` compare with the element type's
  equality, NULL matching NULL: text arrays by text, any other element
  type through a per-type variant (`array_remove~numeric`) that parses
  elements back, so `array_remove(ARRAY[1.50, 2], 1.5)` is `{2}`. New
  errors: `could not determine polymorphic type…` (42804,
  `cardinality('{a}')`) and `initial position must not be null` (22004).
  Found and fixed on the way: **a window's ORDER BY was never typed**
  (`typer.expr`'s `ExWindow` case), so `array_cat` there was an unknown
  function at run time and `over (order by tags || tags)` sorted joined
  text; `over (order by name/0)` is now 42883 at prepare, as in
  Postgres (`TestWindowErrors` updated). psql 17's `\sv` works and its
  query is pinned in `sql/psql_test.go`; `sql/arrayfuncs_test.go` and
  difftest corpus `93_array_funcs.sql` (green on PG17, whole corpus)
  hold the PG17-checked cases; FuzzExec seeds added (60 s, clean).
  pgx (simple, exec, prepared) agrees: placeholders describe as text,
  text[] and int8, errors carry 42804/22004/42883. Commit `c20b0d7`.
  Divergences left: bytdb names an integer literal's array `bigint[]`
  (`integer[]` in PG), `array_position`'s start takes a bigint (PG:
  integer only), no multi-dimensional arrays.

- **N-089** · raised `2026-1202-1024-n088-array-concat` · closed
  2026-12-02, `2026-1202-1036-n089-psql-catalog-gaps`. **psql 17's `\l+`, `\dp` and `\dx`
  failed on catalog gaps.** Added `pg_tablespace` (`pg_default` 1663,
  `pg_global` 1664), `pg_database.dattablespace`, `pg_extension` (empty:
  CREATE EXTENSION is a no-op; plpgsql left out, as bytdb has none;
  regclass 3079), `pg_class.relacl` and `pg_attribute.attacl` (text[],
  NULL: no GRANT), and the functions `pg_has_role` (true) and
  `pg_database_size` (0, like the other size functions). `datacl` is
  text[] now (was text). A sweep of psql 17 meta-commands found three
  more, fixed here: `\db+` (`pg_tablespace_location` '',
  `pg_tablespace_size` 0), `\dn+` (`pg_namespace.nspacl`) and `\d
  <sequence>` (`pg_depend`, empty: OWNED BY a column is refused). The
  six queries are pinned verbatim in `sql/psql_test.go` (each fails
  without the fix); psql 17 from `bytdb-pg17` and /verify over pgx
  (simple, exec, prepared: ACL columns OID 1009) agree; difftest green
  on PG17. Commit `e66e4b7`. The sweep's other failures are N-091;
  `\sv` is N-090.

- **N-088** · raised `2026-1202-0233-n079-array-typed-elements` · closed
  2026-12-02, `2026-1202-1024-n088-array-concat`. **`||` on arrays concatenated their text.** With an
  array on either side, `||` is now Postgres's array operator, decided
  in the typing pass (`typer.arrayConcat`, `sql/arrayconcat.go`) and
  recorded as three new `ExArith` kinds: array `||` array is array_cat
  (`tags || tags` is `{a,b,a,b}`), array `||` element array_append
  (`tags || s` is `{a,b,x}`), element `||` array array_prepend. They
  are not NULL-strict, as in Postgres: a NULL array yields the other
  side, `NULL::text[] || NULL::text` is `{NULL}`. An array operand is
  a text[]-typed expression, an `ARRAY[…]`, or `ARRAY(SELECT …)` (the
  constructors by shape until N-084). **Correction to the item:**
  Postgres does not append for `tags || 'c'`; it reads an untyped
  literal beside an array as an array and fails with 22P02 `malformed
  array literal: "c"` (checked on PG17), so bytdb does too; `tags ||
  '{c}'` concatenates, `tags || NULL` is `tags`, and only a typed value
  appends (`'c'::text`, a text column, CASE/coalesce over literals). An
  element must share the array's element type after the set-operation
  widening, otherwise 42883 (`text[] || bigint`); citext counts as
  text. Non-text constructors work too: `array[1, 2] || 3` is
  `{1,2,3}`, the element renders through `ExArith.Elem`
  (`array[true] || false` is `{t,f}`), and a constructor's elements
  widen to a wider element (`array[1.50] || 2::float8` is `{1.5,2}`).
  The result is described as text[] (OID 1009; it was text).
  Rewriters in params/srf/window now copy `ExArith` whole, so `Elem`
  survives. pgwire maps `malformed array literal` to 22P02 (it was
  XX000). **Found by verifying:** psql 17's `\d+` sends `c.reloptions
  || ARRAY(SELECT … unnest(tc.reloptions))`; with `reloptions` typed
  text, that had only worked because `||` was NULL-strict and skipped
  the subquery, and it now failed with `function unnest(text) does not
  exist`. `pg_class.reloptions` is text[] now, as in Postgres
  (`TestPsqlDescribeTableVerbose`). Tests: `sql/arrayconcat_test.go`,
  corpus `92_array_concat.sql` (whole difftest corpus green against
  PG17; mutation-checked: disabling the typing hook fails 30
  comparisons), /verify over pgwire with pgx in simple, exec and
  prepared modes (OID 1009, `$1` described as text[], binary decode,
  22P02/42883 on the wire), and psql 17's `\dt \d \d+ \l \du \dn \di`.
  docs/features.md (text[] section) and docs/gotchas.md updated. Raised
  N-089, N-090.

- **N-079** · raised `2026-1201-1933-n078-typed-wire-params` · closed
  2026-12-02, `2026-1202-0233-n079-array-typed-elements`. **`array[…]` over non-text elements rendered their
  runtime values.** Each element now renders through its type's output
  function, as array_out does: `select array[now()]` is
  `{"2026-12-02 08:25:31.909809+00"}`, a date `{2024-03-05}`, a uuid
  its text, money `{$1.50}`, booleans `{t,f}` (array_out's spelling,
  not `::text`'s). The typed bind pass (`typer.array`,
  `sql/arraytype.go`) types the elements and resolves one element type
  by the set-operation rules (setOpTypes, Postgres's
  select_common_type): an untyped literal or placeholder takes the
  typed element's type (`array[date '2024-03-05', '2024-3-6']` is two
  dates, and Describe types `$1` beside a date as date), date widens to
  timestamp and integer to numeric to float8 by explicit casts, and
  unrelated types are refused with 42804 `ARRAY types bigint and boolean
  cannot be matched`. The resulting per-element types go in the new
  `ExArray.Types`, which the window, SRF and bind copies preserve.
  Evaluation renders through `arrayElemText` (typedText, IntervalStyle
  for intervals, a bound `time.Time` as its timestamp).
  `ARRAY(SELECT …)` renders by the column's type too (`ExSub.Typ`, or
  the executed result's type). One leniency is kept from the
  set-operation rules: a real text element beside a typed one is left
  as it is (`array['x'::text, 1]` is `{x,1}`), where Postgres refuses.
  The constructor is still described as text, not text[] (N-084). Also
  fixed: `ARRAY(SELECT c …)` and `EXISTS (SELECT c …)` over a citext
  column failed with `function array does not exist` (funcExpr's citext
  cast wrapped the subquery argument), and `array_length` was described
  as text. Tests: `sql/arraytype_test.go` (mutation-checked: dropping
  `Types` from the window or SRF copy fails it), corpus
  `91_array_ctor.sql` (whole difftest corpus green against PG17), and
  /verify over pgwire (simple and extended protocol, 42804 on the wire).
  docs/gotchas.md's non-text-array line updated. Raised N-088 (`||` on
  arrays).

- **N-086** · raised `2026-1202-0203-n075-pg-aggregate-column-names` · closed
  2026-12-02, `2026-1202-0216-n085-n086-output-names`. **CREATE VIEW refuses repeated output column
  names.** `execCreateView` runs `checkViewColumnNames` over the body's
  result columns: a repeated name is Postgres's 42701 `column "min"
  specified more than once`, even for identical expressions (`select a,
  a`) and for `*` over a join, all checked against PG17. This applies
  to CREATE OR REPLACE too. Postgres words that case `column "a" of
  relation "v" already exists`, with the same 42701; bytdb uses one
  wording for both. A refused replace keeps the old view. Correction to
  the item: bytdb refuses a view column list (`CREATE VIEW v (a, b)`),
  so `AS` is the way to rename. Stored views are untouched: one with
  repeated names (stored earlier, or through `Engine.CreateView`) still
  opens, `select *` reads it and a by-name reference is ambiguous.
  pgwire maps the new wording to 42701 (the `column "` prefix keeps
  `WITH query name … specified more than once` out). docs/features.md
  Views notes the rule. Tests: `sql/view_dup_cols_test.go` and an
  `errors_state_test.go` row. The root and pgwire suites, difftest,
  staticcheck and `/verify` (both protocols) pass.

- **N-085** · raised `2026-1202-0203-n075-pg-aggregate-column-names` · closed
  2026-12-02, `2026-1202-0216-n085-n086-output-names`. **ORDER BY (and GROUP BY) resolve implicit
  output names.** The new `outputByName` (`sql/exec.go`) applies
  Postgres's SQL92 rule (findTargetlistEntrySQL92): a bare name matches
  every output column's name, the alias or the name the column was
  given (`count`, `upper`, `?column?`, `n` for `n::text`). In ORDER BY
  that match comes before FROM columns; GROUP BY keeps the FROM column
  first (D-52). Several outputs of one name are 42702
  `ORDER BY "x" is ambiguous` / `GROUP BY "x" is ambiguous` unless they
  are the same expression (`age, age`, `age, users.age`, two
  `count(*)`): `exprKey`, then structural equality for aggregates.
  Wired into plain/window SELECT (`buildSortKeys`, replacing the
  alias-only `aliasEntry`), aggregate SELECT (`resolveAgg`, with naming
  now shared through `aggOutputName`), and DISTINCT and UNION
  (`outputSortKeys`). Those two already matched implicit names but took
  the first match. A UNION's outputs are always distinct; DISTINCT
  compares items. Behaviour changes, all to PG17's answers:
  `select n::text … order by n` sorts as text; `select name as age, age
  … order by age` is now ambiguous (the alias used to win); `select
  u.id … join … order by id` now works. Tests:
  `sql/order_output_names_test.go` (28 statements, each answer taken
  from PG17). The root and pgwire suites, difftest against PG17,
  staticcheck v0.8.2 and `/verify` (simple and extended protocol, 42702
  on the wire) all pass. Raised N-087 (implicit names that still
  differ, and difftest not comparing names).

- **N-075** · raised `2026-1129-0033-n071-with-values-run-wrap` · closed
  2026-12-02, `2026-1202-0203-n075-pg-aggregate-column-names`. **Aggregate columns
  take Postgres's names.** The user chose to switch (over keeping
  `fn(arg)` and listing it in gotchas). An unaliased aggregate over a
  column or `*` is now named after its function alone (`count(*)` ->
  `count`, `sum(id)` -> `sum`), Postgres's FigureColname rule, in
  `aggQuery.resultCols` (`sql/agg.go`). The three aggregate paths now
  agree: over an expression (`exprName`), under DISTINCT, and as a
  window (`fnName`) were already bare. Before, `sum(id)` and
  `sum(id+0)` came back under different names. **Breaking for callers
  that read `count(*)`, `sum(x)` etc. by name**, so this needs a line
  in the next release notes. A stored view over `count(*)` now exposes
  `count`; views re-derive their columns at query time, so no
  migration is needed. Tests: `sql/agg_names_test.go` (each path,
  executed and Described; derived table, view; two `min`s sharing a
  name, `select *` works, a by-name read is ambiguous). Five older
  assertions were moved to the bare names. `/verify` over pgwire (simple
  and extended protocol, bound `$1` Describe): every case is named as
  in PG17. Raised N-085 (ORDER BY implicit names) and N-086 (CREATE
  VIEW duplicate names).

- **N-077** · raised `2026-1201-1155-n073-n074-integrity-detail-regexp-funcs` · closed
  2026-12-02, `2026-1202-0152-n077-set-returning-functions`. **Set-returning functions.** New
  `sql/srf.go`. A set function is a library entry whose `set` field
  opens an iterator; typing is the ordinary `typ` rule, and evaluating
  one as a scalar is Postgres's `set-returning function called in
  context that cannot accept a set`. Added: `generate_series` (bigint,
  numeric with addition's scale, timestamp + interval; a date bound
  reads as a timestamp; PG17's errors for a zero, NaN or infinite
  step), `unnest(text[])`, `regexp_matches` and
  `regexp_split_to_table` (and their citext versions). One lock-step
  runner (`srfRunner`, Postgres 10+'s ProjectSet rule) serves both
  placements. In FROM a call is a virtual table (`scopeTable.fn`):
  `AS g(c…)`, `WITH ORDINALITY`, multi-array `unnest(a, b)`, a scalar
  function as a one-row table, `pg_catalog.` qualified; its rows come
  per join run, streamed in the first step and held (row budget) in a
  later one, and its arguments read the enclosing query's row (psql's
  correlated `generate_series(0, array_upper(pr.prattrs, 1))`), so the
  subquery memo treats them as correlated. A typing error in a FROM
  function is raised only if the scan is built, which keeps psql's
  never-run catalog subqueries working. A reference to an earlier FROM
  item (implicit LATERAL) is refused, 0A000. In a plain SELECT's select
  list and ORDER BY, calls become `exSRFRef` placeholders and
  `execSelect` expands each joined row; ORDER BY, DISTINCT, LIMIT and
  OFFSET see the expanded rows; subqueries with one route to the full
  executor. Placement errors as Postgres words them (WHERE, JOIN
  conditions, HAVING, VALUES, UPDATE, CASE, COALESCE, aggregate and
  window arguments, top level of FROM); the placements Postgres allows
  and bytdb does not are N-083. EXPLAIN shows `Function Scan` and
  `ProjectSet`. pgwire maps 42725, 42P10, 42803, 0A000 and 22023 for
  the new messages. Also: FROM-function arguments are counted, bound,
  walked for views, sequences and drop dependencies; FuzzExec gained
  SRF seeds and a 100k row cap (a series' size is one literal away).
  Tests: `sql/srf_test.go` (~130 statements with PG17's answers),
  `corpus/90_srf.sql` (96 statements, matching PG17 live).

- **N-069** · raised `2026-1125-1326-n053-interval-money-citext-bit` · closed
  2026-12-01, `2026-1201-2357-n069-interval-infinity-pg17`. **Interval: Postgres
  17's infinity, and sql_standard input.** (2) and the styles closed
  earlier (`2026-1129-0021-n068-n069-citext-functions-interval-styles`,
  `2026-1201-1133-n055-n069-n072-sqlstd-interval-input-int-widths`:
  `SET intervalstyle` with all four styles, `to_char(interval, …)`,
  sql_standard's leading-sign input). **(1) The user chose Postgres
  17:** bytdb now has `'infinity'` / `'-infinity'` intervals, and the
  difftest corpus targets PG17. Measured first: the whole 26-file
  corpus already matched a postgres:17 except one entry (infinite
  timestamp subtraction), so the move cost nothing else. The
  infinities are 17's own representation (every field at its extreme,
  `interval.Infinity` / `NegInfinity`, re-exported as
  `bytdb.IntervalInfinity` / `IntervalNegInfinity`, plus
  `Interval.IsFinite` / `IsInf`). They are the extreme spans, so keys,
  order, wire binary and FromSpan needed nothing. Ported from PG17's
  timestamp.c / datetime.c / formatting.c: interval_in (the
  infinities, last field only), output in every style, typmod
  passthrough, `+ - * /` and unary minus with every ∞ − ∞ form 22008
  and finite results landing on the reserved fields 22008, finite ×
  ±Inf by span sign, timestamp ± interval, timestamp − timestamp and
  `age` with infinite sides (16's "cannot subtract infinite
  timestamps" is gone), timestamp − interval negating checked,
  justify_* and date_trunc passing infinities through, extract /
  date_part ±Infinity or NULL (`interval.ErrNoPart`), to_char NULL,
  isfinite, sum/avg counting infinities apart (mixed signs 22008), and
  RANGE frames' in_range special case. PG17 also changed interval
  input beyond infinity, and those changes came along: a unit word needs
  a number (`'hours 1 day'`, `'1 hours days'` are 22007), `ago` must
  be last, `at`/`on` are skipped (`'1 day at'` is a day), `mm` is
  minutes. Evidence: `interval/testdata/golden.tsv` re-captured from
  postgres:17.11 (11,050 cases, every operation × the infinities,
  all match; a PG16 re-capture still reproduced the old file byte for
  byte, and PG17 differed from it in 181 cases, all ported); new
  `corpus/89_interval_infinity.sql` (103 statements, every `@error`
  checked against PG17) and the flipped 81_interval entry, whole
  corpus green against PG17; `interval/infinity_test.go`,
  `tuple` `TestIntervalInfinityKeys`, `sql/interval_infinity_test.go`,
  `pgwire` `TestIntervalInfinityOverWire`; /verify over bytdbd with
  pgx (40 checks incl. restart). CI's difftest service is
  `postgres:17`; local PG17 is docker `bytdb-pg17` on :55433.
  pgx's own interval *text* codec cannot read `infinity`, or write
  -infinity (`--2562047788:00:-54.-775808`); binary is fine. That is
  the client's limitation, the same against Postgres. The
  `pgwire-released-pin` CI job stays red until the next release,
  since the new wire test needs this root. Raised N-081
  (`server_version`), N-082 (named WINDOW clause).

- **N-076** · raised `2026-1201-1105-btypedb-fuzz-oom-fix` · closed
  2026-12-01, `2026-1201-2317-n076-release-v0.26.0`. **Ship btypedb's
  WAL allocation fix: tag btypedb v0.11.1 and bump the pin.** Released
  with v0.26.0. btypedb `v0.11.1` is an annotated tag on `925a1af`
  (its tests green locally and in its CI on that commit). The root's
  pin moved in `ce3d301` (CI green; root tests also passed with
  `GOWORK=off`, so against the released btypedb), then `v0.26.0` was
  tagged there. `9487dc4` raised pgwire, bench and sql/difftest to
  bytdb v0.26.0 and btypedb v0.11.1, and `pgwire/v0.26.0` sits on it.
  All three build in the workspace and with `GOWORK=off`. pgwire's
  tests pass both ways, and `go install …/pgwire/cmd/bytdbd@v0.26.0`
  builds a binary that embeds btypedb v0.11.1. The v0.26.0 tag
  message names EXTRACT's type change under "Behavior changes"
  (numeric, so `decimal.Decimal` for an embedded caller; `date_part`
  stays `float64`), along with the int-width bounds (N-058, N-072), the
  63-byte identifier truncation and makeObjectName names (N-063).

- **N-078** · raised `2026-1201-1911-n065-extract-numeric` · closed
  2026-12-01, `2026-1201-1933-n078-typed-wire-params`. **A timestamp or date parameter over pgwire was
  typed bigint inside a function call.** Option (b), the complete fix.
  New `sql.TypedArg{Val, Type}` binds a value with a declared type:
  `binder.lit` sets `ExLit.Typ` on expression leaves, and `litItem`
  turns a typed bare `select $1` / `RETURNING $1` into an expression
  item so the column reports the type. In raw positions typed by a
  column (a Pred's value, INSERT and SET values) a typed finite
  timestamp or date becomes the `time.Time` it denotes, so coerceLit
  converts it for the column. Before, a timestamptz parameter stored
  into a date column became the year 4388158669, a date into a
  timestamptz column 1970-01-01 00:00:00.019787, and `where d = $1`
  matched nothing; psycopg sends every datetime as timestamptz. The
  infinities stay sentinels. Only types whose runtime form isn't text
  fix the type (`fixesType`): text, jsonb, money and text[] values stay
  adapting literals, as before and more leniently than Postgres
  (Npgsql and JDBC declare strings as text/varchar). A value not in its
  declared type's runtime form is an error. New
  `Stmt.DescribeParams(types)` types the statement under declared
  types, so `select $1` declared timestamptz describes OID 1184.
  `declareParams` reuses the binder with the placeholders as values
  (`keep`, which leaves LIMIT/OFFSET for Describe). pgwire maps OIDs
  with `typeForOID`. It describes with the client's Parse
  declarations (at Parse and in revalidate) and wraps every Bind value,
  NULL included, in a TypedArg of `paramOID(i)`. Also fixed:
  `branchType` let an untyped placeholder decide a branch type, so
  Describe called `coalesce($1, now())` text while execution, now
  working, sent timestamps (pgx: `cannot scan text (OID 25) into
  *time.Time`). The uuid's 16 bytes had read as bytea (`$1::text` was
  `\x550e…`) and are now uuid. Docs: features.md (Parameters).
  Tests: `sql/typed_arg_test.go` (expressions, select-list and
  RETURNING types, raw positions with a mutation check that reproduces
  the year-4388158669 date, EXPLAIN, mismatches, DescribeParams) and
  `pgwire/typed_param_test.go` (pgx's inferred flow, declared OIDs in
  both formats, column targets). It fails on the old code with the
  item's 42883. A probe against PG16 live matched 27 of 30 select
  shapes. Of the other three, `date - date` is int8 (OID 20) where
  Postgres says int4, bytdb's one integer type, and `$1 > 5` and
  `array[$1]` are N-080 and N-079, which predate this item. Of 3
  column-target inserts, 2 now match; the third (timestamptz into a
  text column) is N-080.
  /verify drove pgx's cache, describe, exec and simple modes and raw
  declared OIDs (timestamptz, date, uuid, text) against a served
  scratch db: 32 checks.

- **N-065** · raised `2026-1125-1326-n053-interval-money-citext-bit` · closed
  2026-12-01, `2026-1201-1911-n065-extract-numeric`. **EXTRACT is numeric, as in Postgres 14+.** The user
  chose numeric over a Non-goal (unlike N-052's `round(int)`): the
  printed values differed as well as the OID, e.g. `extract(second …)`
  is `5.000000` in Postgres and was `5` here. The parser lowers EXTRACT
  to its own `extract` function, not `date_part`, so the column is
  named `extract`. EXPLAIN prints `EXTRACT(year FROM ts)`. `extract`
  returns numeric (OID 1700, `decimal.Decimal` to a Go caller), and
  `date_part` stays float8. `sql/funcs.go` `timestampPart(…, numeric)`
  ports timestamptz_part_common for both functions. Seconds and
  milliseconds come at scale 6 and 3, epoch at scale 6, and julian as
  numeric division, `2458850.50000000000000000000`. A date resolves at
  typing to the internal `extract~date` variant (new
  `funcCall.variant`; `funcDisplayName` strips the `~suffix`).
  `dateExtract` ports extract_date: whole numbers, so a date's epoch is
  `1577836800`, and time-of-day units are 0A000. Intervals use the
  existing `interval.Interval.Extract`. date_part changed too: it now
  takes Postgres's unit spellings (new `interval.ExtractUnit`, so `y`,
  `hrs`, `mm`, `msec`, `j` and the 10-byte truncation work), follows
  Postgres for BC years (year 0 reads -1) and for decade, century,
  millennium and isoyear at ±infinity (±Infinity, not NULL), refuses
  `now`/`today` with 0A000, and names the type `timestamp with time
  zone` in unit errors. Evidence: `sql/difftest/corpus/88_extract.sql`
  (PG16, all pass, numeric compared as exact text), the `@notype` on
  75_functions' epoch query removed, and `sql/extract_test.go` (Go
  types, column names, EXPLAIN, the date variant through a view and a
  CTE). The `docs/gotchas.md` row was removed and `docs/features.md`
  updated. /verify over pgwire gave OID 1700 with `30.500000` in both
  formats and float8 for date_part, and turned up N-078.

- **N-063** · raised `2026-1120-1609-n060-multi-column-fk-default-name` · closed
  2026-12-01, `2026-1201-1849-n063-identifier-truncation`. **Identifiers aren't truncated to 63 bytes.** Generated
  names were done 2026-11-29 (`bytdb.MakeObjectName`). The user chose
  option (a) for written names: the lexer (`sql/lexer.go`
  `truncateIdent`) clips every identifier, quoted or not, to 63 bytes
  at a UTF-8 boundary, after case folding, with Postgres's
  `identifier "…" will be truncated to "…"`. pgwire classifies that as
  NOTICE 42622. The notices travel with the statement text: the parse
  cache keeps them with the tree, `DB.Exec`/`Session.Exec` put them
  ahead of `Result.Notice`, new `Stmt.Notice()` reports them for a
  prepared statement (its executions don't repeat them), and pgwire
  sends them before a simple-protocol statement runs and at Parse.
  Objects stored under longer names stay reachable: `ident.go`
  `resolveIdent` (exact, then the truncation of a long name, then the
  one legacy name over 63 bytes with that prefix; two such names
  resolve to neither) backs `ColIndex`/`ColIndexUnique`, `Index`, the
  CHECK+FK constraint namespace, and `resolveCatalogName` for tables,
  views and sequences as one namespace. The catalog search seeks to
  the truncated key's run instead of scanning, and costs nothing under
  60 bytes. Engine DDL then keys and compares by the stored spelling
  (RenameTable/Column/Index, alterDesc, DropTables/Column/Index/View,
  AddForeignKey records the parent's and columns' stored names,
  referencingFKs, sequences and the OCC allocator), and the SQL
  layer's column masks match truncations (a legacy column read as
  NULL before that fix). A new name that a legacy one answers to is
  refused (42P07) rather than shadowing it; renaming an object to its
  own truncation is how to migrate it. `clipUTF8` no longer backs up
  through invalid UTF-8 to an empty name. Docs: features.md
  (identifiers) and gotchas.md (legacy long names). Tests:
  `ident_test.go`, `sql/ident_trunc_test.go` (lexer, notice paths, a
  legacy battery, a legacy-vs-short differential over 27 query
  shapes, DDL), `pgwire/notice_test.go` `TestTruncationNotice`, and
  `sql/difftest/corpus/87_ident_truncation.sql` (matches PG16 live).
  /verify served a file written by the previous build (70-byte names)
  with the new one: 17 wire checks. Notice text and the 62-byte UTF-8
  cut match PG16 live. pgwire now calls `Stmt.Notice`, so its
  `GOWORK=off` build waits on the v0.26.0 release, as it already did
  for N-069.
- **N-074** · raised `2026-1129-0021-n068-n069-citext-functions-interval-styles` · closed
  2026-12-01, `2026-1201-1155-n073-n074-integrity-detail-regexp-funcs`. **No regexp_* functions.** New
  `sql/regexp_funcs.go`: `regexp_like`, `regexp_match`, `regexp_replace`
  (flags form and `start [, N [, flags]]` form, `\1`..`\9` `\&` `\\`),
  `regexp_split_to_array`, `regexp_count`, `regexp_instr`,
  `regexp_substr`, and the citext versions of match/replace/split
  (flag `i` unless `c`, via `citextCall`). The three things to settle:
  RE2 vs ARE is documented (backreferences and lookaround are 2201B,
  basic syntax `b` is 0A000, non-greedy preference is Perl's), and an
  all-greedy pattern matches leftmost-longest as Postgres's does
  (`a|ab` gives `ab`); the replacement syntax is expanded by
  `expandPGRepl`; the SRFs `regexp_matches` / `regexp_split_to_table`
  can't be done without set-returning functions, split off as N-077.
  The match loop is `setup_regexp_matches`' (an empty match right after
  a match counts, so `'baaac'` with `a*` has 4 matches, which Go's
  FindAll gives as 3), and a search from an offset keeps its left
  context (`^` only at the real start) by matching `(?s:.)(P)` from one
  character back. Flags: i c g n m s p w q x e t, per parse_re_flags.
  Also: the `~` operators now read `.` as matching a newline, Postgres's
  default (`E'a\nb' ~ 'a.b'` was false), and pgwire maps the regex
  errors to 2201B / 22023 / 0A000 (they were XX000). Tests:
  `sql/regexp_funcs_test.go` (~45 calls with PG16's answers, errors,
  Describe types, the pattern scanners) and
  `sql/difftest/corpus/86_regexp.sql` (~60 calls, matching PG16 live).
- **N-073** · raised `2026-1128-2347-n062-n066-error-object-fields-datetime-codes` · closed
  2026-12-01, `2026-1201-1155-n073-n074-integrity-detail-regexp-funcs`. **Integrity violations' DETAIL isn't
  Postgres's.** New `detail.go`: `ValueOutText` renders a value as its
  type's output function does (t/f, `\x` hex, `$5.00`, null), `KeyDetail`
  the `Key (a, b)=(1, x)` part, and `FailingRowDetail` the whole row,
  clipping each value at 64 bytes on a character boundary with `...`.
  Unique violations (insert and update, pk and index) say `Key (id)=(1)
  already exists.`; NOT NULL and CHECK (insert, update, ON CONFLICT DO
  UPDATE) say `Failing row contains (…).`; FK details gained their
  closing period and typed values (dates, money, bytea were
  `fmt.Sprint`). CREATE UNIQUE INDEX / ADD UNIQUE over duplicates is now
  Postgres's `could not create unique index "x"` (a 23505 naming the
  index as its constraint, `Key (a)=(x) is duplicated.`), where it was
  "existing rows violate unique index". `coerceRow` and the update loop
  now check NOT NULL after the whole row is coerced, in column order
  (Postgres's order; the update's choice of column was random with two
  nulls). pgwire sends a class-23 DETAIL only when there is a sentence,
  so `op: …` is gone and ADD CHECK has none, as in Postgres. jsonb keeps
  bytdb's compact text there, as everywhere. Tests: `detail_test.go`
  (renderer per type, clip edges incl. multi-byte, engine details and
  ordering), `pgwire/error_fields_test.go` (every class-23 case and a
  rich-type table, each DETAIL copied from PG16's output). Two tests
  that pinned the old texts were updated.
- **N-072** · raised `2026-1128-2124-n070-n057-n058-setop-types-caret-int-casts` · closed
  2026-12-01, `2026-1201-1133-n055-n069-n072-sqlstd-interval-input-int-widths`. **Columns declared INT or SMALLINT take any
  int64.** `bytdb.Column.IntBytes` (2 smallint, 4 integer, 0 bigint, the
  zero value, so old descriptors read as bigint; JSON `omitempty`, no
  format bump) records the declared width, from every spelling and the
  serials. `enforceTypmod` refuses a value outside it on every write
  (`integer out of range` / `smallint out of range`, 22003), and the
  typer gives quoted text int4in's message (`value "3000000000" is out
  of range for type integer`); a quoted DEFAULT is checked at CREATE,
  an unquoted one at insert, as in Postgres. `information_schema.columns`
  (data_type, udt_name, precision 16/32 bits) and `pg_attribute`
  (int2/int4, attlen) report the width, as does the CLI's `.schema`.
  ALTER COLUMN TYPE between widths rewrites nothing: widening publishes
  the descriptor, narrowing reads every row (22003 leaves the table as
  it was), and it is allowed on FK columns; a USING cast narrower than
  the target is a real conversion. Result and parameter OIDs stay int8,
  and an integer identity column is bounded by the column rather than
  its sequence (documented). Tests: `int_width_test.go` (engine: bounds,
  reopen, validation, ALTER without log growth), `sql/int_width_test.go`
  (every spelling's catalog rows, each write path's message, defaults,
  identity, ALTER), `pgwire/int_width_test.go` (22003 in three pgx
  modes) and `sql/difftest/corpus/85_int_width.sql` (matches PG16). Seven
  existing expectations moved from bigint to integer, as Postgres
  reports them. Wire check (`/verify`, across a bytdbd restart).
- **N-071** · raised `2026-1128-2124-n070-n057-n058-setop-types-caret-int-casts` · closed
  2026-11-29, `2026-1129-0033-n071-with-values-run-wrap`. **`WITH x AS (VALUES ...)`.**
  withStmt parses the body with `queryExpr`, the entry derived tables
  use, so it takes VALUES, a parenthesized set operation, and
  ORDER BY / LIMIT inside, as well as SELECT. Types flow through
  N-070's resolution (`VALUES (1, 'a'), (2.5, 'b')` is numeric, text).
  Tests: `sql/with_values_test.go` (rows, column names, types and
  Describe for five shapes; empty VALUES refused) and 2 difftest cases
  in `10_subqueries.sql`, unrun because no Postgres is reachable here.
  Wire check (`/verify`). `go test ./...` (root, pgwire) is clean.
- **N-068** · raised `2026-1125-1326-n053-interval-money-citext-bit` · closed
  2026-11-29, `2026-1129-0021-n068-n069-citext-functions-interval-styles`. **citext's
  case-insensitive function versions.** `typer.funcExpr` decides,
  before citext arguments become text, whether a call resolves to the
  extension's version (`citextCall`): at least one citext in the
  version's citext positions, the rest citext or untyped, which is
  Postgres's rule. So `strpos(c, 'X')` ignores case and `strpos(c,
  text_col)` doesn't. `citextRewrite` writes strpos and translate in
  plain functions, exactly as the extension defines them
  (`strpos(lower(a), lower(b))`, translate twice through
  lower(from)/upper(from)). replace and split_part go to internal
  `replace~ci` / `split_part~ci` evaluators (`~` can't be lexed into a
  name, and exprName/exprText strip the suffix, so the column stays
  `replace`). They follow the extension's regexp_* definitions: a
  quoted needle with the `i` flag, regexp_replace's `\&` and `\\`
  escapes, and split_part as an array subscript (0, negative or past
  the end is NULL). `translate()` itself is new (it didn't exist for
  text). The item's regexp_* versions can't be done, because bytdb has
  no regexp_* functions at all: raised as N-074. Tests:
  `sql/citext_funcs_test.go` (each function, NULLs, text-version
  resolution, column names, non-callable variants, Postgres's
  translate example) and 5 difftest cases in `83_citext.sql`, unrun
  because no Postgres is reachable here. Wire check (`/verify`). The
  gotchas row is rewritten (citext[] and regexp_* remain) and the
  `docs/features.md` type table updated.
- **N-067** · raised `2026-1125-1326-n053-interval-money-citext-bit` · closed
  2026-11-29, `2026-1129-0010-n063-n067-generated-names-bit-aggregates`. **bit_and / bit_or /
  bit_xor, and overlay().** Three new AggFuncs fold with the scalar
  operators (`&`, `|`, `#`): int64 bits, or bit strings of one length
  through `bitEval` (22026 otherwise). The result is the argument's
  type, `bit` for bit and varbit (sumAvgType and typer.aggType).
  aggArgCheck refuses other types with 42883. NULLs are skipped, and no
  input gives NULL. As with the other non-classic aggregates, they are
  not window functions. `overlay(s PLACING r FROM n [FOR m])` and the
  plain call form are parsed beside SUBSTRING/TRIM, and evaluate as
  Postgres's text_overlay over runes, which also serves bit strings,
  and over bytes for bytea. A start before 1 is 22011 (newly mapped in
  pgwire). Also added: a `::bytea` cast (it was "unsupported cast"), so
  an untyped replacement beside a bytea reads as one. Results match
  Postgres's documented examples (`Thomas`, `0111110101010101010`,
  `\x12020390`), plus negative and past-the-end positions and
  two's-complement integer folds. Tests: `sql/bit_agg_overlay_test.go`
  (values, types, Describe, refusals) and
  `TestBitAggOverlayOverWire` (pgx: binary bit results, 22011, 22026,
  42883). Wire check (`/verify`). Thirteen difftest cases are in
  `84_bit.sql`, unrun because no Postgres is reachable here. The
  gotchas row is removed and `docs/features.md` updated.
- **N-064** · raised `2026-1125-1326-n053-interval-money-citext-bit` · closed
  2026-11-29, `2026-1129-0003-n061-n064-range-frames-numeric-date`. **RANGE interval offsets
  over a date key.** resolveFrame accepts a date ORDER BY key with an
  interval offset (an untyped `'1 day'` reads as one, and an integer
  is refused as in Postgres). newFramer holds each date key as its
  midnight timestamp, which is what in_range_date_interval compares
  (date2timestamp both sides, then the timestamp version). The
  existing interval threshold is then exact, and no rounding toward
  the frame edge is needed: the item's worry applied only to comparing
  a computed threshold against day counts. Order and infinities are
  kept. A `$n` offset over a date key describes as interval. Tests in
  `sql/window_range_special_test.go`: 7 days, 36 hours each way (Jan 1
  12:00 lies between dates), a calendar month (Jan 31 + 1 mon = Feb
  29), DESC, NULL and infinity keys, the integer and negative-interval
  refusals, and Describe. The gotchas row is removed and
  `docs/features.md` updated. Two difftest cases are in
  `81_interval.sql`, unrun because no Postgres is reachable here;
  bytdb's answers were checked by hand.
- **N-061** · raised `2026-1120-1558-n051-numeric-nan-infinity` · closed
  2026-11-29, `2026-1129-0003-n061-n064-range-frames-numeric-date`. **RANGE offset frames on
  numeric, quoted offsets, special values.** resolveFrame accepts
  numeric keys. rangeOffset converts the offset to the key's family
  (Decimal for numeric, exactly from an integer; float64 for float8),
  reads a quoted offset as the key's type (`'Infinity'`), and refuses
  NaN, negative and `-Infinity` sizes with 22013. rangeEdge now
  binary-searches an in_range test (`rangeTest`, a value type),
  replacing the threshold comparison. sub and less are set as
  nodeWindowAgg sets them, flipped under DESC. For numeric and float8
  the test applies in_range_numeric_numeric's and
  in_range_float8_float8's rules: a NaN key against a NaN base, an
  infinite offset from the same-signed infinity takes in every non-NaN
  key, and otherwise exact Decimal or IEEE arithmetic. Integer,
  timestamp and interval keys compare against the saturating threshold
  as before. Every cell of the N-051 PG16 reference table (5 frames × 7
  rows) matches on numeric and float8 keys, in unit tests and over the
  wire (`/verify`, both protocols). Exactness is pinned: 0.1's frame up
  to 0.2 FOLLOWING excludes 0.30000000000000000001. A first version
  returned closures (4 allocations a row); as a value type, the new
  `BenchmarkWindowRangeFrame` (50k rows) shows allocations equal to
  HEAD on an int key and one fewer per row on a float8 key, with time
  within noise. `window_frame_test`'s `range 'x' preceding` now expects
  invalid integer input, which is what Postgres gives. Seven difftest
  cases are in `80_numeric_special.sql`, unrun because no Postgres is
  reachable here. `go test ./...`, gofmt, vet and staticcheck are
  clean. Documented in `docs/features.md`.
- **N-066** · raised `2026-1125-1326-n053-interval-money-citext-bit` · closed
  2026-11-28, `2026-1128-2347-n062-n066-error-object-fields-datetime-codes`. **Bad date/timestamp text is
  22007.** `pgwire/errors.go` maps `invalid input syntax for type date`
  and `… timestamp` to 22007, as interval already was. Beyond the item:
  text of the right shape with a field out of range (`'2024-13-01'`,
  `'2024-02-30'`, `'2023-02-29'`, `'… 25:00'`) is now Postgres's `date/time
  field value out of range`, 22008. ParseDate and ParseTimestamp spot
  it from Go's `*time.ParseError` ("month out of range"…). One test
  that pinned the syntax wording for `'2024-13-40'` now expects the
  overflow, and a malformed case keeps the syntax check. Tests:
  `datetime_range_test.go` (root: ParseDate/ParseTimestamp, syntax vs
  range), the second half of `pgwire/error_fields_test.go` (literals,
  casts, typed literals, insert values and bound text parameters, 22007
  vs 22008), and 5 difftest cases in `72_input_forms.sql`, unrun because
  no Postgres is reachable here. Documented in `docs/features.md`.
- **N-062** · raised `2026-1120-1609-n060-multi-column-fk-default-name` · closed
  2026-11-28, `2026-1128-2347-n062-n066-error-object-fields-datetime-codes`. **ErrorResponse carries the
  object fields.** For class 23 errors, `errorBody` lifts the error's
  `table`, `column` and `constraint` fields into `t`, `c` and `n`, plus
  `s` = public, instead of folding them into DETAIL as
  `table: p, constraint: …`. Other classes keep them in DETAIL. The CHECK
  row violation and the three FK violations (child insert, parent
  delete/update, ADD FOREIGN KEY validation) gained the fields. The
  table is the referencing one on both FK sides, as Postgres reports
  it. Also fixed: the child-side FK DETAIL named the parent's columns
  (`Key (id)=(99)`), and Postgres names the child's (`Key (pid)=(99)`).
  ADD FOREIGN KEY's DETAIL was "some row's key is not present" and is
  now Postgres's `Key (pid)=(42) is not present in table "p"`. Tests:
  `pgwire/error_fields_test.go` checks pgx's
  SchemaName/TableName/ColumnName/ConstraintName/Detail for 23505 (pkey,
  unique column, unique index), 23514 (insert, update, ADD CHECK), 23502
  (insert, update), 23503 (all three FK paths), and that 42P01, 42601 and
  42703 leave them empty. Wire check (`/verify`) agrees. `go test ./...`
  (root, pgwire, difftest parse), gofmt, vet and staticcheck are clean.
  Leftover DETAIL wording raised as N-073. Documented in
  `docs/features.md`.
- **N-058** · raised `2026-1117-2221-n050-numeric-small-coefficient` · closed
  2026-11-28, `2026-1128-2124-n070-n057-n058-setop-types-caret-int-casts`. **`::int4` / `::int2`
  casts range-check.** castVal's integer branch now checks the cast
  target's bounds (`narrowInt`) from every source kind, keeping int64
  storage. Out of range is Postgres's wording, mapped to 22003:
  `integer out of range` / `smallint out of range` from a number, and
  `value "3000000000" is out of range for type integer` from text (also
  for text past int64 into bigint, which used to be 22P02). A malformed
  string names the type as Postgres does (`invalid input syntax for
  type integer`, not `int4`). `1e300::int` now says integer, not
  bigint, since `int` is int4; `cast_cover_test` is updated to match.
  oid is left unchecked. **The item's second half had a wrong
  premise:** no column is ever described as int4. Every integer is
  int8 (OID 20) with 8 binary bytes, so clients decode them correctly.
  The difference from Postgres is the described type, which is by
  design: one integer type, and the difftest harness's typeClass
  already treats it so. That is now stated in the type table in
  `docs/features.md`. Declared column widths are raised as N-072.
  Tests: `sql/int_cast_range_test.go` (bounds pass from int, text,
  numeric and float; refusals and wording; per-row column casts),
  `pgwire/int_cast_test.go` (22003 over pgx), and 9 difftest cases in
  `20_typing.sql`, unrun because no Postgres is reachable here. Wire
  check (`/verify`). `go test ./...` (root, pgwire, difftest parse),
  gofmt and vet are clean.
- **N-057** · raised `2026-1117-2221-n050-numeric-small-coefficient` · closed
  2026-11-28, `2026-1128-2124-n070-n057-n058-setop-types-caret-int-casts`. **The `^` exponent
  operator.** The lexer has a `^` token and the parser a new
  `exprPow` level between `exprMul` and `exprUnary`: tighter than `*
  / %`, looser than unary minus, left-associative (`2 ^ 3 ^ 2` = 64,
  `2 * 3 ^ 2` = 18, `-2 ^ 2` = 4). It stays an ExArith (column
  `?column?`, not `power`). `typer.powArith` resolves the version as
  Postgres does: float8 if either operand is float8 or both are
  integers, numeric if a numeric is present and no float. An untyped
  literal takes that type, and a non-number is refused with 42883
  (`text ^ bigint`). `arith` evaluates it through `powerOp`, which is
  power()'s own evaluator, and exprType gives Describe the same type.
  The item's "Postgres returns 6.25" was shorthand: `2.5::numeric ^ 2`
  is `6.2500000000000000`, numeric_power's scale, the same as
  power(2.5, 2), which N-052 checked against PG 16 on 14,683 calls.
  Tests: `sql/pow_op_test.go` (precedence, both versions, columns,
  equality with power(), NULLs, NaN, 2201F refusals, 42883, Describe
  types and a `$1 ^ 2` placeholder typed float8). The difftest corpus
  loses its `@todo` on `2 ^ 3` and gains nine cases, unrun because no
  Postgres is reachable here. Wire check (`/verify`, pgx): OIDs 1700
  and 701 and values match in both protocols, and 2201F and 42883
  reach the client. `go test ./...` (root, pgwire, difftest parse),
  gofmt and vet are clean. Documented in `docs/features.md`.
- **N-070** · raised `2026-1128-2058-n059-numeric-digit-strings` · closed
  2026-11-28, `2026-1128-2124-n070-n057-n058-setop-types-caret-int-casts`. **UNION and VALUES
  resolve a common type across arms.** New `sql/setoptype.go`:
  `setOpTypes` picks each column's type from every arm (text and NULL
  adopt the others' type; integer → numeric → float8, date →
  timestamp, bit → varbit; anything else is refused as "UNION types X
  and Y cannot be matched", mapped to 42804 in `pgwire/errors.go`), and
  `convertSetOpArm` casts each arm through `castValFrom`, copying rows
  rather than writing into them (a CTE's rows can be shared). The one
  resolver serves `execUnion` (which now runs every arm before
  combining), `describeSelect` (so Describe, CTE and view shapes match
  execution) and the typer (a scalar subquery over a chain types as the
  resolved type). The old `unionCoerceArm` rule is rule 1, now also
  applied to the first arm (`SELECT '5' UNION SELECT 1` is two
  integers). Every case in the item passes, and the seven-arm UNION
  returns 3 rows. Tests: `sql/setoptype_test.go` (rules, execution
  values and Go kinds, dedup and INTERSECT/EXCEPT after conversion,
  Describe = Exec for chains, CTEs, derived tables and a view; rows not
  mutated) and `pgwire/setop_types_test.go` (pgx, extended and simple
  protocol: column OIDs and values; 42804 refusals). A mutation that
  restores first-arm typing fails the wire test with the original
  XX000. `go test ./...` (root, pgwire), gofmt, vet and staticcheck
  v0.8.2 are clean. Documented in `docs/features.md`.
- **N-059** · raised `2026-1117-2221-n050-numeric-small-coefficient` · closed
  2026-11-28, `2026-1128-2058-n059-numeric-digit-strings`. **Numeric digit strings left on two
  paths.** Measured first, as the item asked: new benchmarks for GROUP
  BY (11 groups and ~100k), count(DISTINCT) and a hash join on the
  100k-row lineitem table (`sql/numeric_workload_bench_test.go`), and a
  10k-row pgx fetch of four numeric(15,2) columns in binary and text
  (`pgwire/numeric_bench_test.go`). The pgx binary fetch was the big
  one: 7.03 ms against 3.12 ms for text, with 4 allocations per value.
  Changes: `decimal.AppendMantissa(buf)` (the small form writes no heap
  bytes; the wide form formats `d.wide` with `big.Int.Append` instead
  of copying it through Abs), with Mantissa now a wrapper over it;
  `tuple.appendDecimal` calls it with a 40-byte stack array, so encoding
  a small decimal allocates nothing (pinned by
  `TestDecimalEncodeNoAlloc`). pgwire's `appendNumericBinary` now reads
  the base-10000 groups off `AppendText` in a 64-byte stack array and
  patches the header after the groups, so it uses only released API (a
  GOWORK=off pgwire build and test against v0.25.0 pass). Also on the
  GROUP BY path, beyond the item's text: `hashNorm` returned the
  unwrapped Decimal or float64, which re-boxed it (24 bytes), and
  `hashKey` copied the key slice even when nothing changed; it now
  returns v itself with a changed flag. Results, means of 6 runs (M4):
  pgx binary fetch 7.03 → 3.60 ms at 7.0 allocations per row, the same
  as text; the encoder per value 111 → 36 ns and 3 → 0 allocations;
  GROUP BY 11 groups 24.0 → 21.5 ms, ~100k groups 53.0 → 49.2 ms,
  count(DISTINCT) 30.9 → 27.6 ms, hash join 64.8 → 63.6 ms; float8
  grouping gains too (the hashKey half). Q1, Q6 and the text fetch are
  unchanged. Tests: the original encoder is kept in
  `numeric_internal_test.go` as `appendNumericBinaryRef`, and the new
  one must match it byte for byte on every padding remainder each side
  of the point, the int64 edge, 60-digit values and 20,000 random
  coefficients. `FuzzNumericBinaryMatchesReference` ran 60 s (3.4M
  execs) clean, and two deliberate mutations were both caught. Both
  encoders are pinned to Postgres 16's bytes. AppendMantissa is checked
  against the text form and against Mantissa on both coefficient forms.
  `go test ./...` (root, pgwire), `-race` on sql, decimal and tuple, and
  a pgx wire check (`/verify`: binary results decode to exactly the
  simple protocol's text for stored, computed, divided and rounded
  values including NaN and ±Infinity; GROUP BY, DISTINCT, IN and join
  counts) all pass. Follow-up raised: N-070.

- **N-053** · raised `2026-1111-1759-numeric-type-n048` · closed
  2026-11-25, `2026-1125-1326-n053-interval-money-citext-bit`. **`interval`, `money`, `citext` and `bit` /
  `varbit`.** The user chose all four, phased, with a real money type
  (plan `ai_docs/todo/2026-1125-interval-money-citext-bit-plan.md`,
  Q1–Q10). interval: leaf package `interval` (Postgres 16's input forms,
  postgres-style output, span comparison, arithmetic, justify_*,
  make_interval with named arguments, age, extract, date_trunc, calendar
  timestamp ± interval), tuple tags 0x0A/0x0B, typmods, RANGE frames with
  interval offsets; 9,331 Postgres 16.9 goldens. money: int64 cents with
  en_US text, cash_in/cash_out/cash_words, typed operators; 2,739
  goldens. citext: leaf package `citext`, tags 0x0C/0x0D, fixed oid
  2100000000. bit/varbit: '0'/'1' strings, B''/X'' constants, & | # ~
  << >> (integers too). Corpus files 81–84 match Postgres 16; three-mode
  pgx wire checks; race suite green; benchmarks within noise. Commits
  a783702, a948f92, a7aa830, d31c99b, 1441548. goose's table locker runs
  verbatim. **Release notes:** timestamp - timestamp is an interval (was
  bigint µs); min/max return the later of equal values; `SET
  intervalstyle` other than postgres is refused; `& | # ~ << >>` are
  operators (`a & b` was a syntax error); `bit_length(text)` is new; a
  later UNION/VALUES arm's untyped literal takes the first arm's type.
  Follow-ups raised: N-064 to N-069.

- **N-060** · raised `2026-1118-1459-n056-drops-cascade-like-postgres` · closed
  2026-11-20, `2026-1120-1609-n060-multi-column-fk-default-name`. **A multi-column foreign key's default name.**
  `resolveFK` (`sql/fk.go`) joins every FK column, so `FOREIGN KEY (x, y)`
  on `ch` is `ch_x_y_fkey`, for CREATE TABLE and ALTER TABLE ADD FOREIGN
  KEY alike, with the clash suffix unchanged (`ch_x_y_fkey1`). Stored names
  keep their old form. `TestFKDefaultNameMultiColumn` is new;
  `TestDropColumnTakesDependents` now compares the name it skipped, and
  `TestSystemCatalogKeyConstraints` expects `members_org_id_org_code_fkey`.
  Checked over the wire with pgx (pg_constraint, 23503 message, ADD again,
  DROP CONSTRAINT by the Postgres name).

- **N-051** · raised `2026-1111-1759-numeric-type-n048` · closed
  2026-11-20, `2026-1120-1558-n051-numeric-nan-infinity`. **numeric `NaN` and `±Infinity`.** They are
  values now, with Postgres 14+'s rules. `decimal.Decimal` gained a `kind`
  field in its padding (still 24 bytes, zero value still 0), checked ahead
  of N-050's fast paths. The tuple encoding uses three class bytes, not
  the two the item guessed: -Infinity 0x00, +Infinity 0x04, NaN 0x05, in
  value order, so a unique index holds one NaN. Binary wire output is
  byte-identical to `numeric_send` (dscale 32 on the infinities). Checked
  against PG16 with 887 captured decimal cases, the corpus file
  `80_numeric_special.sql` and a three-mode pgx check (0 differences).
  Also fixed: float8 `DEFAULT 'NaN'` broke every INSERT using it, and
  `to_timestamp(NaN)` returned an arbitrary instant. Numeric benchmarks
  moved 0.5–2.7%, within run-to-run spread, with no added allocations.
- **N-056** · raised `2026-1114-1610-n033-linux-pty-n049-orm-capture` · closed
  2026-11-18, `2026-1118-1459-n056-drops-cascade-like-postgres`. **Drops cascade to dependents the way Postgres's do.** This
  reverses D-54's RESTRICT-only rule, as decided 2026-11-14. Every case was
  run on PG16 (docker) first. The engine's new `drop.go` sorts dependents
  into Postgres's two kinds. Auto dependents always go: a dropped column's
  indexes (multi-column and unique ones too), the CHECKs that mention it
  (PG16 drops those silently as well, which the item didn't list), and the
  table's own FKs over it, including a column whose FK references itself.
  Normal dependents need CASCADE: FKs referencing a dropped table, column
  or unique index (on other tables or the same one), and views reading a
  dropped table or view, transitively. RESTRICT refuses with Postgres's
  message, a DETAIL line per dependent and its HINT, under the new
  `bytdb.ErrDependentObjects` (2BP01). A refused multi-table drop uses
  Postgres's "cannot drop desired object(s) because other objects depend
  on them". CASCADE sends `drop cascades to …` NOTICE/00000 lines. New
  engine API: `DropTables`, `DropColumnWith`, `DropIndexWith` and
  `DropViewWith` take `DropOptions{Cascade, ViewReads, CheckReads}`. The
  old `DropTable`, `DropColumn`, `DropIndex` and `DropView` wrap them.
  Each drop is one DDL transaction, so `DROP TABLE a, b` is now all or
  nothing (it used to drop table by table), and `DROP TABLE parent, child`
  needs no CASCADE. CASCADE is also parsed on `DROP CONSTRAINT`, for a
  UNIQUE an FK relies on. The SQL layer supplies `viewReads` (FROM names
  minus the query's CTE names) and `checkReads`. `QuoteIdent` moved to the
  root package so messages quote relations as Postgres does (constraint
  and column names bare). pgwire now sends a `hint` field as HINT instead
  of folding it into DETAIL. Kept apart from Postgres, and documented: a
  PK column stays undroppable; views aren't tracked per column (bytdb
  binds view columns at run time); and several cascaded objects get one
  notice each, not Postgres's "drop cascades to N other objects" plus
  DETAIL. Docs: `docs/features.md` (new "Drops and dependencies"
  section), `docs/gotchas.md`, the README and package grammar,
  `pgwire/errors.go`'s 2BP01 comment, the parser's `dropBehavior`
  comment. `TestGormVerbatim` lost both work-arounds: GORM's `DropColumn`
  of an indexed column and its parent-first `DROP TABLE … CASCADE` now run
  as sent. Tests: `drop_test.go` (key ranges, sentinel, commit-failure
  atomicity, view count, reopen), `sql/drop_cascade_test.go` (PG16's
  scenarios and notices), `TestDependencyRefusals` (exact DETAIL/HINT on
  the wire) and `TestNoticeSeverities` rows. Nine mutations, one per rule,
  are each caught by a test. Also checked end to end with the `verify`
  skill: a pgx client against a scratch `bytdbd`, then a restart. Raised
  N-060.

- **N-050** · raised `2026-1111-1759-numeric-type-n048` · closed
  2026-11-17, `2026-1117-2221-n050-numeric-small-coefficient`. **Small-coefficient fast path for numeric.** Measured first,
  as the item asked, on a TPC-H-shaped workload
  (`sql/numeric_workload_bench_test.go`: lineitem with numeric(15,2)
  columns, Q1, Q6 and a 10k-row fetch rendered as wire text, each beside
  the same table in float8). Before the change Q1 took 120 ms against
  52 ms for float8, with 50 allocations per row against 17. That gap
  was much larger than the item's sum+avg micro-benchmark showed, so the
  change went ahead. `decimal.Decimal` is now `{wide *big.Int; small
  int64; scale int32}`. The coefficient stays inline while it fits an
  int64 (MinInt64 excluded, so negation and |x| cannot overflow) and
  moves to a `*big.Int` only beyond that. The forms are canonical: `mk`
  demotes, so `reflect.DeepEqual` still means equal digits and scale.
  The small form is used by Parse, AppendText, Cmp, Add, Sub, Mul,
  DivRound (a 128-bit dividend through `bits.Div64`, so avg stays
  small), Mod, Round/Trunc/Floor/Ceil, Normalize, IsInteger, Int64,
  Float64 (Clinger's exact fast path), Mantissa, FromMantissa[U64],
  DivScale and `decimal.Sum`, each with explicit overflow checks that
  fall back to the original `*big.Int` code. Results, means of 6 runs:
  Q1 120 → 69 ms, at 17 allocations per row, the same as float8; Q6
  37 → 27 ms; fetch 7.1 → 3.7 ms, now faster than float8's 4.2;
  sum+avg 16.5 → 13.5 ms; the cross-scale filter 17 → 14.6 ms. Tests:
  `decimal/small_test.go` runs every operation on small operands
  against the same operation on their forced-wide form, which is the
  original code path. It covers boundary values at 10^18, 10^19,
  √MaxInt64 and ±MaxInt64, scales 0–25, and Sum sequences that cross
  the int64 edge. Two deliberate mutations were both caught, and
  `FuzzSmallMatchesWide` ran 120 s clean. `go test ./...`, pgwire, the
  difftest corpus against PG16 and staticcheck v0.8.2 all pass. In a
  three-way wire check (new bytdbd, pre-change bytdbd, PG16; simple and
  extended protocol; text and binary numeric; 9,102 checks) new and old
  were identical on every check. The 117 differences from PG were all
  pre-existing: `^` is not parsed, `::int4` does not range-check, and
  binary integers are 8 bytes wide. Not changed: GROUP BY and DISTINCT
  on numeric (`hashKey` → `Mantissa`) and pgwire's binary numeric
  encoder (`Coef` + `Text`) still allocate a digit string per value.

- **N-049** · raised `2026-1110-0757-deep-look-phase8-close` · closed
  2026-11-14, `2026-1114-1610-n033-linux-pty-n049-orm-capture`.
  **GORM v2, golang-migrate and atlas statements, captured.** Rather than
  copying from source, each tool ran against a scratch bytdbd with a pgx
  QueryTracer recording every statement and its arguments. GORM v1.31.2
  (driver/postgres v1.6.3) ran AutoMigrate four times (create, re-run, model
  change, re-run), then CRUD and the Migrator API. golang-migrate v4.20.1
  ran on both its lib/pq and pgx/v5 drivers. atlas v1.3.0 ran Open,
  Inspect and Lock. golang-migrate passed untouched. GORM's AutoMigrate on
  an **existing table** had always failed, and these fixes make it work:
  `information_schema.columns` gains Postgres's identity family
  (`identity_increment` is what GORM selects); a quoted `LIMIT '1'` /
  `OFFSET` count (pgx simple protocol) coerces as in Postgres, with 22P02 /
  2201W/X errors; `attnum = ANY(indkey)` expands the int2vector text form;
  `IndexDesc.IndexOnly` (JSON `omitempty`, so older indexes keep reading as
  constraints) marks `CREATE UNIQUE INDEX` as a bare index, and
  `pg_constraint`, `table_constraints`, `key_column_usage` and
  `constraint_column_usage` leave it out. Before that, a `uniqueIndex` field
  made AutoMigrate drop a constraint that didn't exist. This reverses N-013.
  Also new: `ALTER TABLE ADD [CONSTRAINT n] UNIQUE (cols)`; CREATE TABLE
  keeps a UNIQUE's `CONSTRAINT name`; `ALTER INDEX [IF EXISTS] name [ON t]
  RENAME TO` (`Engine.RenameIndex`, descriptor-only); `public.`-qualified
  index names; and DROP INDEX's `index "x" does not exist` (42704). An
  identity `USING c::T` is no longer a table rewrite, and GORM re-sends it
  for every smallint field on every run. The CLI `.dump` writes UNIQUE
  constraints as `ADD CONSTRAINT … UNIQUE`. atlas inspection is left as
  N-055, and the RESTRICT-only drops GORM hits as N-056. Tests:
  `TestGormVerbatim`, `TestGolangMigrateVerbatim`, `TestAtlasVerbatim`,
  `sql/orm_ddl_test.go` (each catalog view, names, ALTER INDEX, quoted
  counts, int2vector, identity family, no-rewrite USING),
  `TestRenameIndexAndIndexOnly` (reopen), the dump round trip and SQLSTATE
  rows. Mutation-checked: each catalog filter, the vector parse, the
  quoted count and the identity USING each fail a test when removed. PG16
  (docker) confirmed every Postgres behavior claimed. Also fixed in passing
  (`3514eae`): staticcheck S1011 in `sql/catmemo_test.go`, which had kept CI
  red since `5c0eca5`.
- **N-013** · declined `2026-0916-1557-sqlstate-gaps-constraint-catalog` ·
  reversed and closed 2026-11-14, `2026-1114-1610-n033-linux-pty-n049-orm-capture`.
  **Unique indexes vs UNIQUE constraints in `table_constraints`.** It was
  declined because bytdb couldn't tell the two apart. N-049 found a consumer:
  GORM's AutoMigrate drops a listed UNIQUE constraint that the model
  declares as `uniqueIndex`, then fails. `IndexDesc.IndexOnly` now records
  the difference and the four constraint views honor it. Indexes from
  before the flag existed still read as constraints.
- **N-047** · raised `2026-1110-0555-deep-look-phase7-part2-phase8-start` ·
  closed 2026-11-14, `2026-1114-0901-n047-catalog-memo-identity-batching`.
  **Remaining Phase 7 pieces (D-47 second half, D-45 identity
  batching).** Catalog:
  system-table rows are memoized per `Engine.CatalogVersion`
  (`sql/catmemo.go`), opt-in per table via `sysTableDef.byVersion`. The 17
  catalog-derived tables are marked. `pg_stat_activity`, `pg_settings`
  (per session) and `pg_sequences` (`last_value`) stay live, and the
  constant tables are left unmarked because they are cheap. The version is
  read before the build, so a racing DDL can only store newer rows, never
  older. Memoizing alone gave 194 -> 88 µs, after which 98% of what was
  left was the executor copying every virtual row before the WHERE. Two
  executor changes followed in `sql/join.go`. A first-step virtual row now
  passes through uncopied, and a lone virtual step's surviving rows are
  cloned at `yield` (`joinRun.borrowed`). That clone is what keeps
  `execSelect`'s `append` of expression columns from writing into a shared
  row with spare capacity. Also, `joinRun.virtualRows` filters a virtual
  step's rows by its static conjuncts once per join run. Those statics were
  always computed but ignored for virtual tables. That replaces the
  "push `table_name` into the builders" option and also covers CTEs, views
  and derived tables. Identity: in serialized mode, `Txn.ids` (`idCounters`
  in `identity.go`) holds counters in memory and writes them back at
  commit (both `Txn.Commit` and `WriteTxn`) and at `Savepoint`.
  `RollbackTo` drops the cache. `RestartIdentity` and `TRUNCATE ... RESTART
  IDENTITY` drop entries before their direct writes, and `PeekIdentity`
  reads dirty entries. One-shot writes keep the direct path (`ids` nil),
  and OCC is unchanged. The counter name is built only on error. Measured
  on an M3, median of 6: `DLCatalogColumns200` 200 -> 21 µs (723 KB -> 5 KB),
  `DLCatalogAttributes200` 674 -> 133 µs (1.9 MB -> 85 KB), new
  `DLInsertIdentity` (100 rows/txn) 1248 -> 871 ns/row (20 -> 12 allocs),
  and WAL per identity row -57 bytes (`TestIdentityBatchLogsCounterOnce`).
  `DLWriteTxnOneInsert` is unchanged. Tests: `sql/catmemo_test.go` (memo
  reuse and invalidation, live tables, caller mutation, the yield clone,
  prefilter semantics incl. LEFT JOIN ON vs WHERE, concurrent DDL under
  -race) and `identity_batch_test.go`. Every lifecycle rule and the clone
  were mutation-checked: removing each fails a test. Also passed: difftest
  (16 corpus files vs Postgres 16) and `/verify` over pgwire, including a
  restart. Left as is: OCC identity draws still build the key and name per
  draw (the allocator threads the name into its errors), and hash-join
  probes still allocate a key per row (`hashJoinKey`), now most of what the
  attributes query costs.

- **N-046** · raised `2026-1110-0555-deep-look-phase7-part2-phase8-start` ·
  closed 2026-11-14,
  `2026-1114-0032-n046-shared-read-snapshots-release-v0.24.0`. **Shared
  read snapshot for one-shot reads (D-46).** Done in btypedb, not the
  engine: every read-only `Begin` shares one refcounted snapshot of the
  head (`readsnap.go`), so Engine.Get, ReadTxn and every SQL read benefit
  with no bytdb code change. The fast path is an atomic pointer load plus
  one atomic add, with no lock and no copy. A new snapshot is copied under
  `mu` only after the head changes, and every
  head mutation (commit swap, direct Set/Delete, CreateIndex, DropIndex,
  Close) uncaches it first, under `mu`, so a Begin after a write always sees
  it. The last holder releases the trees (refcount to a dead sentinel, so a
  late acquire cannot resurrect it). Read-only savepoints now take no copy.
  The premise held: btype's read paths are write-free (`mut=false`
  short-circuits every COW step; checked in source), and DB.Get already read
  one tree from many goroutines under RLock. The pin comment and README now
  name this as a third relied-on btype property. Measured on this M-series,
  8 cores: btypedb one-shot View+Get went from 275 to 105 ns serial (6 allocs
  to 1) and 407 to 98 ns/op parallel. bytdb `Engine.Get` went from 690 to
  500 ns serial and 565 to 185-215 ns/op across 8 (`bench_read_test.go`;
  `ReadTxn` loop: 265 / 70 ns). Not pursued: per-core striped refcounts.
  With refcounting stubbed out, Engine.Get only reached ~165 ns; the rest is
  its own 12 allocs/op (profile: heap growth and scavenging) and per-call
  descriptor resolution (`descKey` alloc, `cacheMu.RLock`, blob compare).
  **Found on the way, fixed:** in btypedb's concurrent-writes mode, an OCC
  transaction open across `CreateIndex`/`DropIndex` committed its Begin-time
  index map by pointer swap, dropping the new index or resurrecting the
  dropped one. Now an empty ring entry bumps `commitVersion`, so such
  commits take the rebase path (`indexChanged`,
  `TestOCCIndexChangeSurvivesOpenTxCommit`). bytdb never uses btypedb-native
  indexes, so it was unaffected. Evidence: `readsnap_test.go` (sharing,
  freshness after each mutation kind in both modes, TTL expiry through a
  cached snapshot, Close, savepoints, ref-protocol hammer, and a race hammer
  with read-after-commit checks: 20 runs under -race); btypedb and bytdb
  suites under -race; pgwire suite.
  btypedb `7c06d99`, tagged v0.11.0; bytdb's root pin bumped to it.
  **Release notes:** one-shot reads (`Engine.Get`, every SQL read) no
  longer take btypedb's mutex or copy a snapshot, and scale with cores.
  btypedb v0.11.0: read-only transactions share snapshots (Begin(false)/
  View no longer lock or copy); OCC CreateIndex/DropIndex no longer lost
  or resurrected by an open transaction's commit.

- **N-054** · raised `2026-1111-1759-numeric-type-n048` · closed
  2026-11-11, `2026-1111-1808-duplicate-relation-42p07-n054`. **A
  duplicate CREATE TABLE was SQLSTATE XX000.** It was all of them: no
  `pgwire/errors.go` case mapped any duplicate-relation error, so CREATE
  TABLE ("table already exists"), CREATE INDEX ("index already exists")
  and the already Postgres-worded CREATE VIEW / CREATE SEQUENCE / RENAME
  TABLE refusals all went out as XX000. Fixed with a new sentinel,
  `bytdb.ErrRelationExists` (`err.go`, `errRelationExists`), raised at
  all seven sites (`ddl.go` x3, `seqobj.go`, `view.go` x2, `index.go`)
  with Postgres's single wording `relation "x" already exists`. pgwire
  maps the sentinel and the bare text form to 42P07, the text case ahead
  of 42710 so a relation named `constraint_*` isn't claimed as a
  duplicate constraint. Evidence: `sql/difftest/corpus/78_duplicate_relation.sql`
  (9 `@error 42P07` entries, all failing with XX000 before the mapping)
  matches Postgres 16.15, as do messages; `TestDuplicateRelation` (pgx),
  `TestSentinelErrors` and `TestSQLStateMapping` rows; race suite and
  staticcheck v0.8.2 clean. Docs: README sentinel table, skill, and a
  gotchas line on bytdb's per-table index-name scope (verified).
  **Release notes:** duplicate-relation errors are now 42P07 (were
  XX000); CREATE TABLE's and CREATE INDEX's messages change to
  `relation "x" already exists`; new sentinel `ErrRelationExists`.

- **N-048** · raised `2026-1110-0700-deep-look-phase8-d52-d53-d51` · closed
  2026-11-11, `2026-1111-1759-numeric-type-n048`. **`numeric` / `decimal`
  columns were refused in CREATE TABLE.** The user chose a real decimal
  type over a lossy float8 alias or a better refusal. Plan
  `ai_docs/todo/2026-1111-numeric-type-plan.md` (Q1–Q10), all six phases:
  package `decimal` (exact arithmetic, Postgres's division scale and
  half-away rounding, typmod); tuple tags 0x08 (key, scale-normalized, so
  `1.0` and `1.00` are one key) and 0x09 (stored value, scale kept);
  `TNumeric` with `Column.Precision/Scale`, numeric primary keys also
  written into the row value so they read back at their scale; the SQL
  layer (decimal literals are numeric, int < numeric < float8 promotion,
  casts with typmod, comparisons, hash keys, sum/avg, numeric versions of
  `abs round trunc ceil floor sign mod`, `scale min_scale trim_scale`);
  pgwire OID 1700 text and binary both ways (encoder byte-identical to
  Postgres's `numeric_send`), pg_type/pg_attribute typmod/format_type/
  information_schema; the `database/sql` driver returns exact text; the
  shell's `.dump` round-trips. Evidence: `sql/difftest/corpus/77_numeric.sql`
  (40 statements) matches Postgres 16.15 exactly, and difftest now
  compares numeric columns as exact text; fuzzers for parse and tuple
  order/round-trip; race suite green. **Release notes:** a literal with a
  point or exponent (`1.5`) is now numeric (OID 1700) instead of float8,
  so `select 1.5`, `7.0/2` and `avg(int_col)` return numeric (Go API:
  `bytdb.Decimal`; driver: a string); `2.5::int` is 3 (numeric rounds
  half away from zero); `x::numeric(p,s)` rounds; `bigint out of range`
  and `division by zero` now carry SQLSTATE 22003 / 22012 (were XX000).
  Follow-ups raised: N-050 to N-053.

- **N-044** · raised `2026-1109-2243-deep-look-phase0-phase1` · closed
  2026-11-11, `2026-1111-1625-release-v0.23.0`. **Cut the deep-look release.** One release of
  everything on main, as the item's updates concluded. btypedb `v0.10.0`
  (`ad77fd8`, D-48's faster replay) was tagged first and the root bumped to
  it (`a6ce6f7`). Root `v0.23.0` on `a6ce6f7`, `pgwire/v0.23.0` on
  `e2f0e14` (pgwire, bench and sql/difftest pins bumped); all three resolve
  on proxy.golang.org. The release notes this item collected are in the
  `v0.23.0` tag body ("Upgrade notes"). Before tagging, the Linux CI `test`
  job had failed on every push since D-15:
  `TestWriteDeadlineBoundsStallNotTransfer` was cut after ~2.6 MB because
  Linux wakes a writer blocked on a full socket only after about a third of
  an autotuned (up to 4 MiB) send buffer drains, longer than the test's
  300 ms WriteTimeout at its ~2-3 MB/s pace. Reproduced in a
  `golang:1.26.1` container (5/5), fixed in the test by clamping both ends'
  socket buffers to 64 KiB (30/30, full race suite green on Linux), with
  `WriteTimeout`'s doc noting the same granularity for production
  (`38fd26d`). The release skill now covers `sql/difftest`, requires a
  green CI run before tagging, and orders a btypedb tag first.
- **N-031** · raised `2026-1104-1337-bytdb-cli-shell` · closed 2026-11-11,
  `2026-1111-1625-release-v0.23.0`. **`go install …@version` refuses the pgwire commands.**
  Validated after `pgwire/v0.23.0`, the first pgwire tag without a
  `replace`: from outside a checkout with `GOWORK=off`, `go install
  github.com/rohanthewiz/bytdb/pgwire/cmd/{bytdb,bytdbd}@latest` installs
  both commands and `go run …/cmd/bytdbd@latest -h` prints usage, once
  through the proxy (`GOPRIVATE=none.invalid`) and once with the default
  env. `go version -m` shows pgwire v0.23.0, bytdb v0.23.0, btypedb v0.10.0.
  The `pgwire-released-pin` CI job stays allowed-to-fail on purpose: it
  fails whenever pgwire uses root API newer than the last tag, which is
  the N-031 trade-off, not a defect.

- **N-043** · raised `2026-1109-1706-deep-look-audit-remediation-plan` · closed
  2026-11-10, `2026-1110-0757-deep-look-phase8-close`.   **Convenience (plan Phase 8, D-51 to D-58).** Statements and catalog
  tables that clients and migration tools send (advisory locks, `DISCARD
  ALL`, `current_user`, `pg_tables`); everyday SQL that fails to parse
  (`CAST`, `INSERT ... SELECT`, `FOR UPDATE`, `NULLS FIRST/LAST`); scalar
  functions and aggregates; migration DDL; sentinel errors and readable
  messages in the Go API; multi-statement `Exec` in the stdlib driver;
  replication flags and a Unix socket for `bytdbd`. Which tool needs which
  statement is from memory: capture each tool's real statements before
  prioritizing by it. *Updated `2026-1110-0700-deep-look-phase8-d52-d53-d51`:*
  D-52, D-53, D-54, D-55 and D-51 part 1 (session surface) are done. Left:
  D-51 part 2 (catalog tables and rows: `pg_tables`, `pg_indexes`,
  `pg_views`, `pg_settings`, `information_schema.schemata`/`views`/
  `referential_constraints`/`constraint_column_usage`, `relnatts`,
  `relhasindex`, varchar typmod, `regclass` rendering) and part 3
  (`NegotiateProtocolVersion`, verbatim ORM statements in
  `pgwire/orm_test.go`); D-56, D-57, D-58 rest; Phase 9 doc corrections;
  delete `ai_docs/todo/deep-look-repros/` once ported. *Updated
  `2026-1110-0737-deep-look-phase8-d51-d56`:* D-51 (all three parts) and
  D-56 are done. Left: D-57 (stdlib converters, DSN options, symlinks,
  `encryption_key_file`), D-58 rest (bytdbd replication flags, health
  endpoint, replication metrics, SIGHUP), Phase 9, the repro cleanup.
  The verbatim-statement tests cover goose, lib/pq and pgx only: GORM v2,
  golang-migrate and atlas were not in the module cache, so their
  statements still need capturing from source. *Closed:* all of
  D-51 (session surface, catalog tables and rows, NegotiateProtocolVersion,
  verbatim goose/lib/pq/pgx statements), D-52, D-53, D-54, D-55, D-56
  (sentinels, Postgres-worded messages, value shapes, Row getters, Lookup*,
  one-shots, ExecScript), D-57 (driver shapes, DSN settings, `:memory:`, key
  file, symlinks) and D-58 (daemon replication/restore, `/healthz`,
  replication metrics, SIGHUP reload) are on main, as is Phase 9's doc table.
  The repro directory was deleted after a run against main (recoverable from
  `2388d34`). The uncaptured tools moved to N-049.

- **N-042** · raised `2026-1109-1706-deep-look-audit-remediation-plan` · closed
  2026-11-10, `2026-1110-0555-deep-look-phase7-part2-phase8-start`. **Performance (plan Phase 7, D-37 to D-50).** Done:
  D-37 (uuid/timestamp/date pushdown), D-38 (IN-list probes), D-39 (in-place
  and column-masked decoding), D-40 steps 1, 2, 4 (descriptor memo, parse
  cache), D-41 (wire rows), D-42 (`bytdbd -socket`), D-43 (top-N heap), D-44
  (per-row overheads, LIKE prefix ranges, name index), D-45 (write-path
  allocations), D-47 first half (shape-only catalog lookups), D-48 in
  btypedb main (`ad77fd8`, replay 389 -> 104 ms; ships with a btypedb tag,
  N-044), D-49 sizing note, D-50 mitigation (`bytdbd` result cap 1M). D-46
  done as documentation (ReadTxn for hot loops). What was left open is
  carried in N-045 to N-047.
- **N-041** · raised `2026-1109-1706-deep-look-audit-remediation-plan` · closed
  2026-11-09, `2026-1109-2355-deep-look-phases-5-6`. **Replication and server hardening (plan Phase 6,
  D-34 to D-36).** D-34: generation names lead with a sequence number (one
  past the store's largest at roll time) and restore/pruning order by it,
  not the wall clock; `Status.Sealed` and `Status.LagBytes`; per-operation
  store deadlines scaled by payload (`OpTimeout`, `MinTransferRate`);
  size-tiered chunk merging (`MergeChunks`, parts deleted after a 10-minute
  grace); restore downloads 6 chunks at a time and re-lists once if a chunk
  vanishes; s3 `SessionToken` and an error for a truncated page without a
  continuation token. D-35: `pgwire.Server.Shutdown(ctx)` drains (idle
  connections get 57P01, running statements finish), `bytdbd
  -shutdown-grace`. D-36: float columns store NaN (sorting above +Inf, as
  Postgres does) and keep -0. Exporting `Sealed`/`LagBytes` as metrics is
  left to D-58 (N-043).
- **N-040** · raised `2026-1109-1706-deep-look-audit-remediation-plan` · closed
  2026-11-09, `2026-1109-2355-deep-look-phases-5-6`. **Interruptible writer-lock waits (plan Phase 5,
  D-33).** Done engine-side, without the btypedb `BeginCtx`/`UpdateCtx`
  release the plan assumed: in single-writer mode the engine holds a
  one-slot write semaphore (`Engine.acquireWrite`) around every btypedb
  write transaction, and the wait for it honors the statement's context, so
  `statement_timeout`, `CancelRequest` and a canceled `ExecContext` end the
  wait with the context's error and the write never runs. New
  `WriteTxnCtx`, `WriteTxnSerializableCtx`, `BeginCtx`,
  `BeginSerializableCtx`; the SQL layer uses them. No btypedb tag needed.
- **N-039** · raised `2026-1109-1706-deep-look-audit-remediation-plan` · closed
  2026-11-09, `2026-1109-2330-deep-look-phases-2-to-4`. **One statement, one snapshot, none of its own
  writes (plan Phase 4, D-29 to D-32).** D-29: UPDATE evaluates every SET
  and CHECK before writing, DELETE computes RETURNING before deleting
  (UPDATE ... RETURNING still evaluates after each write: its values come
  from the engine). D-30: UNIONs read one snapshot; DML materializes the
  views it uses inside its write transaction. D-31: child-side FK checks
  queue to end of statement (only when SET touches an FK column), and the
  parent side accepts a key that still exists afterwards; the plan's
  key-swap example fails on the primary key in Postgres too. D-32: a
  multi-statement Query or pipeline segment is one implicit transaction,
  opened lazily at the first write; DDL in a unit commits and runs alone
  (documented). The difftest corpus has no Phase 4 annotation left.
- **N-038** · raised `2026-1109-1706-deep-look-audit-remediation-plan` · closed
  2026-11-09, `2026-1109-2330-deep-look-phases-2-to-4`. **Subqueries through the real SELECT path (plan
  Phase 3, D-27, D-28).** Every shape the reduced runners do not implement
  runs through `runSelectBody` with the outer row as correlation scope
  (`DB.outer`, decorrelated body cached per statement); simple shapes keep
  the runners' plan cache. D-09's interim refusal is gone. `IN
  (uncorrelated subquery)` probes a memoized hash set. All twelve D-27
  corpus annotations removed.
- **N-037** · raised `2026-1109-1706-deep-look-audit-remediation-plan` · closed
  2026-11-09, `2026-1109-2330-deep-look-phases-2-to-4`. **One static typing pass (plan Phase 2, D-23 to
  D-26).** `sql/typecheck.go` types every statement, subquery, CTE, view
  body, CHECK and USING expression; untyped literals take their context's
  type, dates are cast to timestamps where compared, impossible pairings
  are 42883; `coerceLiterals` is removed and the runtime fallback reports
  22P02. Casts know their operand type (`ExCast.From`), floats render as
  Postgres does (`bytdb.FormatFloat`), result and parameter descriptions
  come from the pass (untyped parameters are OID 0), and grouping/dedup
  keys follow SQL equality. Exit test met: every "What breaks" bullet
  matches Postgres 16.6 in the corpus, FuzzExec ran 10 minutes clean
  (18.2M executions), the pgx probes pass. `VACUUM (VERIFY)` /
  `DB.VerifyChecks` find rows a previously inert CHECK admitted.
- **N-029** · raised `2026-1015-1609-txn-write-cap` · closed 2026-11-09,
  `2026-1109-2330-deep-look-phases-2-to-4`. **UPDATE's pre-write materialization skipped the row budget.**
  Fixed with deep-look D-29: the scan callback now charges `d.budget()`
  next to `CheckWrites`, so the row cap and the `CheckMemory` poll apply
  (`TestStatementSeesItsStartingState`).

- **N-036** · raised `2026-1109-1706-deep-look-audit-remediation-plan` · closed
  2026-11-09, `2026-1109-2243-deep-look-phase0-phase1`. **Small isolated correctness and outage fixes (plan
  Phase 1, D-05 to D-22).** All eighteen landed, one commit each (two
  pairs), each with its audit repro ported as a test that fails before the
  fix: D-05 restore tolerates overlapping chunks; D-06 the parser bounds
  expression-tree *depth* at 10,000 (54001), not a statement-wide count, so
  wide statements are unaffected; D-07 any error in a block fails it
  (`Session.Fail`, pgwire's `sendError`), BEGIN in a failed block is 25P02;
  D-08 comment-only queries are empty; D-09 interim refusal of the subquery
  shapes the runner answers wrongly (narrower than the plan: `EXISTS (...
  LIMIT 1)` and `ARRAY(... ORDER BY x)` stay accepted); D-10 upsert checks the
  parent side through a shared `parentKeyRecheck`; D-11 failed uniqueness
  probes are serializable reads; D-12 DDL callbacks that write are refused
  (writerGID in default mode, a DDL goroutine set under OCC); D-13 CACHE
  batches reserve in O(1), CACHE capped at 1,000,000; D-14 accept backoff
  and a 2x MaxConns hard ceiling; D-15 the write deadline is re-armed per
  socket write; D-16 prepared statements revalidate on
  `Engine.CatalogVersion` (0A000); D-17 the wire never sends a value under a
  type it contradicts; D-18 sequence functions refused in CHECK/USING; D-19
  closed-Txn `ErrTxClosed`, deep-copied descriptors from the accessors
  (Row.Desc stays shared; DDL builds on the stored bytes), identity bump on
  UPDATE, and three smaller fixes; D-20 OCC allocator leaks; D-21 eight SQL
  items; D-22 hex/octal/binary and underscore literals, E-string escapes,
  signs, the `||` precedence level, `= NULL`, `ANY(NULL)`. Tests that pinned
  old non-Postgres behavior were updated to Postgres 16.6's answers.
- **N-035** · raised `2026-1109-1706-deep-look-audit-remediation-plan` · closed
  2026-11-09, `2026-1109-2243-deep-look-phase0-phase1`. **Safety net (plan Phase 0, D-01 to D-04).** D-03:
  `.github/workflows/ci.yml` in bytdb and btypedb (vet, race on Linux and
  macOS, gofmt, staticcheck, a hard no-`replace` check on pgwire, an
  allowed-to-fail `GOWORK=off` pgwire build and btypedb-main canary, the
  difftest job, nightly fuzzing); both repos' first runs green. D-02:
  `sql/difftest/` drives bytdb and Postgres through one pgx client and
  compares values and type classes; `-- @todo D-xx` annotations make the
  corpus the list of open divergences (a run fails when one starts
  matching). D-04: `BenchmarkDL*` baselines. D-01 was done differently from
  the plan, on purpose: with fixes landing in the same session, each repro
  was ported test-first into the fix's commit rather than parked behind a
  `Skip` line first. The audit repros for later phases stay in
  `ai_docs/todo/deep-look-repros/` until their phase ports them.
- **N-034** · raised `2026-1104-1351-n030-n031-estring-split-pgwire-replace` · closed
  2026-11-04, `2026-1104-1401-n032-n034-identity-restart-nested-comments`. **The lexer did not nest block comments.**
  Fixed: `lex` (`sql/lexer.go`) now hands each `/*` to `blockCommentLen`,
  which counts depth and ends the comment at the `*/` that closes the
  outermost level, the way Postgres, pgwire's splitter and the shell's
  scanner already did. "unterminated block comment" now covers a depth
  that never reaches 0, including `/*/`. A stored view whose verbatim text
  has an unbalanced inner `/*` would stop parsing. Postgres rejects such
  text too, and broken views are already handled
  (`TestSystemCatalogBrokenView`). Tests: `TestLexNestedBlockComments`
  (seven nesting forms plus three unterminated ones; five fail on the old
  lexer), and pgwire `TestSimpleQueryNestedComment` (a nested comment
  holding `;` in one simple-protocol buffer; the old lexer gave a syntax
  error). The README's dialect paragraph says block comments nest.
- **N-032** · raised `2026-1104-1337-bytdb-cli-shell` · closed 2026-11-04,
  `2026-1104-1401-n032-n034-identity-restart-nested-comments`. **`.dump` could not carry identity counters.** Fixed in two
  parts. First, the SQL: `ALTER TABLE t ALTER [COLUMN] c RESTART [[WITH] n]`
  (Postgres's identity syntax; a bare `RESTART` means 1), backed by
  `Txn.RestartIdentity` / `Txn.PeekIdentity` and Engine wrappers
  (`identity.go`). It moves a counter, not the schema, so it runs in the
  statement's transaction like `TRUNCATE … RESTART IDENTITY`: allowed in a
  block, undone by ROLLBACK, refused in a read-only block. In
  concurrent-writes mode the commit discards the cached allocator through
  `dirtySeqPrefixes`. Errors use Postgres's wording: `column "c" of
  relation "t" is not an identity column` → 55000, `RESTART value (0)
  cannot be less than MINVALUE (1)` → 22023. The 22023 row also covers
  ALTER SEQUENCE's RESTART errors, which were XX000. Second, the dump:
  `writeDump` (`pgwire/cmd/bytdb/schema.go`) emits one `RESTART WITH`
  line per identity column whose counter exists, right after that table's
  rows. Tests: `TestRestartIdentity` (both write modes: allocator
  invalidation, rollback, reopen, refusals), `sql.TestAlterColumnRestart`
  (spellings, BEGIN/ROLLBACK, read-only, refusals, tag), pgwire
  `TestAlterColumnRestartWire` and `TestSQLStateMapping` rows. In the shell,
  `TestSchemaAndDumpRoundTrip` now draws and deletes id 4 before the dump.
  The restore draws 5, and without the new line it re-issues 4. Docs:
  README grammar, `docs/features.md` Auto-increment, `docs/cli.md`
  `.dump`. **Release note:** the shell now uses unreleased root API, so
  pgwire's `GOWORK=off` build fails until the next root tag and pin bump
  (the N-031 trade-off). The workspace build is green. That release
  should be a minor one, since it adds SQL and API.
- **N-030** · raised `2026-1104-1337-bytdb-cli-shell` · closed 2026-11-04,
  `2026-1104-1351-n030-n031-estring-split-pgwire-replace`. **pgwire's simple-query splitter mis-split `E'...'`
  strings.** Fixed: `splitStatements` (`pgwire/split.go`) now hands each
  quoted region to `skipQuoted`. An `E` (or `e`) that starts its own token
  before the quote turns on `\` escapes, and a doubled quote is consumed
  inside the region, so `E'a''b\'; c'` stays one string. The token test is
  the lexer's `isIdentPart` (ASCII letters, digits, underscore), so
  `some'x\'` is still an identifier followed by a standard string. Tests:
  ten new `TestSplitStatements` cases, and `TestSimpleQueryEString`
  (`pgwire/server_test.go`), which sends a create, an insert of two
  E-strings holding `;` and a select in one simple-protocol buffer over pgx.
  It fails on the old splitter with "unterminated string literal". The
  shell scanner's comment (`pgwire/cmd/bytdb/scan.go`), which said pgwire
  didn't know E-strings, now says the two follow the same rules.
- **N-028** · raised `2026-1015-0809-memory-ceiling-result-row-cap` · closed
  2026-10-15, `2026-1015-1609-txn-write-cap`. **Cap the size of one write transaction.**
  `Engine.SetMaxTxnWrites(n)` / `MaxTxnWrites()` in `memguard.go`, default
  `DefaultMaxTxnWrites` = 10M (0 or less disables). The write past the cap
  fails with `bytdb.ErrTxnTooLarge` ("transaction write limit exceeded"),
  which pgwire maps to SQLSTATE 54000. The hint names the batching recipe.
  Counted on `Txn` (`Txn.writes`, charged in `InsertReturning` /
  `UpdateReturning` once a write is staged), not in `insertRow` /
  `updateRow`, because only `Txn` lives as long as a transaction. One-shot
  `Engine.Insert` / `Update` write a single row and cannot reach any cap.
  `Txn.Savepoint` / `RollbackTo` / `Release` mirror the kv savepoint stack
  with the count at each mark, so `ROLLBACK TO` gives writes back.
  `Txn.CheckWrites(n)` lets the SQL layer refuse early: `execUpdate`
  charges its pre-write materialization row by row, and a plain multi-row
  INSERT (no ON CONFLICT) checks its row count, so both fail before
  staging anything. **Decisions:** DELETE and TRUNCATE are exempt. A delete
  stages about 32 B/row against about 350–380 B/row for insert and update
  (measured, 200k rows, 3-column unindexed table), and it is how an
  operator frees space. The default is 10M rather than the backfill cap's 1M because dbc's
  `sql.write` loads a whole table in one transaction, so a few million rows
  is an ordinary load. `bytdbd -max-txn-writes`. Tests: `txnwrites_test.go`
  (counting, exemptions, savepoints, WriteTxn, disabled), `sql/txnwrites_test.go`
  (UPDATE / INSERT refused whole, ON CONFLICT DO NOTHING not over-charged,
  DELETE exempt, BEGIN block accumulation and ROLLBACK TO give-back), and
  `pgwire` `TestSQLStateMapping` / `TestResourceErrorsEndToEnd` (54000). Docs:
  README Monitoring memory, `docs/gotchas.md` Sizing, `docs/security.md`
  flag table. Released in `v0.22.0` (`3b2efdc`) and `pgwire/v0.22.0`
  (`bb7f808`).
- **N-027** · raised in dbc as its N-131 (dbc doc `2026-1006-1855-scripts-dir-resolution`) · closed
  2026-10-06, `2026-1006-1907-int-into-bool-coerce-v0.21.2`. **An integer 0/1 could not be stored in a bool column.** SQLite
  has no boolean type and returns a BOOLEAN column as int64 0/1, so dbc's
  `s.Copy("demo-sqlite", "demo-bytdb", "cats", …)` failed on `adopted` with
  "value does not fit column type" (`coerce` in `dml.go`). Fixed in `coerce`,
  so the Go API, `database/sql` and pgwire all accept it. An integer of any
  width that is 0 or 1 becomes false/true, the same rule as `database/sql`'s
  `driver.Bool`. Any other integer is refused with "integer for a bool column
  must be 0 or 1". Side effect: the SQL literal `INSERT … VALUES (1)` into a
  bool column is now accepted, where Postgres refuses it. Bound parameters and
  literals look the same by the time they reach `coerce`. Tests:
  `stdlib.TestIntParameterIntoBool` (INSERT and UPDATE via `$n`, plus the 2
  rejection) and new cases in `TestCoerceWidthsAndMismatches`. Both fail on
  the old `coerce`. `docs/features.md` notes the rule on the `BOOL` row. Released in `v0.21.2` (`38e193a`) and `pgwire/v0.21.2`
  (`b958b26`). dbc still has to bump to v0.21.2 to close its N-131.

- **N-026** · raised in dbc as its N-128 (dbc doc `2026-1006-1430-headless-dbc-copy`) · closed
  2026-10-06, `2026-1006-1520-date-input-accepts-timestamp-text`. **A `time.Time` could not be bound to a date column.**
  `stdlib.CheckNamedValue` sends every `time.Time` as `'2006-01-02
  15:04:05…'` UTC text, and `ParseDate` took only `YYYY-MM-DD`, so the insert
  failed with "invalid input syntax for type date". That blocked dbc's
  `dbc copy` / `s.Copy` of any date column into bytdb, since pgx reads
  Postgres dates as midnight-UTC `time.Time`. Fixed in `ParseDate` (`types.go`),
  not the driver. It now accepts every `ParseTimestamp` form, and keeps the date
  as written while dropping the time and zone, as Postgres does (checked
  against Postgres 17: `'2024-01-02 23:30:00-05'::date` is 2024-01-02, and
  `'2024-01-02 25:00:00'` is still an error). A bound `time.Time` therefore
  lands on its UTC day, the same day the Go API (`coerce` in `dml.go`)
  truncates one to. Tests: `TestValueTextRoundTrip/date_from_timestamp_text`,
  and `stdlib.TestTimeParameterIntoDate`, which fails on the old `ParseDate`.
  Released in `v0.21.1` and `pgwire/v0.21.1`. dbc still has to bump to
  v0.21.1 to close its N-128.

- **N-025** · raised `2026-1005-1022-add-column-if-not-exists-v0.20.0` ·
  closed 2026-10-05, `2026-1005-1107-compaction-stall-vacuum-verbose-notices`. **Skip notices go out at
  WARNING severity with SQLSTATE 01000.** Fixed: `noticeBody`
  (`pgwire/errors.go`) now sends:
  - `... already exists, skipping` as NOTICE 42P07, or 42701 for a column;
  - `... does not exist, skipping` as NOTICE 00000;
  - VACUUM VERBOSE's report as INFO 00000.

  VACUUM's `skipping "v" --- cannot vacuum non-tables` stays WARNING
  01000, because it is a WARNING in Postgres too. `sendNotice`
  (`pgwire/conn.go`) now sends a multi-line `Result.Notice` as one
  NoticeResponse per line. Before, VACUUM's joined skip warnings went out
  as a single message. Tests: `TestNoticeSeverities`
  (`pgwire/notice_test.go`) runs 13 statements over pgx and checks
  severity, code and message for each. Checked over the wire with
  bytdbd. Commit `5722154`.
- **N-024** · raised `2026-1003-0815-next-list-restore-sess-save-guard` ·
  closed 2026-10-05, `2026-1005-1107-compaction-stall-vacuum-verbose-notices`. **Nothing tells you whether a
  VACUUM is worth running, or what it reclaimed.** Fixed with the cheap
  version the item described:
  - btypedb v0.9.0 adds `LogStats()`, which returns epoch, size and
    `BaseSize` read under one lock.
  - bytdb's `Stats` gains `LogBaseBytes`, and `/metrics` gains
    `bytdb_log_base_bytes`.
  - VERBOSE is now kept rather than discarded (`(VERBOSE false)` turns it
    off), and `VACUUM VERBOSE` appends an INFO line:
    `compacted the storage log: B bytes before, A after (R reclaimed)`.

  `LogBytes - LogBaseBytes` is the growth auto-compaction measures. After
  a restart, the base is the whole file as found, so the growth
  understates the garbage until the first compaction. The `Stats` doc
  says so. `Engine.Compact` still returns only an error: VACUUM reads
  `LogState` on either side of it. Tests: `TestParseVacuum` (verbose
  cases), `TestVacuumVerbose`, `TestEngineCompact` (base assertions),
  `TestMetricsHandler`, and btypedb's `TestLogStats`. Commit `b841789`.
- **N-023** · raised `2026-1003-0815-next-list-restore-sess-save-guard` ·
  closed 2026-10-05, `2026-1005-1107-compaction-stall-vacuum-verbose-notices`. **Compaction's writer pause grows
  with database size.** The proposed fix (an early snapshot sync) wasn't
  enough on its own. Measured with a fast writer (`SyncNever`, 1 KB values),
  phase B's copy of the *tail* also grew with the database: ~400 MB of
  tail at 900 MB, because the tail is every append made while the snapshot
  streamed. With only the early sync, the worst stall got *worse*.
  btypedb v0.9.0 (`902e317`) runs an unlocked catch-up loop instead. It
  copies the tail so far and fsyncs, up to 4 rounds, until at most 1 MiB
  is left. Phase B then splices and syncs only that residue, and skips
  the sync when there is none. Measured phase-B lock hold at ~900 MB:
  v0.8.0 340–540 ms, v0.9.0 16–32 ms. Two follow-on fixes keep the
  auto-compaction policy unchanged:
  - `baseSize` excludes appends made after the snapshot streamed.
  - A successful run re-checks the policy, because a burst that ends
    during the catch-up has no later append to trigger it.

  Writers can still stall outside the lock when they outrun the disk (a
  `SyncNever` writer at memory speed saw 100–450 ms), probably from the
  kernel throttling writes. Under `SyncAlways`, each write pays its own
  F_FULLFSYNC, and old and new behave about the same. Tests: btypedb
  `TestCompactSyncsSnapshotBeforePausingWriters` (no tail, small tail,
  tail over the slack) and `TestAutoCompact` (now waits for chained runs).
  bytdb bumped to v0.9.0, `Engine.Compact`'s doc corrected (`d9631d3`).
- **N-022** · raised `2026-0925-1542-file-lock-release-v0.17.0` · closed
  2026-09-25, `2026-0925-1607-lock-in-btypedb-v0.18.0`. **The file lock covers only
  `bytdb.Open`.** Closed ahead of its trigger. The lock moved into btypedb
  v0.8.0 (`lock.go` there): `btypedb.Open` takes it, so raw opens are covered
  for every btypedb user. It sits on a new `fsys.Lock` seam, not
  `realFS.OpenFile` as first suggested, because locking the database file
  itself stops working after the first compaction rename. `Backup` locks its
  destination, and the new `btypedb.AcquireLock` guards `replicate.Restore`'s
  `destPath` through the rename. Both refuse a live file with `ErrLocked`.
  bytdb dropped its own copy (the lock is not reentrant) and aliases
  `ErrLocked = btypedb.ErrLocked`. Released in btypedb `v0.8.0` and bytdb /
  pgwire `v0.18.0`. Other btypedb consumers (cats, gonotes, grmob, …) get
  `ErrLocked` on a double open once they bump. Tests: btypedb `lock_test.go`,
  bytdb `TestLockRawKVOpen` / `TestLockBackupDestination`,
  `replicate/restore_lock_test.go`.

- **N-021** · raised in dbc, `2026-09-25` (no bytdb session doc) · closed
  2026-09-25, `2026-0925-1542-file-lock-release-v0.17.0`. **bytdb takes no file lock.** Two dbc processes
  (two TUIs, or a TUI and `dbc web`) opened the same `demo.bytdb` and both
  wrote its WAL without a word. Fixed: `Open` takes a non-blocking
  exclusive lock on a `<path>.lock` sidecar before btypedb touches the
  file, and fails with the new `bytdb.ErrLocked` (with `holder_pid`); `Close`
  releases it after the final fsync (`lock.go`, `lock_flock.go`,
  `lock_windows.go`, `lock_other.go`). Released in `v0.17.0`. dbc still has
  to bump to v0.17.0 and match `errors.Is(err, bytdb.ErrLocked)`. Tests:
  `lock_test.go`, including a real second process and a `kill -9` holder.
- **N-020** · raised `2026-0924-1717-drop-unique-constraint-bind-format-sqlstate` ·
  closed 2026-09-24, `2026-0924-1717-drop-unique-constraint-bind-format-sqlstate`.
  **`cannot drop a primary key column` maps to XX000.** Fixed, with the rest
  of the primary-key DDL errors. A wire probe found seven more that were
  mis-mapped:
  - **42P16** (the one-key invariant) now also covers a key column's
    DROP NOT NULL, ADD COLUMN ... PRIMARY KEY, CREATE TABLE with no key,
    and the parser's short "multiple primary keys".
  - **42703** covers a key naming an undeclared column
    (`primary key column not declared`) and Postgres's
    `column "x" of relation "t" does not exist` (ADD PRIMARY KEY, ALTER
    COLUMN).
  - **42701** covers a column named twice in a key and a RENAME onto a
    taken name. `duplicate primary key column` used to come back as 23505,
    because it contains the data-conflict wording "duplicate primary key".
    A client would have read a DDL typo as a unique violation. The 42701
    case now comes before 23505.

  Tests: new `TestSQLStateMapping` rows, including one pinning that a
  constraint's "does not exist" stays 42704. `TestPrimaryKeyDDLErrors`
  (`pgwire/server_test.go`) runs 11 statements over pgx.
- **N-019** · raised `2026-0924-1717-drop-unique-constraint-bind-format-sqlstate` ·
  closed 2026-09-24, `2026-0924-1717-drop-unique-constraint-bind-format-sqlstate`.
  **Dependency refusals map to XX000.** Fixed: `sqlstate`
  (`pgwire/errors.go`) maps every dependency refusal to 2BP01. When filed,
  the item named four. The code has eleven: the two "because other objects
  depend on it" wordings (DROP TABLE, DROP/RENAME COLUMN blocked by a
  CHECK), the two "a foreign key depends on" ones (unique index, PK
  replace), dropping an indexed column or an FK column, and the "referenced
  by a foreign key" refusals (drop/rename column, rename table, alter type).
  All eleven get 2BP01, even where Postgres would allow the change, because
  the remedy is the same in every case: remove the dependent object, then
  retry. TRUNCATE of a referenced table keeps Postgres's 0A000. Tests: 13
  new `TestSQLStateMapping` rows, and `TestDependencyRefusals`
  (`pgwire/server_test.go`), which triggers the refusals from real SQL over
  pgx. "Drop a column referenced by a foreign key" (`ddl.go:438`) is covered
  by a mapping row only. From SQL, an earlier check always fires first: a
  referenced column is always in the primary key ("cannot drop a primary key
  column") or in a unique index ("cannot drop an indexed column").
- **N-018** · raised `2026-0924-1559-pg-constraint-key-rows` · closed
  2026-09-24, `2026-0924-1717-drop-unique-constraint-bind-format-sqlstate`.
  **`DROP CONSTRAINT` refuses a unique constraint's name.** Fixed:
  `execDropConstraint` (`sql/check.go`) now tries unique indexes after
  checks and FKs, and drops a match through `Engine.DropIndex`, so it keeps
  DROP INDEX's refusal when an FK depends on the index. A plain index is not
  a constraint and still gets "does not exist". Test:
  `TestDropConstraintUnique`.
- **N-004** · raised `2026-0916-1557-sqlstate-gaps-constraint-catalog` ·
  closed 2026-09-24, `2026-0924-1717-drop-unique-constraint-bind-format-sqlstate`.
  **`bad parameter format code` maps to XX000.** Fixed: `sqlstate`
  (`pgwire/errors.go`) now maps it to 08P01 next to "wrong number of
  parameters". Tests: the `TestSQLStateMapping` row now expects 08P01, and a
  new case 3 in `TestBindFormatCountMismatchIsProtocolError` sends a Bind with
  format code 2 over the wire and checks the ErrorResponse's `C` field.
- **N-003** · raised `2026-0916-1557-sqlstate-gaps-constraint-catalog` ·
  closed 2026-09-24, `2026-0924-1559-pg-constraint-key-rows`. **`pg_constraint` omits primary
  keys and unique constraints.** Fixed: one `p` row per table and one `u` row
  per unique index, each with `conindid` set to the backing index and its oid
  reused as the constraint oid (`sql/syscat.go`). `conkey` and `confkey`
  (FK rows) are now filled as `{1,2}` literals; before, they were NULL on
  every row. `pg_get_constraintdef` renders `PRIMARY KEY (...)` and
  `UNIQUE (...)`. psql's `\d` index listing now joins the pkey to its
  constraint. Tests: `TestSystemCatalogKeyConstraints`, plus a new assertion
  in `TestPsqlDescribeTable`.
- **N-002** · raised `2026-0805-1820-benchmark-rerun-m1pro-doc-refresh` ·
  closed 2026-09-24, `2026-0924-1522-next-list-seed-view-catalog-v0.16.0`. **`bench/go.mod` pin goes stale on every release.**
  Tidied from v0.14.0 to v0.16.0, and bench now builds with and without
  `GOWORK=off`. The lasting fix is the new `/release` skill
  (`.claude/skills/release/SKILL.md`). It is the first written release
  routine, and step 5 tidies bench right after pgwire's pin bump, so the pin
  follows every release.
- **N-017** · raised in dbc, `2026-09-24` (no bytdb session doc) · closed
  2026-09-24, `2026-0924-1522-next-list-seed-view-catalog-v0.16.0`. **Views have no columns in the catalog.** Fixed:
  `pg_attribute` and `information_schema.columns` now list each view's
  output columns, and `information_schema.tables` lists views as `VIEW`. The
  columns come from describing the stored query with `staticView`, the same
  path EXPLAIN and wire Describe use, so nothing executes
  (`DB.viewColumns`, `sql/syscat.go`). A `catalogShapes` flag stops the
  recursion a view over `pg_attribute` would otherwise cause. Tests:
  `TestSystemCatalogViews` and `TestSystemCatalogBrokenView`. Checked over
  the wire with dbc's own column and table queries. dbc's bytdb-specific
  table query (`dbc/db/catalog.go:49`) can now fall back to the generic
  `information_schema.tables` one if wanted.
- **N-016** · raised `2026-0805-1854-occ-truncate-insert-race-flake-fix` ·
  closed 2026-09-24, `2026-0924-1522-next-list-seed-view-catalog-v0.16.0`. **Use Go 1.25's `WaitGroup.Go` for the
  `wg.Add(1)`/`go func` pairs in `seq_occ_test.go`.** gopls suggested it, and
  the item never reached a Next list. The rebuild found it already done:
  `seq_occ_test.go` has six `wg.Go(` calls and no `wg.Add(1)` left. They came in with
  commit `6145d14` (the `2026-0907-2325` backlog drain).

Closures before 2026-09-24 are recorded in the session docs' `## Next`
sections, for example
`2026-0916-1611` (release `v0.15.0`) and `2026-0916-1557` (SQLSTATE gaps,
`table_constraints`, bench tidy).
