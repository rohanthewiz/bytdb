package bytdb

// jsonb_out.go: Postgres's text form of a jsonb document (N-098).
//
// A jsonb value is stored as CanonJSONB's text: compact, object keys
// sorted lexically, each number spelled as it was written. Equality,
// unique indexes, DISTINCT and GROUP BY compare that text with its
// numbers in one spelling per value (JSONB.Key, N-099), so it stays
// as it is. What a client sees is a separate matter. Postgres's
// jsonb_out (JsonbToCString) prints the same document differently:
//
//	stored here     {"a":2,"bb":1,"c":[1e3,-0,"x\u2028y"]}
//	Postgres prints {"a": 2, "c": [1000, 0, "x y"], "bb": 1}
//
//	- a space after every ':' and ',' between members and elements;
//	- object keys by byte length, then bytewise (jsonb's own key order,
//	  lengthCompareJsonbStringValue), not lexically;
//	- numbers as numeric_out prints them: 1e3 is 1000, -0 is 0, 1.50
//	  stays 1.50 (numeric keeps the written scale);
//	- strings escaped by escape_json: only '"', '\\' and the control
//	  characters below 0x20, with \b \f \n \r \t named and the rest as
//	  lowercase \u00xx. Everything else, U+2028 and U+2029 included
//	  (which Go's encoder escapes), goes out raw.
//
// AppendJSONB produces that form at each place text leaves the engine:
// the wire (text and binary formats), jsonb::text and every cast or
// assignment to text that goes through it, ->> and #>> of a container,
// the database/sql driver, and integrity-violation DETAIL. Rendering
// only on output keeps the stored rows unchanged, so nothing persisted
// needed migrating for it. The cost is one scan of the document per
// output. Go callers of Engine query APIs still receive the stored
// compact text (as a JSONB) and can call FormatJSONB.
//
// The renderer is a single-pass scanner over the text rather than a
// decode into map[string]any and a re-encode. Output is a hot path: a
// result set streams every row's document through it, and the decode
// would allocate a map per object and a boxed value per member. The
// scanner writes into the caller's buffer and allocates only for a
// string with an escape in it, for a number written with an exponent
// (decimal.Parse), and when dst must grow.

import (
	"slices"
	"strconv"
	"strings"
	"unicode/utf16"
	"unicode/utf8"

	"github.com/rohanthewiz/bytdb/decimal"
)

// jsonbOutMaxDepth bounds the renderer's recursion. A stored document
// went through encoding/json, whose decoder already refuses nesting
// past 10000. The bound matters only for text that did not, which
// AppendJSONB, being exported, may be handed.
const jsonbOutMaxDepth = 10000

// jsonbOutMaxExp is the largest exponent magnitude a number is expanded
// to numeric form for. Postgres prints 1e5000 as a 1 followed by 5000
// zeros, because jsonb stores the numeric itself. Here the stored text
// is the 6-byte source, so expanding it on output would let a small
// stored row grow by a factor of almost a thousand each time it is read.
// Past this bound the number prints as written. That differs from
// Postgres, but only for numbers no real document holds.
const jsonbOutMaxExp = 1000

// FormatJSONB returns Postgres's output text for the jsonb document doc
// (see AppendJSONB).
func FormatJSONB(doc string) string {
	// The output is at least as long as the input, plus a space for
	// every separator; a quarter more is a cheap guess that usually
	// avoids a regrowth.
	return string(AppendJSONB(make([]byte, 0, len(doc)+len(doc)/4+2), doc))
}

// AppendJSONB appends Postgres's output text for the jsonb document doc
// to dst. doc is normally CanonJSONB's text, but any single JSON value
// renders, with surrounding whitespace ignored. Text that is not a JSON
// value is appended unchanged: the function serves output paths, which
// must not fail over a value the write path already validated.
func AppendJSONB(dst []byte, doc string) []byte {
	w := jsonbOut{src: doc, dst: dst, moveBudget: jsonbMoveBudget(len(doc))}
	return w.render()
}

// jsonbMoveBudget is how many bytes the in-place reorders of one
// document may move before the renderer defers the rest (see object).
// An ordinary document moves each reordered object's body once per
// reordered ancestor level, so it moves a small multiple of its own
// size: the multiplier leaves room for three or four levels, which real
// documents rarely exceed, and the floor keeps a small document whose
// numbers expand (1e999 is 5 bytes in, 1000 out) on the in-place path.
// Either path renders the same text; the budget only picks the cheaper.
func jsonbMoveBudget(srcLen int) int { return 4*srcLen + 4096 }

// render renders w.src after whatever w.dst holds and returns the
// result: Postgres's text, or w.src unchanged if it is not one JSON
// value.
func (w *jsonbOut) render() []byte {
	keep := len(w.dst)
	w.skipWS()
	if w.value(0) {
		w.skipWS()
		if w.pos == len(w.src) {
			if len(w.reorders) > 0 {
				w.applyReorders()
			}
			return w.dst
		}
	}
	// w.dst may have been reallocated; its first keep bytes are still
	// the caller's.
	return append(w.dst[:keep], w.src...)
}

// jsonbOut is the renderer's state: src is read from pos onward and the
// output accumulates in dst.
//
// The remaining fields serve object reordering (see object): moveBudget
// is what in-place reorders may still move; once a reorder would
// overdraw it, deferred is set for the rest of the document, and every
// object that finishes out of order from then on is recorded in
// reorders, with its members, sorted, in spans, for applyReorders to
// rearrange in one pass at the end. moved counts the bytes both paths
// have moved, which the tests bound.
type jsonbOut struct {
	src string
	pos int
	dst []byte

	moveBudget int
	deferred   bool
	reorders   []jsonbReorder
	spans      []jsonbSpan
	moved      int
}

// jsonbSpan is a deferred member's `"key": value` text, dst[start:end].
// It is jsonbMember without the key, which only the sort needed: a
// document deep enough to defer records a span per member, and half the
// size is half the growth copying.
type jsonbSpan struct{ start, end int }

// jsonbReorder is one deferred object: its body is dst[body:end] (just
// past its '{' up to its '}'), and spans[from:to] are its members in
// jsonb key order, each at its source-order place in dst.
type jsonbReorder struct {
	body, end int
	from, to  int
}

// jsonbMember records one rendered object member: its decoded key (the
// sort key) and where its `"key": value` text sits in dst.
type jsonbMember struct {
	key        string
	start, end int
}

// jsonbKeyCmp is jsonb's key order: shorter keys first, equal lengths
// bytewise. Lengths are of the decoded key in bytes, not characters,
// so "é" (2 bytes) sorts after "z" and with "ab".
func jsonbKeyCmp(a, b string) int {
	if len(a) != len(b) {
		if len(a) < len(b) {
			return -1
		}
		return 1
	}
	return strings.Compare(a, b)
}

func (w *jsonbOut) skipWS() {
	for w.pos < len(w.src) {
		switch w.src[w.pos] {
		case ' ', '\t', '\n', '\r':
			w.pos++
		default:
			return
		}
	}
}

// value renders the JSON value starting at pos (whitespace already
// skipped) and reports whether it was well formed.
func (w *jsonbOut) value(depth int) bool {
	if w.pos >= len(w.src) || depth > jsonbOutMaxDepth {
		return false
	}
	switch c := w.src[w.pos]; {
	case c == '{':
		return w.object(depth)
	case c == '[':
		return w.array(depth)
	case c == '"':
		_, ok := w.str()
		return ok
	case c == '-' || (c >= '0' && c <= '9'):
		return w.number()
	case c == 't':
		return w.literal("true")
	case c == 'f':
		return w.literal("false")
	case c == 'n':
		return w.literal("null")
	}
	return false
}

func (w *jsonbOut) literal(word string) bool {
	if !strings.HasPrefix(w.src[w.pos:], word) {
		return false
	}
	w.pos += len(word)
	w.dst = append(w.dst, word...)
	return true
}

// array renders [a, b, c]: elements keep their order, separated by ", ".
func (w *jsonbOut) array(depth int) bool {
	w.pos++ // '['
	w.dst = append(w.dst, '[')
	w.skipWS()
	if w.pos < len(w.src) && w.src[w.pos] == ']' {
		w.pos++
		w.dst = append(w.dst, ']')
		return true
	}
	for {
		w.skipWS()
		if !w.value(depth + 1) {
			return false
		}
		w.skipWS()
		if w.pos >= len(w.src) {
			return false
		}
		switch w.src[w.pos] {
		case ',':
			w.pos++
			w.dst = append(w.dst, ',', ' ')
		case ']':
			w.pos++
			w.dst = append(w.dst, ']')
			return true
		default:
			return false
		}
	}
}

// object renders {"k": v, ...} with the members in jsonb key order.
//
// Members are rendered in source order straight into dst, each one's
// span recorded. If the keys turn out to be in jsonb order already, as
// with keys of equal length or keys that happen to be shortest-first,
// the output is finished. Otherwise the spans are sorted and the
// object's body is rebuilt in place from a copy placed just past it:
//
//	        body                end
//	dst  … { "bb": 1, "a": 2 ┃ "bb": 1, "a": 2      copy body past end
//	dst  … { "a": 2, "bb": 1 ┃ (spare capacity)     rewrite [body,end)
//	                                                from the copy
//
// The sorted body has the same length as the original (same members,
// same number of ", " separators), so the rewrite stays inside
// [body, end) and never reaches the copy it reads from, and dst's
// length ends at end again. Using dst's spare capacity instead of a
// separate buffer keeps reordering allocation-free once the caller's
// buffer has grown, as a wire row buffer reused across rows has.
//
// Nested objects are finished (and reordered if need be) before their
// parent's member closes, so each level moves its own rendered body,
// which holds every reordered level below it. A document of D nested
// out-of-order objects therefore moved its innermost bytes D times:
// O(N·D), which for the deepest document encoding/json accepts (10000
// levels, about 130 KB) was 1.3 GB of copying and 36 ms for one value
// (NP-41). The move budget caps that. Once a reorder would overdraw it,
// the renderer stops moving bytes and, from then on, records each
// out-of-order object (its body and its sorted members) for
// applyReorders, which rearranges every recorded object in one pass at
// the end, each byte moved once. Ordinary documents never reach the
// budget and keep the in-place path, which needs no bookkeeping.
//
// Switching paths part-way is sound because objects finish innermost
// first and the switch is one-way: an object reordered in place holds
// no recorded object (everything inside it finished before it, hence
// before the switch), so its bytes are final, and a recorded parent
// just carries them along inside one of its members. Reordering never
// changes a body's length, so the offsets recorded stay valid.
//
// Duplicate keys are kept, in source order. CanonJSONB has already
// dropped all but the last, as Postgres does, so a stored document has
// none.
func (w *jsonbOut) object(depth int) bool {
	w.pos++ // '{'
	w.dst = append(w.dst, '{')
	body := len(w.dst)
	w.skipWS()
	if w.pos < len(w.src) && w.src[w.pos] == '}' {
		w.pos++
		w.dst = append(w.dst, '}')
		return true
	}
	// Most objects have a handful of members; the array keeps their
	// spans off the heap.
	var buf [8]jsonbMember
	members := buf[:0]
	inOrder := true
	for {
		w.skipWS()
		if w.pos >= len(w.src) || w.src[w.pos] != '"' {
			return false
		}
		start := len(w.dst)
		key, ok := w.str()
		if !ok {
			return false
		}
		w.skipWS()
		if w.pos >= len(w.src) || w.src[w.pos] != ':' {
			return false
		}
		w.pos++
		w.dst = append(w.dst, ':', ' ')
		w.skipWS()
		if !w.value(depth + 1) {
			return false
		}
		if n := len(members); n > 0 && jsonbKeyCmp(members[n-1].key, key) > 0 {
			inOrder = false
		}
		members = append(members, jsonbMember{key: key, start: start, end: len(w.dst)})
		w.skipWS()
		if w.pos >= len(w.src) {
			return false
		}
		if w.src[w.pos] == '}' {
			w.pos++
			break
		}
		if w.src[w.pos] != ',' {
			return false
		}
		w.pos++
		w.dst = append(w.dst, ',', ' ')
	}
	if !inOrder {
		// Stable, so duplicate keys (non-canonical input only) keep
		// their source order.
		slices.SortStableFunc(members, func(a, b jsonbMember) int { return jsonbKeyCmp(a.key, b.key) })
		end := len(w.dst)
		if !w.deferred && end-body > w.moveBudget {
			w.deferred = true
		}
		if w.deferred {
			from := len(w.spans)
			for _, m := range members {
				w.spans = append(w.spans, jsonbSpan{m.start, m.end})
			}
			w.reorders = append(w.reorders, jsonbReorder{body: body, end: end, from: from, to: len(w.spans)})
		} else {
			w.moveBudget -= end - body
			w.moved += end - body
			w.dst = append(w.dst, w.dst[body:end]...)
			// Taken after the append, which may have moved the buffer.
			// out shares copyOf's backing array, and its capacity covers
			// the copy, so its appends below write in place and never
			// reallocate.
			copyOf := w.dst[end:]
			out := w.dst[:body]
			for i, m := range members {
				if i > 0 {
					out = append(out, ',', ' ')
				}
				out = append(out, copyOf[m.start-body:m.end-body]...)
			}
			w.dst = out // len(out) == end
		}
	}
	w.dst = append(w.dst, '}')
	return true
}

// applyReorders rearranges every object object() deferred, once the
// whole document is rendered in dst with those objects' members still
// in source order.
//
// The recorded objects nest (any two are disjoint or one holds the
// other), and each is rearranged by emitting its members in key order,
// where emitting a member copies its bytes and, recursively, applies
// any recorded object inside it:
//
//	dst   ... {"aa": {"aa": 1, "b": 2}, "b": 3} ...   source order
//	           ^------- outer body ----------^        both recorded
//	                  ^--inner body-^
//	emit outer: member "b"  -> "b": 3
//	            member "aa" -> "aa": , then emit inner: "b": 2, "aa": 1
//	dst   ... {"b": 3, "aa": {"b": 2, "aa": 1}} ...
//
// Only an outermost recorded object is copied aside (past dst's end,
// the trick object() uses) and rewritten in place from the copy; the
// ones inside it are rearranged while it is, so every byte moves once
// and the pass is O(N + R log R) for R recorded objects. The objects
// are sorted by position so emitRange can find the next one inside a
// span by binary search.
//
// The recursion (emitRange → emitMembers → emitRange) is as deep as the
// recorded objects nest, which value's depth bound caps, as it caps the
// renderer's own recursion.
func (w *jsonbOut) applyReorders() {
	slices.SortFunc(w.reorders, func(a, b jsonbReorder) int { return a.body - b.body })
	end := len(w.dst)
	for i := 0; i < len(w.reorders); {
		r := w.reorders[i]
		w.moved += r.end - r.body
		w.dst = append(w.dst[:end], w.dst[r.body:r.end]...)
		// As in object: taken after the append; out's appends stay
		// inside [r.body, r.end) and never reach the copy.
		cp := w.dst[end:]
		out := w.emitMembers(w.dst[:r.body], cp, r.body, r)
		w.dst = out[:end] // len(out) == r.end; the bytes past it are untouched
		// The next outermost object starts past this one's end.
		i = w.reorderAfter(r.end)
	}
}

// emitMembers appends recorded object r's members in key order, with
// ", " between them, reading dst's source-order bytes from cp, which
// holds them from offset base on.
func (w *jsonbOut) emitMembers(out, cp []byte, base int, r jsonbReorder) []byte {
	for j, m := range w.spans[r.from:r.to] {
		if j > 0 {
			out = append(out, ',', ' ')
		}
		out = w.emitRange(out, cp, base, m.start, m.end)
	}
	return out
}

// emitRange appends the bytes at offsets [lo, hi) (read from cp, which
// holds offset base at its index 0) with every recorded object inside
// them rearranged.
func (w *jsonbOut) emitRange(out, cp []byte, base, lo, hi int) []byte {
	for {
		i := w.reorderAfter(lo)
		if i == len(w.reorders) || w.reorders[i].body >= hi {
			return append(out, cp[lo-base:hi-base]...)
		}
		// The first recorded object past lo is outermost within
		// [lo, hi): one holding it would start earlier, inside the
		// range (and be found first) or before lo (and so hold the whole
		// range, which is a member span of it or of an object around
		// it, never one of its own members' parts).
		r := w.reorders[i]
		out = append(out, cp[lo-base:r.body-base]...)
		out = w.emitMembers(out, cp, base, r)
		lo = r.end
	}
}

// reorderAfter returns the index of the first recorded object whose
// body starts past off (reorders is sorted by body). Strictly past: an
// object's first member starts at the object's own body offset, so an
// "at or past" search from a member's start would find the object
// itself and recurse forever. Nothing else can start where emitRange
// starts looking: a member's key comes before any object inside it, and
// a '}' (an object's end) before any object after it.
func (w *jsonbOut) reorderAfter(off int) int {
	i, _ := slices.BinarySearchFunc(w.reorders, off+1, func(r jsonbReorder, t int) int { return r.body - t })
	return i
}

// str renders the string starting at pos (on its opening quote) with
// escape_json's escaping, and returns its decoded content, which an
// object uses as the member's sort key.
//
// The common string has no backslash and nothing that needs escaping.
// It is copied as is, and its decoded content is a substring of src,
// so no allocation is needed. A string with an escape is decoded into a
// new buffer and re-escaped from that. The decode undoes Go's escapes
// (\u2028, \u003c and the like, which Postgres prints raw) as well as
// any JSON escape a non-canonical input may hold.
func (w *jsonbOut) str() (string, bool) {
	w.pos++ // opening quote
	start := w.pos
	for w.pos < len(w.src) {
		c := w.src[w.pos]
		if c == '"' {
			s := w.src[start:w.pos]
			w.pos++
			w.dst = append(w.dst, '"')
			w.dst = append(w.dst, s...)
			w.dst = append(w.dst, '"')
			return s, true
		}
		if c == '\\' || c < 0x20 {
			break
		}
		w.pos++
	}
	// Slow path: decode the whole string, starting with the clean run
	// already scanned.
	dec := []byte(w.src[start:w.pos])
	for {
		if w.pos >= len(w.src) {
			return "", false
		}
		c := w.src[w.pos]
		switch {
		case c == '"':
			w.pos++
			w.dst = appendJSONBString(w.dst, dec)
			return string(dec), true
		case c < 0x20:
			return "", false // a raw control character is not JSON
		case c != '\\':
			dec = append(dec, c)
			w.pos++
			continue
		}
		// An escape.
		if w.pos+1 >= len(w.src) {
			return "", false
		}
		e := w.src[w.pos+1]
		w.pos += 2
		switch e {
		case '"', '\\', '/':
			dec = append(dec, e)
		case 'b':
			dec = append(dec, '\b')
		case 'f':
			dec = append(dec, '\f')
		case 'n':
			dec = append(dec, '\n')
		case 'r':
			dec = append(dec, '\r')
		case 't':
			dec = append(dec, '\t')
		case 'u':
			r, ok := w.hex4()
			if !ok {
				return "", false
			}
			// A high surrogate followed by an escaped low one is one
			// character; a surrogate on its own becomes U+FFFD, as
			// encoding/json decodes it (so the stored text never has
			// one: CanonJSONB already substituted it).
			if utf16.IsSurrogate(r) {
				if strings.HasPrefix(w.src[w.pos:], `\u`) {
					save := w.pos
					w.pos += 2
					if r2, ok := w.hex4(); ok {
						if c := utf16.DecodeRune(r, r2); c != utf8.RuneError {
							dec = utf8.AppendRune(dec, c)
							continue
						}
					}
					w.pos = save
				}
				r = utf8.RuneError
			}
			dec = utf8.AppendRune(dec, r)
		default:
			return "", false
		}
	}
}

// hex4 reads the four hex digits of a \u escape at pos.
func (w *jsonbOut) hex4() (rune, bool) {
	if w.pos+4 > len(w.src) {
		return 0, false
	}
	var r rune
	for _, c := range []byte(w.src[w.pos : w.pos+4]) {
		switch {
		case c >= '0' && c <= '9':
			r = r<<4 | rune(c-'0')
		case c >= 'a' && c <= 'f':
			r = r<<4 | rune(c-'a'+10)
		case c >= 'A' && c <= 'F':
			r = r<<4 | rune(c-'A'+10)
		default:
			return 0, false
		}
	}
	w.pos += 4
	return r, true
}

// appendJSONBString appends s quoted and escaped as Postgres's
// escape_json does.
func appendJSONBString(dst []byte, s []byte) []byte {
	const hexDigits = "0123456789abcdef"
	dst = append(dst, '"')
	for _, c := range s {
		switch c {
		case '"':
			dst = append(dst, '\\', '"')
		case '\\':
			dst = append(dst, '\\', '\\')
		case '\b':
			dst = append(dst, '\\', 'b')
		case '\f':
			dst = append(dst, '\\', 'f')
		case '\n':
			dst = append(dst, '\\', 'n')
		case '\r':
			dst = append(dst, '\\', 'r')
		case '\t':
			dst = append(dst, '\\', 't')
		default:
			if c < 0x20 {
				dst = append(dst, '\\', 'u', '0', '0', hexDigits[c>>4], hexDigits[c&0xf])
			} else {
				dst = append(dst, c)
			}
		}
	}
	return append(dst, '"')
}

// number renders the JSON number at pos as numeric_out prints it.
//
// JSON's grammar already rules out what numeric would rewrite in a
// plain number (leading zeros, a leading '+', a bare '.'), so a number
// with no exponent prints as written, apart from negative zero: numeric
// has no -0, so "-0.0" prints "0.0". A number with an exponent goes
// through decimal.Parse, which applies numeric_in's scale rule
// (digits after the point less the exponent, floored at 0): 1.50e1 is
// 15.0 and 2E-3 is 0.002.
func (w *jsonbOut) number() bool {
	start := w.pos
	s := w.src
	if s[w.pos] == '-' {
		w.pos++
	}
	// Integer part: 0, or a nonzero digit followed by digits.
	switch {
	case w.pos < len(s) && s[w.pos] == '0':
		w.pos++
	case w.pos < len(s) && s[w.pos] >= '1' && s[w.pos] <= '9':
		w.skipDigits()
	default:
		return false
	}
	allZero := true // every digit so far is 0 (decides negative zero)
	for _, c := range []byte(s[start:w.pos]) {
		if c >= '1' && c <= '9' {
			allZero = false
		}
	}
	if w.pos < len(s) && s[w.pos] == '.' {
		w.pos++
		fracStart := w.pos
		w.skipDigits()
		if w.pos == fracStart {
			return false
		}
		if strings.Trim(s[fracStart:w.pos], "0") != "" {
			allZero = false
		}
	}
	expAt := -1
	if w.pos < len(s) && (s[w.pos] == 'e' || s[w.pos] == 'E') {
		expAt = w.pos
		w.pos++
		if w.pos < len(s) && (s[w.pos] == '+' || s[w.pos] == '-') {
			w.pos++
		}
		digits := w.pos
		w.skipDigits()
		if w.pos == digits {
			return false
		}
	}
	text := s[start:w.pos]
	switch {
	case expAt < 0 && allZero && text[0] == '-':
		w.dst = append(w.dst, text[1:]...)
	case expAt < 0:
		w.dst = append(w.dst, text...)
	default:
		w.dst = appendJSONBExpNumber(w.dst, text, s[expAt+1:w.pos])
	}
	return true
}

func (w *jsonbOut) skipDigits() {
	for w.pos < len(w.src) && w.src[w.pos] >= '0' && w.src[w.pos] <= '9' {
		w.pos++
	}
}

// appendJSONBExpNumber appends a number written with an exponent
// (text; exp is the exponent's own text, sign included) in numeric
// form, or as written when the exponent is past jsonbOutMaxExp or
// numeric cannot hold the value.
func appendJSONBExpNumber(dst []byte, text, exp string) []byte {
	// The magnitude is read from its digits with the sign and leading
	// zeros stripped. More than 9 digits is past any int32 exponent and
	// so past the bound, without risking Atoi's overflow.
	mag := strings.TrimLeft(strings.TrimLeft(exp, "+-"), "0")
	// A zero raised by any exponent is 0 with no digits to expand
	// (0e131073 prints 0, as in Postgres), so the bound does not apply;
	// decimal.Parse returns it without building anything (N-100).
	if !strings.HasPrefix(exp, "-") && strings.Trim(text[:len(text)-len(exp)-1], "-0.") == "" {
		if d, err := decimal.Parse(text); err == nil {
			return d.AppendText(dst)
		}
	}
	if len(mag) > 9 {
		return append(dst, text...)
	}
	if n, _ := strconv.Atoi(mag); n > jsonbOutMaxExp { // "" (all zeros) is 0
		return append(dst, text...)
	}
	d, err := decimal.Parse(text)
	if err != nil {
		return append(dst, text...)
	}
	return d.AppendText(dst)
}
