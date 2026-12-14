package pgwire

// np_phase4_values_test.go: NP-31 (neon-relia-perf Phase 4) regression
// tests for the parameter and result value codecs: binary date and
// timestamp range checks, integer and float widths on text parameters,
// json/jsonb/text[] validation at Bind, and the binary text[] framing
// checks.

import (
	"encoding/binary"
	"math"
	"strings"
	"testing"

	"github.com/rohanthewiz/bytdb"
)

func be64(x int64) []byte { return binary.BigEndian.AppendUint64(nil, uint64(x)) }
func be32(x int32) []byte { return binary.BigEndian.AppendUint32(nil, uint32(x)) }

// TestBinaryTimestampRange: a binary timestamp parameter outside
// Postgres's range, or past bytdb's microseconds-since-1970 ceiling, is
// refused. It used to wrap, and one value became +infinity. The
// sentinels and in-range values round-trip.
func TestBinaryTimestampRange(t *testing.T) {
	for _, x := range []int64{
		pgMinTimestamp - 1,
		pgEndTimestamp,
		math.MaxInt64 - pgEpochMicros, // + epoch = MaxInt64: would read as +infinity
		math.MaxInt64 - 1,
		math.MinInt64 + 1,
	} {
		if v, err := decodeParam(be64(x), fmtBinary, oidTimestamptz); err == nil {
			t.Errorf("wire timestamp %d decoded as %v", x, v)
		} else if code := sqlstate(err.Error(), false); code != "22008" {
			t.Errorf("wire timestamp %d: %v (%s), want 22008", x, err, code)
		}
	}
	for _, x := range []int64{0, pgMinTimestamp, math.MaxInt64 - pgEpochMicros - 1, math.MaxInt64, math.MinInt64} {
		v, err := decodeParam(be64(x), fmtBinary, oidTimestamp)
		if err != nil {
			t.Fatalf("wire timestamp %d: %v", x, err)
		}
		back, err := timestampToWire(v.(int64))
		if err != nil || back != x {
			t.Fatalf("wire timestamp %d round-tripped to %d, %v", x, back, err)
		}
	}
	// A stored value below Postgres's minimum cannot be sent: its shift
	// would wrap past MinInt64.
	if _, err := appendValue(nil, int64(math.MinInt64+1), fmtBinary, bytdb.TTimestamp); err == nil {
		t.Error("timestamp below MIN_TIMESTAMP encoded")
	}
}

// TestBinaryDateRange: likewise for dates, whose wire form is int32.
// A stored day count beyond int32 used to wrap to a date in another
// era, or onto the infinity sentinels.
func TestBinaryDateRange(t *testing.T) {
	for _, x := range []int32{int32(pgMinDate - 1), int32(pgEndDate), math.MaxInt32 - 1} {
		if _, err := decodeParam(be32(x), fmtBinary, oidDate); err == nil ||
			sqlstate(err.Error(), false) != "22008" {
			t.Errorf("wire date %d: %v, want 22008", x, err)
		}
	}
	for _, x := range []int32{0, int32(pgMinDate), int32(pgEndDate - 1), math.MaxInt32, math.MinInt32} {
		v, err := decodeParam(be32(x), fmtBinary, oidDate)
		if err != nil {
			t.Fatalf("wire date %d: %v", x, err)
		}
		back, err := dateToWire(v.(int64))
		if err != nil || back != x {
			t.Fatalf("wire date %d round-tripped to %d, %v", x, back, err)
		}
	}
	for _, days := range []int64{math.MaxInt32 + pgEpochDays, 1 << 40, -(1 << 40)} {
		if _, err := appendValue(nil, days, fmtBinary, bytdb.TDate); err == nil {
			t.Errorf("stored date %d encoded", days)
		}
	}
}

// TestTextParamWidths: text integer parameters parse at their declared
// width, and an overflow is 22003, not 22P02. Float overflow likewise.
func TestTextParamWidths(t *testing.T) {
	for _, tc := range []struct {
		oid  uint32
		s    string
		code string // "" = accepted
	}{
		{oidInt2, "32767", ""},
		{oidInt2, "32768", "22003"},
		{oidInt2, "-32769", "22003"},
		{oidInt4, "2147483647", ""},
		{oidInt4, "2147483648", "22003"},
		{oidInt8, "9223372036854775808", "22003"},
		{oidInt4, "12x", "22P02"},
		{oidFloat8, "1e308", ""},
		{oidFloat8, "1e400", "22003"},
		{oidFloat4, "3e38", ""},
		{oidFloat4, "3.5e38", "22003"},
		{oidFloat4, "Infinity", ""},
		{oidFloat8, "-inf", ""},
		{oidFloat8, "NaN", ""},
		{oidFloat8, "abc", "22P02"},
	} {
		_, err := decodeParam([]byte(tc.s), fmtText, tc.oid)
		got := ""
		if err != nil {
			got = sqlstate(err.Error(), false)
		}
		if got != tc.code {
			t.Errorf("oid %d %q: %v (%q), want %q", tc.oid, tc.s, err, got, tc.code)
		}
	}
	_, err := decodeParam([]byte("32768"), fmtText, oidInt2)
	if err == nil || err.Error() != `value "32768" is out of range for type smallint` {
		t.Errorf("int2 message: %v", err)
	}
}

// TestJSONAndArrayParamsValidated: json, jsonb and text[] parameters
// are checked at Bind in both formats. jsonb is canonicalized, json is
// kept verbatim, and a text literal array comes back canonical.
func TestJSONAndArrayParamsValidated(t *testing.T) {
	for _, tc := range []struct {
		oid    uint32
		format int
		raw    string
	}{
		{oidJSON, fmtText, `{"a":`},
		{oidJSONB, fmtText, `{"a":1} x`},
		{oidJSON, fmtBinary, `[1,`},
		{oidJSONB, fmtBinary, "\x01{bad}"},
		{oidTextArray, fmtText, `{a,"b}`},
	} {
		if v, err := decodeParam([]byte(tc.raw), tc.format, tc.oid); err == nil {
			t.Errorf("oid %d format %d %q accepted as %v", tc.oid, tc.format, tc.raw, v)
		} else if code := sqlstate(err.Error(), false); code != "22P02" {
			t.Errorf("oid %d %q: %v (%s), want 22P02", tc.oid, tc.raw, err, code)
		}
	}
	if v, err := decodeParam([]byte(`{"b": 1,  "a": 2}`), fmtText, oidJSON); err != nil || v != `{"b": 1,  "a": 2}` {
		t.Errorf("json not verbatim: %v %v", v, err)
	}
	if v, err := decodeParam([]byte(`{"b": 1,  "a": 2}`), fmtText, oidJSONB); err != nil || v != `{"a":2,"b":1}` {
		t.Errorf("jsonb not canonical: %v %v", v, err)
	}
	if v, err := decodeParam([]byte(`{ a , "b c" }`), fmtText, oidTextArray); err != nil || v != `{a,"b c"}` {
		t.Errorf("text[] not canonical: %v %v", v, err)
	}
}

// TestBinaryTextArrayFraming: the element type is checked even for an
// empty array, and every byte must belong to the array.
func TestBinaryTextArrayFraming(t *testing.T) {
	hdr := func(ndim, elem int32) []byte {
		b := be32(ndim)
		b = append(b, be32(0)...)
		return append(b, be32(elem)...)
	}
	const oidInt4Elem = 23
	if _, err := decodeTextArrayBinary(hdr(0, oidInt4Elem)); err == nil ||
		!strings.Contains(err.Error(), "unsupported array element type") {
		t.Errorf("empty int4[]: %v", err)
	}
	if _, err := decodeTextArrayBinary(append(hdr(0, oidText), 0)); err == nil {
		t.Error("empty array with a trailing byte accepted")
	}
	if _, err := decodeTextArrayBinary(hdr(-1, oidText)); err == nil {
		t.Error("negative ndim accepted")
	}
	one := append(hdr(1, oidText), be32(1)...) // one element
	one = append(one, be32(1)...)              // lower bound
	one = append(one, be32(1)...)              // element length
	one = append(one, 'x')
	if v, err := decodeTextArrayBinary(one); err != nil || v != "{x}" {
		t.Fatalf("one element: %q %v", v, err)
	}
	if _, err := decodeTextArrayBinary(append(one, 'y')); err == nil {
		t.Error("array with trailing bytes accepted")
	}
	if v, err := decodeTextArrayBinary(hdr(0, oidText)); err != nil || v != "{}" {
		t.Errorf("empty text[]: %q %v", v, err)
	}
}

// TestPhase4SQLSTATEs: the messages Phase 4 introduced or reworded map
// to Postgres's codes (they used to fall through to XX000).
func TestPhase4SQLSTATEs(t *testing.T) {
	for msg, want := range map[string]string{
		`portal "p" does not exist`:                                 "34000",
		`portal "p" already exists`:                                 "42P03",
		`portal "p" cannot be run`:                                  "55000",
		"cannot insert multiple commands into a prepared statement": "42601",
		"bad Describe message":                                      "08P01",
		"bad Describe kind":                                         "08P01",
		`prepared statement "s" does not exist`:                     "26000",
		"date out of range":                                         "22008",
		`"1e400" is out of range for type double precision`:         "22003",
		`"3.5e38" is out of range for type real`:                    "22003",
		`value "70000" is out of range for type smallint`:           "22003",
		`invalid byte sequence for encoding "UTF8": 0x00`:           "22021",
		"character number must be positive":                         "22023",
		"null character not permitted":                              "54000",
		"requested character not valid for encoding: 55296":         "54000",
		"requested character too large for encoding: 1114112":       "54000",
		"window functions are not allowed in check constraints":     "42P20",
		`multiple assignments to same column "n"`:                   "42601",
	} {
		if got := sqlstate(msg, false); got != want {
			t.Errorf("%q -> %s, want %s", msg, got, want)
		}
	}
	// The lexer attaches a position to the E-string error; the code is
	// still 22021, as in Postgres, not the positioned-error 42601.
	if got := sqlstate(`invalid byte sequence for encoding "UTF8": 0x00`, true); got != "22021" {
		t.Errorf("positioned invalid byte sequence -> %s, want 22021", got)
	}
}
