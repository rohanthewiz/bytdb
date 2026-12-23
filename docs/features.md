# Features & Examples

Every example on this page is verified by a test in the repository — file
references point at the proof.

## Column types

Sixteen storage types, with the Postgres aliases you'd expect
(`sql/parser.go`, `typeName`):

| Declared as | Stored as | Notes |
|---|---|---|
| `INT`, `INTEGER`, `BIGINT`, `INT2/4/8`, `SMALLINT`, `SERIAL`/`SMALLSERIAL`/`BIGSERIAL` | `int64` | one runtime integer type: every value is an int64, and query results and parameters present as `bigint` (OID 20, 8 bytes in binary). A column keeps its declared width: one declared `INT` or `SMALLINT` (or `SERIAL`, `SMALLSERIAL`) refuses a value outside int4 or int2 on every write, 22003 `integer out of range` / `smallint out of range` (`value "…" is out of range for type integer` for quoted text), and the catalogs report it as Postgres does (`integer`/`int4`/32 bits in `information_schema.columns`, int4 and 4 bytes in `pg_attribute`, so `format_type` says `integer`). Tables created before widths were recorded read as `bigint`. The casts `::int4`/`::integer` and `::int2`/`::smallint` range-check the same way. An integer identity column is bounded by its column at insert (22003) rather than by its sequence's maximum |
| `FLOAT`, `FLOAT4/8`, `REAL`, `DOUBLE PRECISION` | `float64` | |
| `NUMERIC`, `DECIMAL`, `DEC`, with optional `(p)` / `(p, s)` | `bytdb.Decimal`, exact | arbitrary precision with a display scale, as Postgres's numeric: `1.0 = 1.00` (one key in a unique index) but each reads back as written. `numeric(p, s)` rounds half away from zero to `s` places on every write and refuses a value needing more than `p - s` integer digits (`numeric field overflow`, 22003, with Postgres's DETAIL); negative `s` and `s > p` work as in Postgres 15+. A literal with a point or an exponent (`1.5`, `1e3`) is numeric, so `0.1 + 0.2` is exactly `0.3`; `int` ∘ `numeric` is numeric, `numeric` ∘ `float8` is float8. Division keeps at least 16 significant digits (`1/3.0` = `0.33333333333333333333`), `avg` over integers or numerics is numeric. OID 1700 in both wire formats; the `database/sql` driver returns the exact text (`"19.99"`), the Go API a `Decimal` (`Row.Decimal`). `'NaN'`, `'Infinity'` and `'-Infinity'` work as in Postgres 14+: NaN equals itself and sorts above everything (one key in a unique index), the infinities fit unconstrained `numeric` but not `numeric(p, s)` (22003), arithmetic, `sum`/`avg` and the math functions follow Postgres's rules (`Infinity - Infinity` is NaN, `1 / Infinity` is 0), casting either to an integer is 0A000, and both wire formats carry them |
| `MONEY` | `int64` cents | Postgres's money with its `en_US`/`C` text: `$1,234.56`, `-$1,234.56`. Input as `cash_in` reads it (`'(1.50)'`, `'1.50-'`, `'$ 1,000'`, a third fraction digit rounds), out-of-range is 22003. An integer or numeric assigned to money is whole units (`5` is `$5.00`), float8 has no cast; money ± money, money × or ÷ an integer (exact on cents), money × or ÷ float8 or numeric (rounded half to even to cents), money ÷ money is float8; casts to and from numeric; `sum`, `min`, `max`, `cash_words`. OID 790 in both wire formats (binary is the int8 of cents); the `database/sql` driver returns the text, the Go API the cents (`Insert` takes a Go integer as cents, a `Decimal` as units, or money text). `lc_monetary` is not modelled |
| `TEXT`, `STRING`, `VARCHAR(n)` | `string` | the `(n)` limit is **enforced** on every write, Postgres wording, SQLSTATE 22001 |
| `CITEXT` | `bytdb.CIText`, the text as written | the citext extension's case-insensitive text (`CREATE EXTENSION citext` is accepted and not needed): equality, ordering, `GROUP BY`/`DISTINCT`, joins, unique and primary-key indexes, foreign keys and upserts ignore case (`'ABC' = 'abc'`, one key), and every value reads back as written. `LIKE`, `ILIKE` and `~` on a citext ignore case. citext against `text` is text against text (case-sensitive), as in Postgres; functions and `\|\|` take citext as text and return text, except the extension's own case-insensitive `strpos`, `replace`, `split_part`, `translate`, `regexp_match`, `regexp_matches`, `regexp_replace`, `regexp_split_to_array` and `regexp_split_to_table`, chosen as Postgres chooses them (a citext argument, the others citext or untyped: `strpos(c, 'X')` ignores case, `strpos(c, text_col)` does not); `min`/`max` return citext. Lowercasing is Unicode simple case mapping; comparison is then byte order (bytdb's C collation). A fixed oid (2100000000; Postgres assigns one per database), named `citext` in `pg_type`; text in both wire formats; `Row.String` returns its text |
| `BIT(n)`, `BIT VARYING(n)`, `VARBIT(n)` | `string` of `'0'`/`'1'` | bit strings, one character per bit (whose byte order is Postgres's bit-string order, so keys and comparison need nothing new). `bit(n)` takes exactly n bits on every write and a bare `bit` is `bit(1)`; `varbit(n)` takes at most n (22026 / 22001 otherwise), while an explicit cast pads or truncates (`B'101'::bit(5)` is `10100`). Constants `B'0101'` and `X'1F'`, text in binary or `x`-hex; `& \| #` (equal lengths), `~`, `<< >>`, `\|\|`; `length`, `bit_length`, `octet_length`, `bit_count`, `get_bit`, `set_bit`, `substring`, `position`; casts to and from `int`/`bigint` (two's complement) and text. OIDs 1560 / 1562 in both wire formats (binary is a bit count and packed bytes); the Go value is the `'0'`/`'1'` string |
| `BOOL`, `BOOLEAN` | `bool` | text input as Postgres reads it: `true`/`false`, `yes`/`no`, `on`/`off`, `1`/`0`, and unique prefixes (`t`, `fa`, `y`); an integer `0`/`1` is also accepted (SQLite booleans, `database/sql`'s `driver.Bool` rule); any other integer is refused. Unlike Postgres, this includes a literal `VALUES (1)` |
| `BYTEA`, `BYTES` | `[]byte` | |
| `TIMESTAMPTZ` (`TIMESTAMP WITH TIME ZONE`), `TIMESTAMP` (`TIMESTAMP WITHOUT TIME ZONE`) | `int64` µs since epoch, UTC: the instant for `timestamptz` (`bytdb.TTimestamp`), the wall clock read as UTC for `timestamp` (`bytdb.TTimestampNTZ`) | two types, as in Postgres (N-124). `timestamptz` is OID 1184 and prints its zone (`2024-02-29 12:00:00+00`); `timestamp` is OID 1114 and prints none (`2024-02-29 12:00:00`), and its text input keeps the clock as written and drops any zone or offset (`'2024-01-01 12:00+05'::timestamp` is 12:00), as Postgres's `timestamp_in` does. bytdb computes in UTC whatever `TimeZone` is set to, so the casts between the two keep the microseconds, they compare and join directly, and `x AT TIME ZONE z` runs Postgres's two ways: a `timestamptz` gives z's wall clock as a `timestamp`, a `timestamp` is read as wall time in z and gives the instant (`t AT TIME ZONE 'UTC' AT TIME ZONE 'X'` over a `timestamp` column holding UTC is X's clock). The kind carries through `min`/`max`, the window value functions, `CASE`/`COALESCE`/`GREATEST`, `UNION` and arrays, with Postgres's resolution: beside a `timestamptz` the result is one, a `date` widens to the other side's kind, and `date ± interval` is a `timestamp`. `date_trunc`, `generate_series` and `AT TIME ZONE` pick the overload by kind, `localtimestamp` is a `timestamp`, `to_char`'s `TZ` is empty for one and `extract(timezone …)` refuses it (0A000). A `time.Time` is an instant, so a `timestamp` column takes its UTC clock (as a `date` takes its UTC day); `Row.Time` and the `database/sql` driver return the clock in UTC. Columns created before N-124 stored one type for both spellings and keep reading as `timestamptz`; `ALTER TABLE … ALTER COLUMN … TYPE timestamp` converts one, keeping the microseconds. Text input: ISO 8601 with or without seconds, fraction or offset, a trailing zone abbreviation (`UTC`, `Z`, `PST`, `CET`, any of Postgres's default set) or IANA zone name (`'2024-02-29 12:00 America/New_York'`; a wall time a DST change skipped or repeated resolves as in Postgres, to the later instant), and `epoch`, `now`, `today`, `tomorrow`, `yesterday`, `infinity`, `-infinity` (stored as the extreme instants, so they sort last and first). BC values as in Postgres (N-115): input takes a `BC` or `AD` word at the end (`'0050-01-01 12:00 BC'`, any case, also before a zone name), and text output counts the year back from 1 BC with ` BC` after the zone (`0050-01-01 12:00:00+00 BC`), so a BC value round-trips through text; there is no year 0, and nothing before 4714-11-24 BC (22008) |
| `DATE` | `int64` days since epoch | timestamp text is accepted as in Postgres: the date as written, time and zone dropped (`'2024-01-02 23:30:00-05'` is 2024-01-02); so a `time.Time` binds to a date column as its UTC day. Also `'2024-2-9'`, `'20240229'`, BC dates (`'0050-01-01 BC'`, printed the same way) and the special words above |
| `INTERVAL`, with optional fields (`INTERVAL DAY TO SECOND`, `INTERVAL MINUTE`) and `(p)` | `bytdb.Interval`: months, days, µs | Postgres's interval: the three fields stay apart (a month moves a timestamp by a calendar month, a day by a calendar day), and values compare by span, a month counting 30 days and a day 24 hours, so `'1 mon' = '30 days'` (one key in a unique index) while each reads back as written. Every Postgres input form (`'1 day 02:00'`, `'1.5 hours'`, `'@ 3 days ago'`, `'1-6'`, ISO 8601 `'P1DT2H'` and `'P0001-02-03T04:05:06'`) and all four output styles (`SET intervalstyle` to `postgres`, the default, `postgres_verbose` (`@ 1 day 2 hours ago`), `sql_standard` (`1 2:00:00`) or `iso_8601` (`P1DT2H`), for text results and casts to text; reported in the startup ParameterStatus. Under `sql_standard`, input reads as Postgres reads it in that style: a leading `-` with no other sign covers every field, so `'-1 2:03:04'` is -1 day -02:03:04 and the style's output reads back unchanged, in literals, casts, column values and text-format parameters; the engine's Go API and stored defaults read the default way); a field qualifier truncates and reads a bare number in its last unit (`interval '5' minute` is 5 minutes), `(p)` rounds the seconds. `timestamp ± interval` follows the calendar (Jan 31 + 1 mon = Feb 29), `date ± interval` is a timestamp, `timestamp - timestamp` an interval of days and time, `interval * / number`, `sum`/`avg`/`min`/`max`, and `justify_days/hours/interval`, `make_interval` (with `days => 7` named arguments), `age`, `date_part`/`EXTRACT`, `date_trunc`, `to_char` (Postgres's template patterns and FM/TH modifiers; month and day names, `D`/`ID`, AD/BC and the zone fields are refused as in Postgres) and `isfinite` over intervals. Postgres 17's `'infinity'` and `'-infinity'` intervals are supported (`bytdb.IntervalInfinity`, `IntervalNegInfinity`): they sort above and below every finite interval, store and index like any other value, and follow Postgres 17's arithmetic — `timestamp ± infinity` is an infinite timestamp, `timestamp - timestamp` and `age` with an infinite side are infinite intervals, `sum`/`avg` with an infinity are that infinity, `extract` gives ±Infinity for the units that grow with it and NULL for the cyclic ones, `to_char` gives NULL, and every ∞ − ∞ form (`'infinity' + '-infinity'`, `'infinity' * 0`) is 22008. Interval input otherwise reads as Postgres 17 reads it too: a unit word needs a number (`'hours 1 day'` is refused), `ago` must come last, `at`/`on` are skipped, `mm` means minutes. Bad text is 22007, a field overflow 22015, an out-of-range result 22008. OID 1186 in both wire formats; the `database/sql` driver returns the text (`"1 day 02:00:00"`), the Go API an `Interval` (`Row.Interval`, which also takes a `time.Duration` on insert) |
| `UUID` | 16 bytes | dashed, braced (`{…}`) or 32-hex input; lowercase dashed output; `gen_random_uuid()` |
| `JSONB` (`JSON` is an alias) | `bytdb.JSONB`, the canonical document text | stored compact, keys sorted, numbers as written, each within numeric's range (`'1e131072'::jsonb` is 22003, as in Postgres); compared as Postgres compares jsonb, numbers by value (`'1.0'::jsonb = '1'::jsonb`, one key in a unique index), in `=`, joins, `DISTINCT`, `GROUP BY`, set operations, primary keys, foreign keys and upserts; printed as Postgres prints jsonb (`{"a": 1, "bb": 2}`) on the wire and as text; `Row.String` returns the stored text |
| `TEXT[]` (`VARCHAR[]`) | canonical Postgres array-literal text | one-dimensional; OID 1009 in both wire formats |

Timestamp, date, and uuid values order chronologically/bytewise in keys and
indexes, so they work as primary-key and index columns with correct range
scans. `now()`, `transaction_timestamp()`, `statement_timestamp()`,
`clock_timestamp()`, `current_timestamp`, `current_date`, and
`gen_random_uuid()` all evaluate for real.
*(verified in `sql/datetime_uuid_test.go`)*

There is deliberately **no** time-of-day type and no array element type
other than text — see [Gotchas](gotchas.md). Numeric's arithmetic,
rounding and division scales are checked digit for digit against
Postgres (`sql/difftest/corpus/77_numeric.sql`), and so is interval's
input, output and arithmetic: 11,050 cases captured from Postgres 17
(`interval/testdata/golden.tsv`) plus `sql/difftest/corpus/81_interval.sql`
and `89_interval_infinity.sql`. The differential corpus targets
Postgres 17 (it targeted 16 until next-list N-069).

## Tables and constraints

```sql
CREATE TABLE items (
    id    INT PRIMARY KEY,
    sku   VARCHAR(12) UNIQUE,            -- sugar for a unique index
    price INT CHECK (price > 0),
    qty   INT,
    tag   TEXT DEFAULT 'new',
    added TIMESTAMP DEFAULT now(),
    CONSTRAINT qty_sane CHECK (qty >= 0 AND qty <= 100),
    UNIQUE (price, tag),
    CHECK (price * qty < 10000)
)
```
*(verified in `sql/sql_test.go`, `sql/default_test.go`)*

- Composite primary keys: `PRIMARY KEY (a, b)`.
- `NOT NULL` columns; NULL rejected with Postgres-worded errors (SQLSTATE 23502).
- `UNIQUE` column and table constraints are sugar for a unique index named
  `table_cols_key`, as in Postgres, or the `CONSTRAINT name` given. `ALTER
  TABLE t ADD [CONSTRAINT n] UNIQUE (cols)` adds one to an existing table
  (existing duplicates refuse it). Either `DROP INDEX` or `ALTER TABLE t DROP
  CONSTRAINT name` removes it. The catalogs (`pg_constraint`,
  `table_constraints`, `key_column_usage`, `constraint_column_usage`) list
  UNIQUE constraints but not a bare `CREATE UNIQUE INDEX`, as Postgres does.
  GORM's AutoMigrate relies on that difference. `DROP CONSTRAINT` still
  accepts a bare unique index's name, as it always did, and refuses a plain
  index's. *(verified in `sql/orm_ddl_test.go`)*
- `CHECK` constraints, column-level or table-level, named or auto-named,
  enforced on INSERT and UPDATE with Postgres wording:
  `new row for relation "items" violates check constraint "items_price_check"`
  (SQLSTATE 23514). `BETWEEN` works inside them.
- `ALTER TABLE t ADD COLUMN c type` — **O(1)** without a `DEFAULT`: no rows are
  rewritten; existing rows read the new column as NULL. With a `DEFAULT`,
  existing rows are backfilled in the same transaction that publishes the
  column (O(rows), all-or-nothing), so `NOT NULL DEFAULT x` works on a
  non-empty table too.
- `ALTER TABLE t ADD COLUMN IF NOT EXISTS c type` skips (with a notice) when
  the column name is taken — a name check only, as in Postgres: the existing
  column's type, default, and nullability are never compared or changed. The
  table itself must exist.
- `ALTER TABLE t ADD COLUMN c int GENERATED BY DEFAULT AS IDENTITY` (or
  `SERIAL`) numbers the existing rows 1..n in primary-key order and leaves the
  counter at n+1, so the next insert draws n+1 — the same result as Postgres,
  whose numbering follows heap order instead. O(rows), atomic, and capped by
  the same backfill limit as a `DEFAULT` backfill. *(verified in
  `alter_rebuild_test.go`, `sql/alter_test.go`)*
- `ALTER TABLE t DROP COLUMN c` — also O(1); data stays under a retired column
  ID and is skipped on decode. The column's indexes (multi-column ones
  included), the CHECKs that mention it, and the table's own foreign keys
  over it go with it, as in Postgres. See **Drops and dependencies** below.
- `ALTER TABLE t ADD CONSTRAINT n CHECK (...)` validates existing rows;
  `DROP CONSTRAINT [IF EXISTS] n` drops a CHECK, a FOREIGN KEY, or a UNIQUE
  constraint (unique index) by name.
- `ALTER TABLE t RENAME TO t2` and `RENAME [COLUMN] c TO c2` are
  descriptor-only (rows are keyed by IDs, so indexes and identity counters
  follow); renames that would break a foreign key or a CHECK are refused.
  `ALTER TABLE t OWNER TO role` is accepted as a no-op — bytdb has no roles —
  so pg_dump/goose DDL runs unmodified. *(verified in `sql/rename_test.go`,
  `sql/owner_test.go`)*
- **Migration and dump DDL** (deep-look D-54). Run as no-ops, each with its
  own command tag: `CREATE SCHEMA`, `CREATE EXTENSION`, `COMMENT ON`,
  `ANALYZE`, `LOCK TABLE` (everything lives in `public`; `gen_random_uuid()`
  is built in). Accepted and meaningful: `CREATE INDEX` without a name (named
  `t_col_idx`, numbered on collision as Postgres does), `CONCURRENTLY`,
  `ON ONLY`, `USING btree` (other access methods are refused), `ALTER TABLE
  [IF EXISTS] [ONLY]`, `DROP COLUMN IF EXISTS`, `DROP TABLE a, b` (all
  checked before any is dropped, then dropped in one transaction), a
  trailing `CASCADE`/`RESTRICT` on drops (they do what Postgres's do; see
  **Drops and dependencies** below), and `NOT VALID` on `ADD CONSTRAINT`
  (existing rows are still checked). `CREATE TABLE ... AS` is refused: the
  table would have no primary key.
- **Drops and dependencies** (N-056, which replaced D-54's RESTRICT-only
  rule). A drop takes the target's own parts with it, CASCADE or not, and
  treats separate objects that depend on it the way Postgres 16 does:
  RESTRICT (the default) refuses with 2BP01, Postgres's message, a DETAIL
  line per dependent and its HINT, while CASCADE drops them too, with a
  `drop cascades to …` NOTICE each. Each drop is one DDL transaction, so it
  happens whole or not at all.

  | Statement | Goes with it, always | Needs CASCADE |
  |---|---|---|
  | `DROP TABLE t [, …]` | its rows, indexes, constraints, identity counters | foreign keys on other tables that reference it (the constraint, not the table); views reading it, and views reading those |
  | `ALTER TABLE t DROP COLUMN c` | indexes including `c`; CHECKs mentioning `c`; `t`'s foreign keys over `c` | foreign keys (any table, `t` included) that reference `c` |
  | `DROP INDEX i` / `DROP CONSTRAINT` of a UNIQUE | — | foreign keys whose referenced columns only `i` made unique |
  | `DROP VIEW v` | — | views reading `v`, transitively |

  `DROP TABLE parent, child` needs no CASCADE: references inside the list
  don't count. Three differences remain. A primary-key column cannot be
  dropped (a bytdb table always has a primary key). Views are not tracked
  per column, because bytdb resolves a view's columns when it runs, where
  Postgres binds them at `CREATE VIEW`, so a view that reads a dropped column
  fails when queried instead of blocking the drop. And where Postgres folds
  several cascaded objects into one "drop cascades to N other objects"
  notice, bytdb sends one notice per object. *(verified in
  `sql/drop_cascade_test.go`, `drop_test.go`)*
- **`DEFAULT` values** are constant literals *plus exactly the clock markers*:
  `DEFAULT now()` (all `CURRENT_TIMESTAMP`-family spellings normalize to it)
  and `DEFAULT current_date`, evaluated once per INSERT statement so a
  multi-row insert stamps every row with the same instant — and `DEFAULT
  gen_random_uuid()` (or `uuid_generate_v4()`) on a uuid column, a fresh uuid
  per row, so `id uuid DEFAULT gen_random_uuid() PRIMARY KEY` works. A
  constant may be parenthesized or carry a cast as pg_dump writes it
  (`DEFAULT (0)`, `'active'::text`, `''::character varying`); the cast is
  read as a type annotation and the value converts to the column's type. Applied when a
  column-list insert omits the column, as the `DEFAULT` keyword in `VALUES`,
  and via `INSERT ... DEFAULT VALUES`. General expression defaults stay
  rejected. `ADD COLUMN ... DEFAULT` backfills existing rows; a default the
  engine cannot evaluate to a constant fails the statement rather than
  leaving old rows reading NULL. The backfill is capped at
  `DefaultBackfillLimit` (1M) rows, since its cost is live memory held to the
  commit — over the cap the statement is refused with a pointer to the batched
  recipe below, and `Engine.SetBackfillLimit(n)` raises it (`0` disables).
  *(verified in `sql/default_test.go`, `default_backfill_test.go`)*
- `ALTER TABLE t ALTER [COLUMN] c SET DEFAULT expr | DROP DEFAULT` changes the
  descriptor only — later inserts get the new default, stored rows are left
  alone (Postgres semantics; use `ADD COLUMN ... DEFAULT` or an `UPDATE` to
  touch existing rows). `SET DEFAULT NULL` is the same as `DROP DEFAULT`, and
  `DROP DEFAULT` on a column without one is a no-op.
- `ALTER TABLE t ALTER [COLUMN] c SET NOT NULL | DROP NOT NULL`. `SET NOT NULL`
  validates every existing row inside the transaction that publishes the flag —
  a single NULL aborts it with `column "c" of relation "t" contains null
  values` (SQLSTATE 23502) — but the scan is **read-only**: it rewrites nothing
  and materializes no rows, so it is the affordable way to make a column
  required on a table too large to rewrite in one transaction:

  ```sql
  ALTER TABLE t ADD COLUMN c int;               -- O(1), rows read NULL
  ALTER TABLE t ALTER COLUMN c SET DEFAULT 1;   -- O(1), future inserts covered
  UPDATE t SET c = 1 WHERE c IS NULL AND id >= $lo AND id < $hi;  -- in batches
  ALTER TABLE t ALTER COLUMN c SET NOT NULL;    -- read-only validating scan
  ```

  `DROP NOT NULL` is a descriptor flip; it is refused on a primary-key column
  (the key encoding has no NULL to encode) and on an identity column (whose
  counter is what guarantees a value).
- `ALTER TABLE t ALTER [COLUMN] c [SET DATA] TYPE type [USING expr]` rewrites
  every row — and the row keys when `c` is a key column, and every index that
  orders by it — in one atomic transaction. Without `USING`, only the casts
  Postgres applies automatically are allowed: int ↔ float (float → int rounds
  half to even), date ↔ timestamp, any type → text, and `varchar(n)` length
  changes; anything else fails with Postgres's `column "c" cannot be cast
  automatically to type ...` (SQLSTATE 42804) and a `USING c::type` hint.
  `USING` may read any column of the old row and may fill NULLs; its result
  coerces like an inserted value (so a text result parses into the new type).
  CHECK constraints are re-checked against the converted rows, a conversion
  that makes two keys collide fails with `could not create unique index`
  (23505), and a column `DEFAULT` is cast along with the column — if it cannot
  be, the statement fails (drop the default first). Refused: a column on
  either side of a foreign key (drop the constraint first) and an identity
  column to a non-int type. A `TYPE` that names the column's current type
  is a no-op with no rewrite, as in Postgres. So is a `USING c` or `USING
  c::type` that restates it (GORM's AutoMigrate sends that form on every
  run). Postgres would rewrite the table for any `USING`, with the same
  result. A change of integer width alone (`TYPE bigint` on an `integer`
  column, or back to `integer`) rewrites nothing either, since every width
  is stored as int64: widening only updates the catalog, narrowing reads
  every row and fails with 22003 on one outside the new range, and either
  is allowed on a foreign-key column. `SET
  STORAGE`, `SET COMPRESSION`, and `SET STATISTICS` are accepted as no-ops (bytdb has no TOAST and no planner
  statistics), so pg_dump output runs unmodified.
- **Replacing the primary key** uses Postgres's two-action spelling:
  `ALTER TABLE t DROP CONSTRAINT t_pkey, ADD [CONSTRAINT n] PRIMARY KEY (a, b)`.
  A bytdb table always has a primary key, so this pairing is the only
  multi-action `ALTER TABLE` accepted, and runs as one atomic re-key of every
  row and index entry. The new key's columns become `NOT NULL` and so do the
  old key's (Postgres leaves that behind too). It fails, changing nothing, on a
  NULL in a new key column (23502), on two rows sharing a new key
  (`could not create unique index "t_pkey"`, `Key (a)=(1) is duplicated.`),
  or when another table's foreign key depends on the old key — create a unique
  index on the referenced columns first. A lone `ADD PRIMARY KEY` fails as it
  does in Postgres: `multiple primary keys for table "t" are not allowed`.
- `ALTER COLUMN TYPE`, the key replacement, and identity `ADD COLUMN` rewrite
  the whole table in one transaction, so they hold every row live until
  commit and are refused over `DefaultBackfillLimit` like a `DEFAULT`
  backfill. *(verified in `alter_rebuild_test.go`, `sql/alter_test.go`)*
- Defaults surface in the catalog — `pg_attrdef` rows (with `pg_get_expr` and
  `pg_attribute.atthasdef`) and `information_schema.columns.column_default` —
  so psql's `\d` renders the Default column and ORMs introspect them; identity
  columns report via `attidentity = 'd'` instead, as in Postgres.
  *(verified in `sql/attrdef_test.go`)*

## Foreign keys

```sql
CREATE TABLE users  (id INT PRIMARY KEY, name TEXT);
CREATE TABLE orders (
    id      INT PRIMARY KEY,
    user_id INT REFERENCES users,                    -- parent PK implied
    note    TEXT
);
-- named, explicit columns, cascade:
CREATE TABLE lines (
    id       INT PRIMARY KEY,
    order_id INT CONSTRAINT lines_order_fk
             REFERENCES orders (id) ON DELETE CASCADE
);
-- table-level composite, and added later:
ALTER TABLE child ADD CONSTRAINT child_p_fkey
    FOREIGN KEY (a, b) REFERENCES parent (x, y);
ALTER TABLE child DROP CONSTRAINT IF EXISTS child_p_fkey;
```
*(verified in `sql/fk_test.go`, `sql/fk_cascade_test.go`, and over the wire in
`pgwire/operability_test.go`)*

- Semantics are **MATCH SIMPLE**: a child INSERT/UPDATE requires the
  referenced parent row to exist; any NULL in the FK columns satisfies the
  constraint. The referenced columns must be the parent's primary key or a
  unique index's columns (Postgres wording otherwise). Child and parent
  column types must match exactly.
- An unnamed FK is named `table_cols_fkey` from **all** its columns, as in
  Postgres: `FOREIGN KEY (x, y)` on `ch` is `ch_x_y_fkey`, with a numeric
  suffix (`ch_x_y_fkey1`) when that name is taken.
- Every generated name (`_pkey`, `_key`, `_idx`, `_fkey`, `_check`, and the
  `_seq` of a serial or identity column) is built by Postgres's
  `makeObjectName` rule, so it is at most 63 bytes. When the parts are
  too long, the longer of the table and column parts is shortened first
  and the label is kept whole, so a migration tool that computes
  Postgres's name finds bytdb's. The pkey name is derived from the
  table's name, not stored, so two tables whose names agree in their
  first 58 bytes get the same `_pkey` name; Postgres would number the
  second one (`_pkey1`).
- Identifiers you write are **truncated to 63 bytes**, as Postgres's
  scanner truncates them, quoted or not, wherever they appear (object
  and column names, aliases, CTE names), with Postgres's
  `NOTICE 42622: identifier "…" will be truncated to "…"`. The cut falls on
  a UTF-8 character boundary, so 40 `é` keep 31 (62 bytes). A long name
  written twice is the same name twice, so `CREATE TABLE <70 bytes>` and
  `SELECT FROM <the same 70 bytes>` agree, and the 63-byte form names
  the object too. A name given as a string (`'…'::regclass`,
  `nextval('…')`) is truncated silently, as in Postgres. The notice comes
  with `DB.Exec` and `Session.Exec` results (ahead of the statement's
  own notice), on the wire before the statement's results (simple
  protocol) or at Parse (extended protocol), and from `Stmt.Notice()`
  for a prepared statement, whose executions don't repeat it. The engine's
  Go API passes names through whole. Objects created with longer names
  before this rule stay reachable; see
  [Gotchas](gotchas.md#schema-change-edges).
- `ON DELETE NO ACTION` / `RESTRICT` refuse a parent DELETE while children
  reference it. **`ON DELETE CASCADE`** removes referencing rows transitively
  instead. `ON UPDATE CASCADE` and `SET NULL/DEFAULT` are rejected at parse
  rather than silently weakened.
- Checks run at **end of statement**, so deleting a parent together with its
  children in one statement is legal, and a self-referencing row
  (`INSERT INTO forest VALUES (1, 1)`) inserts fine.
- Cascaded rows do **not** count toward `RowsAffected` or `RETURNING`, and a
  NO ACTION constraint further down still blocks the whole statement — as in
  Postgres. Violations carry Postgres's wording,
  `Key (user_id)=(9) is not present in table "users"` detail, and SQLSTATE
  23503.
- `ALTER TABLE ADD FOREIGN KEY` validates every existing row in the
  transaction that publishes the constraint — as two scans (parent keys
  materialize into a set), not a probe per row.
- Schema guards: without CASCADE you cannot drop a referenced table, a
  referenced column, or the unique index an FK depends on (by `DROP INDEX` or
  `DROP CONSTRAINT`). With CASCADE the referencing constraint goes instead,
  as in Postgres (see **Drops and dependencies** above). Dropping an FK's own
  column drops the FK. Renaming a referenced table or column out from under
  its children, or a column a CHECK mentions, is refused. Over the wire,
  every such refusal is SQLSTATE 2BP01 (dependent_objects_still_exist).

How a parent DELETE resolves:

```mermaid
flowchart TD
    del[DELETE FROM parent ...] --> collect[delete matching rows,<br/>remember their keys]
    collect --> casc{any child FK with<br/>ON DELETE CASCADE?}
    casc -- yes --> walk[worklist: delete referencing rows<br/>transitively — cycles and<br/>self-references terminate]
    casc -- no --> verify
    walk --> verify[end of statement: every NO ACTION /<br/>RESTRICT constraint verified against<br/>ALL removed rows, cascaded included]
    verify -- "child still references a removed key" --> fail([23503 — whole statement rolls back])
    verify -- ok --> done([commit · cascaded rows excluded<br/>from RowsAffected and RETURNING])
```

!!! note "Index your FK columns"
    Enforcement goes through the ordinary planner: with an index (or PK) on
    the child FK columns, each check is a point get or bounded scan; without
    one, a parent DELETE/UPDATE scans the child table. Same advice as
    Postgres, for the same reason.

## Auto-increment

```sql
CREATE TABLE users (id SERIAL PRIMARY KEY, name TEXT);
-- or, spelled out:
CREATE TABLE t (id INT GENERATED BY DEFAULT AS IDENTITY PRIMARY KEY, v TEXT);

INSERT INTO users (name) VALUES ('ada'), ('grace');  -- ids 1, 2
INSERT INTO users VALUES (10, 'alan');               -- explicit id
INSERT INTO users (name) VALUES ('edsger');          -- id 11, no collision
```
*(verified in `sql/identity_test.go`)*

- `SERIAL` / `BIGSERIAL` / `SMALLSERIAL` (and `SERIAL2/4/8`) are sugar for an
  int identity column, `NOT NULL` included, as in Postgres.
- Each identity column owns a durable counter starting at 1. Omitting the
  column (or inserting NULL) draws the next value; an explicit value inserts
  as given and **bumps the counter past itself**, so later draws never
  collide — MySQL's semantics, deliberately: it removes Postgres's classic
  duplicate-key-after-restore footgun.
- `GENERATED ALWAYS AS IDENTITY` is rejected with a clear error: it promises
  a restriction (no explicit inserts) that isn't enforced.
- Identity implies NOT NULL; `information_schema.columns` reports the column
  non-nullable with a serial-style `column_default`, which is what
  introspecting ORMs key "omit on insert" off.
- `ALTER TABLE t ALTER [COLUMN] c RESTART [[WITH] n]` sets the value the
  identity column draws next (bare `RESTART` goes back to 1), with Postgres's
  errors: 55000 for a column that is not an identity, 22023 for `n` below 1.
  Unlike other `ALTER TABLE` forms it changes no schema, so it runs inside a
  transaction block and rolls back with it, like `TRUNCATE ... RESTART
  IDENTITY`. Restarting below stored values makes later draws collide with
  them, as in Postgres. The shell's `.dump` emits one per identity column so a
  restore resumes where the source would have.
  *(verified in `sql/identity_test.go`, `identity_restart_test.go`)*
- `lastval()` and `currval('t_col_seq')` read back this session's identity
  draws (the probe some drivers send instead of `RETURNING`), with Postgres's
  55000 "not yet defined in this session" before the first draw. Draws are
  session-local and survive a rolled-back block, as in Postgres.
  *(verified in `sql/seqfuncs_test.go`)*

## Sequences

Standalone sequences with the Postgres option set:

```sql
CREATE SEQUENCE order_ids START WITH 1000 INCREMENT BY 10;
SELECT nextval('order_ids');          -- 1000; runs in a write txn under the covers
SELECT nextval('order_ids'::regclass); -- 1010; the spelling drivers use
SELECT setval('order_ids', 5000);      -- reposition (5000 counts as returned)
SELECT currval('order_ids'), lastval();
ALTER SEQUENCE order_ids RESTART WITH 1;
SELECT last_value, is_called FROM order_ids;  -- the one-row state relation
DROP SEQUENCE IF EXISTS order_ids;
```
*(verified in `sql/sequence_test.go`)*

- Options: `AS smallint|integer|bigint` (bounds the declarable range),
  `INCREMENT [BY]` (negative descends), `MINVALUE`/`MAXVALUE`/`NO
  MINVALUE`/`NO MAXVALUE`, `START [WITH]`, `CYCLE`/`NO CYCLE`, `CACHE n`
  (at most 1,000,000; under the default single writer it is stored and
  reported but allocation behaves as `CACHE 1`, since batching would only
  manufacture gaps; under `WithConcurrentWrites` it is the batch each
  durable reservation covers), `IF [NOT]
  EXISTS` with Postgres' skip notices. Exhaustion, bounds, and option
  validation carry Postgres' wording (`nextval: reached maximum value of
  sequence "s" (20)`).
- Sequences share the relation namespace with tables and views, and appear in
  `pg_class` (relkind `'S'`), `pg_catalog.pg_sequence`, and
  `information_schema.sequences`; each also reads as its own one-row state
  relation, so `\ds` and driver probes work.
- `nextval` works directly in an INSERT — `VALUES (nextval('order_ids'),
  ...)` — since VALUES entries are full expressions. Allocation is
  transactional in the default single-writer mode, and non-transactional
  (gap-tolerant, as in Postgres) under `WithConcurrentWrites` — see
  [Considerations & Gotchas](gotchas.md#sql-that-is-deliberately-not-there)
  for the deliberate divergences from Postgres.

## RETURNING

```sql
INSERT INTO users (name) VALUES ('ada') RETURNING id;         -- the ORM idiom
INSERT INTO users (name) VALUES ('x'), ('y') RETURNING *;
UPDATE users SET age = age + 1 WHERE id = 1 RETURNING id, age;
DELETE FROM users WHERE city = 'nyc' RETURNING id, name AS gone;
```
*(verified in `sql/returning_test.go` and `pgwire/returning_test.go`)*

- INSERT and UPDATE report each row **as stored** — a `SERIAL` column's drawn
  value, coerced values, SET applied — straight from the engine, so the client
  learns server-generated IDs without a second round trip. DELETE reports the
  row as it was before removal.
- The clause is a full select list: expressions, aliases, `*`, `t.*`, and `$n`
  placeholders. Aggregates and window functions are rejected at parse, as in
  Postgres — each affected row yields exactly one output row.
- Works over both wire protocol paths: `Describe` announces the row shape
  before execution, and the command tag still carries the affected count
  (`INSERT 0 2` alongside the rows).
- Embedded callers get the same without SQL: `Engine.InsertReturning` /
  `Txn.InsertReturning` / `Txn.UpdateReturning` return the stored `Row`
  (verified in `returning_test.go`).
- A subquery in RETURNING, in `ON CONFLICT DO UPDATE`'s SET or WHERE, or in
  a VALUES row reads the database as of the statement's start, as under
  Postgres's statement snapshot: it never sees the rows the statement
  itself writes, though bytdb evaluates these clauses row by row in between
  the writes. `INSERT ... RETURNING (SELECT count(*) FROM t)` reports the
  count before the insert on every row (N-127; verified in
  `sql/statement_snapshot_test.go` and the difftest corpus).

## Upsert (ON CONFLICT)

```sql
-- the counter idiom
INSERT INTO kv VALUES ('a', 1, 1)
    ON CONFLICT (k) DO UPDATE SET v = excluded.v, hits = kv.hits + 1
    RETURNING hits;

INSERT INTO t VALUES (1, 'x') ON CONFLICT DO NOTHING;             -- absorb any collision
INSERT INTO t VALUES (1, 'x')
    ON CONFLICT (id) DO UPDATE SET v = excluded.v WHERE t.v < 50; -- conditional update
```
*(verified in `sql/upsert_test.go` and, over the wire, `pgwire/upsert_test.go`)*

- The conflict target names the primary key's or a unique index's columns
  (matched as a set, order-insensitive); `DO NOTHING` may omit it to absorb a
  collision on **any** uniqueness constraint.
- In `DO UPDATE`, table-qualified names read the **existing** row and
  `excluded.col` reads the proposed one, as in Postgres. The optional
  `WHERE` skips conflicting pairs that don't satisfy it.
- `INSERT INTO kv AS q ...` gives the target an alias, which `DO UPDATE` and
  `RETURNING` then use in place of the table's name (`SET hits = q.hits + 1
  RETURNING q.hits`). As in Postgres the `AS` is required and `kv.hits` is an
  error once there is an alias. With a target called `excluded`, by its own
  name or by alias, `excluded.col` could be either row, so it is refused
  (42P09), and so is a bare name; another alias is the way out (N-186;
  verified in `sql/n186_test.go` and the difftest corpus).
- **A bytdb extension:** a bare name in `DO UPDATE`'s `SET` or `WHERE` reads
  the existing row (`SET hits = hits + 1`). Postgres refuses it as ambiguous
  (42702), since `excluded` has the column too, so write `kv.hits` in SQL
  that must run on both. The extension stops at a subquery in the clause,
  where such a name is ambiguous here as well (N-185).
- Only rows actually inserted or updated count (`INSERT 0 1` after a
  DO NOTHING skip) and feed `RETURNING`. The resolved row is re-checked
  against foreign keys.
- Postgres's guardrails are kept: a collision on a constraint other than the
  named target is still an error, NULL keys never conflict, and `DO UPDATE`
  touching the same row twice in one statement raises
  "cannot affect row a second time".

## Indexes

```sql
CREATE UNIQUE INDEX users_email ON users (email);
CREATE INDEX orders_by_age ON orders (age DESC, id);
ALTER INDEX orders_by_age RENAME TO orders_age;
DROP INDEX orders_age ON orders;
```

- Unique and non-unique, multi-column, per-column `ASC`/`DESC`.
- `ALTER INDEX [IF EXISTS] name [ON t] RENAME TO new` renames without
  rebuilding: entries are keyed by the index's ID, not its name. It is the
  only `ALTER INDEX` form. A table's `t_pkey` cannot be renamed, because its
  name follows the table's. Index names in `DROP INDEX` and `ALTER INDEX` may
  be qualified with `public.`. `ON t` (bytdb's addition) picks the table
  when two tables have an index of that name. A missing index is
  Postgres's `index "x" does not exist` (42704) for `DROP INDEX` and
  `relation "x" does not exist` (42P01) for `ALTER INDEX`.
- NULL never conflicts in a unique index (SQL semantics).
- Backfill is atomic with the descriptor write: the index exists complete, or
  not at all.
- `NULLS FIRST/LAST` is rejected with a pointed hint — NULL placement follows
  from the key encoding (ascending columns put NULLs first, descending
  columns last) and is not independently controllable.
- The planner uses indexes for equality and range predicates and can exploit
  index order to satisfy `ORDER BY` without sorting — forward or backward
  (`Index Scan Backward`); `EXPLAIN` shows the plan. A first scan that
  reads only the index's columns and the primary key is answered from the
  index entries and shows as `Index Only Scan` (N-158, N-160, N-161).
- When two paths tie on predicate score — redundant indexes like `(a)` and
  `(a, b)` under `WHERE a = 1` — the one whose scan order also serves
  `ORDER BY` wins the tie, eliding the sort. A strictly better-scoring path
  still wins even when it forces a sort. *(verified in `sql/order_test.go`)*

## Queries

### Joins

`INNER`, `LEFT [OUTER]`, and `CROSS` (including comma syntax), in left-deep
chains, with `ON` or `USING (cols)`; an unqualified USING column names the
merged column, as in Postgres. If a table that `USING` did not join has a
column of that name too, the bare name is ambiguous (42702): qualify it. An
operand may be a join in parentheses.

As in Postgres, `JOIN` binds tighter than the comma, and the target of an
`UPDATE … FROM` or `DELETE … USING` is in none of the joins there. In
`FROM a, c JOIN d ON …` the `ON` or `USING` sees `c` and `d` only; naming `a`
in it is refused (42P01, "invalid reference to FROM-clause entry"). Put that
condition in `WHERE`, or write `a CROSS JOIN c JOIN d ON …`:

```sql
SELECT … FROM a, c JOIN d USING (id) WHERE c.a_id = a.id
UPDATE a SET … FROM c JOIN d USING (id) WHERE c.a_id = a.id
```

There are two physical strategies, chosen per join step:

```sql
-- anti-join: users with no orders (sql/join_test.go)
SELECT u.name FROM users u
    LEFT JOIN orders o ON u.id = o.user_id
    WHERE o.id IS NULL
```

```mermaid
flowchart TD
    step[join step] --> eq{equality conjunct<br/>between the two sides?}
    eq -- no --> nl[Nested Loop<br/>re-evaluating ON per pair]
    eq -- yes --> idx{"index or PK serves the<br/>inner side's equality column?"}
    idx -- yes --> inl[Index Nested Loop:<br/>point get / bounded scan per outer row]
    idx -- "no — includes every join against a<br/>CTE, derived table, or view" --> hc{"any equality's operand<br/>types hash-compatible?"}
    hc -- yes --> hj[Hash Join: build one side once,<br/>probe per row of the other — linear, not quadratic]
    hc -- "no (dynamic coercion needed)" --> nl
```

- Equality conjuncts re-bind per outer row, so an inner table joined on its
  primary key or an indexed column is a point get or bounded scan per row.
- When no index can serve an equijoin, a **hash join** builds the (filtered)
  inner side once into a hash table and probes it — every bucket row is
  re-verified through the full ON/WHERE evaluation, so the hash only ever
  narrows work, never decides semantics. NULL keys never join. An index the
  outer values cannot probe (a numeric against an indexed integer column)
  does not count, and an equality whose types cannot share a key is checked
  per bucket row while the others hash.
- In a two-table inner join, the hashed side is the smaller one: written
  `FROM small JOIN big`, the small table is built and the big one streamed
  through it once it holds at least twice the rows (and at least 1,024).
  Rows then come out in the big table's order — as always without `ORDER
  BY`, the order is unspecified.
- `EXPLAIN` names them: `Nested Loop [Left Join]`, `Hash Join` / `Hash Left
  Join` with a `Hash Cond:` line. *(verified in `sql/hashjoin_test.go`,
  including a 3000×3000-row unindexed join as the linearity guard)*

**Parenthesised joins** (N-176) keep their grouping, which matters on the
right of a `LEFT JOIN`:

```sql
-- each user once, or once per order that has a shipped item; an order
-- without one does not appear
SELECT u.name, o.id FROM users u
    LEFT JOIN (orders o JOIN items i ON i.order_id = o.id AND i.shipped)
    ON o.user_id = u.id
```

- The tables inside still join one row at a time to the rows before them, so
  an index on `orders.user_id` or `items.order_id` serves here as it would
  without the parentheses; joining a derived table instead would materialize
  the inner join first.
- A condition inside the parentheses sees only the tables inside them. An
  alias on the parentheses (`(a JOIN b ON ...) j`) is refused.

**`LATERAL` subqueries** (N-110) read the `FROM` items to their left, in
comma, `CROSS JOIN`, `[INNER] JOIN … ON` and `LEFT JOIN … ON` form:

```sql
-- the two newest orders of each user, users without orders kept
SELECT u.name, o.id FROM users u
    LEFT JOIN LATERAL (SELECT id FROM orders
                       WHERE orders.user_id = u.id
                       ORDER BY id DESC LIMIT 2) o ON true
```

- The body runs once per combined row of the items to its left, through the
  full `SELECT` executor, so `ORDER BY`, `LIMIT`, grouping, windows, set
  operations and `VALUES` all work inside it, and so do further lateral
  items (a second one may read the first). Such a step is always a nested
  loop: it is never hashed and never probes an index on its own side.
- The alias is optional, as for any derived table (N-152), and may rename a
  prefix of the columns (`AS s(a, b)`). A first `FROM` item has nothing to
  its left and runs once.
- `UPDATE … FROM` and `DELETE … USING` take them too; the body sees the
  `FROM` items, never the target table, as in Postgres.
- `LATERAL` before a function call (`LATERAL generate_series(1, t.n)`) is the
  same as without it: a function's arguments already read the items to its
  left (see Set-returning functions).
- `EXPLAIN` shows `Subquery Scan on <alias>` (`unnamed_subquery` without
  one). Postgres often flattens a lateral body into a join, so its plan
  differs; the rows do not.

*(verified in `sql/lateral_test.go` and
`sql/difftest/corpus/9u_lateral_subqueries.sql` against Postgres 17)*

### CTEs, derived tables, and views

```sql
WITH locals AS (SELECT * FROM users WHERE city = 'london'),
     named  AS (SELECT name FROM locals WHERE age > 37)
SELECT * FROM named ORDER BY name;

WITH pairs(who, years) AS (SELECT name, age FROM users)  -- output renames
SELECT who FROM pairs WHERE years = 45;

SELECT x.name FROM (SELECT name, age FROM users WHERE age > 38) x
WHERE x.age < 42;                                        -- derived table

CREATE VIEW londoners AS SELECT id, name FROM users WHERE city = 'london';
CREATE OR REPLACE VIEW londoners AS SELECT name FROM users WHERE city = 'nyc';
DROP VIEW IF EXISTS londoners;
```
*(verified in `sql/views_test.go`)*

All three ride one virtual-table mechanism:

- **CTEs** are non-recursive, materialized once per statement in declaration
  order (each sees the ones before it), and shadow a real table of the same
  name. `WITH x(a, b)` renames output columns.
- **Derived tables** desugar into synthetic CTEs at parse time. The alias is
  optional, as since Postgres 16 (N-152): `SELECT * FROM (SELECT 1 a)` works,
  and an unnamed one is read through unqualified names only, as Postgres's
  `unnamed_subquery` cannot be named either.
- **Views** persist the SELECT's *text* in the catalog (relkind `'v'` in
  `pg_class`); any statement naming one materializes it at that moment, so a
  view always reflects current base-table data. Views nest (depth-capped to
  break `OR REPLACE`-created cycles), share the relation namespace with
  tables and sequences, and are read-only. `CREATE VIEW` validates by
  executing the body once, and refuses output columns that repeat a name
  (`column "min" specified more than once`, 42701, as in Postgres). An
  unaliased aggregate is named after its function, so `min(a), min(b)`
  needs `AS`.
- `Prepare`/`Describe`/`EXPLAIN` resolve all three *without executing them* —
  shapes come from static analysis, so a prepared statement over a view
  doesn't run the view at parse time.

Because materialized results are virtual tables, joins against them are
automatically hash joins — linear, not quadratic.

### Aggregates and grouping

`COUNT(*)`, `COUNT(x)`, `COUNT(DISTINCT x)`, `SUM`, `AVG`, `MIN`, `MAX`, over
columns or expressions; `GROUP BY` a column, an expression, or an ordinal;
`HAVING` filters groups:

```sql
SELECT age / 10 AS decade, count(*) AS n, max(age)
FROM users WHERE age > 18
GROUP BY age / 10 HAVING count(*) >= 2
ORDER BY n DESC, decade LIMIT 3
```

Grouping by a table's whole primary key makes the table's other columns
readable, as in Postgres (they depend on the key, so each has one value per
group): `SELECT u.id, u.name, count(o.id) FROM users u JOIN orders o ON
o.user_id = u.id GROUP BY u.id`. Only a stored table's `PRIMARY KEY` counts,
each of its columns grouped by itself. A `UNIQUE` column, part of a composite
key, an expression over the key (`GROUP BY id + 0`), or a view or derived
table leaves the other columns ungrouped (42803). `*` and `t.*` expand into
their columns first, as in Postgres, so `SELECT u.*, count(o.id) FROM users u
LEFT JOIN orders o ON o.user_id = u.id GROUP BY u.id` works, and `GROUP BY 1`
counts the expanded columns.

Beyond the classic five:

- `string_agg(text, delimiter)` joins non-NULL values; each value after
  the first is preceded by its own row's delimiter (a NULL delimiter joins
  with nothing). No input gives NULL, not `''`.
- `array_agg(x)` collects values, NULLs included, into a `text[]` — the
  one array type — so `array_agg(int_col)` reads `{1,2,3}` as Postgres's
  `int[]` does, typed `text[]`. Elements render by their type: timestamps
  and dates as text, booleans as `t`/`f`. An array argument is refused
  (arrays are one-dimensional).
- `bool_and(b)` / `every(b)`, `bool_or(b)`.
- `bit_and(x)`, `bit_or(x)`, `bit_xor(x)` over integers (bigint result)
  and bit strings (a `bit` result, for `bit varying` input too; the
  strings must be one length, or 22026 as in Postgres). NULLs are
  skipped, and no input gives NULL. Like the other aggregates beyond the
  classic five, they are not window functions here.
- `agg(...) FILTER (WHERE cond)` on any aggregate feeds it only the rows
  where `cond` is true; `count(*) FILTER (WHERE paid)` beside `count(*)` is
  the usual pivot.
- `ORDER BY` inside the call decides the order `string_agg` and
  `array_agg` combine in (ties keep scan order); other aggregates accept
  and ignore it. With `DISTINCT`, the `ORDER BY` keys must be the
  argument, as in Postgres.

```sql
SELECT dept,
       string_agg(name, ', ' ORDER BY hired DESC) AS names,
       count(*) FILTER (WHERE remote) AS remote
FROM emp GROUP BY dept
```

`string_agg` and `array_agg` hold their inputs until the group closes,
so the held values count against the result row cap like a `DISTINCT`
set. Every aggregate also runs as a window function, `FILTER` included
(`string_agg(name, ', ') OVER (ORDER BY hired)`, `count(*) FILTER (WHERE
remote) OVER (PARTITION BY dept)`); an `ORDER BY` inside a window
aggregate is refused, as in Postgres.

### DISTINCT

`SELECT DISTINCT` dedups the projected rows (NULLs compare equal, as in
Postgres) before `ORDER BY` / `OFFSET` / `LIMIT` apply — which is why
`ORDER BY` then takes output column names and positions only (Postgres'
rule: a sort key the projection dropped would silently decide which
duplicate survives):

```sql
SELECT DISTINCT dept, sal / 100 AS bucket FROM emp ORDER BY bucket DESC, 1
```

It composes with aggregates, window functions, UNION arms, and the
subquery forms (a `DISTINCT` scalar subquery collapses duplicates before
the one-row rule). `SELECT ALL` parses as the explicit default;
`DISTINCT ON (...)` is rejected — see [Gotchas](gotchas.md).
*(verified in `sql/distinct_test.go`)*

### Window functions

`ROW_NUMBER`, `RANK`, `DENSE_RANK`, `NTILE(n)`, `PERCENT_RANK`, `CUME_DIST`,
the value family (`LAG`, `LEAD`, `FIRST_VALUE`, `LAST_VALUE`, `NTH_VALUE`),
and aggregate windows (every aggregate, `FILTER` included) over
`PARTITION BY ... ORDER BY ...`:

```sql
SELECT grp, v,
    rank()       OVER (PARTITION BY grp ORDER BY v) AS r,
    dense_rank() OVER (PARTITION BY grp ORDER BY v) AS dr,
    v - lag(v, 1, 0) OVER (PARTITION BY grp ORDER BY v) AS delta
FROM t
```
*(verified in `sql/expr_test.go` and
`sql/window_value_test.go`; running sums like
`sum(age) OVER (ORDER BY age)` also work)*

A `WINDOW` clause names a window once for several calls, as in Postgres:
`OVER w` uses it as defined, `OVER (w ROWS 2 PRECEDING)` builds on it (adding
an `ORDER BY` or a frame, not overriding either), and a definition may build
on an earlier one: `WINDOW w1 AS (PARTITION BY grp), w2 AS (w1 ORDER BY v)`.

`LAG(v [, offset [, default]])` / `LEAD(...)` follow Postgres: the
offset defaults to 1, is evaluated per row, may be negative (which
flips direction), and a NULL offset yields NULL; rows past the
partition edge take `default`, or NULL. `LAST_VALUE` and `NTH_VALUE`
honor the Postgres default frame — see the semantic notes in
[Considerations & Gotchas](gotchas.md#sql-that-is-deliberately-not-there)
before reaching for `LAST_VALUE`.

Explicit frames select which partition rows an aggregate window or
`FIRST/LAST/NTH_VALUE` sees:

```sql
SELECT id,
    avg(v)        OVER (ORDER BY id ROWS BETWEEN 1 PRECEDING AND 1 FOLLOWING) AS smoothed,
    sum(v)        OVER (ORDER BY k  GROUPS BETWEEN 1 PRECEDING AND CURRENT ROW) AS grp_run,
    sum(v)        OVER (ORDER BY ts RANGE BETWEEN 300 PRECEDING AND CURRENT ROW) AS last_5min,
    last_value(v) OVER (ORDER BY k  RANGE BETWEEN UNBOUNDED PRECEDING
                                          AND UNBOUNDED FOLLOWING) AS final
FROM t
```
*(verified in `sql/window_frame_test.go`)*

Bounds are `UNBOUNDED PRECEDING/FOLLOWING`, `<n> PRECEDING/FOLLOWING`,
and `CURRENT ROW`; the single-bound form (`ROWS 2 PRECEDING`) means
`BETWEEN ... AND CURRENT ROW`. `ROWS` counts rows, `GROUPS` counts
peer groups (needs `ORDER BY`), and in `RANGE` mode `CURRENT ROW`
spans the current row's peers while an offset is a *distance measured
on the sort key* (Postgres 11 semantics, `last_5min` above): it needs
exactly one integer, float8, numeric, timestamp, date or interval `ORDER
BY` column, may be fractional (`RANGE 0.5 PRECEDING`, over int keys too)
or, over a timestamp, date or interval key, an interval (`RANGE BETWEEN
INTERVAL '7 days' PRECEDING AND CURRENT ROW`, moved on the calendar; a
date counts from its midnight, so `'36 hours'` reaches a day and a
half), flips direction under `DESC`, and treats a NULL sort key as
within any distance of NULL only — a NULL row's offset frame is its
peer group, and non-NULL rows never reach the NULLs through an offset
bound. As in Postgres, a frame's start and end never move back from the
previous row's, which matters only where a month offset clamps at a
month end (see [Gotchas](gotchas.md#sql-that-is-deliberately-not-there)). A numeric key's distances are exact, and numeric and float8
keys follow Postgres's rules for their special values: a NaN key is
within any distance of NaN only, `'Infinity' PRECEDING` from
`Infinity` takes in every other key, and a quoted offset reads as the
key's type (`RANGE 'Infinity' PRECEDING`). Offsets must be
row-independent and non-negative (`$n` binds; a `RANGE` offset
describes with the sort key's type, so wire drivers can send `0.5` as
float8); empty frames yield NULL (COUNT 0). The `last_value` line
above is the canonical fix for the `LAST_VALUE` default-frame
surprise. Ranking functions and `LAG`/`LEAD` ignore frames, as in
Postgres.

An `EXCLUDE` clause removes rows near the current row *after* the
bounds have chosen the frame:

```sql
SELECT id,
    v - avg(v) OVER (ORDER BY grp ROWS BETWEEN UNBOUNDED PRECEDING
                     AND UNBOUNDED FOLLOWING EXCLUDE CURRENT ROW) AS vs_others,
    sum(v)     OVER (ORDER BY grp RANGE BETWEEN UNBOUNDED PRECEDING
                     AND UNBOUNDED FOLLOWING EXCLUDE GROUP) AS other_grps
FROM t
```
*(verified in `sql/window_frame_test.go`)*

`EXCLUDE CURRENT ROW` drops just the row, `EXCLUDE GROUP` the row and
its `ORDER BY` peers, `EXCLUDE TIES` the peers but not the row itself;
`EXCLUDE NO OTHERS` spells the default. Exclusion only removes rows
the bounds selected — `TIES` never re-admits a current row from
outside the frame — and `NTH_VALUE` counts across the hole it leaves.
Without `ORDER BY` the whole partition is one peer group, so `GROUP`
empties every frame (SUM NULL, COUNT 0) and `TIES` leaves exactly the
current row.

Windows compose with `GROUP BY`: they evaluate **after** grouping and
`HAVING` (Postgres' order), so their inputs are the groups and their
arguments may be group keys or aggregates:

```sql
SELECT dept, SUM(sal),
    RANK() OVER (ORDER BY SUM(sal) DESC) AS payroll_rank,
    SUM(SUM(sal)) OVER (ORDER BY dept)   AS running_payroll
FROM emp GROUP BY dept
HAVING COUNT(*) > 1
ORDER BY payroll_rank
```
*(verified in `sql/window_group_test.go`)*

A column that is neither grouped nor aggregated inside a window's
expressions gets the classic must-appear-in-GROUP-BY error, and an
aggregate cannot consume a window result (`SUM(RANK() OVER ())`
errors), both as in Postgres. Frames, `EXCLUDE`, and the value family
all work over the grouped rows; `EXPLAIN` shows the `WindowAgg` above
the `HashAggregate`.

Aggregate windows also take `DISTINCT` — a bytdb extension (Postgres
rejects it; DuckDB agrees with bytdb) — deduplicating within each
row's frame:

```sql
SELECT id, COUNT(DISTINCT city) OVER (ORDER BY id) AS cities_so_far FROM users
```
*(verified in `sql/window_group_test.go`)*

### Pattern matching and ranges

```sql
WHERE title LIKE '%grace%'            -- case-sensitive; % any run, _ one char
WHERE title ILIKE '%grace%'           -- case-insensitive
WHERE title LIKE 'Path\_to/glory'     -- backslash escapes % and _
WHERE title NOT ILIKE '%draft%'       -- three-valued: NULL rows never appear
WHERE title ILIKE '%' || $1 || '%'    -- pattern is an expression; params compose
WHERE x BETWEEN 10 AND 20
WHERE x NOT BETWEEN 10 AND 20
WHERE x BETWEEN SYMMETRIC 20 AND 10   -- bounds in either order
```
*(verified in `sql/like_array_test.go` and `sql/between_test.go`)*

- `LIKE`/`ILIKE` share the regex machinery (`~ !~ ~* !~*` also work, and
  as in Postgres `.` matches a newline in them). `ESCAPE` takes any one
  character, or `''` for none, and rewrites the pattern through
  `like_escape` as Postgres does; `LIKE` on a non-text column errors
  rather than coercing.
- `BETWEEN` has no AST node of its own — it desugars at parse into the plain
  comparisons (`x >= a AND x <= b`), so parameter binding, `EXPLAIN`, index
  pushdown, and CHECK constraints all see shapes they already handle.

### jsonb operators

The everyday operator family over `JSONB` columns
*(verified in `sql/jsonb_ops_test.go`)*:

```sql
SELECT body -> 'name'                    -- jsonb ("ana", quotes kept)
SELECT body ->> 'name'                   -- text  (ana)
SELECT body -> 'tags' ->> -1             -- array index; negative counts from the end
SELECT body #> '{addr,geo,lat}'          -- path extraction (#>> for text)
SELECT * FROM docs WHERE body @> '{"addr": {"city": "Austin"}}'  -- containment
SELECT * FROM docs WHERE body <@ '{"name":"bo","tags":[],"extra":true}'
SELECT * FROM docs WHERE body ? 'addr'   -- key exists (?| any, ?& all)
UPDATE docs SET body = body || '{"seen": true}' WHERE id = 2      -- merge (right wins)
SELECT body - 'addr' - 'n'               -- delete key; body - -1 deletes by index
SELECT '{"b":1,"a":2}'::jsonb            -- prints {"a": 2, "b": 1}, as Postgres does
```

- Accessors return NULL on any miss (absent key, out-of-range index, wrong
  container kind) while deletion from the wrong kind is an error — Postgres's
  split exactly.
- Documents canonicalize on write (compact, keys sorted), so `=` is document
  equality and a jsonb column works in GROUP BY and DISTINCT. Numbers compare
  by value, as in Postgres: `'1.0'::jsonb = '1'::jsonb` and
  `'{"a":1e3}'::jsonb = '{"a":1000}'::jsonb` are true, and a jsonb primary
  key or unique constraint refuses the second of them, while each row keeps
  the spelling it was written with (N-099).
- Output is Postgres's jsonb text, not the stored form: a space after `:`
  and `,`, keys by length then bytes, numbers as numeric prints them
  (`{"bb":1,"a":1e3}` prints `{"a": 1000, "bb": 1}`). That holds on the wire
  (text and binary), through `::text` and `->>`, and into text columns. The
  Go API returns the stored text as a `bytdb.JSONB`; `bytdb.FormatJSONB`
  gives the printed one.
- A malformed document literal fails before any row is read
  (`invalid input syntax for type json`); shared spellings keep their old
  meaning when nothing is jsonb (`'a' || 'b'` is still `ab`, `7 - 2` still `5`).
- Not (yet) present: `jsonb_set`/`jsonb_build_*`, jsonpath (`@?`, `@@`), `#-`,
  and jsonb indexing — see [Gotchas](gotchas.md).

### text[] arrays

```sql
CREATE TABLE sermons (id INT PRIMARY KEY, title TEXT, refs TEXT[], categories TEXT[]);
INSERT INTO sermons VALUES (1, 'On Grace', '{ "John 3:16" , "Rom 5"}', '{grace,love}');
SELECT id FROM sermons WHERE categories = '{grace, love}';  -- both sides canonicalize
SELECT id FROM sermons WHERE 'hope' = ANY(categories);
SELECT array_to_string(refs, ', ');                         -- 2-arg skips NULLs
SELECT array_to_string(refs, ', ', 'n/a');                  -- 3-arg renders them
SELECT array_length(categories, 1);                         -- NULL for empty, as in PG
UPDATE sermons SET categories = categories || 'hope'::text;  -- append: {grace,love,hope}
SELECT title || categories FROM sermons;                     -- prepend a text value
SELECT categories || '{faith}' || ARRAY['joy'] FROM sermons; -- concatenate arrays
UPDATE sermons SET categories = array_append(categories, 'hope');   -- 'hope' is an element here
UPDATE sermons SET categories = array_remove(categories, 'love');   -- every match goes
SELECT array_position(categories, 'love'), cardinality(categories) FROM sermons;
```
*(verified in `sql/like_array_test.go`, `textarray_test.go`,
`arrayconcat_test.go`, `arrayfuncs_test.go`, `pgwire/textarray_test.go`)*

One-dimensional, text elements only, riding canonical Postgres array-literal
text (OID 1009 in both wire formats). `||` with an array on either side is
Postgres's array operator: array `||` array concatenates, array `||` element
appends and element `||` array prepends, and a NULL array yields
the other side (`NULL || '{a}'` is `{a}`). As in Postgres, an untyped literal
beside an array is read as an array, so append a bare string with a cast:
`tags || 'c'` is a malformed array literal (22P02), `tags || 'c'::text` is
`{…,c}`, and `tags || 1` has no operator (42883). No other array operators
(`@>`, `&&`) or subscripting yet; `unnest` expands an array into rows (see
set-returning functions below).

Arrays order as Postgres's `array_cmp` does (N-139): element by element,
a NULL element after every value, and an array that is a prefix of another
first, so `{a}` < `{a,b}` < `{"a b"}` < `{b}` < `{NULL}`. That holds for
`<`, `<=`, `>`, `>=`, `BETWEEN`, every `ORDER BY` (top level, `DISTINCT`,
set operations, grouped, window and inside an aggregate), `min`/`max` and
`greatest`/`least`. An index on a `text[]` column serves equality only: its
stored order is the literal's text, so ordering by the column always sorts.

The functions behind `||` are there too (N-090): `array_cat(a, b)`,
`array_append(a, x)` and `array_prepend(x, a)`, with the same results and
NULL rules — except that an untyped argument in an element position is an
element, as in Postgres: `array_append(tags, 'c')` is `{…,c}` and
`array_append(tags, NULL)` appends a NULL. `array_remove(a, x)` drops every
element equal to `x`, `array_position(a, x [, start])` is the first
match's 1-based position at or after `start` (or NULL), and both treat NULL
as equal to NULL, so `array_remove(a, NULL)` drops the NULLs.
`cardinality(a)` counts the elements, NULLs included (0 for `{}`, where
`array_length(a, 1)` is NULL). Over an `ARRAY[...]` of numbers, dates or
intervals the comparison is the element type's: `array_remove(ARRAY[1.50,
2], 1.5)` is `{2}`.

### Expressions

- Comparisons `= != <> < <= > >=`, `IS [NOT] NULL`, `IS [NOT] TRUE |
  FALSE | UNKNOWN`, `IS [NOT] DISTINCT FROM`, regex `~ !~ ~* !~*`; row
  comparisons `(a, b) = (1, 2)`, `<>`, and `(a, b) [NOT] IN ((1, 2), ...)`
- Three-valued `AND` / `OR` / `NOT`; arithmetic `+ - * / %`; string `||`
  (array `||` when an operand is an array, see text[] arrays above);
  bitwise `& | # ~ << >>` on integers and bit strings
- `CASE WHEN`, `IN` / `NOT IN` (including `IN (SELECT ...)`), `BETWEEN`,
  `op ANY(...)` / `op ALL(...)` with `ARRAY[...]`, subqueries, or `'{...}'`
  literals
- `::` casts and `CAST(x AS t)` (int family, text family, bool,
  float, numeric, money, timestamp/date, interval, uuid, jsonb, reg* types;
  `character varying`, `char varying`, `double precision`, `timestamp
  with time zone` and modifiers such as `varchar(10)` parse, the
  modifiers unapplied except `numeric(p, s)`, which rounds and
  range-checks as in Postgres, interval's fields and precision, which
  truncate and round, and bit's length; `float(p)` is `float4` for p up
  to 24 and `float8` to 53, other p refused, as in Postgres), and typed
  literals `date '…'`, `timestamp '…'`, `uuid '…'`, `int4 '5'`,
  `double precision '1.5'`, `name '…'`, `regclass '…'`, `interval '…'`
  with an optional field (`interval '90' minute`), with a modifier on the
  types that take one (`timestamp(3) '…'`, `timestamp(3) without time
  zone '…'`, `varchar(2) '…'`, `character varying(2) '…'`, `char(1)
  '…'`, `numeric(10, 2) '…'`, `float(24) '…'`, `bit(3) '…'`), each the
  cast of its string. A bare `bit '101'` keeps the string's length, as
  in Postgres (the constant `B'101'`, where the cast `'101'::bit` is
  `bit(1)`). The names are the type names of the cast list above (the
  int widths, `dec`, `float`, `char`, `character`, `bpchar`, `name`,
  `bit`, `varbit`, `oid` and the reg* types beside the earlier ones);
  `time '…'` is not one (bytdb has no time-of-day type).
- Function-style casts, as in Postgres: a one-argument call named after a
  type is a cast to it, and its column takes the call's name:
  `date(created_at)`, `int8(x)`, `text(true)`, `"numeric"(5)` (a type
  whose name is a keyword is quoted), `pg_catalog.int4('7')`. The name
  must be the type's `pg_type` name, so `integer(5)` is no cast, as in
  Postgres.
- String constants: `'…'`, `E'…'`, dollar quotes `$$…$$` / `$tag$…$tag$`,
  Unicode escapes `U&'d\0061t'` (`\XXXX`, `\+XXXXXX`, surrogate pairs, and
  `UESCAPE '!'` for another escape character; `U&"…"` for identifiers),
  and constants continued across a newline (`'foo'` newline `'bar'`);
  unquoted identifiers may be non-ASCII; an empty select list (`SELECT FROM
  t WHERE …`, `SELECT;`) is a zero-column query that yields its rows, sent
  over the wire as Postgres sends it; `public.t.col` names a column
- Correlated scalar subqueries, `EXISTS`, `ARRAY(SELECT ...)`:

```sql
DELETE FROM t WHERE EXISTS (SELECT 1 FROM dead WHERE dead.t_id = t.id)
```

  In an aggregate query's select list, `HAVING` or `ORDER BY`, a
  subquery reads the grouped columns, those named by themselves in
  `GROUP BY` or depending on a grouped primary key (a per-group lookup:
  `SELECT x, (SELECT count(*) FROM u WHERE u.x = t.x) FROM t GROUP BY x`).
  Any other column of the aggregate query is Postgres's 42803,
  `subquery uses ungrouped column "t.n" from outer query`.

  A derived table inside a subquery may read the enclosing query's row
  too: `SELECT x, (SELECT count(*) FROM (SELECT u.n FROM u WHERE u.x = t.x) s)
  FROM t` runs the derived table once per row of `t`. One that reads no
  outer column still runs once per statement.

  An aggregate in a subquery may read the enclosing query's columns
  beside its own: in `SELECT k, (SELECT sum(u.y * t.k) FROM u) FROM t` the
  sum is the subquery's and `t.k` a constant for each run of it.

  An aggregate that reads **only** the enclosing query's columns belongs
  to the enclosing query, as Postgres decides it (the innermost query
  level among the columns it reads). It is computed per group of that
  query, and the subquery reads the result as a constant, wherever in
  the subquery it sits: its select list, `WHERE`, `FILTER`, `GROUP BY`,
  `HAVING`, `ORDER BY`, another aggregate's argument, a derived table in
  its `FROM` (nested ones too), a `FROM` function's argument or a
  `LATERAL` body. It makes an ungrouped query an aggregate query, so its
  other columns must then be grouped:

```sql
SELECT x, (SELECT sum(t.n)) FROM t GROUP BY x                       -- per x
SELECT (SELECT sum(t.n)) FROM t                                      -- one row
SELECT x, (SELECT count(*) FROM u WHERE u.y < avg(t.n)) FROM t GROUP BY x
SELECT x, (SELECT s FROM (SELECT sum(t.n) s) d) FROM t GROUP BY x   -- per x
```

  A subquery inside the call's argument, `FILTER` or `ORDER BY` counts
  too: the columns it reads decide the call's level, each by how far out
  of the call it reaches. `sum(t.n + (SELECT t.k))` written in a subquery
  over `t` is `t`'s aggregate; `sum(t.n + (SELECT u.y))` in a subquery
  `FROM u` is that subquery's own, with `t.n` a constant per run.

  Calls of different levels may hold one another. In `SELECT x, (SELECT
  (SELECT sum(u.y + max(t.n))) FROM u) FROM t GROUP BY x`, `max` is
  computed per group of `t`, and `sum` is the middle query's, over the
  rows of `u`, with `max`'s result a constant in it.

  Where the enclosing query may not aggregate, the call is refused with
  Postgres's 42803: its `WHERE`, `GROUP BY`, `JOIN` conditions or `FROM`
  items, inside one of its own aggregates (`sum((SELECT sum(t.n)))`), and
  under `UPDATE`, `DELETE`, `RETURNING` or `ON CONFLICT DO UPDATE`.
  *(verified in `sql/outer_agg_test.go` and
  `sql/difftest/corpus/9zb_outer_level_aggregates.sql` against Postgres
  17)*

  A name that no scope has, or that is ambiguous where it resolves, fails
  when the statement starts (42703, 42702; 42P01 for an unknown qualifier),
  whatever the data, as Postgres refuses it at analysis. That covers every
  clause of every statement, `Prepare`/`Describe` and `EXPLAIN`: a typo in
  `UPDATE t SET y = nosuch` or `SELECT CASE WHEN nosuch = 1 THEN 1 END FROM t`
  fails on an empty table too, as does one in a branch not taken
  (`coalesce(1, nosuch)`), in a subquery no row reaches, or in a statement
  with no `FROM` (N-113, N-184). One exception: while a system catalog
  (`pg_catalog`, `information_schema`) is in scope, a name in an expression
  is resolved only when it runs. Client tools send catalog queries whose
  unused branches name catalog columns bytdb lacks, and checking those
  eagerly would make the whole query fail.
  *(verified in `sql/n184_test.go`, `sql/subquery_names_test.go` and
  `sql/difftest/corpus/9v_subquery_name_errors.sql` and
  `9zf_expression_name_errors.sql` against Postgres 17)*

- Scalar functions: `coalesce`, `nullif`, `greatest`, `least`, `lower`,
  `upper`, `length` (text or bytea), `array_to_string`, `array_length`,
  `array_cat`, `array_append`, `array_prepend`, `array_remove`,
  `array_position`, `cardinality`, `gen_random_uuid`, the clock functions, plus the Postgres introspection
  functions ORMs call (`format_type`, `pg_get_indexdef`,
  `pg_table_is_visible`, ...), and the library (deep-look D-53):
  - math: `abs round trunc ceil ceiling floor sign mod power pow sqrt cbrt
    exp ln log log10 pi random` (`round`/`trunc` take an optional number
    of places and round half away from zero, numeric's rule), and
    numeric's `scale min_scale trim_scale`. `abs round trunc ceil floor
    sign mod` are exact over numeric arguments and return numeric. `sqrt
    exp ln log log10 power` have numeric versions, as in Postgres. A
    numeric argument with no float one gets the numeric version, and
    two-argument `log` always does. Results have Postgres's digits and
    scale (`sqrt(16.0)` is `4.000000000000000`, `log(2, 8)`
    `3.0000000000000000`), checked against Postgres 16 on 14,683 calls
    including near-ties and 1000-digit results, because its series are
    ported step for step (`decimal/math.go`). Integer and untyped
    arguments get the double precision version (`sqrt(2)`), as do
    `cbrt` and every call with a float argument. Domain errors are
    Postgres's: 2201F for square root and power, 2201E for logarithms.
    The `^` operator is `power` with Postgres's precedence (tighter than
    `*`, looser than unary minus, left-associative: `2 ^ 3 ^ 2` is 64,
    `-2 ^ 2` is 4) and the same versions, so `2.5 ^ 2` is numeric
    `6.2500000000000000` and `2 ^ 3` is double precision `8`;
  - text: `substring`/`substr` (and `SUBSTRING(s FROM a FOR n)`), `left
    right`, `trim`/`btrim`/`ltrim`/`rtrim` (and `TRIM([BOTH|LEADING|
    TRAILING] [chars] FROM s)`), `replace strpos` (and `POSITION(a IN b)`),
    `split_part repeat reverse lpad rpad initcap starts_with md5 ascii chr
    octet_length bit_length concat concat_ws`, and `overlay(s PLACING r
    FROM n [FOR m])` (or `overlay(s, r, n[, m])`) over text, bit strings
    and bytea (`'\x0203'::bytea` reads bytea text input);
  - `encode(bytea, format)` and `decode(text, format)` with `hex`,
    `base64` (wrapped at 76 characters, as Postgres writes it) and
    `escape`, and `to_hex(integer)`/`to_hex(bigint)`;
  - `format(fmt, args...)` with Postgres's specifiers (`%s`, `%I` quoted
    as an identifier, `%L` as a literal, `%%`), `n$` positions, the `-`
    flag and literal or `*`/`*n$` widths, and `quote_ident`,
    `quote_literal` and `quote_nullable`. Arguments render as their
    type's output (`format('%s', true)` is `t`, a money value `$1.50`);
    concat renders money the same way;
  - regular expressions: `regexp_like`, `regexp_match` (a `text[]` of the
    groups), `regexp_replace` (with `\1`..`\9` and `\&`, the flags form
    and the `start [, N]` form), `regexp_split_to_array`, `regexp_count`,
    `regexp_instr` and `regexp_substr`, with Postgres's flags (`i c g n m
    s p w q x`), character positions, and its rules for successive and
    empty matches (`regexp_replace('baaac', 'a*', 'X', 'g')` is
    `XbXXcX`); `regexp_match`, `regexp_replace` and
    `regexp_split_to_array` on citext ignore case, as the extension's do.
    Patterns are RE2 syntax, which takes most ARE patterns but not
    backreferences or lookaround (2201B), nor basic syntax (`b`, 0A000).
    An all-greedy pattern matches leftmost-longest, as in Postgres
    (`regexp_match('ab', 'a|ab')` is `{ab}`); with a non-greedy
    quantifier the preference is RE2's (Perl's). `regexp_matches` and
    `regexp_split_to_table` are set-returning functions (below);
  - date/time: `EXTRACT(field FROM x)` over a timestamp, date or
    interval, numeric as in Postgres 14+ (`decimal.Decimal` to a Go
    caller; `extract(second …)` keeps six decimals, and a date follows
    Postgres's date rules: whole numbers, time-of-day units refused),
    and `date_part`, its float8 form (`float64`); `date_trunc`
    (timestamps and intervals), `to_char` (Postgres's whole template
    table: upper- and lowercase patterns, the FM/TM prefixes and TH
    suffix, ISO weeks and years, `J`, `CC`, `RM`, `FF1`..`FF6`; `TZ`
    prints `UTC` for a `timestamptz` and nothing for a `timestamp`),
    `to_timestamp(seconds)`, `make_date`, `x AT TIME ZONE z` (a
    `timestamptz` gives its wall time in z, as a `timestamp`; a
    `timestamp`, read as wall time in z, gives the instant, as a
    `timestamptz` (N-124); z is resolved as
    Postgres does: its abbreviations first, `'CET'` a fixed +01 all year
    and `'MSK'` read in Moscow's history, then an IANA name, then a POSIX
    string such as `'UTC+3'` or `'EST5EDT,M3.2.0,M11.1.0'`, whose offsets
    count west), `age(t1[, t2])`,
    `justify_days`, `justify_hours`, `justify_interval`,
    `make_interval(years, months, weeks, days, hours, mins, secs)` (named
    arguments too: `make_interval(days => 7)`), `isfinite`;
  - jsonb: `jsonb_typeof`, `jsonb_array_length`;
  - money: `cash_words`.

  An unknown function, or one given arguments of types it does not take
  (`upper(1)`), is refused when the statement is prepared — SQLSTATE 42883,
  as in Postgres — not at the first row that evaluates it.
- Set-returning functions (N-077): `generate_series(start, stop [, step])`
  over integers (bigint), numerics (numeric, keeping numeric addition's
  scale: `generate_series(1, 3, 0.5)` is `1, 1.5, 2.0, 2.5, 3.0`) and
  timestamps with an interval step (a date bound reads as a timestamp, as
  Postgres reads it as timestamptz); `unnest(text[])`;
  `regexp_matches(s, p [, flags])`, one `text[]` row per match (every match
  under `g`); and `regexp_split_to_table(s, p [, flags])`, with their citext
  versions. A NULL argument gives no rows.
  - In `FROM`, a call is a table: `FROM generate_series(1, 3) AS g(n)`,
    `WITH ORDINALITY` (a trailing bigint row number), `unnest(a, b)` (one
    column per array, the shorter padded with NULLs), and a scalar function
    as a one-row table (`FROM lower('X')`). Column names follow Postgres:
    the column alias, else the table alias, else the function's name. The
    arguments may read an enclosing query's row, so a correlated subquery
    re-runs the function per outer row; they may also read the items to
    their left in the same `FROM` (Postgres's implicit `LATERAL`:
    `FROM t, unnest(t.tags) u`, `t LEFT JOIN generate_series(1, t.n) g ON
    true`), directly or from a subquery in the argument
    (`generate_series(1, (SELECT count(*) FROM u WHERE u.x = t.x))`), and
    the function then runs once per combined row of them. A
    function that is the first `FROM` item streams its rows; one joined
    later is held, under the result row cap, unless it is lateral.
  - In a select list (and `ORDER BY`), Postgres 10+'s lock-step rule: one
    output row per step of all the set functions together, a function that
    has run out giving NULL, and an input row whose sets are all empty
    giving none (`SELECT generate_series(1, 3), generate_series(1, 2)` is
    `(1,1) (2,2) (3,NULL)`). `ORDER BY`, `DISTINCT`, `OFFSET` and `LIMIT`
    apply to the expanded rows. In an aggregate or window query the rows
    expand after grouping, `HAVING` and the windows (`SELECT x,
    generate_series(1, count(*)) … GROUP BY x`, `SELECT
    unnest(array_agg(x)) …`), so a window sees the unexpanded rows (N-083).
    `EXPLAIN` shows `ProjectSet` and `Function Scan` nodes.
  - In `GROUP BY`, each input row expands before it is grouped: `SELECT
    generate_series(1, n) g, count(*) FROM t GROUP BY g` counts the
    expanded rows per `g`, and a select item that is the `GROUP BY`
    expression reads the group's value rather than expanding again (N-083).
  - Nested in another set function's arguments, Postgres's stacked
    `ProjectSet`: the inner calls step first and each of their rows runs
    the outer ones (`SELECT generate_series(1, generate_series(1, 3))` is
    `1, 1, 2, 1, 2, 3`); calls at one nesting depth step in lock-step
    wherever they sit in the list (N-083).
  - In a window's `PARTITION BY` or `ORDER BY`, the rows expand before the
    windows run, a `ProjectSet` below the `WindowAgg` as in Postgres, so
    every window of the query sees the expanded rows: `SELECT count(*) OVER
    (PARTITION BY generate_series(1, 2)) FROM t` is 8 rows of 4 over a
    4-row `t`. A select item, or a part of one, that is the same
    expression as a whole window-definition expression reads that value
    rather than expanding again, as Postgres's planner matches it:
    `generate_series(1, 2)` and `generate_series(1, 2) + 1` beside
    `PARTITION BY generate_series(1, 2)` keep the 8 rows, while beside
    `PARTITION BY generate_series(1, 2) + x` the item is a set function of
    its own and doubles them. In an aggregate query the groups `HAVING`
    kept expand, between the aggregation and the windows (N-101).
  - Refused as in Postgres (0A000): set functions in `WHERE`, `ON`,
    `HAVING`, `VALUES`, `UPDATE … SET`, a window frame offset, inside
    `CASE`, `COALESCE`, an aggregate or a window call's arguments (with
    Postgres's hint to move them into a `LATERAL FROM` item), and nested
    in a `FROM` function's arguments.
  *(verified in `sql/srf_test.go` and `sql/difftest/corpus/90_srf.sql`,
  `9b_lateral.sql`, `9e_srf_grouped_nested.sql` and
  `9f_srf_window_definition.sql` against Postgres 17)*
- `UNION`, `INTERSECT`, `EXCEPT` (each with `ALL`), with `INTERSECT`
  binding tighter and parenthesized operands keeping their own `ORDER BY` /
  `LIMIT`; `VALUES (…), (…)` as a query and as a derived table
  (`FROM (VALUES …) AS v(a, b)`); `SELECT` without `FROM` (`SELECT 1`).
  The arms resolve to a common column type as Postgres's do: integer →
  numeric → double precision, date → timestamp, bit → bit varying, and a
  text or NULL arm takes the others' type (`SELECT 1 UNION SELECT 2.5` is
  numeric, `VALUES ('5'), (1)` is two integers). Arms with no common type
  (`SELECT true UNION SELECT 1`) are refused with SQLSTATE 42804. Unlike
  Postgres, a real text column is read like an untyped literal: it parses
  as the other arms' type instead of being refused.
- `*` anywhere in the select list, beside other items: `SELECT *, count(*)
  OVER () AS total FROM t LIMIT 10` expands the star over every `FROM`
  table in place, as `t.*` expands over one.
- `ORDER BY … NULLS FIRST | LAST`; `GROUP BY` an output alias; `LIMIT ALL`,
  `OFFSET n ROWS`, `FETCH FIRST | NEXT n ROWS ONLY`
- `SELECT … FOR UPDATE | SHARE [OF t] [NOWAIT | SKIP LOCKED]`: in the default
  mode writes already serialize, so it changes nothing; under concurrent
  writes, inside a transaction block, it makes the block SERIALIZABLE from
  that point, so a concurrent writer of the rows it read fails one side with
  40001 rather than letting both proceed on stale data. NOWAIT and SKIP
  LOCKED change nothing: no row is ever locked. A query with an aggregate,
  `GROUP BY`, `HAVING`, `DISTINCT`, a set operation, a window function or a
  set-returning select item refuses the clause (0A000), on itself or on a
  derived table, `LATERAL` subquery or view it reaches, as in Postgres
- `INSERT ... SELECT` (or a parenthesized query): the query runs inside the
  insert's transaction, so it reads the starting state, never the rows being
  inserted; without a column list, rows shorter than the table fill its
  first columns and the rest take their defaults, as in Postgres. `ON
  CONFLICT` and `RETURNING` apply as for `VALUES`
- `UPDATE t [AS x] SET ... FROM other ... WHERE ...` and `DELETE FROM t [AS
  x] USING other ... WHERE ...`: the target joined with the other tables
  under WHERE; a target row matching several rows is updated once, from the
  first match. `RETURNING` reads the target's columns and the other
  tables' (`RETURNING *` lists the target's, then each other table's), as
  in Postgres. A function there may read the items to its left, not the
  target (`FROM u, generate_series(1, u.n) g`). `SET col = DEFAULT`
  (also in `ON CONFLICT DO UPDATE`) assigns the column's default
- Expression values in `INSERT ... VALUES` — evaluated per row, so
  `VALUES (nextval('s'), 'by'||'tdb', (SELECT max(id) FROM t))` all work;
  aggregates, window calls, and column references are rejected, as in
  Postgres *(verified in `sql/insert_expr_test.go`)*

### Parameters

`$1`-style placeholders anywhere a literal may appear — WHERE/ON/HAVING,
INSERT values, UPDATE SET, and LIMIT/OFFSET:

```go
db.Exec(`INSERT INTO users VALUES ($1, $2, $3)`, 1, "ada", 36)
db.Exec(`SELECT name FROM users ORDER BY name LIMIT $1 OFFSET $2`, 10, 20)
stmt, _ := db.Prepare(`SELECT name FROM users WHERE id = $1`) // parse once
res, _ := stmt.Exec(int64(1))                                  // execute many
```

`LIMIT NULL` / `OFFSET NULL` are Postgres's no-ops; bound counts face the
same rules as literals (non-negative integers), and `Describe` types them as
int8 so wire drivers encode correctly.
*(verified in `sql/limit_param_test.go`)*

A Go argument's kind is its type: an `int64` is a bigint, a string or a
`time.Time` an untyped literal that takes its type from its context (a date
next to a date column, a timestamp in `extract(epoch from $1)`). To bind a
value whose kind can't say what it is, wrap it in `sql.TypedArg{Val, Type}`:
`TypedArg{Val: days, Type: bytdb.TDate}` is a date, so `select $1` is a date
column and `$1 + 1` the next day. `Stmt.DescribeParams(types)` describes a
statement under declared parameter types the same way. Text-form types
(text, jsonb, money, text[]) don't fix the type; their values stay
adapting literals, which is more lenient than Postgres. The wire server
binds every parameter with its type (the client's declaration at Parse,
else what Describe inferred), so a bound timestamp works as a function
argument, `select $1` returns the declared type, and a timestamp sent for a
date column is stored as its day (N-078).
*(verified in `sql/typed_arg_test.go`, `pgwire/typed_param_test.go`)*

## Transactions

Postgres block semantics via a `Session` (`sql/session.go`):

```sql
BEGIN;
UPDATE accounts SET bal = bal - 100 WHERE id = 1;
SAVEPOINT s1;                -- O(1) copy-on-write snapshot
UPDATE accounts SET bal = bal + 100 WHERE id = 99999;  -- fails: no such row? block enters failed state
ROLLBACK TO s1;              -- recover instead of losing everything
UPDATE accounts SET bal = bal + 100 WHERE id = 2;
COMMIT;
```

- A failed block refuses everything but `ROLLBACK` (SQLSTATE 25P02); `COMMIT`
  of a failed block performs — and reports — `ROLLBACK`, as in Postgres.
- `SAVEPOINT` / `ROLLBACK TO` / `RELEASE`, with Postgres name-shadowing rules.
- Isolation levels are honored where they can matter: under
  `WithConcurrentWrites`, `BEGIN ISOLATION LEVEL SERIALIZABLE` (or `SET
  TRANSACTION` before the block's first query) opts the block up from snapshot
  isolation to full serializability; every other combination already gets at
  least the level asked for. `READ ONLY` is honored. See
  [Concurrency & Isolation](concurrency.md).
- Every bare statement is atomic — a multi-row `INSERT` that fails on row 900
  leaves nothing behind.

## TRUNCATE, VACUUM, SET, SHOW

```sql
TRUNCATE TABLE t;
TRUNCATE t1, t2;
TRUNCATE users RESTART IDENTITY;   -- reset identity counters (CONTINUE is the default)
TRUNCATE parent, child;            -- FK-aware: a referenced table truncates only
                                   -- together with every table referencing it,
                                   -- else 0A000 with a HINT naming the missing tables

VACUUM;                            -- compact the storage log now (Engine.Compact)
VACUUM (FULL, ANALYZE) users;      -- options parse and are ignored; any named
                                   -- table compacts the whole file
VACUUM VERBOSE;                    -- INFO: compacted the storage log:
                                   --   1048576 bytes before, 262144 after (786432 reclaimed)
VACUUM (VERIFY) events;            -- bytdb: re-check every CHECK on stored rows (no
                                   -- compaction); one notice per violating row

SET search_path TO public, other;  -- SESSION/LOCAL both scope to session
SET time zone 'UTC';
SET statement_timeout = '5s';      -- bounds every statement (57014 on expiry)
SET app.user_id = '5';             -- dotted custom parameter: current_setting reads it
SET NAMES 'UTF8';  SET ROLE admin;  SET SESSION AUTHORIZATION 'alice';  -- remembered
SET TRANSACTION ISOLATION LEVEL SERIALIZABLE, READ ONLY;  -- inside a block
SET default_transaction_read_only = on;  -- blocks begin READ ONLY; autocommit writes refused
RESET search_path;  RESET ALL;
SHOW server_version;               -- 17.0 (bytdb)
SHOW server_version_num;           -- 170000
SHOW ALL;
DISCARD ALL;                       -- a pool's reset: SET state, prepared statements,
                                   -- advisory locks, lastval/currval
DEALLOCATE ps1;  DEALLOCATE ALL;   -- protocol-level prepared statements, by name
```

TRUNCATE is transactional (it can roll back). VACUUM is not: like Postgres it
refuses to run inside a transaction block (25001). bytdb keeps one log file,
so there is no per-table vacuum — a table list is only validated (views and
sequences draw Postgres's "skipping" warning, unknown names 42P01). VERBOSE
(or `(VERBOSE true)`) is the one option that does something: it reports the
log's size before and after as an INFO notice, in place of Postgres's
per-table page counts. `(VERIFY)` is bytdb's own option: it compacts
nothing and instead re-evaluates every CHECK constraint of the named tables
(all tables when none are named) against every stored row, listing each
violating row's key as a notice (up to 100, then the total). Writes enforce
checks, so it only finds rows admitted while a check could not be: before
bytdb's typed bind pass, a CHECK comparing a `date` or `timestamp` column
with a literal (`CHECK (day >= '2000-01-01')`) was never violated. Run it
once after upgrading a database written by an older bytdb; embedders can
call `DB.VerifyChecks` for the same report as data.
To judge whether a VACUUM is worth running at all,
compare `Stats().LogBytes` with `LogBaseBytes` (see Monitoring memory in the
README). On a replicated database each VACUUM rolls the replication
generation, re-shipping the compacted file. `SET`/`SHOW` overlay session
values on Postgres-shaped defaults; an unknown, never-set parameter gets
Postgres's `unrecognized configuration parameter` error (42704). The
parameters with semantics are `statement_timeout`, `search_path`, `time
zone`, the isolation pair (`transaction_isolation`,
`default_transaction_isolation`) and the read-only pair
(`transaction_read_only`, `default_transaction_read_only`); everything else
is remembered for `SHOW` and `current_setting` and otherwise ignored. A wire
connection's startup parameters (`application_name`, a driver's `DateStyle`,
...) apply as `SET` does, and an invalid one fails the connection, as in
Postgres. The defaults describe bytdb as it is: `lc_collate` is `C` (text
compares bytewise), `is_superuser` is `on` (there are no roles),
`lock_timeout` and `idle_in_transaction_session_timeout` are `0`.

`SET TRANSACTION READ WRITE` cannot make a `READ ONLY` block writable (25006):
the block began without the writer lock. Begin it `READ WRITE` instead.

## Session functions and advisory locks

The functions tools call on connect and around migrations:

| Function | Result |
|---|---|
| `current_user`, `session_user`, `user`, `current_role`, `current_catalog` | `bytdb` (no roles); bare or with `()` |
| `current_schema` / `current_schema()`, `current_schemas(bool)` | `public` / `{public}` (`{pg_catalog,public}` with true) |
| `pg_backend_pid()` | the connection's pid (the BackendKeyData pid, the one in `pg_stat_activity`) |
| `current_setting(name [, missing_ok])` | what `SHOW` reports; with missing_ok, NULL for an unknown name |
| `set_config(name, value, is_local)` | `SET name = value` (is_local scopes to the session, like `SET LOCAL`) |
| `txid_current()`, `pg_current_xact_id()` | an id stable within a block, fresh per autocommit statement; unique within the process, not durable |
| `to_regclass(text)`, `to_regtype`, `to_regnamespace`, `to_regrole`, `to_regproc`, `to_regprocedure`, `to_regoper`, `to_regoperator` | the type's text input (`'…'::regclass` etc.), but NULL for a name that names nothing or does not split; a type-name syntax error still raises, as in Postgres |
| `pg_get_serial_sequence(table, column)` | `public.t_id_seq` for a serial or identity column, else NULL |
| `has_table_privilege(...)` and the schema/database/sequence/column forms | true (no roles) |
| `quote_ident(text)`, `pg_typeof(x)`, `pg_is_in_recovery()` | as in Postgres (`pg_typeof` names bytdb's types: `bigint`, `double precision`, ...) |

`setval` accepts an identity column's implied sequence name, which is what
`pg_get_serial_sequence` and `information_schema.columns.column_default`
report and what pg_dump writes (`SELECT pg_catalog.setval('public.t_id_seq',
42, true)`): it moves the column's counter so the next insert draws 43.

**Advisory locks.** `pg_advisory_lock`, `pg_try_advisory_lock`,
`pg_advisory_unlock`, `pg_advisory_unlock_all`, and the transaction-level
`pg_advisory_xact_lock` / `pg_try_advisory_xact_lock`, each with one bigint
key or two int4 keys (separate key spaces, as in Postgres). Locks are
exclusive and reentrant: a session that locks twice unlocks twice.
Session-level locks last until unlocked or the session closes (a dropped
connection releases them); transaction-level ones until the block ends — or
the statement, in autocommit. This is what golang-migrate, goose and similar
tools take around a migration run.

- The lock table is shared by the sessions of one `DB` value — a wire
  server's connections all share one. Two `DB` values opened over the same
  engine do not see each other's locks.
- A blocked `pg_advisory_lock` waits until the lock frees, the statement
  times out (`statement_timeout`) or the client cancels; there is no deadlock
  detector, so two sessions waiting on each other's locks wait for a timeout.
- Shared locks (`pg_advisory_lock_shared` and friends) are not implemented.

## The Go APIs

Four levels, all usable in one program:

```go
// 1. database/sql: the stdlib driver, for code written against *sql.DB
//    (sqlx, ORMs, migration tools) — see The database/sql Driver page
import _ "github.com/rohanthewiz/bytdb/stdlib"
db, _ := sql.Open("bytdb", "app.bytdb")

// 2. SQL (most apps): bsql.New(engine).Exec / Prepare / Session
// 3. Engine: typed relational operations without SQL
e.CreateTable("users",
    []bytdb.Column{{Name: "id", Type: bytdb.TInt}, {Name: "name", Type: bytdb.TString}},
    "id")
e.Insert("users", int64(1), "ada")
row, found, _ := e.Get("users", int64(1))

// engine transactions: snapshot reads; one writer by default,
// optimistic concurrency under WithConcurrentWrites (see Concurrency & Isolation)
e.WriteTxn(func(tx *bytdb.Txn) error {
    tx.Insert("users", int64(2), "bob")
    return tx.Update("users", []any{int64(1)}, map[string]any{"name": "ada l."})
})

// 4. btypedb directly: ordered typed KV with TTL
kv, _ := btypedb.Open("cache.db", btypedb.StringCodec, btypedb.BytesCodec)
kv.SetTTL("session:abc", token, 30*time.Minute) // expires, survives restart
for k, v := range kv.Ascend("session:") { ... } // ordered iteration
```

btypedb also offers range deletes, savepoints, runtime custom-comparator
indexes, and tunable sync/compaction policies — see
[Architecture](architecture.md). The engine adds `Backup`/`BackupTo` and the
replication cursor — see [Replication & Backup](replication.md).

## The wire server

```sh
go run github.com/rohanthewiz/bytdb/pgwire/cmd/bytdbd@latest -db app.db -addr 127.0.0.1:5433
```

Clients on the same host should add `-socket <dir>` and connect through the
Unix-domain socket (`psql -h <dir> -p 5433`, pgx `host=<dir>`): a point read
takes about half as long as over TCP loopback (12 µs against 24 µs on an
Apple M3), since the loopback round trip is most of it. `pgwire.ListenUnix`
does the same for an embedded server.

Tested against real clients, not just protocol specs:

- **pgx v5** end-to-end, including its statement cache and simple-protocol mode
- **psql 17**: `\dt`, `\d table`, `\d+ table`, `\d sequence`, `\di`, `\dv`,
  `\dn+`, `\du`, `\l`, `\l+`, `\db+`, `\dp`, `\dx` and `\sv` run their real
  catalog queries (`sql/psql_test.go` pins them verbatim). So do the
  commands that list object kinds bytdb has none of, which print an empty
  list: `\df`, `\da`, `\dT`, `\dD`, `\do`, `\dc`, `\dL`, `\dF*`, `\dy`, `\dRs`, `\des`,
  `\dew`, `\det`, `\deu`, `\drds`, `\dl`, `\ddp`, `\dX`, `\dd`, `\dO`, `\dA*` and
  their `+` forms (`sql/testdata/psql17_catalog_lists.sql`). Their `S` and
  pattern forms (`\dfS`, `\df now`, `\doS`, `\dTS`, `\dT int*`) list the
  built-in functions, operators and types, `\dC` the casts, and `\sf now`
  prints Postgres's definition (see "Built-in functions, operators and
  casts" below)
- **psql 16 and 18**: the same commands (N-180)
- **ORM probes** sent verbatim in tests: GORM's `HasTable`
  (`information_schema.tables`), SQLAlchemy's `select pg_catalog.version()`,
  ActiveRecord/SQLAlchemy column introspection over
  `pg_attribute`/`pg_class`/`pg_type` (`pgwire/orm_test.go`)
- **Migration tools and drivers**, statements copied verbatim from their
  sources or captured from the running tool (`pgwire/orm_verbatim_test.go`):
  goose v3's version table, `pg_tables` probe and advisory session lock;
  lib/pq's startup parameters and `target_session_attrs` probes; pgx's
  `DeallocateAll`. GORM v1.31 (driver/postgres v1.6) runs AutoMigrate on new
  and existing tables, CRUD, upserts, savepoints and the Migrator API.
  golang-migrate v4.20, on both its lib/pq and pgx/v5 drivers, runs Up,
  Down, Steps, Force and Drop. For atlas v1.3, only the connect probe and
  advisory lock work: its schema inspection needs catalog tables bytdb lacks
  (`pg_depend`, `pg_enum`, row-value comparison, …).
  goose's table locker (`lock.NewPostgresTableLocker`) acquires, renews,
  releases and sweeps leases with its `now() + $n::interval` statements (N-053).
  GORM's `DropColumn` of an indexed column drops the index with it, and its
  `DropTable` of a parent before its child (`DROP TABLE … CASCADE`) drops
  the child's foreign key, as in Postgres (N-056).
- **Protocol 3.2 clients** (libpq 18, lib/pq with `max_protocol_version`):
  answered with NegotiateProtocolVersion and served as 3.0; `_pq_.` protocol
  options are reported as unrecognized
- **`database/sql`** via the pgx stdlib adapter — or, without a server at all,
  through the embedded [`bytdb/stdlib` driver](stdlib.md)

Constraints introspect through `information_schema.table_constraints`
joined to `key_column_usage`: primary keys in key order, foreign keys with
`position_in_unique_constraint`. A UNIQUE constraint reports as `UNIQUE`,
and a bare `CREATE UNIQUE INDEX` does not, as in Postgres. Unique indexes
created before bytdb told the two apart still report as constraints. NOT
NULL columns do not appear as synthetic CHECK rows.
`information_schema.columns` carries Postgres's identity family
(`identity_start` … `identity_cycle`, `generation_expression`). For bytdb's
serial-style key columns these read NULL, with `identity_cycle` `NO`, as a
Postgres serial does.

`pg_constraint` lists the same keys. Each table has one `p` row, and each
UNIQUE constraint has one `u` row, next to the `c` (CHECK) and `f` (FOREIGN KEY)
rows. `conkey` holds the constrained columns' attnums as an array literal
(`{1,2}`), so `attnum = ANY(conkey)` joins to `pg_attribute`. FK rows also
carry `confkey`, the parent's attnums. A key row's `conindid` names its
backing index. `pg_get_constraintdef` renders `PRIMARY KEY (...)` and
`UNIQUE (...)`. Unlike Postgres, a key constraint's oid is its index's oid.

Views introspect like tables: `pg_attribute` and `information_schema.columns`
list a view's output columns, and `information_schema.tables` lists the view
as `VIEW`. The columns come from describing the stored query, so listing them
never runs it. They are always nullable with no default, as in Postgres. A
view whose base table was dropped still lists in `pg_class`, with no columns.

The other catalog tables tools read: `pg_tables`, `pg_indexes` (with
`indexdef`), `pg_views` (with the stored definition), `pg_sequences`,
`pg_settings` (what `SHOW ALL` lists, from the reading session: SET values
show `source = 'session'`), `pg_description` (the built-in functions' and
operators' descriptions, below; `COMMENT ON` is accepted and ignored),
`pg_tablespace` (`pg_default` and `pg_global`; the
database reports `pg_default`), `pg_extension` (always empty: `CREATE
EXTENSION` is accepted and ignored, and what citext, pgcrypto and uuid-ossp
provide is built in), `pg_depend` (always empty), and `information_schema.schemata`, `.views`,
`.referential_constraints` (each FK with the parent key it references and
its delete rule) and `.constraint_column_usage` (for an FK, the referenced
columns). `pg_tables` lists user tables only. `information_schema.columns`
carries `numeric_precision` / `_radix` / `_scale` (bits, as Postgres reports
int2, int4, int8 and float8), `datetime_precision`, `is_identity` (`NO`: serial-style
columns report their `nextval` default instead, as a Postgres serial does)
and `is_generated`. A `VARCHAR(n)` column reads as `character varying` /
`varchar` there and as varchar with typmod n+4 in `pg_attribute`, so
`format_type` renders `character varying(20)`. `pg_class.relhasindex` is
true for every table (each has its primary key's index) and `relnatts` counts
attributes.

**Built-in functions, operators and casts.** `pg_proc`, `pg_operator` and
`pg_cast` list bytdb's built-ins the way Postgres lists its own: each row
is Postgres 17's, with its oid, signature, volatility, strictness and
description, kept where bytdb accepts that call, operator or cast and
gives it the same result type (int2, int4 and int8 count as one there,
as they do in bytdb). That is about 450 functions (aggregates and window
functions among them), 390 operators and 140 casts. So psql's `\dfS`,
`\df now`, `\doS`, `\dC` and `\sf now` answer as on Postgres for what
bytdb has: `\df` and `\do` still list nothing, as on a fresh Postgres
database, since the built-ins live in `pg_catalog`. `pg_language` lists
`internal`, `c` and `sql`, and `pg_description` the built-ins'
descriptions (`obj_description(1299, 'pg_proc')` is `current transaction
time`). `pg_get_function_arguments`, `pg_get_function_identity_arguments`
and `pg_get_function_result` give Postgres's text, defaults included, and
`pg_get_functiondef` its `CREATE OR REPLACE FUNCTION` text (an aggregate
raises `"count" is an aggregate function`, 42809). `pg_type` adds the
reg\* types and the pseudo-types the signatures use (`anyelement`,
`anyarray`, `"any"`, `record`, `void` ...), and `format_type` prints them.
Not listed: functions over types bytdb's `pg_type` does not have (`json`,
`time`, ranges), the functions behind operators (`int4pl`), which bytdb
cannot call by name, so `pg_operator.oprcode` names a function `pg_proc`
does not list, and the typmod-applying cast functions
(`numeric(numeric, integer)`), so `\dC` shows no function for the nine
casts that use one.

psql's listings of the object kinds bytdb does not have read a further set
of always-empty catalogs: `pg_conversion`, `pg_enum`, `pg_trigger`, `pg_rewrite`,
`pg_event_trigger`, the text search catalogs (`pg_ts_config`, `pg_ts_dict`,
`pg_ts_parser`, `pg_ts_template`), the foreign-data catalogs
(`pg_foreign_data_wrapper`, `pg_foreign_server`, `pg_foreign_table`,
`pg_user_mappings`), `pg_subscription`, `pg_db_role_setting`,
`pg_largeobject_metadata`, `pg_default_acl` and the operator-class catalogs
(`pg_opclass`, `pg_opfamily`, `pg_amop`, `pg_amproc`). Their oids
are Postgres's (`'pg_proc'::regclass` is 1255). `pg_class`, `pg_type`,
`pg_constraint` and a few of the empty catalogs carry Postgres's `tableoid`
system column, which psql joins `pg_description` on; it is an ordinary last
column here, so `SELECT *` over those tables shows it. `pg_type` has
`typrelid`, `typelem`, `typarray` and the domain columns, and
`pg_options_to_table`, the `*_is_visible` functions, `getdatabaseencoding`,
`pg_char_to_encoding` and `pg_encoding_to_char` (Postgres's encoding
numbering) are there for the same queries.

**regclass and the other reg\* types.** `'name'::regclass` resolves tables,
views, sequences, indexes and system tables (`'pg_class'::regclass` is
Postgres's 1259), with `"Quoted"` names keeping their case and an optional
schema. The other object-identifier types read names the same way, each
against the catalog it names: `'integer'::regtype` is 23 (pg_type's names,
SQL's type keywords such as `double precision` and
`timestamp with time zone`, a `pg_catalog.` qualifier, `text[]`; a typmod
like `varchar(10)` is read and dropped), `'public'::regnamespace` is 2200
and `'bytdb'::regrole` is 10. A string of digits is the oid itself, and
`'-'` is oid 0. `'now'::regproc` (1299), `'abs(int)'::regprocedure` and
`'+(integer,integer)'::regoperator` resolve against the built-in functions
and operators `pg_proc` and `pg_operator` list (see below); a name with
several overloads is ambiguous to `regproc`/`regoper` (`more than one
function named "abs"`, 42725), as in Postgres, and `to_regproc('abs')` is
NULL. Unknown names fail with Postgres's errors and SQLSTATEs: `type "x"
does not exist` and `role "x" does not exist` (42704), `schema "x" does
not exist` (3F000), `function "x" does not exist` and `operator does not
exist: x` (42883), `invalid name syntax` (42602).

In the other direction, a top-level reg\* select item (`oid::regclass`,
`atttypid::regtype`, a `to_reg*` call) and any `x::regtype::text` render
the object's name as Postgres's output functions do: `integer`,
`character varying`, `text[]`, `public`, the relation's name (quoted where
needed). An oid that names nothing renders as its number, and oid 0 as `-`
(`0` for regoper and regoperator). bytdb has no reg\* value types, so inside
a subquery, a view or a WHERE clause the value stays its oid. Comparisons
such as `attrelid = 't'::regclass` and `atttypid = 'integer'::regtype`
work, but an outer query reading a subquery's reg\* column sees the number.
Use `::regclass::text` there. A placeholder under a reg\* cast
(`$1::regtype`) is described to the client as untyped, so a driver can bind
either a name or an integer oid.

Errors carry Postgres SQLSTATEs (42P01 undefined_table, 23505
unique_violation, 23503 foreign_key_violation, 22P02
invalid_text_representation, 22007 invalid_datetime_format for bad date,
timestamp or interval text and 22008 for a field out of range in one
(`'2024-02-30'`), 25P02 in_failed_sql_transaction, 2BP01
dependent_objects_still_exist, 08P01 protocol_violation, ...) and
1-based statement positions, so client error handling behaves as against
Postgres. Integrity violations (class 23) also name their objects in
Postgres's ErrorResponse fields: schema (`public`), table, column (for
NOT NULL) and constraint. A driver's constraint name (pgx's
`PgError.ConstraintName`, psycopg's `diag.constraint_name`) works as it
does against Postgres. As there, a foreign key violation names the
referencing table, from either side. Their DETAIL is Postgres's sentence:
`Key (id)=(1) already exists.` for a unique violation (and `Key (a)=(x)
is duplicated.` when a unique index is built over duplicates), `Failing
row contains (2, x, null).` for NOT NULL and CHECK (values as their
type prints them, each clipped at 64 bytes with `...`), and `Key
(pid)=(99) is not present in table "p".` or `... is still referenced
from table "c".` for a foreign key. ADD CHECK over existing rows has
none, as in Postgres. jsonb values print as Postgres prints them.

TLS, SCRAM-SHA-256(-PLUS) authentication, out-of-band query cancellation,
`statement_timeout`, connection caps, and idle timeouts are covered in
[Encryption & Security](security.md).
