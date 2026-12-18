# Session: N-154, a typed literal may carry a type modifier

- **Session ID:** `978bfb5a-0a2e-4a6f-a67d-ef7aaeb8a209`
- **Date:** 2026-12-18
- **Base:** `9370c01` (N-153's session doc). Origin had nothing new,
  checked at the start and again before committing.
- **Machine:** Apple M1 Pro. A throwaway PG 17 container
  (`bytdb-pg17-n154`, 127.0.0.1:55434) was started for the checks and
  stopped afterwards; `app-pg` on :55433 was not touched.
- **Commits** (pushed to origin/main with `/sess-wrap`):
  - `f94f5f3`: the parser change, `sql/n154_test.go`, the corpus lines;
  - `43f1a1e`: the docs (`docs/features.md`, `docs/gotchas.md`);
  - this doc, with the next-list update.

The user pasted N-154: `timestamp(3) '…'` and `timestamp(3) without time
zone '…'` were syntax errors in bytdb, where Postgres reads them, as it
reads `varchar(2) 'abc'`. A probe showed every modified form failed
(`timestamptz(3) '…'`, `varchar(2) '…'`, `numeric(10,2) '…'` too), while
the unmodified literals and the `::` spellings worked.

## The change (`sql/parser.go`, `typedLiteral`)

`typedLiteral` decided its shape by lookahead already (`timestamp with
time zone 'x'`); the modifier joins that lookahead rather than being
consumed, since the same leading tokens are often something else
(`numeric(3)` is a function-style cast in bytdb). The walk:

    timestamp ( 3 ) without time zone '2024-01-01 12:00:00.1234'
    0         1 2 3 4       5    6    7

`n` is the first token past the modifier, `tz` counts WITH|WITHOUT TIME
ZONE, and the string must sit at `n+tz`; a miss returns without
consuming. On a match with a modifier, `castType` reads the type, the
same code `'…'::type(n)` runs, so the literal is exactly its cast:
numeric's modifier rounds and range-checks (N-048), the others parse and
are ignored (the documented gotcha), WITH TIME ZONE names timestamptz.
Without a modifier the old path runs unchanged (so `decimal '1.5'` keeps
its type string `decimal`).

Decisions, on best judgement:

- **Which types take a modifier:** `typedLitModTypes` = timestamp,
  timestamptz, varchar, numeric, decimal: those Postgres gives one, of
  the typed-literal names. `date(3) '…'` stays a syntax error (Postgres:
  "type modifier is not allowed for type date"), rather than mirroring
  the cast path's leniency (`'x'::date(3)` parses in bytdb).
- **What a modifier is:** numeric constants separated by commas, as the
  lexer gives them. `numeric(1 + 1) '1.5'` is a syntax error (Postgres:
  "type modifiers must be simple constants or identifiers");
  `varchar(-2) 'abc'` one in both. A decimal such as `varchar(2.5)`
  passes the lookahead and castType accepts it, as it does for the cast;
  the comment says so rather than claiming integers.

## Checked against PG 17 (the `postgres:17` image, throwaway container)

Every modified form reads there; the values with the modifiers applied
are `12:00:00.123`, `ab`, `1.23`, `1.24` (`decimal(10,2) '1.235'`), `2`
(`numeric(5) '1.5'`), `13` (`decimal(3) '12.5'`). bytdb matches the
numeric ones and, as documented, keeps `.1234` and `abc`.

Found on the way: in Postgres `numeric(3)`, `numeric('1.5')` and
`varchar('ab')` are syntax errors (the names are keywords there, so a
string must follow), while `int8(3)`, `text(3)`, `date('…')` and
`timestamptz('…')` are calls. bytdb reads all of them as function-style
casts, as it did before this change (features.md documents only the
quoted `"numeric"(5)`). The test keeps them working, to show the
lookahead leaves calls alone, and its comment says Postgres refuses the
first group.

## Checks

- `sql/n154_test.go`: each modified literal against its cast spelling
  (rows, static types, column names); the timestamp kinds (N-124); the
  numeric rounding and `numeric field overflow`; the literals in INSERT
  VALUES, WHERE and a call; the shapes that are not literals.
- Corpus `97_output_names.sql`: two lines of modified literals, with
  values the unapplied modifiers leave alone (≤ 3 fractional digits
  under `timestamp(3)`, `'x'` under `varchar(3)`). Its comment said plain
  timestamp is timestamptz in bytdb, written for N-087 before N-124; the
  new line contradicted it, so it was corrected. Difftest of 77, 97 and
  9y against PG 17 passes; a deliberate `varchar(2) 'abc'` made it fail
  (bytdb `abc`, Postgres `ab`), so the lines are compared.
- `go test ./...` (root and pgwire modules), vet, gofmt, staticcheck
  v0.8.2 (built from the module cache): clean.
- `/verify`: bytdbd on a scratch db, a pgx client over the simple and
  the extended protocol: values, OIDs (1114, 1184, 1700) and column names
  as expected, binary results decode, a bound `$1::timestamp(3)`
  compares equal to the literal, INSERT/WHERE use works, the errors carry
  42601 and 22003.
- Noted, not raised: every varchar describes as OID 25 (text) on the
  wire, a varchar column included, where Postgres says 1043. It predates
  this change; `VARCHAR(n)` is stored as text, and the difftest folds
  the text-family OIDs on purpose (`difftest_test.go`, the `25, 1043,
  1042, 19, 705` case).

## Not done

- Other type names as typed literals (`int4 '5'`, `char(1) 'x'`,
  `double precision '1.5'`, `bit '101'`, …): raised as N-159.
- The ignored modifiers themselves (truncating `varchar(2)`, rounding
  `timestamp(3)`): the gotcha stands, as the item said.

## Next

Closed: N-154. Declined: None. Raised: N-159. Deferred: None.
Promoted: None. Moved: None. Updated: None. Full list:
`ai_docs/todo/next-list.md`.
