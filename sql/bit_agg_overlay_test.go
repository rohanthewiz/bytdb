package sql

// N-067: the bit_and / bit_or / bit_xor aggregates over integers and bit
// strings, and overlay() over text, bit strings and bytea. Expected
// values are Postgres's documented examples where it has them.

import (
	"bytes"
	"fmt"
	"strings"
	"testing"

	"github.com/rohanthewiz/bytdb"
)

func TestBitAggregates(t *testing.T) {
	d := openDB(t)
	exec(t, d, `create table b (id int primary key, i int, x bit(4), v varbit, g int)`)
	exec(t, d, `insert into b values (1, 12, B'1100', B'101', 1), (2, 10, B'1010', B'111', 1),
		(3, 6, B'0110', B'1', 2), (4, null, null, null, 2)`)
	cases := []struct {
		q     string
		types []bytdb.ColType
		want  string // fmt of the rows
	}{
		// 12 & 10 & 6 = 0, 12 | 10 | 6 = 14, 12 ^ 10 ^ 6 = 0; NULLs skipped.
		{`select bit_and(i), bit_or(i), bit_xor(i) from b`,
			[]bytdb.ColType{bytdb.TInt, bytdb.TInt, bytdb.TInt}, "[[0 14 0]]"},
		{`select bit_and(x), bit_or(x), bit_xor(x) from b`,
			[]bytdb.ColType{bytdb.TBit, bytdb.TBit, bytdb.TBit}, "[[0000 1110 0000]]"},
		{`select g, bit_and(i), bit_or(x), bit_xor(i) from b group by g order by g`,
			[]bytdb.ColType{bytdb.TInt, bytdb.TInt, bytdb.TBit, bytdb.TInt}, "[[1 8 1110 6] [2 6 0110 6]]"},
		// Over no non-NULL input the result is NULL.
		{`select bit_and(i), bit_or(x) from b where id = 4`,
			[]bytdb.ColType{bytdb.TInt, bytdb.TBit}, "[[<nil> <nil>]]"},
		// bit varying input aggregates as bit, Postgres's result type.
		{`select bit_and(v) from b where id < 3`, []bytdb.ColType{bytdb.TBit}, "[[101]]"},
		{`select bit_or(distinct i) from b`, []bytdb.ColType{bytdb.TInt}, "[[14]]"},
		{`select bit_xor(i) from b having bit_xor(i) = 0`, []bytdb.ColType{bytdb.TInt}, "[[0]]"},
		{`select bit_or(i) filter (where id > 1) from b`, []bytdb.ColType{bytdb.TInt}, "[[14]]"},
		// Negative integers fold as two's complement, as in Postgres.
		{`select bit_and(n), bit_or(n), bit_xor(n) from (values (-1), (5), (-8)) v(n)`,
			[]bytdb.ColType{bytdb.TInt, bytdb.TInt, bytdb.TInt}, "[[0 -1 2]]"}, // -1|x is -1; -1^5^-8 is 2
	}
	for _, c := range cases {
		res := exec(t, d, c.q)
		if fmt.Sprint(res.Types) != fmt.Sprint(c.types) || fmt.Sprint(res.Rows) != c.want {
			t.Errorf("%s: %v %v, want %v %s", c.q, res.Types, res.Rows, c.types, c.want)
		}
		if info := describe(t, d, c.q); fmt.Sprint(info.Types) != fmt.Sprint(c.types) {
			t.Errorf("Describe %s: %v, want %v", c.q, info.Types, c.types)
		}
	}
	for _, c := range []struct{ q, err string }{
		{`select bit_or(v) from b`, "cannot OR bit strings of different sizes"},
		{`select bit_and('x'::text) from b`, "function bit_and(text) does not exist"},
		{`select bit_xor(1.5) from b`, "function bit_xor(numeric) does not exist"},
		{`select bit_or(true) from b`, "function bit_or(boolean) does not exist"},
	} {
		if _, err := d.Exec(c.q); err == nil || !strings.Contains(err.Error(), c.err) {
			t.Errorf("%s: %v, want %q", c.q, err, c.err)
		}
	}
}

func TestOverlay(t *testing.T) {
	d := openDB(t)
	cases := []struct {
		q    string
		typ  bytdb.ColType
		want string
	}{
		{`select overlay('Txxxxas' placing 'hom' from 2 for 4)`, bytdb.TString, "Thomas"},
		{`select overlay('Txxxxas' placing 'hom' from 2)`, bytdb.TString, "Thomxas"},
		{`select overlay('abcdef' placing 'X' from 3 for 0)`, bytdb.TString, "abXcdef"},
		{`select overlay('abcdef' placing 'X' from 3 for -1)`, bytdb.TString, "abXbcdef"},
		{`select overlay('abcdef' placing 'X' from 10)`, bytdb.TString, "abcdefX"},
		{`select overlay('abcdef' placing '' from 2 for 2)`, bytdb.TString, "adef"},
		{`select overlay('héllo' placing 'X' from 2 for 1)`, bytdb.TString, "hXllo"},
		// The ordinary call form, as Postgres 14+ accepts.
		{`select overlay('héllo', 'X', 2, 1)`, bytdb.TString, "hXllo"},
		{`select overlay(B'01010101010101010' placing B'11111' from 2 for 3)`, bytdb.TBit, "0111110101010101010"},
		{`select overlay(B'0101' placing '11' from 2)`, bytdb.TBit, "0111"},
	}
	for _, c := range cases {
		res := exec(t, d, c.q)
		if res.Types[0] != c.typ || res.Rows[0][0] != c.want {
			t.Errorf("%s: %v %v, want %v %q", c.q, res.Types, res.Rows, c.typ, c.want)
		}
	}
	// bytea, with a typed and an untyped replacement.
	exec(t, d, `create table y (id int primary key, a bytea)`)
	exec(t, d, `insert into y values (1, '\x1234567890')`)
	for _, q := range []string{
		`select overlay(a placing '\x0203' from 2 for 3) from y`,
		`select overlay('\x1234567890'::bytea placing '\x0203'::bytea from 2 for 3)`,
	} {
		res := exec(t, d, q)
		if b, ok := res.Rows[0][0].([]byte); !ok || !bytes.Equal(b, []byte{0x12, 0x02, 0x03, 0x90}) || res.Types[0] != bytdb.TBytes {
			t.Errorf("%s: %v %x", q, res.Types, res.Rows)
		}
	}
	for _, c := range []struct{ q, err string }{
		{`select overlay('abc' placing 'x' from 0)`, "negative substring length not allowed"},
		{`select overlay(1 placing 'x' from 1)`, "function overlay(bigint, unknown, bigint) does not exist"},
		{`select overlay('abc' placing 'x')`, "syntax error"},
	} {
		if _, err := d.Exec(c.q); err == nil || !strings.Contains(err.Error(), c.err) {
			t.Errorf("%s: %v, want %q", c.q, err, c.err)
		}
	}
}
