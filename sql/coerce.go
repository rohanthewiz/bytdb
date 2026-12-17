package sql

// coerce.go: Postgres-style adaptation of quoted literals. Postgres
// treats a quoted literal as untyped and coerces it to the type its
// context demands ('2' compares and inserts as an integer against an
// int column). The parser reads every quoted literal as a string — it
// has no catalog — so the conversion happens after parsing: coerceLit
// below is the conversion itself, and the typed bind pass
// (typecheck.go) decides where it applies. That pass replaced
// coerceLiterals, which converted literals only in a top-level
// statement's simple predicates (deep-look D-23); the plan's rule was to
// remove it rather than keep two passes that both claim to type
// literals, since that is how the gaps arose.

import (
	"encoding/hex"
	"strconv"
	"strings"
	"time"

	"github.com/rohanthewiz/bytdb"
	"github.com/rohanthewiz/bytdb/interval"
	"github.com/rohanthewiz/serr"
)

// coerceLitCol is coerceLit for a value bound for column c. Interval
// text is the one input a column reads differently from its bare type
// (N-053): a type modifier decides a bare number's unit ('5' is five
// minutes in an interval minute column), so it is parsed with the
// modifier rather than converted by type alone.
func coerceLitCol(v any, c *bytdb.Column) (any, error) {
	if c.Type == bytdb.TInterval && c.IntervalTypmod != 0 {
		if s, ok := v.(string); ok {
			return interval.ParseTypmod(s, c.IntervalTypmod)
		}
	}
	return coerceLit(v, c.Type)
}

// moneyAssign converts a constant assigned to money (N-053): an integer
// or numeric is whole units, as Postgres's int-to-money and
// numeric-to-money casts read it (5 is $5.00, 1.255 is $1.26), text is
// money text, and a float has no cast. The result is the runtime value,
// cents. It is only for values that are still SQL constants or typed
// integers being assigned — never for an already-evaluated money value,
// which is an int64 of cents too and must not be multiplied again
// (coerceLit, which runtime paths call, leaves numbers alone for that
// reason).
func moneyAssign(v any) (any, error) {
	switch x := v.(type) {
	case int64:
		return bytdb.MoneyFromInt(x)
	case bytdb.Decimal:
		return bytdb.MoneyFromDecimal(x)
	case float64:
		return nil, serr.New("cannot cast type double precision to money")
	}
	return coerceLit(v, bytdb.TMoney)
}

// coerceLitStyle is coerceLit with interval text read under the
// session's IntervalStyle st (N-069 (2)): under sql_standard, '-1
// 2:03:04' is -1 day -02:03:04, as Postgres's interval_in reads it in
// that session. Every other type, and every other style, reads as
// coerceLit does. Callers that can see the session use this one, so
// that what the session prints as interval text reads back the same;
// the rest (stored defaults, IN-list keys already coerced by the typer)
// keep the postgres reading, which no session can change.
func coerceLitStyle(v any, t bytdb.ColType, st interval.Style) (any, error) {
	if t == bytdb.TInterval && st == interval.StyleSQLStandard {
		if s, ok := v.(string); ok {
			return interval.ParseTypmodStyle(s, interval.NoTypmod, st)
		}
	}
	return coerceLit(v, t)
}

// coerceLit converts a string value to a non-string column type's
// value kind, per Postgres literal syntax. Non-strings and string
// columns pass through. A bound time.Time converts here too — only
// the column type can say whether it means timestamp micros or date
// days.
func coerceLit(v any, t bytdb.ColType) (any, error) {
	if tv, ok := v.(time.Time); ok {
		switch t {
		case bytdb.TTimestamp, bytdb.TTimestampNTZ:
			// A time.Time is an instant; a timestamp without time zone
			// takes its UTC clock, as the engine's coerce does (N-124).
			return tv.UnixMicro(), nil
		case bytdb.TDate:
			u := tv.UTC()
			return time.Date(u.Year(), u.Month(), u.Day(), 0, 0, 0, 0, time.UTC).Unix() / 86400, nil
		}
		return v, nil // any other column type: the engine's coercion reports it
	}
	s, ok := v.(string)
	if !ok {
		return v, nil
	}
	switch t {
	case bytdb.TInt:
		n, err := strconv.ParseInt(strings.TrimSpace(s), 10, 64)
		if err != nil {
			return nil, serr.New("invalid input syntax for type int", "value", s)
		}
		return n, nil
	case bytdb.TFloat:
		f, err := strconv.ParseFloat(strings.TrimSpace(s), 64)
		if err != nil {
			return nil, serr.New("invalid input syntax for type float", "value", s)
		}
		return f, nil
	case bytdb.TNumeric:
		return bytdb.ParseDecimal(s)
	case bytdb.TBool:
		b, err := bytdb.ParseBool(s)
		if err != nil {
			return nil, serr.New("invalid input syntax for type bool", "value", s)
		}
		return b, nil
	case bytdb.TBytes:
		if strings.HasPrefix(s, `\x`) {
			b, err := hex.DecodeString(s[2:])
			if err != nil {
				return nil, serr.New("invalid input syntax for type bytea", "value", s)
			}
			return b, nil
		}
		return []byte(s), nil
	case bytdb.TTimestamp:
		return bytdb.ParseTimestamp(s)
	case bytdb.TTimestampNTZ:
		return bytdb.ParseTimestampNTZ(s) // the clock as written (N-124)
	case bytdb.TDate:
		return bytdb.ParseDate(s)
	case bytdb.TUUID:
		return bytdb.ParseUUID(s)
	case bytdb.TTextArray:
		// Canonicalize here as well as in the engine so comparisons in
		// WHERE ('{a, b}' = categories) match the stored spelling.
		return bytdb.CanonTextArray(s)
	case bytdb.TJSONB:
		// Same as TTextArray: WHERE '{"a": 1}' = doc must compare in
		// canonical spelling, not the query's; and as a JSONB, which
		// compares numbers by value (N-099).
		return canonJSONBVal(s)
	case bytdb.TInterval:
		return bytdb.ParseInterval(s)
	case bytdb.TMoney:
		return bytdb.ParseMoney(s)
	case bytdb.TCIText:
		return bytdb.CIText(s), nil
	case bytdb.TBit, bytdb.TVarBit:
		// No length here: a comparison takes the bits as written, and a
		// column write enforces its own (bit(n) exactly, varbit(n) at most).
		return bytdb.ParseBits(s)
	}
	return s, nil
}
