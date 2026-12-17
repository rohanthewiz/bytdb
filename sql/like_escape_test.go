package sql

import (
	"fmt"
	"strings"
	"testing"
)

// TestN136LikeEscape: LIKE ... ESCAPE with any single character, an
// empty escape (none), a column or parameter escape, and like_escape
// itself, each as Postgres 17 answers.
func TestN136LikeEscape(t *testing.T) {
	for _, c := range []struct{ pat, esc, want string }{
		{`a#%b\c`, "#", `a\%b\\c`},
		{`a\b`, "", `a\\b`},
		{`a\b`, `\`, `a\b`},
		{`a##c`, "#", `a\#c`},
		{`a#\c`, "#", `a\\c`},
		{`éé_x`, "é", `\é_x`},
		{`a#`, "#", `a\`},
	} {
		got, err := likeEscape(c.pat, c.esc)
		if err != nil || got != c.want {
			t.Errorf("likeEscape(%q, %q) = %q, %v; want %q", c.pat, c.esc, got, err, c.want)
		}
	}
	d := openDB(t)
	exec(t, d, `create table le (id int primary key, s text, p text, e text)`)
	exec(t, d, `insert into le values (1, 'a%', 'a!%', '!'), (2, 'ab', 'a!%', '!'), (3, 'a\', 'a\', '')`)
	cases := []struct{ q, want string }{
		{`select 'a%c' like 'a#%c' escape '#'`, "true"},
		{`select 'abc' like 'a#%c' escape '#'`, "false"},
		{`select 'a\c' like 'a\c' escape ''`, "true"},
		{`select 'a#c' like 'a##c' escape '#'`, "true"},
		{`select 'AB_' ilike 'ab!_' escape '!'`, "true"},
		{`select 'ab' not like 'a!b' escape '!'`, "false"},
		{`select like_escape('a#%b\c', '#')`, `a\%b\\c`},
		{`select string_agg((s like p escape e)::text, ',' order by id) from le`, "true,false,true"},
		{`select count(*) from le where s like 'a!%' escape '!'`, "1"},
	}
	for _, c := range cases {
		if got := fmt.Sprint(exec(t, d, c.q).Rows[0][0]); got != c.want {
			t.Errorf("%s = %s, want %s", c.q, got, c.want)
		}
	}
	res, err := d.Exec(`select count(*) from le where s like $1 escape $2`, "a!%", "!")
	if err != nil || fmt.Sprint(res.Rows[0][0]) != "1" {
		t.Errorf("parameter escape: %v, %v", res, err)
	}
	if v := exec(t, d, `select 'x' like 'x' escape null`).Rows[0][0]; v != nil {
		t.Errorf("NULL escape: %v", v)
	}
	for q, want := range map[string]string{
		`select 'abc' like 'a#' escape '#'`: "must not end with escape character",
		`select 'a' like 'a' escape 'ab'`:   "invalid escape string",
	} {
		if msg := execErr(t, d, q); !strings.Contains(msg, want) {
			t.Errorf("%s: %q, want %q", q, msg, want)
		}
	}
}
