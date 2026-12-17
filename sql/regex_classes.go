package sql

// regex_classes.go: Postgres's (ARE) character classes and word-boundary
// escapes, translated into RE2 syntax before a ~ operator's or a
// regexp_* function's pattern compiles (N-134).
//
// RE2's \w, \s and POSIX classes ([[:alpha:]], [[:upper:]], ...) are
// ASCII-only. Postgres evaluates them by the database's locale (the
// iswalpha family of the C library under a libc collation), so on
// non-ASCII text the two disagreed silently: regexp_match('héllo wörld',
// '(\w+) (\w+)') was {llo,w} here and {héllo,wörld} in Postgres, and
// 'ωΩ' ~ '[[:upper:]]' was false. Postgres's word-boundary escapes \m,
// \M, \y and \Y did not compile at all (2201B).
//
// translateARE rewrites each class into an explicit RE2 class of the
// code points the class holds, so RE2 then matches what Postgres does.
// The members come from glibc's rules for a UTF-8 locale (its
// localedata/unicode-gen unicode_utils.py, which builds en_US.UTF-8's
// tables from the Unicode data), applied to Go's unicode tables:
//
//	alpha   Alphabetic (L, Nl, Other_Alphabetic), plus every decimal
//	        digit (Nd) but 0-9
//	digit   0-9 only (C requires it), so \d stays ASCII
//	alnum   alpha or digit;  \w is alnum or _
//	upper   has a lowercase mapping, or Uppercase (Lu, Other_Uppercase)
//	lower   has an uppercase mapping, or ß, or Lowercase (Ll,
//	        Other_Lowercase)
//	space   \t \n \v \f \r and space, Zl, Zp, and Zs but the no-break
//	        spaces (U+00A0, U+2007, U+202F);  \s is space
//	blank   space and tab (as Postgres 17 on Debian's glibc answers)
//	cntrl   Cc
//	print   assigned, not Cc, Zl or Zp;  graph is print but not space
//	punct   graph but not alnum
//	xdigit  0-9 a-f A-F
//
// These were checked against Postgres 17.11 (en_US.utf8, libc) over a
// probe set of letters, digits, spaces, marks and symbols from many
// scripts (TestN134ClassesMatchPostgres pins the answers). A database
// under another locale or the ICU provider can differ at the edges; the
// gotchas say so.
//
// Word boundaries: RE2's \b is the one zero-width test it has, and it
// reads ASCII word characters. \y and \Y become \b and \B, and \m (start
// of a word) and \M (end of a word) become \b, which is exact wherever
// \m is followed by a word character and \M preceded by one, the way
// they are written. Next to a non-ASCII letter \b can see a boundary
// Postgres does not (docs/gotchas.md). ARE's own \b (backspace) and \B
// (a backslash) are left as RE2 reads them, word boundaries, since
// patterns already rely on that; \Z (end of string) becomes RE2's \z.

import (
	"strconv"
	"strings"
	"sync"
	"unicode"
)

// classPred is one character class's membership test.
type classPred func(r rune) bool

func isAlphaClass(r rune) bool {
	return unicode.IsLetter(r) || unicode.Is(unicode.Nl, r) || unicode.Is(unicode.Other_Alphabetic, r) ||
		(unicode.Is(unicode.Nd, r) && (r < '0' || r > '9'))
}

func isDigitClass(r rune) bool { return r >= '0' && r <= '9' }

func isAlnumClass(r rune) bool { return isAlphaClass(r) || isDigitClass(r) }

func isWordClass(r rune) bool { return r == '_' || isAlnumClass(r) }

func isUpperClass(r rune) bool {
	return unicode.ToLower(r) != r || unicode.IsUpper(r) || unicode.Is(unicode.Other_Uppercase, r)
}

func isLowerClass(r rune) bool {
	return unicode.ToUpper(r) != r || r == 0xDF || unicode.IsLower(r) || unicode.Is(unicode.Other_Lowercase, r)
}

func isSpaceClass(r rune) bool {
	switch r {
	case ' ', '\t', '\n', '\v', '\f', '\r':
		return true
	case 0xA0, 0x2007, 0x202F: // Zs with a <noBreak> decomposition
		return false
	}
	return unicode.In(r, unicode.Zl, unicode.Zp, unicode.Zs)
}

func isCntrlClass(r rune) bool { return unicode.Is(unicode.Cc, r) }

func isPrintClass(r rune) bool {
	if r < 0 || r > unicode.MaxRune || (r >= 0xD800 && r <= 0xDFFF) {
		return false
	}
	// Assigned: in a general category other than Cn. (Go's unicode.C
	// holds the unassigned code points too, so it is spelled out.)
	// Private use (Co) is printable, as glibc has it.
	return unicode.In(r, unicode.L, unicode.M, unicode.N, unicode.P, unicode.S, unicode.Zs,
		unicode.Cf, unicode.Co)
}

func isGraphClass(r rune) bool { return isPrintClass(r) && !isSpaceClass(r) }

func isPunctClass(r rune) bool { return isGraphClass(r) && !isAlnumClass(r) }

func isXdigitClass(r rune) bool {
	return isDigitClass(r) || (r >= 'a' && r <= 'f') || (r >= 'A' && r <= 'F')
}

func isBlankClass(r rune) bool { return r == ' ' || r == '\t' }

// posixClasses maps a bracket expression's [:name:] to its members.
var posixClasses = map[string]classPred{
	"alpha": isAlphaClass, "digit": isDigitClass, "alnum": isAlnumClass,
	"upper": isUpperClass, "lower": isLowerClass, "space": isSpaceClass,
	"blank": isBlankClass, "cntrl": isCntrlClass, "print": isPrintClass,
	"graph": isGraphClass, "punct": isPunctClass, "xdigit": isXdigitClass,
}

// classBodies caches each class's RE2 class body (the ranges, without
// brackets), built on first use: a scan of every code point, tens of
// milliseconds once per process per class.
var classBodies sync.Map // name -> string

// classBody returns name's members as an RE2 class body:
// a-z\x{e0}-\x{f6}... (no brackets, so it can sit inside another class).
func classBody(name string, pred classPred) string {
	if v, ok := classBodies.Load(name); ok {
		return v.(string)
	}
	var b strings.Builder
	emit := func(r rune) {
		switch {
		case r < 0x80 && (r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9'):
			b.WriteRune(r)
		default:
			b.WriteString(`\x{`)
			b.WriteString(strconv.FormatInt(int64(r), 16))
			b.WriteByte('}')
		}
	}
	lo := rune(-1)
	for r := rune(0); r <= unicode.MaxRune+1; r++ {
		in := r <= unicode.MaxRune && !(r >= 0xD800 && r <= 0xDFFF) && pred(r)
		switch {
		case in && lo < 0:
			lo = r
		case !in && lo >= 0:
			emit(lo)
			if r-1 > lo {
				b.WriteByte('-')
				emit(r - 1)
			}
			lo = -1
		}
	}
	v, _ := classBodies.LoadOrStore(name, b.String())
	return v.(string)
}

// translateARE rewrites a Postgres regular expression's character
// classes and word-boundary escapes into RE2 syntax (see the file
// comment). Everything else passes through as written; a malformed
// pattern is left for RE2 to refuse. icase is a case-insensitive match
// (~*, flag i), under which Postgres reads [:upper:] and [:lower:] as
// [:alpha:] (regcomp.c's cclass); RE2's own folding of the upper or
// lower ranges would miss the letters that have no case.
func translateARE(p string, icase bool) string {
	if !strings.ContainsAny(p, `\[`) {
		return p // the common shape: nothing to translate
	}
	var b strings.Builder
	b.Grow(len(p))
	for i := 0; i < len(p); {
		switch c := p[i]; {
		case c == '\\' && i+1 < len(p):
			switch p[i+1] {
			case 'w':
				b.WriteString("[" + classBody("word", isWordClass) + "]")
			case 'W':
				b.WriteString("[^" + classBody("word", isWordClass) + "]")
			case 's':
				b.WriteString("[" + classBody("space", isSpaceClass) + "]")
			case 'S':
				b.WriteString("[^" + classBody("space", isSpaceClass) + "]")
			case 'm', 'M', 'y':
				b.WriteString(`\b`)
			case 'Y':
				b.WriteString(`\B`)
			case 'Z':
				b.WriteString(`\z`)
			default:
				b.WriteString(p[i : i+2]) // \d, \., \\, \n, \x{..}, ...
			}
			i += 2
		case c == '[':
			i = translateBracket(p, i, icase, &b)
		default:
			b.WriteByte(c)
			i++
		}
	}
	return b.String()
}

// translateBracket copies the bracket expression starting at p[i] ('[')
// into b with its [:name:] classes and \w / \s escapes expanded, and
// returns the index just past it. A ] right after [ or [^ is a literal
// ]. An unterminated expression is copied as is for RE2 to refuse.
func translateBracket(p string, i int, icase bool, b *strings.Builder) int {
	start := i
	var body strings.Builder
	body.WriteByte('[')
	j := i + 1
	if j < len(p) && p[j] == '^' {
		body.WriteByte('^')
		j++
	}
	if j < len(p) && p[j] == ']' {
		body.WriteString(`\]`)
		j++
	}
	for j < len(p) {
		switch {
		case p[j] == ']':
			body.WriteByte(']')
			b.WriteString(body.String())
			return j + 1
		case p[j] == '\\' && j+1 < len(p):
			switch p[j+1] {
			case 'w':
				body.WriteString(classBody("word", isWordClass))
			case 's':
				body.WriteString(classBody("space", isSpaceClass))
			default:
				// \d stays ASCII as in Postgres; \W, \S and \D keep RE2's
				// ASCII meaning (a complement cannot join a union).
				body.WriteString(p[j : j+2])
			}
			j += 2
		case strings.HasPrefix(p[j:], "[:"):
			end := strings.Index(p[j+2:], ":]")
			if end < 0 {
				body.WriteByte('[')
				j++
				continue
			}
			name := p[j+2 : j+2+end]
			if icase && (name == "upper" || name == "lower") {
				name = "alpha"
			}
			if pred, ok := posixClasses[name]; ok {
				body.WriteString(classBody(name, pred))
			} else {
				body.WriteString(p[j : j+2+end+2]) // RE2 refuses or reads it
			}
			j += 2 + end + 2
		default:
			body.WriteByte(p[j])
			j++
		}
	}
	b.WriteString(p[start:]) // unterminated
	return len(p)
}
