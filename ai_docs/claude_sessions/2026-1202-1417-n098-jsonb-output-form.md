# N-098: jsonb prints as Postgres prints it

Session: `16134a24-b8fb-4c89-9c61-77459a32a832`. The session took up a
single item, N-098, which had been left open as a product question. The
user picked option (a): render Postgres's form only on output. The
stored canonical text stays as it is.

## The decision

N-098 offered three options:

- (a) Render the output form only at the output boundaries.
- (b) Change the stored canonical form, which would need a migration of
  persisted rows, since equality and unique indexes compare that text.
- (c) Document the divergence and do nothing else.

The user chose (a). As a result:

- The stored text (compact, keys lexical, numbers as written) is
  unchanged.
- jsonb equality, unique and index keys, DISTINCT and GROUP BY are
  unchanged.
- The Go API's query values are unchanged.

## Postgres 17's jsonb output, as probed (`bytdb-pg17`)

- A space after every `:` and `,`. Empty containers print as `{}` and
  `[]`.
- Object keys ordered by byte length, then bytewise. `é` is 2 bytes, so
  `{"é":1,"z":2,"ab":3}` prints as `{"z": 2, "ab": 3, "é": 1}`.
- Numbers printed by numeric_out:
  - `1e3` prints as `1000`, `1.50e1` as `15.0`, `2E-3` as `0.002`.
  - Negative zero loses its sign: `-0` prints as `0`, `-0.0` as `0.0`.
  - `1.50` keeps its scale.
- Strings escaped by escape_json:
  - `"`, `\` and `\b \f \n \r \t` use their named escapes.
  - Any other control character prints as lowercase `\u00xx`.
  - Everything else goes out raw, including U+2028 (which Go's encoder
    escapes) and DEL.
  - `\/` reads as `/`.

## Implementation

### Root: `jsonb_out.go`

- New API: `AppendJSONB(dst, doc)` and `FormatJSONB(doc)`.
- It is a single-pass scanner over the text rather than a decode and
  re-encode, because output is a hot path.
- Objects are rendered in source order, and each member's span is
  recorded. If the keys are not already in jsonb order, the spans are
  sorted. The object's body is then rebuilt in place from a copy placed
  in dst's spare capacity just past the body. The sorted body has the
  same length, so the rewrite never reaches the copy.
- Allocation:
  - The first version used a scratch buffer and made 7 allocations per
    call.
  - Now it makes 0 once the caller's buffer has grown.
  - It allocates only for a string containing an escape and for a
    number with an exponent (`decimal.Parse`).
- Benchmark: about 550 ns for a 300-byte record whose keys need
  reordering.
- Numbers:
  - A number without an exponent is copied as written, apart from
    negative zero. JSON's grammar already rules out the spellings
    numeric would rewrite.
  - A number with an exponent goes through `decimal.Parse`, which
    applies numeric_in's scale rule.
  - Past an exponent magnitude of 1000 (`jsonbOutMaxExp`), a number
    prints as written. Postgres would expand `1e100000`, but here the
    stored text is the short source spelling, so expanding it would
    amplify every read.
- Text that is not a single JSON value is appended unchanged. This is
  an output path and must not fail. Nesting depth is capped at 10000.

### Where it is wired in

- `pgwire/values.go`: text format, and binary format (`\x01` followed by
  the same text).
- `sql/expr.go` `typedText`: covers `::text` and `::varchar`, assignment
  to a text column (N-080's ExCast), array elements, and aggregates.
- `sql/funcs.go` `textArg`: jsonb joins the types cast to text first, so
  `concat` and `format` use the output form. `quote_literal` already
  cast.
- `sql/jsonb_ops.go` `jsonbAsText`: `->>` and `#>>` of a container or
  number. `->` still returns canonical jsonb.
- `detail.go` `ValueOutText`: unique, not-null and check DETAIL text.
- `stdlib/stdlib.go` `convert`: the database/sql driver, matching how
  pgx and lib/pq deliver jsonb.
- Left alone:
  - The `bytdb` CLI, which has its own display conventions (booleans
    print as `true`).
  - Its JSON output mode, which embeds the compact document.

### Side effects

- pgwire now calls the new root API, so a `GOWORK=off` pgwire build
  fails until the next release. This was checked: `undefined:
  bytdb.AppendJSONB`. It is the same situation as N-056.
- `CanonJSONB`'s comment in `types.go` now points at the output
  renderer.

## Tests

- `jsonb_out_test.go`:
  - A table of cases whose expected text Postgres 17 printed.
  - Input that is not JSON passes through unchanged.
  - The exponent bound.
  - Reordering of nested objects.
  - `FuzzFormatJSONB`, which checks the scanner against a slow reference
    that decodes, sorts keys, formats numbers as numeric, and escapes.
    It ran about 3M executions, then 45 s and 20 s more after changes,
    with no differences.
  - `BenchmarkAppendJSONB`.
- `sql/jsonb_output_test.go`: `::text`, varchar, concat and format,
  `string_agg`, text comparisons, canonical equality still holding,
  assignment through `INSERT ... SELECT`, `VALUES` and `UPDATE`, and the
  unique-violation DETAIL.
- Updated expectations:
  - `sql/jsonb_ops_test.go` (`->>` of a container, plus new cases).
  - `stdlib/stdlib_test.go`.
  - `detail_test.go`.
  - `pgwire/jsonb_test.go` (now checks both simple and extended mode,
    and `::text`).
  - `pgwire/error_fields_test.go` (failing-row DETAIL).
- difftest corpus `9c_jsonb_output.sql`:
  - Multi-key documents, which the corpus had avoided until now.
  - Nested reordering, numbers, and escapes (U+2028, control
    characters).
  - `->`, `->>` and `#>>`, concat and format, `string_agg`, text
    comparisons, and assignment to text.
  - With the change stashed, the file produced 27 diff lines; with it,
    the file passes. The whole corpus passes against PG17.
  - `array_agg(jsonb)` was left out: bytdb types it as text[] and
    Postgres as jsonb[], an OID mismatch outside this item.

## Verification

- `/verify`: a scratch bytdbd on 127.0.0.1:5439 driven by pgx.
  - Simple and extended protocols. pgx asks for text format for jsonb
    even in extended mode, so binary was forced through `ExecParams`
    with result format 1, which gave `\x01{"a": [2, 1000], ...}`.
  - A jsonb parameter bound from a Go map read back in the output form.
- psql 17 from `bytdb-pg17` (via host.docker.internal) printed exactly
  what Postgres 17 prints for the same document.
- The root module, the pgwire module and difftest all pass. gofmt and
  vet are clean.

## Gotcha found on the way

Writing the test files turned the printable `\uXXXX` escapes into
literal characters: `\u2028`, `\u00e9`, `\u003c`, the surrogate pair and
`\uFFFD`. Control-character escapes survived. The tests still passed but
no longer exercised escape decoding. They were fixed by generating the
escapes from Python with `chr(92)`, then re-run, and the result was
saved as a memory (`unicode-escapes-in-written-files`).

## Next

Closed: N-098. Declined: None. Raised: None. Deferred: None.
Promoted: None. Moved: None. Updated: N-099 (N-098's decision recorded;
output now prints `1e3` as `1000` while equality still compares the
spelling). Full list: `ai_docs/todo/next-list.md`.
