package sql

// N-124: timestamp without time zone is its own type (TTimestampNTZ)
// beside timestamptz (TTimestamp). The two share int64 microseconds at
// run time; these tests pin what differs (the static type, text input
// and output, AT TIME ZONE's direction, the zone fields) and that the
// kind survives the expressions the item names: min/max, the window
// value functions, CASE/COALESCE, casts. The difftest corpus
// (9y_timestamp_kinds.sql) checks the same ground against Postgres 17.

import (
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/rohanthewiz/bytdb"
)

// seedN124 creates k with one column of each kind and a date, and one
// row written with a zone in the text: the timestamp keeps the clock,
// the timestamptz the instant.
func seedN124(t *testing.T, d *DB) {
	t.Helper()
	exec(t, d, `create table k (id int primary key, g int, ts timestamp, tz timestamptz, d date)`)
	exec(t, d, `insert into k values
		(1, 1, '2024-01-01 12:00:00+05', '2024-01-01 12:00:00+05', '2024-01-01'),
		(2, 1, '2024-02-29 08:30:00.25', '2024-02-29 08:30:00.25+00', '2024-02-29'),
		(3, 2, null, null, null)`)
}

// colTypes runs q and returns its column types.
func colTypes(t *testing.T, d *DB, q string) []bytdb.ColType {
	t.Helper()
	return exec(t, d, q).Types
}

func TestN124DeclaredKinds(t *testing.T) {
	d := openDB(t)
	exec(t, d, `create table c (id int primary key, a timestamp, b timestamptz,
		c timestamp without time zone, e timestamp with time zone, f timestamp(3), g timestamp(3) with time zone)`)
	got := colTypes(t, d, `select a, b, c, e, f, g from c`)
	want := []bytdb.ColType{bytdb.TTimestampNTZ, bytdb.TTimestamp, bytdb.TTimestampNTZ,
		bytdb.TTimestamp, bytdb.TTimestampNTZ, bytdb.TTimestamp}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("column %d: %s, want %s", i, got[i], want[i])
		}
	}
	// Casts and typed literals name the kinds the same way.
	got = colTypes(t, d, `select '2024-01-01'::timestamp, '2024-01-01'::timestamptz,
		timestamp '2024-01-01', timestamp with time zone '2024-01-01', cast('2024-01-01' as timestamp without time zone)`)
	want = []bytdb.ColType{bytdb.TTimestampNTZ, bytdb.TTimestamp, bytdb.TTimestampNTZ, bytdb.TTimestamp, bytdb.TTimestampNTZ}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("cast %d: %s, want %s", i, got[i], want[i])
		}
	}
}

func TestN124TextInputAndOutput(t *testing.T) {
	d := openDB(t)
	seedN124(t, d)
	// The zone in timestamp text is dropped; in timestamptz text applied.
	wantRows(t, d, `select ts::text, tz::text from k where id = 1`,
		[][]any{{"2024-01-01 12:00:00", "2024-01-01 07:00:00+00"}})
	wantRows(t, d, `select ts::text from k where id = 2`, [][]any{{"2024-02-29 08:30:00.25"}})
	wantRows(t, d, `select '2024-01-01 12:00 America/New_York'::timestamp::text,
		'2024-01-01 12:00 America/New_York'::timestamptz::text, '0050-01-01 12:00 BC'::timestamp::text,
		'infinity'::timestamp::text`,
		[][]any{{"2024-01-01 12:00:00", "2024-01-01 17:00:00+00", "0050-01-01 12:00:00 BC", "infinity"}})
	// A comparison literal reads as the column's kind: 12:00+05 is the
	// timestamp's 12:00, and 07:00 UTC for the timestamptz.
	wantRows(t, d, `select id from k where ts = '2024-01-01 12:00+05'`, [][]any{{int64(1)}})
	wantRows(t, d, `select id from k where tz = '2024-01-01 07:00+00'`, [][]any{{int64(1)}})
	// The kinds compare as the same microseconds (the session is UTC).
	wantRows(t, d, `select id from k where ts = tz order by id`, [][]any{{int64(2)}})
	// pg_typeof and the catalog speak Postgres's names.
	wantRows(t, d, `select pg_typeof(ts), pg_typeof(tz) from k where id = 1`,
		[][]any{{"timestamp without time zone", "timestamp with time zone"}})
	wantRows(t, d, `select column_name, data_type, udt_name from information_schema.columns
		where table_name = 'k' and column_name in ('ts', 'tz') order by ordinal_position`,
		[][]any{{"ts", "timestamp without time zone", "timestamp"}, {"tz", "timestamp with time zone", "timestamptz"}})
}

// TestN124KindSurvivesExpressions is the item's original report: an
// aggregate or window value over a timestamp column was described as
// timestamptz.
func TestN124KindSurvivesExpressions(t *testing.T) {
	d := openDB(t)
	seedN124(t, d)
	for q, want := range map[string][]bytdb.ColType{
		`select max(ts), min(ts), max(tz) from k`: {bytdb.TTimestampNTZ, bytdb.TTimestampNTZ, bytdb.TTimestamp},
		`select g, max(ts) from k group by g`:     {bytdb.TInt, bytdb.TTimestampNTZ},
		`select max(ts) over (), first_value(ts) over (order by id), lag(ts) over (order by id), lead(tz) over (order by id) from k`: {
			bytdb.TTimestampNTZ, bytdb.TTimestampNTZ, bytdb.TTimestampNTZ, bytdb.TTimestamp},
		`select coalesce(ts, d), case when id = 1 then ts else d end, greatest(ts, d) from k`: {
			bytdb.TTimestampNTZ, bytdb.TTimestampNTZ, bytdb.TTimestampNTZ},
		// timestamptz wins beside a timestamp, as the category's
		// preferred type.
		`select coalesce(ts, tz), case when id = 1 then ts else tz end, least(tz, ts) from k`: {
			bytdb.TTimestamp, bytdb.TTimestamp, bytdb.TTimestamp},
		`select ts + interval '1 day', d + interval '1 day', interval '1 hour' + d, tz - interval '1 day' from k`: {
			bytdb.TTimestampNTZ, bytdb.TTimestampNTZ, bytdb.TTimestampNTZ, bytdb.TTimestamp},
		`select ts - tz, ts - d, d - ts from k`: {bytdb.TInterval, bytdb.TInterval, bytdb.TInterval},
		`select date_trunc('day', ts), date_trunc('day', tz), date_trunc('day', d) from k`: {
			bytdb.TTimestampNTZ, bytdb.TTimestamp, bytdb.TTimestamp},
		`select ts::timestamptz, tz::timestamp, d::timestamp, localtimestamp, now() from k`: {
			bytdb.TTimestamp, bytdb.TTimestampNTZ, bytdb.TTimestampNTZ, bytdb.TTimestampNTZ, bytdb.TTimestamp},
		`select ts from k union all select d from k`:  {bytdb.TTimestampNTZ},
		`select ts from k union all select tz from k`: {bytdb.TTimestamp},
	} {
		got := colTypes(t, d, q)
		if len(got) != len(want) {
			t.Errorf("%s: %d columns, want %d", q, len(got), len(want))
			continue
		}
		for i := range want {
			if got[i] != want[i] {
				t.Errorf("%s: column %d is %s, want %s", q, i+1, got[i], want[i])
			}
		}
	}
	// The values, rendered by the kind each carries.
	wantRows(t, d, `select max(ts)::text, (d + interval '1 hour')::text from k where id = 2 group by d`,
		[][]any{{"2024-02-29 08:30:00.25", "2024-02-29 01:00:00"}})
	wantRows(t, d, `select array_agg(ts order by id) from k`,
		[][]any{{`{"2024-01-01 12:00:00","2024-02-29 08:30:00.25",NULL}`}})
}

// TestN124AtTimeZone: AT TIME ZONE reads a timestamp as wall time in the
// zone and gives the instant, and gives a timestamptz's wall time in the
// zone (N-130), with Postgres's resolution of a DST gap and overlap.
func TestN124AtTimeZone(t *testing.T) {
	d := openDB(t)
	wantRows(t, d, `select (timestamp '2024-01-01 00:00' at time zone 'America/New_York')::text,
		(timestamptz '2024-01-01 00:00+00' at time zone 'America/New_York')::text,
		timezone('America/New_York', timestamp '2024-01-01 00:00')::text`,
		[][]any{{"2024-01-01 05:00:00+00", "2023-12-31 19:00:00", "2024-01-01 05:00:00+00"}})
	// The idiom for a timestamp column holding UTC: the wall time in X,
	// as a timestamp.
	wantRows(t, d, `select (timestamp '2024-07-01 12:00' at time zone 'UTC' at time zone 'Asia/Kolkata')::text,
		pg_typeof(timestamp '2024-07-01 12:00' at time zone 'UTC' at time zone 'Asia/Kolkata')`,
		[][]any{{"2024-07-01 17:30:00", "timestamp without time zone"}})
	// The skipped 02:30 takes the offset from before the change, the
	// repeated 01:30 the one after: the later instant both times. Fixed
	// offsets and POSIX strings read the same way as for input.
	wantRows(t, d, `select (timestamp '2024-03-10 02:30' at time zone 'America/New_York')::text,
		(timestamp '2024-11-03 01:30' at time zone 'America/New_York')::text,
		(timestamp '2024-07-01 12:00' at time zone '+05:30')::text,
		(timestamp '2024-07-01 12:00:00.5' at time zone 'PST')::text,
		(timestamp 'infinity' at time zone 'Asia/Tokyo')::text`,
		[][]any{{"2024-03-10 07:30:00+00", "2024-11-03 06:30:00+00", "2024-07-01 17:30:00+00",
			"2024-07-01 20:00:00.5+00", "infinity"}})
	// A date is a timestamptz there, as Postgres picks.
	wantRows(t, d, `select (date '2024-01-01' at time zone 'America/New_York')::text`,
		[][]any{{"2023-12-31 19:00:00"}})
}

func TestN124ZoneFields(t *testing.T) {
	d := openDB(t)
	// to_char prints no zone name for a timestamp, a zero offset still.
	wantRows(t, d, `select to_char(timestamp '2024-03-05 14:07:09', 'HH24:MI TZ|tz|OF|TZH|TZM'),
		to_char(timestamptz '2024-03-05 14:07:09+00', 'HH24:MI TZ|tz|OF|TZH|TZM')`,
		[][]any{{"14:07 ||+00|+00|00", "14:07 UTC|utc|+00|+00|00"}})
	// extract refuses the zone units of a timestamp (0A000's wording);
	// of an infinity they are NULL, as every cyclic unit is.
	for _, q := range []string{
		`select extract(timezone from timestamp '2024-01-01')`,
		`select date_part('timezone_hour', timestamp '2024-01-01')`,
	} {
		if msg := execErr(t, d, q); !strings.Contains(msg, "not supported for type timestamp without time zone") {
			t.Errorf("%s: %s", q, msg)
		}
	}
	wantRows(t, d, `select extract(timezone from timestamp 'infinity'), extract(timezone from timestamptz '2024-01-01 00:00+00')::int`,
		[][]any{{nil, int64(0)}})
	if msg := execErr(t, d, `select extract(nonsense from timestamp '2024-01-01')`); !strings.Contains(msg, "timestamp without time zone") {
		t.Errorf("unknown unit: %s", msg)
	}
	// The other fields are the clock's.
	wantRows(t, d, `select extract(hour from timestamp '2024-01-01 12:00+05')::int, extract(epoch from timestamp '1970-01-02')::int`,
		[][]any{{int64(12), int64(86400)}})
}

// TestN124GenerateSeries: the timestamp overload when a timestamp bound
// is given and no timestamptz is; timestamptz otherwise.
func TestN124GenerateSeries(t *testing.T) {
	d := openDB(t)
	for q, want := range map[string]bytdb.ColType{
		`select g from generate_series(timestamp '2024-01-01', timestamp '2024-01-02', '1 day') g`:            bytdb.TTimestampNTZ,
		`select g from generate_series(timestamp '2024-01-01', date '2024-01-02', '1 day') g`:                 bytdb.TTimestampNTZ,
		`select g from generate_series(timestamp '2024-01-01', '2024-01-02', '1 day') g`:                      bytdb.TTimestampNTZ,
		`select g from generate_series(timestamp '2024-01-01', timestamptz '2024-01-02 00:00+00', '1 day') g`: bytdb.TTimestamp,
		`select g from generate_series(date '2024-01-01', date '2024-01-02', '1 day') g`:                      bytdb.TTimestamp,
	} {
		res := exec(t, d, q)
		if res.Types[0] != want {
			t.Errorf("%s: %s, want %s", q, res.Types[0], want)
		}
		if len(res.Rows) != 2 {
			t.Errorf("%s: %d rows, want 2", q, len(res.Rows))
		}
	}
}

// TestN124LeadLagDefault: an untyped LAG/LEAD default takes the value's
// type. It reached the result as a string, which the wire refused as not
// matching the column type (found writing the N-124 corpus); a date
// default beside a timestamp became its day count.
func TestN124LeadLagDefault(t *testing.T) {
	d := openDB(t)
	seedN124(t, d)
	wantRows(t, d, `select lead(id, 5, '7') over (order by id), (lag(ts, 1, '2000-01-01') over (order by id))::text,
		(lag(ts, 1, date '1999-12-31') over (order by id))::text from k order by id limit 1`,
		[][]any{{int64(7), "2000-01-01 00:00:00", "1999-12-31 00:00:00"}})
	res := exec(t, d, `select lead(ts, 1, '2000-01-01') over (order by id) from k`)
	if res.Types[0] != bytdb.TTimestampNTZ {
		t.Errorf("lead type %s", res.Types[0])
	}
}

// TestN124ExistingColumns: a column created before N-124 said "timestamp"
// in its descriptor, which is TTimestamp's persisted name, so it keeps
// reading as timestamptz. ALTER COLUMN TYPE converts it either way,
// keeping the microseconds, which is the way to a timestamp column.
func TestN124ExistingColumns(t *testing.T) {
	e, err := bytdb.Open(filepath.Join(t.TempDir(), "old.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { e.Close() })
	// What a pre-N-124 CREATE TABLE (..., at timestamp) stored.
	if _, err := e.CreateTable("old", []bytdb.Column{{Name: "id", Type: bytdb.TInt}, {Name: "at", Type: bytdb.TTimestamp}}, "id"); err != nil {
		t.Fatal(err)
	}
	if string(bytdb.TTimestamp) != "timestamp" {
		t.Fatalf("TTimestamp's persisted name changed to %q: old descriptors would read as another type", bytdb.TTimestamp)
	}
	d := New(e)
	exec(t, d, `insert into old values (1, '2024-01-01 12:00+05')`)
	wantRows(t, d, `select at::text, pg_typeof(at) from old`, [][]any{{"2024-01-01 07:00:00+00", "timestamp with time zone"}})

	exec(t, d, `alter table old alter column at type timestamp`)
	wantRows(t, d, `select at::text, pg_typeof(at) from old`, [][]any{{"2024-01-01 07:00:00", "timestamp without time zone"}})
	if got := e.Table("old").Columns[1].Type; got != bytdb.TTimestampNTZ {
		t.Errorf("descriptor type %q after ALTER", got)
	}
	exec(t, d, `alter table old alter column at type timestamptz`)
	wantRows(t, d, `select at::text from old`, [][]any{{"2024-01-01 07:00:00+00"}})
	// A date converts to either kind as its midnight.
	exec(t, d, `alter table old add column dd date default '2024-02-29'`)
	exec(t, d, `alter table old alter column dd type timestamp`)
	wantRows(t, d, `select dd::text from old`, [][]any{{"2024-02-29 00:00:00"}})
}

// TestN124GoValues: a time.Time is an instant, so a timestamp column
// takes its UTC clock (the timestamptz -> timestamp cast under a UTC
// session), the rule a date column follows with its UTC day.
func TestN124GoValues(t *testing.T) {
	d := openDB(t)
	exec(t, d, `create table g (id int primary key, ts timestamp)`)
	at := time.Date(2024, 1, 1, 12, 0, 0, 0, time.FixedZone("x", 5*3600))
	execArgs(t, d, `insert into g values (1, $1)`, at)
	execArgs(t, d, `insert into g values (2, $1)`, TypedArg{Val: at.UnixMicro(), Type: bytdb.TTimestampNTZ})
	wantRows(t, d, `select ts::text from g order by id`, [][]any{{"2024-01-01 07:00:00"}, {"2024-01-01 07:00:00"}})
	res := execArgs(t, d, `select $1`, TypedArg{Val: at.UnixMicro(), Type: bytdb.TTimestampNTZ})
	if res.Types[0] != bytdb.TTimestampNTZ {
		t.Errorf("select $1 typed %s", res.Types[0])
	}
}
