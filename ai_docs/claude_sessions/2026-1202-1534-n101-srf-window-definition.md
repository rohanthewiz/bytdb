# N-101: set functions in a window's PARTITION BY or ORDER BY

Session: `54261e74-29a1-4e00-ba5a-cb899b446941`. This session did N-101,
the gap left by N-083 (`2026-1202-1516-n083-srf-grouped-nested`). Postgres
allows a set function in a window's PARTITION BY or ORDER BY, and bytdb
refused it with 0A000. It now expands the rows as Postgres 17 does.

## Semantics, probed on `bytdb-pg17` first

- Postgres computes a window's PARTITION BY and ORDER BY expressions
  below the WindowAgg. A set function among them makes the window input a
  ProjectSet, so the rows expand before any window runs. **Every** window
  of the query sees the expanded rows: `count(*) over ()` beside `count(*)
  over (partition by generate_series(1, 2))` is 8, not 4.
- The select list and the query's ORDER BY run above the WindowAgg. The
  planner (`split_pathtarget_at_srfs`, then setrefs) matches their
  subexpressions against what the window input computes. The match is
  against **whole** definition expressions:
  - `generate_series(1, 2)` or `generate_series(1, 2) + 1` beside
    `PARTITION BY generate_series(1, 2)`: 8 rows over 4 (it reads the
    column);
  - `generate_series(1, 3)` beside it: 24 (a call of its own, expanded
    above the windows);
  - a bare `generate_series(1, 2)` beside `PARTITION BY
    generate_series(1, 2) + x`: 16. The window input holds only the sum.
- Aggregate plus window: the ProjectSet sits between the Agg and the
  WindowAgg, so the groups HAVING kept are what expands.
- A frame offset is still refused ("not allowed in window definitions").
  A CASE inside a definition is refused. A CASE or COALESCE *around* a
  window call whose definition holds a set function is fine.
- **Probe trap:** wrapping a query in `select count(*) from (…) s` lets
  Postgres prune an unused window column, and the window goes away with
  it. The first probe of the `+ 1` case said 8 because of that. Sum
  every column (`count(*), sum(c), sum(g)`) to keep it alive.

## Design (new `sql/srf_window.go`)

- `windowSRFInputs(sc, wins, width)` collects the distinct definition
  expressions that hold a set function (deduplicated by `exprKey`, then
  structural equality). Each window that has one is replaced by a
  **copy**, whose expression reads column `width+k` through `exOrd`. The
  AST's own `ExWindow` nodes are never written to, since a prepared
  statement runs them again. It returns nil in the common case.
- `expand(env, base)` runs `srfExpand` over the input rows. Each step is
  a row of the input's columns followed by each expression's value. The
  rows are charged to the row budget. `computeWindow` needed no change:
  it partitions and sorts by the rewritten definitions, which read the
  new columns.
- `match(e)` substitutes subexpressions holding a set function, with
  copy-on-path, using the same containers as `srfCollect`. It does not
  enter `ExWindow`. `matchAll` applies it to a list.
- `execSelectWindow`: expand after materializing the base, and match
  `exprs` after `projectSelect`/`buildSortKeys`, so names and types come
  from the written expressions. The projection's combined row is still
  `base[:sc.width] + exprs`. The input columns sit past `sc.width`, and
  the no-SRF loop cuts the slice's capacity (`row[:w:w]`) so its appends
  don't overwrite the input columns that `env.row` still reads.
- `execSelectAggWindow`: the input row is a group row, of width
  `len(q.keys)+len(q.accums)`. `q.matchWindowInputs` rewrites
  `q.outs`/`q.sorts` through a pointer memo. `sortOutput` and `groupSRFs`
  tell an output-shared sort key apart by pointer identity, and the memo
  keeps it.
- Placement: `windowSRF` keeps only the argument and frame refusals. The
  CASE/COALESCE/aggregate tests in `srfNesting` use the new
  `srfOutsideWindows`, which doesn't enter window calls. A window call is
  still walked into, so a CASE *inside* a definition is caught.
- `errSRFUnsupported` lost its last caller and was removed, because
  staticcheck runs in CI and would flag U1000. pgwire's prefix/suffix
  mapping and its test line stay, since GOWORK=off pgwire builds against
  the pinned release, which still produces that message.
- EXPLAIN: `windowSRFLevels` (plain) and `aggQuery.windowSRFs` (aggregate)
  put the definitions' ProjectSet levels below the WindowAgg and count
  the levels above after matching. The shapes match PG17, apart from its
  Sort and Result nodes, which bytdb's EXPLAIN never draws.

## Tests and checks

- `TestSRFWindowDefinition` (`sql/srf_test.go`): 34 statements, each
  PG17's answer generated straight from the container, plus 6 EXPLAIN
  shapes, a prepared `$1::int` run with 1, 2 and 0, a view, and output
  names and types.
- `TestSRFPlacement`: the two "not supported" cases became two
  frame-offset refusals plus CASE around and CASE inside a definition.
  The frame refusal had no test before.
- `TestSRFRowBudget`: a window-input expansion over rows and over groups
  both trip the cap.
- FuzzExec: two N-101 seeds. 90s clean, 2.7M execs.
- Corpus: new `9f_srf_window_definition.sql` (53 statements, including 3
  `@error 0A000`). `9e`'s `@bytdb` line is now a normal query. The whole
  corpus passes against PG17 (`BYTDB_DIFF_PG_URL` set).
- `go test ./...` passes at the root and in pgwire. vet and staticcheck
  are clean.
- `/verify`: bytdbd plus pgx, over both the simple and extended
  protocols. Two mismatches came from the client's own wrong
  expectations. One was a hand-guessed sum (PG says `16 36 24`, as
  bytdb does). The other: Describe reports `generate_series(1, 2)` as
  int8 where PG says int4. That predates this work (`select 1` is int8
  too), because bytdb has one integer type.

## Gap found while probing (raised as N-104)

`ntile`, `percent_rank` and `cume_dist` are missing, and fail as a
*syntax error at "("*. `array_agg`/`string_agg` as window aggregates are
refused, and that refusal is documented in `docs/features.md`.

## Docs

`docs/features.md` has a new bullet for the placement, and the "refused
where Postgres allows" clause is gone. `docs/gotchas.md` lost the row for
this gap.

## Things worth knowing next time

- The LSP diagnostics in this workspace are stale: they flag fields that
  exist (`ExCast.SignFold`, `bytdb.JSONB`). Trust `go build`/`go vet`.
  They did catch one real bug, though, a swapped return order at a call
  site, so skim them before dismissing them.
- In zsh, `echo '\echo'` turns `\e` into ESC. Use `printf '%s\n'` to
  write psql meta-commands into a script.
- A probe harness that prints from inside `go test` needs `-v`, with
  stdout captured. Without `-v`, `go test` buffers the output, and a
  `2>` redirect captures nothing useful.

## Next

Closed: N-101. Declined: None. Raised: N-104.
Deferred: None. Promoted: None. Moved: None. Updated: None.
Full list: `ai_docs/todo/next-list.md`.
