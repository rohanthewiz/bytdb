package sql

// arrayconcat.go: || between two arrays, or between an array and an
// element (N-088).
//
// bytdb's arrays are text[] values carried as their text ("{a,b}"; see
// bytdb.TTextArray and arraytype.go). || used to pick text
// concatenation whenever no operand was jsonb, so tags || tags was
// {a,b}{a,b}. Postgres resolves || over an array to one of three
// functions, and the typing pass now does the same, recording the
// choice in ExArith.Kind:
//
//	left      right     operator        with tags = {a,b}, s = 'x'
//	───────   ───────   ─────────────   ────────────────────────────────
//	array     array     array_cat       tags || tags      {a,b,a,b}
//	array     element   array_append    tags || s         {a,b,x}
//	element   array     array_prepend   s || tags         {x,a,b}
//	array     untyped   array_cat       tags || '{c}'     {a,b,c}
//	                                    tags || 'c'       malformed array literal
//	                                    tags || NULL      {a,b}
//
// An untyped literal (or NULL, or a placeholder) beside an array reads
// as an array, as an unknown literal does in Postgres's operator
// resolution, where the candidate whose operands share one type wins.
// So 'c' there is a malformed array literal (22P02), not an element;
// only a typed value is an element: s, 'c'::text, NULL::text.
//
// What counts as an array operand: a text[]-typed expression (a column,
// a cast, a function or subquery returning one, an earlier || over
// arrays), an ARRAY[...] constructor, or ARRAY(SELECT ...). The pass
// does not give the two constructors a type yet (N-084), so they are
// recognized by shape.
//
// Element types. An array has one element type: text for text[], the
// resolved common type for a constructor (typer.array). The element
// beside it, or the other array's elements, must share it after the
// set-operation widening (integer -> numeric -> float8, date ->
// timestamp); otherwise the operator does not exist (42883), as
// text[] || integer does not in Postgres. citext beside text counts as
// text, its implicit cast. A narrower element widens to the array's
// type; a wider one widens a constructor's elements, so
// ARRAY[1.50] || 2::float8 is {1.5,2}, as in Postgres. Any other array
// keeps its elements' text when it widens, which differs from Postgres
// only for date -> timestamp and a numeric's trailing zeros.
//
// NULLs. Unlike every other ||, these three are not strict:
//
//	NULL array || array     the array           array_cat returns the
//	array || NULL array     the array           other operand
//	NULL || NULL (arrays)   NULL
//	NULL array || element   {element}           array_append
//	array || NULL element   {a,b,NULL}
//	NULL element || array   {NULL,a,b}          array_prepend
//
// The three functions can be called by name too (N-090): arrayfuncs.go
// types array_cat(a, b), array_append(a, x) and array_prepend(x, a)
// into the same node, ExArith.Fn naming the call, so they share all of
// the above except how an untyped argument reads.

import (
	"fmt"

	"github.com/rohanthewiz/bytdb"
	"github.com/rohanthewiz/serr"
)

// arrayOperand reports whether e, of static type t, is an array: typed
// text[], or one of the constructors the pass does not type yet (N-084).
func arrayOperand(e Expr, t bytdb.ColType) bool {
	if t == bytdb.TTextArray {
		return true
	}
	switch n := e.(type) {
	case *ExArray:
		return true
	case *ExFunc:
		return isArraySubCall(n)
	}
	return false
}

// isArraySubCall reports whether n is ARRAY(SELECT ...), which parses
// as a call of "array" whose one argument is the subquery.
func isArraySubCall(n *ExFunc) bool {
	if n.Name != "array" || len(n.Args) != 1 {
		return false
	}
	_, ok := n.Args[0].(*ExSub)
	return ok
}

// arrayOperandElem is the element type of array operand e, "" when the
// pass cannot tell: a constructor's resolved type, an ARRAY(SELECT
// ...)'s column type, an earlier array ||'s recorded Elem, and text for
// everything else (a text[] value is the only array there is).
func arrayOperandElem(e Expr) bytdb.ColType {
	switch n := e.(type) {
	case *ExArith:
		if arrayKind(n.Kind) {
			return n.Elem
		}
	case *ExArray:
		// typer.array resolved and recorded the elements' types already,
		// so this cannot fail. No typed element (ARRAY['a'], ARRAY[NULL])
		// is text, as in Postgres.
		if elem, err := arrayElemType(n.Types); err == nil && elem != "" {
			return elem
		}
	case *ExFunc:
		if isArraySubCall(n) {
			return n.Args[0].(*ExSub).Typ
		}
	}
	return bytdb.TString
}

// arrayTypeName spells an array of elem the way Postgres's errors do:
// text[], bigint[].
func arrayTypeName(elem bytdb.ColType) string {
	if !concrete(elem) {
		elem = bytdb.TString
	}
	return pgTypeName(elem) + "[]"
}

// arrayArg is one side of an array concatenation or of an array
// function's (array, element) pair, as the typing pass sees it.
type arrayArg struct {
	e Expr
	t bytdb.ColType
	// arr marks an array operand; otherwise the side is an element.
	arr bool
	// untyped marks an array read from an untyped literal ('{c}',
	// NULL, a placeholder): it has no element type of its own and takes
	// the other side's, as an unknown literal takes its sibling's type.
	untyped bool
}

// elem is the element type the side brings to the pair: an array's
// elements', an element's own type, and "" for an untyped array.
func (a *arrayArg) elem() bytdb.ColType {
	switch {
	case a.untyped:
		return ""
	case a.arr:
		return arrayOperandElem(a.e)
	}
	return a.t
}

// typeName spells the side's type for a refusal: text[] or bigint[]
// for an array, the element's own type otherwise, and unknown for an
// untyped literal (NULL included), as Postgres spells them.
func (a *arrayArg) typeName() string {
	switch {
	case a.arr:
		return arrayTypeName(a.elem())
	case a.t == tyNull:
		return "unknown"
	}
	return pgTypeName(a.t)
}

// unifyArrayArgs resolves the element type a and b share and widens
// both sides to it (see the file comment's "Element types"), reporting
// false — with neither side touched — when Postgres has no operator or
// function for the pair.
func unifyArrayArgs(a, b *arrayArg) (bytdb.ColType, bool) {
	elem, ok := concatElemType(a.elem(), b.elem())
	if !ok {
		return "", false
	}
	// An element operand is converted itself; an array operand only
	// when it is a constructor whose elements can be (see
	// widenArrayOperand).
	for _, s := range []*arrayArg{a, b} {
		if s.arr {
			s.e = widenArrayOperand(s.e, elem)
		} else {
			s.e = widenConcatElem(s.e, s.t, elem)
		}
	}
	return elem, true
}

// untypedArg reports whether t is the static type of an untyped
// argument: a quoted literal, NULL or a placeholder.
func untypedArg(t bytdb.ColType) bool { return t == tyUnknown || t == tyNull }

// arrayConcat types || when at least one operand is an array (see the
// file comment): it decides array_cat, array_append or array_prepend,
// resolves the element type, widens the narrower side, and refuses
// pairings Postgres has no operator for. n is the original node, so an
// unchanged one is returned as is (the pass is copy-on-write); l and r
// are its operands as the pass typed them.
func (t *typer) arrayConcat(n *ExArith, l Expr, lt bytdb.ColType, r Expr, rt bytdb.ColType) (Expr, bytdb.ColType, error) {
	ls := arrayArg{e: l, t: lt, arr: arrayOperand(l, lt)}
	rs := arrayArg{e: r, t: rt, arr: arrayOperand(r, rt)}
	// An untyped operand beside an array is an array literal: parsed
	// (and refused when malformed) here, once, by coerceTo. NULL stays a
	// NULL literal and a placeholder is noted as text[] for Describe.
	// Its elements stay the text they were written as: ARRAY[1] ||
	// '{x}' is {1,x}, where Postgres refuses x as an integer — an error
	// turned into an answer.
	for _, p := range [][2]*arrayArg{{&ls, &rs}, {&rs, &ls}} {
		side, other := p[0], p[1]
		if other.arr && !side.arr && untypedArg(side.t) {
			var err error
			if side.e, err = t.coerceTo(side.e, bytdb.TTextArray); err != nil {
				return nil, "", err
			}
			side.t, side.arr, side.untyped = bytdb.TTextArray, true, true
		}
	}
	return t.concatArrays(n, ls, rs)
}

// concatArrays finishes typing an array concatenation whose sides are
// classified (arrayConcat for ||, arrayConcatCall for the functions):
// the element type both share, the widening, and the kind, which the
// sides' shapes decide — array and array is array_cat, array and
// element array_append, element and array array_prepend. A refusal is
// worded for the spelling n came from: the operator, or the function
// named in n.Fn.
func (t *typer) concatArrays(n *ExArith, ls, rs arrayArg) (Expr, bytdb.ColType, error) {
	lname, rname := ls.typeName(), rs.typeName()
	elem, ok := unifyArrayArgs(&ls, &rs)
	if !ok {
		if n.Fn != "" {
			return nil, "", noFuncNames(n.Fn, lname, rname)
		}
		return nil, "", noOperatorNames("||", lname, rname)
	}
	kind := arithArrayCat
	switch {
	case ls.arr && !rs.arr:
		kind = arithArrayAppend
	case rs.arr && !ls.arr:
		kind = arithArrayPrepend
	}
	if ls.e == n.L && rs.e == n.R && kind == n.Kind && elem == n.Elem {
		return n, bytdb.TTextArray, nil
	}
	// The result is described as text[], bytdb's one array type, even
	// over a constructor of integers (Postgres: integer[]); the values
	// are the same text either way.
	return &ExArith{Op: "||", L: ls.e, R: rs.e, Kind: kind, Elem: elem, Fn: n.Fn}, bytdb.TTextArray, nil
}

// concatElemType resolves the element types of ||'s two sides to one,
// reporting false when Postgres would have no operator for the pair.
// "" (a side the pass could not type) takes no part, so the pass stays
// strict only where both sides are known. text and citext agree on
// text; anything else must be equal or widen along widerSetOpType.
func concatElemType(a, b bytdb.ColType) (bytdb.ColType, bool) {
	switch {
	case !concrete(a):
		return b, true
	case !concrete(b) || a == b:
		return a, true
	}
	textish := func(t bytdb.ColType) bool { return t == bytdb.TString || t == bytdb.TCIText }
	if textish(a) && textish(b) {
		return bytdb.TString, true
	}
	return widerSetOpType(a, b)
}

// widenConcatElem converts the element operand e, of type from, to the
// array's element type to: a narrower number or a date widens as a
// union arm would (widenArrayElem), and citext beside text becomes
// text, so evaluation renders a plain string. An element the pass could
// not type is left alone, to render by its Go kind.
func widenConcatElem(e Expr, from, to bytdb.ColType) Expr {
	switch {
	case !concrete(from) || from == to:
		return e
	case from == bytdb.TCIText && to == bytdb.TString:
		return &ExCast{E: e, Type: "text", From: from}
	}
	return widenArrayElem(e, from, to)
}

// widenArrayOperand widens array operand e's elements to the element
// type to, when e is an ARRAY[...] constructor: each typed element that
// differs is converted, as typer.array converts a narrower element, so
// ARRAY[1.50] || 2::float8 renders 1.5 the way float8 does. Any other
// array is text already and is returned unchanged.
func widenArrayOperand(e Expr, to bytdb.ColType) Expr {
	arr, ok := e.(*ExArray)
	if !ok || !concrete(to) || len(arr.Types) == 0 {
		return e
	}
	var c *ExArray // copied on the first element that changes
	for i, et := range arr.Types {
		if !concrete(et) || et == to || et == bytdb.TString {
			continue
		}
		if c == nil {
			c = &ExArray{Elems: append([]Expr(nil), arr.Elems...), Types: append([]bytdb.ColType(nil), arr.Types...)}
		}
		c.Elems[i] = widenArrayElem(arr.Elems[i], et, to)
		c.Types[i] = to
	}
	if c == nil {
		return e
	}
	return c
}

// arrayConcat evaluates the array || operators (see the file comment
// for the NULL rules). Both operands are evaluated whatever the first
// one is, since a NULL array does not decide the result.
func arrayConcat(env *exEnv, n *ExArith) (any, error) {
	l, err := evalEx(env, n.L)
	if err != nil {
		return nil, err
	}
	r, err := evalEx(env, n.R)
	if err != nil {
		return nil, err
	}
	switch n.Kind {
	case arithArrayCat:
		// array_cat returns the other operand when one is NULL. Every
		// array value is canonical text already (columns, constructors,
		// coerced literals), so it is returned as it is.
		if l == nil {
			return r, nil
		}
		if r == nil {
			return l, nil
		}
		le, err := arrayValueElems(l)
		if err != nil {
			return nil, err
		}
		re, err := arrayValueElems(r)
		if err != nil {
			return nil, err
		}
		return bytdb.FormatTextArray(append(le, re...)), nil
	case arithArrayAppend:
		le, err := arrayValueElems(l)
		if err != nil {
			return nil, err
		}
		return bytdb.FormatTextArray(append(le, concatElemValue(env, r, n.Elem))), nil
	case arithArrayPrepend:
		re, err := arrayValueElems(r)
		if err != nil {
			return nil, err
		}
		elems := make([]any, 0, len(re)+1)
		return bytdb.FormatTextArray(append(append(elems, concatElemValue(env, l, n.Elem)), re...)), nil
	}
	return nil, serr.New("unhandled array operator")
}

// arrayValueElems is an array operand's elements: none for a NULL
// array (array_append(NULL, x) is {x}), the parsed text otherwise.
func arrayValueElems(v any) ([]any, error) {
	switch x := v.(type) {
	case nil:
		return nil, nil
	case string:
		return bytdb.ParseTextArray(x)
	}
	return nil, serr.New("array value expected", "got", fmt.Sprintf("%T", v))
}

// concatElemValue is an appended or prepended element as the array
// holds it: NULL, or its text as array_out renders the element type.
func concatElemValue(env *exEnv, v any, elem bytdb.ColType) any {
	if v == nil {
		return nil
	}
	return arrayElemText(env, v, elem)
}
