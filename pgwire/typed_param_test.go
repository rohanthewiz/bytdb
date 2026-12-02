package pgwire_test

// N-078: a bound timestamp, date or uuid parameter keeps its wire type.
// pgwire decodes a timestamptz to int64 microseconds, a date to int64
// days and a uuid to its 16 bytes; untyped, they bound as bigint and
// bytea, so extract(epoch from $1) failed with 42883 after Describe
// had told the client $1 was a timestamp, select $1 answered a number,
// and a timestamp the client declared (psycopg sends a datetime as
// timestamptz) stored its microseconds as days in a date column.
// Expected values were checked against Postgres 16.

import (
	"context"
	"encoding/binary"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"
)

// TestTypedParamInferred: pgx's default flow. Describe infers $1's type
// from the function, pgx encodes a time.Time in binary to match, and
// the decoded int64 now binds as that type.
func TestTypedParamInferred(t *testing.T) {
	c := connect(t, startServer(t))
	ctx := context.Background()
	when := time.Date(2024, 3, 5, 10, 30, 0, 0, time.UTC)

	var epoch pgtype.Numeric
	if err := c.QueryRow(ctx, `select extract(epoch from $1)`, when).Scan(&epoch); err != nil {
		t.Fatalf("extract: %v", err)
	}
	if f, _ := epoch.Float64Value(); f.Float64 != 1709634600 {
		t.Errorf("extract(epoch) = %v", f.Float64)
	}
	var part float64
	if err := c.QueryRow(ctx, `select date_part('epoch', $1)`, when).Scan(&part); err != nil || part != 1709634600 {
		t.Errorf("date_part: %v %v", part, err)
	}
	var month time.Time
	if err := c.QueryRow(ctx, `select date_trunc('month', $1)`, when).Scan(&month); err != nil ||
		!month.Equal(time.Date(2024, 3, 1, 0, 0, 0, 0, time.UTC)) {
		t.Errorf("date_trunc: %v %v", month, err)
	}
	var s string
	if err := c.QueryRow(ctx, `select to_char($1, 'YYYY-MM-DD HH24:MI')`, when).Scan(&s); err != nil || s != "2024-03-05 10:30" {
		t.Errorf("to_char: %q %v", s, err)
	}
}

// TestTypedParamDeclared: a client that declares parameter OIDs at
// Parse, in both formats. RowDescription and the value agree with
// Postgres's.
func TestTypedParamDeclared(t *testing.T) {
	c := connect(t, startServer(t))
	pc := c.PgConn()
	ctx := context.Background()
	const (
		oidDate        = 1082
		oidTimestamptz = 1184
		oidUUID        = 2950
		oidText        = 25
	)
	// Binary forms count from 2000-01-01.
	tsBin := make([]byte, 8)
	binary.BigEndian.PutUint64(tsBin, uint64(1709634600000000-946684800000000))
	dateBin := make([]byte, 4)
	binary.BigEndian.PutUint32(dateBin, uint32(19787-10957))
	uuidBin := []byte{0x55, 0x0e, 0x84, 0x00, 0xe2, 0x9b, 0x41, 0xd4, 0xa7, 0x16, 0x44, 0x66, 0x55, 0x44, 0x00, 0x00}

	cases := []struct {
		q       string
		oid     uint32
		format  int16
		val     []byte
		wantOID uint32
		want    string
	}{
		{`select extract(epoch from $1)`, oidTimestamptz, 1, tsBin, 1700, "1709634600.000000"},
		{`select extract(epoch from $1)`, oidTimestamptz, 0, []byte("2024-03-05 10:30:00+00"), 1700, "1709634600.000000"},
		{`select date_part('epoch', $1)`, oidTimestamptz, 0, []byte("2024-03-05 10:30:00+00"), 701, "1709634600"},
		{`select extract(dow from $1)`, oidDate, 1, dateBin, 1700, "2"},
		{`select $1`, oidTimestamptz, 1, tsBin, oidTimestamptz, "2024-03-05 10:30:00+00"},
		{`select $1`, oidDate, 0, []byte("2024-03-05"), oidDate, "2024-03-05"},
		{`select $1 + interval '1 day'`, oidTimestamptz, 1, tsBin, oidTimestamptz, "2024-03-06 10:30:00+00"},
		{`select $1 + 1`, oidDate, 1, dateBin, oidDate, "2024-03-06"},
		{`select $1::date`, oidTimestamptz, 0, []byte("2024-03-05 10:30:00+00"), oidDate, "2024-03-05"},
		{`select $1::text`, oidTimestamptz, 0, []byte("2024-03-05 10:30:00+00"), oidText, "2024-03-05 10:30:00+00"},
		{`select coalesce($1, now())`, oidTimestamptz, 0, []byte("2024-03-05 10:30:00+00"), oidTimestamptz, "2024-03-05 10:30:00+00"},
		{`select extract(epoch from $1)`, oidTimestamptz, 0, []byte("infinity"), 1700, "Infinity"},
		{`select $1`, oidUUID, 1, uuidBin, oidUUID, "550e8400-e29b-41d4-a716-446655440000"},
		{`select $1::text`, oidUUID, 1, uuidBin, oidText, "550e8400-e29b-41d4-a716-446655440000"},
		// A declared text parameter is still an adapting literal.
		{`select extract(epoch from $1)`, oidText, 0, []byte("2024-03-05 10:30:00+00"), 1700, "1709634600.000000"},
	}
	for _, tc := range cases {
		res := pc.ExecParams(ctx, tc.q, [][]byte{tc.val}, []uint32{tc.oid},
			[]int16{tc.format}, []int16{0}).Read()
		if res.Err != nil {
			t.Errorf("%s (oid %d, format %d): %v", tc.q, tc.oid, tc.format, res.Err)
			continue
		}
		if got := res.FieldDescriptions[0].DataTypeOID; got != tc.wantOID {
			t.Errorf("%s (oid %d): column OID %d, want %d", tc.q, tc.oid, got, tc.wantOID)
		}
		if got := string(res.Rows[0][0]); got != tc.want {
			t.Errorf("%s (oid %d, format %d) = %q, want %q", tc.q, tc.oid, tc.format, got, tc.want)
		}
	}

	// A typed NULL is NULL, described as its declared type.
	res := pc.ExecParams(ctx, `select $1`, [][]byte{nil}, []uint32{oidTimestamptz}, nil, nil).Read()
	if res.Err != nil || res.FieldDescriptions[0].DataTypeOID != oidTimestamptz || res.Rows[0][0] != nil {
		t.Errorf("typed NULL: %v %v", res.Err, res.Rows)
	}

	// Describe of a named statement reports the declared types.
	sd, err := pc.Prepare(ctx, "decl", `select $1, extract(epoch from $1)`, []uint32{oidTimestamptz})
	if err != nil {
		t.Fatal(err)
	}
	if sd.ParamOIDs[0] != oidTimestamptz || sd.Fields[0].DataTypeOID != oidTimestamptz || sd.Fields[1].DataTypeOID != 1700 {
		t.Errorf("Describe: params %v fields %d %d", sd.ParamOIDs, sd.Fields[0].DataTypeOID, sd.Fields[1].DataTypeOID)
	}
}

// TestTypedParamColumnTargets: a declared timestamp or date reaching a
// column of the other type converts, as Postgres's assignment cast and
// comparison do. Before N-078 the timestamp's microseconds were stored
// as days (year 4388158669) and the date's days as microseconds.
func TestTypedParamColumnTargets(t *testing.T) {
	c := connect(t, startServer(t))
	pc := c.PgConn()
	ctx := context.Background()
	mustExec(t, c, `create table tgt (id int primary key, d date, ts timestamptz)`)
	run := func(q string, oid uint32, val string) *pgconn.Result {
		t.Helper()
		res := pc.ExecParams(ctx, q, [][]byte{[]byte(val)}, []uint32{oid}, nil, nil).Read()
		if res.Err != nil {
			t.Fatalf("%s: %v", q, res.Err)
		}
		return res
	}
	run(`insert into tgt (id, d) values (1, $1)`, 1184, "2024-03-05 10:30:00+00")
	run(`insert into tgt (id, ts) values (2, $1)`, 1082, "2024-03-05")
	run(`update tgt set ts = $1 where id = 1`, 1082, "2024-03-06")
	var d1, ts1, ts2 string
	err := c.QueryRow(ctx, `select (select d::text from tgt where id = 1),
		(select ts::text from tgt where id = 1), (select ts::text from tgt where id = 2)`).Scan(&d1, &ts1, &ts2)
	if err != nil {
		t.Fatal(err)
	}
	if d1 != "2024-03-05" || ts1 != "2024-03-06 00:00:00+00" || ts2 != "2024-03-05 00:00:00+00" {
		t.Errorf("stored d=%s ts=%s ts=%s", d1, ts1, ts2)
	}
	if n := string(run(`select count(*) from tgt where d = $1`, 1184, "2024-03-05 00:00:00+00").Rows[0][0]); n != "1" {
		t.Errorf("date column = timestamptz param: %s rows", n)
	}
	if n := string(run(`select count(*) from tgt where ts = $1`, 1082, "2024-03-05").Rows[0][0]); n != "1" {
		t.Errorf("timestamptz column = date param: %s rows", n)
	}
}
