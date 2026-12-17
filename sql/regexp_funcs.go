package sql

// regexp_funcs.go: Postgres's regular-expression functions (N-074):
// regexp_like, regexp_match, regexp_replace, regexp_split_to_array,
// regexp_count, regexp_instr and regexp_substr, the set-returning
// regexp_matches and regexp_split_to_table (N-077, srf.go), plus the
// citext extension's case-insensitive regexp_match, regexp_matches,
// regexp_replace, regexp_split_to_array and regexp_split_to_table.
//
// Patterns are compiled by Go's RE2, as the ~ operators' are. That
// covers the ARE features most patterns use (classes, \d \w \s,
// bounds, non-capturing groups, (?i)), and refuses the ones RE2 has no
// equivalent for, backreferences and lookaround, as an invalid regular
// expression (2201B). What Postgres does around the regex engine is
// reproduced here rather than borrowed from Go's helpers, because the
// two differ where results show it:
//
//   - The match loop is setup_regexp_matches'. After a match, the next
//     search starts at its end (one character on for an empty match),
//     and an empty match right after a non-empty one counts: 'baaac'
//     with 'a*' has four matches, [] [aaa] [] [], where Go's FindAll
//     drops the third. regexp_split_to_array alone skips "degenerate"
//     empty matches (at either end, or right after a match).
//   - Each search starts at a character offset with the text before it
//     still visible, so '^' only matches at the real start and \b sees
//     the previous character: regexp_count('aaa', '^a', 2) is 0. Go
//     has no offset search, so a search from pos > 0 matches
//     `(?s:.)(P)` against the text from one character before pos: the
//     consumed character is the left context, and group 1 is P's
//     match, starting at pos or later.
//   - A pattern with no non-greedy quantifier is matched leftmost-
//     longest, as Postgres matches an all-greedy RE (regexp_match('ab',
//     'a|ab') is {ab}; RE2's default, leftmost-first, gives {a}). With
//     one, RE2's Perl-style preference applies, which can differ from
//     Postgres's rules for mixed greediness (docs/gotchas.md).
//
// Flags are parse_re_flags': i/c case (the last wins), n m s p w the
// newline modes, q a literal pattern, x expanded syntax (whitespace and
// # comments dropped), e and t accepted, g global (regexp_replace only;
// the others refuse it, 22023). b, basic regular expressions, is not
// supported (0A000).

import (
	"regexp"
	"regexp/syntax"
	"strconv"
	"strings"
	"sync/atomic"
	"unicode"
	"unicode/utf8"

	"github.com/rohanthewiz/bytdb"
	"github.com/rohanthewiz/serr"
)

// reFlags is a parsed flags argument.
type reFlags struct {
	global      bool
	insensitive bool
	nlStop      bool // . does not match a newline (REG_NLSTOP)
	nlAnchor    bool // ^ and $ match at newlines (REG_NLANCH)
	quote       bool // the pattern is a literal string
	expanded    bool // whitespace and # comments are ignored
}

// parseREFlags is parse_re_flags: each character in turn, a later one
// overriding an earlier one it conflicts with. fn names the function
// for the "global" refusal; allowGlobal is regexp_replace's exception.
func parseREFlags(fn, flags string, allowGlobal bool) (reFlags, error) {
	var f reFlags
	for _, c := range flags {
		switch c {
		case 'g':
			f.global = true
		case 'b':
			return f, serr.New(`regular expression option "b" (basic syntax) is not supported`)
		case 'c':
			f.insensitive = false
		case 'e':
			f.quote = false // ERE is read as ARE: RE2 takes both alike
		case 't':
			f.expanded = false // tight syntax, the default
		case 'i':
			f.insensitive = true
		case 'm', 'n':
			f.nlStop, f.nlAnchor = true, true
		case 'p':
			f.nlStop, f.nlAnchor = true, false
		case 'q':
			f.quote = true
		case 's':
			f.nlStop, f.nlAnchor = false, false
		case 'w':
			f.nlStop, f.nlAnchor = false, true
		case 'x':
			f.expanded = true
		default:
			return f, serr.New(`invalid regular expression option: "` + string(c) + `"`)
		}
	}
	if f.global && !allowGlobal {
		err := serr.New(fn + `() does not support the "global" option`)
		if fn == "regexp_match" {
			err = serr.New(fn+`() does not support the "global" option`,
				"hint", "Use the regexp_matches function instead.")
		}
		return f, err
	}
	return f, nil
}

// pgRegexp is one compiled pattern: re for a search from the start of
// the text, the number of P's own capture groups, and shifted for a
// search from a later offset (see the file comment).
//
// shifted is compiled on first use (NP-45): regexp_like, regexp_match
// and a first-match regexp_replace never search from an offset, so a
// pattern that varies per row compiles once instead of twice. Wrapping
// a pattern that compiled in (?s:.)( ) can still fail RE2's nesting or
// size limits, so that compile reports its error where it happens,
// through find. The cache shares a pgRegexp across goroutines, hence
// the atomic: racing first uses each compile, and one result wins.
type pgRegexp struct {
	re          *regexp.Regexp
	groups      int
	shiftedKey  patKey
	shiftedOnce atomic.Pointer[regexp.Regexp]
}

// pgreCache holds compiled regexp_* patterns (NP-45). compilePGRegexp
// used to rebuild the flags prefix, look both regexes up in patCache
// and allocate a pgRegexp on every call, which is every row; a hit here
// does none of that.
//
// It is keyed by the pattern text alone, and each entry holds one slot
// per combination of the five flags that shape compilation (global only
// steers the match loop): a struct key of the pattern and the flags
// hashes about 7x slower in sync.Map (see patCache).
//
//	pgreCache: "[0-9]+" ──► pgreSet{byFlags: [32]slot}
//	                          slot 0  (no flags)  ──► *pgRegexp
//	                          slot 1  (i)         ──► *pgRegexp
//	                          ...                     (nil until used)
var pgreCache = newBoundedCache[string](256)

// pgreSet is a pattern's compiled forms, by reFlags.index. A slot is
// filled once, by compare-and-swap, and then only read.
type pgreSet struct {
	byFlags [32]atomic.Pointer[pgRegexp]
}

// index numbers the flag combinations that shape compilation, for
// pgreSet's slots.
func (f reFlags) index() int {
	return b2i(f.insensitive) | b2i(f.nlStop)<<1 | b2i(f.nlAnchor)<<2 |
		b2i(f.quote)<<3 | b2i(f.expanded)<<4
}

// compilePGRegexp compiles pat under f, through pgreCache, so a
// constant pattern compiles once per process. A pattern that fails to
// compile leaves its slot empty: errors are not cached.
func compilePGRegexp(pat string, f reFlags) (*pgRegexp, error) {
	fi := f.index()
	var set *pgreSet
	if v, ok := pgreCache.load(pat); ok {
		set = v.(*pgreSet)
		if r := set.byFlags[fi].Load(); r != nil {
			return r, nil
		}
	} else {
		set = pgreCache.store(pat, &pgreSet{}).(*pgreSet)
	}
	switch {
	case f.quote:
		pat = regexp.QuoteMeta(pat)
	case f.expanded:
		pat = stripExpanded(pat)
	}
	var pre strings.Builder
	pre.WriteString("(?")
	if f.insensitive {
		pre.WriteByte('i')
	}
	if !f.nlStop {
		pre.WriteByte('s')
	}
	if f.nlAnchor {
		pre.WriteByte('m')
	}
	pre.WriteByte(')')
	prefix := pre.String()
	if prefix == "(?)" {
		prefix = ""
	}
	longest := !hasNonGreedy(pat)
	re, err := buildRegexp(patKey{pat: pat, fn: true, prefix: prefix, longest: longest})
	if err != nil {
		return nil, err
	}
	r := &pgRegexp{re: re, groups: re.NumSubexp(),
		shiftedKey: patKey{pat: pat, fn: true, prefix: prefix, longest: longest, shifted: true}}
	// Racing first uses each compile; the first stored wins, so every
	// caller shares one pgRegexp (and its lazily compiled shifted form).
	if !set.byFlags[fi].CompareAndSwap(nil, r) {
		return set.byFlags[fi].Load(), nil
	}
	return r, nil
}

// shifted returns the `(?s:.)(P)` form, compiling it on first use.
func (r *pgRegexp) shifted() (*regexp.Regexp, error) {
	if sh := r.shiftedOnce.Load(); sh != nil {
		return sh, nil
	}
	sh, err := buildRegexp(r.shiftedKey)
	if err != nil {
		return nil, err
	}
	r.shiftedOnce.CompareAndSwap(nil, sh)
	return r.shiftedOnce.Load(), nil
}

// reCompileErr words a pattern RE2 refuses as Postgres's 2201B does:
// "invalid regular expression: <why>".
func reCompileErr(pat string, err error) error {
	why := err.Error()
	var se *syntax.Error
	if e, ok := err.(*syntax.Error); ok {
		se = e
	}
	if se != nil {
		why = string(se.Code)
		if se.Code == syntax.ErrInvalidPerlOp || se.Code == syntax.ErrInvalidEscape {
			// The ARE features RE2 lacks: lookaround, backreferences.
			why += " (backreferences and lookaround are not supported)"
		}
	}
	return serr.New("invalid regular expression: "+why, "pattern", pat)
}

// find returns the leftmost match at or after byte offset pos, as
// absolute submatch indexes (pairs; -1 for a group that took no part),
// or nil. pos must be a character boundary. The error is the shifted
// form's compile failure (see pgRegexp).
func (r *pgRegexp) find(s string, pos int) ([]int, error) {
	if pos == 0 {
		return r.re.FindStringSubmatchIndex(s), nil
	}
	if pos > len(s) {
		return nil, nil
	}
	sh, err := r.shifted()
	if err != nil {
		return nil, err
	}
	_, w := utf8.DecodeLastRuneInString(s[:pos])
	base := pos - w
	m := sh.FindStringSubmatchIndex(s[base:])
	if m == nil {
		return nil, nil
	}
	// Group 1 of the shifted pattern is P's match; P's groups follow.
	out := m[2:]
	for i := range out {
		if out[i] >= 0 {
			out[i] += base
		}
	}
	return out, nil
}

// matches is setup_regexp_matches: every match from byte offset start
// (or the first only, when !global). ignoreDegenerate drops empty
// matches at either end of the text or right after a match, as the
// split functions do. limit > 0 stops after that many matches: the
// callers that read only the N'th (regexp_instr, regexp_substr, a
// regexp_replace of the N'th) pass N, so the search ends there rather
// than running to the end of the text (NP-45).
func (r *pgRegexp) matches(s string, start int, global, ignoreDegenerate bool, limit int) ([][]int, error) {
	var out [][]int
	prevEnd := 0
	for pos := start; pos <= len(s); {
		m, err := r.find(s, pos)
		if err != nil {
			return nil, err
		}
		if m == nil {
			break
		}
		if !ignoreDegenerate || (m[0] < len(s) && m[1] > prevEnd) {
			out = append(out, m)
			prevEnd = m[1]
			if !global || len(out) == limit {
				break
			}
		}
		// The next search starts where this match ended, one character
		// further for an empty match (or it would find it again).
		pos = m[1]
		if m[0] == m[1] {
			if pos >= len(s) {
				break
			}
			_, w := utf8.DecodeRuneInString(s[pos:])
			pos += w
		}
	}
	return out, nil
}

// hasNonGreedy reports whether a pattern has a non-greedy quantifier
// (*? +? ?? {n,m}?), outside bracket expressions and escapes. Without
// one, Postgres matches the RE leftmost-longest.
func hasNonGreedy(pat string) bool {
	inBracket := false
	prevQuant := false
	for i := 0; i < len(pat); i++ {
		c := pat[i]
		switch {
		case c == '\\':
			i++ // the escaped character is a literal (or a class)
			prevQuant = false
			continue
		case inBracket:
			if c == ']' {
				inBracket = false
			}
			continue
		case c == '[':
			inBracket = true
			// A ']' right after '[' or '[^' is a member, not the end.
			if i+1 < len(pat) && pat[i+1] == '^' {
				i++
			}
			if i+1 < len(pat) && pat[i+1] == ']' {
				i++
			}
			prevQuant = false
			continue
		case c == '?' && prevQuant:
			return true
		}
		prevQuant = c == '*' || c == '+' || c == '?' || c == '}'
		if c == '(' && i+1 < len(pat) && pat[i+1] == '?' {
			// (?:, (?i) — the '?' opens a group, it is no quantifier.
			i++
			prevQuant = false
		}
	}
	return false
}

// stripExpanded applies the x flag: white space and everything from #
// to the end of the line are dropped, except inside a bracket
// expression or after a backslash, as Postgres's expanded syntax reads.
func stripExpanded(pat string) string {
	var b strings.Builder
	inBracket := false
	for i := 0; i < len(pat); {
		r, w := utf8.DecodeRuneInString(pat[i:])
		switch {
		case r == '\\' && i+w < len(pat):
			_, w2 := utf8.DecodeRuneInString(pat[i+w:])
			b.WriteString(pat[i : i+w+w2])
			i += w + w2
			continue
		case inBracket:
			if r == ']' {
				inBracket = false
			}
		case r == '[':
			inBracket = true
			b.WriteRune(r)
			i += w
			// A leading ']' (or '^]') is a member of the set.
			if i < len(pat) && pat[i] == '^' {
				b.WriteByte('^')
				i++
			}
			if i < len(pat) && pat[i] == ']' {
				b.WriteByte(']')
				i++
			}
			continue
		case unicode.IsSpace(r):
			i += w
			continue
		case r == '#':
			for i < len(pat) && pat[i] != '\n' {
				i++
			}
			continue
		}
		b.WriteString(pat[i : i+w])
		i += w
	}
	return b.String()
}

// pgRepl is a regexp_replace replacement string parsed once per call:
// \1..\9 are capture groups (empty when absent or unmatched), \& is the
// whole match, \\ a backslash, and any other backslash is kept with the
// character after it, as is a backslash that ends the string. So
//
//	'<\1>\\x\q'  parses to  [lit "<"] [ref 1] [lit ">\x\q"]
//
// Parsing once, rather than reading the string at every match, turns a
// match's expansion into a few WriteString calls, and lets the output's
// size be summed before any of it is written (N-156). The byte-at-a-time
// expander it replaced wrote 268M bytes one call each before
// TestNP16StringBombs's 10 KB replacement over 100,000 matches reached
// the size cap; under -race that alone took 9-20 s.
type pgRepl []replPiece

// replPiece is literal text (ref < 0) or a reference: 0 for the whole
// match, 1..9 for a capture group.
type replPiece struct {
	lit string
	ref int
}

// parsePGRepl splits repl into pieces, merging adjacent literal text.
func parsePGRepl(repl string) pgRepl {
	var p pgRepl
	var lit strings.Builder
	flush := func() {
		if lit.Len() > 0 {
			p = append(p, replPiece{lit: lit.String(), ref: -1})
			lit.Reset()
		}
	}
	for i := 0; i < len(repl); i++ {
		// Copy the run up to the next backslash in one call.
		j := strings.IndexByte(repl[i:], '\\')
		if j < 0 {
			lit.WriteString(repl[i:])
			break
		}
		lit.WriteString(repl[i : i+j])
		i += j
		if i+1 == len(repl) { // a trailing backslash is kept
			lit.WriteByte('\\')
			break
		}
		i++
		switch d := repl[i]; {
		case d == '&':
			flush()
			p = append(p, replPiece{ref: 0})
		case d == '\\':
			lit.WriteByte('\\')
		case d >= '1' && d <= '9':
			flush()
			p = append(p, replPiece{ref: int(d - '0')})
		default:
			lit.WriteByte('\\')
			lit.WriteByte(d)
		}
	}
	flush()
	return p
}

// text is the piece's text for match m of s: the literal, or the slice
// of s the reference names. A group the pattern lacks (m too short) or
// that did not take part in the match is empty. Slicing s allocates
// nothing, so sizing a match costs what expanding it would, minus the
// copy.
func (r replPiece) text(s string, m []int) string {
	if r.ref < 0 {
		return r.lit
	}
	if g := r.ref; 2*g+1 < len(m) && m[2*g] >= 0 {
		return s[m[2*g]:m[2*g+1]]
	}
	return ""
}

// size is the number of bytes expand writes for match m of s.
func (r pgRepl) size(s string, m []int) int {
	n := 0
	for _, p := range r {
		n += len(p.text(s, m))
	}
	return n
}

// expand appends the replacement for match m of s.
func (r pgRepl) expand(b *strings.Builder, s string, m []int) {
	for _, p := range r {
		b.WriteString(p.text(s, m))
	}
}

// runeOffset converts a 1-based character position to a byte offset,
// len(s) for a position just past the end, and -1 past that.
func runeOffset(s string, pos int64) int {
	off := 0
	for n := int64(1); n < pos; n++ {
		if off >= len(s) {
			return -1
		}
		_, w := utf8.DecodeRuneInString(s[off:])
		off += w
	}
	return off
}

// charPos is the 1-based character position of byte offset off.
func charPos(s string, off int) int64 { return int64(utf8.RuneCountInString(s[:off])) + 1 }

// badParam is Postgres's refusal of an out-of-range integer argument
// (22023): invalid value for parameter "start": 0.
func badParam(name string, v int64) error {
	return serr.New(`invalid value for parameter "` + name + `": ` + strconv.FormatInt(v, 10))
}

// regexpTyp types a regexp function's call: text at every position but
// those in ints, which are integers (an untyped literal there is read
// as one, so evaluation sees an int64), returning ret.
func regexpTyp(ret bytdb.ColType, ints ...int) func(f *funcCall) (bytdb.ColType, error) {
	return func(f *funcCall) (bytdb.ColType, error) {
		for i, t := range f.types {
			if !intPos(i, ints) {
				if !textOrUnknown(t) {
					return "", noFunc(f.name, f.types)
				}
				continue
			}
			switch t {
			case bytdb.TInt:
			case tyUnknown, tyNull:
				// A NULL is cast too, so the result description, which
				// re-types the call from its arguments, sees an integer.
				f.castArg(i, "integer")
			default:
				return "", noFunc(f.name, f.types)
			}
		}
		return ret, nil
	}
}

func intPos(i int, ints []int) bool {
	for _, j := range ints {
		if i == j {
			return true
		}
	}
	return false
}

// regexpReplaceTyp types regexp_replace's two families: (s, p, r [,
// flags]) and (s, p, r, start [, N [, flags]]). A fourth argument that
// is an integer is the start; anything else is the flags, which is how
// Postgres resolves an untyped literal there (text is preferred).
func regexpReplaceTyp(f *funcCall) (bytdb.ColType, error) {
	ints := []int{}
	if len(f.types) >= 5 || (len(f.types) == 4 && f.types[3] == bytdb.TInt) {
		ints = []int{3, 4}
	}
	return regexpTyp(bytdb.TString, ints...)(f)
}

// optInt and optText read a call's optional trailing arguments: the
// integer at index i (def when absent) and the text at index i (""
// when absent).
func optInt(a []any, i int, def int64) int64 {
	if i < len(a) {
		if n, ok := a[i].(int64); ok {
			return n
		}
	}
	return def
}

func optText(a []any, i int) string {
	if i < len(a) {
		if s, ok := a[i].(string); ok {
			return s
		}
	}
	return ""
}

// ciFlags is the citext extension's flags rewrite for its regexp
// functions: 'i' is appended unless the flags already say 'c'.
func ciFlags(flags string) string {
	if strings.ContainsRune(flags, 'c') {
		return flags
	}
	return flags + "i"
}

// registerRegexpFuncs adds the regexp functions to the library.
func registerRegexpFuncs(lib map[string]*scalarFunc) {
	str := func(v any) string {
		if s, ok := v.(string); ok {
			return s
		}
		return ""
	}
	// prepare parses the flags and compiles the pattern for fn.
	prepare := func(fn string, pat, flags string, allowGlobal bool) (*pgRegexp, reFlags, error) {
		f, err := parseREFlags(fn, flags, allowGlobal)
		if err != nil {
			return nil, f, err
		}
		re, err := compilePGRegexp(pat, f)
		return re, f, err
	}

	like := func(a []any) (any, error) {
		re, _, err := prepare("regexp_like", str(a[1]), optText(a, 2), false)
		if err != nil {
			return nil, err
		}
		m, err := re.find(str(a[0]), 0)
		return m != nil, err
	}

	// match is regexp_match: the first match's groups, or the whole
	// match when the pattern has none; NULL without a match.
	match := func(a []any, flags string) (any, error) {
		re, _, err := prepare("regexp_match", str(a[1]), flags, false)
		if err != nil {
			return nil, err
		}
		s := str(a[0])
		m, err := re.find(s, 0)
		if m == nil || err != nil {
			return nil, err
		}
		if re.groups == 0 {
			return bytdb.FormatTextArray([]any{s[m[0]:m[1]]}), nil
		}
		elems := make([]any, re.groups)
		for g := 1; g <= re.groups; g++ {
			if m[2*g] >= 0 {
				elems[g-1] = s[m[2*g]:m[2*g+1]]
			}
		}
		return bytdb.FormatTextArray(elems), nil
	}

	// splitParts is the split functions' shared loop, fn naming the
	// caller in a flag error: the pieces between the non-degenerate
	// matches, so an empty string splits to one empty piece.
	splitParts := func(fn string, a []any, flags string) ([]any, error) {
		re, _, err := prepare(fn, str(a[1]), flags, false)
		if err != nil {
			return nil, err
		}
		s := str(a[0])
		var elems []any
		last := 0
		all, err := re.matches(s, 0, true, true, 0)
		if err != nil {
			return nil, err
		}
		for _, m := range all {
			elems = append(elems, s[last:m[0]])
			last = m[1]
		}
		elems = append(elems, s[last:])
		return elems, nil
	}
	split := func(a []any, flags string) (any, error) {
		elems, err := splitParts("regexp_split_to_array", a, flags)
		if err != nil {
			return nil, err
		}
		return bytdb.FormatTextArray(elems), nil
	}
	splitTable := func(a []any, flags string) (srfIter, error) {
		elems, err := splitParts("regexp_split_to_table", a, flags)
		if err != nil {
			return nil, err
		}
		return sliceIter(elems), nil
	}

	// matchesSet is regexp_matches (N-077): one text[] row per match,
	// every match under 'g' and the first otherwise, so no match is no
	// rows (where regexp_match returns NULL). A row holds the match's
	// groups, an unmatched group as NULL, or the whole match when the
	// pattern has none. The match loop is setup_regexp_matches', with
	// empty matches kept: 'baaac' ~ 'a*' 'g' is four rows.
	matchesSet := func(a []any, flags string) (srfIter, error) {
		re, f, err := prepare("regexp_matches", str(a[1]), flags, true)
		if err != nil {
			return nil, err
		}
		s := str(a[0])
		var rows []any
		all, err := re.matches(s, 0, f.global, false, 0)
		if err != nil {
			return nil, err
		}
		for _, m := range all {
			if re.groups == 0 {
				rows = append(rows, bytdb.FormatTextArray([]any{s[m[0]:m[1]]}))
				continue
			}
			elems := make([]any, re.groups)
			for g := 1; g <= re.groups; g++ {
				if m[2*g] >= 0 {
					elems[g-1] = s[m[2*g]:m[2*g+1]]
				}
			}
			rows = append(rows, bytdb.FormatTextArray(elems))
		}
		return sliceIter(rows), nil
	}

	// replace is regexp_replace in both forms. Without N, the first
	// match is replaced, or every one under 'g'; N > 0 replaces only the
	// N'th match from start, N = 0 every one from start.
	replace := func(a []any, flags string) (any, error) {
		start, n := int64(1), int64(-1)
		if len(a) >= 4 {
			if v, ok := a[3].(int64); ok {
				start = v
				flags = optText(a, 5)
				n = optInt(a, 4, -1)
			}
		}
		re, f, err := prepare("regexp_replace", str(a[1]), flags, true)
		if err != nil {
			return nil, err
		}
		if start <= 0 {
			return nil, badParam("start", start)
		}
		if len(a) >= 5 && n < 0 {
			return nil, badParam("n", n)
		}
		if n < 0 { // N absent: the 'g' flag decides
			n = 1
			if f.global {
				n = 0
			}
		}
		s, repl := str(a[0]), parsePGRepl(str(a[2]))
		off := runeOffset(s, start)
		if off < 0 {
			return s, nil
		}
		// Only the N'th match is replaced when N > 0, so the search
		// stops there; N = 0 replaces them all.
		all, err := re.matches(s, off, true, false, int(n))
		if err != nil {
			return nil, err
		}
		// replaced yields the matches that get replaced: the N'th
		// alone, or all of them.
		replaced := all
		if n > 0 {
			replaced = nil
			if int64(len(all)) >= n {
				replaced = all[n-1 : n]
			}
		}
		// Size the output before writing any of it. Every match
		// appends the replacement, so a short pattern over a long input
		// multiplies it (NP-16): refuse once the text written up to a
		// match's end passes the cap, as the check made while building
		// did, but without building it (N-156). The walk stops at the
		// first match past the cap, so a refusal costs no more than the
		// matches that led up to it.
		written, last := 0, 0
		for _, m := range replaced {
			written += m[0] - last + repl.size(s, m)
			last = m[1]
			if written > maxStringBytes {
				return nil, errStringTooLarge()
			}
		}
		var b strings.Builder
		b.Grow(written + len(s) - last)
		last = 0
		for _, m := range replaced {
			b.WriteString(s[last:m[0]])
			repl.expand(&b, s, m)
			last = m[1]
		}
		b.WriteString(s[last:])
		return b.String(), nil
	}

	// fromStart returns the matches of a[1] in a[0] from the start
	// argument at startIdx, with the flags at flagsIdx, for
	// regexp_count, regexp_instr and regexp_substr: all of them, or the
	// first limit when limit > 0 (the N'th is all instr and substr read).
	fromStart := func(fn string, a []any, startIdx, flagsIdx int, limit int64) ([][]int, *pgRegexp, string, error) {
		start := optInt(a, startIdx, 1)
		if start <= 0 {
			return nil, nil, "", badParam("start", start)
		}
		re, _, err := prepare(fn, str(a[1]), optText(a, flagsIdx), false)
		if err != nil {
			return nil, nil, "", err
		}
		s := str(a[0])
		off := runeOffset(s, start)
		if off < 0 {
			return nil, re, s, nil
		}
		all, err := re.matches(s, off, true, false, int(limit))
		return all, re, s, err
	}

	// group is the [start, end) of the subexpr'th group of m (0: the
	// whole match), ok false when absent or unmatched.
	group := func(re *pgRegexp, m []int, sub int64) (int, int, bool) {
		if sub > int64(re.groups) || m[2*sub] < 0 {
			return 0, 0, false
		}
		return m[2*sub], m[2*sub+1], true
	}

	lib["regexp_like"] = &scalarFunc{min: 2, max: 3, typ: regexpTyp(bytdb.TBool), eval: like}
	lib["regexp_match"] = &scalarFunc{min: 2, max: 3, typ: regexpTyp(bytdb.TTextArray), eval: func(a []any) (any, error) {
		return match(a, optText(a, 2))
	}}
	lib["regexp_split_to_array"] = &scalarFunc{min: 2, max: 3, typ: regexpTyp(bytdb.TTextArray), eval: func(a []any) (any, error) {
		return split(a, optText(a, 2))
	}}
	lib["regexp_replace"] = &scalarFunc{min: 3, max: 6, typ: regexpReplaceTyp, eval: func(a []any) (any, error) {
		return replace(a, optText(a, 3))
	}}
	// The set-returning members (N-077, srf.go).
	lib["regexp_matches"] = &scalarFunc{min: 2, max: 3, typ: regexpTyp(bytdb.TTextArray), set: func(a []any) (srfIter, error) {
		return matchesSet(a, optText(a, 2))
	}}
	lib["regexp_split_to_table"] = &scalarFunc{min: 2, max: 3, typ: regexpTyp(bytdb.TString), set: func(a []any) (srfIter, error) {
		return splitTable(a, optText(a, 2))
	}}
	lib["regexp_count"] = &scalarFunc{min: 2, max: 4, typ: regexpTyp(bytdb.TInt, 2), eval: func(a []any) (any, error) {
		all, _, _, err := fromStart("regexp_count", a, 2, 3, 0)
		if err != nil {
			return nil, err
		}
		return int64(len(all)), nil
	}}
	// regexp_instr(s, p [, start [, N [, endoption [, flags [, subexpr]]]]])
	lib["regexp_instr"] = &scalarFunc{min: 2, max: 7, typ: regexpTyp(bytdb.TInt, 2, 3, 4, 6), eval: func(a []any) (any, error) {
		n, end, sub := optInt(a, 3, 1), optInt(a, 4, 0), optInt(a, 6, 0)
		switch {
		case n <= 0:
			return nil, badParam("n", n)
		case end != 0 && end != 1:
			return nil, badParam("endoption", end)
		case sub < 0:
			return nil, badParam("subexpr", sub)
		}
		all, re, s, err := fromStart("regexp_instr", a, 2, 5, n)
		if err != nil || n > int64(len(all)) {
			return int64(0), err
		}
		so, eo, ok := group(re, all[n-1], sub)
		if !ok {
			return int64(0), nil
		}
		if end == 1 {
			return charPos(s, eo), nil
		}
		return charPos(s, so), nil
	}}
	// regexp_substr(s, p [, start [, N [, flags [, subexpr]]]])
	lib["regexp_substr"] = &scalarFunc{min: 2, max: 6, typ: regexpTyp(bytdb.TString, 2, 3, 5), eval: func(a []any) (any, error) {
		n, sub := optInt(a, 3, 1), optInt(a, 5, 0)
		switch {
		case n <= 0:
			return nil, badParam("n", n)
		case sub < 0:
			return nil, badParam("subexpr", sub)
		}
		all, re, s, err := fromStart("regexp_substr", a, 2, 4, n)
		if err != nil || n > int64(len(all)) {
			return nil, err
		}
		so, eo, ok := group(re, all[n-1], sub)
		if !ok {
			return nil, nil
		}
		return s[so:eo], nil
	}}

	// The citext extension's versions (typer.citextCall routes a call
	// here when its string or pattern is citext): the text function
	// with 'i' added to the flags unless they say 'c', as the
	// extension's SQL definitions do.
	lib["regexp_match"+ciSuffix] = &scalarFunc{min: 2, max: 3, ret: bytdb.TTextArray, eval: func(a []any) (any, error) {
		return match(a, ciFlags(optText(a, 2)))
	}}
	lib["regexp_split_to_array"+ciSuffix] = &scalarFunc{min: 2, max: 3, ret: bytdb.TTextArray, eval: func(a []any) (any, error) {
		return split(a, ciFlags(optText(a, 2)))
	}}
	lib["regexp_matches"+ciSuffix] = &scalarFunc{min: 2, max: 3, ret: bytdb.TTextArray, set: func(a []any) (srfIter, error) {
		return matchesSet(a, ciFlags(optText(a, 2)))
	}}
	lib["regexp_split_to_table"+ciSuffix] = &scalarFunc{min: 2, max: 3, ret: bytdb.TString, set: func(a []any) (srfIter, error) {
		return splitTable(a, ciFlags(optText(a, 2)))
	}}
	lib["regexp_replace"+ciSuffix] = &scalarFunc{min: 3, max: 4, ret: bytdb.TString, eval: func(a []any) (any, error) {
		return replace(a, ciFlags(optText(a, 3)))
	}}
}
