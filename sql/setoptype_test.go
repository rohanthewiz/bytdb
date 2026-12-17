package sql

// N-070: a set operation's output types are resolved across all of its
// arms, the same way at execution, in Describe, in a CTE's or view's
// static shape, and in the typed bind pass.

import (
	"fmt"
	"math"
	"reflect"
	"strings"
	"testing"

	"github.com/rohanthewiz/bytdb"
	"github.com/rohanthewiz/bytdb/decimal"
)

func TestSetOpTypesRules(t *testing.T) {
	I, N, F, S := bytdb.TInt, bytdb.TNumeric, bytdb.TFloat, bytdb.TString
	cases := []struct {
		arms [][]bytdb.ColType
		want []bytdb.ColType
		err  string
	}{
		{[][]bytdb.ColType{{I}, {I}}, []bytdb.ColType{I}, ""},
		{[][]bytdb.ColType{{I}, {N}}, []bytdb.ColType{N}, ""},
		{[][]bytdb.ColType{{N}, {I}}, []bytdb.ColType{N}, ""},
		{[][]bytdb.ColType{{N}, {F}}, []bytdb.ColType{F}, ""},
		{[][]bytdb.ColType{{F}, {N}, {I}}, []bytdb.ColType{F}, ""},
		{[][]bytdb.ColType{{I}, {S}, {N}}, []bytdb.ColType{N}, ""},
		// Text adopts the others' type, in any position, and stays
		// text only when every arm is text.
		{[][]bytdb.ColType{{S}, {I}}, []bytdb.ColType{I}, ""},
		{[][]bytdb.ColType{{S}, {S}}, []bytdb.ColType{S}, ""},
		{[][]bytdb.ColType{{S}, {bytdb.TCIText}}, []bytdb.ColType{bytdb.TCIText}, ""},
		{[][]bytdb.ColType{{bytdb.TDate}, {bytdb.TTimestamp}}, []bytdb.ColType{bytdb.TTimestamp}, ""},
		{[][]bytdb.ColType{{bytdb.TVarBit}, {bytdb.TBit}}, []bytdb.ColType{bytdb.TVarBit}, ""},
		// Columns resolve independently.
		{[][]bytdb.ColType{{I, S}, {F, S}}, []bytdb.ColType{F, S}, ""},
		{[][]bytdb.ColType{{bytdb.TBool}, {I}}, nil, "UNION types boolean and bigint cannot be matched"},
		{[][]bytdb.ColType{{bytdb.TMoney}, {N}}, nil, "UNION types money and numeric cannot be matched"},
		{[][]bytdb.ColType{{bytdb.TUUID}, {bytdb.TDate}}, nil, "UNION types uuid and date cannot be matched"},
	}
	for _, c := range cases {
		got, err := setOpTypes(c.arms, nil, true)
		if c.err != "" {
			if err == nil || err.Error() != c.err {
				t.Errorf("%v: err %v, want %q", c.arms, err, c.err)
			}
			continue
		}
		if err != nil || !reflect.DeepEqual(got, c.want) {
			t.Errorf("%v: %v %v, want %v", c.arms, got, err, c.want)
		}
	}
	// The refusal names the arm's own operation.
	if _, err := setOpTypes([][]bytdb.ColType{{I}, {I}, {bytdb.TBool}},
		[]SetOp{SetUnion, SetIntersect}, true); err == nil ||
		err.Error() != "INTERSECT types bigint and boolean cannot be matched" {
		t.Errorf("op name: %v", err)
	}
	// Non-strict (the bind pass): undetermined and mismatched columns
	// resolve to "" instead of failing; the others still resolve.
	got, err := setOpTypes([][]bytdb.ColType{{I, "", bytdb.TBool}, {N, I, I}}, nil, false)
	if err != nil || !reflect.DeepEqual(got, []bytdb.ColType{N, "", ""}) {
		t.Errorf("non-strict: %v %v", got, err)
	}
}

func TestSetOpCommonTypeExec(t *testing.T) {
	d := openDB(t)
	num := func(s string) decimal.Decimal {
		v, err := decimal.Parse(s)
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
	cases := []struct {
		q    string
		typ  bytdb.ColType
		want []any
	}{
		{`select 1 union all select 1.5`, bytdb.TNumeric, []any{num("1"), num("1.5")}},
		{`select 1.5 union all select 1`, bytdb.TNumeric, []any{num("1.5"), num("1")}},
		{`select 1::numeric union all select 2.5::float8`, bytdb.TFloat, []any{1.0, 2.5}},
		{`select 2.5::float8 union all select 1::numeric`, bytdb.TFloat, []any{2.5, 1.0}},
		{`select 1 union all select 2.5::float8`, bytdb.TFloat, []any{1.0, 2.5}},
		{`values (1), (2.5)`, bytdb.TNumeric, []any{num("1"), num("2.5")}},
		{`values (1.5::numeric), (2.5::float8)`, bytdb.TFloat, []any{1.5, 2.5}},
		{`select 'NaN'::numeric union all select 1::float8`, bytdb.TFloat, []any{math.NaN(), 1.0}},
		{`select null union all select 1`, bytdb.TInt, []any{nil, int64(1)}},
		{`select '5' union all select 1`, bytdb.TInt, []any{int64(5), int64(1)}},
		// date widens to the timestamp kind it meets: here without time
		// zone, and a timestamp to timestamptz (N-124).
		{`select date '2024-01-02' union all select timestamp '2024-01-01 10:00'`, bytdb.TTimestampNTZ,
			[]any{bytdb.DateToTimestamp(19724), int64(1704103200000000)}},
		{`select date '2024-01-02' union all select timestamptz '2024-01-01 10:00+00'`, bytdb.TTimestamp,
			[]any{bytdb.DateToTimestamp(19724), int64(1704103200000000)}},
		{`select timestamp '2024-01-02 00:00' union all select timestamptz '2024-01-01 10:00+00'`, bytdb.TTimestamp,
			[]any{bytdb.DateToTimestamp(19724), int64(1704103200000000)}},
		{`select '1'::bit union all select '101'::varbit`, bytdb.TVarBit, []any{"1", "101"}},
		// Dedup compares the converted values: 1 and 1.0 are one row
		// once both are numeric, and INTERSECT/EXCEPT match across arms.
		{`select 1 union select 1.0`, bytdb.TNumeric, []any{num("1")}},
		{`select 1 intersect select 1.0`, bytdb.TNumeric, []any{num("1")}},
		{`select 1.0 except select 1`, bytdb.TNumeric, []any{}},
		{`select x from (select 1 as x union select 1.0 union select 1.00::float8
			union select 'NaN'::numeric union select 'NaN'::float8
			union select 2.5 union select 2.50::float8) u order by x`, bytdb.TFloat,
			[]any{1.0, 2.5, math.NaN()}},
		// A derived table over VALUES carries the resolved type into
		// the outer query.
		{`select x from (values (1), (2.5)) v(x) where x > 1`, bytdb.TNumeric, []any{num("2.5")}},
		// A scalar subquery over a chain types as the resolved type.
		{`select (select 1 union select 2.5 order by 1 desc limit 1)`, bytdb.TNumeric, []any{num("2.5")}},
	}
	for _, c := range cases {
		res := exec(t, d, c.q)
		if len(res.Types) != 1 || res.Types[0] != c.typ {
			t.Errorf("%s: types %v, want %v", c.q, res.Types, c.typ)
		}
		if len(res.Rows) != len(c.want) {
			t.Errorf("%s: rows %v, want %v", c.q, res.Rows, c.want)
			continue
		}
		for i, w := range c.want {
			if !sameSetOpVal(res.Rows[i][0], w) {
				t.Errorf("%s: row %d = %T(%v), want %T(%v)", c.q, i, res.Rows[i][0], res.Rows[i][0], w, w)
			}
		}
	}
	for _, q := range []string{`select true union select 1`, `values (1), (true)`, `select 1 except select true`} {
		if _, err := d.Exec(q); err == nil || !strings.HasSuffix(err.Error(), "cannot be matched") {
			t.Errorf("%s: %v, want a cannot-be-matched refusal", q, err)
		}
	}
	// Text that does not parse as the resolved type is invalid input,
	// whichever arm it is in.
	for _, q := range []string{`select 1 union select 'a'`, `select 'a' union select 1`} {
		if _, err := d.Exec(q); err == nil || !strings.Contains(err.Error(), "invalid input syntax") {
			t.Errorf("%s: %v, want invalid input", q, err)
		}
	}
}

// sameSetOpVal compares a result value with an expected one by Go kind
// and value, NaN equal to NaN.
func sameSetOpVal(got, want any) bool {
	switch w := want.(type) {
	case float64:
		g, ok := got.(float64)
		return ok && (g == w || (math.IsNaN(g) && math.IsNaN(w)))
	case decimal.Decimal:
		g, ok := got.(decimal.Decimal)
		return ok && g.String() == w.String()
	}
	return fmt.Sprintf("%T %v", got, got) == fmt.Sprintf("%T %v", want, want)
}

// TestSetOpCommonTypeShapes: Describe, a CTE's static shape and a
// view's shape report the same resolved types that execution produces,
// so a wire client is never told one type and sent another.
func TestSetOpCommonTypeShapes(t *testing.T) {
	d := openDB(t)
	exec(t, d, `create table m (id int primary key, n numeric, f float8)`)
	exec(t, d, `create view mv as select id, n from m union all select id, f from m`)
	cases := []struct {
		q     string
		types []bytdb.ColType
	}{
		{`select 1, 'a' union select 2.5, 'b'`, []bytdb.ColType{bytdb.TNumeric, bytdb.TString}},
		{`values (1), (2.5::float8)`, []bytdb.ColType{bytdb.TFloat}},
		{`select n from m union select id from m`, []bytdb.ColType{bytdb.TNumeric}},
		{`select null union select 1`, []bytdb.ColType{bytdb.TInt}},
		{`with c as (select 1 as x union select 2.5) select x from c`, []bytdb.ColType{bytdb.TNumeric}},
		{`select x from (values (1), (2.5)) v(x)`, []bytdb.ColType{bytdb.TNumeric}},
		{`select n from mv`, []bytdb.ColType{bytdb.TFloat}},
	}
	for _, c := range cases {
		info := describe(t, d, c.q)
		if !reflect.DeepEqual(info.Types, c.types) {
			t.Errorf("Describe %s: %v, want %v", c.q, info.Types, c.types)
		}
		if res := exec(t, d, c.q); !reflect.DeepEqual(res.Types, c.types) {
			t.Errorf("Exec %s: %v, want %v", c.q, res.Types, c.types)
		}
	}
	// Describe refuses what execution refuses, before any row exists.
	st, err := d.Prepare(`select true union select $1::int`)
	if err == nil {
		_, err = st.Describe()
	}
	if err == nil || !strings.HasSuffix(err.Error(), "cannot be matched") {
		t.Errorf("Describe mismatch: %v", err)
	}
}

// TestSetOpConvertCopiesRows: converting an arm never writes into the
// rows it was given. A CTE referenced twice hands the same materialized
// rows to both references, and the second must see the CTE's values.
func TestSetOpConvertCopiesRows(t *testing.T) {
	row := []any{int64(7)}
	arm := &Result{Types: []bytdb.ColType{bytdb.TInt}, Rows: [][]any{row}}
	shared := arm.Rows
	if err := convertSetOpArm([]bytdb.ColType{bytdb.TFloat}, arm); err != nil {
		t.Fatal(err)
	}
	if arm.Rows[0][0] != 7.0 || arm.Types[0] != bytdb.TFloat {
		t.Fatalf("converted: %v %v", arm.Rows, arm.Types)
	}
	if row[0] != int64(7) || shared[0][0] != int64(7) {
		t.Fatalf("source rows changed: %v %v", row, shared)
	}
	d := openDB(t)
	res := exec(t, d, `with c as (select 1 as x) select x from c union all select 2.5
		union all select x from c`)
	if len(res.Rows) != 3 || res.Types[0] != bytdb.TNumeric {
		t.Fatalf("cte twice: %v %v", res.Types, res.Rows)
	}
	for _, r := range res.Rows {
		if _, ok := r[0].(decimal.Decimal); !ok {
			t.Errorf("cte twice: %T(%v) is not numeric", r[0], r[0])
		}
	}
}
