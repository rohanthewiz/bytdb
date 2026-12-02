package sql

import (
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/rohanthewiz/bytdb"
)

// TestTimestampIntegerCompare: a date or timestamp against an integer
// written in the SQL is refused as Postgres refuses it, 42883 (N-080;
// now() > 5 was true). An integer bound to a placeholder still compares
// as the day or microsecond count an embedded caller binds.
func TestTimestampIntegerCompare(t *testing.T) {
	d := openDB(t)
	exec(t, d, `create table tc (id int primary key, ts timestamptz, d date, n int)`)
	exec(t, d, `insert into tc values (1, '2024-01-02 00:00:00+00', '2024-01-02', 5)`)
	for _, q := range []string{
		`select now() > 5`, `select current_date > 5`, `select 5 < now()`,
		`select case current_date when 5 then 1 end`,
		`select id from tc where ts > 5`, `select id from tc where d = n`,
		`select id from tc where ts > n + 1`,
	} {
		_, err := d.Exec(q)
		if err == nil || !strings.Contains(err.Error(), "operator does not exist") {
			t.Errorf("%s: %v, want operator does not exist", q, err)
		}
	}
	s := d.NewSession()
	micros := time.Date(2024, 1, 1, 0, 0, 0, 0, time.UTC).UnixMicro()
	days := micros / 86_400_000_000
	for q, arg := range map[string]any{
		`select count(*) from tc where ts > $1`:         micros,
		`select count(*) from tc where $1 < ts`:         micros,
		`select count(*) from tc where d > $1`:          days,
		`select count(*) from tc where ts + '0 s' > $1`: micros,
	} {
		res, err := s.Exec(q, arg)
		if err != nil {
			t.Errorf("%s with %d: %v", q, arg, err)
			continue
		}
		if res.Rows[0][0] != int64(1) {
			t.Errorf("%s with %d = %v, want 1", q, arg, res.Rows)
		}
	}
}

// TestAssignToText: any type assigned to a text column stores its text
// output, Postgres's assignment cast (N-080). Every non-text value was
// refused with "value does not fit column type".
func TestAssignToText(t *testing.T) {
	d := openDB(t)
	exec(t, d, `create table ta (id int primary key, s text, v varchar(40))`)
	exec(t, d, `insert into ta (id, s) values (1, 5), (2, true), (3, timestamptz '2024-01-02 03:04:05+00'), (4, date '2024-01-02'), (5, 1.5)`)
	exec(t, d, `insert into ta (id, s) values (6, interval '1 day'), (7, 'a0eebc99-9c0b-4ef8-bb6d-6bb9bd380a11'::uuid), (8, '\x01'::bytea), (9, money '1.5'), (10, array[1, 2])`)
	exec(t, d, `insert into ta (id, s) select 10 + x, x * 2 from generate_series(1, 2) x`)
	exec(t, d, `update ta set v = 7 where id = 1`)
	exec(t, d, `update ta set v = id + 1 where id = 2`)
	exec(t, d, `insert into ta (id, s) values (1, 'x') on conflict (id) do update set v = false`)
	s := d.NewSession()
	if _, err := s.Exec(`insert into ta (id, s) values (20, $1)`, time.Date(2024, 1, 2, 3, 4, 5, 0, time.UTC)); err != nil {
		t.Fatalf("time.Time into text: %v", err)
	}
	if _, err := s.Exec(`insert into ta (id, s) values (21, $1)`, TypedArg{Val: int64(1704164645000000), Type: bytdb.TTimestamp}); err != nil {
		t.Fatalf("timestamptz argument into text: %v", err)
	}
	res := exec(t, d, `select s, v from ta order by id`)
	want := [][]any{
		{"5", "false"}, {"true", "3"}, {"2024-01-02 03:04:05+00", nil}, {"2024-01-02", nil}, {"1.5", nil},
		{"1 day", nil}, {"a0eebc99-9c0b-4ef8-bb6d-6bb9bd380a11", nil}, {`\x01`, nil}, {"$1.50", nil}, {"{1,2}", nil},
		{"2", nil}, {"4", nil},
		{"2024-01-02 03:04:05+00", nil}, {"2024-01-02 03:04:05+00", nil},
	}
	if !reflect.DeepEqual(res.Rows, want) {
		t.Errorf("rows:\n got %v\nwant %v", res.Rows, want)
	}
}
