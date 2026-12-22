# Session: the book's examples as a test

- **Session ID:** `8f5be325-e252-43a1-9ad1-3d86ab07daa5`
- **Date:** 2026-12-22
- **Continues:** `2026-1222-1515-bytdb-book` (same session)
- **Asked:** "yes, add the script and chapter sources as a test"

## What changed

- `0aa633a`: `book/`, a never-released module like `sql/difftest`. The
  annotated chapters are in `book/src`, the runner is `book_test.go`, and the
  annotations are documented in `doc.go`. CI has a `book` job and
  `docs/testing.md` a section. The pages in `docs/book` gained a "generated"
  comment and are otherwise unchanged.
- `5c91ee2`: chapter 22 no longer depends on the psql version.

## Decisions

- **Ported to Go.** The Python script became an ordinary `go test`. Its output
  matched the published pages exactly, the new comment aside.
- **`docs/book` is generated.** Edit `book/src`, then `go test -update`.
  `docs/book/toolshed.sql` is the exception and lives only there.
- **`sql refused` blocks** list statements that bytdb must refuse (Appendix
  C), so a feature that starts to work fails the test until the book is
  corrected.
- Hidden blocks must print nothing, which makes them assertions.
- A missing `psql`, `curl` or `openssl` skips a chapter locally and fails it
  in CI.

## Bugs found on the way

- `exec.Command` looks in the test's own `PATH`, not the one given to the
  child, so the shell never started and an ignored error hid it. Not
  starting is fatal now.
- The generated Go had its imports in map order, so every run compiled every
  example again. Sorted, and with `-trimpath`, a run takes 14 to 18 s once
  compiled.
- psql 18 words the `\dt` heading differently, which failed the first CI run,
  and cannot run `\d TABLE` against bytdb at all (N-180).

## Evidence

- Six deliberate breaks in a copy of the book were each caught: a wrong
  output, a page without a source, a supported statement listed as refused, a
  wrong error, the app without its double-lending check, and an example that
  doesn't compile.
- Passes on macOS (repeated runs) and in a `golang:1.26` container; chapter 23
  also with an in-memory `/tmp`. staticcheck v0.8.2 is clean.
- CI on `5c91ee2`: `book` and the other jobs passed. `test (macos-latest)` was
  still queued when this was written.
- Chapter 22's psql commands print the same with psql 16, 17 and 18.

## Next

Closed: N-178. Declined: None. Raised: N-180. Deferred: None. Promoted: None.
Moved: None. Updated: None. Full list: `ai_docs/todo/next-list.md`.
