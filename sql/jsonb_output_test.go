package sql

// N-098: jsonb's text form is Postgres's jsonb output ({"a": 1, "bb":
// 2}: spaced, keys by length then bytes, numbers as numeric prints
// them) wherever a jsonb becomes text, while the jsonb value itself
// (what a query returns to a Go caller, what equality and indexes
// compare) stays the compact canonical text. Expected texts are
// Postgres 17's for the same statements.

import (
	"reflect"
	"strings"
	"testing"

	"github.com/rohanthewiz/bytdb"
	"github.com/rohanthewiz/serr"
)

func TestJSONBOutputText(t *testing.T) {
	d := openDB(t)
	exec(t, d, `create table j (id int primary key, doc jsonb)`)
	exec(t, d, `insert into j values (1, '{"bb": 1, "a": [2, 1e3], "c": {"yy": true, "x": null}}'), (2, '{"k": -0.0}')`)

	cases := []struct {
		q    string
		want any
	}{
		// The jsonb value is the stored canonical text (a JSONB)...
		{`select doc from j where id = 1`, bytdb.JSONB(`{"a":[2,1e3],"bb":1,"c":{"x":null,"yy":true}}`)},
		// ...and its text form is Postgres's.
		{`select doc::text from j where id = 1`, `{"a": [2, 1000], "c": {"x": null, "yy": true}, "bb": 1}`},
		{`select doc::varchar from j where id = 2`, `{"k": 0.0}`},
		{`select cast(doc as text) from j where id = 2`, `{"k": 0.0}`},
		// Typed arguments of concat and format are rendered as text.
		{`select concat('d=', doc) from j where id = 2`, `d={"k": 0.0}`},
		{`select format('%s|%L', doc, doc) from j where id = 2`, `{"k": 0.0}|'{"k": 0.0}'`},
		{`select string_agg(doc::text, ';' order by id) from j`,
			`{"a": [2, 1000], "c": {"x": null, "yy": true}, "bb": 1};{"k": 0.0}`},
		// Text comparisons see the output form, as in Postgres.
		{`select count(*) from j where doc::text = '{"k": 0.0}'`, int64(1)},
		{`select count(*) from j where doc::text like '%"bb": 1}'`, int64(1)},
		// jsonb comparisons still use the canonical text: unaffected.
		{`select count(*) from j where doc = '{"k":-0.0}'`, int64(1)},
		{`select count(*) from j where doc -> 'c' = '{"yy": true, "x": null}'`, int64(1)},
	}
	for _, c := range cases {
		if got := one(t, d, c.q); !reflect.DeepEqual(got, c.want) {
			t.Errorf("%s:\n got %#v\nwant %#v", c.q, got, c.want)
		}
	}
}

// TestJSONBAssignToText: a jsonb stored into a text column is its
// output text, through every assignment route (N-080's assignment cast).
func TestJSONBAssignToText(t *testing.T) {
	d := openDB(t)
	exec(t, d, `create table src (id int primary key, doc jsonb)`)
	exec(t, d, `insert into src values (1, '{"bb": 1, "a": 2}')`)
	exec(t, d, `create table dst (id int primary key, s text)`)
	exec(t, d, `insert into dst select id, doc from src`)
	exec(t, d, `insert into dst values (2, '{"zz": [1.50], "y": 0}'::jsonb)`)
	exec(t, d, `insert into dst values (3, 'x')`)
	exec(t, d, `update dst set s = (select doc from src where id = 1) where id = 3`)
	res := exec(t, d, `select s from dst order by id`)
	want := []string{`{"a": 2, "bb": 1}`, `{"y": 0, "zz": [1.50]}`, `{"a": 2, "bb": 1}`}
	for i, w := range want {
		if got := res.Rows[i][0]; got != w {
			t.Errorf("row %d: got %#v, want %#v", i+1, got, w)
		}
	}
}

// TestJSONBUniqueDetail: a unique violation's DETAIL prints the key as
// Postgres does: Key (doc)=({"a": 1, "bb": 2}) already exists.
func TestJSONBUniqueDetail(t *testing.T) {
	d := openDB(t)
	exec(t, d, `create table u (id int primary key, doc jsonb unique)`)
	exec(t, d, `insert into u values (1, '{"bb": 2, "a": 1}')`)
	_, err := d.Exec(`insert into u values (2, '{"a": 1, "bb": 2}')`)
	if err == nil {
		t.Fatal("duplicate jsonb accepted")
	}
	var detail string
	flds := serr.SErrFromErr(err).UserFields()
	for i := 0; i+1 < len(flds); i += 2 {
		if flds[i] == "detail" {
			detail = flds[i+1]
		}
	}
	if want := `Key (doc)=({"a": 1, "bb": 2}) already exists.`; !strings.Contains(detail, want) {
		t.Errorf("detail = %q, want %q", detail, want)
	}
}
