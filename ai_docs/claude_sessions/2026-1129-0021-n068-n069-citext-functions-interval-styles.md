# N-068, N-069 (part): citext functions, IntervalStyle, to_char(interval)

Session: `9dfe0b51-d960-4ae5-aa1e-3bae21f2f8c3`. This is the fifth batch
of the unattended `/work-next-list` run. The run's triage is in
`2026-1128-2124-n070-n057-n058-setop-types-caret-int-casts`. Commits:
`9af8787` (N-068) and `e3f28ef` (N-069's IntervalStyle and to_char).

## N-068: citext's case-insensitive functions

- **Resolution (`citextCall`).** Postgres picks the citext version
  when at least one of its citext positions holds a citext and the rest
  hold citext or an untyped literal. Text casts to citext only by
  assignment, so a text column forces the text version. The decision is
  made in `typer.funcExpr` before the generic citext → text cast
  erases the types.
- **Rewrite (`citextRewrite`).**
  - strpos and translate are expressed in plain functions, exactly as
    the extension's SQL does, and keep their names.
  - replace and split_part go to internal `replace~ci` /
    `split_part~ci`. `~` can't occur in a lexed identifier, so SQL
    can't call them, and `exprName`/`exprText` strip the suffix, so
    columns are still `replace`.
- **Semantics.** They follow the extension's regexp-based definitions:
  - The needle is quoted (QuoteMeta) and matched with `(?i)`.
  - `pgRegexpRepl` expands regexp_replace's `\&` (match) and `\\`
    (backslash); `\1`..`\9` expand to nothing, since a quoted pattern
    has no groups.
  - split_part is an array subscript: 0, negative or out of range is
    NULL.
- **`translate()` is new.** It didn't exist for text.
- **Raised N-074.** bytdb has no regexp_* functions at all, so their
  citext versions couldn't be done. Settling them involves RE2 vs ARE,
  the replacement syntax, and SRFs.

## N-069: IntervalStyle and to_char(interval)

- **`interval/style.go`.** `Style`, `ParseStyle`, `AppendStyle` and
  `StyleText` port EncodeInterval's postgres_verbose, sql_standard and
  iso_8601 branches line for line. The tests use the manual's example
  table plus edge cases (zero, fractions, singular units). One
  expectation was corrected to Postgres's regression output
  (`+0-0 -1 +1:00:00`): mixed signs always print the year-month part.
- **Session.**
  - `intervalStyleErr` refuses only non-styles, with Postgres's
    "Available values" hint.
  - SET stores the canonical name, so SHOW prints `iso_8601`.
  - `Session.IntervalStyle()` is nil-safe: a pgwire unit test builds a
    conn without a session.
  - Startup parameters go through the same `setVar`.
- **Output.** pgwire's DataRow loop styles text-format interval cells
  (binary is unchanged) and reports `IntervalStyle` in the startup
  ParameterStatus. In the SQL layer, `castValFrom` text casts read
  `env.intervalStyle()`, which covers `::text` and `||` (the typer casts
  typed operands to text there). string_agg elements keep the default
  style.
- **`to_char(interval)`.** `toCharInterval` uses interval_to_char's
  fields and DCH rules:
  - HH24 is unbounded, and HH is mod 12 with 0 shown as 12.
  - A negative field widens its pad by one, by the sign of the field,
    not of the printed remainder.
  - MS, US and DDD have fixed widths, and DDD uses 30-day months.
  - Names, D and AM/PM raise "invalid format specification for an
    interval value", mapped to 22007.
- **Left open in N-069 for the user.**
  - `'infinity'::interval`: Postgres 17 has it, and bytdb and the
    corpus follow PG16.
  - sql_standard's sign rule for *input*: literal coercion has no
    session context.

## Verification

- **New tests.**
  - Unit: `sql/citext_funcs_test.go`, `interval/style_test.go`,
    `sql/interval_style_test.go`. The old `TestIntervalStyleSetting`
    now accepts iso_8601 and refuses `iso`.
  - Wire: `TestIntervalStyleOverWire` covers text cells per style,
    `::text`, binary unchanged, startup ParameterStatus, and the style
    set by a startup parameter. `TestToCharIntervalCode` checks 22007.
- **Difftest corpus.** It gained cases in `83_citext.sql` and
  `81_interval.sql`. They are unrun, because no Postgres is reachable
  here.
- **Suites and static checks.** `go test ./...` passes on root and
  pgwire, and staticcheck is clean.
- **`/verify`.** Under iso_8601, binary intervals decode fine. pgx's
  own *text* interval decoder rejects the ISO form ("bad interval
  format") in the simple protocol. That's pgx's limitation, identical
  against a real Postgres.

## Files

- New: `interval/style.go`, `interval/style_test.go`,
  `sql/citext_funcs_test.go`, `sql/interval_style_test.go`.
- Changed:
  - sql: `funcs.go`, `typecheck.go`, `expr.go`, `explain.go`,
    `session.go`, `interval_test.go`.
  - pgwire: `conn.go`, `errors.go`, `interval_test.go`.
  - Corpus: `sql/difftest/corpus/83_citext.sql`, `81_interval.sql`.
  - Docs and list: `docs/features.md`, `docs/gotchas.md`,
    `ai_docs/todo/next-list.md`.

## Gotchas

- **pgwire needs the next release.** pgwire now calls
  `Session.IntervalStyle` and `interval.Style`, so a `GOWORK=off`
  pgwire build against v0.25.0 fails until it ships. That's the normal
  between-releases state, and the lockstep release fixes it.
- **Column names come from the typed tree.** `exprName` runs on the
  typed tree, so renaming a call during typing changes its output
  column name unless exprName undoes it.

## Next

Closed: N-068. Declined: None. Raised: N-074. Deferred: None.
Promoted: None. Moved: None. Updated: N-069 (styles and to_char done;
PG17 infinity left as a question, sql_standard input noted). Full list:
`ai_docs/todo/next-list.md`.
