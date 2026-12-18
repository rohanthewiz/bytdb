# Session: N-155, N-157, N-159 (work-next-list batch 1)

- **Session ID:** `004dac6f-8bb0-4945-a702-ea9ba9c26314`
- **Date:** 2026-12-18
- **Run:** `/work-next-list` over the whole Open section. This doc wraps
  the first batch of three; N-158 (index-only scan) follows in the same
  run.
- **Base:** `54c3b0d` (N-154's session doc). Origin had nothing new at
  the start.
- **Machine:** Apple M1 Pro. A throwaway PG 17.11 container
  (`bytdb-pg17-wnl`, `postgres:17`, 127.0.0.1:55434, random password
  kept in the scratchpad) serves the difftest; `app-pg` on :55433 was not
  touched. It stays up for N-158 and is stopped at the end of the run.
- **Commits** (each pushed to origin/main):
  - `bab515e` N-155: pg_typeof over a set-returning call keeps the call
  - `5d38fb1` N-157: aggregate ORDER BY in a window call goes out as 0A000
  - `a7f587c` N-159: the rest of the cast's type names are typed literals
  - this doc, with the session stem filled into the three Closed entries.

## Triage

| Doable | Plan |
|---|---|
| N-155 | keep the SRF under pg_typeof (as for aggregates) |
| N-157 | classify the window ORDER BY refusal as 0A000 |
| N-159 | the other type names as typed literals |
| N-158 | index-only scan; largest, so last |

Skipped: **N-033** (Validate), a hands-on check in Windows Terminal and
`cmd.exe`.

## N-155: pg_typeof over a set-returning call (`sql/typecheck.go`)

The typing pass folds `pg_typeof(x)` to x's static type name. Over an
aggregate or a window call it already kept the call, as
`pg_typeof~static(name, call)`, because the call is what makes the query
aggregate. A set-returning call has the same problem from the other side:
it is what expands the row, so the fold made
`pg_typeof(generate_series(1, 3))` one row. The condition now adds
`exprHasSRF(args[0])`, and the select-list SRF rewrite (`srfSet`) steps
the call inside `pg_typeof~static` as it would inside any function.

Behaviours checked against PG 17, all matching:

- three rows; an empty set gives none; lock-step beside another SRF;
  stacked (`pg_typeof(generate_series(1, generate_series(1, 2)))`); per
  input row; after an aggregate (ProjectSet above Agg).
- A padded lock-step row still names the type: pg_typeof is not strict,
  and the exhausted call is a NULL *of its type*. I first expected NULL
  in the test; PG says `integer`, bytdb `bigint`.
- Side effect, also Postgres's: `where pg_typeof(generate_series(…))…`
  and the same inside COALESCE are now refused (0A000); the fold used to
  let them run as constants.

Corpus `90_srf.sql`: six lines, cast to `::text` (Postgres's pg_typeof
is regtype, bytdb's text) and using types both sides name alike
(`1::bigint`, `unnest(text[])`), since Postgres types
`generate_series(1, 3)` integer. Five fail without the fix; the sixth
pins the padded row (it passes either way).

## N-157: the window ORDER BY refusal's SQLSTATE (`pgwire/errors.go`)

One more message in the 0A000 case, beside the outer-query-aggregate
refusal, as the item guessed; `TestSQLStateMapping` pins it.
`9n_window_distribution.sql` already held this refusal as a bare
`@error` (any SQLSTATE), so it is now `@error 0A000`, with the item's
`string_agg(s, ',' order by id) over (partition by g)` added. Both fail
without the mapping (XX000). It was the only "not implemented" message
in `sql/` without a code. Postgres also refuses DISTINCT in a window
aggregate; bytdb runs it on purpose (an extension), so nothing to map.

## N-159: more typed-literal type names (`sql/parser.go`)

- `typedLitCastTypes`: int2/int4/int8, dec, float, double, char,
  character, bpchar, name, bit, varbit, oid, and the reg* types
  (`castColType`'s). These always go through `castType`, so each
  literal is exactly its `'…'::type` cast. The N-154 path stays for the
  original names (so `decimal '1.5'` keeps its type string).
- The lookahead counts `words`: `double precision` (`double` alone is
  no type, as in Postgres), and `character|char|bit varying`. The
  modifier is scanned after the second word.
- `typedLitModTypes` gains dec, float, char, character, bpchar, bit,
  varbit. `int4(5) 'x'` and `name(2) 'x'` stay syntax errors (Postgres:
  "type modifier is not allowed").
- A bare `bit '101'` (no modifier, not varying) is
  `ExLit{Val: bits, Typ: TBit, Name: "bit"}`: the B'101' constant with
  Postgres's column name. Its length is the string's (`bit ''` is
  zero bits), where `'101'::bit` is bit(1). `bytdb.ParseBits` reads it
  at parse time, as the `B'…'` token is, so `bit '102'` is 22P02.

Decisions, on best judgement:

- **A fixed list, not Postgres's `func_name Sconst`** (any type name,
  then a string). bytdb has no reserved-word list to keep `case 'x' …`
  and the like out, and an unknown type fails at cast time as
  "unsupported cast" rather than "type … does not exist". The comment
  says so.
- **Two `castType` fixes**, since the literal is its cast, both as
  Postgres does: `char varying` is varchar (before, `varying` became a
  column alias, and `cast('x' as char varying)` was a syntax error), and
  `float(p)` follows Postgres's rule (regtypes.go already did, for
  regtype input): float4 for 1–24, float8 for 25–53, else 22023 with
  Postgres's wording. Before, any p parsed and named float8. bytdb has
  one float type, so p only changes the column name.
- **Left out:** qualified names (`pg_catalog.int4 '5'`), `time '…'`
  (bytdb has no time-of-day type), `national character`. Not raised:
  nobody uses them.

Checked on PG 17: values and column names match. Corpus
`97_output_names.sql` gets four query lines and three `@error` lines
(22023 ×2, 22P02), all failing with the old parser. Workarounds, each
for documented behaviour that predates this change:

- character lengths that fit their strings: `character(2) 'x'` is
  `'x '` in Postgres, and bytdb ignores the modifier (the gotcha).
- `oid '5'::int8`: every integer type describes as bigint (OID 20).
- reg* through `::text`, as `96_builtin_catalog.sql` does.

Docs: `features.md`'s cast bullet lists the new names, the two-word
spellings, `float(p)` and the bare bit rule. The modifiers gotcha now
names bit's length (and interval's fields) as applied: `bit(2) '101'` is
`10`, which the row used to contradict.

## Checks

- `go test ./...` in the root and pgwire modules, `go vet`, gofmt,
  staticcheck v0.8.2 (built from the module cache into the scratchpad,
  per the local-tooling note): clean after each item.
- Difftest against PG 17: the whole corpus passes after N-157 and again
  after N-159.
- `/verify` (run once, before N-159's commit; N-155's and N-157's
  commits went in without it, so the run covered them retroactively):
  bytdbd on a scratch db, a pgx client over the simple, extended and
  cache-describe protocols. Values, OIDs and names as expected; binary
  bit results decode with lengths 3, 8, 2 and 1 for `bit '101'`,
  `bit 'x1F'`, `bit(2) '101'` and `'101'::bit`; bound `$n` beside the
  literals work; SQLSTATEs 22023, 22P02, and 0A000 for the SRF in WHERE
  and the window ORDER BY. N-155's three rows hold on the wire.

## Next

Closed: N-155, N-157, N-159. Declined: None. Raised: None.
Deferred: None. Promoted: None. Moved: None. Updated: None. Full list:
`ai_docs/todo/next-list.md`.
