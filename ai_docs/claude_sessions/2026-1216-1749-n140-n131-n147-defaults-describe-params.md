# Session: /work-next-list, batch 1: N-140, N-131, N-147

- **Session ID:** `69bfbdb9-54a6-41b1-9708-6d92e1a0f60f`
- **Date:** 2026-12-16
- **Base:** `7c1bba1` (NP-48..50)
- **Machine:** Apple M1 Pro. A throwaway `postgres:17` (17.11) container,
  `bytdb-pg17-nl`, runs on 127.0.0.1:55434 for the corpus and spot checks
  (`citext` extension created in its `postgres` database). The `app-pg`
  container on :55433 belongs to another app and was not touched.
- **Commits:** `677667b` (N-140), `8811d4d` (N-131), `dc7f4a7` (N-147),
  then this doc with the list's session stems filled in.

## Summary

The user ran `/work-next-list` with no arguments: work every Open item that
doesn't need their input, commit and push each, and wrap every 2–3 items.
This is the first batch, so the triage lives here too.

### Triage (whole run)

- **Doable:** N-140, N-131, N-147, N-138, N-146 (+N-118, a duplicate),
  N-127, N-133, N-134, N-135 (+N-129, N-136's zone code), N-124, N-110,
  N-113, N-115, N-117, N-119, N-121, N-122, N-123, N-126, N-132, N-136,
  N-137, N-139, N-141, N-142, N-143, N-145, N-148 (gotchas line), N-149,
  N-150, and N-114 in Validate (a PG17 run is available here).
- **Needs the user:**
  - N-033: a Windows terminal hand check.
  - N-125: the item asks whether to follow Postgres's frame-head quirk or
    keep the SQL definition, with no recommendation.
  - N-120: the item says to investigate before fixing, and its two fixes are
    a design choice. It may be investigated at the end of the run.
  - N-128: open-ended work across btypedb. Left for last.

### Done in this batch

- **N-140:** a quoted DEFAULT on a uuid, bytea or citext column is now
  stored as quoted output text and applied (it used to be stored as `null`,
  so inserts got NULL). Timestamp and date defaults are stored as text too,
  so `column_default` no longer shows raw microseconds or days.
- **N-131:** Describe types the right side of `?` as text and of `?|`/`?&`
  as text[], both as WHERE leaves and inside general expressions.
- **N-147:** LIMIT/OFFSET placeholders are described as bigint in derived
  tables, CTEs, UNION arms, subqueries, INSERT queries and UPDATE/DELETE
  subqueries.

## Changes

### N-140
- `sql/sql.go`: `renderDefault` calls the new `typedDefaultText`, which
  turns a coerced `[]byte` (uuid, bytea), `bytdb.CIText`, or an int64
  timestamp or date into its output text. `renderLit` then quotes it.
- `default.go`: `columnDefaultValue` reads a bytea default's `\x` text
  (or raw text) into bytes before `coerceColumn`, so ADD COLUMN backfills
  work. Before this, coerce refused a string for a bytes column.
- `alter.go`: `castDefault` gained a `[]byte` arm (bytea/uuid targets,
  through `castToText`) instead of failing.
- Tests:
  - `TestN140TypedLiteralDefaults` (`sql/default_test.go`) checks CREATE,
    ADD COLUMN backfill, citext, `column_default`, and ALTER TYPE.
  - The comment on `TestNP46MutableDefaultsNotShared` is updated.
  - A `dl` block in `sql/difftest/corpus/9s_catalog_caches.sql`. It uses
    timestamptz because a timestamp column's RETURNING is still described
    as timestamptz (N-124).
- Not changed: `column_default` still lacks Postgres's `::type` suffix, as
  for every literal default.

### N-131
- `sql/describe.go`: `inferPredParams` switches on `pr.Op`: OpKeyExists
  gives TString, and OpKeyExistsAny/All give TTextArray.
- `sql/typecheck.go`: the new `keyOp`. The `ExCmp` arm coerces an untyped
  right side to the key type, so a Cond leaf is typed too. Without this,
  `(doc ? $1) = true` was described as OID 0.
- `pgwire/jsonb_key_param_test.go`: `TestJSONBKeyOperatorParams` (pgx)
  checks the OIDs and results. It fails on the old code with 22P02.

### N-147
- `sql/describe.go`: the new `noteNestedLimitParams` runs at the start of
  `describeInto`, before the typing pass, because `note` keeps the first
  inference. It walks with `eachSelect` (from `sql/drop.go`). UPDATE and
  DELETE start from a synthetic `Select{Where, Items: SetEx}`.
- `pgwire/nested_limit_param_test.go`: `TestNestedLimitParams` covers 5
  shapes plus UPDATE and DELETE. All 6 described OIDs are wrong on the old
  code.
- Checked by hand: psql's `\bind 3` on the derived-table shape against a
  scratch bytdbd answers 3.
- `binder.count` was left as it is: a parameter the client declares as
  text is still refused, as Postgres refuses it.

## Verification

- `go vet` and `go test ./... -count=1` pass for the root module and
  pgwire. N-140 ran the full root module. N-131 and N-147 ran sql and
  pgwire.
- The difftest corpus passes against PG17 17.11 on :55434.
- `staticcheck` passes. The one in `~/go/bin` was built with go1.24 and
  can't load the go1.26 module, so a current build was installed to the
  session scratchpad.
- `gofmt -l` reports two files nobody touched here:
  `replicate/replicator_test.go` and `sql/np_phase6_test.go`.

## Tools for the rest of the run

All of these live in the session scratchpad:
- `cmp.sh "sql"` runs SQL through `bytdb :memory:` and through PG17 inside a
  rolled-back transaction.
- `listop.py close|validate|nongoal ID 'account'` moves a next-list item
  and writes a `SESSDOC` placeholder, which the wrap replaces with the
  doc's stem.

## Next

Closed: N-140, N-131, N-147. Declined: None. Raised: None.
Deferred: None. Promoted: None. Moved: None.
Updated: None. Full list: `ai_docs/todo/next-list.md`.
