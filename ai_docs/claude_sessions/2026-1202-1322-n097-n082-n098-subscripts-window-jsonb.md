# N-097, N-082, N-098: subscripts, named windows, the jsonb question

Session: `5a8f6e30-6290-4d4f-9fed-69895246c24a`. This doc covers the third
batch of an unattended `/work-next-list` run. The earlier batches are
`2026-1202-1249-n094-n095-n096-sum-bytea-like-ops` and
`2026-1202-1301-n087-n084-n080-names-arrays-ts`. The stem gives the time
the batch started (13:22), and the list's Closed lines refer to it.

## N-097: array and catalog-vector subscripts (`5a7d828`)

- `sql/subscript.go`. The typing pass decides how `e[i]` indexes and
  records the decision on `ExIndex`, which gains `Kind` (`idxKind`:
  undecided, array, vector) and `Elem`.
  - A text[] is 1-based. An index out of bounds, a NULL index or a NULL
    element gives NULL.
  - A constructor's element type comes back through `arrayOperandElem`,
    so `(array[1,2])[1] + 1` is 2.
  - The catalog's oidvector/int2vector columns (`pg_proc.proargtypes`,
    `pg_index.indkey`, `pg_trigger.tgattr`) are 0-based and
    space-separated. Its int2[]/oid[] columns (`conkey`, `confkey`,
    `proallargtypes`) are 1-based. All of them give bigint, via the
    `catalogSubscripts` registry, matched only for system tables through
    `tscope.colTable`.
  - Any other type gets 42804 `cannot subscript type text because it does
    not support subscripting`. A non-integer index gets 42804 too, while
    a numeric index rounds and an untyped one reads as int.
- The names `subKind`/`subArray` already existed in subcache.go, hence
  the `idx*` names.
- The bind, srf and window rewrites copy Kind/Elem. `figureName` names
  `a[1]` after `a`; the N-087 name check caught that in the new corpus.
- psql 17's `\dfS abs bigint` (a join on `p.proargtypes[0]`) now prints
  PG17's row. Its query is pinned in
  `sql/testdata/psql17_catalog_lists.sql`; I broke the expected row once
  to confirm the block runs.
- Three tests that pinned the old error now assert values: misc_cover's
  group-by container now uses `(array[name])[1]`.

## N-082: named WINDOW clause (`a4df73c`, `f86d9f8`)

- WINDOW comes after HAVING but names windows that the select list uses,
  so `selectCore` handles it in four steps:
  - `windowClause` pre-scans the core's depth-0 tokens. It stops at a set
    operator, ORDER BY, LIMIT, OFFSET, FETCH, FOR, `)`, `;` or EOF, and
    finds `window <name> as`.
  - It parses the definitions into `parser.windows`. A later definition
    may build on an earlier one.
  - The main parse jumps over the clause when it gets there.
  - `selectStmt` and `queryExpr` restore the enclosing query's map on
    return, so ORDER BY sees its core's windows and a subquery's don't
    leak out.
- `windowOver` was split up: `OVER name` copies the definition, frame
  included. `windowSpec` parses `(w …)`: it copies PARTITION BY and ORDER
  BY, refuses overriding either, and refuses a base that has a frame
  (with PG's HINT). Frame validation uses the merged ORDER BY count.
- pgwire maps an unknown window to 42704, and the override, frame-copy
  and duplicate-name errors to 42P20.
- **Found on the way** (`f86d9f8`): checking over the wire, the
  simple-protocol `rows between $1 preceding` failed. pgx sends a bound
  int as `'1'`, and frame offsets were never typed. The typer now types
  them: an untyped one reads as bigint for ROWS/GROUPS, and as the ORDER
  BY key's type for RANGE (an interval for a date or timestamp key).
- Also `7e0cee3`: corpus 98 (from N-080) used `now() - now()`, which is
  flaky because bytdb's `now()` reads the clock per call (documented).
  It now uses a fixed interval. `ef9a108` is a gofmt fix.

## N-098: jsonb output, which became a question

- Re-checked against PG17. Besides spacing, the **key order** differs
  (PG: by length, then bytes) and so do **numbers** (PG prints numeric
  form, so `1e3` is `1000`). The root `CanonJSONB` comment calls the
  compact, lexical form deliberate ("one spelling per document";
  equality is string comparison).
- More importantly, **number equality differs**: `'1.0'::jsonb =
  '1'::jsonb` and `1e3 = 1000` are true in PG and false here. That is
  raised as **N-099**.
- Both touch the stored canonical form, equality, index keys and
  persisted rows, so per the skill N-098 now ends with the options:
  (a) output-only rendering, recommended; (b) change the stored form,
  with a migration; (c) Non-goals. It stays Open. N-099 depends on the
  same decision.

## Verification

After each item: the sql and root packages, the pgwire module, and
difftest against PG17 all pass. difftest passed five runs in a row after
the flake fix. New corpus: `99_subscripts.sql`, `9a_named_windows.sql`.
Wire checks used the pgx client `pgc` for both protocols, and psql 17
from the `bytdb-pg17` container against the scratch bytdbd.

## Next

Closed: N-097, N-082. Declined: None. Raised: N-099. Deferred: None.
Promoted: None. Moved: None. Updated: N-098 (question for the user).
Full list: `ai_docs/todo/next-list.md`.
