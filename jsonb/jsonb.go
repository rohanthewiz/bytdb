// Package jsonb is bytdb's jsonb runtime value: a JSON document held as
// its canonical text, compared the way Postgres compares jsonb.
//
// A Doc is the text bytdb.CanonJSONB produces: compact, object keys
// sorted, the last duplicate key kept, and every number spelled as it
// was written. Spelling is what Postgres keeps too: '1.50'::jsonb
// prints 1.50. Comparison is another matter. Postgres compares jsonb
// numbers as numerics, so '1.0'::jsonb = '1'::jsonb, '[1e3]' = '[1000]'
// and '-0' = '0', and anything keyed on jsonb (a unique index, a
// primary key, DISTINCT, GROUP BY, UNION, a hash join) treats them as
// one value (N-099).
//
// Why a distinct Go type rather than a plain string: equality has to
// hold everywhere a value is compared, hashed or keyed, and those paths
// dispatch on the runtime value; a plain string compared by spelling
// in every one of them. A value that carries its own comparison is
// right in all of them by construction, which is the citext playbook
// (package citext). The tuple encoding gives a Doc two forms, as it
// does numerics, intervals and citext: a key holds Key (numbers in one
// spelling per value), a stored value the text as written.
//
// Key keeps the document's structure and rewrites only its numbers:
//
//	{"a":1.50,"b":[1e3,-0,0.0010]}   ->   {"a":1.5,"b":[1000,0,0.001]}
//
// Each number becomes the one spelling of its value: no leading or
// trailing zero digits, no sign on zero, no exponent unless the plain
// form would pad more than keyMaxPad zeros (then digits "e" exponent,
// as in 1e25 or 15e-40). Plain integers, plain decimals and the exponent
// form are told apart by '.' and 'e', so different values never share
// a spelling. The common case, a document whose numbers are already in
// that form (integers, decimals without trailing zeros), returns the
// text itself without allocating.
//
// Order is Key's byte order. That is not Postgres's jsonb order (which
// ranks by type, then by container size, and compares numbers by
// value); bytdb has never matched it, and jsonb columns are for storage
// and equality rather than range scans. What matters is that order
// agrees with equality, so equal documents sort together and an index's
// key order is the comparison order.
package jsonb

import (
	"cmp"
	"strconv"
)

// Doc is one jsonb value: its canonical text, numbers as written.
type Doc string

// keyMaxPad bounds the zeros a key's plain number form may pad: 1e20 is
// 100000000000000000000 in a key, 1e21 stays 1e21. Expanding further
// would turn a short stored number (1e100000 is legal JSON) into an
// enormous key.
const keyMaxPad = 20

// Key is the document's comparison form: its text with every number in
// one spelling per numeric value (see the package comment). Two Docs
// are equal jsonb values exactly when their Keys are equal. Key is
// idempotent: the Key of a Key is itself.
func (d Doc) Key() string {
	s := string(d)
	// The fast scan looks for the first number whose key form differs
	// from its text. Each number is normalized into a stack buffer and
	// compared, so a document already in key form costs no allocation.
	var tmp [64]byte
	for i := 0; i < len(s); {
		switch c := s[i]; {
		case c == '"':
			i = skipString(s, i)
		case c == '-' || isDigit(c):
			j := numberEnd(s, i)
			if string(appendNumKey(tmp[:0], s[i:j])) != s[i:j] {
				return string(appendKeyFrom(make([]byte, 0, len(s)+8), s, i))
			}
			i = j
		default:
			i++
		}
	}
	return s
}

// appendKeyFrom appends s's key form to dst, given that s[:from] needs
// no change: the slow path of Key once a number has to be rewritten.
func appendKeyFrom(dst []byte, s string, from int) []byte {
	dst = append(dst, s[:from]...)
	for i := from; i < len(s); {
		switch c := s[i]; {
		case c == '"':
			j := skipString(s, i)
			dst = append(dst, s[i:j]...)
			i = j
		case c == '-' || isDigit(c):
			j := numberEnd(s, i)
			dst = appendNumKey(dst, s[i:j])
			i = j
		default:
			dst = append(dst, c)
			i++
		}
	}
	return dst
}

// Cmp orders two documents by their Keys: -1, 0 or +1.
func (d Doc) Cmp(o Doc) int {
	if d == o {
		return 0 // same text, same key; skips both Key scans
	}
	return cmp.Compare(d.Key(), o.Key())
}

// Equal reports whether two documents are equal jsonb values.
func (d Doc) Equal(o Doc) bool { return d == o || d.Key() == o.Key() }

// String is the document as written (its canonical text).
func (d Doc) String() string { return string(d) }

// skipString returns the index just past the JSON string starting at
// s[i] (an opening quote). A backslash escapes the byte after it, which
// is all the scan needs: a quote after a backslash does not close the
// string. Unterminated input ends at len(s).
func skipString(s string, i int) int {
	for i++; i < len(s); i++ {
		switch s[i] {
		case '\\':
			i++
		case '"':
			return i + 1
		}
	}
	return len(s)
}

// numberEnd returns the index just past the number starting at s[i].
// JSON numbers use only digits, sign, '.', 'e' and 'E'; in canonical
// text a number ends at ',', ']', '}' or the end of the document.
func numberEnd(s string, i int) int {
	for i++; i < len(s); i++ {
		c := s[i]
		if !isDigit(c) && c != '.' && c != 'e' && c != 'E' && c != '+' && c != '-' {
			break
		}
	}
	return i
}

func isDigit(c byte) bool { return '0' <= c && c <= '9' }

// allDigitsZero reports whether s holds only '0' digits ("" counts).
func allDigitsZero(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] != '0' {
			return false
		}
	}
	return true
}

// allDigits reports whether s holds only decimal digits.
func allDigits(s string) bool {
	for i := 0; i < len(s); i++ {
		if !isDigit(s[i]) {
			return false
		}
	}
	return true
}

// appendNumKey appends the key form of one number token:
//
//	sign      '-' unless the value is zero
//	digits    the significant digits d1..dn (no leading or trailing 0)
//	value     ±(d1..dn) × 10^e
//
//	e >= 0, e <= keyMaxPad          d1..dn then e zeros         1000
//	e < 0, -e < n                   d1..d(n+e) '.' the rest     1.5
//	e < 0, -e-n <= keyMaxPad        "0." -e-n zeros d1..dn      0.001
//	otherwise                       d1..dn 'e' e                1e25, 15e-40
//
// A token that is not a JSON number, or whose exponent has more than 9
// digits (a value Postgres's numeric would refuse anyway), is appended
// as written: such text cannot come from a valid document's canonical
// form, or is too large to expand, and an as-written spelling still
// means only its own value, so no two different values can collide.
func appendNumKey(dst []byte, tok string) []byte {
	t := tok
	neg := false
	if t != "" && t[0] == '-' {
		neg, t = true, t[1:]
	}
	ip := 0
	for ip < len(t) && isDigit(t[ip]) {
		ip++
	}
	intPart, t := t[:ip], t[ip:]
	var frac string
	if t != "" && t[0] == '.' {
		t = t[1:]
		fp := 0
		for fp < len(t) && isDigit(t[fp]) {
			fp++
		}
		frac, t = t[:fp], t[fp:]
	}
	exp := 0
	if t != "" && (t[0] == 'e' || t[0] == 'E') {
		t = t[1:]
		esign := 1
		if t != "" && (t[0] == '+' || t[0] == '-') {
			if t[0] == '-' {
				esign = -1
			}
			t = t[1:]
		}
		if t == "" {
			return append(dst, tok...)
		}
		k := 0
		for k < len(t) && t[k] == '0' {
			k++
		}
		ed := t[k:]
		if len(ed) > 9 {
			// Zero is zero at any exponent: 0e1000000000 must key as
			// "0", or it compared unequal to 0 and a unique index took
			// both (NP-29). Only a nonzero mantissa is kept as written.
			if allDigitsZero(intPart) && allDigitsZero(frac) && len(intPart)+len(frac) > 0 &&
				allDigits(ed) {
				return append(dst, '0')
			}
			return append(dst, tok...)
		}
		for _, c := range []byte(ed) {
			if !isDigit(c) {
				return append(dst, tok...)
			}
			exp = exp*10 + int(c-'0')
		}
		exp *= esign
		t = ""
	}
	if t != "" || len(intPart)+len(frac) == 0 {
		return append(dst, tok...) // not a number
	}

	// The digits are intPart followed by frac, read through at() rather
	// than concatenated, so normalizing allocates nothing.
	all := len(intPart) + len(frac)
	at := func(i int) byte {
		if i < len(intPart) {
			return intPart[i]
		}
		return frac[i-len(intPart)]
	}
	lo := 0
	for lo < all && at(lo) == '0' {
		lo++
	}
	if lo == all {
		return append(dst, '0') // zero, whatever its sign or scale
	}
	hi := all
	for at(hi-1) == '0' {
		hi--
	}
	n := hi - lo
	// The token's value is digits[lo:hi] × 10^e: the written exponent,
	// less the fraction's places, plus the trailing zeros dropped.
	e := exp - len(frac) + (all - hi)
	digits := func(dst []byte, from, to int) []byte {
		for i := from; i < to; i++ {
			dst = append(dst, at(i))
		}
		return dst
	}
	zeros := func(dst []byte, k int) []byte {
		for range k {
			dst = append(dst, '0')
		}
		return dst
	}
	if neg {
		dst = append(dst, '-')
	}
	switch {
	case e >= 0 && e <= keyMaxPad:
		dst = zeros(digits(dst, lo, hi), e)
	case e < 0 && -e < n:
		dst = digits(dst, lo, hi+e)
		dst = append(dst, '.')
		dst = digits(dst, hi+e, hi)
	case e < 0 && -e-n <= keyMaxPad:
		dst = zeros(append(dst, '0', '.'), -e-n)
		dst = digits(dst, lo, hi)
	default:
		dst = append(digits(dst, lo, hi), 'e')
		dst = strconv.AppendInt(dst, int64(e), 10)
	}
	return dst
}
