package sql

import (
	"reflect"
	"strings"
	"testing"

	"github.com/rohanthewiz/bytdb"
)

// TestSubscripts: a[i] on a text[] (1-based) and on the catalog's
// vector (0-based) and int-array columns, with Postgres's NULL for an
// index out of bounds or NULL (N-097). Every subscript was refused with
// "array subscripts are not supported", so psql 17's \df name argtype,
// which joins on p.proargtypes[0], failed.
func TestSubscripts(t *testing.T) {
	d := openDB(t)
	exec(t, d, `create table at (id int primary key, a text[], s text)`)
	exec(t, d, `insert into at values (1, '{x,y,NULL}', 'x')`)
	exec(t, d, `create table c (id int primary key, p int references at (id))`)
	cases := []struct {
		q     string
		want  []any
		types []bytdb.ColType
	}{
		{`select (array['a','b'])[1], (array['a','b'])[3], (array['a'])[null], ('{x,y}'::text[])[2]`,
			[]any{"a", nil, nil, "y"}, []bytdb.ColType{bytdb.TString, bytdb.TString, bytdb.TString, bytdb.TString}},
		{`select a[1], a[2], a[3], a[0], a[id], a['2'], a[1.6] from at`,
			[]any{"x", "y", nil, nil, "x", "y", "y"}, nil},
		// A constructor's element type comes back: (array[1,2])[1] + 1.
		{`select (array[1, 2])[1] + 1, (array[date '2024-01-01'])[1] + 1`,
			[]any{int64(2), int64(19724)}, []bytdb.ColType{bytdb.TInt, bytdb.TDate}},
		// The catalog's vectors are 0-based, its int2[] columns 1-based.
		{`select proargtypes[0], proargtypes[1], proargtypes[5] from pg_proc where proname = 'left'`,
			[]any{int64(25), int64(23), nil}, []bytdb.ColType{bytdb.TInt, bytdb.TInt, bytdb.TInt}},
		{`select indkey[0] from pg_index where indrelid = 'at'::regclass`, []any{int64(1)}, nil},
		{`select conkey[1], confkey[1] from pg_constraint where contype = 'f'`, []any{int64(2), int64(1)}, nil},
		{`select t.typname::text from pg_proc p join pg_type t on t.oid = p.proargtypes[0] where p.proname = 'left'`,
			[]any{"text"}, nil},
	}
	for _, c := range cases {
		res, err := d.Exec(c.q)
		if err != nil {
			t.Errorf("%s: %v", c.q, err)
			continue
		}
		if !reflect.DeepEqual(res.Rows[0], c.want) {
			t.Errorf("%s = %v, want %v", c.q, res.Rows[0], c.want)
		}
		if c.types != nil && !reflect.DeepEqual(res.Types, c.types) {
			t.Errorf("%s: types %v, want %v", c.q, res.Types, c.types)
		}
	}
	for q, want := range map[string]string{
		`select s[1] from at`:    "cannot subscript type text because it does not support subscripting",
		`select ('x'::text)[1]`:  "cannot subscript type text because it does not support subscripting",
		`select a[true] from at`: "array subscript must have type integer",
		`select a['x'] from at`:  "invalid input syntax",
		`select (1)[1]`:          "cannot subscript type bigint",
	} {
		if _, err := d.Exec(q); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: %v, want %q", q, err, want)
		}
	}
	// A placeholder index binds as an integer.
	st, err := d.Prepare(`select a[$1] from at`)
	if err != nil {
		t.Fatal(err)
	}
	info, err := st.Describe()
	if err != nil {
		t.Fatal(err)
	}
	if info.Params[0] != bytdb.TInt || info.Types[0] != bytdb.TString {
		t.Errorf("a[$1]: params %v types %v", info.Params, info.Types)
	}
}
