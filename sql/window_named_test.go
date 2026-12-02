package sql

import (
	"reflect"
	"strings"
	"testing"
)

// TestNamedWindows: the WINDOW clause (N-082). It was a syntax error, so
// every OVER had to be written inline.
func TestNamedWindows(t *testing.T) {
	d := openDB(t)
	exec(t, d, `create table wt (id int primary key, g text, v int)`)
	exec(t, d, `insert into wt values (1, 'a', 10), (2, 'a', 20), (3, 'b', 30), (4, 'b', 40)`)
	i := func(n int64) any { return n }
	cases := []struct {
		q    string
		want [][]any
	}{
		{`select id, sum(v) over w from wt window w as (order by id) order by id`,
			[][]any{{i(1), i(10)}, {i(2), i(30)}, {i(3), i(60)}, {i(4), i(100)}}},
		// OVER (w ...) adds a frame, or an ORDER BY to a window without one.
		{`select id, sum(v) over (w rows 1 preceding) from wt window w as (order by id) order by id`,
			[][]any{{i(1), i(10)}, {i(2), i(30)}, {i(3), i(50)}, {i(4), i(70)}}},
		{`select id, sum(v) over (w order by id) from wt window w as (partition by g) order by id`,
			[][]any{{i(1), i(10)}, {i(2), i(30)}, {i(3), i(30)}, {i(4), i(70)}}},
		// A definition builds on an earlier one; OVER w copies a frame.
		{`select id, sum(v) over w2 from wt window w1 as (partition by g), w2 as (w1 order by id desc) order by id`,
			[][]any{{i(1), i(30)}, {i(2), i(20)}, {i(3), i(70)}, {i(4), i(40)}}},
		{`select id, sum(v) over w from wt window w as (rows between unbounded preceding and unbounded following) order by id`,
			[][]any{{i(1), i(100)}, {i(2), i(100)}, {i(3), i(100)}, {i(4), i(100)}}},
		// ORDER BY sees the core's windows; a subquery's stay its own.
		{`select id from wt window w as (order by id) order by sum(v) over w desc limit 2`,
			[][]any{{i(4)}, {i(3)}}},
		{`select (select max(id) over w from wt window w as (order by v desc) limit 1), count(*) over w from wt window w as () limit 1`,
			[][]any{{i(4), i(4)}}},
	}
	for _, c := range cases {
		res, err := d.Exec(c.q)
		if err != nil {
			t.Errorf("%s: %v", c.q, err)
			continue
		}
		if !reflect.DeepEqual(res.Rows, c.want) {
			t.Errorf("%s\n got %v\nwant %v", c.q, res.Rows, c.want)
		}
	}
	for q, want := range map[string]string{
		`select sum(v) over x from wt window w as (order by id)`:                    `window "x" does not exist`,
		`select sum(v) over w from wt`:                                              `window "w" does not exist`,
		`select sum(v) over (w order by v) from wt window w as (order by id)`:       `cannot override ORDER BY clause of window "w"`,
		`select sum(v) over (w partition by g) from wt window w as (order by id)`:   `cannot override PARTITION BY clause of window "w"`,
		`select sum(v) over (w) from wt window w as (order by id rows 1 preceding)`: `cannot copy window "w" because it has a frame clause`,
		`select 1 from wt window w as (order by id), w as (order by v)`:             `window "w" is already defined`,
		`select (select 1 from wt window w as ()), sum(v) over w from wt`:           `window "w" does not exist`,
		`select 1 from wt window w as () where id = 1`:                              `syntax error`,
	} {
		if _, err := d.Exec(q); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: %v, want %q", q, err, want)
		}
	}
	// A view keeps its WINDOW clause, and a placeholder in a definition
	// binds.
	exec(t, d, `create view wv as select id, sum(v) over w as s from wt window w as (partition by g order by id)`)
	if res := exec(t, d, `select s from wv order by id`); !reflect.DeepEqual(res.Rows, [][]any{{i(10)}, {i(30)}, {i(30)}, {i(70)}}) {
		t.Errorf("view: %v", res.Rows)
	}
	res, err := d.NewSession().Exec(`select id, sum(v) over w from wt window w as (order by id rows between $1 preceding and current row) order by id`, int64(1))
	if err != nil || !reflect.DeepEqual(res.Rows, [][]any{{i(1), i(10)}, {i(2), i(30)}, {i(3), i(50)}, {i(4), i(70)}}) {
		t.Errorf("placeholder frame: %v %v", res, err)
	}
}

// TestFrameOffsetLiteral: an untyped frame offset reads as the offset's
// type (found verifying N-082: pgx's simple protocol sends a bound
// integer as '1', which was "frame starting offset must be an integer").
func TestFrameOffsetLiteral(t *testing.T) {
	d := openDB(t)
	exec(t, d, `create table fo (id int primary key, v int, ts timestamptz)`)
	exec(t, d, `insert into fo values (1, 10, '2024-01-01'), (2, 20, '2024-01-02'), (3, 30, '2024-01-04')`)
	for q, want := range map[string][][]any{
		`select sum(v) over (order by id rows between '1' preceding and current row) from fo order by id`:      {{int64(10)}, {int64(30)}, {int64(50)}},
		`select sum(v) over (order by v range between '10' preceding and current row) from fo order by id`:     {{int64(10)}, {int64(30)}, {int64(50)}},
		`select sum(v) over (order by ts range between '1 day' preceding and current row) from fo order by id`: {{int64(10)}, {int64(30)}, {int64(30)}},
		`select sum(v) over (order by id groups between '1' preceding and current row) from fo order by id`:    {{int64(10)}, {int64(30)}, {int64(50)}},
	} {
		res, err := d.Exec(q)
		if err != nil {
			t.Errorf("%s: %v", q, err)
			continue
		}
		if !reflect.DeepEqual(res.Rows, want) {
			t.Errorf("%s = %v, want %v", q, res.Rows, want)
		}
	}
}
