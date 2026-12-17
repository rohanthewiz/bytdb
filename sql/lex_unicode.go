package sql

import (
	"fmt"
	"strings"
	"unicode/utf8"

	"github.com/rohanthewiz/serr"
)

// Unicode-escape literals (N-137): U&'d\0061t' is the string 'dat', and
// U&"d\0061t" the identifier "dat", as in Postgres. The body is a
// standard string (or quoted identifier): doubled quotes are the only
// other escape, and string continuation across a newline applies. The
// escape character, backslash unless a UESCAPE clause names another,
// introduces one of
//
//	\XXXX      4 hex digits: a code point (U+0001..U+FFFF)
//	\+XXXXXX   6 hex digits: a code point up to U+10FFFF
//	\\         the escape character itself
//
// A UTF-16 surrogate pair written as two escapes (\D83D\DE00) joins
// into its code point. The checks, messages and their order follow
// Postgres's str_udeescape (parser.c), and every failure is a syntax
// error, 42601, as there; they carry the literal's position, which is
// what makes pgwire report 42601.
//
// UESCAPE follows the literal as its own clause, after any whitespace
// or comments, as Postgres's base_yylex looks one token ahead:
//
//	U&'d!0061t' UESCAPE '!'
//
// Its operand must be a string constant of one character that is not
// a hex digit, '+', a quote or whitespace (check_uescapechar).

// scanUnicodeLit scans a U& literal starting at src[i] (the U), with
// src[i+2] its opening quote. It returns the token and the source
// length consumed, UESCAPE clause included.
func scanUnicodeLit(src string, i int, notices *[]string) (token, int, error) {
	q := src[i+2]
	body, n, err := scanQuoted(src[i+2:], q)
	if err != nil {
		return token{}, 0, serr.Wrap(err, "pos", fmt.Sprint(i))
	}
	end := i + 2 + n
	if q == '\'' {
		body, end, err = joinContinuations(src, end, body)
		if err != nil {
			return token{}, 0, err
		}
	} else if body == "" {
		return token{}, 0, serr.New("zero-length delimited identifier", "pos", fmt.Sprint(i))
	}
	esc, end, err := scanUEscape(src, end)
	if err != nil {
		return token{}, 0, err
	}
	text, err := unicodeUnescape(body, esc)
	if err != nil {
		return token{}, 0, serr.Wrap(err, "pos", fmt.Sprint(i))
	}
	if q == '"' {
		// A delimited identifier keeps its case; it is truncated like
		// any other identifier.
		return token{tQIdent, truncateIdent(text, notices), i}, end - i, nil
	}
	return token{tString, text, i}, end - i, nil
}

// joinContinuations appends the string constants that follow src[i:]
// separated only by whitespace containing a newline ('foo'\n'bar' is
// 'foobar'), as the plain string literal does in lexNoticed. For a U&
// literal they join before the escapes are read, as in Postgres, so an
// escape in the continuation counts.
func joinContinuations(src string, i int, text string) (string, int, error) {
	for {
		j, newline := i, false
		for j < len(src) && (src[j] == ' ' || src[j] == '\t' || src[j] == '\n' || src[j] == '\r') {
			newline = newline || src[j] == '\n'
			j++
		}
		if !newline || j >= len(src) || src[j] != '\'' {
			return text, i, nil
		}
		more, m, err := scanQuoted(src[j:], '\'')
		if err != nil {
			return "", 0, serr.Wrap(err, "pos", fmt.Sprint(j))
		}
		text += more
		i = j + m
	}
}

// scanUEscape reads an optional UESCAPE clause after a U& literal ending
// at src[i]. It returns the escape byte (backslash without a clause)
// and where the clause ends (i itself without one).
func scanUEscape(src string, i int) (byte, int, error) {
	j := skipBlank(src, i)
	const kw = "uescape"
	if len(src)-j < len(kw) || !strings.EqualFold(src[j:j+len(kw)], kw) ||
		(j+len(kw) < len(src) && isIdentPart(src[j+len(kw)])) {
		return '\\', i, nil
	}
	k := skipBlank(src, j+len(kw))
	var esc string
	var n int
	var err error
	switch {
	case k < len(src) && src[k] == '\'':
		esc, n, err = scanQuoted(src[k:], '\'')
	case k+1 < len(src) && (src[k] == 'e' || src[k] == 'E') && src[k+1] == '\'':
		esc, n, err = scanEString(src[k+1:])
		n++
	default:
		return 0, 0, serr.New("UESCAPE must be followed by a simple string literal", "pos", fmt.Sprint(k))
	}
	if err != nil {
		return 0, 0, serr.Wrap(err, "pos", fmt.Sprint(k))
	}
	if len(esc) != 1 || !validUEscape(esc[0]) {
		return 0, 0, serr.New("invalid Unicode escape character", "pos", fmt.Sprint(k))
	}
	return esc[0], k + n, nil
}

// validUEscape is Postgres's check_uescapechar: the escape character
// may not be a hex digit, '+', a quote or whitespace, any of which
// would make the escapes ambiguous.
func validUEscape(c byte) bool {
	if hexVal(c) >= 0 || c == '+' || c == '\'' || c == '"' {
		return false
	}
	switch c {
	case ' ', '\t', '\n', '\r', '\f', '\v':
		return false
	}
	return true
}

// skipBlank skips whitespace and comments from src[i], as Postgres's
// scanner does between the literal and UESCAPE and between UESCAPE and
// its operand.
func skipBlank(src string, i int) int {
	for i < len(src) {
		switch {
		case src[i] == ' ' || src[i] == '\t' || src[i] == '\n' || src[i] == '\r' || src[i] == '\f' || src[i] == '\v':
			i++
		case src[i] == '-' && i+1 < len(src) && src[i+1] == '-':
			for i < len(src) && src[i] != '\n' {
				i++
			}
		case src[i] == '/' && i+1 < len(src) && src[i+1] == '*':
			n := blockCommentLen(src[i:])
			if n < 0 {
				return i // the main loop reports the unterminated comment
			}
			i += n
		default:
			return i
		}
	}
	return i
}

// unicodeUnescape is Postgres's str_udeescape: it replaces each escape
// in s (esc introducing it) with the UTF-8 of its code point. The
// checks run in Postgres's order, so the first failure is the one it
// reports:
//   - escXXXX / esc+XXXXXX must be well formed ("invalid Unicode
//     escape", with its hint);
//   - the value must be 1..0x10FFFF ("invalid Unicode escape value");
//   - a high surrogate must be followed directly by an escaped low one,
//     and a low one may not stand alone ("invalid Unicode surrogate
//     pair"), which also covers a pair cut by esc esc or a plain
//     character, or left open at the end.
func unicodeUnescape(s string, esc byte) (string, error) {
	if strings.IndexByte(s, esc) < 0 {
		return s, nil // nothing escaped: the common case allocates nothing
	}
	badPair := serr.New("invalid Unicode surrogate pair")
	var b strings.Builder
	b.Grow(len(s))
	var pairFirst rune // a high surrogate waiting for its low half
	for i := 0; i < len(s); {
		if s[i] != esc {
			if pairFirst != 0 {
				return "", badPair
			}
			b.WriteByte(s[i])
			i++
			continue
		}
		var cp rune
		switch {
		case i+1 < len(s) && s[i+1] == esc:
			if pairFirst != 0 {
				return "", badPair
			}
			b.WriteByte(esc)
			i += 2
			continue
		case hexRun(s, i+1, 4):
			cp = hexRune(s[i+1 : i+5])
			i += 5
		case i+1 < len(s) && s[i+1] == '+' && hexRun(s, i+2, 6):
			cp = hexRune(s[i+2 : i+8])
			i += 8
		default:
			return "", serr.New("invalid Unicode escape",
				"hint", `Unicode escapes must be \XXXX or \+XXXXXX.`)
		}
		if cp <= 0 || cp > utf8.MaxRune {
			return "", serr.New("invalid Unicode escape value")
		}
		isHigh := cp >= 0xD800 && cp <= 0xDBFF
		isLow := cp >= 0xDC00 && cp <= 0xDFFF
		switch {
		case pairFirst != 0 && !isLow, pairFirst == 0 && isLow:
			return "", badPair
		case pairFirst != 0:
			cp = 0x10000 + (pairFirst-0xD800)<<10 + (cp - 0xDC00)
			pairFirst = 0
		case isHigh:
			pairFirst = cp
			continue
		}
		b.WriteRune(cp)
	}
	if pairFirst != 0 {
		return "", badPair
	}
	return b.String(), nil
}

// hexVal is a hex digit's value, or -1 for any other byte.
func hexVal(c byte) int {
	switch {
	case '0' <= c && c <= '9':
		return int(c - '0')
	case 'a' <= c && c <= 'f':
		return int(c-'a') + 10
	case 'A' <= c && c <= 'F':
		return int(c-'A') + 10
	}
	return -1
}

// hexRun reports whether s holds n hex digits from i.
func hexRun(s string, i, n int) bool {
	if i+n > len(s) {
		return false
	}
	for k := i; k < i+n; k++ {
		if hexVal(s[k]) < 0 {
			return false
		}
	}
	return true
}

// hexRune is the value of a run of hex digits hexRun accepted.
func hexRune(h string) rune {
	var v rune
	for k := 0; k < len(h); k++ {
		v = v<<4 | rune(hexVal(h[k]))
	}
	return v
}
