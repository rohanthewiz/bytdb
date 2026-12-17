package sql

// N-078: a bound value keeps a declared type (TypedArg), and Describe
// types a statement under declared parameter types (DescribeParams).
// The wire server decodes a timestamptz parameter to int64 microseconds
// and a date to int64 days; untyped, those bound as bigint, so a
// function or operator over $1 failed with 42883, select $1 answered a
// number, and a timestamp inserted into a date column stored its
// microseconds as days. pgwire/typed_param_test.go drives the same
// through pgx and raw Parse/Bind messages.

import (
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/rohanthewiz/bytdb"
	"github.com/rohanthewiz/bytdb/decimal"
)

// 2024-03-05 10:30:00 UTC and its day, in their runtime forms.
const (
	n078Micros = int64(1709634600000000)
	n078Days   = int64(19787)
)

func tsArg(v any) TypedArg   { return TypedArg{Val: v, Type: bytdb.TTimestamp} }
func dateArg(v any) TypedArg { return TypedArg{Val: v, Type: bytdb.TDate} }

func execArgs(t *testing.T, d *DB, q string, args ...any) *Result {
	t.Helper()
	res, err := d.Exec(q, args...)
	if err != nil {
		t.Fatalf("Exec(%q): %v", q, err)
	}
	return res
}

// cellText renders a result cell for comparison.
func cellText(v any) string {
	switch x := v.(type) {
	case decimal.Decimal:
		return x.String()
	case float64:
		return strconv.FormatFloat(x, 'f', -1, 64)
	case bool:
		return strconv.FormatBool(x)
	case int64:
		return strconv.FormatInt(x, 10)
	case string:
		return x
	case nil:
		return "NULL"
	}
	return "?"
}

// TestTypedArgExpressions is the item's own case and its relatives: a
// typed timestamp or date is a function argument, operand, cast operand
// and CASE/COALESCE branch of its type.
func TestTypedArgExpressions(t *testing.T) {
	d := openDB(t)
	uuid := [16]byte{0x55, 0x0e, 0x84, 0x00, 0xe2, 0x9b, 0x41, 0xd4,
		0xa7, 0x16, 0x44, 0x66, 0x55, 0x44, 0x00, 0x00}
	cases := []struct {
		q    string
		arg  any
		typ  bytdb.ColType
		want string
	}{
		{`select extract(epoch from $1)`, tsArg(n078Micros), bytdb.TNumeric, "1709634600.000000"},
		{`select date_part('epoch', $1)`, tsArg(n078Micros), bytdb.TFloat, "1709634600"},
		{`select extract(dow from $1)`, dateArg(n078Days), bytdb.TNumeric, "2"},
		// A date keeps its own extract (a whole-number epoch), as in Postgres.
		{`select extract(epoch from $1)`, dateArg(n078Days), bytdb.TNumeric, "1709596800"},
		{`select date_trunc('month', $1)::text`, tsArg(n078Micros), bytdb.TString, "2024-03-01 00:00:00+00"},
		{`select to_char($1, 'YYYY-MM-DD')`, tsArg(n078Micros), bytdb.TString, "2024-03-05"},
		{`select ($1 + interval '1 day')::text`, tsArg(n078Micros), bytdb.TString, "2024-03-06 10:30:00+00"},
		{`select ($1 + 1)::text`, dateArg(n078Days), bytdb.TString, "2024-03-06"},
		{`select $1::date::text`, tsArg(n078Micros), bytdb.TString, "2024-03-05"},
		{`select $1::text`, tsArg(n078Micros), bytdb.TString, "2024-03-05 10:30:00+00"},
		{`select coalesce($1, now())::text`, tsArg(n078Micros), bytdb.TString, "2024-03-05 10:30:00+00"},
		{`select case when true then $1 end::text`, dateArg(n078Days), bytdb.TString, "2024-03-05"},
		{`select $1 between '2024-01-01' and '2025-01-01'`, tsArg(n078Micros), bytdb.TBool, "true"},
		{`select extract(epoch from $1)`, tsArg(bytdb.TimestampInfinity), bytdb.TNumeric, "Infinity"},
		// A time.Time names its UTC day under a date declaration.
		{`select extract(dow from $1)`, dateArg(time.Date(2024, 3, 5, 23, 0, 0, 0, time.UTC)), bytdb.TNumeric, "2"},
		// uuid decodes to its 16 bytes, which untyped read as bytea.
		{`select $1::text`, TypedArg{Val: uuid, Type: bytdb.TUUID}, bytdb.TString, "550e8400-e29b-41d4-a716-446655440000"},
		{`select $1::text`, TypedArg{Val: "0101", Type: bytdb.TVarBit}, bytdb.TString, "0101"},
		// Self-describing kinds bind as they always did.
		{`select $1 + 1`, TypedArg{Val: 41, Type: bytdb.TInt}, bytdb.TInt, "42"},
		// A text-form declaration leaves the string untyped, so it still
		// adapts to its context: here extract reads it as a timestamp.
		{`select extract(epoch from $1)`, TypedArg{Val: "2024-03-05 10:30:00+00", Type: bytdb.TString}, bytdb.TNumeric, "1709634600.000000"},
		// A typed NULL is NULL of its type.
		{`select extract(epoch from $1)`, tsArg(nil), bytdb.TNumeric, "NULL"},
	}
	for _, c := range cases {
		res := execArgs(t, d, c.q, c.arg)
		if res.Types[0] != c.typ {
			t.Errorf("%s: typed %q, want %q", c.q, res.Types[0], c.typ)
		}
		if got := cellText(res.Rows[0][0]); got != c.want {
			t.Errorf("%s = %s (%T), want %s", c.q, got, res.Rows[0][0], c.want)
		}
	}
}

// TestTypedArgUntypedUnchanged pins that a plain int64 is still a
// bigint to the embedded API: only a TypedArg says otherwise.
func TestTypedArgUntypedUnchanged(t *testing.T) {
	d := openDB(t)
	_, err := d.Exec(`select extract(epoch from $1)`, n078Micros)
	if err == nil || !strings.Contains(err.Error(), "extract(unknown, bigint) does not exist") {
		t.Fatalf("plain int64 argument: err = %v, want 42883 over bigint", err)
	}
}

// TestTypedArgSelectItem: select $1 and RETURNING $1 report the
// declared type, not the runtime value's Go kind.
func TestTypedArgSelectItem(t *testing.T) {
	d := openDB(t)
	res := execArgs(t, d, `select $1, $2 as d, $3`, tsArg(n078Micros), dateArg(n078Days), tsArg(nil))
	want := []bytdb.ColType{bytdb.TTimestamp, bytdb.TDate, bytdb.TTimestamp}
	for i, typ := range want {
		if res.Types[i] != typ {
			t.Errorf("column %d typed %q, want %q", i, res.Types[i], typ)
		}
	}
	if got := strings.Join(res.Cols, ","); got != "?column?,d,?column?" {
		t.Errorf("columns = %q", got)
	}
	if res.Rows[0][0] != n078Micros || res.Rows[0][1] != n078Days || res.Rows[0][2] != nil {
		t.Errorf("row = %v", res.Rows[0])
	}

	exec(t, d, `create table r (id int primary key, ts timestamp)`)
	res = execArgs(t, d, `insert into r values (1, $1) returning $1, ts`, tsArg(n078Micros))
	if res.Types[0] != bytdb.TTimestamp || res.Rows[0][0] != n078Micros || res.Rows[0][1] != n078Micros {
		t.Errorf("returning: types %v row %v", res.Types, res.Rows[0])
	}
}

// TestTypedArgRawPositions: a value whose position is typed by a column
// (a comparison's value, an INSERT or SET value) converts between
// timestamp and date instead of being read in the column's unit.
// Before N-078 a timestamp stored into a date column became the year
// 4388158669, and a date into a timestamp column 1970-01-01
// 00:00:00.019787.
func TestTypedArgRawPositions(t *testing.T) {
	d := openDB(t)
	exec(t, d, `create table c (id int primary key, d date, ts timestamp)`)
	execArgs(t, d, `insert into c values (1, $1, $2)`, tsArg(n078Micros), dateArg(n078Days))
	execArgs(t, d, `insert into c values (2, $1, $2)`, dateArg(n078Days), tsArg(n078Micros))
	execArgs(t, d, `insert into c values (3, null, $1) on conflict (id) do nothing`, tsArg(bytdb.TimestampInfinity))
	execArgs(t, d, `update c set d = $1 where id = 2`, tsArg(n078Micros+86_400_000_000))
	res := exec(t, d, `select id, d::text, ts::text from c order by id`)
	want := [][]string{ // ts is a timestamp without time zone (N-124)
		{"1", "2024-03-05", "2024-03-05 00:00:00"},
		{"2", "2024-03-06", "2024-03-05 10:30:00"},
		{"3", "NULL", "infinity"},
	}
	for i, row := range res.Rows {
		for j, cell := range row {
			if got := cellText(cell); got != want[i][j] {
				t.Errorf("row %d col %d = %s, want %s", i, j, got, want[i][j])
			}
		}
	}
	// Comparisons: a timestamp against a date column compares by day,
	// a date against a timestamp column as its midnight.
	for _, c := range []struct {
		q    string
		arg  any
		want int64
	}{
		{`select count(*) from c where d = $1`, tsArg(n078Days * 86_400_000_000), 1},
		{`select count(*) from c where ts = $1`, dateArg(n078Days), 1},
		{`select count(*) from c where ts > $1`, dateArg(n078Days), 2},
		{`select count(*) from c where ts = $1`, tsArg(bytdb.TimestampInfinity), 1},
	} {
		res := execArgs(t, d, c.q, c.arg)
		if got := res.Rows[0][0]; got != c.want {
			t.Errorf("%s: %v, want %d", c.q, got, c.want)
		}
	}
}

// TestTypedArgExplain: EXPLAIN binds through the same walk.
func TestTypedArgExplain(t *testing.T) {
	d := openDB(t)
	res := execArgs(t, d, `explain select extract(epoch from $1)`, tsArg(n078Micros))
	if len(res.Rows) == 0 {
		t.Fatal("no plan")
	}
}

// TestTypedArgMismatch: a value not in its declared type's runtime form
// is refused rather than silently read as something else.
func TestTypedArgMismatch(t *testing.T) {
	d := openDB(t)
	for _, arg := range []TypedArg{
		{Val: "2024-03-05", Type: bytdb.TDate},
		{Val: 1.5, Type: bytdb.TInt},
		{Val: []byte{1, 2}, Type: bytdb.TUUID},
		{Val: "0120", Type: bytdb.TBit},
	} {
		_, err := d.Exec(`select $1`, arg)
		if err == nil || !strings.Contains(err.Error(), "does not fit its declared type") {
			t.Errorf("%#v: err = %v", arg, err)
		}
	}
}

// TestDescribeParams: declared types fix the statement's typing for
// Describe as TypedArgs of the same types do for execution.
func TestDescribeParams(t *testing.T) {
	d := openDB(t)
	exec(t, d, `create table p (id int primary key, ts timestamp)`)
	cases := []struct {
		q          string
		decl       []bytdb.ColType
		wantParams []bytdb.ColType
		wantTypes  []bytdb.ColType
	}{
		// No declaration: Describe as before.
		{`select $1`, nil, []bytdb.ColType{""}, []bytdb.ColType{bytdb.TString}},
		// An untyped placeholder doesn't decide a branch type: the column
		// is what pgx's bound timestamp executes as.
		{`select coalesce($1, now())`, nil, []bytdb.ColType{bytdb.TTimestamp}, []bytdb.ColType{bytdb.TTimestamp}},
		{`select coalesce($1, 5)`, nil, []bytdb.ColType{bytdb.TInt}, []bytdb.ColType{bytdb.TInt}},
		{`select case when true then $1 else now() end`, nil, []bytdb.ColType{bytdb.TTimestamp}, []bytdb.ColType{bytdb.TTimestamp}},
		{`select $1`, []bytdb.ColType{bytdb.TTimestamp}, []bytdb.ColType{bytdb.TTimestamp}, []bytdb.ColType{bytdb.TTimestamp}},
		{`select $1 + interval '1 day'`, []bytdb.ColType{bytdb.TTimestamp}, []bytdb.ColType{bytdb.TTimestamp}, []bytdb.ColType{bytdb.TTimestamp}},
		{`select $1 + 1`, []bytdb.ColType{bytdb.TDate}, []bytdb.ColType{bytdb.TDate}, []bytdb.ColType{bytdb.TDate}},
		// Declared text is reported but leaves the placeholder untyped.
		{`select $1`, []bytdb.ColType{bytdb.TString}, []bytdb.ColType{bytdb.TString}, []bytdb.ColType{bytdb.TString}},
		{`select extract(epoch from $1)`, []bytdb.ColType{bytdb.TString}, []bytdb.ColType{bytdb.TString}, []bytdb.ColType{bytdb.TNumeric}},
		// A declaration wins over inference; an undeclared one is inferred.
		{`select id from p where ts > $1 and id = $2`, []bytdb.ColType{bytdb.TDate},
			[]bytdb.ColType{bytdb.TDate, bytdb.TInt}, []bytdb.ColType{bytdb.TInt}},
		// LIMIT stays a placeholder Describe notes.
		{`select $1 from p limit $2`, []bytdb.ColType{bytdb.TUUID},
			[]bytdb.ColType{bytdb.TUUID, bytdb.TInt}, []bytdb.ColType{bytdb.TUUID}},
		{`insert into p values ($1, $2) returning $2`, []bytdb.ColType{"", bytdb.TDate},
			[]bytdb.ColType{bytdb.TInt, bytdb.TDate}, []bytdb.ColType{bytdb.TDate}},
	}
	for _, c := range cases {
		st, err := d.Prepare(c.q)
		if err != nil {
			t.Fatalf("Prepare(%q): %v", c.q, err)
		}
		info, err := st.DescribeParams(c.decl)
		if err != nil {
			t.Errorf("DescribeParams(%q, %v): %v", c.q, c.decl, err)
			continue
		}
		if !equalTypes(info.Params, c.wantParams) {
			t.Errorf("%s %v: params %v, want %v", c.q, c.decl, info.Params, c.wantParams)
		}
		if !equalTypes(info.Types, c.wantTypes) {
			t.Errorf("%s %v: types %v, want %v", c.q, c.decl, info.Types, c.wantTypes)
		}
	}
}

func equalTypes(a, b []bytdb.ColType) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}
