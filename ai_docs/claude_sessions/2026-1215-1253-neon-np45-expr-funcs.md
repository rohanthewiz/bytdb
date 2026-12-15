# Session: neon-relia-perf NP-45, expression and built-in function hot paths

- **Session ID:** 7b9d1544-c7e3-4c32-b96d-e187b7fa1261
- **Date:** 2026-12-15
- **Plan:** `ai_docs/plans/neon-relia-perf.md` (Phase 6: NP-45; results in Phase 8's
  "Measured")
- **Base:** `08ce005` (NP-44)
- **Machine:** Apple M5. The earlier NP measurements were on an M3, so both sides were
  measured fresh. There is no Postgres, docker or psql on this machine.
- **Commits:** one, at the user's request (`/sw`): the NP-45 change, its tests, benchmarks
  and difftest corpus, the docs, the plan, the next-list and this doc together.

## Summary

The user asked to "continue with the remaining items in phase 5". Phase 5 (NP-37..41) was
already done, as were NP-42..44, so the remaining performance items are NP-45..47 (Phase 6).
This session did NP-45. It changes how fast expressions and built-in functions run, never
what they return, so every part has an oracle against the old code.

- **Column references:** each statement's scope remembers which row position a column
  node resolved to (`scope.colMemo`), so later rows skip the name search.
- **Bounded caches** (`boundcache.go`, two generations of `sync.Map`), keyed by text:
  - zones;
  - LIKE matchers and `~` regexes, per case mode;
  - regexp function patterns, with 32 flag slots each;
  - citext needles;
  - `to_char` templates;
  - decoded jsonb constants and paths.
- **LIKE** matches the pieces between `%` wildcards with substring searches instead of a
  regex. ILIKE and citext fold ASCII.
- **regexp functions** stop at the occurrence asked for and compile their offset form
  lazily.
- **jsonb:** `->`, `->>`, `#>`, `#>>`, `jsonb_typeof`, `jsonb_array_length`, `@>`, `?`,
  `?|` and `?&` walk the stored canonical text instead of decoding it.
- **Smaller ones:** `to_char` caches templates and renders without `fmt`, `translate` uses
  an ASCII table, `length` uses `RuneCountInString`, and the lexer returns unescaped
  literals as substrings.

Measured against `08ce005`, alternating base and head on every run (× 6):

| Benchmark | Before → after |
|---|---|
| AT TIME ZONE | −98.8% (named zone), −99.2% (offset) |
| jsonb accessors | −80% to −86% |
| `jsonb_typeof` on 10 KB documents | −98.5% |
| `@>` / `?` | −82% / −88% |
| LIKE | −37% to −73% (`_` −23%, `~` −25%) |
| `to_char` | −74% |
| citext `replace` | −49% |
| regexp functions | −25% to −39% |
| lexer | −43% |
| column arithmetic | −13% |
| window benchmarks | −3% to −9% |
| `NumericTPCHQ1` | −8% |
| sql suite (geometric mean) | −32.3% time, −26.4% allocations |

No existing benchmark is slower. pgwire is flat. A statement that reads a column through an
expression makes one more allocation (160 B). Point selects are byte-identical to base.

**The PG17 difftest and the wire check against PG17 did not run** (no Postgres). They
are N-130. A wire check of base bytdbd against head ran instead, after the commit: 139
checks, all equal (see Wire check).

## Changes

### Column memo (`sql/expr.go`, `sql/join.go`)
- `lookupVal(c)` now calls `lookupIn(c, nil)`. `colVal(n *ExCol)` scans
  `sc.colMemo.ents` by pointer, then falls back to `lookupIn(n.Col, n)`. That records a
  level-0 resolution (`e == env`) through `scope.remember`. `ordVal` holds the shared tail
  (group keys, the partial-row error, the row read).
- `colMemo` is a pointer to `{ents []colMemoEntry; buf [8]colMemoEntry}`. As a plain slice,
  `scope` grew from 72 to 96 bytes, out of its 80-byte class, which cost +32 B on every point
  select. The cap is 32 entries.
- **Replaces the plan's `*ExCol → *exOrd` rewrite.** That would write the tree the parse
  cache shares between sessions, or need every tree walker to understand a new node.

### Bounded caches (`sql/boundcache.go`, new)
- `boundedCache[K comparable]`: `cur atomic.Pointer[cacheGen]`, where each generation holds
  a `sync.Map`, a count and `prev`.
  - **Load:** checks current, then previous. A hit in previous is copied forward.
  - **Add:** when current is full, a new generation goes in by CAS and the old previous is
    unlinked.
  - **Store:** uses `LoadOrStore`, so racing stores get the first value.
  - `clear` and `size` are for tests.
  - The cache is generic so a hit doesn't allocate (an `any` key escaped on the promotion
    path).
- **All per-row caches are keyed by strings.** A hit with a `patKey` struct key cost
  42.6 ns, against 6.1 ns with a string. `sync.Map` hashes a key as an interface, and for a
  struct the runtime's generic typehash walks every field.
  - `likeCaches[2]` and `reOpCaches[2]` (by case mode), `ciNeedleCache`, `zoneCache`,
    `toCharTemplates`, `jsonbDocCache` and `jsonbPathCache`.
  - `pgreCache` maps pattern → `pgreSet{byFlags [32]atomic.Pointer[pgRegexp]}`, indexed by
    `reFlags.index()`.
  - `patCache` (struct key) stays for `compilePattern`, which no per-row path uses now.

### LIKE and regex (`sql/expr.go`, `sql/exec.go`, `sql/funcs.go`)
- `likeMatcher{segs, anyPct, fold, foldKS, re}` is built by `buildLike` and `likeSegments`.
  `likeSegments` handles escapes and the trailing-escape error.
- These patterns keep the regex:
  - `_`, invalid UTF-8, or U+FFFD;
  - a non-ASCII segment under folding;
  - `k`/`s` under folding, but only against a non-ASCII subject, since the Kelvin sign and
    long s fold to them.
- `match` checks the exact form, or prefix + suffix + ordered middle segments with
  `likeEqual`/`likeIndex`, which have ASCII-fold variants.
- `compilePattern` delegates to `buildRegexp`, which holds the old compile logic.
  `checkPred` uses `compileLike` and `compileRegexOp`.
- `ciLiteralRegexp` (citext `replace`/`split_part`) compiles once per needle.

### regexp functions (`sql/regexp_funcs.go`)
- `pgRegexp.shifted()` compiles the `(?s:.)(P)` form on first use (CAS into
  `shiftedOnce`).
- `find` and `matches` return errors, and `matches` takes a limit.
  - `regexp_instr` and `regexp_substr` pass N.
  - `regexp_replace` passes N (0 means all).
  - `regexp_count` and `split` pass 0.

### jsonb (`sql/jsonb_walk.go` new, `sql/jsonb_ops.go`, `sql/funcs.go`)
- Walker primitives over canonical text: `jsonbStrEnd`, `jsonbValueEnd`, `jsonbUnquote`,
  `jsonbMember`, `jsonbEach`, `jsonbLen`, `jsonbElem`, `jsonbStep`, `jsonbPathStep`.
- **Accessors:** `jsonbAccess` serves `bytdb.JSONB` operands only, falling back to
  `jsonbArith` on anything unexpected. A result is cloned when `keep` is set.
  `evalJSONBAccess` evaluates inner `->`/`#>` steps with keep=false.
- **Predicates:** `jsonbPredicateText` handles `@>`, `?`, `?|` and `?&`. `<@` decodes.
  - The text forms mirror `jsonbContains`, `jsonbElemMatch` and `jsonbEqual`.
  - Numbers compare by `bytdb.JSONB.Key()`.
  - `jsonbPredicate` gained a `canonical` flag.
- **Functions:** `jsonb_typeof` and `jsonb_array_length` have fast paths.

### Small functions (`sql/funcs.go`, `sql/expr.go`, `sql/lexer.go`)
- **`to_char`:** `toCharTokens` are cached, rendered into a `[64]byte` stack buffer with
  `appendZeroPad`/`appendSpacePad`. The `toCharPatterns` list is kept, since
  `toCharInterval` uses it.
- **`translateRunes`:** a `[128]int32` table plus a `wide` fallback. Invalid bytes still
  become U+FFFD.
- **`length`:** `utf8.RuneCountInString`.
- **`scanQuoted`:** `IndexByte` fast path that returns a substring.

### Test switches
- `colMemoOn` (expr.go) and `jsonbWalk` (jsonb_walk.go) are package variables, so a test
  can run the same SQL along the old path.

### Docs
- **`docs/architecture.md`:** new "Evaluating expressions" subsection covering the memo, the
  caches (and why the keys are strings), the LIKE matcher, and the jsonb walk.
- **`docs/testing.md`:** `FuzzNP45Like` and `FuzzNP45JsonbWalk`.
- **The plan:** NP-45's Measured entry, with a table, how it was measured, the mechanisms
  as built, the tests and the corpus.
- **`next-list.md`:** NP-45 done entry under N-112; N-129 and N-130 raised.

## Tests, benchmarks, corpus

- **`sql/np45_test.go` (new), oracles against the old paths:**
  - `TestNP45ColMemoMatchesNames`: 17 queries with `colMemoOn` on and off.
  - `TestNP45ColMemoWrites`: UPDATE ... FROM, RETURNING, ON CONFLICT and CHECK on twin
    databases.
  - `TestNP45ColMemoRemembers`: outer references aren't remembered, the 32 cap, and a
    partial row errors. It also asserts `scope` stays ≤ 80 bytes.
  - `TestNP45FoldOrbits` (the ASCII-fold premise), `TestNP45LikeMatchesRegex` (38 cases +
    20,000 random pairs), `FuzzNP45Like`, `TestNP45LikeSQL`.
  - `TestNP45BoundedCache`: bound, at most 2 reachable generations, hot keys surviving a
    flood, aging, first-store-wins, and goroutines.
  - `TestNP45PatCacheKeepsHotPatterns`, `TestNP45LikeAndRegexCachesApart`,
    `TestNP45RegexOpCaseModes`, `TestNP45HitsDoNotAllocate`.
  - `TestNP45ZoneCache`: against `loadZone`, failures not cached.
  - `TestNP45RegexpLimit`, `TestNP45PGRegexpFlagSlots` (32 slots against fresh compiles),
    `TestNP45CitextFuncsCached`.
  - `TestNP45JsonbWalkMatchesDecode`: 3,000 random documents. Needles come from each
    document (`np45Needle`), and the test asserts the walk never bails on canonical text.
    Also `FuzzNP45JsonbWalk` and `TestNP45JsonbSQL`.
  - `TestNP45ToCharMatchesOld`, `TestNP45TranslateMatchesOld` and
    `TestNP45ScanQuotedMatchesOld`. The old implementations are kept in the test file. The
    scanQuoted test also checks that an unescaped literal costs no allocation.
- **Mutants:** 36, of which 34 were caught.
  - The two survivors are equivalent: `jsonbEqualText`'s container check and
    `jsonbElemMatchText`'s object check, each decided by its caller.
  - Survivors that led to stronger tests:
    - the backslash-parity check, which needed keys and strings ending in `\`;
    - containment's top-level scalar rule, which needed derived needles;
    - `prev.Store(nil)`, which needed the reachable-generation count;
    - `scanQuoted`'s doubled-quote check, which needed the allocation assertion;
    - `reOpCaches[0]`, which needed `~` and `~*` on one pattern.
- **Fuzzing:**
  - `FuzzNP45Like`: 60 s (360k inputs), plus 30 s on the final code.
  - `FuzzNP45JsonbWalk`: 60 s (1.64M), plus 30 s on the final code.
- **Suites:** root, sql, stdlib, tuple, replicate and pgwire pass. So do `-race` on sql,
  vet, and staticcheck v0.8.2.
- **`sql/bench_np45_test.go` (new):** 26 benchmarks over `np45BenchDB`.
  - `ex`: 100k rows with int, float, text, timestamp, jsonb and citext columns.
  - `jd`: 2k documents of 10 KB.
  - `DLLexStrings` lexes a 1,000-row INSERT directly. `TestMain` removes `np45Dir`.
- **Corpus `sql/difftest/corpus/9r_expr_funcs.sql` (new):** 50 compared statements and 2
  `@error` lines. Every statement runs on bytdb (checked with a throwaway test), but it has
  **not been compared with PG17**.

## Measurements

- **Base:** `git archive 08ce005` into the scratchpad, a `go.work` pointing at
  `~/projs/go/btypedb`, and the new benchmarks copied in. Binaries were prebuilt.
- **Rounds vs per-run alternation:**
  - The first full run alternated by rounds (base ×3, head ×3, twice). About ten
    benchmarks NP-45 doesn't touch (Numeric*, TightBounds, ByteaPointSelect,
    CorrSubHashJoin) read +1.5..3.4%.
  - Re-run alternating base and head on every run (`-count=1` × 8), they came out flat. On
    the M5, head running after minutes of base inherits the heat.
  - Final numbers alternate per run (× 6). **Use per-run alternation from now on.**
- **What the re-run left, and what explained it:**
  - Only the two regex paths stayed slower (+1.8% `_` LIKE, +1.1% `~`).
  - A micro-benchmark showed the bounded cache costs the same as a bare `sync.Map`
    (42.4 vs 42.3 ns). The struct key itself was the cost (42.6 ns against 6.1 ns for a
    string), so the per-row caches moved to string keys.
  - Those paths then read −23% and −25%.
- **The +32 B per point select** was the scope's size class. It went away with the memo
  pointer, re-measured over 17 benchmarks and the wire point reads.
- Name resolution was 12% of `DLExprArith100k` (7.5 ns a reference), per CPU profile.
- **AT TIME ZONE before:**
  - named zone: about 12 µs and 8.5 KB per row (the zone file read and parsed);
  - `'+05:30'`: 41 KB per row (`LoadLocation` searches every zoneinfo source first).

## Wire check (base vs head bytdbd, run after the commit)

- `/verify` belongs before the commit. It was run after `88fe390` was pushed, which was
  missed at commit time.
- **Setup:** base bytdbd (`08ce005`) on :5440 and head (`88fe390`) on :5439, each on a fresh
  scratch db. One pgx v5.10.0 client sent the same statements to both and compared every
  value and column OID. NP-45 must not change answers, so base is the oracle.
- **Statements:**
  - the whole `9r_expr_funcs.sql`, in the simple protocol and again in the extended one;
  - a 2,000-row table: column-driven LIKE/ILIKE/citext joins (hundreds of distinct
    patterns), `~` and `~*` in one statement, correlated, grouped and windowed queries
    through the column memo, and jsonb accessors and predicates;
  - 16 extended-protocol queries with `$n` parameters (LIKE patterns, a jsonb needle, a
    text[] path, regexp N, AT TIME ZONE, translate, citext replace, quoted literals).
- **Result:** 139 checks, 0 differences, 26 KB compared. All 8 hand-checked edges matched:
  POSIX `'+05:30'` gives 06:30, New York's DST switch gives 03:30, `regexp_replace` with N=2,
  `regexp_instr` counts characters, doubled quotes, `'Kelvin' ilike 'k%'`, chained
  accessors, `length`/`translate` on `é`.
- **Found (older than NP-45):** `doc ? $1` fails over the extended protocol on both builds.
  `inferPredParams` describes `$1` as jsonb, so pgx sends `'a'` as jsonb (22P02). Raised as
  N-131; the check casts with `$1::text`.
- My first expected values used OID 23 for `length`, `regexp_instr` and
  `jsonb_array_length`. bytdb reports 20 by design (no int4 in expressions; the difftest
  harness compares type classes), so the expectations were corrected.

## Found on the way

- **N-131:** `doc ? $1` (and `?|`, `?&`) describe the placeholder as jsonb. Found by the
  wire check; details there.
- **N-129:** `splitZoneName` (`types.go:115`) still calls `time.LoadLocation` for each
  timestamp literal ending in an IANA name.
- **Latent panic, fixed:** LIKE matchers and regexes shared `patCache` by `patKey`, so
  `compilePattern(patKey{like: true})` after a LIKE of the same pattern failed a type
  assertion. No caller did that; a micro-benchmark did. They now have separate caches.
- **`sql/np_phase6_test.go` isn't gofmt-clean.** That dates from NP-42 (`6876098`); left
  untouched.
- **Header comments in `bench_np45_test.go`** described two LIKE patterns wrongly. Fixed.

## Decisions

- **"Remaining items in phase 5" meant NP-45..47.** Phase 5 was complete. Told the user;
  no objection.
- **A per-scope memo instead of `*exOrd`:** same per-row saving, and the shared tree is
  never written. The memo is valid because resolution depends only on the scope and the
  name, and a scope is built per statement on one goroutine.
- **Two-generation cache instead of LRU:** hits stay lock-free and allocation-free, and
  hot keys survive floods of one-off patterns.
- **Caches are process-wide, not in `subMemo`** (the plan said subMemo for jsonb). A
  decoded needle or compiled pattern depends only on its text.
- **Lazy shifted compile accepted:** a pattern whose offset form alone exceeds RE2's limits
  now fails only when an offset search needs it, which is more permissive. Recorded in the
  plan.
- **Declined stack `[4]any` args in `evalEx`:** they escape through the `f.eval`
  function-value call (`-gcflags=-m`).
- **Wrote the corpus anyway** and filed the PG17 run as N-130 (Validate), naming the three
  lines most likely to differ for older reasons:
  - POSIX offset sign;
  - `?` on a scalar string;
  - citext `split_part` past the end.
- **Accepted +1 allocation (160 B)** for statements that evaluate a column through an
  expression. Time is flat; it saves ~7.5 ns per reference per row.

## Gotchas learned

- **`sync.Map` struct keys are slow:** ~43 ns a hit against ~6 ns for a string (generic
  typehash on the interface). Key hot caches by strings, one cache per flag set.
- **Alternate A/B per run, not per round, on this M5.** Per-round runs showed false
  +2..3% regressions.
- **A slice header in a per-statement struct can cross a size class:** check
  `unsafe.Sizeof`, and use a pointer to an inline-buffer table.
- **Python heredocs interpret ` `** in non-raw strings: edits made through them turned
  escapes into literal characters. Restore them with a byte-level replace, or use raw
  strings.
- **`len([]rune(s))` doesn't allocate:** the compiler counts in place.
- **Postgres AT TIME ZONE with `'+05:30'` is POSIX (positive is west):** bytdb matches
  (12:00 UTC gives 06:30).
- **bytea literals:** `'\x6162%'` is invalid hex; write `%` as `\x25`.

## Commands

- **A/B scripts:**
  - `/private/tmp/claude-501/s/278239341060/scratchpad/np45/ab3.sh`: the final full run,
    per-run alternation.
  - `ab4.sh`: the memo-affected re-run.
  - `ab.sh` / `ab2.sh`: the round-based run and the first re-run.
  - `base/`, `bin/` and `benchstat.*.txt` sit next to them. The scratchpad may be cleared.
- **Wire check client:**
  `/private/tmp/claude-501/s/278239341060/scratchpad/np45/verify/client/main.go`.
  - Run it with `GOWORK=off go run . <repo>/sql/difftest/corpus/9r_expr_funcs.sql`.
  - It needs `bytdbd.head` on :5439 and `bytdbd.base` on :5440 (`-sync never`, fresh
    `-db` files).
- **Mutation helper:**
  `/private/tmp/claude-501/s/278239341060/scratchpad/np45/mutate.py <file> <old> <new> <test regex>`.
- **benchstat:**
  `GOWORK=off GOFLAGS=-mod=mod go run golang.org/x/perf/cmd/benchstat@v0.0.0-20261009192801-be2c69fb417e -table '' -row .name base=… head=…`.
- **staticcheck (in the workspace, no `-mod` flag):**
  `go run honnef.co/go/tools/cmd/staticcheck@v0.8.2 ./sql/`.
- **difftest (when a PG17 is available):**
  `cd sql/difftest && BYTDB_DIFF_PG_URL='postgres://postgres:<pw>@localhost:55433/postgres?sslmode=disable' go test -count=1 .`

## Next

Closed: None. Declined: None. Raised: N-129, N-130, N-131. Deferred: None. Promoted: None.
Moved: None. Updated: N-112. Full list: `ai_docs/todo/next-list.md`.
