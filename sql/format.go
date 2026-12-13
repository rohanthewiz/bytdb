package sql

// format.go: format(formatstr, args...), Postgres's printf-style
// string builder, and quote_literal / quote_nullable, the quoting its
// %L conversion shares. psql 17's \dX and \dA* listings call format
// ('%I', ...), and it is the usual way to build dynamic SQL text
// (N-091).
//
// The rules follow Postgres's text_format (varlena.c), errors
// included. A conversion specifier is
//
//	%[position][flags][width]type
//
//	position  n$        take argument n (1-based) instead of the next
//	flags     -         left-justify within width (the only flag)
//	width     n | * | *n$
//	                    pad to n characters; * reads the width from the
//	                    next argument, *n$ from argument n; a negative
//	                    width read that way left-justifies
//	type      s | I | L text, quote_ident, quote_literal
//
// and %% is a literal percent. Arguments are consumed left to right; an
// explicit position resets the cursor, so the argument after %2$s is
// the third. Every argument after the format string is rendered by its
// type's output function first (true is t, a timestamp its text), the
// same rendering concat uses (textArg/textOf).
//
// NULL handling: a NULL format string makes the result NULL; a NULL
// argument renders as '' under %s and as the bare word NULL under %L,
// and is an error under %I. A NULL width counts as 0.

import (
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/rohanthewiz/bytdb"
	"github.com/rohanthewiz/serr"
)

// maxStringBytes caps the text one string function call may build:
// repeat, lpad/rpad, format, replace and regexp_replace (NP-16). Each
// can turn a short statement into an enormous allocation — lpad('a',
// 10000000000) asked for 40 GB of runes — and the check must come
// before the allocation, or count the output as it grows. Postgres's
// own ceiling is its 1 GB varlena limit; 256 MiB keeps one call well
// inside a server's memory while leaving any realistic value alone.
const maxStringBytes = 1 << 28

// errStringTooLarge is Postgres's refusal of an over-long result.
func errStringTooLarge() error { return serr.New("requested length too large") }

// formatMaxWidth caps a conversion's padding, as repeat caps its
// output: format('%2000000000s', 'x') would otherwise allocate 2 GB
// in one call.
const formatMaxWidth = maxStringBytes

// errFormatUnterminated is Postgres's error for a format string that
// ends inside a specifier ('abc%', '%1$', '%-').
func errFormatUnterminated() error {
	return serr.New("unterminated format() type specifier", "hint", `For a single "%" use "%%".`)
}

func errFormatTooFewArgs() error { return serr.New("too few arguments for format()") }

func errFormatArgZero() error {
	return serr.New("format specifies argument 0, but arguments are numbered from 1")
}

// formatSpec is one parsed specifier's optional parts.
type formatSpec struct {
	argPos   int  // explicit argument position, 0 when absent
	widthPos int  // -1: no indirect width; 0: * (next argument); n: *n$
	width    int  // a literal width (0: none)
	minus    bool // the - flag
}

// parseFormatDigits reads a run of decimal digits at s[i:], returning
// the value, the index after the run, and whether there were any.
// Running off the end of the string inside a specifier is the
// unterminated error, since a type character must follow; a value
// past int32 is Postgres's "number is out of range".
func parseFormatDigits(s string, i int) (n, next int, found bool, err error) {
	for i < len(s) && s[i] >= '0' && s[i] <= '9' {
		n = n*10 + int(s[i]-'0')
		if n > 1<<31-1 {
			return 0, 0, false, serr.New("number is out of range")
		}
		found = true
		if i++; i >= len(s) {
			return 0, 0, false, errFormatUnterminated()
		}
	}
	return n, i, found, nil
}

// parseFormatSpec is text_format_parse_format: it reads the optional
// parts of the specifier starting at s[i] (just past the '%') and
// returns them with the index of the type character. The caller has
// checked that s[i] exists.
func parseFormatSpec(s string, i int) (formatSpec, int, error) {
	spec := formatSpec{widthPos: -1}
	// A leading number is a position when '$' follows it, else the
	// width (and then the type character comes next: no flags after a
	// width).
	n, i, found, err := parseFormatDigits(s, i)
	if err != nil {
		return spec, 0, err
	}
	if found {
		if s[i] != '$' {
			spec.width = n
			return spec, i, nil
		}
		if n == 0 {
			return spec, 0, errFormatArgZero()
		}
		spec.argPos = n
		if i++; i >= len(s) {
			return spec, 0, errFormatUnterminated()
		}
	}
	for s[i] == '-' {
		spec.minus = true
		if i++; i >= len(s) {
			return spec, 0, errFormatUnterminated()
		}
	}
	if s[i] == '*' {
		if i++; i >= len(s) {
			return spec, 0, errFormatUnterminated()
		}
		n, i, found, err = parseFormatDigits(s, i)
		if err != nil {
			return spec, 0, err
		}
		spec.widthPos = 0
		if found {
			if s[i] != '$' {
				return spec, 0, serr.New(`width argument position must be ended by "$"`)
			}
			if n == 0 {
				return spec, 0, errFormatArgZero()
			}
			spec.widthPos = n
			if i++; i >= len(s) {
				return spec, 0, errFormatUnterminated()
			}
		}
		return spec, i, nil
	}
	n, i, found, err = parseFormatDigits(s, i)
	if err != nil {
		return spec, 0, err
	}
	if found {
		spec.width = n
	}
	return spec, i, nil
}

// formatWidthArg reads a width argument: NULL is 0, anything else is
// read as an integer from its text, as Postgres does for argument types
// other than int2/int4 (so '10' works and 'x' is the integer input
// error).
func formatWidthArg(v any) (int, error) {
	if v == nil {
		return 0, nil
	}
	s := strings.TrimSpace(textOf(v))
	n, err := strconv.ParseInt(s, 10, 32)
	if err != nil {
		if ne, ok := err.(*strconv.NumError); ok && ne.Err == strconv.ErrRange {
			return 0, serr.New(`value "` + s + `" is out of range for type integer`)
		}
		return 0, serr.New(`invalid input syntax for type integer: "` + s + `"`)
	}
	return int(n), nil
}

// formatPad appends str to b padded with spaces to width characters:
// on the left (right-justified) by default, on the right with the -
// flag or a negative width. Characters, not bytes, are counted.
func formatPad(b *strings.Builder, str string, width int, left bool) error {
	if width == 0 {
		b.WriteString(str)
		return nil
	}
	if width < 0 {
		if width == -1<<31 {
			return serr.New("number is out of range") // -INT_MIN overflows int32
		}
		left, width = true, -width
	}
	if width > formatMaxWidth {
		return serr.New("requested length too large")
	}
	pad := width - utf8.RuneCountInString(str)
	if left {
		b.WriteString(str)
	}
	if pad > 0 {
		b.WriteString(strings.Repeat(" ", pad))
	}
	if !left {
		b.WriteString(str)
	}
	return nil
}

// formatText runs format(f, args...); args are the arguments after the
// format string, already rendered to text (nil for NULL).
func formatText(f string, args []any) (string, error) {
	var b strings.Builder
	next := 0 // index in args of the next argument to consume
	for i := 0; i < len(f); i++ {
		if f[i] != '%' {
			b.WriteByte(f[i])
			continue
		}
		if i++; i >= len(f) {
			return "", errFormatUnterminated()
		}
		if f[i] == '%' {
			b.WriteByte('%')
			continue
		}
		spec, at, err := parseFormatSpec(f, i)
		if err != nil {
			return "", err
		}
		i = at
		// The type character is checked before any argument is read,
		// so a malformed specifier reports itself rather than a missing
		// argument.
		conv := f[i]
		if conv != 's' && conv != 'I' && conv != 'L' {
			r, _ := utf8.DecodeRuneInString(f[i:])
			return "", serr.New(`unrecognized format() type specifier "`+string(r)+`"`,
				"hint", `For a single "%" use "%%".`)
		}
		width := spec.width
		if spec.widthPos >= 0 {
			if spec.widthPos > 0 {
				next = spec.widthPos - 1
			}
			if next >= len(args) {
				return "", errFormatTooFewArgs()
			}
			if width, err = formatWidthArg(args[next]); err != nil {
				return "", err
			}
			next++
		}
		if spec.argPos > 0 {
			next = spec.argPos - 1
		}
		if next >= len(args) {
			return "", errFormatTooFewArgs()
		}
		v := args[next]
		next++
		var out string
		switch {
		case v == nil && conv == 's':
			out = ""
		case v == nil && conv == 'L':
			out = "NULL"
		case v == nil: // %I
			return "", serr.New("null values cannot be formatted as an SQL identifier")
		case conv == 'I':
			out = quoteIdent(textOf(v))
		case conv == 'L':
			out = quoteLiteral(textOf(v))
		default:
			out = textOf(v)
		}
		if err := formatPad(&b, out, width, spec.minus); err != nil {
			return "", err
		}
		// Each specifier's width is capped, but not their sum: a format
		// string repeating %1$s a hundred thousand times over a 100 KB
		// argument built 10 GB (NP-16). The total is checked as it grows,
		// overshooting by at most one piece.
		if b.Len() > maxStringBytes {
			return "", errStringTooLarge()
		}
	}
	return b.String(), nil
}

// quoteLiteral is Postgres's quote_literal_cstr: the text in single
// quotes with quotes and backslashes doubled, and an E prefix when
// there was a backslash, so the result reads back as the same string
// whatever standard_conforming_strings says.
func quoteLiteral(s string) string {
	var b strings.Builder
	if strings.Contains(s, `\`) {
		b.WriteByte('E')
	}
	b.WriteByte('\'')
	for i := 0; i < len(s); i++ {
		if s[i] == '\'' || s[i] == '\\' {
			b.WriteByte(s[i])
		}
		b.WriteByte(s[i])
	}
	b.WriteByte('\'')
	return b.String()
}

// formatTyp types format: the format string is text, and every other
// argument renders through its type's output function (textArg).
func formatTyp(f *funcCall) (bytdb.ColType, error) {
	if !textOrUnknown(f.types[0]) {
		return "", noFunc(f.name, f.types)
	}
	for i := 1; i < len(f.types); i++ {
		textArg(f, i)
	}
	return bytdb.TString, nil
}

// quoteTyp types quote_literal and quote_nullable, which Postgres
// declares over text and anyelement. The anyelement versions are SQL
// functions over $1::text, so a typed argument is cast to text, not
// rendered by its output function as format's are: quote_literal(true)
// is 'true' where format('%L', true) is 't'.
func quoteTyp(f *funcCall) (bytdb.ColType, error) {
	switch f.types[0] {
	case bytdb.TString, tyUnknown, tyNull, "":
	default:
		f.castArg(0, "text")
	}
	return bytdb.TString, nil
}

// registerFormatFuncs adds format, quote_literal and quote_nullable.
func registerFormatFuncs(lib map[string]*scalarFunc) {
	lib["format"] = &scalarFunc{min: 1, max: -1, nullSafe: true, typ: formatTyp, eval: func(a []any) (any, error) {
		if a[0] == nil {
			return nil, nil
		}
		return formatText(textOf(a[0]), a[1:])
	}}
	lib["quote_literal"] = &scalarFunc{min: 1, max: 1, typ: quoteTyp, eval: func(a []any) (any, error) {
		return quoteLiteral(textOf(a[0])), nil
	}}
	// quote_nullable is quote_literal with NULL rendered as the bare
	// word NULL instead of making the result NULL.
	lib["quote_nullable"] = &scalarFunc{min: 1, max: 1, nullSafe: true, typ: quoteTyp, eval: func(a []any) (any, error) {
		if a[0] == nil {
			return "NULL", nil
		}
		return quoteLiteral(textOf(a[0])), nil
	}}
}
