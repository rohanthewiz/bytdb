package sql

// N-069: Postgres 17's infinite intervals through the SQL layer. The
// difftest corpus (corpus/89_interval_infinity.sql) checks the same
// ground against a live Postgres 17 when one is configured; this runs
// without one, so plain `go test` keeps the SQL paths honest: storage
// and index scans, isfinite, the NULL results of extract and to_char,
// sum/avg, RANGE frames, and an infinity bound as a Go parameter.

import (
	"strings"
	"testing"

	"github.com/rohanthewiz/bytdb"
)

func TestIntervalInfinitySQL(t *testing.T) {
	d := openDB(t)
	exec(t, d, `create table vi (id int primary key, v interval)`)
	exec(t, d, `create index vi_v on vi (v)`)
	exec(t, d, `insert into vi values (1, '1 day'), (2, 'infinity'), (3, '-infinity'), (4, '-2 hours'), (5, null)`)
	// A Go parameter carrying the infinity binds like any interval.
	exec(t, d, `create table k (k interval primary key)`)
	if _, err := d.Exec(`insert into k values ($1), ($2), ('0')`, bytdb.IntervalInfinity, bytdb.IntervalNegInfinity); err != nil {
		t.Fatal(err)
	}
	for q, want := range map[string]string{
		// Order and index scans: the infinities sit at the ends.
		`select id from vi order by v, id`:                        `3 | 4 | 1 | 2 | 5`,
		`select id from vi where v > '1000000 years'`:             `2`,
		`select id from vi where v = '-infinity'`:                 `3`,
		`select id from vi where v between '-infinity' and '0'`:   `3 | 4`,
		`select k from k order by k desc`:                         `infinity | 00:00:00 | -infinity`,
		`select k from k where k = $$infinity$$`:                  `infinity`,
		`select id, isfinite(v) from vi where id < 5 order by id`: `1 true | 2 false | 3 false | 4 true`,
		`select min(v), max(v), count(distinct v) from vi`:        `-infinity infinity 4`,
		`select sum(v), avg(v) from vi where id in (1, 2, 4)`:     `infinity infinity`,
		`select sum(v), avg(v) from vi where id in (1, 3, 4)`:     `-infinity -infinity`,
		`select sum(v), avg(v) from vi where id in (1, 4)`:        `1 day -02:00:00 11:00:00`, // field-wise, as in Postgres
		`select v * 2, -v, v / -4 from vi where id = 2`:           `infinity -infinity -infinity`,
		// A Go caller sees a timestamp as microseconds; compare in SQL.
		`select timestamptz '2024-01-01 00:00+00' + v = timestamptz '-infinity' from vi where id = 3`: `true`,
		// Extract: ±Infinity for growing units, NULL for cyclic ones.
		`select extract(hour from v), extract(minute from v), date_part('day', v) from vi where id = 3`:                                      `-Infinity <nil> -Inf`,
		`select to_char(v, 'HH24') from vi where id = 2`:                                                                                     `<nil>`,
		`select date_trunc('week', v), justify_hours(v) from vi where id = 2`:                                                                `infinity infinity`,
		`select timestamptz 'infinity' - timestamptz '2024-01-01 00:00+00', age(timestamptz '-infinity', timestamptz '2024-01-01 00:00+00')`: `infinity -infinity`,
	} {
		if got := rowsText(exec(t, d, q)); got != want {
			t.Errorf("%s\n got  %s\n want %s", q, got, want)
		}
	}
	// Both signs at once, and every infinity - infinity form, are 22008's
	// "interval out of range" (or timestamp's, for timestamp arithmetic).
	for q, want := range map[string]string{
		`select sum(v) from vi`:                                           "interval out of range",
		`select avg(v) from vi`:                                           "interval out of range",
		`select interval 'infinity' + interval '-infinity'`:               "interval out of range",
		`select interval 'infinity' * 0`:                                  "interval out of range",
		`select timestamptz 'infinity' - timestamptz 'infinity'`:          "interval out of range",
		`select timestamptz 'infinity' + interval '-infinity'`:            "timestamp out of range",
		`select '1 day infinity'::interval`:                               `invalid input syntax for type interval: "1 day infinity"`,
		`select 'hours 1 day'::interval`:                                  `invalid input syntax for type interval: "hours 1 day"`,
		`select id, sum(v) over (order by id) from vi where id in (2, 3)`: "interval out of range",
	} {
		if got := execErr(t, d, q); !strings.Contains(got, want) {
			t.Errorf("%s: %s, want %q", q, got, want)
		}
	}
}

// TestIntervalInfinityRangeFrames: RANGE offset frames with infinite
// offsets and keys, which Postgres 17's in_range functions special-case
// (an infinite offset from the infinity on its own side takes in every
// row). Answers from postgres:17 (corpus/89_interval_infinity.sql).
func TestIntervalInfinityRangeFrames(t *testing.T) {
	d := openDB(t)
	exec(t, d, `create table w (id int primary key, v interval, t timestamptz)`)
	exec(t, d, `insert into w values
		(1, '-infinity', '-infinity'), (2, '-1 day', '2024-01-01 00:00+00'), (3, '0', '2024-01-02 00:00+00'),
		(4, '1 day', '2024-01-03 00:00+00'), (5, '2 days', '2024-01-04 00:00+00'), (6, 'infinity', 'infinity')`)
	for _, c := range []struct{ frame, want string }{
		{`order by v range between interval 'infinity' preceding and current row`, `1 1 | 2 2 | 3 3 | 4 4 | 5 5 | 6 6`},
		{`order by v range between current row and interval 'infinity' following`, `1 6 | 2 5 | 3 4 | 4 3 | 5 2 | 6 1`},
		{`order by v desc range between interval 'infinity' preceding and current row`, `1 6 | 2 5 | 3 4 | 4 3 | 5 2 | 6 1`},
		{`order by v range between interval 'infinity' following and interval 'infinity' following`, `1 6 | 2 1 | 3 1 | 4 1 | 5 1 | 6 1`},
		{`order by t range between interval 'infinity' preceding and interval 'infinity' following`, `1 6 | 2 6 | 3 6 | 4 6 | 5 6 | 6 6`},
		{`order by t range between interval 'infinity' preceding and interval 'infinity' preceding`, `1 1 | 2 1 | 3 1 | 4 1 | 5 1 | 6 6`},
	} {
		q := `select id, count(*) over (` + c.frame + `) from w order by id`
		if got := rowsText(exec(t, d, q)); got != c.want {
			t.Errorf("%s\n got  %s\n want %s", c.frame, got, c.want)
		}
	}
}
