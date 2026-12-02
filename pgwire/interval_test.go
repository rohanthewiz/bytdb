package pgwire_test

// N-053 over the wire: interval columns, parameters and results through
// pgx — binary parameters and results (pgx's default for a known OID),
// text results, and the simple protocol — plus the error codes and the
// catalog.

import (
	"context"
	"errors"
	"math"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"
)

func TestIntervalOverWire(t *testing.T) {
	ctx := context.Background()
	c := connect(t, startServer(t))
	mustExec(t, c, `create table iv (id int primary key, v interval, m interval minute)`)

	// Parameters of each shape pgx encodes for an interval placeholder:
	// pgtype.Interval and time.Duration go binary, a string goes as text.
	mustExec(t, c, `insert into iv values ($1, $2, $3)`, 1,
		pgtype.Interval{Months: 14, Days: -3, Microseconds: 3_723_000_001, Valid: true}, "90")
	mustExec(t, c, `insert into iv values ($1, $2, $3)`, 2, 36*time.Hour+500*time.Millisecond, "1 day 00:00:59")
	mustExec(t, c, `insert into iv values ($1, $2, $3)`, 3, "-1 days +02:00:00", nil)

	// m's '90' is a bound parameter: Postgres types it plain interval,
	// reads 90 seconds, then truncates to the column's minutes — unlike
	// a literal '90', which reads as 90 minutes (probed with psql \bind
	// on PG 16.9: 00:01:00 vs 01:30:00).
	want := map[int][2]string{
		1: {"1 year 2 mons -3 days +01:02:03.000001", "00:01:00"},
		2: {"36:00:00.5", "1 day"},
		3: {"-1 days +02:00:00", ""},
	}
	// The text rendering, in both result formats and both protocols:
	// binary results decode through pgtype.Interval, whose fields must
	// be the stored ones.
	for _, mode := range []pgx.QueryExecMode{pgx.QueryExecModeDescribeExec, pgx.QueryExecModeExec, pgx.QueryExecModeSimpleProtocol} {
		r, err := c.Query(ctx, `select id, v::text, m::text, v from iv order by id`, mode)
		if err != nil {
			t.Fatal(err)
		}
		for r.Next() {
			var id int
			var v string
			var m *string
			var raw pgtype.Interval
			if err := r.Scan(&id, &v, &m, &raw); err != nil {
				t.Fatal(err)
			}
			mt := ""
			if m != nil {
				mt = *m
			}
			if w := want[id]; v != w[0] || mt != w[1] {
				t.Errorf("mode %v row %d: (%s, %s), want %v", mode, id, v, mt, w)
			}
			if id == 1 && (raw.Months != 14 || raw.Days != -3 || raw.Microseconds != 3_723_000_001) {
				t.Errorf("mode %v: pgtype.Interval = %+v", mode, raw)
			}
		}
		if err := r.Err(); err != nil {
			t.Fatal(err)
		}
	}

	// timestamptz - timestamptz is an interval (OID 1186), and a
	// timestamptz parameter plus an interval parameter lands on the
	// calendar.
	var diff pgtype.Interval
	var at time.Time
	base := time.Date(2024, 1, 31, 10, 0, 0, 0, time.UTC)
	if err := c.QueryRow(ctx, `select $1::timestamptz - $2::timestamptz, $1::timestamptz + $3::interval`,
		base, base.Add(-36*time.Hour), "1 mon").Scan(&diff, &at); err != nil {
		t.Fatal(err)
	}
	if diff.Days != 1 || diff.Microseconds != 12*3_600_000_000 || diff.Months != 0 {
		t.Errorf("timestamp difference = %+v, want 1 day 12:00:00", diff)
	}
	if !at.Equal(time.Date(2024, 2, 29, 10, 0, 0, 0, time.UTC)) {
		t.Errorf("Jan 31 + 1 mon = %v, want Feb 29", at)
	}

	// A RANGE frame offset over a timestamp key is described as an
	// interval, so a driver sends "1 day" (or a pgtype.Interval) for $1.
	mustExec(t, c, `create table ev (id int primary key, t timestamptz)`)
	mustExec(t, c, `insert into ev values (1, '2024-01-01 00:00+00'), (2, '2024-01-01 12:00+00'), (3, '2024-01-03 00:00+00')`)
	for _, mode := range []pgx.QueryExecMode{pgx.QueryExecModeDescribeExec, pgx.QueryExecModeExec, pgx.QueryExecModeSimpleProtocol} {
		for _, off := range []any{"1 day", pgtype.Interval{Days: 1, Valid: true}} {
			if mode == pgx.QueryExecModeSimpleProtocol {
				if _, isText := off.(string); !isText {
					continue // the simple protocol interpolates text only
				}
			}
			rows, err := c.Query(ctx, `select count(*) over (order by t range between $1 preceding and current row) from ev order by id`, mode, off)
			if err != nil {
				t.Fatalf("mode %v offset %v: %v", mode, off, err)
			}
			counts, err := pgx.CollectRows(rows, pgx.RowTo[int64])
			if err != nil || len(counts) != 3 || counts[0] != 1 || counts[1] != 2 || counts[2] != 1 {
				t.Errorf("mode %v offset %v: counts %v %v, want [1 2 1]", mode, off, counts, err)
			}
		}
	}

	// Errors carry Postgres's codes.
	for q, code := range map[string]string{
		`select interval '1 fortnight'`:         "22007",
		`select interval '1:60'`:                "22015",
		`select interval '178956970 years' * 2`: "22008",
		`select interval '1 day' + 1`:           "42883",
	} {
		_, err := c.Exec(ctx, q)
		var pe *pgconn.PgError
		if !errors.As(err, &pe) || pe.Code != code {
			t.Errorf("%s: %v, want SQLSTATE %s", q, err, code)
		}
	}

	// The catalog: the column type and modifier a client introspects.
	var typ string
	var oid uint32
	var typmod int32
	if err := c.QueryRow(ctx, `select format_type(a.atttypid, a.atttypmod), a.atttypid, a.atttypmod
		from pg_attribute a join pg_class c on c.oid = a.attrelid
		where c.relname = 'iv' and a.attname = 'm'`).Scan(&typ, &oid, &typmod); err != nil {
		t.Fatal(err)
	}
	if typ != "interval minute" || oid != 1186 || typmod != 0x0800FFFF {
		t.Errorf("catalog: %s oid %d typmod %#x", typ, oid, typmod)
	}
}

// TestIntervalStyleOverWire (N-069): SET intervalstyle shapes the text
// format of interval results (the simple protocol), binary results stay
// interval_send's bytes, and the server reports IntervalStyle at
// startup, from a startup parameter too.
func TestIntervalStyleOverWire(t *testing.T) {
	ctx := context.Background()
	addr := startServer(t)
	c := connect(t, addr)
	if got := c.PgConn().ParameterStatus("IntervalStyle"); got != "postgres" {
		t.Errorf("startup IntervalStyle = %q", got)
	}
	const q = `select interval '1 year 2 mons 3 days 04:05:06'`
	for style, want := range map[string]string{
		"postgres":         "1 year 2 mons 3 days 04:05:06",
		"sql_standard":     "+1-2 +3 +4:05:06",
		"iso_8601":         "P1Y2M3DT4H5M6S",
		"postgres_verbose": "@ 1 year 2 mons 3 days 4 hours 5 mins 6 secs",
	} {
		mustExec(t, c, `set intervalstyle = `+style)
		var text string
		if err := c.QueryRow(ctx, q+`::text`).Scan(&text); err != nil || text != want {
			t.Errorf("%s ::text: %q %v, want %q", style, text, err, want)
		}
		// The simple protocol sends the interval itself as text.
		rows, err := c.Query(ctx, q, pgx.QueryExecModeSimpleProtocol)
		if err != nil {
			t.Fatal(err)
		}
		for rows.Next() {
			if raw := string(rows.RawValues()[0]); raw != want {
				t.Errorf("%s text cell: %q, want %q", style, raw, want)
			}
		}
		rows.Close()
		// Binary is unaffected: pgx decodes interval_send's bytes.
		var iv pgtype.Interval
		if err := c.QueryRow(ctx, q).Scan(&iv); err != nil || iv.Months != 14 || iv.Days != 3 ||
			iv.Microseconds != (4*3600+5*60+6)*1_000_000 {
			t.Errorf("%s binary: %+v %v", style, iv, err)
		}
	}
	// A startup parameter sets it from the first statement, and the
	// ParameterStatus reports it.
	cfg, err := pgx.ParseConfig(addr)
	if err != nil {
		t.Fatal(err)
	}
	cfg.RuntimeParams["intervalstyle"] = "iso_8601"
	c2, err := pgx.ConnectConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer c2.Close(ctx)
	if got := c2.PgConn().ParameterStatus("IntervalStyle"); got != "iso_8601" {
		t.Errorf("startup IntervalStyle with a startup parameter = %q", got)
	}
	var text string
	if err := c2.QueryRow(ctx, q+`::text`).Scan(&text); err != nil || text != "P1Y2M3DT4H5M6S" {
		t.Errorf("startup-param style: %q %v", text, err)
	}
}

// TestIntervalStyleSQLStandardParams (N-069 (2)): under sql_standard,
// a text-format interval parameter reads a leading '-' as covering
// every field, as Postgres's interval_in does in that session, so the
// style's own text output round-trips through a parameter. A binary
// parameter carries its fields and doesn't depend on the style.
func TestIntervalStyleSQLStandardParams(t *testing.T) {
	ctx := context.Background()
	c := connect(t, startServer(t))
	mustExec(t, c, `create table iv (id int primary key, v interval)`)
	mustExec(t, c, `set intervalstyle = sql_standard`)
	// pgx sends a string for an interval placeholder in text format; the
	// simple protocol inlines it as a literal, which the typer reads.
	modes := []pgx.QueryExecMode{pgx.QueryExecModeDescribeExec, pgx.QueryExecModeExec, pgx.QueryExecModeSimpleProtocol}
	for i, mode := range modes {
		mustExec(t, c, `insert into iv values ($1, $2)`, mode, i, "-1 2:03:04")
	}
	mustExec(t, c, `insert into iv values ($1, $2)`, 9,
		pgtype.Interval{Days: -1, Microseconds: 2*3600_000_000 + 3*60_000_000 + 4_000_000, Valid: true})
	rows, err := c.Query(ctx, `select id, v from iv order by id`)
	if err != nil {
		t.Fatal(err)
	}
	wantMicros := map[int]int64{0: -7384_000_000, 1: -7384_000_000, 2: -7384_000_000, 9: 7384_000_000}
	n := 0
	for rows.Next() {
		var id int
		var iv pgtype.Interval
		if err := rows.Scan(&id, &iv); err != nil {
			t.Fatal(err)
		}
		if iv.Months != 0 || iv.Days != -1 || iv.Microseconds != wantMicros[id] {
			t.Errorf("id %d: %+v, want -1 day %d us", id, iv, wantMicros[id])
		}
		n++
	}
	if err := rows.Err(); err != nil || n != 4 {
		t.Fatalf("rows: %d %v", n, err)
	}
	// Round trip: the style's text for each row, bound back as a text
	// parameter, matches the row.
	for _, id := range []int{0, 9} {
		var text string
		if err := c.QueryRow(ctx, `select v::text from iv where id = $1`, id).Scan(&text); err != nil {
			t.Fatal(err)
		}
		var same bool
		if err := c.QueryRow(ctx, `select v = $1 from iv where id = $2`, text, id).Scan(&same); err != nil || !same {
			t.Errorf("id %d: %q read back unequal (%v)", id, text, err)
		}
	}
}

// TestToCharIntervalCode: to_char(interval) with a calendar pattern is
// Postgres's 22007 (N-069).
func TestToCharIntervalCode(t *testing.T) {
	c := connect(t, startServer(t))
	_, err := c.Exec(context.Background(), `select to_char(interval '1 day', 'Day')`)
	var pe *pgconn.PgError
	if !errors.As(err, &pe) || pe.Code != "22007" {
		t.Errorf("%v, want 22007", err)
	}
}

// TestIntervalInfinityOverWire (N-069): Postgres 17's infinite
// intervals cross the wire with no new encoding. Binary is the three
// raw fields, each at its extreme, which is what Postgres 17 sends and
// what pgx's pgtype.Interval carries; text is "infinity". Both
// directions, both formats, and the 22008 / 22007 codes.
func TestIntervalInfinityOverWire(t *testing.T) {
	ctx := context.Background()
	c := connect(t, startServer(t))
	posInf := pgtype.Interval{Months: math.MaxInt32, Days: math.MaxInt32, Microseconds: math.MaxInt64, Valid: true}
	negInf := pgtype.Interval{Months: math.MinInt32, Days: math.MinInt32, Microseconds: math.MinInt64, Valid: true}

	for _, mode := range []pgx.QueryExecMode{pgx.QueryExecModeDescribeExec, pgx.QueryExecModeExec, pgx.QueryExecModeSimpleProtocol} {
		// Parameters: binary fields, and text. pgx sends a
		// pgtype.Interval binary only once the statement is described;
		// in the other modes it writes its own text, which for +infinity
		// is the all-max fields ('178956970 year 7 mon 2147483647 day
		// 2562047788:00:54.775807', read back as infinity by Postgres
		// 17's dump/reload rule) and for -infinity is text no server
		// reads (pgx negates MinInt64 µs: '--2562047788:00:-54.-775808'),
		// so -infinity goes as a string there.
		var neg any = negInf
		if mode != pgx.QueryExecModeDescribeExec {
			neg = "-infinity"
		}
		var a, b, cText string
		if err := c.QueryRow(ctx, `select $1::interval::text, $2::interval::text, $3::interval::text`, mode,
			posInf, neg, "-infinity").Scan(&a, &b, &cText); err != nil {
			t.Fatalf("mode %v: %v", mode, err)
		}
		if a != "infinity" || b != "-infinity" || cText != "-infinity" {
			t.Errorf("mode %v: params read as %q %q %q", mode, a, b, cText)
		}
		// Results: binary decodes to the extreme fields. Text results
		// (the other modes) are "infinity", which pgx's pgtype.Interval
		// text decoder does not read (against Postgres 17 too), so they
		// are scanned as strings.
		if mode == pgx.QueryExecModeDescribeExec {
			var p, n pgtype.Interval
			if err := c.QueryRow(ctx, `select interval 'infinity', interval '-infinity'`, mode).Scan(&p, &n); err != nil {
				t.Fatalf("mode %v: %v", mode, err)
			}
			if p != posInf || n != negInf {
				t.Errorf("mode %v: results %+v %+v", mode, p, n)
			}
			continue
		}
		var p, n string
		if err := c.QueryRow(ctx, `select interval 'infinity', interval '-infinity'`, mode).Scan(&p, &n); err != nil {
			t.Fatalf("mode %v: %v", mode, err)
		}
		if p != "infinity" || n != "-infinity" {
			t.Errorf("mode %v: results %q %q", mode, p, n)
		}
	}

	for q, code := range map[string]string{
		`select interval 'infinity' + interval '-infinity'`:      "22008",
		`select timestamptz 'infinity' - timestamptz 'infinity'`: "22008",
		`select '1 day infinity'::interval`:                      "22007",
	} {
		var s string
		err := c.QueryRow(ctx, q).Scan(&s)
		var pe *pgconn.PgError
		if !errors.As(err, &pe) || pe.Code != code {
			t.Errorf("%s: %v, want SQLSTATE %s", q, err, code)
		}
	}
}
