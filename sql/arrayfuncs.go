package sql

// arrayfuncs.go: the array functions array_cat, array_append,
// array_prepend, array_remove, array_position and cardinality (N-090).
//
// Postgres declares them over its polymorphic pseudo-types:
//
//	array_cat(anycompatiblearray, anycompatiblearray)       -> the array type
//	array_append(anycompatiblearray, anycompatible)         -> the array type
//	array_prepend(anycompatible, anycompatiblearray)        -> the array type
//	array_remove(anycompatiblearray, anycompatible)         -> the array type
//	array_position(anycompatiblearray, anycompatible [, integer]) -> integer
//	cardinality(anyarray)                                   -> integer
//
// so each argument position takes either an array or an element, and
// the call resolves one element type across them (the same widening
// || applies; see arrayconcat.go). bytdb's one array type is text[],
// so that resolution only decides how elements compare and render.
//
// The concatenating three are the functions behind || over arrays
// (N-088), and are typed into the same node: an ExArith of the
// matching array kind, with Fn naming the call. They differ from ||
// only in how an untyped argument reads, because a function's
// positions are fixed where the operator's are not:
//
//	call                          ||                    function
//	───────────────────────────   ───────────────────   ──────────────
//	tags || 'c'                   malformed literal     —
//	array_append(tags, 'c')       —                     {a,b,c}
//	array_append(tags, NULL)      —                     {a,b,NULL}
//	tags || NULL                  {a,b} (NULL array)    —
//	array_cat(tags, '{c}')        —                     {a,b,c}
//	array_append('{a}', 'x')      —                     {a,x}
//
// An untyped argument in an element position takes the array's element
// type (text when the array is untyped too, as Postgres resolves two
// unknowns); in an array position it is an array literal.
//
// array_remove and array_position compare elements with the element
// type's equality, and treat NULL as equal to NULL (IS NOT DISTINCT
// FROM), as Postgres's do: array_remove(a, NULL) drops the NULLs and
// array_position(a, NULL) finds the first. An array's runtime value is
// its text, so the comparison needs the element type, which only the
// typing pass knows: text arrays (by far the common case) compare the
// elements' text, and any other element type resolves the call to an
// internal variant named for it (array_remove~numeric), which parses
// each element back to a value first. ARRAY[1.50, 2]'s first element
// is the text 1.50, and array_remove(ARRAY[1.50, 2], 1.5) is {2}.

import (
	"github.com/rohanthewiz/bytdb"
	"github.com/rohanthewiz/serr"
)

// isArrayFunc reports whether name is one of the calls arrayFunc types.
func isArrayFunc(name string) bool {
	switch name {
	case "array_cat", "array_append", "array_prepend",
		"array_remove", "array_position", "cardinality":
		return true
	}
	return false
}

// argTypeNames spells a call's argument types for a refusal: an array
// as text[] or bigint[] (a constructor has no ColType of its own), an
// untyped literal or NULL as unknown.
func argTypeNames(args []Expr, types []bytdb.ColType) []string {
	names := make([]string, len(args))
	for i := range args {
		a := arrayArg{e: args[i], t: types[i], arr: arrayOperand(args[i], types[i])}
		names[i] = a.typeName()
	}
	return names
}

// arrayFunc types one of the array functions (see the file comment).
// args are n's arguments as the pass typed them, types their static
// types.
func (t *typer) arrayFunc(n *ExFunc, args []Expr, types []bytdb.ColType) (Expr, bytdb.ColType, error) {
	refuse := func() (Expr, bytdb.ColType, error) {
		return nil, "", noFuncNames(n.Name, argTypeNames(args, types)...)
	}
	switch n.Name {
	case "array_cat", "array_append", "array_prepend":
		if len(args) != 2 {
			return refuse()
		}
		return t.arrayConcatCall(&ExArith{Op: "||", Fn: n.Name}, args[0], types[0], args[1], types[1])
	case "array_remove", "array_position":
		if len(args) < 2 || len(args) > 3 || (n.Name == "array_remove" && len(args) == 3) {
			return refuse()
		}
		return t.arraySearchCall(n, args, types)
	}
	// cardinality(anyarray). An untyped argument cannot say which array
	// type it is: anyarray, unlike the anycompatible family, has no
	// text default for two unknowns to fall back on.
	if len(args) != 1 {
		return refuse()
	}
	switch {
	case arrayOperand(args[0], types[0]):
	case untypedArg(types[0]):
		return nil, "", serr.New("could not determine polymorphic type because input has type unknown")
	default:
		return refuse()
	}
	if args[0] == n.Args[0] {
		return n, bytdb.TInt, nil
	}
	return &ExFunc{Name: n.Name, Args: args}, bytdb.TInt, nil
}

// arrayConcatCall types array_cat(a, b), array_append(a, e) and
// array_prepend(e, a) — n.Fn names which — as the || node of the same
// kind. It is also how such a node re-types (typer.arith sends a node
// with Fn here), so the function's argument rules hold either way. l
// and r are the arguments as the pass typed them.
func (t *typer) arrayConcatCall(n *ExArith, l Expr, lt bytdb.ColType, r Expr, rt bytdb.ColType) (Expr, bytdb.ColType, error) {
	arrPos := [2]bool{true, true} // array_cat
	switch n.Fn {
	case "array_append":
		arrPos[1] = false
	case "array_prepend":
		arrPos[0] = false
	}
	sides, err := t.arrayCallArgs(n.Fn, []Expr{l, r}, []bytdb.ColType{lt, rt}, arrPos[:])
	if err != nil {
		return nil, "", err
	}
	return t.concatArrays(n, sides[0], sides[1])
}

// arrayCallArgs classifies an array function's leading arguments, one
// per arrPos entry (true: the position takes an array, false: an
// element), and settles the untyped ones the way Postgres's
// polymorphic resolution does:
//
//   - an untyped argument in an array position is an array literal:
//     parsed (and refused when malformed) once, here, and marked
//     untyped so it adopts the other side's element type;
//   - an untyped argument in an element position takes the element
//     type of the array beside it, or text when that array is untyped
//     too — array_append(NULL, 'x') is {x} — and is given that type in
//     the tree, so the node it ends up in reads it as an element.
//
// An argument of the wrong shape — an array where an element goes, a
// typed non-array where an array goes — is Postgres's 42883.
func (t *typer) arrayCallArgs(name string, args []Expr, types []bytdb.ColType, arrPos []bool) ([]arrayArg, error) {
	sides := make([]arrayArg, len(arrPos))
	for i, wantArr := range arrPos {
		s := arrayArg{e: args[i], t: types[i], arr: arrayOperand(args[i], types[i])}
		if s.arr != wantArr && !(wantArr && untypedArg(s.t)) {
			return nil, noFuncNames(name, argTypeNames(args, types)...)
		}
		sides[i] = s
	}
	for i := range sides {
		if s := &sides[i]; arrPos[i] && !s.arr {
			var err error
			if s.e, err = t.coerceTo(s.e, bytdb.TTextArray); err != nil {
				return nil, err
			}
			s.t, s.arr, s.untyped = bytdb.TTextArray, true, true
		}
	}
	// The element type an untyped element takes: the (first) array
	// position's, text when that array is untyped or has no type the
	// pass can name.
	elem := bytdb.TString
	for i := range sides {
		if arrPos[i] {
			if e := sides[i].elem(); concrete(e) {
				elem = e
			}
			break
		}
	}
	for i := range sides {
		if s := &sides[i]; !arrPos[i] && untypedArg(s.t) {
			var err error
			if s.e, err = t.typeUntyped(s.e, elem); err != nil {
				return nil, err
			}
			s.t = elem
		}
	}
	return sides, nil
}

// typeUntyped gives an untyped argument (a quoted literal, NULL, a
// placeholder) the static type to, in the tree itself: a literal
// converts now (so 'x' as an integer is refused before any row is
// read, as Postgres refuses it at parse time), NULL becomes a NULL of
// that type, and anything else is cast at run time — a placeholder is
// noted as to for Describe, so a client binds a value of that type.
func (t *typer) typeUntyped(e Expr, to bytdb.ColType) (Expr, error) {
	if lit, ok := e.(*ExLit); ok {
		switch v := lit.Val.(type) {
		case nil:
			return &ExLit{Val: nil, Name: lit.Name, Typ: to}, nil
		case Param:
			if t.note != nil {
				t.note(v, to)
			}
		case string:
			if to == bytdb.TString {
				// coerceTo leaves a string untyped for a text target, since
				// it is text already; the type is what is wanted here.
				return &ExLit{Val: v, Name: lit.Name, Typ: to}, nil
			}
			return t.coerceTo(e, to)
		}
	}
	return &ExCast{E: e, Type: castTypeName(to)}, nil
}

// castTypeName is a type name castColType reads back as t, for the
// casts the pass writes itself. A bit element casts as bit varying: a
// cast to plain bit means bit(1), and would cut the value to one bit.
func castTypeName(t bytdb.ColType) string {
	if t == bytdb.TBit {
		return "varbit"
	}
	return udtName(t)
}

// arraySearchCall types array_remove(a, x) and array_position(a, x [,
// start]): a is an array, x an element of the type they resolve to
// together, start an integer. The call is rewritten to the variant
// that compares that element type (see the file comment); text, and an
// element type the pass cannot name, keep the plain name.
func (t *typer) arraySearchCall(n *ExFunc, args []Expr, types []bytdb.ColType) (Expr, bytdb.ColType, error) {
	sides, err := t.arrayCallArgs(n.Name, args, types, []bool{true, false})
	if err != nil {
		return nil, "", err
	}
	names := argTypeNames(args, types) // before any widening changes them
	elem, ok := unifyArrayArgs(&sides[0], &sides[1])
	if !ok {
		return nil, "", noFuncNames(n.Name, names...)
	}
	out := []Expr{sides[0].e, sides[1].e}
	if len(args) == 3 {
		start := args[2]
		switch {
		case types[2] == bytdb.TInt:
		case untypedArg(types[2]):
			if start, err = t.typeUntyped(start, bytdb.TInt); err != nil {
				return nil, "", err
			}
		default:
			return nil, "", noFuncNames(n.Name, names...)
		}
		out = append(out, start)
	}
	typ := bytdb.TTextArray
	if n.Name == "array_position" {
		typ = bytdb.TInt
	}
	name := n.Name
	if elemCompareVariant(elem) {
		name += "~" + string(elem)
	}
	if name == n.Name && len(out) == len(n.Args) {
		same := true
		for i := range out {
			same = same && out[i] == n.Args[i]
		}
		if same {
			return n, typ, nil // copy-on-write: nothing changed
		}
	}
	return &ExFunc{Name: name, Args: out}, typ, nil
}

// arraySearchElemTypes are the element types whose comparison is not
// that of their array text, each with an array_remove and
// array_position variant: anything but text. A numeric keeps its
// written scale (1.50) and an interval its written units (1 day, not
// 24 hours) in the text, and both compare equal to other spellings; a
// citext compares without regard to case. The rest have one canonical
// text per value, but parse back all the same, so a single rule holds.
var arraySearchElemTypes = []bytdb.ColType{
	bytdb.TBool, bytdb.TInt, bytdb.TFloat, bytdb.TBytes, bytdb.TTimestamp, bytdb.TTimestampNTZ,
	bytdb.TDate, bytdb.TUUID, bytdb.TJSONB, bytdb.TNumeric, bytdb.TInterval,
	bytdb.TMoney, bytdb.TCIText, bytdb.TBit, bytdb.TVarBit,
}

// elemCompareVariant reports whether array_remove and array_position
// over elements of type elem resolve to elem's variant.
func elemCompareVariant(elem bytdb.ColType) bool {
	for _, t := range arraySearchElemTypes {
		if t == elem {
			return true
		}
	}
	return false
}

// registerArrayFuncs adds array_remove, array_position, cardinality and
// the comparison variants to the function library. The typing pass
// types the plain names itself (arrayFunc), so their entries carry no
// typing rule; ret describes a variant's result.
func registerArrayFuncs(lib map[string]*scalarFunc) {
	add := func(elem bytdb.ColType, suffix string) {
		// nullSafe: neither function is strict. A NULL element is
		// searched for (IS NOT DISTINCT FROM); a NULL array is NULL.
		lib["array_remove"+suffix] = &scalarFunc{min: 2, max: 2, nullSafe: true, ret: bytdb.TTextArray,
			envEval: func(env *exEnv, a []any) (any, error) { return arrayRemove(env, elem, a) }}
		lib["array_position"+suffix] = &scalarFunc{min: 2, max: 3, nullSafe: true, ret: bytdb.TInt,
			envEval: func(env *exEnv, a []any) (any, error) { return arrayPosition(env, elem, a) }}
	}
	add(bytdb.TString, "")
	for _, elem := range arraySearchElemTypes {
		add(elem, "~"+string(elem))
	}
	lib["cardinality"] = &scalarFunc{min: 1, max: 1, ret: bytdb.TInt, eval: func(a []any) (any, error) {
		// cardinality counts every element, NULLs included, and is 0 for
		// an empty array (array_length's NULL there is its own rule).
		elems, err := arrayValueElems(a[0])
		if err != nil {
			return nil, err
		}
		return int64(len(elems)), nil
	}}
}

// arrayElemMatcher returns the test array_remove and array_position
// apply to each element of an array of elem: whether it is not
// distinct from x. NULL matches only NULL. Text elements compare as
// the text they are (x rendered as an element would be, which for a
// text x is x itself); any other type parses the element back to a
// value, under the session's IntervalStyle as it was rendered, and
// compares it with that type's equality.
func arrayElemMatcher(env *exEnv, elem bytdb.ColType, x any) func(e any) (bool, error) {
	if x == nil {
		return func(e any) (bool, error) { return e == nil, nil }
	}
	if !elemCompareVariant(elem) {
		xs := arrayElemText(env, x, elem)
		return func(e any) (bool, error) {
			s, ok := e.(string)
			return ok && s == xs, nil
		}
	}
	style := env.intervalStyle()
	return func(e any) (bool, error) {
		if e == nil {
			return false, nil
		}
		v, err := coerceLitStyle(e, elem, style)
		if err != nil {
			return false, err
		}
		tr, err := checkPred(v, OpEQ, x)
		return tr == triTrue, err
	}
}

// arrayRemove is array_remove(a, x): a without the elements not
// distinct from x. Removing nothing returns a itself, which is
// canonical text already.
func arrayRemove(env *exEnv, elem bytdb.ColType, a []any) (any, error) {
	if a[0] == nil {
		return nil, nil
	}
	elems, err := arrayValueElems(a[0])
	if err != nil {
		return nil, err
	}
	match := arrayElemMatcher(env, elem, a[1])
	kept := make([]any, 0, len(elems))
	for _, e := range elems {
		m, err := match(e)
		if err != nil {
			return nil, err
		}
		if !m {
			kept = append(kept, e)
		}
	}
	if len(kept) == len(elems) {
		return a[0], nil
	}
	return bytdb.FormatTextArray(kept), nil
}

// arrayPosition is array_position(a, x [, start]): the 1-based
// position of the first element not distinct from x, searching from
// start (1 when absent; anything below 1 searches from the first
// element, and past the end finds nothing), or NULL. A NULL array is
// NULL whatever start is; a NULL start with an array is Postgres's
// error, since there is nowhere to begin.
func arrayPosition(env *exEnv, elem bytdb.ColType, a []any) (any, error) {
	if a[0] == nil {
		return nil, nil
	}
	start := int64(1)
	if len(a) == 3 {
		switch s := a[2].(type) {
		case nil:
			return nil, serr.New("initial position must not be null")
		case int64:
			start = s
		default:
			return nil, serr.New("array_position start must be an integer")
		}
	}
	elems, err := arrayValueElems(a[0])
	if err != nil {
		return nil, err
	}
	match := arrayElemMatcher(env, elem, a[1])
	for i := max(start, 1) - 1; i < int64(len(elems)); i++ {
		m, err := match(elems[i])
		if err != nil {
			return nil, err
		}
		if m {
			return i + 1, nil
		}
	}
	return nil, nil
}
