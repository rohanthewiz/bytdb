package sql

import (
	"reflect"
	"strings"
	"testing"

	"github.com/rohanthewiz/bytdb"
)

// TestLikeOperatorSpellings: ~~, !~~, ~~* and !~~* are LIKE, NOT LIKE,
// ILIKE and NOT ILIKE, read as one operator each the way Postgres's
// lexer reads the longest operator (N-096). '~~' lexed as ~ followed by
// a bitwise-NOT prefix before, so 'a' ~~ 'a' failed as a cast to int.
func TestLikeOperatorSpellings(t *testing.T) {
	d := openDB(t)
	exec(t, d, `create table l (id int primary key, s text)`)
	exec(t, d, `insert into l values (1, 'apple'), (2, 'Apricot'), (3, 'banana'), (4, null)`)
	cases := []struct {
		q    string
		want [][]any
	}{
		{`select 'a' ~~ 'a', 'abc' !~~ 'a%', 'ABC' ~~* 'a%', 'ABC' !~~* 'a%', 'abc'~~'a_c'`,
			[][]any{{true, false, true, false, true}}},
		// ~~ binds looser than ||, as LIKE does.
		{`select 'a' || 'b' ~~ 'ab'`, [][]any{{true}}},
		{`select 'x' ~~ any (array['a%', 'x%']), 'x' !~~ all (array['a%', 'b%'])`, [][]any{{true, true}}},
		{`select null ~~ 'a', 'a' ~~ null`, [][]any{{nil, nil}}},
		{`select id from l where s ~~ 'ap%' order by id`, [][]any{{int64(1)}}},
		{`select id from l where s ~~* 'ap%' order by id`, [][]any{{int64(1)}, {int64(2)}}},
		{`select id from l where s !~~ 'ap%' order by id`, [][]any{{int64(2)}, {int64(3)}}},
		{`select id from l where s !~~* 'ap%' order by id`, [][]any{{int64(3)}}},
		// The same plan as LIKE: Postgres prints LIKE as ~~ in EXPLAIN.
		{`select count(*) from l where s ~~ 'a%' and s like 'a%'`, [][]any{{int64(1)}}},
	}
	for _, c := range cases {
		res, err := d.Exec(c.q)
		if err != nil {
			t.Errorf("%s: %v", c.q, err)
			continue
		}
		if !reflect.DeepEqual(res.Rows, c.want) {
			t.Errorf("%s = %v, want %v", c.q, res.Rows, c.want)
		}
	}
	// The bitwise-NOT prefix still works when spaced or alone.
	if res := exec(t, d, `select ~ ~5, ~5`); !reflect.DeepEqual(res.Rows, [][]any{{int64(5), int64(-6)}}) {
		t.Errorf("~ ~5, ~5 = %v", res.Rows)
	}
}

// TestByteaLike: bytea LIKE and NOT LIKE match byte by byte (Postgres's
// bytealike); an untyped pattern beside a bytea is bytea input, and
// bytea ILIKE, the regex operators and bytea LIKE text are refused at
// prepare time with Postgres's operator-does-not-exist error. Found
// when the N-096 lexer fix let the catalog generator probe bytea ~~.
func TestByteaLike(t *testing.T) {
	d := openDB(t)
	exec(t, d, `create table bt (id int primary key, b bytea)`)
	exec(t, d, `create index bt_b on bt (b)`)
	exec(t, d, `insert into bt values (1, 'abc'), (2, '\xff00'), (3, null), (4, 'abd'), (5, 'b')`)
	cases := []struct {
		q    string
		want [][]any
	}{
		{`select '\x616263'::bytea ~~ 'a%'::bytea, 'abc'::bytea like 'a_c'::bytea, 'abc'::bytea !~~ 'b%'::bytea, 'abc'::bytea like null`,
			[][]any{{true, true, true, nil}}},
		{`select 'abc' like 'a%'::bytea`, [][]any{{true}}},
		// _ is one byte, not one UTF-8 character.
		{`select '\xff00'::bytea like '__'::bytea, '\xc3a9'::bytea like '_'::bytea`, [][]any{{true, false}}},
		{`select id from bt where b like 'ab%' order by id`, [][]any{{int64(1)}, {int64(4)}}},
		{`select id from bt where b not like 'ab%' order by id`, [][]any{{int64(2)}, {int64(5)}}},
		{`select id from bt where b ~~ 'a_d'`, [][]any{{int64(4)}}},
	}
	for _, c := range cases {
		res, err := d.Exec(c.q)
		if err != nil {
			t.Errorf("%s: %v", c.q, err)
			continue
		}
		if !reflect.DeepEqual(res.Rows, c.want) {
			t.Errorf("%s = %v, want %v", c.q, res.Rows, c.want)
		}
	}
	for q, want := range map[string]string{
		`select '\x01'::bytea ~~* '\x01'::bytea`: "operator does not exist: bytea ~~* bytea",
		`select '\x01'::bytea ilike 'a'`:         "operator does not exist: bytea ~~* unknown",
		`select 'a' ~ '\x01'::bytea`:             "operator does not exist: unknown ~ bytea",
		`select '\x01'::bytea like 'a'::text`:    "operator does not exist: bytea ~~ text",
		`select id from bt where b ilike 'a%'`:   "operator does not exist: bytea ~~* unknown",
		`select id from bt where b ~ 'a'`:        "operator does not exist: bytea ~ unknown",
	} {
		_, err := d.Exec(q)
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: %v, want %q", q, err, want)
		}
	}
	// A placeholder pattern beside a bytea describes as bytea.
	st, err := d.Prepare(`select id from bt where b like $1`)
	if err != nil {
		t.Fatal(err)
	}
	info, err := st.Describe()
	if err != nil {
		t.Fatal(err)
	}
	if info.Params[0] != bytdb.TBytes {
		t.Errorf("b like $1: $1 described as %q, want bytea", info.Params[0])
	}
	res, err := d.NewSession().Exec(`select id from bt where b like $1 order by id`, []byte("ab%"))
	if err != nil || !reflect.DeepEqual(res.Rows, [][]any{{int64(1)}, {int64(4)}}) {
		t.Errorf("b like $1: %v %v", res, err)
	}
}
