package sql

// N-057: the ^ exponentiation operator — its precedence and
// associativity, its two versions (numeric and double precision) and
// how operands resolve between them, its refusals, and its column name.

import (
	"fmt"
	"reflect"
	"strings"
	"testing"

	"github.com/rohanthewiz/bytdb"
)

func TestPowOperator(t *testing.T) {
	d := openDB(t)
	exec(t, d, `create table p (id int primary key, n numeric, f float8, i int, s text, m money)`)
	exec(t, d, `insert into p values (1, 2.5, 2.5, 3, 'x', 1)`)
	cases := []struct {
		q    string
		typ  bytdb.ColType
		want string // fmt rendering of the one value
	}{
		// Precedence: tighter than * / %, looser than unary minus, and
		// left-associative.
		{`select 2 ^ 3`, bytdb.TFloat, "8"},
		{`select 2^3`, bytdb.TFloat, "8"},
		{`select 2 ^ 3 ^ 2`, bytdb.TFloat, "64"},
		{`select 2 * 3 ^ 2`, bytdb.TFloat, "18"},
		{`select 3 ^ 2 * 2`, bytdb.TFloat, "18"},
		{`select 2 ^ 3 % 5`, bytdb.TFloat, "3"},
		{`select 1 + 2 ^ 2`, bytdb.TFloat, "5"},
		{`select -2 ^ 2`, bytdb.TFloat, "4"},
		{`select 2 ^ -1`, bytdb.TFloat, "0.5"},
		{`select 2 ^ 2::numeric`, bytdb.TNumeric, "4.0000000000000000"},
		// Versions: numeric when a numeric operand is present and no
		// float one, float8 otherwise (integer ^ integer included). The
		// numeric results are power()'s, Postgres's numeric_power
		// scales: at least 16 significant digits.
		{`select 2.5::numeric ^ 2`, bytdb.TNumeric, "6.2500000000000000"},
		{`select 2.0 ^ -1`, bytdb.TNumeric, "0.5000000000000000"},
		{`select 2 ^ 0.5`, bytdb.TNumeric, "1.4142135623730950"},
		{`select 2::float8 ^ 0.5`, bytdb.TFloat, "1.4142135623730951"},
		{`select 2.5 ^ 2::float8`, bytdb.TFloat, "6.25"},
		{`select '2' ^ 3`, bytdb.TFloat, "8"},
		{`select 2.5 ^ '2'`, bytdb.TNumeric, "6.2500000000000000"},
		{`select 'NaN'::numeric ^ 2`, bytdb.TNumeric, "NaN"},
		{`select null ^ 2`, bytdb.TFloat, "<nil>"},
		{`select 2 ^ null`, bytdb.TFloat, "<nil>"},
		// Columns of each numeric type.
		{`select n ^ 2 from p`, bytdb.TNumeric, "6.2500000000000000"},
		{`select f ^ 2 from p`, bytdb.TFloat, "6.25"},
		{`select i ^ 2 from p`, bytdb.TFloat, "9"},
		{`select n ^ i from p`, bytdb.TNumeric, "15.625000000000000"},
		{`select f ^ n from p`, bytdb.TFloat, "9.882117688026186"},
		// The same as power() for the same operands, always.
		{`select (2.5 ^ 3) = power(2.5, 3)`, bytdb.TBool, "true"},
		{`select (7 ^ 0.25) = power(7, 0.25)`, bytdb.TBool, "true"},
	}
	for _, c := range cases {
		res := exec(t, d, c.q)
		if len(res.Types) != 1 || res.Types[0] != c.typ {
			t.Errorf("%s: types %v, want %v", c.q, res.Types, c.typ)
		}
		if got := renderVal(res.Rows[0][0]); got != c.want {
			t.Errorf("%s: %s, want %s", c.q, got, c.want)
		}
	}
	// Like Postgres, the column is ?column?, not "power".
	if res := exec(t, d, `select 2 ^ 3`); res.Cols[0] != "?column?" {
		t.Errorf("column name %q", res.Cols[0])
	}
	// A filter over ^ evaluates per row.
	if res := exec(t, d, `select id from p where i ^ 2 = 9`); len(res.Rows) != 1 {
		t.Errorf("where i ^ 2 = 9: %v", res.Rows)
	}
	for _, c := range []struct{ q, err string }{
		{`select 0 ^ -1`, "zero raised to a negative power is undefined"},
		{`select (-8) ^ 0.5`, "a negative number raised to a non-integer power yields a complex result"},
		{`select (-8)::float8 ^ 0.5`, "a negative number raised to a non-integer power yields a complex result"},
		{`select s ^ 2 from p`, "operator does not exist: text ^ bigint"},
		{`select m ^ 2 from p`, "operator does not exist: money ^ bigint"},
		{`select 2 ^ interval '1 day'`, "operator does not exist: bigint ^ interval"},
		{`select 2 ^`, "syntax error"},
	} {
		if _, err := d.Exec(c.q); err == nil || !strings.Contains(err.Error(), c.err) {
			t.Errorf("%s: %v, want %q", c.q, err, c.err)
		}
	}
	// Describe agrees with execution, and a placeholder operand takes
	// the chosen version's type.
	for _, c := range []struct {
		q      string
		params []bytdb.ColType
		types  []bytdb.ColType
	}{
		{`select n ^ 2, f ^ 2, i ^ 2, n ^ i from p`, nil,
			[]bytdb.ColType{bytdb.TNumeric, bytdb.TFloat, bytdb.TFloat, bytdb.TNumeric}},
		{`select 2.5 ^ $1`, []bytdb.ColType{bytdb.TNumeric}, []bytdb.ColType{bytdb.TNumeric}},
		{`select $1 ^ 2`, []bytdb.ColType{bytdb.TFloat}, []bytdb.ColType{bytdb.TFloat}},
	} {
		info := describe(t, d, c.q)
		if !reflect.DeepEqual(info.Types, c.types) {
			t.Errorf("Describe %s: types %v, want %v", c.q, info.Types, c.types)
		}
		if c.params != nil && !reflect.DeepEqual(info.Params, c.params) {
			t.Errorf("Describe %s: params %v, want %v", c.q, info.Params, c.params)
		}
	}
}

// renderVal is fmt's rendering of a result value (a Decimal prints its
// text, NULL prints <nil>).
func renderVal(v any) string { return fmt.Sprint(v) }
