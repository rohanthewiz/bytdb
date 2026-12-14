// Package tuple implements an order-preserving binary encoding for
// composite keys: for any two tuples, bytes.Compare on their encodings
// equals Compare on the tuples themselves. This is the property that
// lets a relational layer store rows and index entries in an ordered
// key-value store and answer range queries with key scans.
//
// Supported element types (after normalization): nil (NULL), bool,
// int64, float64, string, []byte, decimal.Decimal, interval.Interval,
// citext.Text, jsonb.Doc.
// Inputs of any Go integer width are
// normalized to int64, float32 to float64. Every NaN normalizes to one
// canonical NaN, which sorts above +Inf (Postgres's order: NaN is
// greater than every number and equal to itself). Negative zero
// normalizes to positive zero in keys (Append), so equal values encode
// identically; AppendValue keeps it, for stored values whose order does
// not matter but whose sign Postgres preserves.
//
// NaN was refused outright until deep-look D-36, so no existing key or
// value holds one; adding it extends the encoding without changing any
// byte an earlier version wrote.
//
// Elements of different types order by type tag: NULL < false < true <
// ints < floats < bytes < strings < decimals < intervals < citexts
// (a jsonb.Doc ranks as a string: see tagString).
// Within a typed
// column only one tag
// ever appears, so cross-type order only matters for NULL, which sorts
// before everything. A tuple that is a prefix of another sorts first,
// matching byte order of the encodings.
package tuple

import (
	"bytes"
	"cmp"
	"encoding/binary"
	"fmt"
	"math"
	"slices"
	"strings"

	"github.com/rohanthewiz/bytdb/citext"
	"github.com/rohanthewiz/bytdb/decimal"
	"github.com/rohanthewiz/bytdb/interval"
	"github.com/rohanthewiz/bytdb/jsonb"
	"github.com/rohanthewiz/serr"
)

// Type tags. Never renumber: encodings are persistent.
const (
	tagNull  byte = 0x01
	tagFalse byte = 0x02
	tagTrue  byte = 0x03
	tagInt   byte = 0x04
	tagFloat byte = 0x05
	tagBytes byte = 0x06
	// tagString also carries jsonb (N-099), in two forms like citext's
	// but under the one tag. A key (Append) holds jsonb.Doc.Key, the
	// document with its numbers in one spelling per value, so
	// '{"a":1.0}' and '{"a":1}' are one key; a stored value
	// (AppendValue) holds the text as written. jsonb was a plain string
	// before N-099, encoded under this tag as written, and keeping the
	// tag is what lets those bytes read unchanged: every stored jsonb
	// value, and every key of a document already in key form (most
	// are), is byte for byte what it was. Only keys of documents with
	// numbers like 1.0 or 1e3 differ, and Open rewrites those once
	// (bytdb's descriptor format version 2). Both forms decode to a
	// plain string; the caller, which knows the column is jsonb, makes
	// it a jsonb.Doc (DecodeOneJSONB). A key decodes to its Key text,
	// whose Key is itself, which is all an index entry's primary key
	// needs; a primary-key column's own text comes from the row value,
	// where it is written too.
	tagString byte = 0x07
	// Decimals (N-048) have two forms sharing one body, the way float
	// keys collapse -0 while stored floats keep it. A key (Append)
	// encodes the value alone, so 1.0 and 1.00 encode identically and
	// a unique index treats them as the duplicates Postgres says they
	// are. A stored value (AppendValue) appends the display scale, so
	// the row reads back as written. Both decode to decimal.Decimal;
	// both rank as tagDecimal.
	tagDecimal       byte = 0x08
	tagDecimalScaled byte = 0x09
	// Intervals (N-053) follow the decimal pattern: Postgres compares
	// intervals by span, a month counting 30 days and a day 24 hours, so
	// '1 mon' = '30 days' = '720 hours' — one key, as a unique index
	// must see them — while each reads back as written. A key
	// (tagInterval) encodes the span alone: 16 bytes, the 128-bit
	// two's-complement span big-endian with its sign bit flipped, so
	// byte order is span order. A stored value (tagIntervalFields)
	// encodes the three fields instead, 4+4+8 bytes, each sign-flipped
	// big-endian. A key decodes to the justified fields of its span
	// (interval.FromSpan), which re-encode to the same key; that is all
	// an index entry's primary key needs, and a primary-key column's
	// own fields come from the row value (it is written there too).
	tagInterval       byte = 0x0A
	tagIntervalFields byte = 0x0B
	// citext (N-053) is case-insensitive text: 'ABC' = 'abc'. A key
	// (tagCIText) holds the lowercase form (citext.Text.Fold), so equal
	// values are one key and keys order as the values compare; a stored
	// value (tagCITextAsIs) holds the text as written. Both bodies are
	// escaped byte strings like tagString's, and both decode to
	// citext.Text — a key to its lowercase form, which re-encodes to the
	// same key (lowercasing is idempotent), and which is all an index
	// entry's primary key needs; a primary-key column's own text comes
	// from the row value, where it is written too.
	tagCIText     byte = 0x0C
	tagCITextAsIs byte = 0x0D
)

// intervalBodyLen is both interval forms' body length after the tag.
const intervalBodyLen = 16

// Decimal body, after the tag:
//
//	class     1 byte   0x00 -Infinity, 0x01 negative, 0x02 zero,
//	                   0x03 positive, 0x04 +Infinity, 0x05 NaN
//	exponent  4 bytes  int32 E, sign bit flipped        (negative and positive only)
//	digits    n bytes  1 + each base-100 digit pair     (negative and positive only)
//	end       1 byte   0x00                             (negative and positive only)
//
// The special values (N-051) are their class byte alone, like zero, and
// the classes are numbered in Postgres's order for numeric: -Infinity
// below every number, +Infinity above, NaN above everything. So byte
// order is still value order, an index range scan for x > 5 returns
// +Infinity and NaN (Postgres's NaN > 5 is true), and every NaN is one
// key, which is what makes a unique index refuse a second NaN as
// Postgres's does. The three classes were unused before N-051, so no
// byte an earlier version wrote changes meaning; an earlier version
// reading a special value fails with "unknown decimal class".
//
// where |v| = 0.d1d2...dk × 10^E with no leading or trailing zero
// digits (decimal.Mantissa); an odd final digit is padded with 0 in its
// pair, which cannot collide with a longer mantissa because mantissas
// never end in 0. For a negative value, exponent, digit and end bytes
// are all inverted, so a larger magnitude sorts lower and a shorter
// mantissa (smaller magnitude) higher. Every part is fixed-width or
// terminated, so whole-element inversion (AppendDesc) still reverses the
// order. tagDecimalScaled then adds the display scale as a big-endian
// uint16 (0 for a special value, whose Scale is 0).
const (
	decNegInf byte = 0x00
	decNeg    byte = 0x01
	decZero   byte = 0x02
	decPos    byte = 0x03
	decPosInf byte = 0x04
	decNaN    byte = 0x05
	decEnd    byte = 0x00
)

// Byte-string escaping: 0x00 inside the data becomes 0x00 0xFF, and
// 0x00 0x01 terminates the element. The terminator sorts below any
// escaped or literal continuation byte, so "a" < "a\x00" < "a\x01" and
// "a" < "ab" hold in byte order.
const (
	escByte    byte = 0x00
	escaped00  byte = 0xFF
	terminator byte = 0x01
)

// Encode encodes vals as one order-preserving byte string.
func Encode(vals ...any) ([]byte, error) {
	return Append(nil, vals...)
}

// Append appends the encoding of vals to buf and returns the result.
func Append(buf []byte, vals ...any) ([]byte, error) {
	return appendVals(buf, 0x00, vals, false)
}

// AppendValue is Append for a stored value rather than a key: the one
// difference is that a float's negative zero keeps its sign. Keys must
// collapse it (0 = -0, so both must encode alike), but a value is only
// ever decoded, and Postgres preserves -0 in a float8 column; collapsing
// it made the stored row disagree with the row InsertReturning reported
// (deep-look D-36).
func AppendValue(buf []byte, vals ...any) ([]byte, error) {
	return appendVals(buf, 0x00, vals, true)
}

// AppendDesc appends vals encoded for descending order: each element's
// ascending encoding, inverted byte-for-byte. Element encodings are
// prefix-free (fixed width, or escape-terminated), so whole-element
// inversion exactly reverses byte order and stays self-delimiting —
// ascending and descending elements mix freely within one key.
// Descending elements decode with DecodeOne(data, true); note that a
// descending NULL sorts after every value, the mirror of ascending.
func AppendDesc(buf []byte, vals ...any) ([]byte, error) {
	return appendVals(buf, 0xFF, vals, false)
}

// appendVals encodes vals with every byte XORed by mask (0x00 keeps
// ascending order; 0xFF reverses it). keepNegZero is AppendValue's
// mode.
//
// One type switch dispatches every element (NP-38). The canonical Go
// types — nil, bool, int64, float64, string, []byte — are encoded
// straight from the switch's typed variable. They used to detour
// through normalize, whose (any, error) result boxed the value into a
// fresh interface just for appendValue to unbox it again: for float64
// (normalizeFloat) that was a heap allocation per encoded value, 5–15%
// of all allocations in the join and catalog benchmarks, since every
// hash key and index key of a float column went through here. Only the
// non-canonical inputs (narrow and unsigned integers, float32) and the
// unsupported ones still take the normalize path.
func appendVals(buf []byte, mask byte, vals []any, keepNegZero bool) ([]byte, error) {
	for _, v := range vals {
		switch t := v.(type) {
		case nil:
			buf = append(buf, tagNull^mask)
		case bool:
			buf = appendBool(buf, mask, t)
		case int64:
			buf = appendInt64(buf, mask, t)
		case float64:
			// keepNegZero is also the float rule: a stored value keeps
			// -0's sign, a key collapses it (see canonFloat).
			buf = appendFloat64(buf, mask, canonFloat(t, keepNegZero))
		case string:
			buf = appendEscapedString(append(buf, tagString^mask), mask, t)
		case []byte:
			buf = appendEscaped(append(buf, tagBytes^mask), mask, t)
		case decimal.Decimal:
			// keepNegZero is AppendValue's mode: a stored value keeps
			// its display scale, a key does not (see tagDecimal).
			buf = appendDecimal(buf, mask, t, keepNegZero)
		case interval.Interval:
			// Likewise: a stored value keeps the fields, a key the span.
			buf = appendInterval(buf, mask, t, keepNegZero)
		case citext.Text:
			// And a stored value keeps the case, a key folds it.
			if keepNegZero {
				buf = appendEscapedString(append(buf, tagCITextAsIs^mask), mask, string(t))
			} else {
				buf = appendEscapedString(append(buf, tagCIText^mask), mask, string(t.Fold()))
			}
		case jsonb.Doc:
			// A stored jsonb keeps its numbers as written, a key holds
			// one spelling per value; both under tagString (see there).
			if keepNegZero {
				buf = appendEscapedString(append(buf, tagString^mask), mask, string(t))
			} else {
				buf = appendEscapedString(append(buf, tagString^mask), mask, t.Key())
			}
		default:
			n, err := normalize(v)
			if err != nil {
				return nil, err
			}
			buf = appendValue(buf, mask, n)
		}
	}
	return buf, nil
}

// appendValue encodes one already-normalized element (see normalize).
func appendValue(buf []byte, mask byte, v any) []byte {
	switch t := v.(type) {
	case nil:
		return append(buf, tagNull^mask)
	case bool:
		return appendBool(buf, mask, t)
	case int64:
		return appendInt64(buf, mask, t)
	case float64:
		return appendFloat64(buf, mask, t)
	case []byte:
		return appendEscaped(append(buf, tagBytes^mask), mask, t)
	case string:
		return appendEscapedString(append(buf, tagString^mask), mask, t)
	}
	panic(fmt.Sprintf("tuple: unreachable type %T after normalize", v))
}

func appendBool(buf []byte, mask byte, b bool) []byte {
	if b {
		return append(buf, tagTrue^mask)
	}
	return append(buf, tagFalse^mask)
}

// appendInt64 appends one int element: the tag, then the value with its
// sign bit flipped (so two's-complement order becomes unsigned byte
// order), big-endian, every byte XOR mask.
func appendInt64(buf []byte, mask byte, n int64) []byte {
	return appendU64(append(buf, tagInt^mask), mask, uint64(n)^(1<<63))
}

// appendFloat64 appends one float element. f must already be canonical
// (canonFloat): the encoding writes its bits as given.
func appendFloat64(buf []byte, mask byte, f float64) []byte {
	bits := math.Float64bits(f)
	if bits&(1<<63) != 0 {
		bits = ^bits // negative: flip everything so more-negative sorts lower
	} else {
		bits |= 1 << 63 // positive: set the top bit to sort above negatives
	}
	return appendU64(append(buf, tagFloat^mask), mask, bits)
}

// appendU64 appends u big-endian, inverted when mask is set (a
// descending element inverts every byte, and ^u inverts all eight).
func appendU64(buf []byte, mask byte, u uint64) []byte {
	if mask != 0 {
		u = ^u
	}
	return binary.BigEndian.AppendUint64(buf, u)
}

// appendDecimal appends one decimal element (see the body layout at
// tagDecimal); withScale selects the stored-value form.
func appendDecimal(buf []byte, mask byte, d decimal.Decimal, withScale bool) []byte {
	tag := tagDecimal
	if withScale {
		tag = tagDecimalScaled
	}
	buf = append(buf, tag^mask)
	// The digits go to a stack array (N-059): this runs once per numeric
	// value per key or stored row, and Mantissa's string was the one
	// allocation left in it for a small-form value. A coefficient of
	// more than 40 digits grows the slice onto the heap, which is rare
	// and no worse than the string was.
	var da [40]byte
	digits, neg, exp := d.AppendMantissa(da[:0])
	switch {
	case d.IsNaN():
		buf = append(buf, decNaN^mask)
	case d.IsInf(1):
		buf = append(buf, decPosInf^mask)
	case d.IsInf(-1):
		buf = append(buf, decNegInf^mask)
	case len(digits) == 0:
		buf = append(buf, decZero^mask)
	default:
		// inv flips the magnitude bytes of a negative value so that its
		// order reverses; it composes with mask (descending keys).
		inv := mask
		cls := decPos
		if neg {
			inv ^= 0xFF
			cls = decNeg
		}
		buf = append(buf, cls^mask)
		var eb [4]byte
		binary.BigEndian.PutUint32(eb[:], uint32(int32(exp))^(1<<31))
		for _, b := range eb {
			buf = append(buf, b^inv)
		}
		for i := 0; i < len(digits); i += 2 {
			pair := (digits[i] - '0') * 10
			if i+1 < len(digits) {
				pair += digits[i+1] - '0'
			}
			buf = append(buf, (1+pair)^inv)
		}
		buf = append(buf, decEnd^inv)
	}
	if withScale {
		var sb [2]byte
		binary.BigEndian.PutUint16(sb[:], uint16(d.Scale()))
		buf = append(buf, sb[0]^mask, sb[1]^mask)
	}
	return buf
}

// appendInterval appends one interval element (see tagInterval);
// fields selects the stored-value form.
func appendInterval(buf []byte, mask byte, iv interval.Interval, fields bool) []byte {
	var b [1 + intervalBodyLen]byte
	if fields {
		b[0] = tagIntervalFields
		binary.BigEndian.PutUint32(b[1:], uint32(iv.Months)^(1<<31))
		binary.BigEndian.PutUint32(b[5:], uint32(iv.Days)^(1<<31))
		binary.BigEndian.PutUint64(b[9:], uint64(iv.Micros)^(1<<63))
	} else {
		b[0] = tagInterval
		hi, lo := iv.Span()
		binary.BigEndian.PutUint64(b[1:], uint64(hi)^(1<<63))
		binary.BigEndian.PutUint64(b[9:], lo)
	}
	for _, c := range b {
		buf = append(buf, c^mask)
	}
	return buf
}

// decodeInterval reads one interval body (either form) whose stored
// bytes are XOR mask.
func decodeInterval(data []byte, mask byte, fields bool) (interval.Interval, []byte, error) {
	if len(data) < intervalBodyLen {
		return interval.Interval{}, nil, serr.New("tuple: truncated interval element")
	}
	var b [intervalBodyLen]byte
	for i := range b {
		b[i] = data[i] ^ mask
	}
	rest := data[intervalBodyLen:]
	if fields {
		return interval.Interval{
			Months: int32(binary.BigEndian.Uint32(b[0:]) ^ (1 << 31)),
			Days:   int32(binary.BigEndian.Uint32(b[4:]) ^ (1 << 31)),
			Micros: int64(binary.BigEndian.Uint64(b[8:]) ^ (1 << 63)),
		}, rest, nil
	}
	hi := int64(binary.BigEndian.Uint64(b[0:]) ^ (1 << 63))
	lo := binary.BigEndian.Uint64(b[8:])
	if !interval.ValidSpan(hi, lo) {
		return interval.Interval{}, nil, serr.New("tuple: interval span out of range")
	}
	return interval.FromSpan(hi, lo), rest, nil
}

// decScan is one decimal element's parts as scanDecimal validated them.
type decScan struct {
	cls   byte // the class, unmasked: decodeDecimal builds a special value from it
	neg   bool
	pairs []byte // the stored digit-pair bytes (still XOR inv); nil for zero
	inv   byte   // what the pair bytes are XORed with
	exp   int
	scale int32
}

// scanDecimal validates a decimal body (after its tag) whose stored
// bytes are XOR mask, without building the value; withScale is
// tagDecimalScaled. Decode and Skip both go through it, so they reject
// exactly the same input, and anything it accepts builds without error.
// Malformed input is an error, never a panic: keys and values come from
// disk.
func scanDecimal(data []byte, mask byte, withScale bool) (sc decScan, rest []byte, err error) {
	if len(data) < 1 {
		return sc, nil, serr.New("tuple: truncated decimal element")
	}
	cls, data := data[0]^mask, data[1:]
	sc.cls = cls
	switch cls {
	case decZero, decNegInf, decPosInf, decNaN:
		// The class byte is the whole value (then the scale, if any).
	case decPos, decNeg:
		sc.neg = cls == decNeg
		sc.inv = mask
		if sc.neg {
			sc.inv ^= 0xFF
		}
		if len(data) < 4 {
			return sc, nil, serr.New("tuple: truncated decimal exponent")
		}
		var eb [4]byte
		for i := range eb {
			eb[i] = data[i] ^ sc.inv
		}
		sc.exp = int(int32(binary.BigEndian.Uint32(eb[:]) ^ (1 << 31)))
		data = data[4:]
		end := bytes.IndexByte(data, decEnd^sc.inv)
		if end < 1 {
			return sc, nil, serr.New("tuple: malformed decimal digits")
		}
		sc.pairs = data[:end]
		for _, b := range sc.pairs {
			if p := b ^ sc.inv; p < 1 || p > 100 {
				return sc, nil, serr.New("tuple: malformed decimal digit pair")
			}
		}
		data = data[end+1:]
	default:
		return sc, nil, serr.New("tuple: unknown decimal class", "class", fmt.Sprintf("0x%02x", cls))
	}
	if withScale {
		if len(data) < 2 {
			return sc, nil, serr.New("tuple: truncated decimal scale")
		}
		sc.scale = int32(binary.BigEndian.Uint16([]byte{data[0] ^ mask, data[1] ^ mask}))
		data = data[2:]
	}
	// The limits decimal.FromMantissa enforces, checked here so the
	// build cannot fail: at most MaxIntDigits before the point, and a
	// scale (own or displayed) of at most MaxScale. Each pair holds two
	// digits except an odd-length mantissa's final pair, whose low digit
	// is a pad zero (a normalized mantissa never ends in zero).
	if sc.pairs != nil {
		nd := 2 * len(sc.pairs)
		if len(sc.pairs) > 0 && ((sc.pairs[len(sc.pairs)-1]^sc.inv)-1)%10 == 0 {
			nd--
		}
		if own := nd - sc.exp; sc.exp > decimal.MaxIntDigits || own > decimal.MaxScale {
			return sc, nil, serr.New("tuple: decimal element out of range")
		}
	}
	if sc.scale > decimal.MaxScale {
		return sc, nil, serr.New("tuple: decimal scale out of range")
	}
	return sc, data, nil
}

// decodeDecimal reads one decimal body (see scanDecimal).
func decodeDecimal(data []byte, mask byte, withScale bool) (decimal.Decimal, []byte, error) {
	sc, rest, err := scanDecimal(data, mask, withScale)
	if err != nil {
		return decimal.Decimal{}, nil, err
	}
	switch sc.cls {
	case decNaN:
		return decimal.NaN(), rest, nil
	case decPosInf:
		return decimal.Inf(1), rest, nil
	case decNegInf:
		return decimal.Inf(-1), rest, nil
	}
	if len(sc.pairs) > 0 && len(sc.pairs) <= 9 {
		// Up to 18 digits: accumulate the mantissa as a number, no digit
		// string (most money-sized values; this runs per row per column).
		var mant uint64
		for _, b := range sc.pairs {
			mant = mant*100 + uint64(b^sc.inv-1)
		}
		n := 2 * len(sc.pairs)
		// Drop trailing zeros: the pad digit of an odd-length mantissa,
		// and any more a crafted pair carries.
		for mant != 0 && mant%10 == 0 {
			mant /= 10
			n--
		}
		if mant == 0 { // crafted all-zero pairs: the value is 0
			return decimal.Decimal{}, rest, nil
		}
		d, err := decimal.FromMantissaU64(sc.neg, mant, n, sc.exp, sc.scale)
		if err != nil {
			return decimal.Decimal{}, nil, serr.Wrap(err, "op", "decode decimal element")
		}
		return d, rest, nil
	}
	var digits []byte
	if sc.pairs != nil {
		digits = make([]byte, 0, 2*len(sc.pairs))
		for _, b := range sc.pairs {
			p := b ^ sc.inv - 1
			digits = append(digits, '0'+p/10, '0'+p%10)
		}
		// An odd-length mantissa's final pair carries a pad zero; a
		// mantissa never ends in 0, so dropping trailing zeros removes
		// exactly the pad (and normalizes crafted input that has more).
		digits = bytes.TrimRight(digits, "0")
		if len(digits) == 0 { // crafted all-zero pairs: the value is 0
			return decimal.Decimal{}, rest, nil
		}
	}
	d, err := decimal.FromMantissa(sc.neg, string(digits), sc.exp, sc.scale)
	if err != nil {
		return decimal.Decimal{}, nil, serr.Wrap(err, "op", "decode decimal element")
	}
	return d, rest, nil
}

// skipDecimal is decodeDecimal without building the value, for a body
// whose stored bytes are XOR mask (0x00 ascending, 0xFF descending, as
// skipOne passes it).
func skipDecimal(data []byte, mask byte, withScale bool) ([]byte, error) {
	_, rest, err := scanDecimal(data, mask, withScale)
	return rest, err
}

// appendEscaped appends s as an escaped byte string (see escByte), every
// byte XOR mask. It neither keeps s nor writes to it.
//
// Most text holds no 0x00 byte, so the common ascending case is checked
// first with bytes.IndexByte (vectorized) and copied in one append
// (NP-38); everything else goes through appendEscapedSlow.
func appendEscaped(buf []byte, mask byte, s []byte) []byte {
	if mask == 0 && bytes.IndexByte(s, escByte) < 0 {
		return append(append(buf, s...), escByte, terminator)
	}
	return appendEscapedSlow(buf, mask, s)
}

// appendEscapedString is appendEscaped for a string, read in place.
// Callers used to pass []byte(str), which the compiler turned into a
// zero-copy view only while appendEscaped was a plain loop; the
// vectorized check (an assembly routine the compiler cannot see into)
// ended that proof, and every string over 32 bytes would have been
// copied to the heap first. Taking the string itself needs no proof.
func appendEscapedString(buf []byte, mask byte, s string) []byte {
	if mask == 0 && strings.IndexByte(s, escByte) < 0 {
		return append(append(buf, s...), escByte, terminator)
	}
	return appendEscapedSlow(buf, mask, s)
}

// appendEscapedSlow is the byte-by-byte encoding, for input holding a
// 0x00 byte or written descending. It reserves room once — escapes only
// add bytes, so len(s)+2 is a floor — rather than growing per byte.
// Generic over the two input kinds so neither has to be converted.
func appendEscapedSlow[T string | []byte](buf []byte, mask byte, s T) []byte {
	buf = slices.Grow(buf, len(s)+2)
	for i := 0; i < len(s); i++ {
		if c := s[i]; c == escByte {
			buf = append(buf, escByte^mask, escaped00^mask)
		} else {
			buf = append(buf, c^mask)
		}
	}
	return append(buf, escByte^mask, terminator^mask)
}

// Decode decodes every element of an encoded tuple.
func Decode(data []byte) ([]any, error) {
	var out []any
	for len(data) > 0 {
		v, rest, err := decodeOne(data, 0x00)
		if err != nil {
			return nil, err
		}
		out = append(out, v)
		data = rest
	}
	return out, nil
}

// DecodeOneJSONB is DecodeOne for an element of a jsonb column: a
// string element (either jsonb form, see tagString) decodes to a
// jsonb.Doc, boxed once. Anything else (NULL) decodes as DecodeOne
// would. Converting DecodeOne's string afterwards would box the value a
// second time, an allocation per jsonb value read.
func DecodeOneJSONB(data []byte, desc bool) (v any, rest []byte, err error) {
	if len(data) == 0 {
		return nil, nil, serr.New("tuple: empty input")
	}
	var mask byte
	if desc {
		mask = 0xFF
	}
	if data[0]^mask != tagString {
		return decodeOne(data, mask)
	}
	str, rest, err := unescapeString(data[1:], mask)
	if err != nil {
		return nil, nil, err
	}
	return jsonb.Doc(str), rest, nil
}

// DecodeOne decodes the first element of data — encoded ascending, or
// descending (AppendDesc) when desc is true — returning the value and
// the remaining bytes. Callers that mix directions within one key
// decode element by element, passing each element's direction.
func DecodeOne(data []byte, desc bool) (v any, rest []byte, err error) {
	if len(data) == 0 {
		return nil, nil, serr.New("tuple: empty input")
	}
	var mask byte
	if desc {
		mask = 0xFF
	}
	return decodeOne(data, mask)
}

// decodeOne decodes one element whose stored bytes are the ascending
// encoding XOR mask.
func decodeOne(data []byte, mask byte) (v any, rest []byte, err error) {
	u64 := func(b []byte) uint64 {
		u := binary.BigEndian.Uint64(b)
		if mask != 0 {
			u = ^u
		}
		return u
	}
	tag, data := data[0]^mask, data[1:]
	switch tag {
	case tagNull:
		return nil, data, nil
	case tagFalse:
		return false, data, nil
	case tagTrue:
		return true, data, nil
	case tagInt:
		if len(data) < 8 {
			return nil, nil, serr.New("tuple: truncated int element")
		}
		u := u64(data) ^ (1 << 63)
		return int64(u), data[8:], nil
	case tagFloat:
		if len(data) < 8 {
			return nil, nil, serr.New("tuple: truncated float element")
		}
		bits := u64(data)
		if bits&(1<<63) != 0 {
			bits &^= 1 << 63
		} else {
			bits = ^bits
		}
		return math.Float64frombits(bits), data[8:], nil
	case tagString:
		str, rest, err := unescapeString(data, mask)
		if err != nil {
			return nil, nil, err
		}
		return str, rest, nil
	case tagBytes:
		raw, rest, err := unescape(data, mask)
		if err != nil {
			return nil, nil, err
		}
		return raw, rest, nil
	case tagDecimal, tagDecimalScaled:
		d, rest, err := decodeDecimal(data, mask, tag == tagDecimalScaled)
		if err != nil {
			return nil, nil, err
		}
		return d, rest, nil
	case tagInterval, tagIntervalFields:
		iv, rest, err := decodeInterval(data, mask, tag == tagIntervalFields)
		if err != nil {
			return nil, nil, err
		}
		return iv, rest, nil
	case tagCIText, tagCITextAsIs:
		str, rest, err := unescapeString(data, mask)
		if err != nil {
			return nil, nil, err
		}
		return citext.Text(str), rest, nil
	}
	return nil, nil, serr.New("tuple: unknown type tag", "tag", fmt.Sprintf("0x%02x", tag))
}

// DecodeInt decodes data's first element, which must be an ascending
// int (Append of an int64), without boxing it into an interface: a
// boxed int64 above 255 is a heap allocation, and DecodeOne's any result
// cannot avoid it. Row decoding reads every stored column's ID tag this
// way (NP-38). Any other element, or a truncated one, is an error.
func DecodeInt(data []byte) (v int64, rest []byte, err error) {
	if len(data) == 0 {
		return 0, nil, serr.New("tuple: empty input")
	}
	if data[0] != tagInt {
		return 0, nil, serr.New("tuple: element is not an int", "tag", fmt.Sprintf("0x%02x", data[0]))
	}
	if len(data) < 9 {
		return 0, nil, serr.New("tuple: truncated int element")
	}
	return int64(binary.BigEndian.Uint64(data[1:9]) ^ (1 << 63)), data[9:], nil
}

// AppendInt appends one ascending int64 element: Append(buf, v) without
// boxing v into an interface (which allocates for values above 255).
// Key prefixes — table and index IDs — are built this way on every
// write (deep-look D-45).
func AppendInt(buf []byte, v int64) []byte {
	buf = append(buf, tagInt)
	return binary.BigEndian.AppendUint64(buf, uint64(v)^(1<<63))
}

// AppendString appends one ascending string element: Append(buf, s)
// without boxing s into an interface or going through the variadic
// encoder, so a caller that builds a key in a stack buffer keeps the
// whole build allocation-free. The engine's descriptor keys
// (tableID, indexID, name) are built this way on every table
// resolution (NP-40).
func AppendString(buf []byte, s string) []byte {
	return appendEscapedString(append(buf, tagString), 0, s)
}

// AppendFloat appends one ascending float64 element in key form:
// Append(buf, f) without boxing f. Like Append it collapses -0 to +0 and
// writes every NaN as the one canonical NaN, so equal keys encode
// identically. The SQL layer's hash-join keys put every number on the
// float line (an int64 converted, a numeric by its Float64), and that
// conversion yields a fresh float64 per row: boxing it to call Append
// was one heap allocation per probe and build row (NP-42).
func AppendFloat(buf []byte, f float64) []byte {
	return appendFloat64(buf, 0, canonFloat(f, false))
}

// IsNull reports whether data's first element is an ascending NULL,
// without decoding or skipping it. A caller walking stored elements
// with DecodeInt and Skip uses it to test a value for NULL where
// DecodeOne would box (and, for most types, allocate) the value just to
// compare it with nil: SET NOT NULL's validation scan reads one column
// of every row this way (NP-41).
func IsNull(data []byte) bool { return len(data) > 0 && data[0] == tagNull }

// Skip returns data past its first element (ascending encoding)
// without materializing the value: no allocation for any type. Row
// decoding uses it for columns a query does not read (deep-look D-39).
func Skip(data []byte) (rest []byte, err error) {
	return skipOne(data, 0x00)
}

// SkipOne is Skip for an element encoded ascending, or descending
// (AppendDesc) when desc is true: DecodeOne's counterpart, for walking
// a key whose columns mix directions without building the values it
// passes over. Index-entry resolution skips the indexed columns this
// way, so the walk from entry to row key allocates nothing (NP-37).
//
// It accepts exactly the input DecodeOne(data, desc) accepts and stops
// at the same byte: both validate an element through the same scanners
// (scanEscaped, scanDecimal, decodeInterval) with the same mask.
func SkipOne(data []byte, desc bool) (rest []byte, err error) {
	var mask byte
	if desc {
		mask = 0xFF
	}
	return skipOne(data, mask)
}

// skipOne passes over one element whose stored bytes are the ascending
// encoding XOR mask. Every element's length is either fixed by its tag
// or found by a terminator scan, and AppendDesc inverts the tag and the
// body alike, so un-XORing the tag and handing the mask to the body's
// scanner is the only difference between the two directions: the
// fixed-width bodies (int, float, interval) are the same length either
// way, and the scanners compare against the masked escape / end bytes.
func skipOne(data []byte, mask byte) (rest []byte, err error) {
	if len(data) == 0 {
		return nil, serr.New("tuple: empty input")
	}
	tag, data := data[0]^mask, data[1:]
	switch tag {
	case tagNull, tagFalse, tagTrue:
		return data, nil
	case tagInt, tagFloat:
		if len(data) < 8 {
			return nil, serr.New("tuple: truncated numeric element")
		}
		return data[8:], nil
	case tagBytes, tagString, tagCIText, tagCITextAsIs:
		_, _, end, err := scanEscaped(data, mask)
		if err != nil {
			return nil, err
		}
		return data[end+2:], nil
	case tagDecimal, tagDecimalScaled:
		return skipDecimal(data, mask, tag == tagDecimalScaled)
	case tagInterval, tagIntervalFields:
		// Decoding validates a key's span; it builds a plain struct, so
		// reusing it here costs no allocation.
		_, rest, err := decodeInterval(data, mask, tag == tagIntervalFields)
		return rest, err
	}
	return nil, serr.New("tuple: unknown type tag", "tag", fmt.Sprintf("0x%02x", tag))
}

// unescape reads an escaped byte string whose stored bytes are XOR
// mask, returning the logical bytes.
//
// Two passes: first locate the terminator and count escape pairs, then
// emit into one exact-size allocation. This runs for every string and
// bytes element of every row decoded, and the old byte-at-a-time append
// from a zero-capacity slice re-allocated geometrically (~10 growths
// for a 1 KB value) on each — pure GC tax on the scan path. The common
// no-escape case reduces to one allocation plus a copy (or an XOR loop
// when a descending column's mask is set).
func unescape(data []byte, mask byte) (raw, rest []byte, err error) {
	n, escapes, end, err := scanEscaped(data, mask)
	if err != nil {
		return nil, nil, err
	}
	raw = make([]byte, n)
	fillUnescaped(raw, data[:end], mask, escapes)
	return raw, data[end+2:], nil
}

// unescapeString is unescape producing a string in ONE allocation. A
// string element used to cost two — the raw bytes, then string(raw)'s
// copy — for every text column of every row decoded (deep-look D-39).
// The common case (no escapes, ascending) converts the stored bytes
// directly; otherwise the bytes are unescaped into a builder sized
// exactly, whose String() takes them without copying.
func unescapeString(data []byte, mask byte) (str string, rest []byte, err error) {
	n, escapes, end, err := scanEscaped(data, mask)
	if err != nil {
		return "", nil, err
	}
	rest = data[end+2:]
	if escapes == 0 && mask == 0 {
		return string(data[:end]), rest, nil
	}
	var b strings.Builder
	b.Grow(n)
	body := data[:end]
	for i := 0; i < len(body); i++ {
		c := body[i] ^ mask
		if c == escByte {
			i++ // skip the pair's second byte; the escape byte is the value
		}
		b.WriteByte(c)
	}
	return b.String(), rest, nil
}

// scanEscaped locates an escaped byte string's terminator. It returns
// the logical length n, the number of escape pairs, and end, the index
// of the terminator pair in data (the element continues at end+2).
//
// It jumps from one escape byte to the next with bytes.IndexByte
// (vectorized) instead of testing every byte (NP-38): the bytes between
// escape bytes are literal and need no look. Each escape byte starts a
// pair — an escaped 0x00 or the terminator, anything else is malformed —
// so only those positions are examined. The logical length follows from
// the terminator's position: every byte before it is one logical byte,
// except that each escape pair is two stored bytes for one logical one,
// so n = end - escapes.
func scanEscaped(data []byte, mask byte) (n, escapes, end int, err error) {
	esc := escByte ^ mask // the escape byte as it appears in stored form
	for i := 0; ; {
		j := bytes.IndexByte(data[i:], esc)
		if j < 0 {
			break // no terminator at all
		}
		i += j
		if i+1 >= len(data) {
			break // dangling escape byte: unterminated
		}
		switch data[i+1] ^ mask {
		case escaped00:
			escapes++
			i += 2
		case terminator:
			return i - escapes, escapes, i, nil
		default:
			return 0, 0, 0, serr.New("tuple: invalid escape sequence")
		}
	}
	return 0, 0, 0, serr.New("tuple: unterminated byte-string element")
}

// fillUnescaped writes body's logical bytes into raw (len(raw) is the
// logical length scanEscaped counted).
func fillUnescaped(raw, body []byte, mask byte, escapes int) {
	if escapes == 0 {
		if mask == 0 {
			copy(raw, body)
		} else {
			for i, b := range body {
				raw[i] = b ^ mask
			}
		}
		return
	}
	j := 0
	for i := 0; i < len(body); i++ {
		b := body[i] ^ mask
		if b == escByte {
			i++ // skip the pair's second byte; the escape byte is the value
		}
		raw[j] = b
		j++
	}
}

// Compare orders two tuples element-wise with the same semantics the
// encoding preserves; a tuple that is a prefix of the other sorts
// first. It panics on values Encode would reject — compare only what
// you could encode.
func Compare(a, b []any) int {
	for i := range min(len(a), len(b)) {
		if c := compareValues(a[i], b[i]); c != 0 {
			return c
		}
	}
	return cmp.Compare(len(a), len(b))
}

func compareValues(av, bv any) int {
	a, err := normalize(av)
	if err != nil {
		panic(err)
	}
	b, err := normalize(bv)
	if err != nil {
		panic(err)
	}
	if c := cmp.Compare(rank(a), rank(b)); c != 0 {
		return c
	}
	switch t := a.(type) {
	case int64:
		return cmp.Compare(t, b.(int64))
	case float64:
		return compareFloat(t, b.(float64))
	case []byte:
		return bytes.Compare(t, b.([]byte))
	case string:
		if o, ok := b.(jsonb.Doc); ok { // the mirror of the jsonb.Doc case
			return cmp.Compare(t, o.Key())
		}
		return cmp.Compare(t, b.(string))
	case decimal.Decimal:
		return t.Cmp(b.(decimal.Decimal))
	case interval.Interval:
		return t.Cmp(b.(interval.Interval)) // by span, as the key encodes
	case citext.Text:
		return t.Cmp(b.(citext.Text)) // by lowercase form, as the key encodes
	case jsonb.Doc:
		// By Key, as the key encodes. A jsonb ranks as a string, so the
		// other side may be a plain string (a jsonb key decoded without
		// its column type, which is Key text already); it compares as
		// itself, as it encodes, so Compare keeps agreeing with byte
		// order.
		if o, ok := b.(jsonb.Doc); ok {
			return t.Cmp(o)
		}
		return cmp.Compare(t.Key(), b.(string))
	}
	return 0 // nil, false, true carry their value in the rank
}

func rank(v any) int {
	switch v := v.(type) {
	case nil:
		return int(tagNull)
	case bool:
		if v {
			return int(tagTrue)
		}
		return int(tagFalse)
	case int64:
		return int(tagInt)
	case float64:
		return int(tagFloat)
	case []byte:
		return int(tagBytes)
	case string, jsonb.Doc:
		return int(tagString)
	case decimal.Decimal:
		return int(tagDecimal)
	case interval.Interval:
		return int(tagInterval)
	case citext.Text:
		return int(tagCIText)
	}
	panic(fmt.Sprintf("tuple: unrankable type %T", v))
}

// normalize maps supported inputs onto the canonical element types.
func normalize(v any) (any, error) {
	switch t := v.(type) {
	case nil, bool, int64, string, []byte, decimal.Decimal, interval.Interval, citext.Text, jsonb.Doc:
		return t, nil
	case int:
		return int64(t), nil
	case int8:
		return int64(t), nil
	case int16:
		return int64(t), nil
	case int32:
		return int64(t), nil
	case uint:
		if uint64(t) > math.MaxInt64 {
			return nil, serr.New("tuple: uint value overflows int64")
		}
		return int64(t), nil
	case uint8:
		return int64(t), nil
	case uint16:
		return int64(t), nil
	case uint32:
		return int64(t), nil
	case uint64:
		if t > math.MaxInt64 {
			return nil, serr.New("tuple: uint64 value overflows int64")
		}
		return int64(t), nil
	case float32:
		return normalizeFloat(float64(t))
	case float64:
		return normalizeFloat(t)
	}
	return nil, serr.New("tuple: unsupported element type", "type", fmt.Sprintf("%T", v))
}

// canonicalNaN is the one NaN the encoding stores: positive, quiet.
// Under the sign transform appendValue applies, its bits order just
// above +Inf, which is where Postgres sorts NaN.
var canonicalNaN = math.Float64frombits(0x7FF8000000000000)

func normalizeFloat(f float64) (any, error) {
	return canonFloat(f, false), nil
}

// canonFloat is the float64 the encoding writes for f: every NaN as the
// canonical one, so they all compare equal (and a negative-signed NaN
// cannot sort below -Inf); and -0 as +0 unless keepNegZero, so equal
// keys encode identically while a stored value keeps the sign Postgres
// preserves (deep-look D-36). Returning a float64 rather than an
// interface is what lets appendVals encode floats without boxing them.
func canonFloat(f float64, keepNegZero bool) float64 {
	if math.IsNaN(f) {
		return canonicalNaN
	}
	if f == 0 && !keepNegZero {
		return 0.0 // collapse -0 so equal values encode identically
	}
	return f
}

// compareFloat orders floats as the encoding does: NaN above every
// number and equal to itself. (cmp.Compare puts NaN below everything,
// which would contradict the byte order.)
func compareFloat(a, b float64) int {
	an, bn := math.IsNaN(a), math.IsNaN(b)
	switch {
	case an && bn:
		return 0
	case an:
		return 1
	case bn:
		return -1
	}
	return cmp.Compare(a, b)
}

// PrefixEnd returns the smallest byte string greater than every string
// having prefix as a prefix — the exclusive upper bound for a prefix
// scan. It returns nil when no such bound exists (all bytes 0xFF).
func PrefixEnd(prefix []byte) []byte {
	end := bytes.Clone(prefix)
	for i := len(end) - 1; i >= 0; i-- {
		if end[i] != 0xFF {
			end[i]++
			return end[:i+1]
		}
	}
	return nil
}
