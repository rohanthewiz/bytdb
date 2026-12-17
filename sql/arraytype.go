package sql

// arraytype.go: the element type of an array constructor, and how an
// array value renders its elements (N-079).
//
// bytdb's only array type is text[], stored and passed around as the
// text of a one-dimensional array ("{a,b}"). Building one from typed
// values means turning each value into its text, and a runtime value
// does not always say what it is:
//
//	type        runtime value         rendered by its Go kind
//	timestamp   int64 microseconds    1709634600000000
//	date        int64 days            19787
//	uuid        []byte, 16 bytes      "\\xa0eebc99..."
//	money       int64 cents           150
//	boolean     bool                  true          (array_out says t)
//
// So ARRAY[now()] used to be {1796174818382303}, where Postgres answers
// {"2024-03-05 10:30:00+00"}. Postgres gives the array the elements'
// common type and prints each element through that type's output
// function. bytdb does the same in two steps:
//
//	typed bind pass                        evaluation
//	──────────────────────────────         ──────────────────────────
//	typer.array: type every element,       ExArray: arrayElems, then
//	resolve one element type               textArrayValue renders each
//	(arrayElemType), convert elements      element by ExArray.Types[i]
//	that differ, record ExArray.Types      through arrayElemText
//	                                       ARRAY(SELECT ...): the same,
//	ExSub.Typ: the subquery's column       with the column's one type
//
// The element type is resolved by the set-operation rules (see
// setoptype.go), which are Postgres's select_common_type, the same
// routine Postgres runs for ARRAY[...]:
//
//  1. Text adopts. An untyped literal ('2024-03-06', or a bound string
//     or time.Time) converts to the element type, as an unknown literal
//     does in Postgres: ARRAY[date '2024-03-05', '2024-3-6'] is two
//     dates. A real text value is left as it is, as setOpTypes leaves
//     a text arm, where Postgres would refuse it.
//  2. Numbers widen (integer -> numeric -> double precision), date
//     widens to timestamp, bit to bit varying; the narrower elements
//     are cast, so ARRAY[date '2024-03-05', now()] has two timestamps.
//  3. Anything else (integer against boolean, uuid against date) is
//     refused up front with Postgres's wording and SQLSTATE 42804:
//     "ARRAY types bigint and boolean cannot be matched".
//
// The constructor itself types as text[] (N-084), as does ARRAY(SELECT
// ...): bytdb's one array type, whatever the elements (Postgres's would
// be integer[] for ARRAY[1]). Inside op ANY(ARRAY[...]) none of
// this applies: typer.anyAll types those elements against the left
// operand, and evaluation compares the raw values, never the text.

import (
	"slices"
	"time"

	"github.com/rohanthewiz/bytdb"
	"github.com/rohanthewiz/bytdb/interval"
	"github.com/rohanthewiz/serr"
)

// array types ARRAY[e1, e2, ...]: each element on its own, then all of
// them resolved to one element type (arrayElemType), with the elements
// that differ from it converted. It records the elements' resulting
// types in ExArray.Types for evaluation to render by.
func (t *typer) array(n *ExArray, ts *tscope) (Expr, bytdb.ColType, error) {
	elems := n.Elems // copied on the first element that changes
	copied := false
	set := func(i int, e Expr) {
		if e == elems[i] {
			return
		}
		if !copied {
			elems, copied = slices.Clone(n.Elems), true
		}
		elems[i] = e
	}
	types := make([]bytdb.ColType, len(n.Elems))
	for i, el := range n.Elems {
		ne, et, err := t.expr(el, ts)
		if err != nil {
			return nil, "", err
		}
		set(i, ne)
		types[i] = et
	}
	elem, err := arrayElemType(types)
	if err != nil {
		return nil, "", err
	}
	for i, et := range types {
		switch {
		case et == tyUnknown && concrete(elem):
			// Rule 1: an untyped literal parses as the element type (and
			// fails as Postgres's would on bad input); a placeholder is
			// noted as that type for Describe.
			ne, err := t.coerceTo(elems[i], elem)
			if err != nil {
				return nil, "", err
			}
			set(i, ne)
			types[i] = elem
		case !concrete(et):
			// NULL, an untyped literal with no typed element beside it,
			// or what the pass could not type: rendered by its Go kind.
			// The pass's pseudo-types never leave it.
			types[i] = ""
		case et != elem && et != bytdb.TString && concrete(elem):
			// Rule 2: a narrower element widens to the element type.
			set(i, widenArrayElem(elems[i], et, elem))
			types[i] = elem
		}
	}
	// No typed element (ARRAY['a', 'b'], ARRAY[NULL]): record nil rather
	// than a slice of "", so the shared parse tree's node, whose Types
	// is nil, is returned as is instead of being rebuilt every execution.
	if !slices.ContainsFunc(types, func(t bytdb.ColType) bool { return t != "" }) {
		types = nil
	}
	// The constructor itself is text[], bytdb's one array type (N-084),
	// whatever its elements; their type is in Types.
	if !copied && slices.Equal(types, n.Types) {
		return n, bytdb.TTextArray, nil
	}
	return &ExArray{Elems: elems, Types: types}, bytdb.TTextArray, nil
}

// arrayElemType resolves the elements' static types to the array's
// element type by the rules in this file's header: text and every
// non-concrete type (unknown, NULL, undetermined) take no part, equal
// types agree, different ones widen along widerSetOpType or are refused.
// It returns "" when no element has a type of its own (ARRAY['a', 'b']
// or ARRAY[NULL]), which is text in Postgres and renders as text here.
//
// An undetermined element ("") does not make the whole array
// undetermined, as it does a set-operation column: the typed elements
// beside it still have to render by their type, and the undetermined
// one renders by its Go kind either way. A refusal still needs two
// definite types, so the pass stays strict only where it is sure.
func arrayElemType(types []bytdb.ColType) (bytdb.ColType, error) {
	var elem bytdb.ColType
	for _, t := range types {
		switch {
		case !concrete(t) || t == bytdb.TString:
			continue
		case elem == "" || t == elem:
			elem = t
			continue
		}
		wider, ok := widerSetOpType(elem, t)
		if !ok {
			// Postgres names the type resolved so far, then the element's.
			return "", serr.New("ARRAY types " + pgTypeName(elem) + " and " +
				pgTypeName(t) + " cannot be matched")
		}
		elem = wider
	}
	return elem, nil
}

// widenArrayElem converts element e from type from to the wider array
// element type to, which widerSetOpType chose. The casts are the ones
// convertSetOpArm applies to a union arm, so ARRAY[1, 2.5] holds what
// SELECT 1 UNION SELECT 2.5 does.
func widenArrayElem(e Expr, from, to bytdb.ColType) Expr {
	switch to {
	case bytdb.TTimestamp, bytdb.TTimestampNTZ:
		if from == bytdb.TDate {
			return dateToTimestamp(e, to) // midnight UTC, infinities kept
		}
		// timestamp -> timestamptz: the same microseconds, cast so the
		// element carries the wider kind (N-124).
		return &ExCast{E: e, Type: "timestamptz", From: from}
	case bytdb.TNumeric:
		return &ExCast{E: e, Type: "numeric", From: from}
	case bytdb.TFloat:
		return &ExCast{E: e, Type: "float8", From: from}
	}
	// bit -> bit varying: the same '0'/'1' text; only the type changes.
	return e
}

// arrayElemText renders one non-NULL element of an array value the way
// Postgres's array_out does: through the element type's output
// function. That is the element's ::text, with one difference: a
// boolean is t or f inside an array, not true or false (the same
// spelling array_agg's accum.elemText uses).
//
// t is the element's static type, "" when unknown. The value's Go kind
// decides wherever it is unambiguous (a string, a bool, an interval);
// t decides the int64 and []byte kinds that several types share, via
// typedText, which also checks the kind before it trusts t.
func arrayElemText(env *exEnv, v any, t bytdb.ColType) string {
	switch x := v.(type) {
	case string:
		return x
	case bool:
		if x {
			return "t"
		}
		return "f"
	case bytdb.Interval:
		// interval_out follows IntervalStyle inside an array as well,
		// so this matches castValFrom's interval -> text.
		if st := env.intervalStyle(); st != interval.StylePostgres {
			return x.StyleText(st)
		}
		return x.String()
	case time.Time:
		// A bound Go time the pass could not give a type (ARRAY[$1] with
		// nothing typed beside it). Its text is the timestamp it
		// denotes, not Go's own format; a date element was converted to
		// days by the pass already.
		return bytdb.FormatTimestamp(x.UnixMicro())
	}
	return typedText(v, t)
}

// textArrayValue renders evaluated elements as the canonical array
// literal — the runtime form of every array-typed value: one dimension
// of text elements is the only array that exists here. typ gives
// element i's static type ("" when unknown); NULL elements render as
// NULL whatever their type.
func textArrayValue(env *exEnv, vals []any, typ func(i int) bytdb.ColType) string {
	elems := make([]any, len(vals))
	for i, v := range vals {
		if v == nil {
			continue
		}
		elems[i] = arrayElemText(env, v, typ(i))
	}
	return bytdb.FormatTextArray(elems)
}
