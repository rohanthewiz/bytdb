package sql

// jsonb_walk.go: the jsonb accessors and predicates over the canonical
// text itself (NP-45). The operators in jsonb_ops.go decode the whole
// document into maps and slices with encoding/json on every call, which
// is every row: doc->>'name' on a 90-byte document cost 31 allocations
// and ~0.9 µs, and jsonb_typeof on a 10 KB one decoded all 10 KB to
// read its first byte.
//
// A JSONB runtime value is canonical text (bytdb.CanonJSONB; every write
// path canonicalizes, and the type's key form relies on it): Go's
// compact encoding with object keys sorted and unique, no whitespace, and
// one escape spelling per string. In that form a value is a span of the
// text, and the span of a member or element is exactly the canonical
// text of that sub-value: what renderJSONB would produce from decoding
// and re-encoding it, since both sides are the same encoder's output. So
// an accessor can find a span and return it, and a predicate can compare
// spans against the decoded right-hand side, without building the
// document.
//
//	{"a":1,"b":{"x":[1,2]},"c":"s"}     doc->'b'  is the span {"x":[1,2]}
//	 ^----^ ^----------------^ ^----^   doc->>'c' is s (the string decoded)
//	 member      member         member
//
// The walkers check the structure they step through (a key's quote and
// colon, the comma or bracket after a value) and report !ok at anything
// else: whitespace, a stray byte, truncation. Every caller then takes
// the decoding path in jsonb_ops.go, so a value that is not canonical
// gets exactly the old answer or error. Only bytdb.JSONB values take the
// walk; a plain string operand (an untyped bound value, say) is not
// known to be canonical and is decoded as before.

import (
	"encoding/json"
	"strconv"
	"strings"

	"github.com/rohanthewiz/bytdb"
)

// jsonbWalk is a test switch: off, every jsonb operator and function
// decodes its document, the reference the walk is compared against.
var jsonbWalk = true

// jsonbStrEnd returns the index just past the JSON string opening at
// s[i] (a quote), or -1 when it does not close. A quote closes the
// string when an even number of backslashes precedes it (each pair is
// one escaped backslash). The quote search is bytes.IndexByte's SIMD
// scan, so a long string costs little per byte.
func jsonbStrEnd(s string, i int) int {
	j := i + 1
	for {
		k := strings.IndexByte(s[j:], '"')
		if k < 0 {
			return -1
		}
		q := j + k
		n := 0
		for p := q - 1; p > i && s[p] == '\\'; p-- {
			n++
		}
		if n%2 == 0 {
			return q + 1
		}
		j = q + 1
	}
}

// jsonbValueEnd returns the index just past the canonical JSON value
// starting at s[i], or -1. A container is skipped by counting brackets
// outside strings: canonical text has no others.
func jsonbValueEnd(s string, i int) int {
	if i >= len(s) {
		return -1
	}
	switch c := s[i]; c {
	case '"':
		return jsonbStrEnd(s, i)
	case '{', '[':
		depth := 0
		for j := i; j < len(s); j++ {
			switch s[j] {
			case '"':
				e := jsonbStrEnd(s, j)
				if e < 0 {
					return -1
				}
				j = e - 1
			case '{', '[':
				depth++
			case '}', ']':
				depth--
				if depth == 0 {
					return j + 1
				}
			}
		}
		return -1
	case 't':
		if strings.HasPrefix(s[i:], "true") {
			return i + 4
		}
	case 'f':
		if strings.HasPrefix(s[i:], "false") {
			return i + 5
		}
	case 'n':
		if strings.HasPrefix(s[i:], "null") {
			return i + 4
		}
	default:
		if c == '-' || ('0' <= c && c <= '9') {
			j := i + 1
			for j < len(s) && jsonbNumByte(s[j]) {
				j++
			}
			return j
		}
	}
	return -1
}

func jsonbNumByte(c byte) bool {
	return ('0' <= c && c <= '9') || c == '.' || c == 'e' || c == 'E' || c == '+' || c == '-'
}

// jsonbUnquote decodes the JSON string q (quotes included). A string
// without a backslash is its own content, a substring of q; one with
// escapes is decoded by encoding/json, as the decoding path would.
func jsonbUnquote(q string) (string, bool) {
	raw := q[1 : len(q)-1]
	if strings.IndexByte(raw, '\\') < 0 {
		return raw, true
	}
	var s string
	if err := json.Unmarshal([]byte(q), &s); err != nil {
		return "", false
	}
	return s, true
}

// jsonbMember finds key in the canonical object obj (obj[0] == '{') and
// returns its value's span. found is false when the object has no such
// key; ok is false when the text is not canonical.
func jsonbMember(obj, key string) (val string, found, ok bool) {
	i := 1
	if i < len(obj) && obj[i] == '}' {
		return "", false, true
	}
	for i < len(obj) {
		if obj[i] != '"' {
			return "", false, false
		}
		ke := jsonbStrEnd(obj, i)
		if ke < 0 || ke >= len(obj) || obj[ke] != ':' {
			return "", false, false
		}
		k, ok := jsonbUnquote(obj[i:ke])
		if !ok {
			return "", false, false
		}
		ve := jsonbValueEnd(obj, ke+1)
		if ve < 0 || ve >= len(obj) {
			return "", false, false
		}
		if k == key {
			return obj[ke+1 : ve], true, true
		}
		switch obj[ve] {
		case ',':
			i = ve + 1
		case '}':
			return "", false, true
		default:
			return "", false, false
		}
	}
	return "", false, false
}

// jsonbEach calls yield with each element span of the canonical array
// arr (arr[0] == '['), or with each member's key span and value span of
// the canonical object, until yield returns false. ok is false when the
// text is not canonical.
func jsonbEach(c string, yield func(key, val string) bool) (ok bool) {
	obj := c[0] == '{'
	close := byte(']')
	if obj {
		close = '}'
	}
	i := 1
	if i < len(c) && c[i] == close {
		return true
	}
	for i < len(c) {
		var key string
		if obj {
			if c[i] != '"' {
				return false
			}
			ke := jsonbStrEnd(c, i)
			if ke < 0 || ke >= len(c) || c[ke] != ':' {
				return false
			}
			key, i = c[i:ke], ke+1
		}
		ve := jsonbValueEnd(c, i)
		if ve < 0 || ve >= len(c) {
			return false
		}
		if !yield(key, c[i:ve]) {
			return true
		}
		switch c[ve] {
		case ',':
			i = ve + 1
		case close:
			return true
		default:
			return false
		}
	}
	return false
}

// jsonbLen counts the elements (or members) of a canonical container.
func jsonbLen(c string) (int, bool) {
	n := 0
	ok := jsonbEach(c, func(string, string) bool { n++; return true })
	return n, ok
}

// jsonbElem returns the span of element idx of the canonical array arr,
// a negative index counting from the end, as jsonbGet does.
func jsonbElem(arr string, idx int64) (val string, found, ok bool) {
	if idx < 0 {
		n, ok := jsonbLen(arr)
		if !ok {
			return "", false, false
		}
		if idx += int64(n); idx < 0 {
			return "", false, true
		}
	}
	k := int64(0)
	ok = jsonbEach(arr, func(_, v string) bool {
		if k == idx {
			val, found = v, true
			return false
		}
		k++
		return true
	})
	return val, found, ok
}

// jsonbStep applies one -> step to the span doc: a text key against an
// object, an integer index against an array, anything else a miss, as
// jsonbGet decides.
func jsonbStep(doc string, key any) (val string, found, ok bool) {
	if doc == "" {
		return "", false, false
	}
	switch k := key.(type) {
	case string:
		if doc[0] == '{' {
			return jsonbMember(doc, k)
		}
	case int64:
		if doc[0] == '[' {
			return jsonbElem(doc, k)
		}
		if doc[0] != '{' && (k == 0 || k == -1) {
			return doc, true, true // a scalar is its own one element (see jsonbGet)
		}
	}
	return "", false, true
}

// jsonbPathStep applies one #> step, as jsonbGetPath does: an object
// takes the element as a key, an array as the decimal text of an index;
// a NULL element, an index that does not parse, or a scalar misses.
func jsonbPathStep(doc string, pe any) (val string, found, ok bool) {
	key, isStr := pe.(string)
	if !isStr || doc == "" {
		return "", false, doc != ""
	}
	switch doc[0] {
	case '{':
		return jsonbMember(doc, key)
	case '[':
		n, err := strconv.ParseInt(strings.TrimSpace(key), 10, 64)
		if err != nil {
			return "", false, true
		}
		return jsonbElem(doc, n)
	}
	return "", false, true
}

// jsonbAccess is jsonbArith for the accessor operators (-> ->> #> #>>),
// walking a JSONB left operand's text; anything else, and any text the
// walk finds non-canonical, goes to jsonbArith. keep says the result
// outlives the operand: a jsonb result is then copied out of the
// document, so that a small extracted value does not pin a large row
// value in memory. A step inside an accessor chain (doc->'a'->>'b')
// passes keep false: its span is read by the next step and dropped.
func jsonbAccess(op string, l, r any, keep bool) (any, error) {
	d, ok := l.(bytdb.JSONB)
	if !ok || !jsonbWalk {
		return jsonbArith(op, l, r)
	}
	doc := string(d)
	var span string
	var found bool
	switch op {
	case "->", "->>":
		span, found, ok = jsonbStep(doc, r)
	case "#>", "#>>":
		rs, isStr := r.(string)
		if !isStr {
			return jsonbArith(op, l, r) // its error
		}
		path, err := jsonbPathOf(rs)
		if err != nil {
			return nil, err
		}
		span, found, ok = doc, true, doc != ""
		for _, pe := range path {
			if !ok || !found {
				break
			}
			span, found, ok = jsonbPathStep(span, pe)
		}
	default:
		return jsonbArith(op, l, r)
	}
	if !ok {
		return jsonbArith(op, l, r)
	}
	if !found {
		return nil, nil
	}
	if op == "->" || op == "#>" {
		if keep {
			span = strings.Clone(span)
		}
		return bytdb.JSONB(span), nil
	}
	// ->> and #>> are jsonbAsText of the span: a string's content, SQL
	// NULL for null, and any other value's output form (FormatJSONB of
	// the same canonical text jsonbAsText would render).
	switch span[0] {
	case '"':
		s, ok := jsonbUnquote(span)
		if !ok {
			return jsonbArith(op, l, r)
		}
		if keep {
			s = strings.Clone(s)
		}
		return s, nil
	case 'n':
		return nil, nil
	}
	return bytdb.FormatJSONB(span), nil
}

// evalJSONBAccess evaluates an accessor node: the operand (itself
// walked without copying when it is an accessor too), then the key,
// both NULL-strict as evalEx's ExArith case is, in the same order.
func evalJSONBAccess(env *exEnv, n *ExArith, keep bool) (any, error) {
	var l any
	var err error
	if in, ok := n.L.(*ExArith); ok && (in.Op == "->" || in.Op == "#>") {
		l, err = evalJSONBAccess(env, in, false)
	} else {
		l, err = evalEx(env, n.L)
	}
	if err != nil || l == nil {
		return nil, err
	}
	r, err := evalEx(env, n.R)
	if err != nil || r == nil {
		return nil, err
	}
	return jsonbAccess(n.Op, l, r, keep)
}

// jsonbKindOf names the JSON kind of a canonical span by its first
// byte, as jsonb_typeof reports it; "" for anything else.
func jsonbKindOf(span string) string {
	if span == "" || !jsonbWalk {
		return ""
	}
	switch c := span[0]; {
	case c == '{':
		return "object"
	case c == '[':
		return "array"
	case c == '"':
		return "string"
	case c == 't' || c == 'f':
		return "boolean"
	case c == 'n':
		return "null"
	case c == '-' || ('0' <= c && c <= '9'):
		return "number"
	}
	return ""
}

// --- predicates: @> ? ?| ?& ---

// jsonbDocCache and jsonbPathCache hold decoded right-hand sides of the
// jsonb operators, by their text: jsonbDocCache the needles of @> and
// <@ (decoded with parseJSONB), jsonbPathCache the key lists of ?| and
// ?& and the paths of #> and #>> (bytdb.ParseTextArray). The right side
// is a constant in nearly every query, so it decodes once rather than
// once per row. The decoded values are shared and only ever read. A
// data-driven right side passes through the caches' bound. They are two
// caches keyed by the text alone, not one keyed by text and kind: a
// struct key hashes about 7x slower in sync.Map (see patCache).
var (
	jsonbDocCache  = newBoundedCache[string](256)
	jsonbPathCache = newBoundedCache[string](256)
)

// jsonbDocOf is parseJSONB through jsonbDocCache.
func jsonbDocOf(s string) (any, error) {
	k := s
	if v, ok := jsonbDocCache.load(k); ok {
		return v, nil
	}
	v, err := parseJSONB(s)
	if err != nil {
		return nil, err
	}
	// A decoded JSON null is a nil interface, which the cache would
	// read back as a miss; box it so it reads back as itself.
	if v == nil {
		jsonbDocCache.store(k, jsonbNull{})
		return nil, nil
	}
	return jsonbDocCache.store(k, v), nil
}

// jsonbNull marks a cached JSON null (see jsonbDocOf).
type jsonbNull struct{}

// jsonbPathOf is bytdb.ParseTextArray through jsonbPathCache.
func jsonbPathOf(s string) ([]any, error) {
	if v, ok := jsonbPathCache.load(s); ok {
		return v.([]any), nil
	}
	path, err := bytdb.ParseTextArray(s)
	if err != nil {
		return nil, err
	}
	return jsonbPathCache.store(s, path).([]any), nil
}

// jsonbPredicateText is jsonbPredicate over the canonical text doc. ok
// is false when the walk met non-canonical text (the caller decodes).
func jsonbPredicateText(op PredOp, doc, arg string) (hit, ok bool, err error) {
	if doc == "" || !jsonbWalk {
		return false, false, nil
	}
	switch op {
	case OpContains:
		o, err := jsonbDocOf(arg)
		if err != nil {
			return false, true, err
		}
		if _, isNull := o.(jsonbNull); isNull {
			o = nil
		}
		hit, ok := jsonbContainsText(doc, o, true)
		return hit, ok, nil
	case OpKeyExists:
		hit, ok := jsonbKeyExistsText(doc, arg)
		return hit, ok, nil
	case OpKeyExistsAny, OpKeyExistsAll:
		keys, err := jsonbPathOf(arg)
		if err != nil {
			return false, true, err
		}
		for _, k := range keys {
			s, isStr := k.(string)
			hit := false
			if isStr {
				var ok bool
				if hit, ok = jsonbKeyExistsText(doc, s); !ok {
					return false, false, nil
				}
			}
			if op == OpKeyExistsAny && hit {
				return true, true, nil
			}
			if op == OpKeyExistsAll && !hit {
				return false, true, nil
			}
		}
		return op == OpKeyExistsAll, true, nil
	}
	return false, false, nil // <@: decoded (the container is the right side)
}

// jsonbKeyExistsText is jsonbKeyExists over a span: an object has the
// key, an array has the string as an element, a string is the string.
func jsonbKeyExistsText(doc, key string) (hit, ok bool) {
	switch doc[0] {
	case '{':
		_, found, ok := jsonbMember(doc, key)
		return found, ok
	case '[':
		walkOK := true
		ok = jsonbEach(doc, func(_, v string) bool {
			if v[0] == '"' {
				s, sok := jsonbUnquote(v)
				if !sok {
					walkOK = false
					return false
				}
				if s == key {
					hit = true
					return false
				}
			}
			return true
		})
		return hit, ok && walkOK
	case '"':
		s, ok := jsonbUnquote(doc)
		return ok && s == key, ok
	}
	return false, true
}

// jsonbContainsText is jsonbContains with the container a canonical
// span: the same rules, case for case (see jsonbContains).
func jsonbContainsText(a string, b any, top bool) (hit, ok bool) {
	switch bv := b.(type) {
	case map[string]any:
		if a[0] != '{' {
			return false, true
		}
		for k, sub := range bv {
			as, found, ok := jsonbMember(a, k)
			if !ok || !found {
				return false, ok
			}
			if hit, ok := jsonbContainsText(as, sub, false); !ok || !hit {
				return false, ok
			}
		}
		return true, true
	case []any:
		if a[0] != '[' {
			return false, true
		}
		for _, be := range bv {
			found, walkOK := false, true
			ok := jsonbEach(a, func(_, ae string) bool {
				m, mok := jsonbElemMatchText(ae, be)
				if !mok {
					walkOK = false
					return false
				}
				found = m
				return !m
			})
			if !ok || !walkOK {
				return false, false
			}
			if !found {
				return false, true
			}
		}
		return true, true
	default: // scalar
		if a[0] == '[' && top {
			found, walkOK := false, true
			ok := jsonbEach(a, func(_, ae string) bool {
				m, mok := jsonbEqualText(ae, b)
				if !mok {
					walkOK = false
					return false
				}
				found = m
				return !m
			})
			return found, ok && walkOK
		}
		return jsonbEqualText(a, b)
	}
}

// jsonbElemMatchText is jsonbElemMatch with the haystack element a span.
func jsonbElemMatchText(ae string, be any) (hit, ok bool) {
	switch be.(type) {
	case map[string]any:
		if ae[0] != '{' {
			return false, true
		}
		return jsonbContainsText(ae, be, false)
	case []any:
		if ae[0] != '[' {
			return false, true
		}
		return jsonbContainsText(ae, be, false)
	}
	return jsonbEqualText(ae, be)
}

// jsonbEqualText is jsonbEqual with a a canonical span and b decoded,
// for the one use containment makes of it: b is a scalar (jsonbContains
// and jsonbElemMatch send container needles to containment, never to
// equality), so a container span is unequal at once. Numbers compare by
// value through the jsonb key form, as jsonbEqual's do.
func jsonbEqualText(a string, b any) (hit, ok bool) {
	switch a[0] {
	case '{', '[':
		return false, true
	case '"':
		bs, isStr := b.(string)
		if !isStr {
			return false, true
		}
		s, ok := jsonbUnquote(a)
		return ok && s == bs, ok
	case 't', 'f':
		bb, isBool := b.(bool)
		return isBool && bb == (a[0] == 't'), true
	case 'n':
		return b == nil, true
	}
	bn, isNum := b.(json.Number)
	if !isNum {
		return false, true
	}
	return a == string(bn) || bytdb.JSONB(a).Key() == bytdb.JSONB(bn).Key(), true
}
