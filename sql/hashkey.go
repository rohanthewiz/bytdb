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

// hashNorm is one value's canonical key form, and whether that differs
// from v.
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

// hashKey encodes vals as one map key under SQL equality. vals is
// often the caller's row or key slice, so it is never written: the
// first value that changes under hashNorm switches to a copy.
func hashKey(vals ...any) ([]byte, error) {
	norm := vals
	for i, v := range vals {
		nv, changed := hashNorm(v)
		if !changed {
			continue
		}
		if &norm[0] == &vals[0] {
			norm = append([]any(nil), vals...) // copy before the first change
		}
		norm[i] = nv
	}
	return tuple.Encode(norm...)
}
