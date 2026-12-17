package pgwire

// values.go: mapping bytdb column types and Go values onto PostgreSQL
// type OIDs and the text and binary wire formats.

import (
	"bytes"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"

	"github.com/rohanthewiz/bytdb"
	"github.com/rohanthewiz/bytdb/decimal"
	"github.com/rohanthewiz/bytdb/interval"
	"github.com/rohanthewiz/serr"
)

// PostgreSQL type OIDs (pg_type.oid) for the types this server speaks.
const (
	oidBool        = 16
	oidBytea       = 17
	oidInt8        = 20
	oidInt2        = 21
	oidInt4        = 23
	oidText        = 25
	oidFloat4      = 700
	oidFloat8      = 701
	oidDate        = 1082
	oidTimestamp   = 1114
	oidTimestamptz = 1184
	oidUUID        = 2950
	oidTextArray   = 1009 // _text: one-dimensional text[]
	oidJSON        = 114  // accepted on input; columns present as jsonb
	oidJSONB       = 3802
	oidInterval    = 1186
	oidMoney       = 790
	oidBit         = 1560
	oidVarBit      = 1562
)

// Postgres's date/time binary formats count from 2000-01-01 rather
// than the Unix epoch bytdb stores; these are the offsets between the
// two, in the respective units.
const (
	pgEpochMicros = 946684800000000
	pgEpochDays   = 10957
)

// Wire format codes.
const (
	fmtText   = 0
	fmtBinary = 1
)

// oidForType is the OID a bytdb column type presents as. Untyped
// placeholders ("" from Describe) present as text.
func oidForType(t bytdb.ColType) uint32 {
	switch t {
	case bytdb.TBool:
		return oidBool
	case bytdb.TInt:
		return oidInt8
	case bytdb.TFloat:
		return oidFloat8
	case bytdb.TBytes:
		return oidBytea
	case bytdb.TTimestamp:
		return oidTimestamptz // stored instants are UTC
	case bytdb.TTimestampNTZ:
		return oidTimestamp // timestamp without time zone (N-124)
	case bytdb.TDate:
		return oidDate
	case bytdb.TUUID:
		return oidUUID
	case bytdb.TTextArray:
		return oidTextArray
	case bytdb.TJSONB:
		return oidJSONB
	case bytdb.TNumeric:
		return oidNumeric
	case bytdb.TInterval:
		return oidInterval
	case bytdb.TMoney:
		return oidMoney
	case bytdb.TCIText:
		return bytdb.CITextOID
	case bytdb.TBit:
		return oidBit
	case bytdb.TVarBit:
		return oidVarBit
	}
	return oidText
}

// typeForOID is the bytdb column type a parameter OID decodes to (see
// decodeParamStyle), or "" for an OID this server does not type: 0
// (unspecified) and the OIDs it reads as text, varchar among them. A
// bound value travels with this type (sql.TypedArg) so that a
// timestamp, decoded to int64 microseconds, binds as a timestamp and
// not as the bigint its Go kind says (N-078). Several OIDs share a
// type, as they share a decoding: int2/int4/int8 are all TInt.
func typeForOID(oid uint32) bytdb.ColType {
	switch oid {
	case oidBool:
		return bytdb.TBool
	case oidInt2, oidInt4, oidInt8:
		return bytdb.TInt
	case oidFloat4, oidFloat8:
		return bytdb.TFloat
	case oidBytea:
		return bytdb.TBytes
	case oidText:
		return bytdb.TString
	case oidTimestamp:
		return bytdb.TTimestampNTZ // N-124: a timestamp parameter is one
	case oidTimestamptz:
		return bytdb.TTimestamp
	case oidDate:
		return bytdb.TDate
	case oidUUID:
		return bytdb.TUUID
	case oidTextArray:
		return bytdb.TTextArray
	case oidJSON, oidJSONB:
		return bytdb.TJSONB
	case oidNumeric:
		return bytdb.TNumeric
	case oidInterval:
		return bytdb.TInterval
	case oidMoney:
		return bytdb.TMoney
	case bytdb.CITextOID:
		return bytdb.TCIText
	case oidBit:
		return bytdb.TBit
	case oidVarBit:
		return bytdb.TVarBit
	}
	return ""
}

// typeSize is pg_type.typlen for RowDescription: fixed width in
// bytes, or -1 for variable.
func typeSize(t bytdb.ColType) int {
	switch t {
	case bytdb.TBool:
		return 1
	case bytdb.TInt, bytdb.TFloat, bytdb.TTimestamp, bytdb.TTimestampNTZ, bytdb.TMoney:
		return 8
	case bytdb.TDate:
		return 4
	case bytdb.TUUID, bytdb.TInterval:
		return 16
	}
	return -1
}

// formatFor resolves one position's format code from a Bind message's
// format list: none means all text, one applies to all, otherwise one
// per position.
func formatFor(formats []int, i int) int {
	switch len(formats) {
	case 0:
		return fmtText
	case 1:
		return formats[0]
	}
	return formats[i]
}

// encodeValue renders one result value (the Go kinds bytdb produces:
// int64, float64, string, bool, []byte) in the requested format. NULL
// is the caller's job (a DataRow length of -1).
//
// t is the column's declared type: the date/time and uuid types share
// runtime representations with int64 and []byte, so only the declared
// type can say whether an int64 is a count or an instant. "" (an
// untyped expression) falls through to representation-driven encoding.
func encodeValue(v any, format int, t bytdb.ColType) ([]byte, error) {
	return appendValue(nil, v, format, t)
}

// appendValue is encodeValue appending to dst, so a DataRow is built in
// one reused buffer: encodeValue returned a fresh slice per value (and
// a string first, for every text rendering), 11 allocations per row in
// binary and 16 in text (deep-look D-41).
func appendValue(dst []byte, v any, format int, t bytdb.ColType) ([]byte, error) {
	// The declared type is what the client decodes by, so a value whose
	// Go kind contradicts it would be read as something else entirely —
	// an int64 under a uuid OID, a string's bytes under int8 in binary.
	// Two contradictions have a correct answer and get it; the rest are
	// refused (XX000) rather than sent as wrong bytes (deep-look D-17).
	switch t {
	case "", bytdb.TString:
		// Text (or untyped, which is described as text): every value has
		// a text rendering, and text is what the client was told. This
		// is the "result described as text" fallback, coalesce(int, 0)
		// say, until typing describes it properly. The rendering goes
		// out in both formats — text's binary form is the same bytes —
		// where the value's own binary encoding (8 raw bytes for an
		// int64) would be read as garbage text.
		if _, ok := v.(string); !ok {
			return appendByKind(dst, v, fmtText)
		}
	case bytdb.TFloat:
		if n, ok := v.(int64); ok {
			v = float64(n) // exact for any count a float column could describe
		}
	case bytdb.TNumeric:
		// A numeric-typed expression can yield an integer at runtime (a
		// CASE whose THEN 1 is integer and whose ELSE 1.5 is numeric);
		// the integer is that numeric exactly.
		if n, ok := v.(int64); ok {
			v = decimal.FromInt64(n)
		}
	}
	if !kindFits(v, t) {
		return dst, serr.New("result value does not match its column type",
			"type", string(t), "value_type", fmt.Sprintf("%T", v))
	}
	switch t {
	case bytdb.TTimestamp, bytdb.TTimestampNTZ:
		// The binary forms of timestamp and timestamptz are the same
		// int64 count from 2000-01-01; only the text differs, by the
		// zone timestamptz prints (N-124).
		if x, ok := v.(int64); ok {
			if format == fmtText {
				if t == bytdb.TTimestampNTZ {
					return bytdb.AppendTimestampNTZ(dst, x), nil
				}
				return bytdb.AppendTimestamp(dst, x), nil
			}
			w, err := timestampToWire(x)
			if err != nil {
				return dst, err
			}
			return binary.BigEndian.AppendUint64(dst, uint64(w)), nil
		}
	case bytdb.TDate:
		if x, ok := v.(int64); ok {
			if format == fmtText {
				return bytdb.AppendDate(dst, x), nil
			}
			w, err := dateToWire(x)
			if err != nil {
				return dst, err
			}
			return binary.BigEndian.AppendUint32(dst, uint32(w)), nil
		}
	case bytdb.TUUID:
		if x, ok := v.([]byte); ok && len(x) == 16 {
			if format == fmtText {
				return bytdb.AppendUUID(dst, x), nil
			}
			return append(dst, x...), nil
		}
	case bytdb.TTextArray:
		// The stored value IS the text wire form (the canonical array
		// literal), so text format passes through; binary re-encodes as
		// Postgres's array format, which pgx requests for text[].
		if x, ok := v.(string); ok {
			if format == fmtText {
				return append(dst, x...), nil
			}
			return appendTextArrayBinary(dst, x)
		}
	case bytdb.TJSONB:
		// The stored value is the canonical compact JSON text; the wire
		// carries jsonb_out's form of it ({"a": 1, "bb": 2}), rendered
		// straight into dst (N-098). jsonb's binary format is a 1-byte
		// version prefix (always 1) ahead of that same text, as
		// jsonb_send writes it. The value is a JSONB (N-099); a plain
		// string reaches here from a jsonb-typed position the typing
		// pass left untyped.
		if x, ok := jsonbText(v); ok {
			if format == fmtText {
				return bytdb.AppendJSONB(dst, x), nil
			}
			return bytdb.AppendJSONB(append(dst, 1), x), nil
		}
	case bytdb.TNumeric:
		if x, ok := v.(bytdb.Decimal); ok {
			if format == fmtText {
				return x.AppendText(dst), nil
			}
			return appendNumericBinary(dst, x)
		}
	case bytdb.TInterval:
		if x, ok := v.(bytdb.Interval); ok {
			if format == fmtText {
				return x.AppendText(dst), nil
			}
			return appendIntervalBinary(dst, x), nil
		}
	case bytdb.TBit, bytdb.TVarBit:
		// The '0'/'1' text, or bit_send's length-prefixed packed bits.
		if x, ok := v.(string); ok {
			if format == fmtText {
				return append(dst, x...), nil
			}
			return bytdb.BitsAppendBinary(dst, x), nil
		}
	case bytdb.TCIText:
		// citext's text and binary forms are both the text's bytes
		// (citext_send is textsend).
		if x, ok := v.(bytdb.CIText); ok {
			return append(dst, x...), nil
		}
	case bytdb.TMoney:
		// Cents: cash_out's text, or cash_send's int8.
		if x, ok := v.(int64); ok {
			if format == fmtText {
				return bytdb.AppendMoney(dst, x), nil
			}
			return binary.BigEndian.AppendUint64(dst, uint64(x)), nil
		}
	}
	return appendByKind(dst, v, format)
}

// The binary timestamp and date formats count from 2000-01-01, and
// reserve their type's extremes for infinity and -infinity — the same
// extremes bytdb stores for them (bytdb.TimestampInfinity and friends),
// which the epoch shift would otherwise overflow or move (deep-look
// D-55).
//
// Finite values are range-checked both ways (NP-31). The shift used to
// be plain arithmetic, so an extreme finite value could wrap past
// int64, or (for dates) past int32, and come out as a sentinel or with
// its sign flipped. A Bind of microsecond MaxInt64-pgEpochMicros, say,
// became bytdb's +infinity, and a stored date beyond int32 days went
// out as a date in the wrong millennium. The bounds are Postgres's own
// (timestamp_recv, date_recv): a value outside them is "timestamp out
// of range" / "date out of range" (22008), never a different value.
//
//	                  PG epoch (wire)                          Unix epoch (bytdb)
//	timestamp µs  [pgMinTimestamp, pgEndTimestamp)   [minTimestamp, MaxInt64)
//	date days     [pgMinDate, pgEndDate)             [pgMinDate+pgEpochDays, pgEndDate+pgEpochDays)
//
// bytdb's timestamp ceiling is lower than Postgres's: microseconds since
// 1970 reach MaxInt64 about 30,000 years before Postgres's end of
// 294277 AD (counted from 2000). A wire value in that gap has no bytdb
// representation and is refused the same way.
const (
	pgMinTimestamp int64 = -211813488000000000 // MIN_TIMESTAMP: 4714-11-24 BC
	pgEndTimestamp int64 = 9223371331200000000 // END_TIMESTAMP: 294277-01-01
	pgMinDate      int64 = -2451545            // DATETIME_MIN_JULIAN - POSTGRES_EPOCH_JDATE
	pgEndDate      int64 = 2145031949          // DATE_END_JULIAN - POSTGRES_EPOCH_JDATE
)

// errTimestampRange / errDateRange carry Postgres's messages, which
// errors.go maps to 22008.
func errTimestampRange() error { return serr.New("timestamp out of range") }
func errDateRange() error      { return serr.New("date out of range") }

func timestampToWire(x int64) (int64, error) {
	if x == bytdb.TimestampInfinity || x == bytdb.TimestampNegInfinity {
		return x, nil
	}
	// The lower bound keeps x - pgEpochMicros from wrapping below
	// MinInt64 (or landing on it, -infinity). Every bytdb value under
	// MaxInt64 shifts to below pgEndTimestamp, so there is no upper
	// check.
	if x < pgMinTimestamp+pgEpochMicros {
		return 0, errTimestampRange()
	}
	return x - pgEpochMicros, nil
}

func timestampFromWire(x int64) (int64, error) {
	if x == math.MaxInt64 || x == math.MinInt64 {
		return x, nil
	}
	// The second test is bytdb's ceiling: x + pgEpochMicros must stay
	// below MaxInt64, which is +infinity.
	if x < pgMinTimestamp || x >= pgEndTimestamp || x >= math.MaxInt64-pgEpochMicros {
		return 0, errTimestampRange()
	}
	return x + pgEpochMicros, nil
}

func dateToWire(x int64) (int32, error) {
	switch x {
	case bytdb.DateInfinity:
		return math.MaxInt32, nil
	case bytdb.DateNegInfinity:
		return math.MinInt32, nil
	}
	d := x - pgEpochDays // cannot overflow: x is a day count, far from int64's ends
	if d < pgMinDate || d >= pgEndDate {
		return 0, errDateRange()
	}
	return int32(d), nil
}

func dateFromWire(x int32) (int64, error) {
	if x == math.MaxInt32 || x == math.MinInt32 {
		return int64(x), nil
	}
	if d := int64(x); d < pgMinDate || d >= pgEndDate {
		return 0, errDateRange()
	}
	return int64(x) + pgEpochDays, nil
}

// kindFits reports whether v's Go kind is the runtime representation of
// declared type t (see bytdb.ColType). Text-like types are handled
// before this check.
func kindFits(v any, t bytdb.ColType) bool {
	switch t {
	case bytdb.TBool:
		_, ok := v.(bool)
		return ok
	case bytdb.TInt, bytdb.TTimestamp, bytdb.TTimestampNTZ, bytdb.TDate, bytdb.TMoney:
		_, ok := v.(int64)
		return ok
	case bytdb.TFloat:
		_, ok := v.(float64)
		return ok
	case bytdb.TBytes:
		_, ok := v.([]byte)
		return ok
	case bytdb.TUUID:
		b, ok := v.([]byte)
		return ok && len(b) == 16
	case bytdb.TTextArray:
		_, ok := v.(string)
		return ok
	case bytdb.TJSONB:
		_, ok := jsonbText(v)
		return ok
	case bytdb.TNumeric:
		_, ok := v.(bytdb.Decimal)
		return ok
	case bytdb.TInterval:
		_, ok := v.(bytdb.Interval)
		return ok
	case bytdb.TCIText:
		_, ok := v.(bytdb.CIText)
		return ok
	case bytdb.TBit, bytdb.TVarBit:
		_, ok := v.(string)
		return ok
	}
	return true
}

// jsonbText is the canonical text of a value in a jsonb column: a JSONB,
// or a plain string where the typing pass left the value untyped.
func jsonbText(v any) (string, bool) {
	switch x := v.(type) {
	case bytdb.JSONB:
		return string(x), true
	case string:
		return x, true
	}
	return "", false
}

// appendByKind is representation-driven encoding, appended to dst: the
// value's own Go kind decides the bytes.
func appendByKind(dst []byte, v any, format int) ([]byte, error) {
	if format == fmtText {
		switch x := v.(type) {
		case bool:
			if x {
				return append(dst, 't'), nil
			}
			return append(dst, 'f'), nil
		case int64:
			return strconv.AppendInt(dst, x, 10), nil
		case float64:
			// Postgres's float8 text: 1000000 not 1e+06, Infinity not +Inf
			// (deep-look D-24, D-55).
			return bytdb.AppendFloat(dst, x), nil
		case bytdb.Decimal:
			return x.AppendText(dst), nil
		case bytdb.Interval:
			return x.AppendText(dst), nil
		case bytdb.CIText:
			return append(dst, x...), nil
		case bytdb.JSONB:
			return bytdb.AppendJSONB(dst, string(x)), nil // jsonb's output form
		case string:
			return append(dst, x...), nil
		case []byte:
			return hex.AppendEncode(append(dst, `\x`...), x), nil
		}
		return dst, serr.New("unencodable result value", "type", fmt.Sprintf("%T", v))
	}
	switch x := v.(type) {
	case bool:
		if x {
			return append(dst, 1), nil
		}
		return append(dst, 0), nil
	case int64:
		return binary.BigEndian.AppendUint64(dst, uint64(x)), nil
	case float64:
		return binary.BigEndian.AppendUint64(dst, math.Float64bits(x)), nil
	case string:
		return append(dst, x...), nil
	case bytdb.CIText:
		return append(dst, x...), nil
	case bytdb.JSONB:
		return bytdb.AppendJSONB(dst, string(x)), nil
	case []byte:
		return append(dst, x...), nil
	}
	return dst, serr.New("unencodable result value", "type", fmt.Sprintf("%T", v))
}

// decodeParam converts one Bind parameter value to the Go value kinds
// sql.Exec binds. oid is the parameter's declared type: the client's
// when it sent one in Parse, otherwise derived from the inferred
// column type. Unrecognized OIDs pass through as text strings in text
// format and are refused in binary.
func decodeParam(raw []byte, format int, oid uint32) (any, error) {
	return decodeParamStyle(raw, format, oid, interval.StylePostgres)
}

// decodeParamStyle is decodeParam for a session whose IntervalStyle is
// st. Text-format interval parameters read under it (N-069 (2)): under
// sql_standard, '-1 2:03:04' is -1 day -02:03:04, as interval_in reads
// a bound parameter in that session in Postgres. Binary intervals carry
// their fields and don't depend on the style.
func decodeParamStyle(raw []byte, format int, oid uint32, st interval.Style) (any, error) {
	if format == fmtText {
		s := string(raw)
		switch oid {
		case oidBool:
			v, err := bytdb.ParseBool(s)
			if err != nil {
				return nil, serr.New("bad boolean parameter", "value", s)
			}
			return v, nil
		case oidInt2, oidInt4, oidInt8:
			// Parsed at the declared width (NP-31). Every width used to
			// parse as int64, so '70000' bound to an int2 parameter got
			// through as 70000. Postgres's int2in refuses it with 22003,
			// and so does this. Out of range and malformed stay apart:
			// 22003 is a value too big, 22P02 a value that is not a
			// number at all.
			v, err := strconv.ParseInt(s, 10, intBits(oid))
			if err != nil {
				if errors.Is(err, strconv.ErrRange) {
					return nil, serr.New(`value "` + s + `" is out of range for type ` + intTypeName(oid))
				}
				return nil, serr.New("bad integer parameter", "value", s)
			}
			return v, nil
		case oidFloat4, oidFloat8:
			v, err := strconv.ParseFloat(s, 64)
			if err != nil && !errors.Is(err, strconv.ErrRange) {
				return nil, serr.New("bad float parameter", "value", s)
			}
			// ParseFloat reports overflow as ErrRange with ±Inf, which
			// used to surface as "bad float parameter" (22P02) for a
			// well-formed number. Postgres's float8in/float4in call it
			// out of range (22003). A float4 parameter is held to
			// float4's range, as float4in holds it, though bytdb keeps
			// the value at float64 precision. The literal infinities are
			// not overflow: they parse without ErrRange.
			if err != nil || (oid == oidFloat4 && !math.IsInf(v, 0) && math.Abs(v) > math.MaxFloat32) {
				return nil, serr.New(`"` + s + `" is out of range for type ` + floatTypeName(oid))
			}
			return v, nil
		case oidBytea:
			if strings.HasPrefix(s, `\x`) {
				v, err := hex.DecodeString(s[2:])
				if err != nil {
					return nil, serr.New("bad bytea parameter", "value", s)
				}
				return v, nil
			}
			return bytes.Clone(raw), nil // a copy: see the binary oidBytea case
		case oidTimestamp:
			// A timestamp without time zone keeps the clock written and
			// ignores any zone in the text, as Postgres's timestamp_in
			// does (N-124).
			return bytdb.ParseTimestampNTZ(s)
		case oidTimestamptz:
			return bytdb.ParseTimestamp(s)
		case oidDate:
			return bytdb.ParseDate(s)
		case oidUUID:
			return bytdb.ParseUUID(s)
		case oidJSON, oidJSONB:
			return bindJSONText(s, oid)
		case oidTextArray:
			return bindTextArray(s)
		case oidNumeric:
			return bytdb.ParseDecimal(s)
		case oidInterval:
			return interval.ParseTypmodStyle(s, interval.NoTypmod, st)
		case bytdb.CITextOID:
			return bytdb.CIText(s), nil
		case oidBit, oidVarBit:
			return bytdb.ParseBits(s)
		case oidMoney:
			// Kept as money text: the SQL layer reads an integer bound to
			// money as whole units (Postgres's int-to-money cast), so cents
			// decoded here would be multiplied again. Text is unambiguous,
			// and the parse below only rejects bad input early.
			if _, err := bytdb.ParseMoney(s); err != nil {
				return nil, err
			}
			return s, nil
		}
		return s, nil
	}
	if format != fmtBinary {
		return nil, serr.New("bad parameter format code", "format", fmt.Sprint(format))
	}
	switch oid {
	case oidBool:
		if len(raw) != 1 {
			return nil, serr.New("bad binary boolean parameter")
		}
		return raw[0] != 0, nil
	case oidInt2:
		if len(raw) != 2 {
			return nil, serr.New("bad binary int2 parameter")
		}
		return int64(int16(binary.BigEndian.Uint16(raw))), nil
	case oidInt4:
		if len(raw) != 4 {
			return nil, serr.New("bad binary int4 parameter")
		}
		return int64(int32(binary.BigEndian.Uint32(raw))), nil
	case oidInt8:
		if len(raw) != 8 {
			return nil, serr.New("bad binary int8 parameter")
		}
		return int64(binary.BigEndian.Uint64(raw)), nil
	case oidFloat4:
		if len(raw) != 4 {
			return nil, serr.New("bad binary float4 parameter")
		}
		return float64(math.Float32frombits(binary.BigEndian.Uint32(raw))), nil
	case oidFloat8:
		if len(raw) != 8 {
			return nil, serr.New("bad binary float8 parameter")
		}
		return math.Float64frombits(binary.BigEndian.Uint64(raw)), nil
	case oidText:
		return string(raw), nil
	case oidBytea:
		// A copy, never a slice of raw (NP-30). raw points into the
		// whole Bind message body, and a bound portal keeps its
		// arguments until it closes, so a 4-byte bytea aliased into a
		// 50 MiB message pinned all 50 MiB for as long as the portal
		// stayed open. Every other case already copies (string(raw),
		// parsed numbers).
		return bytes.Clone(raw), nil
	case oidTimestamp, oidTimestamptz:
		if len(raw) != 8 {
			return nil, serr.New("bad binary timestamp parameter")
		}
		return timestampFromWire(int64(binary.BigEndian.Uint64(raw)))
	case oidDate:
		if len(raw) != 4 {
			return nil, serr.New("bad binary date parameter")
		}
		return dateFromWire(int32(binary.BigEndian.Uint32(raw)))
	case oidUUID:
		if len(raw) != 16 {
			return nil, serr.New("bad binary uuid parameter")
		}
		return bytes.Clone(raw), nil // a copy, as for bytea
	case oidTextArray:
		return decodeTextArrayBinary(raw)
	case oidJSON:
		// json has no binary framing: the bytes are the text.
		return bindJSONText(string(raw), oid)
	case oidJSONB:
		// jsonb binary is a version byte (1) ahead of the text.
		if len(raw) < 1 || raw[0] != 1 {
			return nil, serr.New("bad binary jsonb parameter")
		}
		return bindJSONText(string(raw[1:]), oid)
	case oidNumeric:
		return decodeNumericBinary(raw)
	case oidInterval:
		return decodeIntervalBinary(raw)
	case bytdb.CITextOID:
		return bytdb.CIText(raw), nil // citext_recv is textrecv
	case oidBit, oidVarBit:
		return bytdb.BitsFromBinary(raw)
	case oidMoney:
		// cash_recv: the cents as an int8, handed on as exact money text
		// for the reason above.
		if len(raw) != 8 {
			return nil, serr.New("bad binary money parameter")
		}
		return bytdb.FormatMoney(int64(binary.BigEndian.Uint64(raw))), nil
	}
	return nil, serr.New("unsupported binary parameter type", "oid", fmt.Sprint(oid))
}

// intBits is the bit width of an integer parameter OID, for ParseInt.
func intBits(oid uint32) int {
	switch oid {
	case oidInt2:
		return 16
	case oidInt4:
		return 32
	}
	return 64
}

// intTypeName and floatTypeName are the SQL names Postgres's range
// errors use.
func intTypeName(oid uint32) string {
	switch oid {
	case oidInt2:
		return "smallint"
	case oidInt4:
		return "integer"
	}
	return "bigint"
}

func floatTypeName(oid uint32) string {
	if oid == oidFloat4 {
		return "real"
	}
	return "double precision"
}

// bindJSONText validates a json or jsonb parameter's text at Bind, as
// Postgres's json_in/jsonb_in run at Bind (NP-31). The text used to
// pass through unchecked, so a malformed document failed later, inside
// the statement, or never, when the value only reached a text context.
//
// json keeps its text exactly as sent, which is the type's whole point
// (whitespace, key order and duplicate keys preserved), so it is only
// checked for syntax. jsonb is canonicalized as every jsonb write path
// is (bytdb.CanonJSONB). The result stays a string, untyped, so it
// adapts to its context as before.
func bindJSONText(s string, oid uint32) (any, error) {
	if oid == oidJSON {
		if !json.Valid([]byte(s)) {
			return nil, serr.New("invalid input syntax for type json", "value", s)
		}
		return s, nil
	}
	return bytdb.CanonJSONB(s)
}

// bindTextArray validates a text[] parameter's literal at Bind and
// canonicalizes it, as the binary path (decodeTextArrayBinary) already
// did (NP-31). Postgres's array_in refuses a malformed literal at Bind
// with 22P02.
func bindTextArray(s string) (any, error) {
	elems, err := bytdb.ParseTextArray(s)
	if err != nil {
		return nil, err
	}
	return bytdb.FormatTextArray(elems), nil
}

// --- interval binary wire format ---
//
// interval_send's layout: the clock as int64 microseconds, then days and
// months as int32s, all big-endian — 16 bytes, the three fields as
// stored (bytdb.Interval), so the format is a straight copy both ways.

func appendIntervalBinary(dst []byte, iv bytdb.Interval) []byte {
	dst = binary.BigEndian.AppendUint64(dst, uint64(iv.Micros))
	dst = binary.BigEndian.AppendUint32(dst, uint32(iv.Days))
	return binary.BigEndian.AppendUint32(dst, uint32(iv.Months))
}

func decodeIntervalBinary(raw []byte) (bytdb.Interval, error) {
	if len(raw) != 16 {
		return bytdb.Interval{}, serr.New("bad binary interval parameter")
	}
	return bytdb.Interval{
		Micros: int64(binary.BigEndian.Uint64(raw)),
		Days:   int32(binary.BigEndian.Uint32(raw[8:])),
		Months: int32(binary.BigEndian.Uint32(raw[12:])),
	}, nil
}

// --- text[] binary wire format ---
//
// Postgres's array binary format is a header — dimension count, a
// has-nulls flag, the element type OID, then (length, lower bound) per
// dimension — followed by each element as an int32 byte length (-1 for
// NULL) and its bytes. bytdb speaks only one-dimensional text arrays,
// so encoding is a straight walk over the parsed literal and decoding
// re-renders the canonical literal string the engine stores.

// appendTextArrayBinary appends literal's binary array form to dst.
// On a malformed literal it returns dst as it was, with the error.
//
// The elements go straight from the literal into dst through
// bytdb.EachTextArrayElem (NP-48): no element slice, no string per
// element, no intermediate buffer. The header's has-nulls flag and
// dimension length are known only after the walk, so they are written
// as placeholders and patched:
//
//	start
//	│ ndim=1 │ hasNull? │ oid=25 │ len? │ lbound=1 │ (len, bytes)…
//	  +0       +4         +8       +12    +16       +20
//
// An empty array has no dimension at all (ndim 0, so no len and no
// lower bound), as Postgres encodes it and clients expect; the walk
// finding no element rewrites the header to that shorter form.
func appendTextArrayBinary(dst []byte, literal string) ([]byte, error) {
	start := len(dst)
	dst = binary.BigEndian.AppendUint32(dst, 1) // ndim
	dst = binary.BigEndian.AppendUint32(dst, 0) // has-nulls, patched
	dst = binary.BigEndian.AppendUint32(dst, oidText)
	dst = binary.BigEndian.AppendUint32(dst, 0) // dimension length, patched
	dst = binary.BigEndian.AppendUint32(dst, 1) // lower bound: Postgres arrays are 1-based
	n, hasNull := 0, false
	err := bytdb.EachTextArrayElem(literal, func(e bytdb.TextArrayElem) {
		n++
		if e.Null {
			hasNull = true
			dst = binary.BigEndian.AppendUint32(dst, math.MaxUint32) // -1: NULL
			return
		}
		dst = binary.BigEndian.AppendUint32(dst, uint32(e.Len()))
		dst = e.AppendTo(dst)
	})
	if err != nil {
		return dst[:start], err
	}
	if n == 0 {
		dst = binary.BigEndian.AppendUint32(dst[:start], 0) // ndim 0
		dst = binary.BigEndian.AppendUint32(dst, 0)
		return binary.BigEndian.AppendUint32(dst, oidText), nil
	}
	if hasNull {
		binary.BigEndian.PutUint32(dst[start+4:], 1)
	}
	binary.BigEndian.PutUint32(dst[start+12:], uint32(n))
	return dst, nil
}

func decodeTextArrayBinary(raw []byte) (string, error) {
	bad := func() (string, error) { return "", serr.New("bad binary array parameter") }
	if len(raw) < 12 {
		return bad()
	}
	ndim := int32(binary.BigEndian.Uint32(raw[0:4]))
	// raw[4:8] is the has-nulls flag; the element lengths already say
	// which elements are NULL, so it needs no checking.
	elemOID := binary.BigEndian.Uint32(raw[8:12])
	// The element type is checked before the dimension count (NP-31):
	// an empty int4[] used to decode as an empty text[], since the ndim
	// == 0 return came first. varchar (1043) elements are text on the
	// wire too; anything else (int arrays, say) has no bytdb type to
	// land in.
	if elemOID != oidText && elemOID != 1043 {
		return "", serr.New("unsupported array element type", "oid", fmt.Sprint(elemOID))
	}
	if ndim == 0 {
		// An empty array is the 12-byte header alone. Trailing bytes
		// are a malformed parameter, which Postgres reports as
		// "incorrect binary data format".
		if len(raw) != 12 {
			return bad()
		}
		return "{}", nil
	}
	if ndim != 1 {
		if ndim < 0 {
			return bad()
		}
		return "", serr.New("multidimensional arrays are not supported")
	}
	if len(raw) < 20 {
		return bad()
	}
	n := int32(binary.BigEndian.Uint32(raw[12:16]))
	if n < 0 {
		return bad()
	}
	// n is a wire-controlled element count (up to ~2.1e9). A well-formed
	// body spends at least a 4-byte length prefix per element, so the
	// real element count cannot exceed the bytes that remain. Clamp the
	// preallocation to that ceiling: sizing make() by n alone lets a
	// 20-byte parameter request tens of GB, and that allocation OOMs the
	// process — a runtime throw that is fatal and bypasses run()'s
	// recover fence, so one hostile Bind would take down the whole
	// server, not just its connection. The loop below still validates
	// every element against len(raw) and errors out the moment the body
	// is exhausted.
	capHint := int(n)
	if maxElems := (len(raw) - 20) / 4; capHint > maxElems {
		capHint = maxElems
	}
	elems := make([]any, 0, capHint)
	p := 20 // past the dimension's (length, lower bound)
	for range n {
		if p+4 > len(raw) {
			return bad()
		}
		l := int32(binary.BigEndian.Uint32(raw[p : p+4]))
		p += 4
		if l == -1 {
			elems = append(elems, nil)
			continue
		}
		if l < 0 || p+int(l) > len(raw) {
			return bad()
		}
		elems = append(elems, string(raw[p:p+int(l)]))
		p += int(l)
	}
	// Every byte must belong to an element: the count is wrong
	// otherwise, and the trailing bytes were silently dropped.
	if p != len(raw) {
		return bad()
	}
	return bytdb.FormatTextArray(elems), nil
}
