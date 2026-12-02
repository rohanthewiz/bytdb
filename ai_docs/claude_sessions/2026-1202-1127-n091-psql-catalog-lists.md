# N-091: psql 17's remaining catalog listings (\df, \dT, \do, ...)

Session: `377603e9-434d-4eca-847a-97670dc946bb` (continued from
`2026-1202-1059-n090-array-funcs`). The user pasted N-091 from
`ai_docs/todo/next-list.md`. Every query was captured live with `psql
-E` from the `bytdb-pg17` container against a scratch bytdbd
(`127.0.0.1:5439`, reached as `host.docker.internal`); bytdbd
advertises 16, so these are the queries psql 17 sends a v16 server.
Implementation commit `9d10ea4`.

## The sweep

The item listed 17 failing commands. A wider sweep (plain and `+`
forms) found more of the same kind: `\dFd \dFp \dFt \det \deu \da \dAc
\dAf \dAo \dAp \lo_list` and `\sf`. After the fix, 88 of the 89
commands swept run, including everything that worked before (`\dt[+]
\d[+] \di[+] \dv[+] \ds+ \dm \dE \dP \dA \dn[+] \du[+] \dg \l[+] \db[+]
\dp \z \dx \dRp \dconfig \drg \sv`). Only `\sf now` fails, at
`'now'::regproc` (N-092/N-093).

| Gap | Fix |
|---|---|
| 25 missing catalogs (`pg_proc`, `pg_operator`, `pg_cast`, ...) | `sql/syscat_psql.go`, all empty, Postgres's oids in `sysRelOIDs` |
| `pg_type.typrelid`, `typdefault`, `typacl`, ... | 11 columns on pg_type; `typelem`/`typarray` link text[] and text |
| `tableoid` (`\dd`, `\dL`, `\dD+`, `\dC+`, `\dc+`, `\des+`, `\dew+`, `\det+`) | visible last column on 12 catalogs |
| `*_is_visible` (10 kinds), `getdatabaseencoding`, `pg_char_to_encoding`, `pg_get_function_*` | `sql/catfuncs.go` |
| `pg_options_to_table` (`\des+` and the other FDW `+` forms) | two lock-step internal calls, `compositeSRFs` in `fromFuncCalls` |
| `format()` (`\dX`, `\dA*`) did not exist | `sql/format.go`, plus `quote_literal`, `quote_nullable` |
| `pg_catalog.string_agg(...)` (`\dAf`) | parser drops `pg_catalog.` before the aggregate/window checks |
| `::regoperator` (`\dAo`) | added beside regoper |
| pg_collation lacked `\dO`'s columns | added (v16's `colliculocale`) |

## Decisions

- **Empty is the answer, not a placeholder.** bytdb has no CREATE
  FUNCTION/OPERATOR/CAST/TRIGGER/RULE/..., no text search, FDWs,
  subscriptions or large objects. psql hides pg_catalog in most of these
  listings, so a fresh Postgres prints the same empty table. The
  listings it does not filter (`\dC`, `\dF`, `\dL`, `\dAc`) show
  Postgres's built-ins there; here they are empty, because bytdb's
  built-ins are compiled in, not catalogued. Whether to list them is
  N-093.
- **`tableoid` is visible.** Postgres's hidden system column. bytdb's
  descriptors have no hidden columns; making one hidden means every star
  expansion (projection, Describe, colneed, typecheck) skipping it, and
  a miss sends a RowDescription that disagrees with the DataRows. So
  it is an ordinary last column on pg_class, pg_type, pg_constraint
  (rows carry 1259/1247/2606) and nine empty catalogs, and `SELECT *`
  over them shows it. Documented in `docs/features.md` and the
  `syscat_psql.go` header. The constants `oidPg*Rel` exist because a
  sysTables row builder calling `sysRelOID` is an init cycle.
- **`pg_options_to_table`'s two columns.** bytdb's set functions yield
  one value per row. `compositeSRFs` maps the name to its column names,
  `fromFuncCalls` expands one FROM item into `name~option_name` and
  `name~option_value` calls over the same argument (stepped like ROWS
  FROM), and `fromFuncTable` names the columns. In a select list it is
  still unknown (42883); psql only uses it in FROM.
- **`format()` follows `text_format` (varlena.c)**, errors and codes
  included (22023 malformed/missing, 22004 `%I` NULL, 22003 past int32).
  Arguments render through `textArg`/`textOf`, the output-function
  rendering concat uses (`format('%s', true)` is `t`). Padding is capped
  at 1<<28 like `repeat` ("requested length too large"); Postgres's
  ceiling is 1 GB.
- **`quote_literal(anyelement)` casts**: Postgres defines it as
  `quote_literal($1::text)`, so `quote_literal(true)` is `'true'` while
  `format('%L', true)` is `'t'`. Difftest caught this.
- **money in concat**: `textArg` now casts money to text; concat printed
  `150` for `$1.50` (found comparing concat against PG17 while choosing
  format's rendering). jsonb's compact text (`{"a":1}`) is the
  documented divergence and stays.
- **Encodings**: Postgres's 42-entry numbering and `pg_encname_tbl`
  aliases, with `clean_encoding_name`. Every alias tried
  (`utf-8`, `Unicode`, `ISO-8859-1`, `win1251`, `windows-1252`, `koi8`,
  `mskanji`, `iso_8859_15`, `cp936`, ...) matches PG17 in the corpus.
  `pg_encoding_to_char` used to answer UTF8 for any argument; it reads
  the table now and has a static text type (so it can feed
  `pg_char_to_encoding`).
- **`pg_catalog.` qualified calls**: dropped at the top of `primary()`
  when `pg_catalog . ident (` follows, so aggregates, window functions
  and the SQL special forms see the bare name. Only pg_catalog: any
  schema already dropped on the generic call path, unchanged.
- `\dO`'s query reads `colliculocale` (v16's name; 17 renamed it
  `colllocale`). Kept the v16 shape, like `daticulocale`; N-081 decides
  the advertised version.

## Files

- New: `sql/syscat_psql.go`, `sql/catfuncs.go`, `sql/format.go`,
  `sql/testdata/psql17_catalog_lists.sql` (55 queries, verbatim, with
  PG17's column headers; `\dO`'s hand-copied),
  `sql/difftest/corpus/94_format.sql`.
- `sql/syscat.go` (pg_class/pg_type/pg_constraint tableoid, pg_type and
  pg_collation columns), `sql/syscat_more.go` (oids), `sql/srf.go`
  (composite expansion), `sql/funcs.go` (registration, money in
  textArg), `sql/expr.go` (`pg_encoding_to_char`, regoperator,
  funcTypes), `sql/parser.go` (pg_catalog qualifier),
  `pgwire/errors.go` (+ `errors_state_test.go`), `sql/psql_test.go`
  (`TestPsqlCatalogLists`, `TestPsqlListTypes`, `TestPsqlTableoid`,
  `TestPgCatalogQualifiedAggregates`, `TestPgOptionsToTable`),
  `docs/features.md`, `README.md`.

## Verification

- Mutation check: with the implementation stashed (new files moved
  aside) all five new tests fail; restored, they pass.
- All suites pass: root `./...`, `pgwire/...`, full difftest on PG17
  (`:55433`); `94_format.sql` matches PG17 row for row, SQLSTATEs
  included. gofmt and vet clean.
- psql 17 against the rebuilt bytdbd: 88/89 of the sweep; sample
  renders (`\df`, `\dT`, `\dT int*`, `\dO`, `\dAf+`, `\des+`, `\dd`)
  match Postgres's empty-list output.
- `/verify`: pgx v5.10.0 in simple, exec and cache-statement modes ran
  `\dT int*`, `\dAf+`, `\des+`, `\dO`, format with typed and untyped
  params, `pg_options_to_table($1::text[])`, the encoding functions,
  tableoid, qualified aggregates and `select * from pg_type`; described
  OIDs agree with the data in every mode, errors carry 22023/22004.
- The gopls diagnostics (`undefined: bytdb.IntTypeName`,
  `interval.ParseTypmodStyle`, ...) are the stale editor view noted in
  N-089; `go build` and the tests compile.

## Next

Closed: N-091. Declined: None. Raised: N-092, N-093. Deferred: None.
Promoted: None. Moved: None. Updated: None. Full list:
`ai_docs/todo/next-list.md`.
