package sql

// hashkey.go: map keys for values compared under SQL equality — GROUP
// BY, DISTINCT, UNION, count(DISTINCT x), window partitions (deep-look
// D-26).
//
// Those keys used to be the raw order-preserving tuple encoding of the
// values, which distinguishes an int64 from a float64. SQL does not:
// 1 = 1.0, so SELECT 1 UNION SELECT 1.0 is one row and a GROUP BY over
// a column fed both forms is one group. And the tuple encoding refuses
// NaN outright ("tuple: NaN is not encodable"), so grouping a float
// column holding a NaN failed the statement, where Postgres groups all
// NaNs together and sorts them last.
//
// hashKey canonicalizes before encoding:
//
//	float64 with an integral value in int64 range → that int64
//	NaN                                            → nanKey (one group, sorts after every number)
//	Decimal with an integral value in int64 range  → that int64 (N-048)
//	Decimal NaN                                    → nanKey, as a float NaN (N-051)
//	Decimal ±Infinity                              → the float64 infinity (N-051)
//	any other Decimal                              → unchanged (its key encoding ignores scale)
//	anything else                                  → unchanged
//
// A Decimal needs no normalization of its own for 1.0 = 1.00: the tuple
// key form already drops the display scale. Folding integral values to
// int64 is what lets an integer and a numeric holding the same number
// meet in one group, as they do under SQL equality. Numeric's special
// values fold onto float8's for the same reason: 'NaN'::numeric =
// 'NaN'::float8 and the infinities are equal across the two types, so
// SELECT x UNION SELECT 'NaN'::float8 keeps one NaN, as in Postgres.
//
// The tuple encoding is kept (rather than a plain hash) because group
// keys' byte order is also used as the groups' order.

import (
	"math"

	"github.com/rohanthewiz/bytdb"
	"github.com/rohanthewiz/bytdb/tuple"
)

// nanKey stands for NaN in a key. As a byte string it encodes with the
// bytes tag, which sorts after both number tags; a column whose values
// are numbers never holds bytes, so it cannot collide.
var nanKey = []byte("\xff\xffNaN")

// Boxed key forms, built once. appendHashKey and appendJoinKey hand
// these to tuple.Append instead of boxing nanKey or an infinity per
// call: tuple.Append's variadic slice stays on the stack, but a value
// boxed just for the call escapes with its content (NP-42).
var (
	nanKeyAny any = nanKey
	posInfAny any = math.Inf(1)
	negInfAny any = math.Inf(-1)
)

// hashNorm is one value's canonical key form, and whether that differs
// from v. It is the reference definition of the form, in boxed values;
// appendHashKey writes the same bytes without boxing anything, and
// TestNP42HashKeyMatchesNorm holds the two to each other.
//
// A value that needs no change comes back as v itself with changed
// false, not as the unwrapped d or f: converting those back to any
// boxes a fresh copy (24 bytes for a Decimal), and changed false lets
// hashKey skip copying the key slice. Both were an allocation per row
// on every GROUP BY, DISTINCT or partition key holding a non-integral
// numeric or float8 (N-059).
func hashNorm(v any) (norm any, changed bool) {
	if d, ok := v.(bytdb.Decimal); ok {
		if !d.IsFinite() {
			if d.IsNaN() {
				return nanKey, true
			}
			return d.Float64(), true // ±Inf
		}
		if d.IsInteger() {
			if n, ok := d.Int64(); ok {
				return n, true
			}
		}
		return v, false
	}
	f, ok := v.(float64)
	if !ok {
		return v, false
	}
	switch {
	case math.IsNaN(f):
		return nanKey, true
	case f == math.Trunc(f) && f >= -(1<<63) && f < 1<<63:
		return int64(f), true
	}
	return v, false
}

// hashKey encodes vals as one map key under SQL equality, in a fresh
// slice. A caller that builds one key per row should use appendHashKey
// with a reused buffer instead.
func hashKey(vals ...any) ([]byte, error) {
	return appendHashKey(nil, vals)
}

// appendHashKey appends vals' key under SQL equality (hashKey's form,
// byte for byte) to dst. vals is never written.
//
// hashKey used to normalize into a copy of vals and encode that with
// tuple.Encode: a fresh key slice per call, a copy of vals whenever a
// value changed, and a boxed int64 for every folded float or numeric —
// up to three allocations per row on GROUP BY, DISTINCT and the IN
// probes. Each value is now appended by type: the folds go through the
// typed tuple.AppendInt, the special values through the pre-boxed
// nanKeyAny/posInfAny/negInfAny, and every value that keeps its form is
// passed to tuple.Append as the interface it already is, which boxes
// nothing. With a dst that has room, a key costs no allocation at all
// (NP-42).
func appendHashKey(dst []byte, vals []any) ([]byte, error) {
	for _, v := range vals {
		var err error
		if dst, err = appendHashKey1(dst, v); err != nil {
			return nil, err
		}
	}
	return dst, nil
}

// appendHashKey1 is appendHashKey for one value: hashNorm's mapping,
// written without boxing.
func appendHashKey1(dst []byte, v any) ([]byte, error) {
	switch x := v.(type) {
	case float64:
		switch {
		case math.IsNaN(x):
			return tuple.Append(dst, nanKeyAny)
		case x == math.Trunc(x) && x >= -(1<<63) && x < 1<<63:
			return tuple.AppendInt(dst, int64(x)), nil
		}
	case bytdb.Decimal:
		if !x.IsFinite() {
			switch {
			case x.IsNaN():
				return tuple.Append(dst, nanKeyAny)
			case x.IsInf(1):
				return tuple.Append(dst, posInfAny)
			}
			return tuple.Append(dst, negInfAny)
		}
		if x.IsInteger() {
			if n, ok := x.Int64(); ok {
				return tuple.AppendInt(dst, n), nil
			}
		}
	}
	return tuple.Append(dst, v) // unchanged under hashNorm
}

// appendJoinInt is appendJoinKey for an int64: its float64 on the float
// line. joinTable.toGeneric re-keys int buckets with it.
func appendJoinInt(dst []byte, n int64) []byte {
	return tuple.AppendFloat(dst, float64(n))
}

// appendJoinKey appends one hash-join key value (see hashJoinKey) to
// dst; ok is false for NULL, which never joins. Every number goes on
// the float line, so 1 = 1.0 and 1.5::numeric = 1.5::float8 meet in one
// bucket: an int64 as float64(n), a numeric as its Float64, any NaN as
// nanKey. Rounding (an int64 above 2^53, a long numeric) only merges
// buckets; ON/WHERE re-verify every bucket row. Other values are
// encoded as they are. Nothing is boxed, so a dst with room makes the
// key allocation-free (NP-42).
func appendJoinKey(dst []byte, v any) (_ []byte, ok bool) {
	switch n := v.(type) {
	case nil:
		return dst, false
	case int64:
		return appendJoinInt(dst, n), true
	case float64:
		if math.IsNaN(n) {
			break // NaN = NaN in SQL ordering semantics (cmpFloat): one bucket
		}
		return tuple.AppendFloat(dst, n), true
	case bytdb.Decimal:
		// Typing casts CASE/COALESCE branches to one type (NP-17/NP-22),
		// so mixed runtime types under one column are not expected —
		// this keeps a slip from turning into silently missed matches.
		if n.IsNaN() {
			break
		}
		return tuple.AppendFloat(dst, n.Float64()), true
	default:
		kb, err := tuple.Append(dst, v)
		if err != nil {
			return dst, false // unencodable: no bucket, as before
		}
		return kb, true
	}
	kb, _ := tuple.Append(dst, nanKeyAny) // a []byte always encodes
	return kb, true
}
