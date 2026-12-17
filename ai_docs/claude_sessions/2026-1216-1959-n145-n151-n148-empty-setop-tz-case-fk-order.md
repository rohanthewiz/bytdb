# Session: /work-next-list, batch 7: N-145, N-151, N-148

- **Session ID:** `69bfbdb9-54a6-41b1-9708-6d92e1a0f60f`
- **Date:** 2026-12-16
- **Base:** `8a6f222`
- **Commits:**
  - `8584e03` (N-145)
  - `8ea863d` (N-151)
  - `fb92680` (N-148)
  - then this doc

This is the continuation after the plan change. The run stopped here at
the user's request.

## Summary

### N-145: empty set operations read as stored tables

The cause was not CTE scoping:

- A set operation that keeps nothing (an empty INTERSECT or EXCEPT)
  returns nil rows.
- A vtab holding nil rows reads as a stored table, so the scan planned
  a primary-key get against the engine, and the engine has no such
  relation.
- A temporary stack print in `Txn.desc` found it (reverted).
- The arm's WHERE only mattered because it emptied the result.

User-written CTEs and views over an empty set operation failed the same
way.

The fix: `materialized` (`sql/sql.go`) builds every CTE, view and
deferred-subquery vtab with a non-nil row slice. The NP-47 comparison
test no longer skips the shape.

### N-151: tzdata names in any case, on every platform

`internal/tz/fold.go` adds `foldZone`, the fallback when
`time.LoadLocation` misses:

- It searches Go's sources in Go's order: `$ZONEINFO`, the platform
  directories, then GOROOT's zoneinfo.zip.
- Directories are matched one path component at a time, as Postgres's
  `scan_directory_ci` does; the zip by its member names.
- The file found is loaded under its canonical spelling.
- Directory listings and zip names are cached.

Verification:

- On Linux (`golang:1.26` container), Go refuses `america/new_york` and
  `Load` resolves it, with offset -4h in July.
- The tests use their own directory and zip sources, so the
  case-sensitive path also runs on macOS.

### N-148: documented, not matched

Postgres's answer for two keys (NO ACTION and CASCADE) from one child
row to one parent row depends on which key was created first. bytdb's
doesn't, and it matches Postgres's answer for one of the two orders. A
gotchas row explains the difference.

## Notes

- The PG17 container had been removed by `docker stop` (it runs with
  `--rm`). It was recreated as `docker run -d --rm --name bytdb-pg17-nl
  … -p 127.0.0.1:55434:5432 postgres:17` (17.11) and stopped again at
  the end.
- Verification for each commit: vet, staticcheck, the sql, pgwire and
  root suites, and the PG17 difftest.

## Next

Closed: N-145, N-151, N-148. Declined: None. Raised: None. Deferred:
None. Promoted: None. Moved: None. Updated: None. Full list:
`ai_docs/todo/next-list.md`.
