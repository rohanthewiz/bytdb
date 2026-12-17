package bytdb

// detail.go: the DETAIL sentences of integrity violations (N-073), in
// Postgres's words, so a tool that shows or logs DETAIL sees what it
// would see against Postgres:
//
//	23505 unique       Key (a, b)=(1, x) already exists.
//	23502 not-null     Failing row contains (2, x, null).
//	23514 check        Failing row contains (2, x, -1).
//	23503 foreign key  Key (pid)=(99) is not present in table "p".
//	                   Key (id)=(1) is still referenced from table "c".
//
// The text rides in the error's "detail" field, which the wire server
// sends as DETAIL as written (and alone). Values are rendered as
// Postgres's output functions render them (booleans t and f, bytea as
// \x hex, NULL as null), unquoted. A failing row clips each value to
// 64 bytes, at a character boundary, and marks the cut with "..."
// (ExecBuildSlotValueDescription's maxfieldlen); a key never clips
// (BuildIndexValueDescription), which is also how Postgres 16 prints
// them (probed 2026-12-01).

import (
	"encoding/hex"
	"fmt"
	"strconv"
	"strings"
	"unicode/utf8"
)

// detailFieldMax is ExecBuildSlotValueDescription's maxfieldlen: the
// byte length past which a failing row's value is clipped.
const detailFieldMax = 64

// ValueOutText renders a stored value of column type t as Postgres's
// output function for that type prints it, for an error's DETAIL: NULL
// is "null", a boolean "t" or "f", bytea "\x0102", money "$5.00", an
// interval in the postgres style. A value whose Go type doesn't match t
// (which a coerced row never holds) falls back to fmt's rendering
// rather than failing the error that is being built.
func ValueOutText(v any, t ColType) string {
	switch x := v.(type) {
	case nil:
		return "null"
	case bool:
		if x {
			return "t"
		}
		return "f"
	case int64:
		switch t {
		case TTimestamp:
			return FormatTimestamp(x)
		case TTimestampNTZ:
			return FormatTimestampNTZ(x) // no zone (N-124)
		case TDate:
			return FormatDate(x)
		case TMoney:
			return FormatMoney(x)
		}
		return strconv.FormatInt(x, 10)
	case float64:
		return FormatFloat(x)
	case string:
		if t == TJSONB {
			return FormatJSONB(x) // canonical compact text -> jsonb_out's form (N-098)
		}
		return x // text, varchar, text[] and bit strings hold their text
	case CIText:
		return string(x)
	case JSONB:
		return FormatJSONB(string(x)) // jsonb_out's form, numbers as written
	case []byte:
		if t == TUUID && len(x) == 16 {
			return FormatUUID(x)
		}
		return `\x` + hex.EncodeToString(x)
	case Decimal:
		return x.String()
	case Interval:
		return x.String()
	}
	return fmt.Sprint(v)
}

// KeyDetail is the "Key (a, b)=(1, x)" part of a unique or foreign-key
// violation's DETAIL: cols are columns of desc, key their values in the
// same order. The caller adds the rest of the sentence.
func KeyDetail(desc *TableDesc, cols []string, key []any) string {
	vals := make([]string, len(key))
	for i, v := range key {
		var t ColType
		if i < len(cols) {
			if ord := desc.ColIndex(cols[i]); ord >= 0 {
				t = desc.Columns[ord].Type
			}
		}
		vals[i] = ValueOutText(v, t)
	}
	return "Key (" + strings.Join(cols, ", ") + ")=(" + strings.Join(vals, ", ") + ")"
}

// keyDetailOrds is KeyDetail for the columns at ords of a whole row.
func keyDetailOrds(desc *TableDesc, ords []int, row []any) string {
	cols := make([]string, len(ords))
	key := make([]any, len(ords))
	for i, ord := range ords {
		cols[i] = desc.Columns[ord].Name
		key[i] = row[ord]
	}
	return KeyDetail(desc, cols, key)
}

// FailingRowDetail is a not-null or check violation's DETAIL: the whole
// new row, in column order, "Failing row contains (2, x, null)." Each
// value past 64 bytes is clipped there (never inside a UTF-8 sequence)
// and followed by "...".
func FailingRowDetail(desc *TableDesc, vals []any) string {
	var b strings.Builder
	b.WriteString("Failing row contains (")
	for i, v := range vals {
		if i > 0 {
			b.WriteString(", ")
		}
		var t ColType
		if i < len(desc.Columns) {
			t = desc.Columns[i].Type
		}
		// Only detailFieldMax bytes of the text survive, so a bytea is
		// cut to the bytes those can show before it is hex-encoded: it
		// rendered whole first, 200 MB of hex for a 100 MB value just to
		// keep 64 bytes of it (NP-15). One byte more than fits keeps the
		// clipped text — and its "..." — exactly what the full rendering
		// would have produced. A UUID is short and renders whole.
		if bs, ok := v.([]byte); ok && t != TUUID && len(bs) > detailFieldMax/2+1 {
			v = bs[:detailFieldMax/2+1]
		}
		s := ValueOutText(v, t)
		if len(s) > detailFieldMax {
			cut := detailFieldMax
			for cut > 0 && !utf8.RuneStart(s[cut]) {
				cut-- // back up to the start of the character the limit splits
			}
			s = s[:cut] + "..."
		}
		b.WriteString(s)
	}
	b.WriteString(").")
	return b.String()
}
