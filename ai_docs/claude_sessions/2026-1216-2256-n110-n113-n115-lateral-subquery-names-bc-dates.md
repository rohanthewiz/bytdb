# Session: /work-next-list, batch 1: N-110, N-113, N-115

- **Session ID:** `5a83f34b-e665-4772-96c1-90777669b86b`
- **Date:** 2026-12-16
- **Base:** `27f06ef` (batch 7 of the previous run)
- **Machine:** Apple M3. The difftest Postgres is `bytdb-pg17` on :55433
  (17.11). A scratch bytdbd ran on :55440 (restarted per build by a
  scratchpad script), with a scratch `n110` database on the PG17 side for
  side-by-side probes.
- **Commits:**
  - `1c9169b` (N-110)
  - `f140c11` (N-113)
  - `f2d1015` (N-115)
  - then this doc, with the list's session stems filled in

The user resumed the `/work-next-list` run (`/sl`, then "continue where
we left off").

## Summary

### Triage (this run)

- **Doable**, all low value, taken in ID order: N-110, N-113, N-115,
  N-117, N-119, N-121, N-122, N-123, N-149.
- **Needs the user:**
  - N-033: a Windows terminal hand check.
  - N-124: a second timestamp type, or Non-goals (question in the item).
  - N-127: a btypedb `Tx.ReadView` and release (question in the item).
  - N-125: the item offers two directions and recommends neither.
- **Investigate at the end if time allows:** N-120, then N-128.

### N-110: LATERAL subqueries (and the psql catalog pieces)

The premise narrowed quickly: `\dP+` failed because bytdb had no explicit
`LATERAL` at all, only the implicit one for FROM functions (N-083).

- `parser.lateralRef` parses `LATERAL (query) alias [(cols)]` into a
  function item whose one argument is the subquery (`FromItem.Lateral`,
  `Table` is `*lateral*`). `LATERAL f(...)` falls through to the function
  item. A table named `lateral` still works.
- Carrying the body as an `*ExSub` argument means every walker over
  `FuncArgs` already reaches it: parameter binding, column masks, view
  dependencies, correlation, sequences.
- `typeLateralSub` types the body with the items to its left in scope.
  `lateralShape` derives names and types; a star expands from the body's
  own scope, because the typer gives `t.*` one "" type.
  `fromFuncScan.lateralRows` runs it per combined row through
  `runSubSelect`.
- UPDATE ... FROM / DELETE ... USING: the join's prefix starts with the
  target. The lateral body must not see it (Postgres), so the scan hides
  the first table (`hidden`).
- The typing pass now keeps typed function items when the full FROM scope
  fails to build, so the lateral item's own error (too many column
  aliases) is the one raised.
- Also added:
  - `pg_partition_tree`: always empty, because Postgres gives no rows for
    a plain relation.
  - `pg_am.amhandler`, as text names: the handlers have no pg_proc rows,
    so an oid couldn't print as a name.
  - The two access-method descriptions in pg_description.
  - An empty `pg_parameter_acl`.
- EXPLAIN shows `Subquery Scan on <alias>`.

### N-113: name errors in subqueries at statement start

`typer.subNameErr` resolves each column reference inside an expression
subquery, a LATERAL body or a derived table inside a subquery the way
evaluation does: innermost first, and the scope that claims the name
decides.

- It covers all five resolution points: ExCol, plain items, Pred leaves,
  and both aggregate-column forms.
- `typePending` now raises such an error instead of leaving the deferred
  CTE unknown. It recognises the error through `t.nameErr`.
- The check stays silent while a system catalog is in scope. Client tools
  send catalog queries with never-run branches naming catalog columns
  bytdb lacks. features.md documents the exception.

### N-115: BC dates and timestamps

- **Output.** `AppendTimestamp` and `AppendDate` print BC years as
  Postgres does, with ` BC` after the zone.
- **Input.** `splitEra` takes a trailing BC/AD word. `bcYearText`
  rewrites the year to the year in 1200..1599 congruent to it mod 400, so
  Go checks leap days by the BC calendar. The value then moves back by
  whole 146,097-day cycles, and a zone name reads LMT there.
- **Refused (22008):** year 0000, and anything before 4714-11-24 BC.
- **Also BC-aware:** `date_trunc` century and millennium, and `make_date`
  with a negative year; its range error now maps to 22008.

## Notes

- **Verification for each commit:** vet, staticcheck, the root, sql and
  pgwire suites, the whole PG17 difftest corpus (now 61 files with
  `9u`, `9v`, `9w`), side-by-side psql probes against PG17, and a scratch
  pgx client in all four query modes. N-115 also ran 30 s of each
  round-trip fuzz target.
- **For the release notes:**
  - N-110 adds LATERAL subqueries.
  - N-113 makes some statements that used to return NULL or no rows fail
    with 42703 or 42702 instead.
  - N-115 changes BC text from `-0049-01-01` to `0050-01-01 BC` and
    refuses `'0000-...'` input.
  - No new public Go API.
- **Pre-existing differences seen, not raised:**
  - bytdb's wording for qualified-column errors ("column "x" of relation
    "t"" vs PG's "column t.x").
  - `to_json(date)`, `row()`, `make_timestamp` and dates in
    `jsonb_build_object` are missing.
  - Month-name date input is missing.
  - `date_trunc` can return values before 4714 BC, where Postgres reports
    out of range.
- **Scratch:** `/private/tmp/claude-501/s/151503257385/scratchpad/n110`
  holds the server script, the compare script and the pgx clients.

## Next

Closed: N-110, N-113, N-115. Declined: None. Raised: N-152.
Deferred: None. Promoted: None. Moved: None. Updated: None.
Full list: `ai_docs/todo/next-list.md`.
