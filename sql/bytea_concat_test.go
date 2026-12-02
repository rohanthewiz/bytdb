package sql

import (
	"bytes"
	"testing"

	"github.com/rohanthewiz/bytdb"
)

// TestByteaConcat: bytea || bytea joins the bytes and is bytea, as
// Postgres's byteacat; it concatenated the two values' hex text before
// (N-095). An untyped literal or NULL beside a bytea reads as bytea,
// and a typed text operand makes it text concatenation of the bytea's
// text form, both as in Postgres 17.
func TestByteaConcat(t *testing.T) {
	d := openDB(t)
	exec(t, d, `create table bt (id int primary key, b bytea)`)
	exec(t, d, `insert into bt values (1, '\x01'), (2, '\xff00')`)
	cases := []struct {
		q    string
		want any
		typ  bytdb.ColType
	}{
		{`select '\x01'::bytea || '\x02'::bytea`, []byte{1, 2}, bytdb.TBytes},
		{`select b || b from bt where id = 2`, []byte{0xff, 0, 0xff, 0}, bytdb.TBytes},
		{`select b || '\x02'::bytea || b from bt where id = 1`, []byte{1, 2, 1}, bytdb.TBytes},
		{`select '\x01'::bytea || 'a'`, []byte{1, 'a'}, bytdb.TBytes},
		{`select 'abc' || '\x01'::bytea`, []byte{'a', 'b', 'c', 1}, bytdb.TBytes},
		{`select '\x01'::bytea || null`, nil, bytdb.TBytes},
		{`select '\x01'::bytea || 'a'::text`, `\x01a`, bytdb.TString},
		{`select 'a'::text || '\x01'::bytea`, `a\x01`, bytdb.TString},
		{`select pg_typeof(b || b) from bt where id = 1`, "bytea", bytdb.TString},
	}
	for _, c := range cases {
		res, err := d.Exec(c.q)
		if err != nil {
			t.Errorf("%s: %v", c.q, err)
			continue
		}
		got := res.Rows[0][0]
		if gb, ok := got.([]byte); ok {
			if wb, ok := c.want.([]byte); !ok || !bytes.Equal(gb, wb) {
				t.Errorf("%s = %x, want %v", c.q, gb, c.want)
			}
		} else if got != c.want {
			t.Errorf("%s = %v (%T), want %v", c.q, got, got, c.want)
		}
		if res.Types[0] != c.typ {
			t.Errorf("%s: type %s, want %s", c.q, res.Types[0], c.typ)
		}
	}
	// The stored values are untouched: || builds a new slice.
	res := exec(t, d, `select b || '\x02'::bytea, b from bt where id = 1`)
	if !bytes.Equal(res.Rows[0][1].([]byte), []byte{1}) {
		t.Errorf("operand changed: %x", res.Rows[0][1])
	}
	// A placeholder beside a bytea is bytea, bound as bytes or as text.
	s := d.NewSession()
	for _, arg := range []any{[]byte{2}, `\x02`} {
		res, err := s.Exec(`select '\x01'::bytea || $1`, arg)
		if err != nil {
			t.Fatalf("bytea || $1 (%T): %v", arg, err)
		}
		if got, ok := res.Rows[0][0].([]byte); !ok || !bytes.Equal(got, []byte{1, 2}) {
			t.Errorf("bytea || $1 (%T) = %v (%T), want \\x0102", arg, res.Rows[0][0], res.Rows[0][0])
		}
	}
	st, err := d.Prepare(`select '\x01'::bytea || $1`)
	if err != nil {
		t.Fatal(err)
	}
	info, err := st.Describe()
	if err != nil {
		t.Fatal(err)
	}
	if info.Params[0] != bytdb.TBytes || info.Types[0] != bytdb.TBytes {
		t.Errorf("Describe: params %v types %v, want bytea", info.Params, info.Types)
	}
	if _, err := d.Exec(`select '\x01'::bytea || 5`); err == nil {
		t.Errorf("bytea || integer: want operator does not exist")
	}
}
