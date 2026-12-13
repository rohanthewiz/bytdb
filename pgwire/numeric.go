package pgwire

// numeric.go: Postgres's numeric binary wire format (N-048).
//
// A numeric travels as base-10000 digits ("NBASE" digits) around the
// decimal point:
//
//	int16  ndigits   number of base-10000 digits that follow
//	int16  weight    power of 10000 of the first digit (0 = units group)
//	uint16 sign      0x0000 positive, 0x4000 negative, 0xC000 NaN,
//	                 0xD000 +Infinity, 0xF000 -Infinity
//	uint16 dscale    display scale: decimal digits after the point
//	int16  digits[ndigits], each 0..9999
//
// For example 1234567.89 is the groups 123|4567|.8900: ndigits 3,
// weight 1, dscale 2, digits {123, 4567, 8900}. Leading and trailing
// zero groups are not sent (0.0001 is ndigits 1, weight -1, digit 1),
// and zero is ndigits 0 with its dscale. dscale is what keeps 1.50
// from reading back as 1.5: the digits alone do not carry it.
//
// NaN and ±Infinity (N-051) are a bare header: ndigits 0, weight 0 and
// the special sign word, which is what numeric_send writes for them.
// Its dscale is 0 for NaN but 32 for both infinities: numeric_send reads
// a special value's header as if it were a short numeric's, and the
// infinities' sign bits (0xD000, 0xF000) overlap the short header's
// dscale field (0x1F80, shifted right by 7) as 0x1000 → 32. Clients
// ignore dscale on a special value; it is matched so the bytes equal
// Postgres's, as TestNumericBinaryMatchesPostgres pins for numbers. On receipt numeric_recv reads (and range-checks) any digits
// sent along, then ignores everything but the sign; so does this.

import (
	"encoding/binary"
	"math"
	"math/big"

	"github.com/rohanthewiz/bytdb"
	"github.com/rohanthewiz/bytdb/decimal"
	"github.com/rohanthewiz/serr"
)

const (
	oidNumeric = 1700

	numericPos  = 0x0000
	numericNeg  = 0x4000
	numericNaN  = 0xC000
	numericPInf = 0xD000
	numericNInf = 0xF000

	nbaseDigits = 4 // decimal digits per base-10000 digit

	// infDscale is the dscale numeric_send writes for ±Infinity (see
	// the file comment): (0xD000 & 0x1F80) >> 7, the same for 0xF000.
	infDscale = 32
)

// appendNumericBinary appends d in numeric's binary format.
//
// The base-10000 groups are read off d's text form, rendered into a
// stack array: for a small-form value (up to 18 significant digits,
// every numeric(15,2) amount) AppendText allocates nothing, and neither
// does anything below, so a binary-format numeric costs only dst's own
// growth (N-059). It used to go through Coef (a big.Int), Text (a
// string) and string concatenation for the padding, several
// allocations per value on the path pgx takes by default. AppendText is
// API the released bytdb already has, so a GOWORK=off pgwire build
// keeps compiling against its pinned version.
//
// The text is "-"? int "." frac, with exactly Scale digits in frac and
// at least "0" in int. The decimal point is always a group boundary, so
// the integer digits are left-padded to whole groups and the fraction
// right-padded:
//
//	1234567.89  →  0123 4567 . 8900  →  groups 123, 4567, 8900; weight 1
//	0.0001      →  0000 . 0001       →  groups 0, 1 → leading 0 dropped → 1; weight -1
//
// The group count and weight go in the header ahead of the groups, so
// the header is written with zeros and patched once the groups are out.
//
// The header's group count and weight are int16. bytdb's range (131072
// integer digits, 16383 decimals) reaches 36,864 groups, so a value at
// the very edge has no binary encoding: it is refused with an error,
// and dst is returned as it came. Writing uint16(int16(ngroups)) sent
// 10^131071 + 0.0001 as -32767 groups, a frame every client misreads
// (NP-18). Such a value still travels in text format.
func appendNumericBinary(dst []byte, d bytdb.Decimal) ([]byte, error) {
	switch {
	case d.IsNaN():
		return appendNumericHeader(dst, 0, 0, numericNaN, 0), nil
	case d.IsInf(1):
		return appendNumericHeader(dst, 0, 0, numericPInf, infDscale), nil
	case d.IsInf(-1):
		return appendNumericHeader(dst, 0, 0, numericNInf, infDscale), nil
	}
	scale := int(d.Scale())
	if d.IsZero() {
		return appendNumericHeader(dst, 0, 0, numericPos, uint16(scale)), nil
	}
	sign := uint16(numericPos)
	if d.Sign() < 0 {
		sign = numericNeg
	}
	// 64 bytes hold any small-form value at a typical scale; a wide or
	// very long one grows txt onto the heap, which is rare and costs no
	// more than the old path did.
	var ta [64]byte
	txt := d.AppendText(ta[:0])
	if txt[0] == '-' {
		txt = txt[1:]
	}
	intPart, frac := txt, txt[:0]
	if scale > 0 {
		intPart, frac = txt[:len(txt)-scale-1], txt[len(txt)-scale:]
	}

	hdr := len(dst)
	dst = appendNumericHeader(dst, 0, 0, sign, uint16(scale))
	// lpad is the integer part's left padding: the zero digits that make
	// it a whole number of groups. weight is the power of 10000 of the
	// first (padded) group; each leading zero group dropped lowers it.
	lpad := (nbaseDigits - len(intPart)%nbaseDigits) % nbaseDigits
	weight := (lpad+len(intPart))/nbaseDigits - 1
	ngroups := 0
	// emit writes one complete group, skipping leading zero groups. A
	// non-escaping closure: it captures by reference without a heap
	// allocation.
	emit := func(g uint16) {
		if ngroups == 0 && g == 0 {
			weight--
			return
		}
		dst = binary.BigEndian.AppendUint16(dst, g)
		ngroups++
	}
	// The padding counts as digits already in the first group, so the
	// integer part ends exactly on a group boundary (k back to 0) and
	// the fraction starts a fresh group.
	g, k := uint16(0), lpad
	for _, part := range [2][]byte{intPart, frac} {
		for _, c := range part {
			g = g*10 + uint16(c-'0')
			if k++; k == nbaseDigits {
				emit(g)
				g, k = 0, 0
			}
		}
	}
	if k > 0 {
		// The fraction's last group, right-padded with zeros.
		for ; k < nbaseDigits; k++ {
			g *= 10
		}
		emit(g)
	}
	// Trailing zero groups are not sent: dscale already says how many
	// decimals show. The value is nonzero, so at least one group stays.
	for ngroups > 0 && binary.BigEndian.Uint16(dst[len(dst)-2:]) == 0 {
		dst = dst[:len(dst)-2]
		ngroups--
	}
	if ngroups > math.MaxInt16 || weight > math.MaxInt16 || weight < math.MinInt16 {
		return dst[:hdr], serr.New("value overflows numeric format",
			"detail", "the value has too many digits for the binary numeric format; request it as text")
	}
	binary.BigEndian.PutUint16(dst[hdr:], uint16(int16(ngroups)))
	binary.BigEndian.PutUint16(dst[hdr+2:], uint16(int16(weight)))
	return dst, nil
}

func appendNumericHeader(dst []byte, ndigits, weight int, sign, dscale uint16) []byte {
	dst = binary.BigEndian.AppendUint16(dst, uint16(int16(ndigits)))
	dst = binary.BigEndian.AppendUint16(dst, uint16(int16(weight)))
	dst = binary.BigEndian.AppendUint16(dst, sign)
	return binary.BigEndian.AppendUint16(dst, dscale)
}

// decodeNumericBinary reads a numeric parameter in binary format. Every
// field is checked against the bytes present and the type's limits: a
// Bind body is client-controlled, and a forged weight or ndigits must
// fail the parameter, not allocate without bound.
func decodeNumericBinary(raw []byte) (bytdb.Decimal, error) {
	bad := func(why string) (bytdb.Decimal, error) {
		return bytdb.Decimal{}, serr.New("bad binary numeric parameter", "reason", why)
	}
	if len(raw) < 8 {
		return bad("short header")
	}
	ndigits := int(int16(binary.BigEndian.Uint16(raw[0:2])))
	weight := int(int16(binary.BigEndian.Uint16(raw[2:4])))
	sign := binary.BigEndian.Uint16(raw[4:6])
	dscale := int(binary.BigEndian.Uint16(raw[6:8]))
	switch sign {
	case numericPos, numericNeg, numericNaN, numericPInf, numericNInf:
	default:
		return bad("unknown sign")
	}
	if ndigits < 0 || len(raw) != 8+2*ndigits {
		return bad("digit count does not match the body")
	}
	// Every digit is range-checked up front, for the special values
	// (whose digits are otherwise ignored) and the finite ones alike.
	for i := range ndigits {
		if binary.BigEndian.Uint16(raw[8+2*i:]) > 9999 {
			return bad("digit out of range")
		}
	}
	switch sign {
	case numericNaN, numericPInf, numericNInf:
		// The sign word alone is the value. numeric_recv still rejects
		// a digit ≥ NBASE in the ignored digits; they were checked
		// above, so the same bytes fail here exactly when they fail
		// there.
		switch sign {
		case numericNaN:
			return decimal.NaN(), nil
		case numericPInf:
			return decimal.Inf(1), nil
		}
		return decimal.Inf(-1), nil
	}
	if dscale > decimal.MaxScale {
		return bad("display scale out of range")
	}
	// The value is Σ digit_i × 10000^(weight - i): the digits' decimal
	// text, 4 per group, read as 0.<text> × 10^(4·(weight+1)).
	//
	// The range is checked from the header before any digit is
	// combined. It used to be checked after a big.Int loop that
	// multiplied the whole coefficient by 10000 once per group —
	// quadratic in ndigits, 32,767 rounds for one forged parameter —
	// and only then refused the weight (NP-18).
	places := nbaseDigits * (ndigits - weight - 1) // decimal places the digits reach
	if places < -decimal.MaxIntDigits || places > decimal.MaxScale+nbaseDigits {
		return bad("weight out of range")
	}
	neg := sign == numericNeg
	var d bytdb.Decimal
	if ndigits <= 4 && places >= 0 {
		// The common case: up to 16 decimal digits ending at or below
		// the units fit an int64 coefficient — no big.Int arithmetic,
		// no text.
		var n int64
		for i := range ndigits {
			n = n*10000 + int64(binary.BigEndian.Uint16(raw[8+2*i:]))
		}
		if neg {
			n = -n
		}
		d = decimal.New(big.NewInt(n), int32(places))
	} else {
		// The digit text is built once and parsed by FromMantissa,
		// which checks its limits before building any power of ten.
		txt := make([]byte, 0, nbaseDigits*ndigits)
		for i := range ndigits {
			g := binary.BigEndian.Uint16(raw[8+2*i:])
			txt = append(txt, byte('0'+g/1000), byte('0'+g/100%10), byte('0'+g/10%10), byte('0'+g%10))
		}
		exp := nbaseDigits * (weight + 1)
		// Digits past MaxScale cannot survive the truncation to dscale
		// below (dscale ≤ MaxScale), and FromMantissa refuses a value
		// that reaches past MaxScale: cut them here, truncating toward
		// zero exactly as that Trunc would.
		if keep := exp + decimal.MaxScale; keep >= 0 && len(txt) > keep {
			txt = txt[:keep]
		}
		var err error
		if d, err = decimal.FromMantissa(neg, string(txt), exp, 0); err != nil {
			return bad("value out of range")
		}
	}
	// dscale is authoritative for how the value displays. Trailing
	// groups the sender trimmed are zeros, so widening is exact. A
	// dscale narrower than the digits reach hides digits; Postgres's
	// numeric_recv truncates them away (trunc_var) rather than erroring,
	// and so does this.
	return d.Trunc(int32(dscale)), nil
}
