# Session: N-164, outer aggregates in a subquery's FROM and over subquery arguments

- **Session ID:** `fd50534e-2b8b-4c15-85aa-15d9840fd66f`
- **Date:** 2026-12-21
- **Run:** the user handed over N-164 from `ai_docs/todo/next-list.md`
  (Open; raised in `2026-1221-0012-n105-outer-level-aggregates`), then
  `/sw`.

## What changed

N-105 moved an aggregate that reads only an enclosing query's columns
to that query, but two shapes stayed refused (0A000) where Postgres
runs them: a call in a derived table / FROM function / LATERAL body
inside the subquery, and a call whose argument holds a subquery. Both
run now, with Postgres 17's answers.

**(1) The hoist reaches into the subquery's FROM** (`sql/outer_agg.go`).

- `aggHoist.sel` walks each FROM item's typed verdict `FromItem.fn`
  (`fromFunc`: a FROM function's calls at the subquery's depth, a
  LATERAL body one deeper) and the bodies of the derived tables it names
  (`derivedBody`, at the subquery's own depth: the parser lifts a derived
  table to a statement WITH entry that runs per run of its subquery with
  the subquery's outer row as its enclosing row, N-103).
- `typePending` keeps the body typed against its real scopes in the new
  unexported `CTE.scoped`. `typer.derived` maps every InSub entry's name
  to the typed statement's own With element, so the hoist rewrites it
  there and sets `CTE.hoisted`.
- A hoisted entry is always deferred (`execSelectWith`, never tried at
  statement start) and runs `scoped` as it stands (`deferredBody`, no
  per-run retyping, which would bring the moved call back).
- `typer.withEntries` (the With loop, moved out of `sel`) raises
  `typer.inWith`; `typePending` waits until it is zero. Before, a derived
  table in a derived table was typed there with no enclosing scope and
  spent (typePending types each entry once), so it could never be hoisted.
- `starPending`: a `select *` body is typed in place too, and its shape
  described from the typed body (types would otherwise have regressed to
  text for star-over-derived shapes after the `inWith` change; caught by
  an A/B probe, now pinned by `TestDerivedInDerivedShapes`).
- `typer.probeOuter` / `readsOuter`: while the With pass types an InSub
  body that holds an aggregate (`anyAggIn`), a column no scope claims
  makes the entry pending even when it describes fine. That catches
  `sum((select t.n))` in a derived body, where the outer column hides
  in a nested subquery the description never resolves.

**(2) A call's level counts what its subqueries read** (Postgres's
`check_agg_arguments`, which walks sublinks adjusting `varlevelsup` by
depth).

- The ExAgg typing case became `typer.aggCall`. A call whose parts hold
  a subquery (`aggReadsSubquery`) pushes a `levelFrame{base: ts}` while
  its parts are typed. Every column typed inside (`typer.colRef`, which
  now fronts `subNameErr` at its four sites, plus `noteKeyCol` for legacy
  GROUP BY / ORDER BY names, which skips a name that is one of the
  query's own output names) and every call (`noteAgg`) is noted at its
  level minus its distance from `base`. The level is
  `min(minVar, minAgg)`; `held == level` is the nesting error.
- `unsure` is set wherever the pass leaves part of a core untyped
  (unknown table, FROM function typing error, a pending body that fails,
  an unclaimed name). A call whose level then came out above 0 is
  `ExAgg.pinned`, and `take` leaves it in place (refused, 0A000, as
  before). So is a call holding a call of a level further out (`held >
  level`), which `take` already refused when the held call was direct.
- `ExAgg.deepLevel` makes `accumFor` trust `LevelsUp` over `outerOnly`
  (which does not look inside subqueries): `sum(t.n + (select t2.y))
  from t2` is the subquery's own.

**Found and fixed along the way** (`sql/subselect.go`):
`decorrelateSelect` turned a subquery's `ORDER BY w`, where `w` is its
own `AS` alias, into an outer column reference: `column "w" does not
exist`. An AS alias now wins, as in Postgres (output names first).

Docs: `docs/features.md` (Subqueries: the new places, the subquery
argument rule), `docs/gotchas.md` (the old two-shape entry replaced by
the remaining shape, N-165; the `u.*` + outer-call text typing; N-166).

## Evidence

- Postgres 17 (`bytdb-pg17`) probed for ~55 shapes, values, names, types
  and SQLSTATEs.
- Tests: `TestOuterAggsInSubqueryFrom` (20 values, 5 refusals),
  `TestOuterAggsOverSubqueryArgs` (16 values, 3 refusals, names and
  types), `TestOuterLevelAggregatesStillRefused` (now the N-165 shapes plus
  the ambiguity check), `TestDerivedInDerivedShapes` (values and result
  types), `TestSubqueryOrderByAlias`; three FuzzExec seeds (checked to run
  clean on the fuzz schema).
- Corpus: 9zb gets an `oa3` table and 42 new entries (the two
  `@todo N-164` lines now plain; 2 new `@todo N-165`), 9m 8 new. Full
  corpus passes against PG17.
- Root, `./sql` and pgwire `./...` suites (re-run after the last code
  change); race on the subquery / derived / aggregate / window / lateral
  tests; vet; staticcheck v0.8.2 (rebuilt offline into the scratchpad);
  gofmt: clean.
- FuzzExec 90 s: 3.36M execs, no failure.
- Allocations per run (`testing.AllocsPerRun`, `git archive HEAD` +
  sibling btypedb as base): prepared point read 33 / 33, point 28 / 28,
  GROUP BY 132 / 132, join 89 / 89, correlated subquery 416 / 416,
  expression aggregates 112 / 112, N-105 outer call 132 / 131, derived
  table in a subquery 1009 / 1011, call over a subquery argument 80 / 82.
  The first cut was 1114 on the derived-table case: an ungated probe
  plus a second typing (failed `scope.resolve` lookups build `serr`
  errors with caller location), and `aggParts`' slice reached the heap
  in `aggReadsSubquery` though `-gcflags=-m` said otherwise; both fixed
  (memory `typer-unresolved-lookups-allocate`).
- `/verify` over pgx (bytdbd :5439, scratch db): 22 shapes x simple,
  extended (exec) and describe-cached modes, values, `$n` inside and
  beside the moved calls, 42803 / 0A000 codes: 66 / 66.

## Found along the way

- Pre-existing wrong answers fixed by this work: `select (select s from
  (select sum((select t.n)) s) d) from t` was 10 | 20 | 30 | NULL
  (Postgres 60); the same with `where false` counted 1 row, not 0.
- D12, `(select max(s) from (select u.*, sum(t.n) s from u) d)`, answers
  right but types `text` (Postgres `bigint`): describing the star body
  goes through `resolveAgg`, which refuses the not-yet-moved call, so
  the shape stays unknown. A `upTyp`-based `exprType` tweak did not reach
  that path and was backed out. Listed in gotchas, not raised.
- UPDATE / DELETE with a derived table are refused outright in bytdb
  ("WITH and derived tables are only supported in SELECT statements"),
  so Postgres's 42803 for an outer call there is not reachable. Not
  raised.
- `select * from t, generate_series(1, (select sum(t.n)::int))`: Postgres
  42803, bytdb an implicit-LATERAL failure: raised as N-166.

## Next

Closed: N-164. Declined: None. Raised: N-165, N-166. Deferred: None.
Promoted: None. Moved: None. Updated: None. Full list:
`ai_docs/todo/next-list.md`.
