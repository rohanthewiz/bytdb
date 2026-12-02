# N-077: set-returning functions in FROM and the select list

Session: `760f556a-5b4b-4b73-b593-926a310ab980`. One item: the user
pasted N-077 from the Next list (set-returning functions: nothing in
bytdb returned a set; `regexp_matches`, `regexp_split_to_table`,
`generate_series` and `unnest` were missing). Both steps the item
sketched were done: FROM-clause functions and select-list expansion
with Postgres 10+'s lock-step rule. No user decisions were needed.

## Design

New `sql/srf.go` holds the mechanism; its file comment has the diagram.

- **Library.** A set function is an ordinary `scalarFunc` whose new
  `set` field opens a lazy iterator (`srfIter`) over its evaluated
  arguments. Typing uses the usual `typ` rule, so Describe, column
  types and argument casts needed nothing new. `callScalarFunc` refuses
  a set function reached as a scalar with Postgres's run-time message
  `set-returning function called in context that cannot accept a set`.
  Strict: a NULL argument opens an empty set.
- **One runner.** `srfRunner` steps several expressions in lock-step
  (ProjectSet): one output row per step, an exhausted call gives NULL,
  stop when all are exhausted. It polls the statement context every
  1024 steps, since a series has no scan to poll from.
- **FROM.** The parser keeps a function item as a FROM item (it does
  *not* lower it to a CTE). psql's publication query passes a
  correlated column (`pr.prattrs`) to `generate_series` inside a
  correlated subquery, so hoisting it to statement level would break
  psql. Parser: `WITH ORDINALITY` and `AS g(c, ...)`, stored as new
  `FromItem.Ordinality` / `ColAliases`. `buildScope` builds the item as a
  virtual table (`scopeTable.fn`, with `rows = [][]any{}` as the
  "virtual" marker so every planner path skips indexes, pushdown and
  column masks). `runJoin` materializes the rows of later steps once
  per run, under the row budget. The first step is streamed by `rec`
  instead, so `count(*) FROM generate_series(1, 1e9)` costs no memory.
  Arguments are evaluated in an env with an empty own scope and the
  run's `outer`, which gives LATERAL-free semantics: the enclosing
  query's row is visible, the sibling FROM items are not.
  Multi-array `unnest(a, b)` is one unnest call per array; a scalar
  function in FROM is a one-row table.
- **Typing.** `typer.core` types each function item first
  (`typeFromFunc`) and stores the verdict in the unexported
  `FromItem.fn` (`fromFuncType`: typed calls, column types, or the
  typing error). A typing error is raised only when the scan is built,
  which keeps psql's never-run subquery (it uses `array_upper`, unknown
  to bytdb) working, as it did while such scans were an error only if
  built. A reference to an earlier FROM item (Postgres's implicit
  LATERAL) is refused with 0A000. Only items to the left count, since
  Postgres doesn't let a function see itself or later items.
  UPDATE ... FROM and DELETE ... USING type theirs too
  (`typeTargetFuncs`). A reference to the target is Postgres's 42P10
  `invalid reference to FROM-clause entry`.
- **Select list.** `execSelect` rewrites set calls in the per-row
  exprs (items and hidden ORDER BY keys) into `exSRFRef` placeholders
  (`selectSRFs` / `rewriteSRFs`, copying only paths that contain a
  call). For each joined row it runs the runner and evaluates the exprs
  once per step, with `exEnv.srf` holding the current elements. Sort,
  top-N, DISTINCT, LIMIT/OFFSET and UNION all see the expanded rows.
  `subNeedsExecutor` routes subqueries with a set call to the full
  executor.
- **Placement** (`checkSRFPlacement`, run on every typed core). It
  gives Postgres's errors for WHERE, JOIN conditions, HAVING, CASE,
  COALESCE, aggregate and window arguments, and "must appear at top
  level of FROM". VALUES is refused in the parser (both the query form
  and INSERT), and UPDATE SET in `typer.update`. bytdb-only refusals:
  the select list of an aggregate or window query (those paths sort and
  limit groups before projecting), GROUP BY, and nested set calls.
  These are raised as N-083.
- **Functions.** `generate_series` (bigint; numeric, keeping
  addition's display scale; timestamp + interval, where a date bound
  becomes a timestamp; overflow ends an integer series; PG17's errors
  for a zero, NaN or infinite step or bound). `unnest(text[])`, which
  also accepts an untyped `ARRAY[...]` (see N-084).
  `regexp_matches` and `regexp_split_to_table`, plus their citext
  versions; the shared split loop is `splitParts`.
- **Walkers.** FROM-function arguments are now counted and bound for
  `$n` (params.go), scanned for views (views.go; function names are no
  longer collected as table names, so a view over `generate_series`
  has no bogus dependency), checked for `nextval` (sequence.go),
  walked for drop dependencies (drop.go), and treated as correlated by
  the subquery memo (subcache.go).
- **EXPLAIN:** `Function Scan on generate_series g`, and `ProjectSet`
  over the core when the select list expands.
- **pgwire** maps the new messages: 42725 (not unique), 42P10 (alias
  count, target reference), 42803 (aggregate in FROM), 0A000
  (placements, LATERAL), 22023 (generate_series arguments).

## Evidence

- **PG17 probes** (docker `bytdb-pg17`, three batches of ~40
  statements) fixed every expectation: column naming (alias rules,
  `WITH ORDINALITY AS t` gives `t, ordinality`, `AS u(p)` on two arrays
  gives `p, unnest`), types (date bounds → timestamptz), lock-step
  padding, error wordings and codes.
- **Tests:** `sql/srf_test.go`, 7 tests, ~130 statements, plus the
  documented workarounds. `pgwire` `TestSQLStateMapping` has 19 new
  rows.
- **Corpus:** `sql/difftest/corpus/90_srf.sql`, 96 statements, green
  against PG17. 3 `@bytdb` divergences (LATERAL, aggregate-query
  select list, nested); 1 `@notype` (`ARRAY(SELECT ...)` is described
  as text; pre-existing, N-084). The 73 non-error statements were run
  alone on PG17 in a rolled-back transaction, and all succeed, so none
  of them matches only because both sides errored.
- **Suites:** root, sql, pgwire and difftest all pass. `go vet` and
  staticcheck v0.8.2 (CI's pin, installed in the scratchpad) are
  clean.
- **Fuzz:** FuzzExec has 6 SRF seeds and a 100k result-row cap (a
  series' size is one literal away). Runs of 60s, 45s and 40s had no
  failures.
- **/verify:** bytdbd on a scratch db with a pgx v5.10 client, 37
  checks over the simple and extended protocols. Covered: OIDs (20,
  1184, 1700, 25, 1009), lock-step padding, correlated FROM functions,
  views, `$1` re-execution and Describe (`generate_series(1, $1)` → int8
  param), 8 SQLSTATEs, EXPLAIN shapes, and `statement_timeout` cancelling
  a streamed 1e11 series (57014) with the connection healthy after.
  Then a restart: 2 views over set functions survive WAL replay.

## Gotchas found

- `generate_series($1, $2)` with both parameters untyped is 42725
  "not unique", in Postgres 17 too (checked with PREPARE). My verify
  check first expected int8, wrongly.
- The typing pass gives `ARRAY[...]` no static type (`""`), so a call
  over one printed `function unnest() does not exist`. `unnestTyp`
  accepts `""`; the general gap is N-084.
- FuzzExec's long "0 exec/s" stretches are the fuzz minimizer, not a
  hang. With `-fuzzminimizetime 0` it holds a steady ~50k exec/s, and a
  timing log showed no input over 1s. Saved as memory
  `fuzzexec-stalls-are-minimization.md`.
- A first draft checked LATERAL against the whole FROM scope, which
  would have refused `generate_series(1, n) AS n` with `n` from an
  outer query. Only items to the left are in scope in Postgres.
- `UPDATE` on an empty table never evaluates its SET, so a set
  function there needs the typing-time refusal, not only the run-time
  one.

## Environment

- Docs: features.md (new set-returning functions entry; citext,
  arrays, regexp and atlas sentences), gotchas.md (rows for the
  refused placements with workarounds, and `unnest` returning text;
  `regexp_matches`, `regexp_split_to_table` and `unnest` removed from
  the unsupported lists).
- No new public API: the `FromItem` fields `ColAliases` and
  `Ordinality` are AST additions; the rest is unexported.
- pgwire's change is message mapping only, so a `GOWORK=off` pgwire
  build against the released pin still compiles.

## Next

Closed: N-077. Declined: None. Raised: N-083, N-084. Deferred: None.
Promoted: None. Moved: None. Updated: N-055.
Full list: `ai_docs/todo/next-list.md`.
