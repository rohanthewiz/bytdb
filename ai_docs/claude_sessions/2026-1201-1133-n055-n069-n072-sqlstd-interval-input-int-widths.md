# N-055 to Roadmap, N-069 (2) sql_standard interval input, N-072 declared integer widths

Session: `a1a18860-5d16-4b43-bc49-4370c72976e5`. This is the first batch
of an unattended `/work-next-list` run on 2026-12-01.

## Prelude: the PG16 corpus, finally run

The last run's wrap said no Postgres was reachable. In fact the
`bytdb-numeric-pg` container (`postgres:16`, port 55432, password `pg`)
had been up for two weeks. All 22 corpus files pass against it,
including the ~50 cases the 2026-11-28/29 run added and couldn't check
(N-061, N-064, N-066, N-067, N-068, N-069, N-071):

    cd sql/difftest && BYTDB_DIFF_PG_URL='postgres://postgres:<pw>@localhost:55432/postgres?sslmode=disable' go test -run TestCorpus -count=1 .

The nested `sql/difftest/go.work` uses `../..` and `../../pgwire`, so
the corpus runs against the working tree. It does not use `../btypedb`,
so btypedb comes from the pinned version.

## Triage

- **Done:** N-055 (moved to Roadmap), N-069 part (2), N-072.
- **Still to do in this run:** N-073 (DETAIL wording) and N-074
  (regexp_*).
- **Need the user:**
  - Questions already written into the items: N-063, N-065, N-069 (1)
    and N-075.
  - N-076 is release timing: tag btypedb v0.11.1 and cut v0.26.0.
  - N-033 is a hand check on a Windows terminal.

## N-055 → Roadmap (`1045bbc`)

atlas inspection needs several sessions of catalog work, and no
consumer has asked for it. The last run had already called it a
Roadmap candidate. The trigger is someone wanting `atlas schema
inspect` against bytdb.

## N-069 (2): sql_standard reads a leading sign over every field (`f333381`)

- **Postgres's rule.** DecodeInterval's force_negative: under
  `intervalstyle = sql_standard`, a first field starting with `-` makes
  every field negative, provided no later field has a sign of its own.
  The years-months form's inner `-` doesn't count, and neither does
  `ago`.
- **Applied per field as decoded.** It is not applied to the totals
  afterwards. PG16 confirms this: `'-1.5 2:00:00'` is -1 day -14:00:00,
  where negating the totals would give -10:00:00. `'-0 2:00'` is
  -02:00:00.
- **The interval package.** `interval.ParseTypmodStyle(s, typmod,
  style)` is new, and `ParseTypmod` is its postgres-style wrapper.
  `leadingSignOnly` makes the test. `decode` and `decodeNumber` take
  `forceNeg`, and a clock field negates `itm.usec` right after it is
  decoded, since a clock overwrites usec.
- **Where the session's style reaches the parser.** `DB.intervalStyle()`
  is new, and `exEnv.intervalStyle` delegates to it.
  - `typer.coerceLit`, through `coerceLitStyle`: literals for columns,
    comparisons, IN lists and ANY.
  - The typmod column path.
  - `castToInterval`.
  - RANGE frame offsets.
  - UPDATE and ON CONFLICT SET values, and ALTER ... USING.
  - pgwire's `decodeParamStyle`, for text-format parameters.
  - **Left with the postgres reading:** the engine Go API, stored
    defaults, and the set-op/IN-key paths that the typer has already
    coerced.
- **string_agg needed nothing.** It refuses a non-text argument (42883,
  as Postgres does), and `string_agg(v::text, …)` goes through the
  styled cast.
- **Tests.**
  - `interval/sqlstd_input_test.go`: 34 PG16-probed inputs, each in
    both styles, plus the typmod case `'-1 2'` day to hour, and a
    20k-case print/parse round trip.
  - `TestIntervalStyleSQLStandardInput` (sql): every path, round trips,
    and other styles reading the postgres way.
  - `TestIntervalStyleSQLStandardParams` (pgwire). It fails without the
    pgwire change, which was checked by stashing that change.
  - Five cases at the end of `81_interval.sql`, which match PG16.
- **Docs.** The gotchas row now lists only `'infinity'::interval`.
  `features.md` describes sql_standard input.

## N-072: columns keep their declared integer width (`cac8e32`)

- **Engine.**
  - `Column.IntBytes` is 2 for smallint, 4 for integer, and 0 for
    bigint. Old descriptors carry 0 and read as bigint. The JSON field
    is omitempty, so `descFormatVersion` isn't bumped. Validation
    allows 0, 2 or 4, and only on TInt.
  - `enforceTypmod` calls `enforceIntWidth`, which gives "integer out
    of range" / "smallint out of range" (22003; pgwire already mapped
    both).
  - `bytdb.IntTypeName(c)` is new.
- **ALTER COLUMN TYPE between widths.**
  - A width-only change skips `rebuildTable`. Widening publishes the
    descriptor. Narrowing runs `checkIntWidth`, a read-only scan.
  - It is allowed on FK columns, because the values stay int64.
    Before, `TYPE bigint` on an int FK column was a no-op that
    succeeded. Refusing it now would have been a regression.
  - `usingIsIdentity` ignores width. A cast narrower than the target
    (`a::smallint` into integer) is a real conversion. Its stale "int
    casts don't range-check" comment is fixed.
- **SQL layer.**
  - The parser's `typeMods.IntBytes` comes from `intTypeBytes(name)`.
  - `serialTypes` is now `map[string]int` (serial 4, smallserial 2,
    bigserial 8, stored as 0).
  - `ColDef`, `AlterColumnType` and `toEngineColumn` carry the width.
  - A quoted DEFAULT is checked at CREATE (`smallint default '40000'`
    fails, as in PG16). An unquoted one fails only at insert, as in PG.
  - `typer.value` sends untyped text for a narrow int column through
    `castVal`, so the message is int4in's: `value "3000000000" is out
    of range for type integer`.
- **Catalogs.**
  - `colTypeOID` gives 21/23, and `colTypeLen` gives attlen 2/4.
  - `colDataType` and `colUdtName` give integer/int4 and
    smallint/int2.
  - `colNumericPrecision` gives 16/32.
  - The CLI's `columnTypeName` uses the width, so `.schema` output
    round-trips.
- **Not changed.** Result and parameter OIDs stay int8 (20).
  Expression typing is still all bigint. An integer identity column is
  bounded by its column (22003) rather than by its sequence's maximum
  (PG says 2200H, "reached maximum value of sequence"). This is
  documented in `features.md`.
- **Behaviour checked on PG16.** ALTER TYPE does not check DEFAULTs.
  `int default 3000000000` passes CREATE. `insert (1.5)` into int
  rounds rather than erroring (this was already bytdb's behaviour and
  is untouched).
- **Tests.**
  - `int_width_test.go` (engine): bounds, narrow Go ints, reopen,
    validation, AddColumn, and ALTER with no log growth, a failed
    narrowing leaving the table unchanged, and FK columns.
  - `sql/int_width_test.go`: 13 spellings in information_schema and
    pg_attribute, every write path's message, defaults, identity past
    smallint, and ALTER.
  - `pgwire/int_width_test.go`: 22003 in DescribeExec, Exec and simple
    modes. The simple protocol inlines parameters as quoted text, so
    that mode gets the text-input message.
  - The new corpus file `85_int_width.sql` matches PG16.
- **Seven existing expectations changed** from bigint/int8 to
  integer/int4, as Postgres reports them: misc_cover, psql describe
  table and index, syscat_more, syscat (twice), and pgwire orm.
  - `TestSumOverflow` and pgwire's `TestPreparedStatementAfterSchemaChange`
    stored int64 extremes in `int` columns, and now declare `bigint`.
  - `TestAlterTypeIdentityUsingSkipsRewrite` keeps its cases. Its
    premise comment is rewritten: GORM re-sent the ALTER because bytdb
    reported bigint.
- **`/verify`.** bytdbd on :5439 was driven by a pgx client. Every
  refusal is 22003 in both protocols, and information_schema shows the
  widths. After a restart, both still hold. Narrowing was refused and
  then succeeded with USING, and widening succeeded.

## Checks

- Root, pgwire and `cmd` tests are green.
- gofmt, vet (root and pgwire), `go vet` on bench, and staticcheck
  v0.8.2 via `go run` are clean. The `staticcheck` binary on PATH is
  built with go1.23 and can't load go1.26, so use `go run
  honnef.co/go/tools/cmd/staticcheck@v0.8.2`.
- The full PG16 corpus passes (23 files).

## Gotchas for the next session

- **Postgres is reachable:** the docker container `bytdb-numeric-pg`
  (postgres:16) on 55432. Probe Postgres's behaviour with `docker exec
  -i bytdb-numeric-pg psql -U postgres -X -q`. To print one style's
  parse in another, insert into a temp table under the first style,
  then select under the second.
- The "file changed on disk" notices for `int_width_test.go` came from
  this session's own python edits.

## Files

- **New:**
  - `interval/sqlstd_input_test.go`
  - `int_width_test.go`
  - `sql/int_width_test.go`
  - `pgwire/int_width_test.go`
  - `sql/difftest/corpus/85_int_width.sql`
- **Changed:**
  - `interval/parse.go`
  - `engine.go`, `numeric.go`, `alter.go`
  - `sql/{coerce,expr,typecheck,window,exec,upsert,alter,ast,parser,sql,syscat,syscat_more}.go`
  - `pgwire/{values,conn}.go`, `pgwire/cmd/bytdb/format.go`
  - `docs/{features,gotchas}.md`
  - `sql/difftest/corpus/81_interval.sql`
  - Nine test files' expectations
  - `ai_docs/todo/next-list.md`

## Next

Closed: N-072. Declined: None. Raised: None. Deferred: N-055.
Promoted: None. Moved: None. Updated: N-069 (part 2 done; (1) remains a
question for the user). Full list: `ai_docs/todo/next-list.md`.
