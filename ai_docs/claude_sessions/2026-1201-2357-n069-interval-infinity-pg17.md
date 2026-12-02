# N-069 (1): Postgres 17's infinite intervals; the corpus moves to PG17

Session: `4da65b39-0bc2-454f-a96b-991ccb7a44b4`. One item: the user
pasted N-069 from the Next list. Its only open part was (1), a question:
should bytdb adopt Postgres 17's `'infinity'::interval`, which would
also decide which Postgres version the difftest corpus targets?

## The decision, and what was measured first

Before asking, the whole difftest corpus (26 files) was run against a
throwaway `postgres:17` container. Everything matched except one entry,
`81_interval.sql:147` (`timestamptz 'infinity' - timestamptz '…'`:
22008 in 16, `infinity` in 17). So moving the corpus cost nothing else.
A probe battery on PG17 sized the work: input/output, isfinite,
`+ - * /`, timestamp ± interval, timestamp − timestamp, age, extract,
justify, date_trunc, to_char, sum/avg/max, generate_series, and the
all-max-fields value that reads as infinity.

**The user chose "Move to PG17"** (the recommended option).

## How PG17 was ported

The PG16 and PG17 sources (`timestamp.c`, `datetime.c`, `date.c`,
`formatting.c`, `timestamp.h`) were fetched from the REL_16/17_STABLE
branches into the scratchpad. Each interval function was diffed between
the two versions, so finite behaviour changes were caught too, not
just infinity branches. Findings beyond infinity itself:

- **DecodeInterval** gained `parsing_unit_val`: a unit word must be
  used by a number or clock to its left (`'hours 1 day'` and
  `'1 hours days'` are 22007). `ago` must be the last field. Words
  that are not units are looked up with DecodeSpecial: `at`/`on` are
  skipped (`'1 day at'` is a day), `mm` is minutes, and dow/doy/julian…
  are units nothing can use. The infinities are accepted only as the
  last field, with tmask DATE|TIME, so `'1 week infinity'` is still
  infinity, a quirk that matches.
- **timestamp − interval** now negates checked (`interval_um_internal`),
  so `'infinity' - '-2147483648 days'` is 22008. 16 negated unchecked.
- **AdjustIntervalForTypmod** gained an overflow check that bytdb
  already had.
- **interval_to_char** returns NULL for an infinity.
- itm2interval / make_interval / interval_pl etc. refuse a finite
  result that lands on an infinity's fields. itmin2interval (input)
  instead converts such fields to the infinity silently, for
  dump/reload.

### Representation

PG17 keeps the infinities in the ordinary fields (every field at
MaxInt/MinInt), and so does bytdb: `interval.Infinity` /
`NegInfinity`, re-exported as `bytdb.IntervalInfinity` /
`IntervalNegInfinity`, plus `Interval.IsFinite()` / `IsInf(sign)`.
They are the extreme spans, so `Cmp`, `Span`, `FromSpan` (keys), the
tuple encoding and the binary wire format needed no changes. A new
`TestIntervalInfinityKeys` pins that FromSpan rebuilds them field for
field.

### Files

- `interval/interval.go`: package doc (PG17, Infinity section);
  `Infinity`, `NegInfinity`, `IsFinite`, `IsInf`, `infOf`, `sign`,
  `finite()`. Neg, Add, Sub with infinity tables. Mul and Div follow
  interval_mul/div's order of checks (NaN, infinite interval, finite ×
  ±Inf by span sign). scale/Make finish with `finite()`. justify_*
  pass infinities through.
- `interval/calendar.go`: AddTo (the infinity table, "timestamp out of
  range"); SubFrom via checked `Neg`; Between and Age through a shared
  `infiniteDiff`. The `errInfiniteSub` error is gone, and so are
  breakDown's PG16 +infinity reinterpretation and `pgEpochDays`.
  `infinitePart` ports NonFiniteIntervalPart: ±Infinity for
  hour/day/year/…/epoch; `ErrNoPart` (NULL) for µs/ms/second/minute/
  month/quarter; reserved words like `now` give 0A000 where the finite
  path says 22023. Trunc returns an infinity before reading the unit.
- `interval/parse.go`: `decode` returns dtype; `pendingUnit`,
  ago-last, `lookupSpecial` (`specialKind`), `uDateField`, `mDate`; a
  labeled `break field` for the infinity branch. ParseTypmodStyle
  returns the infinity without Adjust.
- `interval/format.go`, `style.go`: `appendSpecial` for every style.
  `typmod.go`: Adjust passes infinities through.
- `sql/funcs.go`: isfinite(interval); extract/date_part through
  `nullIfNoPart[T]` (generic); to_char NULL. `sql/agg.go`: `ivPosInf`
  and `ivNegInf` kept apart from `sumIv` (as PG's IntervalAggState
  does). The mixed-sign 22008 is raised when the second sign arrives,
  which is equivalent because every accumulator's value is taken: a
  window's running frame only grows. `sql/window.go`: `rtAllIn` for
  an +infinity offset from the key's own infinity (`infiniteKey`), and
  saturation now returns the interval infinities.
- `engine.go`: the re-exports. `pgwire/errors.go`: kept the mapping for
  "cannot subtract infinite timestamps", with a note. A released bytdb
  still raises it, and the file already keeps retired messages that
  way.

## Evidence

- **Goldens**: `interval/testdata/gen.sql` gained the infinities in
  `ivs`, `tminputs` and `units`, the new input-rule cases, and two make
  cases. gen.sh now documents PG17 and the `docker exec` capture, since
  there is no local psql. A PG16 re-capture of the old gen.sql
  reproduced the committed golden.tsv byte for byte. PG17 differed in
  181 of 9,331 cases, all accounted for. The new golden.tsv (11,050
  cases from postgres:17.11) matched bytdb on the first run. The three
  `make` knownDiffs (PG16-only wrap/saturation) were dropped. Only 8
  cases now need the fused-arm64 fallback (63 before).
- **Corpus**: new `sql/difftest/corpus/89_interval_infinity.sql` (103
  statements). A script ran each statement alone on PG17 and checked
  that exactly the `@error` ones error. That check caught an entry that
  "passed" only because both sides errored: the harness treats
  both-error as a match. `81_interval.sql:147` was flipped. Whole
  corpus green against PG17.
- **Tests**: `interval/infinity_test.go`, `tuple`
  `TestIntervalInfinityKeys`, `sql/interval_infinity_test.go` (frame
  answers taken from PG17 with a temp table),
  `pgwire` `TestIntervalInfinityOverWire`. All root and pgwire
  packages pass. staticcheck v0.8.2 (CI's pin, installed into the
  scratchpad, since the local one was built with go1.23) is clean.
  FuzzParse ran 45 s, 6.4M execs, with no failure.
- **/verify**: bytdbd on a scratch db, pgx client, 36 checks plus 4
  after a restart, all ok. Keys and values survive WAL replay.

## Gotchas found

- pgx v5's interval **text** codec can't read `infinity` and writes
  -infinity as `--2562047788:00:-54.-775808`. Binary is fine. The wire
  test sends `-infinity` as a string in pgx's text modes and scans
  strings for text results. This is the client's limit, the same
  against Postgres.
- bytdb lacks the named `WINDOW w AS (…)` clause (raised N-082).
- The difftest harness counts "both error" as a match when there is no
  `@error`, so a mistyped entry can hide its other columns.
- `date + interval` is `timestamp` (1114) in Postgres; bytdb's is
  timestamptz. The corpus casts it, as 81_interval does.
- I accidentally created four tables in PG17's `public` schema while
  checking annotations; they were dropped.

## Environment

- New docker container `bytdb-pg17` (postgres:17, :55433,
  `--restart unless-stopped`) is the local reference now. The PG16
  `bytdb-numeric-pg` (:55432) was left alone. CI's difftest service is
  `postgres:17`. docs/testing.md, features.md and gotchas.md are
  updated (the interval-infinity gotcha row is removed).
- `server_version` stays `16.0 (bytdb)`. Changing what clients see is
  broader than the question asked, so it was raised as N-081 for the
  user.
- `pgwire-released-pin` (allowed to fail) goes red until the next
  release: the new wire test needs this root.
- Memory: new `difftest-postgres-target.md`; the index line no longer
  calls the PG16 container the difftest PG.

## Next

Closed: N-069. Declined: None. Raised: N-081, N-082. Deferred: None.
Promoted: None. Moved: None. Updated: None.
Full list: `ai_docs/todo/next-list.md`.
