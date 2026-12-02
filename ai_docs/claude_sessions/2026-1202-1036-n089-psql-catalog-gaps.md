# N-089: psql 17's `\l+`, `\dp` and `\dx` against the catalog

Session: `773aa1af-8e98-4c67-b277-9506f4201fb2` (continued from
`2026-1202-1024-n088-array-concat`). The user pasted N-089 from
`ai_docs/todo/next-list.md`. Each failing query was captured live with
`psql -E` from the `bytdb-pg17` container against a scratch bytdbd
(`127.0.0.1:5439`, reached as `host.docker.internal`). bytdbd advertises
server version 16, so these are the queries psql 17 sends to a v16
server, not the v17 forms.

## The gaps

| Command | Failure | Fix |
|---|---|---|
| `\l+` | 42P01 `pg_catalog.pg_tablespace` | `pg_tablespace`, `pg_database.dattablespace`, `pg_has_role`, `pg_database_size` |
| `\dp` | `column "relacl" of relation "c"` | `pg_class.relacl`, `pg_attribute.attacl` |
| `\dx` | 42P01 `pg_catalog.pg_extension` | `pg_extension` (+ its regclass oid 3079) |

After the first fix a wider sweep (~37 meta-commands) found three
neighbours, fixed in the same commit because they were the same kind
of gap and one-liners:

| Command | Failure | Fix |
|---|---|---|
| `\db+` | `pg_tablespace_location(bigint)` (newly reachable once pg_tablespace existed) | `pg_tablespace_location` → `''`, `pg_tablespace_size` → 0 |
| `\dn+` | `column "nspacl"` | `pg_namespace.nspacl` |
| `\d <sequence>` | 42P01 `pg_catalog.pg_depend` (the "Owned by" lookup) | `pg_depend` (empty) |

## Decisions

- **pg_extension is empty.** CREATE EXTENSION parses as a no-op and
  citext/pgcrypto/uuid-ossp functionality is built in, so there's no
  extension object. Postgres lists plpgsql in every database; bytdb
  has no procedural language, so listing it would be a lie. A tool that
  checks pg_extension before `CREATE EXTENSION IF NOT EXISTS` runs the
  no-op, as on a fresh Postgres.
- **Sizes stay 0.** `pg_database_size` and `pg_tablespace_size` join
  `pg_relation_size` & co. at 0 (`pg_size_pretty` is a constant
  `0 bytes`), so `\l+` and `\db+` show `0 bytes`, as `\dt+` already did.
  `Engine.Stats().LogBytes` could give a real database size, but
  `Stats()` reads runtime metrics on every call and nobody has asked.
- **ACL columns are text[] and NULL.** `relacl`, `attacl`, `nspacl`,
  `spcacl`, `datacl` are aclitem[] in Postgres; NULL means default
  privileges, which is every object's state since bytdb has no GRANT.
  They have to be arrays because psql runs `array_length` /
  `array_to_string` over them (the same lesson as `reloptions` in
  N-088). `datacl` changed from text to text[].
- **pg_depend is empty.** bytdb refuses `OWNED BY` a column, so a
  sequence never has an owner. DROP … CASCADE dependencies (N-056) are
  computed at drop time, not stored; listing them here was left alone.
- **pg_has_role is always true**, like the `has_*_privilege` family:
  the one role is a superuser.
- **pg_tablespace** lists `pg_default` (1663) and `pg_global` (1664),
  both owned by role 10; the database's `dattablespace` is 1663.
  `pg_class.reltablespace` stays 0 (Postgres's "database default").
- Postgres's catalog oids were added to `sysRelOIDs`: pg_tablespace
  1213, pg_extension 3079, pg_depend 2608. Adding tables shifts the
  synthetic 4_000_000_000+i oids of other system tables, which the code
  already documents as not stable across releases that add tables.

## Files

- `sql/syscat.go`: pg_tablespace, pg_extension, pg_depend; the new
  columns on pg_class, pg_attribute, pg_namespace, pg_database; the
  tablespace oid constants.
- `sql/syscat_more.go`: sysRelOIDs entries.
- `sql/sessinfo.go`: `pg_has_role`, `pg_tablespace_location`.
- `sql/expr.go`, `sql/funcs.go`: `pg_database_size`,
  `pg_tablespace_size` alongside the other size stubs (knownFuncs,
  evalFunc, funcTypes).
- `sql/psql_test.go`: six new tests with psql's queries verbatim:
  `TestPsqlListDatabasesVerbose`, `TestPsqlAccessPrivileges`,
  `TestPsqlListExtensions` (also asserts the 3079 regclass),
  `TestPsqlListTablespaces`, `TestPsqlListSchemasVerbose`,
  `TestPsqlDescribeSequenceOwner`. The header comment lists them.
- `docs/features.md`, `README.md`: psql command lists and catalog
  table lists.

## Verification

- Mutation check: with the five implementation files stashed and the
  tests kept, all six new tests fail; restored, they pass.
- All suites pass: root (`./...`), `pgwire` (and its cmd packages), and
  difftest against PG17 (`BYTDB_DIFF_PG_URL` :55433). gofmt and vet are
  clean.
- psql 17 against the rebuilt bytdbd: `\l+ \dp \dx \db+ \dn+ \d s` all
  render, and `\l \dt+ \d+ users` are unchanged.
- `/verify`: pgx v5.10.0 in simple, exec and cache-statement modes ran
  the `\l+` and `\dx` queries plus probes. The ACL columns describe as
  OID 1009 and decode as NULL, `dattablespace` is 1663, and
  `pg_has_role($1,…)`, `pg_database_size($2)`,
  `pg_tablespace_location($3)` and `pg_tablespace where oid = $1` bind
  and return true/0/''/pg_default.
- The gopls diagnostic `undefined: bytdb.IntTypeName` in
  `syscat_more.go` is a stale editor-workspace view; `go build` and the
  tests compile it fine.

## Sweep results (for N-091)

Working: `\dt[+] \d[+] \d <seq> \di[+] \dv[+] \ds+ \dm \dE \dP \dA
\dn[+] \du[+] \dg \l[+] \db[+] \dp \z \dx \dRp \dconfig`.

Still failing: `\df` pg_proc · `\dT` pg_type.typrelid · `\dD`
pg_type.typdefault · `\do` pg_operator · `\dC` pg_cast · `\dc`
pg_conversion · `\dL` pg_language · `\dF` pg_ts_config · `\dy`
pg_event_trigger · `\dRs` pg_subscription · `\des`/`\dew` foreign
server/FDW · `\drds` pg_db_role_setting · `\dl`
pg_largeobject_metadata · `\ddp` pg_default_acl · `\dX`
pg_statistics_obj_is_visible · `\dd` pg_constraint.tableoid · `\dO`
getdatabaseencoding() · `\sv` array_remove (N-090).

## Next

Closed: N-089. Declined: None. Raised: N-091. Deferred: None.
Promoted: None. Moved: None. Updated: N-090 (psql's `\sv` needs
`array_remove`; value low → medium). Full list:
`ai_docs/todo/next-list.md`.
