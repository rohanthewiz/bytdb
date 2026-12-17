# Session: /work-next-list, batch 5: N-114, N-141, N-142, N-143

- **Session ID:** `69bfbdb9-54a6-41b1-9708-6d92e1a0f60f`
- **Date:** 2026-12-16
- **Base:** `05d29e6` (batch 4's session doc)
- **Machine:** Apple M1 Pro, using the throwaway PG17 container (17.11)
  on 127.0.0.1:55434.
- **Commits:**
  - `4139097` (N-114)
  - `cccd9fc` (N-141, N-142)
  - `70f7d0f` (N-143)
  - then this doc

## Summary

This batch continues the unattended `/work-next-list` run with four
small Postgres-parity items:

- **N-114** (Validate): checked against PG17. Parity holds, so there is
  no code change.
- **N-141:** the per-column `pg_get_indexdef` now quotes the column.
- **N-142:** the catalog functions now have result types.
- **N-143:** three settings now use Postgres's mixed-case names.

## Changes

### N-114 (`4139097`)

PG17 prints `'PT010203.5'::interval` as `01:02:03`, the same as
bytdb. Postgres's `AdjustFractMicroseconds(fval, 1, ...)` drops the
fraction in the basic hhmmss form, which is what the port does.

PG17 and bytdb also agree on:

- `.25`
- `P00010203T040506.5`
- `PT0102`, which is 102 hours
- the extended `PT01:02:03.5`, which keeps its fraction
- `PT010203,5`, which is an error

A line in `81_interval.sql` now checks this against Postgres.

### N-141, N-142 (`cccd9fc`)

**N-141.** `indexdef`'s per-column branch now returns `quoteIdent` of
the key column, as `pg_get_indexdef_worker` prints a column key.

- `TestNP46PgIndexesMatchesIndexdef` had pinned the unquoted name and
  now expects `"Odd Col"`.
- I checked psql over the wire with a scratch `bytdbd` on :55499, which
  I stopped by its pid afterwards.
  - `\d "Ia Odd"` shows Definition `"Odd Col"`, as in Postgres.
  - `\d ia`'s Indexes listing is unchanged.

**N-142.** `funcTypes` (`sql/expr.go`) now types as text every catalog
function that `evalFunc`'s legacy switch serves:

- `format_type`
- `pg_get_userbyid`
- `pg_get_indexdef`, `pg_get_constraintdef`, `pg_get_expr`,
  `pg_get_viewdef`
- `pg_get_partkeydef`, `pg_get_triggerdef`, `pg_get_ruledef`,
  `pg_get_statisticsobjdef_columns`
- `col_description`, `shobj_description`
- `pg_size_pretty`, `array_to_string`

PG17's `pg_proc` has all of them as text, except `pg_get_userbyid`,
which is `name`. bytdb's catalogs carry names as text, so text is used
for it too.

`regexp_replace(pg_get_indexdef(oid), ...)` now resolves. Both corpus
`@todo` lines in `9s_catalog_caches.sql` are removed and now checked
against PG17.

### N-143 (`70f7d0f`)

PG17's `pg_settings` has exactly three mixed-case names: `DateStyle`,
`IntervalStyle` and `TimeZone`.

- New `settingName` in `sql/vars.go` maps the lower-case keys to those
  spellings.
- It is used for:
  - the `pg_settings` name column (`syscat_more.go`)
  - SHOW ALL's rows
  - SHOW's column label: Postgres heads `show datestyle` with
    `DateStyle`.
- Lookups still fold case.
- Sorting the lower-case keys gives Postgres's case-insensitive listing
  order (`data_sync_retry`, `DateStyle`, `deadlock_timeout`).
- Tests: new `TestN143SettingNames`, plus a corpus line in
  `9s_catalog_caches.sql`.

## Verification

- Each commit: `go vet`, the sql and pgwire suites, and the PG17
  difftest corpus pass.
- `cmp.sh` compared every changed output with PG17. One difference
  remains, and it isn't a bug: PG17 orders `pg_settings` with its
  en_US collation, while bytdb orders by byte (C). The container also
  reports TimeZone `Etc/UTC` where bytdb has `UTC`.

## Next

Closed: N-114, N-141, N-142, N-143. Declined: None. Raised: None.
Deferred: None. Promoted: None. Moved: None. Updated: None. Full list:
`ai_docs/todo/next-list.md`.
