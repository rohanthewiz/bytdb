package pgwire_test

// N-124 over the wire: a timestamp (without time zone) column is OID
// 1114 in RowDescription and Describe, prints without a zone in text,
// and shares timestamptz's binary form; a parameter declared 1114 keeps
// the clock its text gives, zone and all dropped, as Postgres's
// timestamp_in does.

import (
	"context"
	"encoding/binary"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
)

func TestN124TimestampKindsOverWire(t *testing.T) {
	ctx := context.Background()
	c := connect(t, startServer(t))
	mustExec(t, c, `create table k (id int primary key, ts timestamp, tz timestamptz)`)
	// pgx learns from Describe that $2 is a timestamp and $3 a
	// timestamptz: it sends the first time.Time's wall clock and the
	// second's instant, as it does against Postgres.
	at := time.Date(2024, 1, 1, 12, 0, 0, 0, time.FixedZone("x", 5*3600))
	mustExec(t, c, `insert into k values ($1, $2, $3)`, 1, at, at)
	// Text bound in the simple protocol: the zone in timestamp text is
	// dropped.
	if _, err := c.Exec(ctx, `insert into k values ($1, $2, $3)`, pgx.QueryExecModeSimpleProtocol,
		2, "2024-02-29 08:30:00.25+05", "2024-02-29 08:30:00.25+05"); err != nil {
		t.Fatal(err)
	}

	want := map[int][2]string{
		1: {"2024-01-01 12:00:00", "2024-01-01 07:00:00+00"},
		2: {"2024-02-29 08:30:00.25", "2024-02-29 03:30:00.25+00"},
	}
	// Text results, as psql sees them.
	rows, err := c.Query(ctx, `select id, ts, tz from k order by id`, pgx.QueryExecModeSimpleProtocol)
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
		fd := rows.FieldDescriptions()
		if fd[1].DataTypeOID != 1114 || fd[2].DataTypeOID != 1184 {
			t.Errorf("OIDs %d, %d; want 1114, 1184", fd[1].DataTypeOID, fd[2].DataTypeOID)
		}
		raw := rows.RawValues()
		var id int
		if err := rows.Scan(&id, new(time.Time), new(time.Time)); err != nil {
			t.Fatal(err)
		}
		if got := [2]string{string(raw[1]), string(raw[2])}; got != want[id] {
			t.Errorf("row %d text: %q, want %q", id, got, want[id])
		}
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}

	// Binary results: both kinds are an int8 count of microseconds from
	// 2000-01-01, the timestamp's being its clock read as UTC.
	rows, err = c.Query(ctx, `select ts, tz from k where id = 1`, pgx.QueryExecModeDescribeExec)
	if err != nil {
		t.Fatal(err)
	}
	if !rows.Next() {
		t.Fatal(rows.Err())
	}
	raw := rows.RawValues()
	fd := rows.FieldDescriptions()
	var ts, tz time.Time
	if err := rows.Scan(&ts, &tz); err != nil {
		t.Fatal(err)
	}
	rows.Close()
	const pgEpoch = 946684800000000 // 2000-01-01 in Unix microseconds
	for i, wantT := range []time.Time{time.Date(2024, 1, 1, 12, 0, 0, 0, time.UTC), time.Date(2024, 1, 1, 7, 0, 0, 0, time.UTC)} {
		if fd[i].Format != 1 || len(raw[i]) != 8 {
			t.Fatalf("column %d: format %d, %d bytes", i, fd[i].Format, len(raw[i]))
		}
		if got := int64(binary.BigEndian.Uint64(raw[i])); got != wantT.UnixMicro()-pgEpoch {
			t.Errorf("column %d binary: %d, want %d", i, got, wantT.UnixMicro()-pgEpoch)
		}
	}
	if !ts.Equal(time.Date(2024, 1, 1, 12, 0, 0, 0, time.UTC)) || !tz.Equal(at) {
		t.Errorf("scanned %v, %v", ts, tz)
	}

	// Describe infers a timestamp parameter as 1114, an aggregate over a
	// timestamp column as one, and AT TIME ZONE turns each kind into
	// the other (N-130).
	sd, err := c.Prepare(ctx, "n124", `select max(ts), ts at time zone 'UTC', tz at time zone 'UTC' from k where ts > $1 group by ts, tz`)
	if err != nil {
		t.Fatal(err)
	}
	if len(sd.ParamOIDs) != 1 || sd.ParamOIDs[0] != 1114 {
		t.Errorf("param OIDs %v, want [1114]", sd.ParamOIDs)
	}
	for i, want := range []uint32{1114, 1184, 1114} {
		if got := sd.Fields[i].DataTypeOID; got != want {
			t.Errorf("result column %d OID %d, want %d", i+1, got, want)
		}
	}
}
