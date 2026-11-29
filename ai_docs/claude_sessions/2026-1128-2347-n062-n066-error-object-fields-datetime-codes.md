# N-062, N-066: ErrorResponse object fields, datetime input codes

Session: `9dfe0b51-d960-4ae5-aa1e-3bae21f2f8c3`. This is the second
batch of the unattended `/work-next-list` run on 2026-11-28. The first
batch is in `2026-1128-2124-n070-n057-n058-setop-types-caret-int-casts`,
which also has the run's triage. The two items share
`pgwire/errors.go`, so they went out in one commit (`db1689e`). The stem
is the time the batch started (23:47).

## N-062: object fields on integrity violations

**Before.** The error's serr context fields (`table`, `column`,
`constraint`, `op`) all went into DETAIL as `k: v` pairs. The CHECK row
violation and every FK violation had no table or constraint field at
all.

**Design.**

- `errorBody` computes the SQLSTATE first. That needed the `pos` field
  up front (`sqlPos`), because the code depends on it.
- For class 23 only, `objFields.take` lifts `table`, `column` and
  `constraint` out of the field walk. `write` emits them after `P`, in
  Postgres's order: `s` (always `public` when a table is known), `t`,
  `c`, `n`. The first value of each kind wins, since a twice-wrapped
  error repeats `table`.
- Other classes keep their fields in DETAIL. A 42P01's `table: nope`
  is context, not Postgres's object report, and Postgres leaves `t`
  empty there.
- New fields at the sources:
  - `sql/check.go` checkRow (23514 on insert and update).
  - `sql/fk.go` child-side and parent-side violations.
  - The root `fk.go` validateExistingRefs (ADD FOREIGN KEY over orphan
    rows).
- The FK's table is the **referencing** table from both sides. That
  follows ri_ReportViolation's `errtableconstraint(fk_rel, …)`.
- **Bugs fixed on the way.**
  - The child-side DETAIL named the parent's columns (`Key (id)=(99)`).
    Postgres names the child's FK columns (`Key (pid)=(99)`).
  - ADD FOREIGN KEY's DETAIL "some row's key is not present in table"
    is now `Key (pid)=(42) is not present in table "p"`.

**Left over.** Unique and not-null DETAIL is now just `op: insert`.
Postgres writes `Key (id)=(1) already exists.` and `Failing row
contains (…)`. Raised as N-073.

## N-066: datetime SQLSTATEs

- **Malformed text.** `invalid input syntax for type date` and
  `… timestamp` map to 22007, beside interval's existing case. That
  case sits before the generic 22P02 rule.
- **Field out of range (beyond the item).**
  - `ParseDate` and `ParseTimestamp` remember whether any layout failed
    with a field-range `*time.ParseError`, whose Message ends in
    " out of range" ("month out of range", "day out of range").
  - If one did, the error is `date/time field value out of range`
    (22008), datetime.c's DTERR_FIELD_OVERFLOW.
  - Only a layout that matched the shape far enough to read the field
    can report that, so malformed text still gets 22007.
- **Test update.** `sql/datetime_uuid_test.go` pinned the syntax wording
  for `'2024-13-40'`. It now expects the overflow, and a malformed case
  keeps the syntax check.

## Verification

- **New tests.**
  - `pgwire/error_fields_test.go`. TestErrorObjectFields covers every
    class-23 path through pgx's PgError fields and DETAIL, and checks
    that other classes leave the fields empty. TestDatetimeInputCodes
    covers literals, casts, typed literals, insert values and bound
    text parameters, 22007 vs 22008.
  - `datetime_range_test.go` (root package).
- **Difftest corpus.** `72_input_forms.sql` gained 5 cases. They are
  unrun, because no Postgres is reachable here.
- **Suites and static checks.** `go test ./...` passes on root and
  pgwire, and the difftest parse passes. gofmt, vet and staticcheck
  v0.8.2 are clean on root, sql and pgwire.
- **`/verify`.** A scratch bytdbd and pgx: `errs.go` in the scratch
  client prints the PgError fields when `BYTDB_ERRS=1`. The fields and
  codes matched Postgres's for every violation probed.

## Files

- New: `pgwire/error_fields_test.go`, `datetime_range_test.go`.
- Changed:
  - Root package: `types.go`, `fk.go`.
  - sql: `fk.go`, `check.go`, `datetime_uuid_test.go`.
  - pgwire: `errors.go`.
  - Corpus: `sql/difftest/corpus/72_input_forms.sql`.
  - Docs and list: `docs/features.md`, `ai_docs/todo/next-list.md`.

## Gotchas

- **Root package changes.** `types.go` and `fk.go` are in the bytdb
  module. pgwire built with `GOWORK=off` against v0.25.0 won't see
  N-062's new FK and CHECK fields or N-066's 22008 until the next
  release. The workspace build and tests do see them.
- **Hour 24.** Postgres accepts hour 24 (`'2024-01-01 24:00'` is the
  next midnight). Go's parser calls it out of range, so bytdb reports
  22008 where Postgres succeeds. This is pre-existing and not touched
  here.

## Next

Closed: N-062, N-066. Declined: None. Raised: N-073. Deferred: None.
Promoted: None. Moved: None. Updated: None. Full list:
`ai_docs/todo/next-list.md`.
