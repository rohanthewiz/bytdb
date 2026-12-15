package sql

// funcs.go: the scalar function library (deep-look D-53).
//
// Each function is one registry entry carrying everything both halves
// of the engine need:
//
//	typing pass ──► scalarFunc.typ(argument types) ─► result type, or a
//	                42883 "function f(t1, t2) does not exist" at prepare
//	                time, plus any casts evaluation relies on (a date
//	                argument to date_part() becomes a timestamp; a non-text
//	                argument to concat() becomes its text), or a switch
//	                to an internal variant (extract() of a date, which
//	                Postgres computes by date rules, not a timestamp's)
//	evaluator  ───► scalarFunc.eval(argument values)
//
// Arguments arrive at eval as runtime values (int64, float64, string,
// bool, []byte; a timestamp as its microsecond count). Unless a function
// says otherwise it is strict: a NULL argument makes the result NULL
// without calling eval, as Postgres's STRICT functions behave.
//
// Functions that existed before this file (now(), lower(), pg_*...) stay
// in evalFunc's switch; knownFuncs lists them so the typing pass can
// tell an unknown function from a known one (a test keeps the list in
// step with the switch).

import (
	"crypto/md5"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"math/big"
	"math/rand/v2"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/rohanthewiz/bytdb"
	"github.com/rohanthewiz/bytdb/decimal"
	"github.com/rohanthewiz/bytdb/interval"
	"github.com/rohanthewiz/serr"
)

// scalarFunc is one library function.
type scalarFunc struct {
	min, max int // argument count bounds; max < 0 is variadic
	// nullSafe functions see NULL arguments (concat skips them); others
	// are strict.
	nullSafe bool
	// typ checks the argument types (tyUnknown for an untyped literal)
	// and returns the result type. args lets it ask for casts: it may
	// replace an argument with a cast of it (see castArg). nil means
	// the fixed type ret, accepting any arguments.
	typ  func(f *funcCall) (bytdb.ColType, error)
	ret  bytdb.ColType
	eval func(args []any) (any, error)
	// envEval replaces eval for functions that read the statement's
	// environment — session state, the catalog, the statement's context
	// (sessinfo.go). Exactly one of eval and envEval is set, unless set
	// is.
	envEval func(env *exEnv, args []any) (any, error)
	// set marks a set-returning function (srf.go, N-077) and opens its
	// rows over the evaluated arguments; eval and envEval are then
	// unset. Only the select-list and FROM machinery call it: a set
	// function evaluated for a single value is errSRFContext.
	set func(args []any) (srfIter, error)
}

// funcCall is a call being typed: its name, argument expressions and
// their static types. castArg rewrites one argument to a cast, which is
// how typing hands evaluation values of a known form.
type funcCall struct {
	name    string
	args    []Expr
	types   []bytdb.ColType
	changed bool
	// variant, when set, names the internal function the call resolves
	// to instead of name: Postgres overloads by argument type, and a
	// date and a timestamp are both int64 at run time, so an overload
	// that must treat them differently is told apart here, at typing,
	// where the static type is still known. It is "name~suffix", which
	// funcDisplayName strips again for column names and EXPLAIN.
	variant string
}

func (c *funcCall) castArg(i int, to string) {
	c.args[i] = &ExCast{E: c.args[i], Type: to, From: c.types[i]}
	c.types[i] = castColType(to)
	c.changed = true
}

// noFunc is Postgres's refusal for a call no function matches (42883).
func noFunc(name string, types []bytdb.ColType) error {
	names := make([]string, len(types))
	for i, t := range types {
		names[i] = pgTypeName(t)
	}
	return noFuncNames(name, names...)
}

// noFuncNames is noFunc for argument types already spelled out, such
// as an array constructor's (bigint[]), which has no ColType of its own.
func noFuncNames(name string, names ...string) error {
	return serr.New("function "+name+"("+strings.Join(names, ", ")+") does not exist",
		"hint", "No function matches the given name and argument types. You might need to add explicit type casts.")
}

// Static type classes for argument checks.
// argAs reads argument i as the Go type T a function's typing promised,
// refusing anything else with an error rather than a panic. The typing
// pass is the first line of defense, but a value whose runtime shape
// disagrees with its static type — an unsound CASE/COALESCE result, a
// value reaching the evaluator through a path the pass did not cover —
// must never crash the process (NP-17).
func argAs[T any](a []any, i int, fn string) (T, error) {
	v, ok := a[i].(T)
	if !ok {
		var zero T
		return zero, serr.New("function "+fn+" received an argument of the wrong type",
			"arg", fmt.Sprint(i+1), "got", fmt.Sprintf("%T", a[i]))
	}
	return v, nil
}

func numericOrUnknown(t bytdb.ColType) bool {
	return numericType(t) || t == tyUnknown || t == tyNull
}
func textOrUnknown(t bytdb.ColType) bool {
	return t == bytdb.TString || t == tyUnknown || t == tyNull
}

// numericResult is the result of a numeric function that keeps its
// argument's type: integer stays integer, anything else is float.
func numericResult(f *funcCall) (bytdb.ColType, error) {
	for _, t := range f.types {
		if !numericOrUnknown(t) {
			return "", noFunc(f.name, f.types)
		}
	}
	// A numeric argument makes the result numeric unless a float one
	// makes it float (N-048: the math functions have numeric
	// implementations, which Postgres prefers for numeric input).
	var widest bytdb.ColType
	for _, t := range f.types {
		widest = widerNumeric(widest, t)
	}
	if widest == bytdb.TNumeric {
		return bytdb.TNumeric, nil
	}
	if len(f.types) > 0 && f.types[0] == bytdb.TInt {
		return bytdb.TInt, nil
	}
	return bytdb.TFloat, nil
}

// roundResult types round(x, n) and trunc(x, n): numeric when x is an
// integer or a numeric, as Postgres resolves the two-argument forms
// (only numeric has them); otherwise numericResult's rule.
func roundResult(f *funcCall) (bytdb.ColType, error) {
	t, err := numericResult(f)
	if err == nil && len(f.types) == 2 && (f.types[0] == bytdb.TInt || f.types[0] == bytdb.TNumeric) {
		return bytdb.TNumeric, nil
	}
	return t, err
}

// numericArg types the scale functions: one numeric (or integer)
// argument, result ret.
func numericArg(ret bytdb.ColType) func(f *funcCall) (bytdb.ColType, error) {
	return func(f *funcCall) (bytdb.ColType, error) {
		if len(f.types) != 1 || !numericOrUnknown(f.types[0]) || f.types[0] == bytdb.TFloat {
			return "", noFunc(f.name, f.types)
		}
		return ret, nil
	}
}

// mathResult types sqrt, exp, ln, power and one-argument log, which
// Postgres defines for both double precision and numeric. A numeric
// argument with no float one resolves to the numeric version, the only
// exact match. Anything else resolves to double precision, the numeric
// category's preferred type, so integer and untyped arguments land
// there: sqrt(2) is float8, sqrt(2.0) numeric, power(2, 3.0) numeric,
// power(2.0, 3::float8) float8. Checked against Postgres 16's pg_typeof.
func mathResult(f *funcCall) (bytdb.ColType, error) {
	return pickMathVersion(f, false)
}

// powerOp evaluates the ^ operator (N-057) with power()'s own
// evaluator, so the two can never disagree: numeric ^ numeric through
// decimal.Pow when a numeric operand is present and no float one, else
// math.Pow with Postgres's two refusals (zero to a negative power, a
// negative base to a fractional one; both 2201F). Two integers take the
// float path, matching powArith's double precision result type.
func powerOp(l, r any) (any, error) {
	return scalarFuncs["power"].eval([]any{l, r})
}

// logResult types log. One argument follows mathResult. Two-argument
// log exists only as log(numeric, numeric), so integers and untyped
// arguments resolve to numeric too (log(2, 8) is 3.0000000000000000). A
// float argument, which Postgres refuses outright (no
// log(double precision, double precision)), keeps bytdb's float version,
// as before.
func logResult(f *funcCall) (bytdb.ColType, error) {
	return pickMathVersion(f, len(f.types) == 2)
}

// pickMathVersion is the shared rule: numeric when there is a numeric
// argument (or numericDefault) and no float one, else float. Untyped
// arguments are cast to the chosen type, and for the numeric version
// integer ones too. Evaluation then picks the version from the values
// alone (log(2, 8) arrives as two Decimals), and a placeholder describes
// as the chosen type.
func pickMathVersion(f *funcCall, numericDefault bool) (bytdb.ColType, error) {
	hasNum, hasFloat := false, false
	for _, t := range f.types {
		if !numericOrUnknown(t) {
			return "", noFunc(f.name, f.types)
		}
		hasNum = hasNum || t == bytdb.TNumeric
		hasFloat = hasFloat || t == bytdb.TFloat
	}
	res, cast := bytdb.ColType(bytdb.TFloat), "float8"
	if !hasFloat && (hasNum || numericDefault) {
		res, cast = bytdb.TNumeric, "numeric"
	}
	for i, t := range f.types {
		if t == tyUnknown || (t == bytdb.TInt && res == bytdb.TNumeric) {
			f.castArg(i, cast)
		}
	}
	return res, nil
}

// mathEval evaluates a function typed by mathResult or logResult. The
// version follows the values, which the typing made consistent: any
// float argument means the float version, and otherwise integers and
// Decimals go to the numeric one. A numeric-typed call never sees a
// float, and a float-typed call with integer-only arguments promotes
// them to float. Untyped arguments arrive already cast.
func mathEval(fl func([]float64) (float64, error), dec func([]bytdb.Decimal) (bytdb.Decimal, error)) func([]any) (any, error) {
	return func(a []any) (any, error) {
		numeric, float := false, false
		for _, v := range a {
			switch v.(type) {
			case bytdb.Decimal:
				numeric = true
			case float64:
				float = true
			}
		}
		if numeric && !float {
			ds := make([]bytdb.Decimal, len(a))
			for i, v := range a {
				d, ok := asDecimal(v)
				if !ok {
					return nil, serr.New("numeric argument expected")
				}
				ds[i] = d
			}
			r, err := dec(ds)
			if err != nil {
				return nil, decimalErr(err)
			}
			return r, nil
		}
		xs := make([]float64, len(a))
		for i, v := range a {
			switch n := v.(type) {
			case int64:
				xs[i] = float64(n)
			case float64:
				xs[i] = n
			case bytdb.Decimal:
				xs[i] = n.Float64()
			default:
				return nil, serr.New("numeric argument expected")
			}
		}
		r, err := fl(xs)
		if err != nil {
			return nil, decimalErr(err)
		}
		return r, nil
	}
}

// floatLogArg is the float logarithms' domain check, worded as
// Postgres's dlog1/dlog10 word it.
func floatLogArg(x float64) error {
	switch {
	case x == 0:
		return decimal.ErrLogZero
	case x < 0:
		return decimal.ErrLogNegative
	}
	return nil
}

// floatResult accepts numeric arguments and returns float.
func floatResult(f *funcCall) (bytdb.ColType, error) {
	for _, t := range f.types {
		if !numericOrUnknown(t) {
			return "", noFunc(f.name, f.types)
		}
	}
	return bytdb.TFloat, nil
}

// textArgs checks every argument is text (or untyped) and returns ret.
func textArgs(ret bytdb.ColType, intArgs ...int) func(f *funcCall) (bytdb.ColType, error) {
	return func(f *funcCall) (bytdb.ColType, error) {
		for i, t := range f.types {
			isInt := false
			for _, j := range intArgs {
				isInt = isInt || i == j
			}
			if isInt {
				if !numericOrUnknown(t) {
					return "", noFunc(f.name, f.types)
				}
				continue
			}
			if !textOrUnknown(t) {
				return "", noFunc(f.name, f.types)
			}
		}
		return ret, nil
	}
}

// bitFunc types a function whose first argument is a bit string (an
// untyped literal read as one) and whose arguments at intArgs are
// integers, returning ret.
func bitFunc(ret bytdb.ColType, intArgs ...int) func(f *funcCall) (bytdb.ColType, error) {
	return func(f *funcCall) (bytdb.ColType, error) {
		for i, t := range f.types {
			switch {
			case slices.Contains(intArgs, i):
				if t != bytdb.TInt && t != tyNull && t != tyUnknown {
					return "", noFunc(f.name, f.types)
				}
				if t == tyUnknown {
					f.castArg(i, "bigint")
				}
			case bitType(t) || t == tyNull:
			case t == tyUnknown:
				f.castArg(i, "varbit")
			default:
				return "", noFunc(f.name, f.types)
			}
		}
		return ret, nil
	}
}

// translateRunes is Postgres's translate over characters: a rune of s
// that occurs in from maps to the rune at its first position there in
// to, and is dropped when to has no rune at that position.
//
// An ASCII byte of s, the common case, maps through a table built from
// from's ASCII runes (NP-45); it used to search from rune by rune for
// every character of s. Other runes still search from. An invalid byte
// of s reads as U+FFFD and is written as U+FFFD, as ranging over s did.
func translateRunes(s, from, to string) string {
	fr, tr := []rune(from), []rune(to)
	// tab[c] is 1 + the first index of ASCII rune c in fr, 0 if absent:
	// filling from the end leaves the first index.
	var tab [utf8.RuneSelf]int32
	wide := false // fr holds a non-ASCII rune
	for i := len(fr) - 1; i >= 0; i-- {
		if r := fr[i]; r < utf8.RuneSelf {
			tab[r] = int32(i) + 1
		} else {
			wide = true
		}
	}
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); {
		if c := s[i]; c < utf8.RuneSelf {
			i++
			switch k := int(tab[c]) - 1; {
			case k < 0:
				b.WriteByte(c)
			case k < len(tr):
				b.WriteRune(tr[k])
			}
			continue
		}
		c, w := utf8.DecodeRuneInString(s[i:])
		i += w
		k := -1
		if wide {
			k = slices.Index(fr, c)
		}
		switch {
		case k < 0:
			b.WriteRune(c)
		case k < len(tr):
			b.WriteRune(tr[k])
		}
	}
	return b.String()
}

// ciLiteralRegexp matches needle literally and case-insensitively, as
// the citext functions' regexp_replace(needle, '([^a-zA-Z_0-9])',
// E'\\\1', 'g') quoting plus the 'i' flag does. Go's (?i) folds case
// by Unicode simple folding, as Postgres's regex engine does per
// character. An empty needle matches the empty string at every
// position, as Postgres's empty pattern does.
//
// It compiles once per needle, through ciNeedleCache (NP-45): it used
// to compile on every call, which is every row of replace(citext_col,
// ...). The cache is keyed by the needle as given, so a hit neither
// quotes it nor hashes a struct (see patCache).
func ciLiteralRegexp(needle string) (*regexp.Regexp, error) {
	if re, ok := ciNeedleCache.load(needle); ok {
		return re.(*regexp.Regexp), nil
	}
	re, err := buildRegexp(patKey{pat: regexp.QuoteMeta(needle), fn: true, prefix: "(?i)"})
	if err != nil {
		return nil, err
	}
	return ciNeedleCache.store(needle, re).(*regexp.Regexp), nil
}

var ciNeedleCache = newBoundedCache[string](256)

// pgRegexpRepl expands a regexp_replace replacement string for one
// match m: \& is the match, \\ a backslash, \1..\9 a capture group
// (a quoted literal pattern has none, so they expand to nothing), and
// any other backslash is kept with the character after it.
func pgRegexpRepl(repl, m string) string {
	if !strings.Contains(repl, `\`) {
		return repl
	}
	var b strings.Builder
	for i := 0; i < len(repl); i++ {
		c := repl[i]
		if c != '\\' || i+1 == len(repl) {
			b.WriteByte(c)
			continue
		}
		i++
		switch d := repl[i]; {
		case d == '&':
			b.WriteString(m)
		case d == '\\':
			b.WriteByte('\\')
		case d >= '1' && d <= '9':
			// No capture groups in a quoted literal: nothing.
		default:
			b.WriteByte('\\')
			b.WriteByte(d)
		}
	}
	return b.String()
}

// overlayType types overlay: a bytea first argument makes it bytea's
// (the replacement bytea too, an untyped literal read as one), else
// bitOrText's rule picks the bit or the text version. Positions 2 and 3
// are integers.
func overlayType(f *funcCall) (bytdb.ColType, error) {
	if len(f.types) > 0 && f.types[0] == bytdb.TBytes {
		for i, t := range f.types {
			switch {
			case i >= 2:
				if !numericOrUnknown(t) {
					return "", noFunc(f.name, f.types)
				}
			case t == tyUnknown:
				f.castArg(i, "bytea")
			case t != bytdb.TBytes && t != tyNull:
				return "", noFunc(f.name, f.types)
			}
		}
		return bytdb.TBytes, nil
	}
	return bitOrText(textArgs(bytdb.TString, 2, 3), bytdb.TBit, 2, 3)(f)
}

// spliceOverlay is text_overlay on a slice: s[:from-1] + r + s[from-1+n:],
// with both cuts clamped to s the way text_substring clamps them (from
// is at least 1; a tail before the start of s keeps all of s).
func spliceOverlay[T any](s, r []T, from, n int64) []T {
	head := min(from-1, int64(len(s)))
	// satAdd: from-1+n wrapped for a huge (or hugely negative) count,
	// keeping the whole tail instead of none of it (NP-25).
	tail := max(min(satAdd(from-1, n), int64(len(s))), 0)
	out := make([]T, 0, int(head)+len(r)+len(s)-int(tail))
	out = append(out, s[:head]...)
	out = append(out, r...)
	return append(out, s[tail:]...)
}

// bitOrText types a text function that also takes bit strings: when its
// first argument is one, every non-integer argument must be one (an
// untyped literal read as one) and the result is bitRet; otherwise the
// text typing applies.
func bitOrText(text func(*funcCall) (bytdb.ColType, error), bitRet bytdb.ColType, intArgs ...int) func(*funcCall) (bytdb.ColType, error) {
	bits := bitFunc(bitRet, intArgs...)
	return func(f *funcCall) (bytdb.ColType, error) {
		if len(f.types) > 0 && bitType(f.types[0]) {
			return bits(f)
		}
		return text(f)
	}
}

// intervalFunc types a one-interval-argument function returning an
// interval (justify_*): an untyped literal is read as an interval.
func intervalFunc(f *funcCall) (bytdb.ColType, error) {
	switch f.types[0] {
	case bytdb.TInterval, tyNull:
	case tyUnknown:
		f.castArg(0, "interval")
	default:
		return "", noFunc(f.name, f.types)
	}
	return bytdb.TInterval, nil
}

// temporalArg makes argument i a timestamp for evaluation: a date
// becomes its midnight, an untyped literal is read as a timestamp.
func temporalArg(f *funcCall, i int) error {
	switch f.types[i] {
	case bytdb.TTimestamp:
	case bytdb.TDate, tyUnknown:
		f.castArg(i, "timestamp")
	case tyNull:
	default:
		return noFunc(f.name, f.types)
	}
	return nil
}

// textArg makes argument i renderable by textOf: the types whose
// runtime value is not their text — a timestamp or date (a count), a
// uuid (16 bytes), money (a count of cents, which rendered as 150 for
// $1.50 in concat until N-091) and jsonb (compact canonical text, where
// the output form is {"a": 1}: N-098) — are cast to text first.
// Numbers, booleans and bytea render by textOf as Postgres's output
// functions do (true is 't', not the 'true' a ::text cast gives).
func textArg(f *funcCall, i int) {
	switch f.types[i] {
	case bytdb.TTimestamp, bytdb.TDate, bytdb.TUUID, bytdb.TMoney, bytdb.TJSONB:
		f.castArg(i, "text")
	}
}

var scalarFuncs map[string]*scalarFunc

func init() {
	// num reads a float argument. A numeric converts here, which is the
	// float8 fallback for the functions without a numeric
	// implementation (sqrt, exp, ln, log, power, cbrt; plan decision Q9).
	num := func(v any) (float64, bool) {
		switch n := v.(type) {
		case int64:
			return float64(n), true
		case float64:
			return n, true
		case bytdb.Decimal:
			return n.Float64(), true
		}
		return 0, false
	}
	str := func(v any) string {
		if s, ok := v.(string); ok {
			return s
		}
		return fmt.Sprint(v)
	}
	// intArg reads an integer argument. An integral float64 or numeric
	// is accepted; one beyond int64 is "integer out of range" — int64(f)
	// of an out-of-range float is implementation-defined in Go (it came
	// back as MinInt64), and numeric arguments used to be refused
	// outright (NP-25).
	intArg := func(v any) (int64, error) {
		switch n := v.(type) {
		case int64:
			return n, nil
		case float64:
			if n != math.Trunc(n) {
				return 0, serr.New("integer argument expected", "value", fmt.Sprint(n))
			}
			if n < -(1<<63) || n >= 1<<63 {
				return 0, serr.New("integer out of range", "value", fmt.Sprint(n))
			}
			return int64(n), nil
		case bytdb.Decimal:
			if !n.IsFinite() || !n.IsInteger() {
				return 0, serr.New("integer argument expected", "value", n.String())
			}
			i, ok := n.Int64()
			if !ok {
				return 0, serr.New("integer out of range", "value", n.String())
			}
			return i, nil
		}
		return 0, serr.New("integer argument expected", "value", fmt.Sprint(v))
	}
	floatFn := func(fn func(float64) (float64, error)) func([]any) (any, error) {
		return func(a []any) (any, error) {
			x, ok := num(a[0])
			if !ok {
				return nil, serr.New("numeric argument expected")
			}
			return fn(x)
		}
	}
	// keepInt applies a whole-number function: an integer is itself, a
	// numeric goes through decFn (exact, scale 0), a float through fn.
	keepIntDec := func(fn func(float64) float64, decFn func(bytdb.Decimal) bytdb.Decimal) func([]any) (any, error) {
		return func(a []any) (any, error) {
			if n, ok := a[0].(int64); ok {
				return n, nil // ceil/floor/round/trunc of an integer is itself
			}
			if d, ok := a[0].(bytdb.Decimal); ok {
				return decFn(d), nil
			}
			x, ok := num(a[0])
			if !ok {
				return nil, serr.New("numeric argument expected")
			}
			return fn(x), nil
		}
	}
	// scaled applies fn at n decimal places: round(2.345, 2) = 2.35. An
	// integer or numeric x takes numeric's exact path (decFn at the
	// places, half away from zero for round), whose result is numeric
	// with max(places, 0) digits after the point: round(5, 1) is 5.0.
	scaled := func(fn func(float64) float64, decFn func(bytdb.Decimal, int32) bytdb.Decimal) func([]any) (any, error) {
		one := keepIntDec(fn, func(d bytdb.Decimal) bytdb.Decimal { return decFn(d, 0) })
		return func(a []any) (any, error) {
			if len(a) == 1 {
				return one(a)
			}
			if d, ok := asDecimal(a[0]); ok {
				places, err := intArg(a[1])
				if err != nil {
					return nil, err
				}
				// Postgres clamps the places to numeric's display range.
				places = max(min(places, decimal.MaxScale), -decimal.MaxIntDigits)
				return decFn(d, int32(places)), nil
			}
			x, ok := num(a[0])
			if !ok {
				return nil, serr.New("numeric argument expected")
			}
			places, err := intArg(a[1])
			if err != nil {
				return nil, err
			}
			p := math.Pow(10, float64(places))
			return fn(x*p) / p, nil
		}
	}
	runes := func(s string) []rune { return []rune(s) }
	pad := func(left bool) func([]any) (any, error) {
		return func(a []any) (any, error) {
			s := runes(str(a[0]))
			n, err := intArg(a[1])
			if err != nil {
				return nil, err
			}
			fill := []rune(" ")
			if len(a) > 2 {
				fill = runes(str(a[2]))
			}
			if n <= int64(len(s)) {
				return string(s[:max(n, 0)]), nil // Postgres truncates to n
			}
			if len(fill) == 0 {
				return string(s), nil
			}
			// n is a character count from the query; it was allocated as
			// a []rune before any check, so lpad('a', 10000000000) asked
			// for 40 GB (NP-16). Refuse a length past the cap, then build
			// the padding as bytes, checking the total as it grows (a
			// multibyte fill makes it up to 4 bytes per character).
			if n > maxStringBytes {
				return nil, errStringTooLarge()
			}
			need := int(n) - len(s)
			var padding strings.Builder
			padding.Grow(need)
			for i := 0; i < need; i++ {
				padding.WriteRune(fill[i%len(fill)])
				if padding.Len() > maxStringBytes {
					return nil, errStringTooLarge()
				}
			}
			if left {
				return padding.String() + string(s), nil
			}
			return string(s) + padding.String(), nil
		}
	}
	trimFn := func(l, r bool) func([]any) (any, error) {
		return func(a []any) (any, error) {
			s, cut := str(a[0]), " "
			if len(a) > 1 {
				cut = str(a[1])
			}
			if l {
				s = strings.TrimLeft(s, cut)
			}
			if r {
				s = strings.TrimRight(s, cut)
			}
			return s, nil
		}
	}
	extremum := func(greatest bool) func([]any) (any, error) {
		return func(a []any) (any, error) {
			var best any
			for _, v := range a {
				if v == nil {
					continue // NULLs are ignored; all-NULL gives NULL
				}
				if best == nil {
					best = v
					continue
				}
				c, ok := compareVals(v, best)
				if !ok {
					return nil, serr.New("greatest/least arguments are not comparable")
				}
				if (greatest && c > 0) || (!greatest && c < 0) {
					best = v
				}
			}
			return best, nil
		}
	}
	// jsonbParse decodes a jsonb value for the functions that inspect
	// its shape. Numbers stay json.Number: jsonb holds any number
	// numeric can (up to 1e131071, N-100), and decoding into float64
	// failed past 1e308 with a misleading "invalid input syntax".
	jsonbParse := func(v any) (any, error) {
		dec := json.NewDecoder(strings.NewReader(str(v)))
		dec.UseNumber()
		var doc any
		if err := dec.Decode(&doc); err != nil {
			return nil, serr.New("invalid input syntax for type json")
		}
		return doc, nil
	}

	scalarFuncs = map[string]*scalarFunc{
		// --- math ---
		"abs": {min: 1, max: 1, typ: numericResult, eval: func(a []any) (any, error) {
			if n, ok := a[0].(int64); ok {
				if n == math.MinInt64 {
					return nil, errIntRange()
				}
				if n < 0 {
					return -n, nil
				}
				return n, nil
			}
			if d, ok := a[0].(bytdb.Decimal); ok {
				return d.Abs(), nil // keeps the scale: abs(-2.50) is 2.50
			}
			x, ok := num(a[0])
			if !ok {
				return nil, serr.New("numeric argument expected")
			}
			return math.Abs(x), nil
		}},
		// round and trunc follow numeric's rules: half away from zero, and
		// an optional number of decimal places.
		"round":   {min: 1, max: 2, typ: roundResult, eval: scaled(math.Round, bytdb.Decimal.Round)},
		"trunc":   {min: 1, max: 2, typ: roundResult, eval: scaled(math.Trunc, bytdb.Decimal.Trunc)},
		"ceil":    {min: 1, max: 1, typ: numericResult, eval: keepIntDec(math.Ceil, bytdb.Decimal.Ceil)},
		"ceiling": {min: 1, max: 1, typ: numericResult, eval: keepIntDec(math.Ceil, bytdb.Decimal.Ceil)},
		"floor":   {min: 1, max: 1, typ: numericResult, eval: keepIntDec(math.Floor, bytdb.Decimal.Floor)},
		"sign": {min: 1, max: 1, typ: numericResult, eval: func(a []any) (any, error) {
			if d, ok := a[0].(bytdb.Decimal); ok {
				if d.IsNaN() {
					return d, nil // sign(NaN) is NaN (N-051); the infinities are ±1
				}
				return decimal.FromInt64(int64(d.Sign())), nil // numeric -1, 0 or 1
			}
			if n, ok := a[0].(int64); ok {
				switch {
				case n > 0:
					return int64(1), nil
				case n < 0:
					return int64(-1), nil
				}
				return int64(0), nil
			}
			x, _ := num(a[0])
			switch {
			case x > 0:
				return 1.0, nil
			case x < 0:
				return -1.0, nil
			}
			return 0.0, nil
		}},
		"mod": {min: 2, max: 2, typ: numericResult, eval: func(a []any) (any, error) {
			_, xd := a[0].(bytdb.Decimal)
			_, yd := a[1].(bytdb.Decimal)
			if xd || yd {
				x, xok := asDecimal(a[0])
				y, yok := asDecimal(a[1])
				if xok && yok {
					return decimalArith("%", x, y)
				}
			}
			if x, ok := a[0].(int64); ok {
				if y, ok := a[1].(int64); ok {
					if y == 0 {
						return nil, serr.New("division by zero")
					}
					if y == -1 {
						return int64(0), nil // MinInt64 % -1 would trap
					}
					return x % y, nil
				}
			}
			x, _ := num(a[0])
			y, _ := num(a[1])
			if y == 0 {
				return nil, serr.New("division by zero")
			}
			return math.Mod(x, y), nil
		}},
		// sqrt, exp, ln, log and power exist for double precision and for
		// numeric, as in Postgres: mathResult (logResult for log) picks
		// the version, and mathEval runs the matching one. The numeric
		// versions are decimal.Sqrt/Exp/Ln/Log/Pow, which reproduce
		// Postgres's result scales and digits (sqrt(16.0) is
		// 4.000000000000000). cbrt has no numeric version in Postgres
		// either, so a numeric argument converts to float8.
		"power": {min: 2, max: 2, typ: mathResult, eval: mathEval(
			func(x []float64) (float64, error) {
				switch {
				case x[0] == 0 && x[1] < 0:
					return 0, decimal.ErrPowZeroNeg
				case x[0] < 0 && x[1] != math.Trunc(x[1]):
					return 0, decimal.ErrPowNegNonInt
				}
				return math.Pow(x[0], x[1]), nil
			},
			func(d []bytdb.Decimal) (bytdb.Decimal, error) { return decimal.Pow(d[0], d[1]) })},
		"sqrt": {min: 1, max: 1, typ: mathResult, eval: mathEval(
			func(x []float64) (float64, error) {
				if x[0] < 0 {
					return 0, decimal.ErrSqrtNegative
				}
				return math.Sqrt(x[0]), nil
			},
			func(d []bytdb.Decimal) (bytdb.Decimal, error) { return decimal.Sqrt(d[0]) })},
		"cbrt": {min: 1, max: 1, typ: floatResult, eval: floatFn(func(x float64) (float64, error) { return math.Cbrt(x), nil })},
		"exp": {min: 1, max: 1, typ: mathResult, eval: mathEval(
			func(x []float64) (float64, error) { return math.Exp(x[0]), nil },
			func(d []bytdb.Decimal) (bytdb.Decimal, error) { return decimal.Exp(d[0]) })},
		"ln": {min: 1, max: 1, typ: mathResult, eval: mathEval(
			func(x []float64) (float64, error) {
				if err := floatLogArg(x[0]); err != nil {
					return 0, err
				}
				return math.Log(x[0]), nil
			},
			func(d []bytdb.Decimal) (bytdb.Decimal, error) { return decimal.Ln(d[0]) })},
		// log(x) is base 10; log(b, x) is base b.
		"log": {min: 1, max: 2, typ: logResult, eval: mathEval(
			func(x []float64) (float64, error) {
				if len(x) == 1 {
					if err := floatLogArg(x[0]); err != nil {
						return 0, err
					}
					return math.Log10(x[0]), nil
				}
				if err := floatLogArg(x[0]); err != nil {
					return 0, err
				}
				if err := floatLogArg(x[1]); err != nil {
					return 0, err
				}
				if x[0] == 1 {
					return 0, decimal.ErrDivByZero
				}
				return math.Log(x[1]) / math.Log(x[0]), nil
			},
			func(d []bytdb.Decimal) (bytdb.Decimal, error) {
				if len(d) == 1 {
					return decimal.Log(decimal.FromInt64(10), d[0])
				}
				return decimal.Log(d[0], d[1])
			})},
		// The scale functions (Postgres 13+): scale is the display
		// scale; min_scale the smallest that shows the value exactly;
		// trim_scale the value at that scale. NaN and the infinities
		// have no digits, so scale and min_scale are NULL for them, and
		// trim_scale returns them unchanged (N-051).
		"scale": {min: 1, max: 1, typ: numericArg(bytdb.TInt), eval: func(a []any) (any, error) {
			d, _ := asDecimal(a[0])
			if !d.IsFinite() {
				return nil, nil
			}
			return int64(d.Scale()), nil
		}},
		"min_scale": {min: 1, max: 1, typ: numericArg(bytdb.TInt), eval: func(a []any) (any, error) {
			d, _ := asDecimal(a[0])
			if !d.IsFinite() {
				return nil, nil
			}
			return int64(d.Normalize().Scale()), nil
		}},
		"trim_scale": {min: 1, max: 1, typ: numericArg(bytdb.TNumeric), eval: func(a []any) (any, error) {
			d, _ := asDecimal(a[0])
			return d.Normalize(), nil
		}},
		"pi":     {min: 0, max: 0, ret: bytdb.TFloat, eval: func([]any) (any, error) { return math.Pi, nil }},
		"random": {min: 0, max: 0, ret: bytdb.TFloat, eval: func([]any) (any, error) { return rand.Float64(), nil }},
		// greatest/least ignore NULLs; the typing pass unifies their
		// arguments (typer.funcExpr), as it does coalesce's.
		"greatest": {min: 1, max: -1, nullSafe: true, eval: extremum(true)},
		"least":    {min: 1, max: -1, nullSafe: true, eval: extremum(false)},

		// --- strings ---
		// substring of a bit string is a bit string (Postgres's bitsubstr
		// returns bit): the same positions over its '0'/'1' text (N-053).
		"substring": {min: 2, max: 3, typ: bitOrText(textArgs(bytdb.TString, 1, 2), bytdb.TBit, 1, 2), eval: func(a []any) (any, error) {
			r := runes(str(a[0]))
			from, err := intArg(a[1])
			if err != nil {
				return nil, err
			}
			// Positions are 1-based; a start before 1 still counts toward
			// the length, as in Postgres: substring('abc', 0, 2) is 'a'.
			end := int64(len(r)) + 1
			if len(a) > 2 {
				n, err := intArg(a[2])
				if err != nil {
					return nil, err
				}
				if n < 0 {
					return nil, serr.New("negative substring length not allowed")
				}
				// Saturating: from+n overflowed for a huge length and
				// wrapped negative, so substring('abc', 2, MaxInt64) was
				// '' instead of 'bc' (NP-25).
				end = min(satAdd(from, n), end)
			}
			from = max(from, 1)
			if from >= end {
				return "", nil
			}
			return string(r[from-1 : end-1]), nil
		}},
		// overlay(s placing r from n [for m]) (N-067): s with m
		// characters from position n replaced by r, m defaulting to r's
		// length. Text, bit strings (their '0'/'1' text, one byte per
		// bit, so the same code serves) and bytea, as Postgres defines
		// textoverlay, bitoverlay and byteaoverlay.
		//
		// It is Postgres's text_overlay over runes (or bytes for bytea):
		// substring(s, 1, n-1) || r || substring(s, n+m). A start before
		// 1 is refused as Postgres refuses it (the SQL standard defines
		// OVERLAY through SUBSTRING, hence "negative substring length");
		// m may be negative, which reaches back before n.
		"overlay": {min: 3, max: 4, typ: overlayType, eval: func(a []any) (any, error) {
			from, err := intArg(a[2])
			if err != nil {
				return nil, err
			}
			if from <= 0 {
				return nil, serr.New("negative substring length not allowed")
			}
			count := func(def int) (int64, error) {
				if len(a) > 3 {
					return intArg(a[3])
				}
				return int64(def), nil
			}
			if b, ok := a[0].([]byte); ok {
				r, _ := a[1].([]byte)
				n, err := count(len(r))
				if err != nil {
					return nil, err
				}
				return spliceOverlay(b, r, from, n), nil
			}
			sr, rr := runes(str(a[0])), runes(str(a[1]))
			n, err := count(len(rr))
			if err != nil {
				return nil, err
			}
			return string(spliceOverlay(sr, rr, from, n)), nil
		}},
		"left": {min: 2, max: 2, typ: textArgs(bytdb.TString, 1), eval: func(a []any) (any, error) {
			r := runes(str(a[0]))
			n, err := intArg(a[1])
			if err != nil {
				return nil, err
			}
			if n < 0 {
				n = max(int64(len(r))+n, 0)
			}
			return string(r[:min(n, int64(len(r)))]), nil
		}},
		"right": {min: 2, max: 2, typ: textArgs(bytdb.TString, 1), eval: func(a []any) (any, error) {
			r := runes(str(a[0]))
			n, err := intArg(a[1])
			if err != nil {
				return nil, err
			}
			if n < 0 {
				n = max(int64(len(r))+n, 0)
			}
			n = min(n, int64(len(r)))
			return string(r[int64(len(r))-n:]), nil
		}},
		"btrim": {min: 1, max: 2, typ: textArgs(bytdb.TString), eval: trimFn(true, true)},
		"ltrim": {min: 1, max: 2, typ: textArgs(bytdb.TString), eval: trimFn(true, false)},
		"rtrim": {min: 1, max: 2, typ: textArgs(bytdb.TString), eval: trimFn(false, true)},
		"replace": {min: 3, max: 3, typ: textArgs(bytdb.TString), eval: func(a []any) (any, error) {
			s, from, to := str(a[0]), str(a[1]), str(a[2])
			// An empty search string leaves s as is, as Postgres's
			// replace_text does; strings.ReplaceAll inserted the
			// replacement between every character instead.
			if from == "" {
				return s, nil
			}
			// The output size is known before building it: refuse one
			// past the cap rather than allocate it (NP-16).
			if grow := len(to) - len(from); grow > 0 {
				if cnt := strings.Count(s, from); int64(len(s))+int64(cnt)*int64(grow) > maxStringBytes {
					return nil, errStringTooLarge()
				}
			}
			return strings.ReplaceAll(s, from, to), nil
		}},
		// strpos is also POSITION(b IN a) — for bit strings too (N-053).
		"strpos": {min: 2, max: 2, typ: bitOrText(textArgs(bytdb.TInt), bytdb.TInt), eval: func(a []any) (any, error) {
			s, sub := str(a[0]), str(a[1])
			i := strings.Index(s, sub)
			if i < 0 {
				return int64(0), nil
			}
			return int64(utf8.RuneCountInString(s[:i]) + 1), nil
		}},
		// translate(s, from, to): each character of s found in from
		// becomes the character at the same place in to, or is dropped
		// when to is shorter; the first occurrence in from wins
		// (N-068, Postgres's translate).
		"translate": {min: 3, max: 3, typ: textArgs(bytdb.TString), eval: func(a []any) (any, error) {
			return translateRunes(str(a[0]), str(a[1]), str(a[2])), nil
		}},
		// The citext versions (N-068) that need their own evaluation;
		// typer.citextCall routes a citext call here. The "~ci" names
		// cannot be written (no identifier contains '~'), and exprName
		// drops the suffix, so the column is still "replace". Both follow
		// the citext extension's SQL definitions, which go through the
		// regex functions with the 'i' flag and the needle quoted:
		//
		//   replace:    regexp_replace(s, quote(from), to, 'gi')
		//   split_part: (regexp_split_to_array(s, quote(d), 'i'))[n]
		//
		// so the match ignores case, the rest of s keeps its own, and
		// to's \& and \\ are regexp_replace's escapes. split_part reads
		// an array subscript: 0, negative or past the end is NULL, not
		// text split_part's error or count from the end.
		"replace~ci": {min: 3, max: 3, ret: bytdb.TString, eval: func(a []any) (any, error) {
			re, err := ciLiteralRegexp(str(a[1]))
			if err != nil {
				return nil, err
			}
			repl, s := str(a[2]), str(a[0])
			// Built by hand rather than ReplaceAllStringFunc so the
			// output can be capped as it grows (NP-16).
			var b strings.Builder
			last := 0
			for _, m := range re.FindAllStringIndex(s, -1) {
				b.WriteString(s[last:m[0]])
				b.WriteString(pgRegexpRepl(repl, s[m[0]:m[1]]))
				last = m[1]
				if b.Len() > maxStringBytes {
					return nil, errStringTooLarge()
				}
			}
			b.WriteString(s[last:])
			return b.String(), nil
		}},
		// translate's citext version is the extension's
		//
		//   translate(translate(s, lower(f), t), upper(f), t)
		//
		// evaluated in one call. Spelling it as that nested tree (as
		// citextRewrite once did) shared s and t between both calls: a
		// citext translate nested N deep in s built a 2^N-path tree that
		// every later pass walked path by path (NP-11).
		"translate~ci": {min: 3, max: 3, ret: bytdb.TString, eval: func(a []any) (any, error) {
			if a[0] == nil || a[1] == nil || a[2] == nil {
				return nil, nil // strict, as translate is
			}
			from, to := str(a[1]), str(a[2])
			inner := translateRunes(str(a[0]), strings.ToLower(from), to)
			return translateRunes(inner, strings.ToUpper(from), to), nil
		}},
		"split_part~ci": {min: 3, max: 3, ret: bytdb.TString, eval: func(a []any) (any, error) {
			n, err := intArg(a[2])
			if err != nil {
				return nil, err
			}
			re, err := ciLiteralRegexp(str(a[1]))
			if err != nil {
				return nil, err
			}
			parts := re.Split(str(a[0]), -1)
			if n < 1 || n > int64(len(parts)) {
				return nil, nil
			}
			return parts[n-1], nil
		}},
		"split_part": {min: 3, max: 3, typ: textArgs(bytdb.TString, 2), eval: func(a []any) (any, error) {
			n, err := intArg(a[2])
			if err != nil {
				return nil, err
			}
			if n == 0 {
				return nil, serr.New("field position must not be zero")
			}
			s, d := str(a[0]), str(a[1])
			var parts []string
			if d == "" {
				parts = []string{s}
			} else {
				parts = strings.Split(s, d)
			}
			if n < 0 {
				n = int64(len(parts)) + n + 1 // counted from the end (Postgres 14)
			}
			if n < 1 || n > int64(len(parts)) {
				return "", nil
			}
			return parts[n-1], nil
		}},
		"repeat": {min: 2, max: 2, typ: textArgs(bytdb.TString, 1), eval: func(a []any) (any, error) {
			n, err := intArg(a[1])
			if err != nil {
				return nil, err
			}
			if n <= 0 {
				return "", nil
			}
			s := str(a[0])
			// Divided rather than multiplied: len(s)*n overflowed int64
			// for n near 2^62, wrapped negative, passed the cap, and
			// strings.Repeat panicked (NP-16).
			if len(s) > 0 && n > maxStringBytes/int64(len(s)) {
				return nil, errStringTooLarge()
			}
			return strings.Repeat(s, int(n)), nil
		}},
		"reverse": {min: 1, max: 1, typ: textArgs(bytdb.TString), eval: func(a []any) (any, error) {
			r := runes(str(a[0]))
			for i, j := 0, len(r)-1; i < j; i, j = i+1, j-1 {
				r[i], r[j] = r[j], r[i]
			}
			return string(r), nil
		}},
		"lpad": {min: 2, max: 3, typ: textArgs(bytdb.TString, 1), eval: pad(true)},
		"rpad": {min: 2, max: 3, typ: textArgs(bytdb.TString, 1), eval: pad(false)},
		"initcap": {min: 1, max: 1, typ: textArgs(bytdb.TString), eval: func(a []any) (any, error) {
			r := runes(str(a[0]))
			start := true
			for i, c := range r {
				if unicode.IsLetter(c) || unicode.IsDigit(c) {
					if start {
						r[i] = unicode.ToUpper(c)
					} else {
						r[i] = unicode.ToLower(c)
					}
					start = false
				} else {
					start = true
				}
			}
			return string(r), nil
		}},
		"starts_with": {min: 2, max: 2, typ: textArgs(bytdb.TBool), eval: func(a []any) (any, error) { return strings.HasPrefix(str(a[0]), str(a[1])), nil }},
		"md5": {min: 1, max: 1, typ: textArgs(bytdb.TString), eval: func(a []any) (any, error) {
			sum := md5.Sum([]byte(str(a[0])))
			return hex.EncodeToString(sum[:]), nil
		}},
		"ascii": {min: 1, max: 1, typ: textArgs(bytdb.TInt), eval: func(a []any) (any, error) {
			// DecodeRuneInString reports both an empty string and bad
			// UTF-8 as RuneError, but so it does a real U+FFFD, which is
			// three bytes (NP-36). The size tells them apart. ascii(chr(65533))
			// used to be 0; Postgres says 65533. Text is valid UTF-8 by the
			// time it gets here, so size 0 (empty) is the only 0 left.
			r, size := utf8.DecodeRuneInString(str(a[0]))
			if size == 0 {
				return int64(0), nil
			}
			return int64(r), nil
		}},
		"chr": {min: 1, max: 1, typ: textArgs(bytdb.TString, 0), eval: func(a []any) (any, error) {
			n, err := intArg(a[0])
			if err != nil {
				return nil, err
			}
			// Postgres's checks, messages and codes (NP-36): a negative
			// number is 22023, the rest 54000. A UTF-16 surrogate half
			// (U+D800-U+DFFF) is a code point but no character, and UTF-8
			// cannot encode it. string(rune) quietly made it U+FFFD.
			switch {
			case n < 0:
				return nil, serr.New("character number must be positive")
			case n == 0:
				return nil, serr.New("null character not permitted")
			case n > unicode.MaxRune:
				return nil, serr.New("requested character too large for encoding: " + strconv.FormatInt(n, 10))
			case n >= 0xD800 && n <= 0xDFFF:
				return nil, serr.New("requested character not valid for encoding: " + strconv.FormatInt(n, 10))
			}
			return string(rune(n)), nil
		}},
		// bit_length of text or bytea is 8 bits per byte. Over a bit
		// string the typing pass rewrites it to the bit count first.
		"bit_length": {min: 1, max: 1, typ: func(f *funcCall) (bytdb.ColType, error) {
			if t := f.types[0]; !textOrUnknown(t) && t != bytdb.TBytes {
				return "", noFunc(f.name, f.types)
			}
			return bytdb.TInt, nil
		}, eval: func(a []any) (any, error) {
			if b, ok := a[0].([]byte); ok {
				return 8 * int64(len(b)), nil
			}
			return 8 * int64(len(str(a[0]))), nil
		}},
		"octet_length": {min: 1, max: 1, typ: func(f *funcCall) (bytdb.ColType, error) {
			if t := f.types[0]; !textOrUnknown(t) && t != bytdb.TBytes {
				return "", noFunc(f.name, f.types)
			}
			return bytdb.TInt, nil
		}, eval: func(a []any) (any, error) {
			if b, ok := a[0].([]byte); ok {
				return int64(len(b)), nil
			}
			return int64(len(str(a[0]))), nil
		}},
		// concat and concat_ws skip NULLs and render other values as text
		// (typing casts typed non-text arguments to text first).
		"concat": {min: 1, max: -1, nullSafe: true, typ: func(f *funcCall) (bytdb.ColType, error) {
			for i := range f.types {
				textArg(f, i)
			}
			return bytdb.TString, nil
		}, eval: func(a []any) (any, error) {
			var b strings.Builder
			for _, v := range a {
				if v != nil {
					b.WriteString(textOf(v))
				}
			}
			return b.String(), nil
		}},
		"concat_ws": {min: 2, max: -1, nullSafe: true, typ: func(f *funcCall) (bytdb.ColType, error) {
			for i := range f.types {
				textArg(f, i)
			}
			return bytdb.TString, nil
		}, eval: func(a []any) (any, error) {
			if a[0] == nil {
				return nil, nil // a NULL separator makes the result NULL
			}
			var parts []string
			for _, v := range a[1:] {
				if v != nil {
					parts = append(parts, textOf(v))
				}
			}
			return strings.Join(parts, textOf(a[0])), nil
		}},

		// --- date/time (a timestamp is its microsecond count; typing
		// turns a date argument into its midnight) ---
		"date_part": {min: 2, max: 2, typ: func(f *funcCall) (bytdb.ColType, error) {
			if !textOrUnknown(f.types[0]) {
				return "", noFunc(f.name, f.types)
			}
			if f.types[1] == bytdb.TInterval {
				return bytdb.TFloat, nil
			}
			return bytdb.TFloat, temporalArg(f, 1)
		}, eval: func(a []any) (any, error) {
			// date_part is float8 in Postgres, before and after 14, and
			// stays so here: it is the float form callers who want one
			// can ask for. EXTRACT has its own entry below (N-065).
			if iv, ok := a[1].(bytdb.Interval); ok {
				return nullIfNoPart(iv.Part(str(a[0])))
			}
			micros, ok := a[1].(int64)
			if !ok {
				return nil, serr.New("timestamp argument expected")
			}
			return timestampPart(str(a[0]), micros, false)
		}},
		// EXTRACT(field FROM x), which the parser lowers to
		// extract('field', x): Postgres 14+'s numeric result (OID 1700,
		// decimal.Decimal to a Go caller), with the digits Postgres
		// shows — extract(second …) keeps six decimals, extract(epoch
		// from a timestamp) too (N-065). Before N-065 EXTRACT lowered to
		// date_part and was float8.
		//
		//	argument   resolves to       rules
		//	timestamp  extract           timestamptz_part_common
		//	date       extract~date      extract_date: whole numbers,
		//	                             time-of-day units refused
		//	interval   extract           interval.Extract
		//
		// A date keeps its type rather than being cast to a timestamp
		// (date_part's rule), because Postgres's extract(… from date) is
		// its own function: epoch is 1577836800, not 1577836800.000000,
		// and hour is an error, not 0.
		"extract": {min: 2, max: 2, typ: func(f *funcCall) (bytdb.ColType, error) {
			if !textOrUnknown(f.types[0]) {
				return "", noFunc("pg_catalog.extract", f.types)
			}
			switch f.types[1] {
			case bytdb.TTimestamp, bytdb.TInterval, tyNull:
			case bytdb.TDate:
				f.variant = "extract" + dateVariantSuffix
			case tyUnknown:
				// Postgres calls extract(year from '2024-01-01') ambiguous
				// (42725); bytdb reads the literal, or a parameter, as a
				// timestamp, as date_part does, so Describe reports
				// extract(year from $1)'s $1 as a timestamp.
				f.castArg(1, "timestamp")
			default:
				return "", noFunc("pg_catalog.extract", f.types)
			}
			return bytdb.TNumeric, nil
		}, eval: func(a []any) (any, error) {
			if iv, ok := a[1].(bytdb.Interval); ok {
				return nullIfNoPart(iv.Extract(str(a[0])))
			}
			micros, ok := a[1].(int64)
			if !ok {
				return nil, serr.New("timestamp argument expected")
			}
			return timestampPart(str(a[0]), micros, true)
		}},
		// extract~date is extract of a date (see extract): reached only
		// through the typing pass's variant switch, which is what makes
		// its int64 argument a day count rather than microseconds.
		"extract" + dateVariantSuffix: {min: 2, max: 2, typ: func(f *funcCall) (bytdb.ColType, error) {
			if !textOrUnknown(f.types[0]) || f.types[1] != bytdb.TDate {
				return "", noFunc("pg_catalog.extract", f.types)
			}
			return bytdb.TNumeric, nil
		}, eval: func(a []any) (any, error) {
			days, ok := a[1].(int64)
			if !ok {
				return nil, serr.New("date argument expected")
			}
			return dateExtract(str(a[0]), days)
		}},
		"date_trunc": {min: 2, max: 2, typ: func(f *funcCall) (bytdb.ColType, error) {
			if !textOrUnknown(f.types[0]) {
				return "", noFunc(f.name, f.types)
			}
			if f.types[1] == bytdb.TInterval {
				return bytdb.TInterval, nil
			}
			return bytdb.TTimestamp, temporalArg(f, 1)
		}, eval: func(a []any) (any, error) {
			if iv, ok := a[1].(bytdb.Interval); ok {
				return iv.Trunc(str(a[0]))
			}
			micros, ok := a[1].(int64)
			if !ok {
				return nil, serr.New("timestamp argument expected")
			}
			return dateTrunc(strings.ToLower(str(a[0])), micros)
		}},
		"to_char": {min: 2, max: 2, typ: func(f *funcCall) (bytdb.ColType, error) {
			if !textOrUnknown(f.types[1]) {
				return "", noFunc(f.name, f.types)
			}
			if f.types[0] == bytdb.TInterval {
				return bytdb.TString, nil // to_char(interval, text) (N-069)
			}
			return bytdb.TString, temporalArg(f, 0)
		}, eval: func(a []any) (any, error) {
			if iv, ok := a[0].(bytdb.Interval); ok {
				// interval_to_char returns NULL for an infinity (Postgres
				// 17): no template field has a value there.
				if !iv.IsFinite() {
					return nil, nil
				}
				return toCharInterval(iv, str(a[1]))
			}
			micros, ok := a[0].(int64)
			if !ok {
				return nil, serr.New("to_char supports timestamp, date and interval arguments only")
			}
			// timestamp_to_char returns NULL for ±infinity, as the interval
			// case above does (NP-36). The sentinel used to be formatted
			// as a date, 294247-01-10 and the like.
			if micros == bytdb.TimestampInfinity || micros == bytdb.TimestampNegInfinity {
				return nil, nil
			}
			return toChar(micros, str(a[1])), nil
		}},
		// to_timestamp(seconds since the epoch).
		// --- bit strings (N-053): the values are '0'/'1' text ---
		"get_bit": {min: 2, max: 2, typ: bitFunc(bytdb.TInt, 1), eval: func(a []any) (any, error) {
			b, err := argAs[string](a, 0, "get_bit")
			if err != nil {
				return nil, err
			}
			n, err := intArg(a[1])
			if err != nil {
				return nil, err
			}
			if n < 0 || n >= int64(len(b)) {
				return nil, serr.New(fmt.Sprintf("bit index %d out of valid range (0..%d)", n, len(b)-1))
			}
			return int64(b[n] - '0'), nil
		}},
		"set_bit": {min: 3, max: 3, typ: bitFunc(bytdb.TBit, 1, 2), eval: func(a []any) (any, error) {
			b, err := argAs[string](a, 0, "set_bit")
			if err != nil {
				return nil, err
			}
			n, err := intArg(a[1])
			if err != nil {
				return nil, err
			}
			v, err := intArg(a[2])
			if err != nil {
				return nil, err
			}
			if n < 0 || n >= int64(len(b)) {
				return nil, serr.New(fmt.Sprintf("bit index %d out of valid range (0..%d)", n, len(b)-1))
			}
			if v != 0 && v != 1 {
				return nil, serr.New("new bit must be 0 or 1")
			}
			out := []byte(b)
			out[n] = '0' + byte(v)
			return string(out), nil
		}},
		"bit_count": {min: 1, max: 1, typ: bitFunc(bytdb.TInt), eval: func(a []any) (any, error) {
			b, err := argAs[string](a, 0, "bit_count")
			if err != nil {
				return nil, err
			}
			return int64(strings.Count(b, "1")), nil
		}},

		// --- money (N-053) ---
		"cash_words": {min: 1, max: 1, typ: func(f *funcCall) (bytdb.ColType, error) {
			switch f.types[0] {
			case bytdb.TMoney, tyNull:
			case tyUnknown:
				f.castArg(0, "money")
			default:
				return "", noFunc(f.name, f.types)
			}
			return bytdb.TString, nil
		}, eval: func(a []any) (any, error) {
			m, err := argAs[int64](a, 0, "cash_words")
			if err != nil {
				return nil, err
			}
			return bytdb.MoneyWords(m), nil
		}},

		// --- intervals (N-053) ---
		"justify_days": {min: 1, max: 1, typ: intervalFunc, eval: func(a []any) (any, error) {
			iv, err := argAs[bytdb.Interval](a, 0, "justify_days")
			if err != nil {
				return nil, err
			}
			return iv.JustifyDays()
		}},
		"justify_hours": {min: 1, max: 1, typ: intervalFunc, eval: func(a []any) (any, error) {
			iv, err := argAs[bytdb.Interval](a, 0, "justify_hours")
			if err != nil {
				return nil, err
			}
			return iv.JustifyHours()
		}},
		"justify_interval": {min: 1, max: 1, typ: intervalFunc, eval: func(a []any) (any, error) {
			iv, err := argAs[bytdb.Interval](a, 0, "justify_interval")
			if err != nil {
				return nil, err
			}
			return iv.JustifyInterval()
		}},
		// make_interval(years, months, weeks, days, hours, mins, secs):
		// the parser fills every parameter (namedArgFuncs), so seven
		// arguments arrive; fewer when called positionally with a short
		// list, the rest defaulting to 0.
		"make_interval": {min: 0, max: 7, typ: func(f *funcCall) (bytdb.ColType, error) {
			for i, t := range f.types {
				switch {
				case i == 6 && numericOrUnknown(t):
					if t != bytdb.TFloat && t != tyNull {
						f.castArg(i, "float8")
					}
				case t == bytdb.TInt || t == tyNull:
				case t == tyUnknown:
					f.castArg(i, "bigint")
				default:
					return "", noFunc(f.name, f.types)
				}
			}
			return bytdb.TInterval, nil
		}, eval: func(a []any) (any, error) {
			var ints [6]int64
			for i := range min(len(a), 6) {
				n, err := argAs[int64](a, i, "make_interval")
				if err != nil {
					return nil, err
				}
				ints[i] = n
			}
			var secs float64
			if len(a) == 7 {
				secs, _ = num(a[6])
			}
			return interval.Make(ints[0], ints[1], ints[2], ints[3], ints[4], ints[5], secs)
		}},
		// age(t1, t2) is the symbolic difference (years, months, days);
		// age(t) measures from today's midnight, as Postgres's
		// age(current_date, t) does (bytdb's day is the UTC one).
		"age": {min: 1, max: 2, typ: func(f *funcCall) (bytdb.ColType, error) {
			for i := range f.types {
				if err := temporalArg(f, i); err != nil {
					return "", err
				}
			}
			return bytdb.TInterval, nil
		}, eval: func(a []any) (any, error) {
			t1, ok1 := a[0].(int64)
			if len(a) == 1 {
				u := time.Now().UTC()
				midnight := time.Date(u.Year(), u.Month(), u.Day(), 0, 0, 0, 0, time.UTC).UnixMicro()
				return interval.Age(midnight, t1)
			}
			t2, ok2 := a[1].(int64)
			if !ok1 || !ok2 {
				return nil, serr.New("timestamp arguments expected")
			}
			return interval.Age(t1, t2)
		}},
		// isfinite: a timestamp or date is finite unless it is
		// ±infinity, and since Postgres 17 (N-069) so is an interval.
		"isfinite": {min: 1, max: 1, typ: func(f *funcCall) (bytdb.ColType, error) {
			if f.types[0] == bytdb.TInterval {
				return bytdb.TBool, nil
			}
			return bytdb.TBool, temporalArg(f, 0)
		}, eval: func(a []any) (any, error) {
			if us, ok := a[0].(int64); ok {
				return us != bytdb.TimestampInfinity && us != bytdb.TimestampNegInfinity, nil
			}
			if iv, ok := a[0].(bytdb.Interval); ok {
				return iv.IsFinite(), nil
			}
			return true, nil
		}},

		"to_timestamp": {min: 1, max: 1, typ: floatResultAs(bytdb.TTimestamp), eval: func(a []any) (any, error) {
			x, ok := num(a[0])
			if !ok {
				return nil, serr.New("to_timestamp takes seconds since the epoch")
			}
			// NaN has no instant (float8_timestamptz's 22008); it
			// reaches here from a float8 NaN, and since N-051 from
			// numeric's. int64(NaN) would be an arbitrary instant.
			if math.IsNaN(x) {
				return nil, serr.New("timestamp cannot be NaN")
			}
			if math.IsInf(x, 1) {
				return int64(bytdb.TimestampInfinity), nil
			}
			if math.IsInf(x, -1) {
				return int64(bytdb.TimestampNegInfinity), nil
			}
			// Postgres's timestamp range, 4714-11-24 BC to 294276 AD, in
			// Unix seconds (float8_timestamptz's bound check). Beyond it
			// x*1e6 left int64 — 1e20 came back as the infinity sentinel
			// (NP-25).
			const minSecs, maxSecs = -210866803200, 9224318016000
			if x < minSecs || x >= maxSecs {
				return nil, serr.New(`timestamp out of range: "` + bytdb.FormatFloat(x) + `"`)
			}
			return int64(math.Round(x * 1e6)), nil
		}},
		"make_date": {min: 3, max: 3, typ: floatResultAs(bytdb.TDate), eval: func(a []any) (any, error) {
			y, err := intArg(a[0])
			if err != nil {
				return nil, err
			}
			m, err := intArg(a[1])
			if err != nil {
				return nil, err
			}
			d, err := intArg(a[2])
			if err != nil {
				return nil, err
			}
			t := time.Date(int(y), time.Month(m), int(d), 0, 0, 0, 0, time.UTC)
			if t.Year() != int(y) || t.Month() != time.Month(m) || t.Day() != int(d) {
				return nil, serr.New(fmt.Sprintf("date field value out of range: %d-%02d-%02d", y, m, d))
			}
			return t.Unix() / 86400, nil
		}},
		// timezone(zone, ts) is x AT TIME ZONE zone: the wall-clock time
		// of the instant in that zone, as a timestamp (bytdb's one
		// timestamp type renders it with +00).
		"timezone": {min: 2, max: 2, typ: func(f *funcCall) (bytdb.ColType, error) {
			if !textOrUnknown(f.types[0]) {
				return "", noFunc(f.name, f.types)
			}
			return bytdb.TTimestamp, temporalArg(f, 1)
		}, eval: func(a []any) (any, error) {
			micros, ok := a[1].(int64)
			if !ok {
				return nil, serr.New("timestamp argument expected")
			}
			loc, err := zoneLocation(str(a[0]))
			if err != nil {
				return nil, err
			}
			// ±infinity is the same instant in every zone (NP-36). It used
			// to go through time.Date like any instant, and the zone's
			// offset wrapped it past int64 into a date in the year 294247.
			if micros == bytdb.TimestampInfinity || micros == bytdb.TimestampNegInfinity {
				return micros, nil
			}
			// The wall clock in loc, read as UTC, is the instant plus the
			// zone's offset there. Done in integer microseconds with an
			// overflow check, so a timestamp near the edge of the range
			// errors instead of wrapping or landing on a sentinel.
			_, off := time.UnixMicro(micros).In(loc).Zone()
			shift := int64(off) * 1_000_000
			out := micros + shift
			if (shift > 0 && out < micros) || (shift < 0 && out > micros) ||
				out == bytdb.TimestampInfinity || out == bytdb.TimestampNegInfinity {
				return nil, serr.New("timestamp out of range")
			}
			return out, nil
		}},

		// --- jsonb ---
		"jsonb_typeof": {min: 1, max: 1, ret: bytdb.TString, eval: func(a []any) (any, error) {
			// A JSONB is canonical text, whose first byte names its kind
			// (NP-45): no decoding, whatever the document's size.
			if d, ok := a[0].(bytdb.JSONB); ok {
				if kind := jsonbKindOf(string(d)); kind != "" {
					return kind, nil
				}
			}
			doc, err := jsonbParse(a[0])
			if err != nil {
				return nil, err
			}
			switch doc.(type) {
			case map[string]any:
				return "object", nil
			case []any:
				return "array", nil
			case string:
				return "string", nil
			case json.Number, float64:
				return "number", nil
			case bool:
				return "boolean", nil
			}
			return "null", nil
		}},
		"jsonb_array_length": {min: 1, max: 1, ret: bytdb.TInt, eval: func(a []any) (any, error) {
			// A JSONB array's elements are counted on its canonical text
			// (NP-45); a document that is not an array errors below.
			if d, ok := a[0].(bytdb.JSONB); ok && len(d) > 0 && d[0] == '[' && jsonbWalk {
				if n, ok := jsonbLen(string(d)); ok {
					return int64(n), nil
				}
			}
			doc, err := jsonbParse(a[0])
			if err != nil {
				return nil, err
			}
			arr, ok := doc.([]any)
			if !ok {
				return nil, serr.New("cannot get array length of a non-array")
			}
			return int64(len(arr)), nil
		}},
	}
	// Postgres's other spellings.
	scalarFuncs["pow"] = scalarFuncs["power"]
	// log10 (Postgres 12+) is one-argument log under its own name. The
	// map holds pointers, so it gets its own copy to narrow.
	log10 := *scalarFuncs["log"]
	log10.max = 1
	scalarFuncs["log10"] = &log10
	scalarFuncs["substr"] = scalarFuncs["substring"]
	// position(string, substring) is what POSITION(substring IN string)
	// parses to, as in Postgres (pg_proc lists both names for textpos).
	// It is strpos under the name its column takes (N-087).
	scalarFuncs["position"] = scalarFuncs["strpos"]
	// bit_length and octet_length over a bit string (the typing pass
	// resolves them here): the value is its '0'/'1' text, so the bit
	// count is its length, and the byte count that rounded up to whole
	// bytes. Internal names; the column keeps the written one (N-087).
	scalarFuncs["bit_length"+bitSuffix] = &scalarFunc{min: 1, max: 1, ret: bytdb.TInt, eval: func(a []any) (any, error) {
		return int64(len(str(a[0]))), nil
	}}
	scalarFuncs["octet_length"+bitSuffix] = &scalarFunc{min: 1, max: 1, ret: bytdb.TInt, eval: func(a []any) (any, error) {
		return (int64(len(str(a[0]))) + 7) / 8, nil
	}}
	scalarFuncs["json_typeof"] = scalarFuncs["jsonb_typeof"]
	scalarFuncs["json_array_length"] = scalarFuncs["jsonb_array_length"]
	registerRegexpFuncs(scalarFuncs)
	registerSetFuncs(scalarFuncs)
	registerArrayFuncs(scalarFuncs)
	registerSessionFuncs()
	registerCatalogFuncs(scalarFuncs)
	registerFormatFuncs(scalarFuncs)
}

// resultType is the call's result type for a result description: the
// typing rule run over the arguments' types, on a throwaway call (its
// casts were already applied by the typing pass).
func (f *scalarFunc) resultType(sc *scope, n *ExFunc) bytdb.ColType {
	if f.typ == nil {
		return f.ret
	}
	types := make([]bytdb.ColType, len(n.Args))
	for i, a := range n.Args {
		types[i] = exprType(sc, a)
		if types[i] == "" {
			types[i] = tyUnknown
		}
	}
	t, err := f.typ(&funcCall{name: n.Name, args: append([]Expr(nil), n.Args...), types: types})
	if err != nil || t == "" {
		return bytdb.TString
	}
	return t
}

// floatResultAs accepts numeric arguments and returns t.
func floatResultAs(t bytdb.ColType) func(f *funcCall) (bytdb.ColType, error) {
	return func(f *funcCall) (bytdb.ColType, error) {
		if _, err := floatResult(f); err != nil {
			return "", err
		}
		return t, nil
	}
}

// textOf renders a runtime value as concat does.
func textOf(v any) string {
	switch x := v.(type) {
	case string:
		return x
	case bytdb.CIText:
		return string(x)
	case bytdb.JSONB:
		return bytdb.FormatJSONB(string(x)) // jsonb's output form, as ::text gives
	case int64:
		return strconv.FormatInt(x, 10)
	case float64:
		return bytdb.FormatFloat(x)
	case bool:
		if x {
			return "t"
		}
		return "f"
	case []byte:
		return `\x` + hex.EncodeToString(x)
	}
	return fmt.Sprint(v)
}

// nullIfNoPart turns interval.ErrNoPart, extract's and date_part's
// answer for a cyclic unit (minute, month, …) of an infinite interval,
// into SQL NULL, as Postgres 17 returns there. Any other result passes
// through. It is generic over the two result types (numeric for
// EXTRACT, float8 for date_part).
func nullIfNoPart[T any](v T, err error) (any, error) {
	if errors.Is(err, interval.ErrNoPart) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return v, nil
}

// zoneLocation reads AT TIME ZONE's zone: UTC/GMT/Z, an IANA name, or a
// numeric offset (+05, -08:00).
func zoneLocation(name string) (*time.Location, error) {
	if loc, ok := zoneCache.load(name); ok {
		return loc.(*time.Location), nil
	}
	loc, err := loadZone(name)
	if err != nil {
		return nil, err
	}
	return zoneCache.store(name, loc).(*time.Location), nil
}

// zoneCache memoizes zoneLocation by the zone text as written (NP-45).
// time.LoadLocation reads and parses the zone's file on every call (Go
// caches only UTC and Local), so AT TIME ZONE 'America/New_York' cost a
// file open, read and parse per row (~12 µs). An offset such as
// '+05:30' was worse: LoadLocation first searches every zoneinfo source
// for a zone of that name, the last being Go's embedded zoneinfo.zip,
// whose directory it reads and fails in, ~41 KB allocated per row.
//
// A *time.Location is immutable and safe to share. Only names that
// resolve are cached, so a bad name still errors through loadZone. The
// bound (two generations of 256: about 600 IANA names exist, offsets
// and case variants add more) keeps a data-driven zone column from
// pinning every distinct text it holds.
var zoneCache = newBoundedCache[string](256)

// loadZone is zoneLocation without the cache.
func loadZone(name string) (*time.Location, error) {
	switch strings.ToUpper(strings.TrimSpace(name)) {
	case "UTC", "GMT", "Z", "ZULU":
		return time.UTC, nil
	}
	if loc, err := time.LoadLocation(name); err == nil {
		return loc, nil
	}
	s := strings.TrimSpace(name)
	if s != "" && (s[0] == '+' || s[0] == '-') {
		h, m, _ := strings.Cut(s[1:], ":")
		hh, err1 := strconv.Atoi(h)
		mm := 0
		var err2 error
		if m != "" {
			mm, err2 = strconv.Atoi(m)
		}
		if err1 == nil && err2 == nil {
			off := hh*3600 + mm*60
			// POSIX-style: Postgres reads '+05' as five hours WEST of UTC.
			if s[0] == '+' {
				off = -off
			}
			return time.FixedZone(name, off), nil
		}
	}
	return nil, serr.New(`time zone "` + name + `" not recognized`)
}

// dateVariantSuffix marks extract's date variant (funcCall.variant).
const dateVariantSuffix = "~date"

// Type names in the unit errors, as Postgres's format_type spells them.
// bytdb's one timestamp type is timestamptz on the wire (OID 1184).
const (
	tsTypeName   = "timestamp with time zone"
	dateTypeName = "date"
)

// unixEpochJDate is the Julian day number of 1970-01-01 (Postgres's
// UNIX_EPOCH_JDATE): a timestamp's or date's julian field is its day
// count since the Unix epoch plus this.
const unixEpochJDate = 2440588

// reservedDateWord reports the date keywords Postgres's DecodeSpecial
// types RESERV other than epoch. They are units to extract's unit
// lookup, so a timestamp or date refuses them as "not supported"
// (0A000) rather than "not recognized" (22023). interval.ExtractUnit
// leaves them out because interval's extract does call them not
// recognized. Each is shorter than DecodeSpecial's ten-byte compare,
// so only an exact match counts.
func reservedDateWord(low string) bool {
	switch low {
	case "-infinity", "infinity", "allballs", "now", "today", "tomorrow", "yesterday":
		return true
	}
	return false
}

// unitError is extract's or date_part's refusal of a unit for typeName:
// supported says the word is a unit this type has no use for (0A000),
// otherwise it is no unit at all (22023). pgwire maps the two by these
// exact words.
func unitError(low, typeName string, supported bool) error {
	if supported {
		return serr.New(`unit "` + low + `" not supported for type ` + typeName)
	}
	return serr.New(`unit "` + low + `" not recognized for type ` + typeName)
}

// resolveDateUnit is the unit lookup timestamps and dates share:
// interval.ExtractUnit's canonical name, or the error for a word that
// names no unit this family can resolve.
func resolveDateUnit(unitText, typeName string) (u, low string, err error) {
	low = strings.ToLower(unitText)
	u = interval.ExtractUnit(unitText)
	if u == "" {
		return "", low, unitError(low, typeName, reservedDateWord(low))
	}
	return u, low, nil
}

// monotonicUnit reports the units that grow without bound with time
// (Postgres's NonFiniteTimestampTzPart and extract_date): of an
// infinite timestamp or date they are ±Infinity. Every other unit
// cycles, and of an infinite value is NULL.
func monotonicUnit(u string) bool {
	switch u {
	case "year", "decade", "century", "millennium", "julian", "isoyear", "epoch":
		return true
	}
	return false
}

// calendarField is a date-level field of t (a UTC instant) as Postgres's
// timestamp_part_common and extract_date compute it, for the units the
// two share; ok is false for any other unit.
//
// Years are astronomical in both Go and Postgres (year 0 is 1 BC), and
// each formula below is Postgres's own over that year, so BC values
// follow its conventions: there is no year 0 (1 BC reads -1), decade 0
// spans 1 BC..9 AD, and century and millennium skip 0.
//
//	astronomical y   year   decade   century   millennium
//	      2024       2024    202        21          3
//	         1          1      0         1          1
//	         0 (1 BC)  -1      0        -1         -1
//	        -1 (2 BC)  -2     -1        -1         -1
//	       -99         -100   -10       -1         -1
//	      -100         -101   -11       -2         -1
//
// Go's / truncates toward zero as C's does, which these formulas rely
// on.
func calendarField(u string, t time.Time) (n int64, ok bool) {
	y := int64(t.Year())
	switch u {
	case "day":
		return int64(t.Day()), true
	case "month":
		return int64(t.Month()), true
	case "quarter":
		return (int64(t.Month())-1)/3 + 1, true
	case "week":
		_, w := t.ISOWeek() // date2isoweek: ISO 8601, proleptic Gregorian
		return int64(w), true
	case "year":
		if y > 0 {
			return y, true
		}
		return y - 1, true
	case "decade":
		if y >= 0 {
			return y / 10, true
		}
		return -((8 - (y - 1)) / 10), true
	case "century":
		if y > 0 {
			return (y + 99) / 100, true
		}
		return -((99 - (y - 1)) / 100), true
	case "millennium":
		if y > 0 {
			return (y + 999) / 1000, true
		}
		return -((999 - (y - 1)) / 1000), true
	case "isoyear":
		iy, _ := t.ISOWeek()
		if iy <= 0 {
			iy-- // Postgres's BC adjustment, as for year
		}
		return int64(iy), true
	case "dow":
		return int64(t.Weekday()), true
	case "isodow":
		wd := int64(t.Weekday())
		if wd == 0 {
			wd = 7
		}
		return wd, true
	case "doy":
		return int64(t.YearDay()), true
	}
	return 0, false
}

// timestampPart is EXTRACT and date_part over a timestamp: Postgres's
// timestamptz_part_common, whose retnumeric flag numeric mirrors.
// EXTRACT (numeric = true) answers a decimal.Decimal, date_part a
// float64; the two agree in value, and differ only where Postgres's do:
//
//	unit           numeric (EXTRACT)                   float8 (date_part)
//	second         (sec·10⁶ + µs) at scale 6: 5.000000  sec + µs/10⁶: 5
//	milliseconds   the same at scale 3: 5123.456       sec·1000 + µs/1000
//	epoch          micros at scale 6                   micros / 10⁶
//	julian         day + µs-of-day / 86400·10⁶, at     day + secs-of-day /
//	               numeric division's scale            86400
//	the rest       the integer as numeric              the integer as float8
//
// Every bytdb timestamp is UTC and so is the session, so the fields are
// the UTC ones and timezone (with its _hour and _minute forms) is 0.
//
// Of ±infinity, the units that grow with time (monotonicUnit) are
// ±Infinity and the rest NULL; an unknown unit is refused first, as in
// Postgres.
func timestampPart(unitText string, micros int64, numeric bool) (any, error) {
	u, low, err := resolveDateUnit(unitText, tsTypeName)
	if err != nil {
		return nil, err
	}
	if micros == bytdb.TimestampInfinity || micros == bytdb.TimestampNegInfinity {
		if !monotonicUnit(u) {
			return nil, nil
		}
		sign := 1
		if micros < 0 {
			sign = -1
		}
		if numeric {
			return decimal.Inf(sign), nil
		}
		return math.Inf(sign), nil
	}
	t := time.UnixMicro(micros).UTC()
	// sec·10⁶ + fsec: Postgres's microseconds-within-the-minute, the
	// exact base of the second, milliseconds and microseconds units.
	sec := int64(t.Second())
	fsec := int64(t.Nanosecond() / 1e3)
	usecInMinute := sec*1e6 + fsec
	if n, ok := calendarField(u, t); ok {
		return intPart(n, numeric), nil
	}
	switch u {
	case "microseconds":
		return intPart(usecInMinute, numeric), nil
	case "milliseconds":
		if numeric {
			return decimal.New(big.NewInt(usecInMinute), 3), nil
		}
		return float64(sec)*1000.0 + float64(fsec)/1000.0, nil
	case "second":
		if numeric {
			return decimal.New(big.NewInt(usecInMinute), 6), nil
		}
		return float64(sec) + float64(fsec)/1000000.0, nil
	case "minute":
		return intPart(int64(t.Minute()), numeric), nil
	case "hour":
		return intPart(int64(t.Hour()), numeric), nil
	case "timezone":
		// The session's offset from UTC, in seconds (or hours, or
		// minutes): always 0 here.
		return intPart(0, numeric), nil
	case "epoch":
		// bytdb's micros already count from the Unix epoch, so this is
		// Postgres's (timestamp - epoch) / 10⁶ with no overflow branch:
		// the infinities, its only out-of-range inputs, returned above.
		if numeric {
			return decimal.New(big.NewInt(micros), 6), nil
		}
		return float64(micros) / 1000000.0, nil
	case "julian":
		// Floor division: a pre-1970 instant belongs to the day that
		// starts before it, and its time of day is non-negative.
		days := micros / microsPerDay
		if micros%microsPerDay < 0 {
			days--
		}
		usecOfDay := micros - days*microsPerDay
		jd := days + unixEpochJDate
		if numeric {
			// numeric_add(jd, numeric_div(µs, 86400·10⁶)): the
			// quotient takes Div's (select_div_scale's) scale, which
			// is why noon reads 2458850.50000000000000000000.
			frac, err := decimal.FromInt64(usecOfDay).Div(decimal.FromInt64(microsPerDay))
			if err != nil {
				return nil, err
			}
			return decimal.FromInt64(jd).Add(frac)
		}
		secOfDay := usecOfDay / 1e6
		return float64(jd) + (float64(secOfDay)+float64(usecOfDay%1e6)/1000000.0)/86400.0, nil
	}
	// Every unit interval.ExtractUnit returns is handled above; this is
	// a guard should it learn a new one.
	return nil, unitError(low, tsTypeName, true)
}

// dateExtract is EXTRACT(unit FROM date): Postgres's extract_date, a
// numeric that is always a whole number. It is not extract of the
// date's midnight: the time-of-day units (and timezone) are refused
// with 0A000 rather than read as 0, epoch is whole seconds
// (1577836800, not 1577836800.000000) and julian a whole day number.
// days counts from the Unix epoch; ±infinity are DateInfinity and
// DateNegInfinity, and of those the units that grow with time are
// ±Infinity and the rest NULL.
func dateExtract(unitText string, days int64) (any, error) {
	u, low, err := resolveDateUnit(unitText, dateTypeName)
	if err != nil {
		return nil, err
	}
	switch u {
	case "microseconds", "milliseconds", "second", "minute", "hour", "timezone":
		return nil, unitError(low, dateTypeName, true)
	}
	if days == bytdb.DateInfinity || days == bytdb.DateNegInfinity {
		if !monotonicUnit(u) {
			return nil, nil
		}
		if days < 0 {
			return decimal.Inf(-1), nil
		}
		return decimal.Inf(1), nil
	}
	switch u {
	case "epoch":
		return decimal.FromInt64(days * 86400), nil
	case "julian":
		return decimal.FromInt64(days + unixEpochJDate), nil
	}
	n, ok := calendarField(u, time.Unix(days*86400, 0).UTC())
	if !ok {
		return nil, unitError(low, dateTypeName, true)
	}
	return decimal.FromInt64(n), nil
}

// intPart is an integer-valued field as EXTRACT's numeric or
// date_part's float8.
func intPart(n int64, numeric bool) any {
	if numeric {
		return decimal.FromInt64(n)
	}
	return float64(n)
}

// dateTrunc truncates a timestamp to the start of its field, in UTC.
func dateTrunc(field string, micros int64) (any, error) {
	if micros == bytdb.TimestampInfinity || micros == bytdb.TimestampNegInfinity {
		return micros, nil
	}
	t := time.UnixMicro(micros).UTC()
	y, mo, d := t.Date()
	var out time.Time
	switch field {
	case "microseconds", "microsecond":
		return micros, nil
	case "milliseconds", "millisecond":
		out = t.Truncate(time.Millisecond)
	case "second", "seconds":
		out = t.Truncate(time.Second)
	case "minute", "minutes":
		out = time.Date(y, mo, d, t.Hour(), t.Minute(), 0, 0, time.UTC)
	case "hour", "hours":
		out = time.Date(y, mo, d, t.Hour(), 0, 0, 0, time.UTC)
	case "day", "days":
		out = time.Date(y, mo, d, 0, 0, 0, 0, time.UTC)
	case "week", "weeks":
		wd := (int(t.Weekday()) + 6) % 7 // ISO weeks start Monday
		out = time.Date(y, mo, d-wd, 0, 0, 0, 0, time.UTC)
	case "month", "months":
		out = time.Date(y, mo, 1, 0, 0, 0, 0, time.UTC)
	case "quarter":
		out = time.Date(y, time.Month((int(mo)-1)/3*3+1), 1, 0, 0, 0, 0, time.UTC)
	case "year", "years":
		out = time.Date(y, 1, 1, 0, 0, 0, 0, time.UTC)
	case "decade":
		out = time.Date(y-((y%10+10)%10), 1, 1, 0, 0, 0, 0, time.UTC)
	case "century":
		out = time.Date((y-1)/100*100+1, 1, 1, 0, 0, 0, 0, time.UTC)
	case "millennium":
		out = time.Date((y-1)/1000*1000+1, 1, 1, 0, 0, 0, 0, time.UTC)
	default:
		return nil, serr.New(`unit "` + field + `" not recognized for type timestamp`)
	}
	return out.UnixMicro(), nil
}

// toCharPatterns are the to_char template patterns supported, longest
// first so a scan takes the longest match (HH24 before HH).
var toCharPatterns = []string{
	"MONTH", "Month", "month", "HH24", "HH12", "YYYY", "DAY", "Day", "day",
	"MON", "Mon", "mon", "DDD", "DY", "Dy", "dy", "YY", "MM", "DD", "HH", "MI", "SS", "MS", "US",
	"AM", "PM", "am", "pm", "Q", "D",
}

// toChar renders a timestamp with a Postgres to_char template (the
// common date/time patterns; text in double quotes is literal).
//
// The template is split into tokens once per distinct template and
// cached (toCharTokens), and the fields are appended with strconv, not
// fmt (NP-45). It used to rescan the template against every pattern at
// every position, format each field through fmt.Fprintf, and build a
// map literal per AM/PM, for every row: 10 allocations and ~880 ns for
// 'YYYY-MM-DD HH24:MI:SS'. The output is byte for byte the same
// (TestNP45ToCharMatchesOld runs the old renderer as the oracle).
func toChar(micros int64, layout string) string {
	t := time.UnixMicro(micros).UTC()
	year, month, day := t.Date()
	hour, minute, sec := t.Clock()
	h12 := hour % 12
	if h12 == 0 {
		h12 = 12
	}
	var tmp [64]byte
	b := tmp[:0]
	for _, tk := range toCharTokens(layout) {
		switch tk.pat {
		case "":
			b = append(b, tk.lit...)
		// Years count BC from 1, as Postgres's ADJUST_YEAR does (NP-36):
		// the astronomical year 0 is 1 BC and -49 is 50 BC. Go's Year
		// is astronomical, so YYYY printed "-049" and YY "-49" where
		// Postgres prints 0050 and 50.
		case "YYYY":
			b = appendZeroPad(b, calendarYear(year), 4)
		case "YY":
			b = appendZeroPad(b, calendarYear(year)%100, 2)
		case "MM":
			b = appendZeroPad(b, int(month), 2)
		case "DD":
			b = appendZeroPad(b, day, 2)
		case "DDD":
			b = appendZeroPad(b, t.YearDay(), 3)
		case "D":
			b = strconv.AppendInt(b, int64(t.Weekday())+1, 10)
		case "Q":
			b = strconv.AppendInt(b, int64((int(month)-1)/3+1), 10)
		case "HH24":
			b = appendZeroPad(b, hour, 2)
		case "HH", "HH12":
			b = appendZeroPad(b, h12, 2)
		case "MI":
			b = appendZeroPad(b, minute, 2)
		case "SS":
			b = appendZeroPad(b, sec, 2)
		case "MS":
			b = appendZeroPad(b, t.Nanosecond()/1e6, 3)
		case "US":
			b = appendZeroPad(b, t.Nanosecond()/1e3, 6)
		case "AM", "PM":
			if hour >= 12 {
				b = append(b, "PM"...)
			} else {
				b = append(b, "AM"...)
			}
		case "am", "pm":
			if hour >= 12 {
				b = append(b, "pm"...)
			} else {
				b = append(b, "am"...)
			}
		case "MONTH":
			b = appendSpacePad(b, strings.ToUpper(month.String()), 9)
		case "Month":
			b = appendSpacePad(b, month.String(), 9)
		case "month":
			b = appendSpacePad(b, strings.ToLower(month.String()), 9)
		case "MON":
			b = append(b, strings.ToUpper(month.String()[:3])...)
		case "Mon":
			b = append(b, month.String()[:3]...)
		case "mon":
			b = append(b, strings.ToLower(month.String()[:3])...)
		case "DAY":
			b = appendSpacePad(b, strings.ToUpper(t.Weekday().String()), 9)
		case "Day":
			b = appendSpacePad(b, t.Weekday().String(), 9)
		case "day":
			b = appendSpacePad(b, strings.ToLower(t.Weekday().String()), 9)
		case "DY":
			b = append(b, strings.ToUpper(t.Weekday().String()[:3])...)
		case "Dy":
			b = append(b, t.Weekday().String()[:3]...)
		case "dy":
			b = append(b, strings.ToLower(t.Weekday().String()[:3])...)
		}
	}
	return string(b)
}

// toCharTok is one piece of a parsed to_char template: literal text
// (pat "") or a pattern from toCharPatterns.
type toCharTok struct {
	lit string
	pat string
}

// toCharTemplates caches parsed templates by their text. A template is
// a constant in nearly every query; a data-driven one ages out.
var toCharTemplates = newBoundedCache[string](128)

// toCharTokens parses a to_char template as toChar always read it: text
// in double quotes is literal (an unclosed quote runs to the end), a
// pattern is the longest of toCharPatterns at that position, and any
// other byte is itself. Adjacent literal pieces are merged.
func toCharTokens(layout string) []toCharTok {
	if v, ok := toCharTemplates.load(layout); ok {
		return v.([]toCharTok)
	}
	var toks []toCharTok
	lit := func(s string) {
		if n := len(toks); n > 0 && toks[n-1].pat == "" {
			toks[n-1].lit += s
			return
		}
		toks = append(toks, toCharTok{lit: s})
	}
	for i := 0; i < len(layout); {
		if layout[i] == '"' {
			j := strings.IndexByte(layout[i+1:], '"')
			if j < 0 {
				lit(layout[i+1:])
				break
			}
			lit(layout[i+1 : i+1+j])
			i += j + 2
			continue
		}
		matched := ""
		for _, p := range toCharPatterns {
			if strings.HasPrefix(layout[i:], p) {
				matched = p
				break
			}
		}
		if matched == "" {
			lit(layout[i : i+1])
			i++
			continue
		}
		toks = append(toks, toCharTok{pat: matched})
		i += len(matched)
	}
	return toCharTemplates.store(layout, toks).([]toCharTok)
}

// appendZeroPad appends v in decimal, zero-padded to width digits as
// fmt's %0*d pads (a minus sign counts toward the width).
func appendZeroPad(b []byte, v, width int) []byte {
	var tmp [20]byte
	d := strconv.AppendInt(tmp[:0], int64(v), 10)
	if v < 0 {
		b = append(b, '-')
		d = d[1:]
		width--
	}
	for n := len(d); n < width; n++ {
		b = append(b, '0')
	}
	return append(b, d...)
}

// appendSpacePad appends s left-justified in width bytes, as fmt's %-9s
// does for the ASCII month and day names.
func appendSpacePad(b []byte, s string, width int) []byte {
	b = append(b, s...)
	for n := len(s); n < width; n++ {
		b = append(b, ' ')
	}
	return b
}

// calendarYear maps an astronomical year (…, -1, 0, 1, …) to the
// calendar year to_char prints: unchanged AD, and 1 - y BC.
func calendarYear(y int) int {
	if y <= 0 {
		return 1 - y
	}
	return y
}

// toCharInterval renders an interval with a to_char template (N-069),
// as Postgres's interval_to_char does: the interval is broken into
// interval2itm's fields (years and months from the month count, days as
// stored, the clock as hours, minutes, seconds and microseconds, each
// truncated toward zero) and formatted with DCH_to_char's interval
// rules:
//
//	HH24          the hours, unbounded (an interval can hold 100 of them)
//	HH, HH12      hours on a 12-hour clock: h mod 12, with 0 shown as 12
//	MI SS MS US   minutes, seconds, milliseconds, microseconds
//	YYYY YY       years (no BC adjustment), YY its last two digits
//	MM DD         months (0-11) and days
//	DDD           the span in days, approximated with 30-day months
//	Q             the quarter of the month field (nothing for month 0)
//
// A negative field prints one wider (-05). The patterns that name a
// calendar position (month and day names, D, AM/PM) are refused with
// Postgres's error, since an interval is not tied to a date.
func toCharInterval(iv bytdb.Interval, layout string) (string, error) {
	months := int64(iv.Months)
	year, mon, mday := months/12, months%12, int64(iv.Days)
	t := iv.Micros
	hour := t / 3_600_000_000
	t -= hour * 3_600_000_000
	min := t / 60_000_000
	t -= min * 60_000_000
	sec := t / 1_000_000
	fsec := t - sec*1_000_000
	yday := (year*12+mon)*30 + mday
	// num pads v to width, one wider when the field it comes from (of)
	// is negative, as Postgres's "%0*d" with (field >= 0) ? w : w+1
	// does. HH and YY print a remainder but test the whole field: an
	// hour of -12 shows as 012. MS, US and DDD have a fixed width.
	num := func(b *strings.Builder, v, of int64, width int) {
		if of < 0 {
			width++
		}
		fmt.Fprintf(b, "%0*d", width, v)
	}
	var b strings.Builder
	for i := 0; i < len(layout); {
		if layout[i] == '"' {
			j := strings.IndexByte(layout[i+1:], '"')
			if j < 0 {
				b.WriteString(layout[i+1:])
				break
			}
			b.WriteString(layout[i+1 : i+1+j])
			i += j + 2
			continue
		}
		matched := ""
		for _, p := range toCharPatterns {
			if strings.HasPrefix(layout[i:], p) {
				matched = p
				break
			}
		}
		if matched == "" {
			b.WriteByte(layout[i])
			i++
			continue
		}
		i += len(matched)
		switch matched {
		case "HH24":
			num(&b, hour, hour, 2)
		case "HH", "HH12":
			h := hour % 12
			if h == 0 {
				h = 12
			}
			num(&b, h, hour, 2)
		case "MI":
			num(&b, min, min, 2)
		case "SS":
			num(&b, sec, sec, 2)
		case "MS":
			num(&b, fsec/1000, 0, 3)
		case "US":
			num(&b, fsec, 0, 6)
		case "YYYY":
			num(&b, year, year, 4)
		case "YY":
			num(&b, year%100, year, 2)
		case "MM":
			num(&b, mon, mon, 2)
		case "DD":
			num(&b, mday, mday, 2)
		case "DDD":
			num(&b, yday, 0, 3)
		case "Q":
			if mon != 0 {
				fmt.Fprintf(&b, "%d", (mon-1)/3+1)
			}
		default: // month and day names, D, AM/PM
			return "", serr.New("invalid format specification for an interval value",
				"hint", "Intervals are not tied to specific calendar dates.")
		}
	}
	return b.String(), nil
}

// knownFuncs are the functions evalFunc's switch (and evalEx's special
// forms) implement outside the registry; with scalarFuncs, every
// function a statement may call. TestKnownFuncsMatchEvalFunc keeps the
// list in step with the switch.
var knownFuncs = map[string]bool{
	"now": true, "transaction_timestamp": true, "statement_timestamp": true, "clock_timestamp": true,
	"current_date": true, "gen_random_uuid": true, "coalesce": true, "nullif": true,
	"lower": true, "upper": true, "length": true, "char_length": true, "character_length": true,
	"format_type": true, "pg_get_userbyid": true, "pg_table_is_visible": true,
	"pg_function_is_visible": true, "pg_type_is_visible": true, "pg_relation_is_publishable": true,
	"pg_get_indexdef": true, "array_to_string": true, "array_length": true,
	"pg_get_constraintdef": true, "pg_get_expr": true, "pg_get_viewdef": true,
	"pg_get_partkeydef": true, "pg_table_size": true, "pg_total_relation_size": true,
	"pg_relation_size": true, "pg_indexes_size": true, "pg_database_size": true, "pg_tablespace_size": true, "pg_size_pretty": true,
	"pg_encoding_to_char": true, "lastval": true, "currval": true, "nextval": true, "setval": true,
	"pg_get_ruledef": true, "pg_get_triggerdef": true, "pg_get_statisticsobjdef_columns": true,
	"col_description": true, "shobj_description": true,
	"array": true, "exists": true,
}

// isKnownFunc reports whether name is a function a statement may call.
func isKnownFunc(name string) bool {
	_, lib := scalarFuncs[name]
	return lib || knownFuncs[name]
}

// callScalarFunc evaluates a registry function, or reports ok=false.
func callScalarFunc(env *exEnv, name string, args []any) (v any, ok bool, err error) {
	f, found := scalarFuncs[name]
	if !found {
		return nil, false, nil
	}
	if len(args) < f.min || (f.max >= 0 && len(args) > f.max) {
		return nil, true, serr.New("wrong number of arguments", "function", name, "got", strconv.Itoa(len(args)))
	}
	if f.set != nil {
		// A set function reached as a scalar: somewhere the placement
		// check does not cover (INSERT ... VALUES, UPDATE ... SET).
		return nil, true, errSRFContext()
	}
	if !f.nullSafe {
		for _, a := range args {
			if a == nil {
				return nil, true, nil
			}
		}
	}
	if f.envEval != nil {
		v, err = f.envEval(env, args)
	} else {
		v, err = f.eval(args)
	}
	return v, true, err
}
