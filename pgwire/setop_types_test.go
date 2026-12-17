package pgwire_test

// N-070 over the wire: a set operation's arms resolve to one common
// column type, so every row matches the type the RowDescription
// announced. Before, the output column took the first arm's type and a
// later arm's row of another type failed in the encoder ("result value
// does not match its column type", XX000) after the first row had
// already gone out.

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"
)

func TestSetOpCommonTypeOverWire(t *testing.T) {
	ctx := context.Background()
	c := connect(t, startServer(t))
	const (
		oidInt8    = 20
		oidFloat8  = 701
		oidNumeric = 1700
		oidTS      = 1184
		oidTSNTZ   = 1114 // timestamp without time zone (N-124)
	)
	cases := []struct {
		q    string
		oid  uint32
		want []string // text of each row's one column, in order
	}{
		{`select 1 union all select 1.5`, oidNumeric, []string{"1", "1.5"}},
		{`select 1::numeric union all select 2.5::float8`, oidFloat8, []string{"1", "2.5"}},
		{`select 2.5::float8 union all select 1::numeric`, oidFloat8, []string{"2.5", "1"}},
		{`select 1 union all select 2.5::float8`, oidFloat8, []string{"1", "2.5"}},
		{`values (1), (2.5)`, oidNumeric, []string{"1", "2.5"}},
		{`values (1.5::numeric), (2.5::float8)`, oidFloat8, []string{"1.5", "2.5"}},
		{`select null union all select 1`, oidInt8, []string{"", "1"}},
		{`select '5' union all select 1`, oidInt8, []string{"5", "1"}},
		// date widens to the timestamp kind beside it (N-124). pgx hands
		// both kinds back as a time.Time, which textOf prints in UTC.
		{`select date '2024-01-01' union all select timestamp '2024-01-01 10:00'`, oidTSNTZ,
			[]string{"2024-01-01 00:00:00+00", "2024-01-01 10:00:00+00"}},
		{`select date '2024-01-01' union all select timestamptz '2024-01-01 10:00+00'`, oidTS,
			[]string{"2024-01-01 00:00:00+00", "2024-01-01 10:00:00+00"}},
		// Resolution to float8 folds 1, 1.0 and 1.00 into one value and
		// the two NaNs into another: 3 rows, not the 4 the first arm's
		// int type gave.
		{`select x from (select 1 as x union select 1.0 union select 1.00::float8
			union select 'NaN'::numeric union select 'NaN'::float8
			union select 2.5 union select 2.50::float8) u order by x`, oidFloat8,
			[]string{"1", "2.5", "NaN"}},
	}
	for _, tc := range cases {
		// Extended protocol (Describe announces the type before any row,
		// results in binary) and the simple protocol (text).
		for _, mode := range []pgx.QueryExecMode{pgx.QueryExecModeCacheDescribe, pgx.QueryExecModeSimpleProtocol} {
			rows, err := c.Query(ctx, tc.q, mode)
			if err != nil {
				t.Fatalf("%s (mode %v): %v", tc.q, mode, err)
			}
			if got := rows.FieldDescriptions()[0].DataTypeOID; got != tc.oid {
				t.Errorf("%s (mode %v): column OID %d, want %d", tc.q, mode, got, tc.oid)
			}
			var got []string
			for rows.Next() {
				vals, err := rows.Values()
				if err != nil {
					t.Fatalf("%s (mode %v): %v", tc.q, mode, err)
				}
				got = append(got, textOf(vals[0]))
			}
			if err := rows.Err(); err != nil {
				t.Fatalf("%s (mode %v): %v", tc.q, mode, err)
			}
			if len(got) != len(tc.want) {
				t.Fatalf("%s (mode %v): rows %v, want %v", tc.q, mode, got, tc.want)
			}
			for i := range got {
				if got[i] != tc.want[i] {
					t.Errorf("%s (mode %v): row %d = %q, want %q", tc.q, mode, i, got[i], tc.want[i])
				}
			}
		}
	}

	// Arms with no common type are refused before any row, with
	// Postgres's wording and SQLSTATE.
	for _, q := range []string{`select true union select 1`, `values (1), (true)`, `select 1 except select true`} {
		_, err := c.Exec(ctx, q)
		var pe *pgconn.PgError
		if !errors.As(err, &pe) || pe.Code != "42804" {
			t.Errorf("%s: %v, want 42804", q, err)
		}
	}
}

// textOf renders a value pgx decoded (by the column's OID, from text
// or binary alike) the way the test cases spell it.
func textOf(v any) string {
	switch x := v.(type) {
	case nil:
		return ""
	case int64:
		return strconv.FormatInt(x, 10)
	case float64:
		return strconv.FormatFloat(x, 'g', -1, 64)
	case pgtype.Numeric:
		s, _ := x.Value()
		return fmt.Sprint(s)
	case time.Time:
		return x.UTC().Format("2006-01-02 15:04:05+00")
	}
	return fmt.Sprintf("%T(%v)", v, v)
}
