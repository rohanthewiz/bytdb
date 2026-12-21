package sql

// expr.go: evaluation of general expressions — the Cond leaves and
// expression select items the legacy Pred/SelectItem shapes cannot
// carry. Evaluation resolves column names per row against an
// environment chain: the innermost scope first, then each enclosing
// query's, which is what makes correlated subqueries work. Names that
// never evaluate never resolve, so queries whose exotic branches run
// over zero rows (most of psql's catalog probes) succeed without
// bytdb implementing every function they mention.

import (
	"context"
	crand "crypto/rand"
	"errors"
	"fmt"
	"math"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/rohanthewiz/bytdb"
	"github.com/rohanthewiz/bytdb/interval"
	"github.com/rohanthewiz/serr"
)

// exEnv is one evaluation environment: the query's scope and current
// combined row, plus the transaction and DB for subqueries and
// catalog-reading functions. outer chains to the enclosing query.
type exEnv struct {
	d     *DB
	tx    *bytdb.Txn
	sc    *scope
	row   []any
	grp   *group // current group in an aggregate query's group phase
	win   []any  // current row's precomputed window values (window queries)
	outer *exEnv
	// subs is the statement's uncorrelated-subquery memo, seeded on
	// root envs by the statement executors; see subcache.go. Copies of
	// an env share it (pointer), and subMemo climbs outer to find it.
	subs *subMemo
	// srf holds the current elements of the set-returning calls while
	// a SELECT path expands a row (or aggScanGroups a GROUP BY's);
	// exSRFRef reads them (srfSet.run in srf.go).
	srf []any
	// gkeys is set for an aggregate query's group phase, where there is
	// no input row any more, only groups (N-102). It maps each ordinal
	// of sc to the GROUP BY key that is exactly that column, or -1 for a
	// column no key names. The query's own expressions never read sc in
	// this phase (resolveAgg rewrote them into key and accumulator
	// references), so the only reader is a subquery's outer reference,
	// which lookupVal serves from the current group's key values. See
	// groupColVal.
	gkeys []int
	// gq is the aggregate query whose group phase this is, set with
	// gkeys. An exUpAgg in a subquery climbs to the env whose gq holds
	// its call, to read the current group's result of an aggregate the
	// subquery's columns do not take part in (N-105, upAggVal).
	gq *aggQuery
}

// exGroupRef and exAccRef are the shapes resolveAgg rewrites an
// aggregate query's expressions into: references to a GROUP BY key's
// value and to an accumulator's result, read from the environment's
// current group. They never come from the parser.
type exGroupRef struct {
	idx int
	typ bytdb.ColType
}
type exAccRef struct {
	idx int
	typ bytdb.ColType
}

// exWinRef reads a precomputed window value from the environment's
// per-row window slice; execSelectWindow rewrites each ExWindow into
// one of these. It never comes from the parser.
type exWinRef struct {
	idx  int
	typ  bytdb.ColType
	name string // the window function's name, for output column naming
}

// exOrd reads the environment's current row by ordinal, no scope
// resolution involved. The window-over-groups path materializes each
// group as a synthetic row (key values then accumulator results) and
// rewrites group-phase expressions into these, which lets the window
// machinery — built around per-row evaluation — run unchanged over
// grouped data. It never comes from the parser.
type exOrd struct {
	ord int
	typ bytdb.ColType
}

func (*exGroupRef) expr() {}
func (*exAccRef) expr()   {}
func (*exWinRef) expr()   {}
func (*exOrd) expr()      {}

// lookupVal resolves a column reference against the environment
// chain, innermost scope first. An ON condition evaluates against a
// partial combined row, so an ordinal past its end (a column of a
// table that has not joined yet) is an error, as in Postgres.
// intervalStyle is the IntervalStyle of the session the statement runs
// in (N-069): postgres for a bare DB, which has no SET state, and for a
// nil environment (casts evaluated with no row context).
// ctx is the statement's cancellation scope for pollCancel: nil when
// there is no env or DB (catalog-shape derivation, tests), which
// pollCancel treats as uncancellable.
func (env *exEnv) ctx() context.Context {
	if env == nil || env.d == nil {
		return nil
	}
	return env.d.ctx
}

func (env *exEnv) intervalStyle() interval.Style {
	if env == nil {
		return interval.StylePostgres
	}
	return env.d.intervalStyle()
}

// intervalStyle is the IntervalStyle of the session d runs statements
// for: postgres when d is a bare DB (no SET state) or nil. Interval text
// reads with it as well as printing with it, since sql_standard input
// treats a leading '-' differently (N-069 (2), interval.ParseTypmodStyle).
func (d *DB) intervalStyle() interval.Style {
	if d == nil || d.ss == nil || d.ss.ses == nil {
		return interval.StylePostgres
	}
	return d.ss.ses.IntervalStyle()
}

// lookupVal resolves c against the environment chain, innermost scope
// first, and returns its value in the current row (or group).
//
// The climb outward happens only when a level does not claim the
// reference at all. A level that claims it but cannot resolve it —
// "x" named by two joined tables, or "u.nosuch" — ends the search with
// that level's error, as Postgres's name resolution does; climbing on
// would silently bind an outer query's x instead of reporting the
// ambiguity (scope.resolveIn makes the same stop).
func (env *exEnv) lookupVal(c ColRef) (any, error) { return env.lookupIn(c, nil) }

// lookupIn is lookupVal for a reference that is the node n (nil when
// the caller has only the ColRef). When n resolves in env's own scope,
// the scope remembers the ordinal (scope.remember), and colVal serves
// n's later rows from that memo without resolving the name again.
func (env *exEnv) lookupIn(c ColRef, n *ExCol) (any, error) {
	var firstErr error
	for e := env; e != nil; e = e.outer {
		ord, err := e.sc.resolve(c)
		if err != nil && e.sc.claims(c) {
			return nil, err
		}
		if err == nil {
			if n != nil && e == env && colMemoOn {
				e.sc.remember(n, ord)
			}
			return e.ordVal(ord, c)
		}
		if firstErr == nil {
			firstErr = err
		}
	}
	return nil, firstErr
}

// ordVal reads ordinal ord of env's scope for the current row, or for
// the current group in an aggregate query's group phase. c names the
// column in the error an ON condition's partial row raises.
func (env *exEnv) ordVal(ord int, c ColRef) (any, error) {
	if env.gkeys != nil {
		return env.groupColVal(ord)
	}
	if ord >= len(env.row) {
		return nil, serr.New("column is not yet available here", "column", c.String())
	}
	return env.row[ord], nil
}

// colVal is evalEx's column reference (NP-45). Resolving a name walks
// the scope's tables and looks the name up in each descriptor's index,
// ~7.5 ns per reference per row on a one-table scan and more on a join,
// where a qualifier is matched first. Resolution is a pure function of
// the scope and the reference, so the first row's answer holds for
// every later row: the scope remembers each node that resolved in it,
// and a later evaluation of the same node in the same scope reads the
// ordinal from that memo.
//
// The memo only replays lookupIn's level-0 success: the same ordinal,
// read through ordVal, so group phases and partial ON rows behave as
// before. A node that resolved outward (an outer reference) or did not
// resolve is never remembered and takes the full climb every time.
//
// The plan (NP-45) proposed rewriting each statement's trees with
// *ExCol bound to *exOrd. The memo gets the same per-row saving without
// copying any tree, so cached ASTs stay shared and untouched, and it
// covers every place an expression is evaluated, not only the ones a
// rewrite pass would visit.
func (env *exEnv) colVal(n *ExCol) (any, error) {
	if sc := env.sc; sc != nil && sc.colMemo != nil && colMemoOn {
		ents := sc.colMemo.ents
		for i := range ents {
			if ents[i].col == n {
				return env.ordVal(ents[i].ord, n.Col)
			}
		}
	}
	return env.lookupIn(n.Col, n)
}

// colMemoOn is a test switch: off, every evaluation resolves by name,
// the reference the memo is compared against.
var colMemoOn = true

// colMemoMax bounds a scope's column memo. The memo is searched
// linearly by pointer, which beats resolving the name only while it is
// short; a statement whose per-row expressions name more column nodes
// than this resolves the rest by name, as before.
const colMemoMax = 32

// colMemoEntry is one remembered resolution: node col is ordinal ord
// of the scope holding the entry.
type colMemoEntry struct {
	col *ExCol
	ord int
}

// colMemo is a scope's memo table. The scope holds a pointer to it, not
// the slice itself: a 24-byte slice header took scope from 72 to 96
// bytes, out of the 80-byte size class, and every scope of every
// statement paid 16 bytes for it, memo or not (+32 B a point select,
// which builds two). The pointer keeps scope at 80. The first 8 entries
// live in buf, so filling the table takes one allocation (160 B); ents
// moves to the heap only past 8.
type colMemo struct {
	ents []colMemoEntry // buf[:n] until it outgrows buf
	buf  [8]colMemoEntry
}

// remember records that node n resolved to ordinal ord in sc. The memo
// is allocated on the first record, so a statement that never evaluates
// a column expression (a point select of plain columns) pays nothing.
func (sc *scope) remember(n *ExCol, ord int) {
	m := sc.colMemo
	if m == nil {
		m = new(colMemo)
		m.ents = m.buf[:0]
		sc.colMemo = m
	}
	if len(m.ents) >= colMemoMax {
		return
	}
	m.ents = append(m.ents, colMemoEntry{col: n, ord: ord})
}

// evalEx evaluates an expression for the environment's current row.
func evalEx(env *exEnv, e Expr) (any, error) {
	switch n := e.(type) {
	case *ExLit:
		return n.Val, nil
	case *ExCol:
		return env.colVal(n)
	case *exSRFRef:
		if n.idx >= len(env.srf) {
			return nil, errSRFContext()
		}
		return env.srf[n.idx], nil
	case *exRow:
		return nil, errRowConstructor()
	case *ExAnd:
		out := triTrue
		for _, sub := range n.Exprs {
			t, err := evalTruth(env, sub)
			if err != nil {
				return nil, err
			}
			if t == triFalse {
				return false, nil
			}
			if t == triUnknown {
				out = triUnknown
			}
		}
		return triVal(out), nil
	case *ExOr:
		out := triFalse
		for _, sub := range n.Exprs {
			t, err := evalTruth(env, sub)
			if err != nil {
				return nil, err
			}
			if t == triTrue {
				return true, nil
			}
			if t == triUnknown {
				out = triUnknown
			}
		}
		return triVal(out), nil
	case *ExNot:
		t, err := evalTruth(env, n.E)
		if err != nil {
			return nil, err
		}
		return triVal(t.not()), nil
	case *ExCmp:
		l, err := evalEx(env, n.L)
		if err != nil {
			return nil, err
		}
		r, err := evalEx(env, n.R)
		if err != nil {
			return nil, err
		}
		t, err := checkPred(l, n.Op, r)
		if err != nil {
			return nil, err
		}
		return triVal(t), nil
	case *ExAny:
		return evalAnyAll(env, n)
	case *ExIsNull:
		v, err := evalEx(env, n.E)
		if err != nil {
			return nil, err
		}
		return (v == nil) != n.Not, nil
	case *ExBetween:
		return evalBetween(env, n)
	case *ExDistinct:
		return evalDistinct(env, n)
	case *ExIn:
		return evalIn(env, n)
	case *ExCase:
		return evalCase(env, n)
	case *ExFunc:
		// COALESCE evaluates arguments only until one is non-NULL, as
		// CASE does: coalesce(1, 1/0) is 1 and coalesce(1, nextval('s'))
		// draws nothing. Evaluating every argument first (the generic
		// path below) raised errors and side effects from arguments the
		// result never uses (deep-look D-21).
		if n.Name == "coalesce" {
			for _, a := range n.Args {
				v, err := evalEx(env, a)
				if err != nil || v != nil {
					return v, err
				}
			}
			return nil, nil
		}
		// ARRAY(SELECT ...) materializes the subquery's column as a
		// Postgres array literal text ("{a,b}") — enough for psql's
		// role listings; bytdb has no first-class arrays.
		if len(n.Args) == 1 {
			if sub, ok := n.Args[0].(*ExSub); ok {
				switch n.Name {
				case "array":
					return evalArraySub(env, sub)
				case "exists":
					return evalExistsSub(env, sub.Sel)
				}
			}
		}
		args := make([]any, len(n.Args))
		for i, a := range n.Args {
			var err error
			if args[i], err = evalEx(env, a); err != nil {
				return nil, err
			}
		}
		return evalFunc(env, n.Name, args)
	case *ExCast:
		v, err := evalEx(env, n.E)
		if err != nil {
			return nil, err
		}
		// A reg* type's text form is the object's name
		// (conrelid::regclass::text in ORM key queries,
		// stxnamespace::regnamespace::text in psql's \dX); its value is
		// the oid, so only the shape of the expression can tell
		// (deep-look D-51 for regclass, N-092 for the rest; regtypes.go).
		if x, ok := v.(int64); ok && isTextType(n.Type) {
			if rt := regOutType(n.E); rt != "" {
				return env.d.regOut(rt, x), nil
			}
		}
		return castValFrom(env, v, n.From, n.Type)
	case *ExIndex:
		if n.Kind == idxUndecided {
			return nil, serr.New("array subscripts are not supported")
		}
		v, err := evalEx(env, n.E)
		if err != nil {
			return nil, err
		}
		i, err := evalEx(env, n.Idx)
		if err != nil {
			return nil, err
		}
		return evalSubscript(env, n, v, i) // subscript.go (N-097)
	case *ExArray:
		vals, err := arrayElems(env, n)
		if err != nil {
			return nil, err
		}
		// Each element renders through its static type's text output,
		// as the typed bind pass recorded it (N-079; see arraytype.go).
		return textArrayValue(env, vals, func(i int) bytdb.ColType {
			if i < len(n.Types) {
				return n.Types[i]
			}
			return ""
		}), nil
	case *ExArith:
		// The array || operators (N-088) are the exception to the
		// strictness below: NULL || array is the array.
		if arrayKind(n.Kind) {
			return arrayConcat(env, n)
		}
		// The jsonb accessors walk a JSONB operand's canonical text, and
		// a chain of them (doc->'a'->>'b') hands each step's span to the
		// next without copying it (NP-45, jsonb_walk.go). They are
		// NULL-strict and evaluate in the order below, as before.
		switch n.Op {
		case "->", "->>", "#>", "#>>":
			return evalJSONBAccess(env, n, true)
		}
		// Every other arithmetic/concat operator is NULL-strict, so a
		// NULL left operand decides the result without evaluating the
		// right.
		l, err := evalEx(env, n.L)
		if err != nil {
			return nil, err
		}
		if l == nil {
			return nil, nil
		}
		r, err := evalEx(env, n.R)
		if err != nil {
			return nil, err
		}
		if r == nil {
			return nil, nil
		}
		switch n.Op {
		case "->", "->>", "#>", "#>>":
			// These spellings exist only for jsonb; no dispatch needed.
			return jsonbArith(n.Op, l, r)
		case "||", "-":
			// || and - are shared spellings (text concat, arithmetic).
			// Runtime values cannot say which was meant — a jsonb value
			// and a text value are both Go strings — so the *static* type
			// of an operand decides, the row-level analogue of operator
			// resolution. Two untyped literals stay text/numeric, exactly
			// as an unknown-vs-unknown operator resolves in Postgres.
			if n.Kind == arithJSONB || (n.Kind == arithUndecided && (staticJSONB(env, n.L) || staticJSONB(env, n.R))) {
				return jsonbArith(n.Op, l, r)
			}
		}
		switch n.Kind {
		case arithTsMinusTs, arithTsInterval, arithIntervalNeg:
			return timeArith(n.Kind, n.Op, l, r)
		case arithMoney, arithMoneyFloat, arithMoneyDiv:
			return moneyEval(n.Kind, n.Op, l, r)
		case arithBit:
			return bitEval(n.Op, l, r)
		}
		return arith(n.Op, l, r)
	case *ExAgg:
		return nil, serr.New("aggregate calls are not supported inside expressions",
			"function", n.Fn.name())
	case *exGroupRef:
		if env.grp == nil {
			return nil, serr.New("group reference outside an aggregate query")
		}
		return env.grp.keyVals[n.idx], nil
	case *exAccRef:
		if env.grp == nil {
			return nil, serr.New("aggregate reference outside an aggregate query")
		}
		return env.grp.accs[n.idx].value(), nil
	case *exUpAgg:
		return upAggVal(env, n)
	case *exWinRef:
		if env.win == nil {
			return nil, serr.New("window reference outside a window query")
		}
		return env.win[n.idx], nil
	case *exOrd:
		if n.ord >= len(env.row) {
			return nil, serr.New("row reference outside its query")
		}
		return env.row[n.ord], nil
	case *ExWindow:
		return nil, serr.New("window functions are only allowed in the SELECT list and ORDER BY",
			"function", n.fnName())
	case *ExSub:
		return evalSubquery(env, n.Sel)
	}
	return nil, serr.New("unhandled expression kind")
}

// evalBetween evaluates E [NOT] BETWEEN [SYMMETRIC] Lo AND Hi with each
// operand evaluated once (see ExBetween). The comparisons and their
// three-valued combination are exactly those of the desugared form,
// including its short circuit: the asymmetric form skips Hi when E < Lo
// already decides it, as E >= Lo AND E <= Hi does.
func evalBetween(env *exEnv, n *ExBetween) (any, error) {
	v, err := evalEx(env, n.E)
	if err != nil {
		return nil, err
	}
	// vLo / vHi are E's value as each comparison sees it: converted by
	// the typing pass's per-bound cast when it recorded one.
	conv := func(c *ExCast) (any, error) {
		if c == nil || v == nil {
			return v, nil
		}
		return castValFrom(env, v, c.From, c.Type)
	}
	vLo, err := conv(n.LoConv)
	if err != nil {
		return nil, err
	}
	lo, err := evalEx(env, n.Lo)
	if err != nil {
		return nil, err
	}
	geLo, err := checkPred(vLo, OpGE, lo)
	if err != nil {
		return nil, err
	}
	if !n.Sym && geLo == triFalse {
		return triVal(triFalse.notIf(n.Not)), nil
	}
	vHi, err := conv(n.HiConv)
	if err != nil {
		return nil, err
	}
	hi, err := evalEx(env, n.Hi)
	if err != nil {
		return nil, err
	}
	leHi, err := checkPred(vHi, OpLE, hi)
	if err != nil {
		return nil, err
	}
	in := geLo.and(leHi)
	if n.Sym {
		// The reversed bound order: E >= Hi AND E <= Lo.
		geHi, err := checkPred(vHi, OpGE, hi)
		if err != nil {
			return nil, err
		}
		leLo, err := checkPred(vLo, OpLE, lo)
		if err != nil {
			return nil, err
		}
		in = in.or(geHi.and(leLo))
	}
	return triVal(in.notIf(n.Not)), nil
}

// evalDistinct evaluates L IS [NOT] DISTINCT FROM R, each operand once:
// two NULLs are not distinct, one NULL is distinct from any value, and
// two values compare with <> (= for NOT DISTINCT).
func evalDistinct(env *exEnv, n *ExDistinct) (any, error) {
	l, err := evalEx(env, n.L)
	if err != nil {
		return nil, err
	}
	r, err := evalEx(env, n.R)
	if err != nil {
		return nil, err
	}
	if l == nil || r == nil {
		distinct := (l == nil) != (r == nil)
		return distinct != n.Not, nil
	}
	op := OpNE
	if n.Not {
		op = OpEQ
	}
	t, err := checkPred(l, op, r)
	if err != nil {
		return nil, err
	}
	return triVal(t), nil
}

// evalTruth evaluates a boolean-typed expression to a truth value.
func evalTruth(env *exEnv, e Expr) (tri, error) {
	v, err := evalEx(env, e)
	if err != nil {
		return triUnknown, err
	}
	switch b := v.(type) {
	case nil:
		return triUnknown, nil
	case bool:
		if b {
			return triTrue, nil
		}
		return triFalse, nil
	default:
		return triUnknown, serr.New("condition must be boolean", "got", fmt.Sprintf("%T", b))
	}
}

// triVal renders a truth value as a SQL boolean (unknown is NULL).
func triVal(t tri) any {
	switch t {
	case triTrue:
		return true
	case triFalse:
		return false
	}
	return nil
}

func evalIn(env *exEnv, n *ExIn) (any, error) {
	v, err := evalEx(env, n.E)
	if err != nil {
		return nil, err
	}
	if v == nil {
		return nil, nil
	}
	// A constant list probes a per-statement hash set instead of being
	// walked per row (deep-look D-38: N probes of an IN-list plan each
	// re-check the conjunct, which a walk makes O(N²)).
	if r, handled := inListSet(env, n, v); handled {
		out := triFalse
		switch r {
		case true:
			out = triTrue
		case nil:
			out = triUnknown
		}
		if n.Not {
			out = out.not()
		}
		return triVal(out), nil
	}
	out := triFalse
	for _, le := range n.List {
		lv, err := evalEx(env, le)
		if err != nil {
			return nil, err
		}
		t, err := checkPred(v, OpEQ, lv)
		if err != nil {
			return nil, err
		}
		if t == triTrue {
			out = triTrue
			break
		}
		if t == triUnknown {
			out = triUnknown // a NULL element leaves a miss unknown
		}
	}
	if n.Not {
		out = out.not()
	}
	return triVal(out), nil
}

// evalAnyAll evaluates L op ANY(R) / L op ALL(R). ANY yields TRUE on
// the first element the comparison holds for; ALL yields FALSE on the
// first it fails. Otherwise a NULL operand (or element) leaves the
// result unknown, matching Postgres three-valued logic. An empty array
// is FALSE for ANY and TRUE for ALL, regardless of a NULL left side.
func evalAnyAll(env *exEnv, n *ExAny) (any, error) {
	l, err := evalEx(env, n.L)
	if err != nil {
		return nil, err
	}
	// x IN (uncorrelated subquery): probe a memoized hash set instead of
	// walking the value list per outer row (deep-look D-28).
	if sub, ok := n.R.(*ExSub); ok && n.Op == OpEQ && !n.All {
		if v, handled, err := inSubquerySet(env, sub.Sel, l); handled || err != nil {
			return v, err
		}
	}
	elems, err := anyElements(env, n.R)
	if err != nil {
		return nil, err
	}
	if elems == nil {
		// A NULL array (not an empty one): the comparison has no answer,
		// so x = ANY(NULL) is NULL, as in Postgres, not false (deep-look
		// D-22). anyElements returns nil only for NULL.
		return nil, nil
	}
	if len(elems) == 0 {
		return n.All, nil // ANY→false, ALL→true, even for a NULL left side
	}
	// ANY starts false and climbs to true; ALL starts true and falls to
	// false. An unknown comparison holds the result at unknown unless a
	// decisive element overrides it.
	out := triFalse
	if n.All {
		out = triTrue
	}
	for _, ev := range elems {
		t, err := checkPred(l, n.Op, ev)
		if err != nil {
			return nil, err
		}
		if !n.All && t == triTrue {
			return true, nil
		}
		if n.All && t == triFalse {
			return false, nil
		}
		if t == triUnknown {
			out = triUnknown
		}
	}
	return triVal(out), nil
}

// anyElements resolves the right-hand side of ANY/ALL to its element
// values: an ARRAY[...] constructor, a subquery's single column, an
// already-materialized []any, or a Postgres '{...}' array-literal
// string (whose elements stay text for checkPred to coerce).
//
// The result is nil exactly when the array itself is NULL; an empty
// array (or a subquery with no rows) is a non-nil empty slice, since the
// two answer ANY/ALL differently.
func anyElements(env *exEnv, r Expr) ([]any, error) {
	vals, isNull, err := anyElems(env, r)
	if err != nil || isNull {
		return nil, err
	}
	if vals == nil {
		vals = []any{}
	}
	return vals, nil
}

func anyElems(env *exEnv, r Expr) (vals []any, isNull bool, err error) {
	switch n := r.(type) {
	case *ExArray:
		vals, err = arrayElems(env, n)
		return vals, false, err
	case *ExSub:
		vals, err = collectSubColumn(env, n.Sel)
		return vals, false, err
	case *ExCast:
		// An array-typed cast (ARRAY[...]::int[], '{1,2}'::int[]) is only
		// a type annotation here — the elements coerce during comparison,
		// so evaluate the operand directly and skip the unsupported cast.
		if strings.HasSuffix(n.Type, "[]") {
			return anyElems(env, n.E)
		}
	}
	v, err := evalEx(env, r)
	if err != nil {
		return nil, false, err
	}
	switch v := v.(type) {
	case nil:
		return nil, true, nil
	case []any:
		return v, false, nil
	case string:
		if vals, ok := parseVectorText(v); ok {
			return vals, false, nil
		}
		vals, err = parseArrayLiteral(v)
		return vals, false, err
	}
	return nil, false, serr.New("ANY/ALL requires an array on the right-hand side")
}

// parseVectorText splits the text form of Postgres's int2vector and
// oidvector ("1 3", space-separated, no braces) into its element
// strings, which then coerce during comparison like an array literal's.
// pg_index.indkey carries that form here, as it does in Postgres, and
// catalog queries test it with `a.attnum = ANY(i.indkey)` (GORM's
// Migrator.GetIndexes, among others). Postgres allows that because
// int2vector is binary-coercible to int2[].
//
// bytdb has no vector type to key off, so the text itself decides: only
// a string made entirely of space-separated unsigned integers qualifies.
// That can't be mistaken for an array literal, which always starts with
// '{'. The cost is that a bare literal such as ANY('1 2') is also
// accepted, where Postgres would reject it as a malformed int[] literal.
// That only turns an error into an answer. An empty string stays
// malformed, as before: an empty int2vector is only possible for an
// index with no columns, and bytdb never has one.
func parseVectorText(s string) ([]any, bool) {
	fields := strings.Fields(s)
	if len(fields) == 0 {
		return nil, false
	}
	vals := make([]any, len(fields))
	for i, f := range fields {
		for j := 0; j < len(f); j++ {
			if f[j] < '0' || f[j] > '9' {
				return nil, false
			}
		}
		vals[i] = f
	}
	return vals, true
}

func arrayElems(env *exEnv, n *ExArray) ([]any, error) {
	vals := make([]any, len(n.Elems))
	for i, el := range n.Elems {
		v, err := evalEx(env, el)
		if err != nil {
			return nil, err
		}
		vals[i] = v
	}
	return vals, nil
}

// parseArrayLiteral splits a Postgres array literal ("{1,2,3}",
// "{a,b}", "{}") into its element strings; quoted elements are
// unquoted, the unquoted token NULL becomes a nil element, and "{}" is
// an empty (non-nil) slice.
//
// It is bytdb.ParseTextArray, the engine's array_in, whatever the
// element type (NP-36): Postgres reads every array literal's structure
// the same way and converts the element text afterwards, which the
// callers here do. A looser splitter of its own used to trim quoted
// elements too, so 'x' = ANY('{" x "}') was true. It also took an
// unclosed quote ('{"x, y}') as one element running to the brace, and
// read '{}' as no array at all, which made x < ANY('{}'::int[]) NULL
// instead of false.
func parseArrayLiteral(s string) ([]any, error) {
	return bytdb.ParseTextArray(s)
}

// collectSubColumn runs a (possibly correlated) subquery and returns
// its single output column's values — the row-set form of ANY/ALL's
// right-hand side, sharing evalArraySub's non-aggregate constraints.
func runSubColumn(env *exEnv, sel *Select) ([]any, error) {
	if subNeedsExecutor(env.d, sel, subColumn) {
		res, err := runSubSelect(env, sel) // D-27
		if err != nil {
			return nil, err
		}
		if err := oneColumn(res, "a subquery on the right of ANY/ALL"); err != nil {
			return nil, err
		}
		return subColumnValues(res), nil
	}
	if sel.Star || len(sel.Items) != 1 {
		return nil, serr.New("a subquery on the right of ANY/ALL must select exactly one column")
	}
	it := sel.Items[0]
	if it.Agg != AggNone || sel.GroupBy != nil || sel.Having != nil || len(sel.Union) > 0 {
		return nil, serr.New("this subquery shape is not supported on the right of ANY/ALL")
	}
	fp, empty, err := prepareSubFrom(env, sel)
	if err != nil {
		return nil, err
	}
	itemEx := itemToExpr(it)
	sub := &exEnv{d: env.d, tx: env.tx, sc: fp.sc, outer: env}
	// The whole value set is read, so a first scan its index covers
	// collects it from the entries alone (readSubColumnsOf, N-163).
	fp.readSubColumnsOf(sel, env)
	var vals []any
	var evalErr error
	// The subquery's value set is held in memory while the outer query
	// probes it, so it is charged like any row set (see rowbudget.go).
	budget := env.d.budget()
	if !empty {
		err = runJoinLent(env.tx, fp, sub, func(rowVals []any) bool {
			rowEnv := *sub
			rowEnv.row = rowVals
			var v any
			if v, evalErr = evalEx(&rowEnv, itemEx); evalErr != nil {
				return false
			}
			vals = append(vals, v)
			evalErr = budget.check(len(vals))
			return evalErr == nil
		})
	}
	if err != nil {
		return nil, err
	}
	if evalErr != nil {
		return nil, evalErr
	}
	// x = ANY (SELECT DISTINCT y ...) matches exactly what the
	// non-distinct form matches; dedup here only trims the list the
	// comparisons walk.
	if sel.Distinct {
		return dedupScalars(vals)
	}
	return vals, nil
}

func evalCase(env *exEnv, n *ExCase) (any, error) {
	if n.Operand != nil {
		ov, err := evalEx(env, n.Operand)
		if err != nil {
			return nil, err
		}
		for _, w := range n.Whens {
			wv, err := evalEx(env, w.When)
			if err != nil {
				return nil, err
			}
			t, err := checkPred(ov, OpEQ, wv)
			if err != nil {
				return nil, err
			}
			if t == triTrue {
				return evalEx(env, w.Then)
			}
		}
	} else {
		for _, w := range n.Whens {
			t, err := evalTruth(env, w.When)
			if err != nil {
				return nil, err
			}
			if t == triTrue {
				return evalEx(env, w.Then)
			}
		}
	}
	if n.Else != nil {
		return evalEx(env, n.Else)
	}
	return nil, nil
}

// --- regex matching (~, !~, ~*, !~*) ---

// patCache memoizes compiled regexes by patKey, for compilePattern.
// The per-row paths use string-keyed caches instead (likeCaches,
// reOpCaches below; pgreCache, ciNeedleCache, jsonbDocCache elsewhere):
// sync.Map hashes a key as an interface, and for a struct of a string
// and flags the runtime's generic typehash walks the fields one by one,
// about 43 ns a lookup against 6 ns for a string (NP-45 measured it on
// an M5). Every row of a LIKE or ~ predicate paid that, about a third
// of a LIKE's cost per row. So each flag combination gets its own cache,
// and the hashed key is the pattern text alone. A key also maps to one
// value type that way: LIKE matchers and regexes never share a cache.
// The caches are bounded because
// patterns are not always plan constants: WHERE a LIKE b compiles one
// pattern per distinct row value, and an unbounded package-level cache
// would pin every one of them for the life of the process. It used to
// clear itself whenever it reached 1,024 entries, so one such query
// made every other query's constant patterns recompile, over and over;
// the two-generation boundedCache (boundcache.go, NP-45) keeps patterns
// in use and ages out the one-offs, with the same bound of 1,024.
//
// Keys are the pattern as written plus how it is read, so LIKE patterns
// are keyed before their translation, which used to run per row
// (deep-look D-44). Hits take no lock and do not allocate.
type patKey struct {
	pat         string
	like        bool // a LIKE pattern, translated to a regex here
	insensitive bool
	// fn marks a regexp_* function's pattern (N-074, regexp_funcs.go):
	// prefix is its flags' Go spelling ("(?is)"), longest asks for
	// leftmost-longest matching, and shifted for the `(?s:.)(P)` form
	// that searches from an offset with the left context in place.
	fn, longest, shifted bool
	prefix               string
}

var (
	patCache = newBoundedCache[patKey](512)
	// likeCaches and reOpCaches are indexed by case-insensitivity
	// (b2i(insensitive)) and keyed by the pattern as written.
	likeCaches = [2]*boundedCache[string]{newBoundedCache[string](512), newBoundedCache[string](512)}
	reOpCaches = [2]*boundedCache[string]{newBoundedCache[string](512), newBoundedCache[string](512)}
)

// b2i indexes a two-entry cache array by a flag.
func b2i(b bool) int {
	if b {
		return 1
	}
	return 0
}

// compilePattern returns k's compiled regex, compiling it on a miss. A
// LIKE key gets the pattern's regex translation; the LIKE operators
// themselves go through compileLike, which avoids the regex when it
// can, and the ~ operators through compileRegexOp.
func compilePattern(k patKey) (*regexp.Regexp, error) {
	if re, ok := patCache.load(k); ok {
		return re.(*regexp.Regexp), nil
	}
	re, err := buildRegexp(k)
	if err != nil {
		return nil, err
	}
	return patCache.store(k, re).(*regexp.Regexp), nil
}

// buildRegexp compiles k's regex: a regexp_* function's pattern under
// its flags, a LIKE pattern's translation, or a ~ operator's pattern.
func buildRegexp(k patKey) (*regexp.Regexp, error) {
	src := k.pat
	switch {
	case k.fn:
		// Postgres's classes and word-boundary escapes, in RE2 terms
		// (N-134, regex_classes.go).
		src = translateARE(src, strings.Contains(k.prefix, "i"))
		if k.shifted {
			src = "(?s:.)(" + src + ")"
		}
		src = k.prefix + src
	case k.like:
		var err error
		if src, err = likeRegex(k.pat); err != nil {
			return nil, err
		}
		if k.insensitive {
			src = "(?i)" + src
		}
	default:
		// The ~ operators read the pattern with Postgres's default
		// flags, under which . matches a newline (N-074): E'a\nb' ~
		// 'a.b' is true. ~* adds case-insensitivity.
		src = "(?s)" + translateARE(src, k.insensitive)
		if k.insensitive {
			src = "(?i)" + src
		}
	}
	re, err := regexp.Compile(src)
	if err != nil {
		if k.like {
			return nil, serr.New("invalid regular expression", "pattern", k.pat)
		}
		return nil, reCompileErr(k.pat, err)
	}
	if k.longest {
		re.Longest()
	}
	return re, nil
}

// likeMatcher is a compiled LIKE pattern (NP-45). A pattern made of
// literal text and % alone, the everyday shapes, matches without a
// regex:
//
//	'abc'      exact      s == "abc"
//	'abc%'     prefix     HasPrefix(s, "abc")
//	'%abc'     suffix     HasSuffix(s, "abc")
//	'%abc%'    contains   Index(s, "abc") >= 0
//	'a%b%c'    in order   prefix a, suffix c, b found between them
//
// segs holds the literal runs between the %s, escapes resolved. With at
// least one %, segs[0] must start s, the last must end it, and each one
// between must occur, in order, in what lies between: the leftmost
// occurrence of each is the right choice, since a later one only leaves
// less room for the rest (the usual greedy glob match, exact for *).
//
// RE2 ran ^(?s)abc.*$ for 'abc%' through its backtracker, and the
// leading .* of '%abc%' made it try every start: 300 ns a row, where
// the search takes tens.
//
// The fast path must decide exactly what the regex decides, and RE2
// reads runes where the search compares bytes. They agree when every
// segment is valid UTF-8 holding no U+FFFD: likeRegex turns an invalid
// pattern byte into U+FFFD, which also matches an invalid byte of s (RE2
// decodes it to U+FFFD), so such a pattern keeps the regex. Otherwise a
// byte match is a rune match: a segment starts on a lead or ASCII byte,
// which no continuation byte equals, and every such position of s is one
// the regex's .* can stop at; an invalid byte of s, read as U+FFFD,
// matches no segment rune, as it matches no segment byte.
//
// ILIKE (and LIKE on citext) is the regex's (?i), Unicode simple case
// folding. The fast path folds ASCII only, so it needs ASCII segments;
// it stores them lower-cased and lower-cases s's bytes as it compares.
// That is the same match because an ASCII letter's fold orbit is its two
// cases, except k (K, U+212A KELVIN SIGN) and s (S, U+017F LONG S): a
// segment holding k or s keeps the fast path only for an ASCII s
// (foldKS), and the regex takes the rest. A byte >= 0x80 folds to no
// ASCII byte, and RE2 folds no non-ASCII rune onto an ASCII one other
// than those two (TestNP45FoldOrbits pins that).
//
// _ needs a rune count, so a pattern holding one keeps the regex.
type likeMatcher struct {
	segs   []string       // nil: re decides every match
	anyPct bool           // the pattern holds a %
	fold   bool           // compare with ASCII case folding; segs are lower case
	foldKS bool           // fold, and a segment holds k or s: a non-ASCII s takes re
	re     *regexp.Regexp // the regex form, when some subject needs it
}

// compileLike returns the matcher for a LIKE pattern, building it on a
// miss. insensitive is ILIKE's (or citext's) case folding.
func compileLike(pat string, insensitive bool) (*likeMatcher, error) {
	c := likeCaches[b2i(insensitive)]
	if m, ok := c.load(pat); ok {
		return m.(*likeMatcher), nil
	}
	m, err := buildLike(patKey{pat: pat, like: true, insensitive: insensitive})
	if err != nil {
		return nil, err
	}
	return c.store(pat, m).(*likeMatcher), nil
}

// compileRegexOp returns the compiled regex of a ~ or ~* operator's
// pattern (with ~'s flags, see buildRegexp), compiling it on a miss.
func compileRegexOp(pat string, insensitive bool) (*regexp.Regexp, error) {
	c := reOpCaches[b2i(insensitive)]
	if re, ok := c.load(pat); ok {
		return re.(*regexp.Regexp), nil
	}
	re, err := buildRegexp(patKey{pat: pat, insensitive: insensitive})
	if err != nil {
		return nil, err
	}
	return c.store(pat, re).(*regexp.Regexp), nil
}

// buildLike classifies a LIKE pattern (see likeMatcher), compiling the
// regex only when some subject will need it.
func buildLike(k patKey) (*likeMatcher, error) {
	m := &likeMatcher{fold: k.insensitive}
	segs, anyPct, ok, err := likeSegments(k.pat)
	if err != nil {
		return nil, err
	}
	if ok && k.insensitive {
		for i, sg := range segs {
			if !isASCII(sg) {
				ok = false
				break
			}
			if strings.ContainsAny(sg, "kKsS") {
				m.foldKS = true
			}
			segs[i] = strings.ToLower(sg)
		}
	}
	if ok {
		m.segs, m.anyPct = segs, anyPct
	}
	if !ok || m.foldKS {
		re, err := buildRegexp(k)
		if err != nil {
			return nil, err
		}
		m.re = re
	}
	return m, nil
}

// likeSegments splits a LIKE pattern at its unescaped %s, resolving
// backslash escapes. ok is false when the pattern needs the regex: it
// holds a _, or is not valid UTF-8, or holds U+FFFD (see likeMatcher).
// A trailing backslash is Postgres's error, as in likeRegex.
func likeSegments(pat string) (segs []string, anyPct, ok bool, err error) {
	ok = utf8.ValidString(pat) && !strings.ContainsRune(pat, utf8.RuneError)
	var b strings.Builder
	for i := 0; i < len(pat); i++ {
		switch c := pat[i]; c {
		case '\\':
			if i+1 >= len(pat) {
				return nil, false, false, serr.New("LIKE pattern must not end with escape character")
			}
			// The escaped character is literal, whatever it is; a
			// multi-byte one is copied whole by the loop's next turns,
			// since its continuation bytes are never % _ or \.
			i++
			b.WriteByte(pat[i])
		case '%':
			anyPct = true
			segs = append(segs, b.String())
			b.Reset()
		case '_':
			ok = false
			b.WriteByte(c)
		default:
			b.WriteByte(c)
		}
	}
	segs = append(segs, b.String())
	return segs, anyPct, ok, nil
}

// match reports whether s matches the pattern.
func (m *likeMatcher) match(s string) bool {
	if m.segs == nil || (m.foldKS && !isASCII(s)) {
		return m.re.MatchString(s)
	}
	segs := m.segs
	if !m.anyPct {
		return likeEqual(s, segs[0], m.fold)
	}
	first, last := segs[0], segs[len(segs)-1]
	if len(s) < len(first)+len(last) ||
		!likeEqual(s[:len(first)], first, m.fold) ||
		!likeEqual(s[len(s)-len(last):], last, m.fold) {
		return false
	}
	mid := s[len(first) : len(s)-len(last)]
	for _, sg := range segs[1 : len(segs)-1] {
		j := likeIndex(mid, sg, m.fold)
		if j < 0 {
			return false
		}
		mid = mid[j+len(sg):]
	}
	return true
}

// likeEqual is s == seg, or under fold s's bytes lower-cased (ASCII)
// equal seg, which is lower case already.
func likeEqual(s, seg string, fold bool) bool {
	if !fold {
		return s == seg
	}
	if len(s) != len(seg) {
		return false
	}
	for i := 0; i < len(s); i++ {
		if lowerASCII(s[i]) != seg[i] {
			return false
		}
	}
	return true
}

// likeIndex is strings.Index, or under fold its ASCII case-folding
// form against a lower-case seg.
func likeIndex(s, seg string, fold bool) int {
	if !fold {
		return strings.Index(s, seg)
	}
	if seg == "" {
		return 0
	}
	for i := 0; i+len(seg) <= len(s); i++ {
		if lowerASCII(s[i]) == seg[0] && likeEqual(s[i:i+len(seg)], seg, true) {
			return i
		}
	}
	return -1
}

func lowerASCII(c byte) byte {
	if 'A' <= c && c <= 'Z' {
		return c + ('a' - 'A')
	}
	return c
}

// isASCII reports whether s holds only ASCII bytes.
func isASCII(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] >= utf8.RuneSelf {
			return false
		}
	}
	return true
}

// likeRegex translates a LIKE pattern to the anchored regex that
// implements it: % is any run of characters, _ any single character,
// backslash makes the next character literal, and everything else
// quotes. (?s) lets % and _ cross newlines, as LIKE does. The result
// feeds compilePattern, which caches by the LIKE pattern itself, so each
// distinct pattern is translated and compiled once.
//
// Iteration is by rune: _ must consume one character, not one byte,
// and a multi-byte rune must quote as a unit.
func likeRegex(pat string) (string, error) {
	var b strings.Builder
	b.WriteString(`(?s)^`)
	runes := []rune(pat)
	for i := 0; i < len(runes); i++ {
		switch runes[i] {
		case '\\':
			if i+1 >= len(runes) {
				// Postgres's exact wording; a trailing escape has no
				// character to escape.
				return "", serr.New("LIKE pattern must not end with escape character")
			}
			i++
			b.WriteString(regexp.QuoteMeta(string(runes[i])))
		case '%':
			b.WriteString(`.*`)
		case '_':
			b.WriteString(`.`)
		default:
			b.WriteString(regexp.QuoteMeta(string(runes[i])))
		}
	}
	b.WriteString(`$`)
	return b.String(), nil
}

// --- arithmetic and concatenation ---

// errIntRange matches Postgres's message (SQLSTATE 22003) for integer
// arithmetic whose true result does not fit int64. A fresh error per
// use keeps serr stack context; the constructor is trivial.
func errIntRange() error { return serr.New("bigint out of range") }

// intTypeName is Postgres's name for an integer cast target: integer
// for int/int4, smallint for int2, bigint otherwise.
func intTypeName(typ string) string {
	switch typ {
	case "int", "integer", "int4":
		return "integer"
	case "smallint", "int2":
		return "smallint"
	}
	return "bigint"
}

// intRangeErr is the 22003 error a cast to the integer type typ raises
// for a value outside it: "integer out of range", "smallint out of
// range" or "bigint out of range", Postgres's wording for each.
func intRangeErr(typ string) error { return serr.New(intTypeName(typ) + " out of range") }

// narrowInt range-checks n against the integer cast target typ (N-058).
// int4 and int2 have Postgres's bounds; bigint and oid take any int64.
// The result is n itself: bytdb's one integer representation is int64.
func narrowInt(n int64, typ string) (any, error) {
	switch intTypeName(typ) {
	case "integer":
		if n < math.MinInt32 || n > math.MaxInt32 {
			return nil, intRangeErr(typ)
		}
	case "smallint":
		if n < math.MinInt16 || n > math.MaxInt16 {
			return nil, intRangeErr(typ)
		}
	}
	return n, nil
}

// isRangeErr reports whether err is an integer range failure: strconv's
// ErrRange (text past int64) or narrowInt's refusal.
func isRangeErr(err error) bool {
	if errors.Is(err, strconv.ErrRange) {
		return true
	}
	return strings.HasSuffix(err.Error(), " out of range")
}

// floatToInt is the float→integer cast: round half to even (Postgres
// float8→int uses rint), then range-check. Go's native conversion is
// implementation-defined out of range — it saturates on arm64 and wraps
// to MinInt64 on amd64 — so without the check `1e300::int` silently
// produced different garbage per platform; Postgres raises 22003.
func floatToInt(x float64) (any, error) {
	r := math.RoundToEven(x)
	// 2^63 is exactly representable in float64; anything at or above it
	// (and anything below -2^63, which itself is a valid int64) is out
	// of range. NaN fails both comparisons' complements, so test it
	// explicitly.
	if math.IsNaN(r) || r < -9223372036854775808.0 || r >= 9223372036854775808.0 {
		return nil, errIntRange()
	}
	return int64(r), nil
}

func arith(op string, l, r any) (any, error) {
	if op == "^" {
		if l == nil || r == nil {
			return nil, nil
		}
		return powerOp(l, r)
	}
	if op == "||" {
		if l == nil || r == nil {
			return nil, nil
		}
		// bytea || bytea joins the bytes (N-095). The runtime kinds
		// decide safely: the typing pass casts a bytea beside a typed
		// text operand to text, so two []byte only meet here as bytea.
		if lb, ok := l.([]byte); ok {
			if rb, ok := r.([]byte); ok {
				return append(append(make([]byte, 0, len(lb)+len(rb)), lb...), rb...), nil
			}
		}
		return valText(l) + valText(r), nil
	}
	if l == nil || r == nil {
		return nil, nil
	}
	// Intervals (N-053): interval ± interval, and interval scaled by a
	// number (Postgres converts the number to float8). The operators
	// that mix an interval with a timestamp are typed apart (timeArith),
	// since a timestamp's runtime value is a bare int64.
	if li, ok := l.(bytdb.Interval); ok {
		return intervalArith(op, li, r)
	}
	if ri, ok := r.(bytdb.Interval); ok && op == "*" {
		return intervalArith(op, ri, l)
	}
	li, lInt := l.(int64)
	ri, rInt := r.(int64)
	if lInt && rInt {
		// Integer arithmetic is checked: on overflow Postgres raises
		// "bigint out of range", and silently wrapping two's-complement
		// (MaxInt64 + 1 = MinInt64) would corrupt results instead.
		switch op {
		case "+":
			// Overflow iff the true sum leaves int64's range, tested
			// against the bound before computing.
			if (ri > 0 && li > math.MaxInt64-ri) || (ri < 0 && li < math.MinInt64-ri) {
				return nil, errIntRange()
			}
			return li + ri, nil
		case "-":
			if (ri < 0 && li > math.MaxInt64+ri) || (ri > 0 && li < math.MinInt64+ri) {
				return nil, errIntRange()
			}
			return li - ri, nil
		case "*":
			p := li * ri
			// Divide the wrapped product back out: a mismatch means it
			// overflowed. The one case division can't witness is
			// -1 * MinInt64, because MinInt64 / -1 itself wraps (to
			// MinInt64, matching), so it is tested explicitly.
			if li != 0 && (p/li != ri || (li == -1 && ri == math.MinInt64)) {
				return nil, errIntRange()
			}
			return p, nil
		case "/":
			if ri == 0 {
				return nil, serr.New("division by zero")
			}
			// The single overflowing quotient: -MinInt64 is not an int64.
			if li == math.MinInt64 && ri == -1 {
				return nil, errIntRange()
			}
			return li / ri, nil
		case "%":
			if ri == 0 {
				return nil, serr.New("division by zero")
			}
			return li % ri, nil
		// Bitwise (N-053). Shift counts wrap to 0..63, as the int8 shifts
		// do on the hardware Postgres runs on: 1 << 64 is 1.
		case "&":
			return li & ri, nil
		case "|":
			return li | ri, nil
		case "#":
			return li ^ ri, nil
		case "~":
			return ^ri, nil // unary: li is the parser's placeholder
		case "<<":
			return li << (uint64(ri) & 63), nil
		case ">>":
			return li >> (uint64(ri) & 63), nil
		}
	}
	// numeric (N-048): exact when both operands are exact (a Decimal and
	// a Decimal or an integer); a float on either side makes the result
	// float8, Postgres's numeric -> float8 implicit cast.
	_, lFloat := l.(float64)
	_, rFloat := r.(float64)
	if !lFloat && !rFloat {
		if ld, ok := asDecimal(l); ok {
			if rd, ok := asDecimal(r); ok {
				return decimalArith(op, ld, rd)
			}
		}
	}
	lf, lOK := asFloat(l)
	rf, rOK := asFloat(r)
	if !lOK || !rOK {
		return nil, serr.New("arithmetic requires numeric operands", "op", op)
	}
	switch op {
	case "+":
		return lf + rf, nil
	case "-":
		return lf - rf, nil
	case "*":
		return lf * rf, nil
	case "/":
		if rf == 0 {
			return nil, serr.New("division by zero")
		}
		return lf / rf, nil
	case "%":
		if rf == 0 {
			return nil, serr.New("division by zero")
		}
		return math.Mod(lf, rf), nil
	}
	return nil, serr.New("unhandled arithmetic operator", "op", op)
}

// intervalArith is iv op other for an interval left operand (or the
// interval of number * interval, which commutes).
func intervalArith(op string, iv bytdb.Interval, other any) (any, error) {
	if o, ok := other.(bytdb.Interval); ok {
		switch op {
		case "+":
			return iv.Add(o)
		case "-":
			return iv.Sub(o)
		}
		return nil, serr.New("operator does not exist: interval " + op + " interval")
	}
	f, ok := asFloat(other)
	if !ok {
		return nil, serr.New("arithmetic requires numeric operands", "op", op)
	}
	switch op {
	case "*":
		return iv.Mul(f)
	case "/":
		return iv.Div(f)
	}
	return nil, serr.New("operator does not exist: interval "+op+" number", "op", op)
}

// bitEval evaluates the bit-string operators (arithBit): the values are
// '0'/'1' strings; << and >> take an integer count; ~ is unary (its
// left operand is the parser's placeholder).
func bitEval(op string, l, r any) (any, error) {
	switch op {
	case "~":
		b, ok := r.(string)
		if !ok {
			return nil, serr.New("bit string operand expected", "op", op)
		}
		return bytdb.BitsNot(b), nil
	case "<<", ">>":
		b, bok := l.(string)
		n, nok := r.(int64)
		if !bok || !nok {
			return nil, serr.New("bit string and integer operands expected", "op", op)
		}
		return bytdb.BitsShift(b, n, op == "<<"), nil
	}
	a, aok := l.(string)
	b, bok := r.(string)
	if !aok || !bok {
		return nil, serr.New("bit string operands expected", "op", op)
	}
	return bytdb.BitsOp(op, a, b)
}

// moneyEval evaluates the operators typing marked as money ones (see
// arithKind and moneyArith): money values are int64 cents.
func moneyEval(kind arithKind, op string, l, r any) (any, error) {
	switch kind {
	case arithMoneyDiv:
		a, aok := l.(int64)
		b, bok := r.(int64)
		if !aok || !bok {
			return nil, serr.New("money operands expected", "op", op)
		}
		return bytdb.MoneyDivMoney(a, b)
	case arithMoneyFloat:
		// money * f, f * money, money / f.
		c, cok := l.(int64)
		other := r
		if !cok {
			c, cok = r.(int64)
			other = l
		}
		f, fok := asFloat(other)
		if !cok || !fok {
			return nil, serr.New("money and float operands expected", "op", op)
		}
		if op == "/" {
			return bytdb.MoneyDivFloat(c, f)
		}
		return bytdb.MoneyMulFloat(c, f)
	}
	a, aok := l.(int64)
	b, bok := r.(int64)
	if !aok || !bok {
		return nil, serr.New("money operands expected", "op", op)
	}
	switch op {
	case "+":
		return bytdb.MoneyAdd(a, b)
	case "-":
		return bytdb.MoneySub(a, b)
	case "*":
		return bytdb.MoneyMulInt(a, b)
	case "/":
		return bytdb.MoneyDivInt(a, b)
	}
	return nil, serr.New("unhandled money operator", "op", op)
}

// timeArith evaluates the operators typing marked as timestamp/interval
// ones (see arithKind): timestamp values are int64 microseconds.
func timeArith(kind arithKind, op string, l, r any) (any, error) {
	switch kind {
	case arithTsMinusTs:
		a, aok := l.(int64)
		b, bok := r.(int64)
		if !aok || !bok {
			return nil, serr.New("timestamp operands expected", "op", op)
		}
		return interval.Between(a, b)
	case arithIntervalNeg:
		iv, ok := r.(bytdb.Interval)
		if !ok {
			return nil, serr.New("interval operand expected", "op", "-")
		}
		return iv.Neg()
	case arithTsInterval:
		// timestamp ± interval, or interval + timestamp.
		ts, tsOK := l.(int64)
		iv, ivOK := r.(bytdb.Interval)
		if !tsOK {
			iv, ivOK = l.(bytdb.Interval)
			ts, tsOK = r.(int64)
		}
		if !tsOK || !ivOK {
			return nil, serr.New("timestamp and interval operands expected", "op", op)
		}
		if op == "-" {
			return interval.SubFrom(ts, iv)
		}
		return interval.AddTo(ts, iv)
	}
	return nil, serr.New("unhandled time arithmetic")
}

// staticJSONB reports whether an expression is jsonb-typed by shape:
// a jsonb column (resolved through the environment chain, so a
// correlated outer column counts), a ::jsonb cast, a jsonb-producing
// accessor, or a || / - chain over one. It decides which semantics the
// shared || and - spellings get in evalEx; a shape it cannot see
// through (CASE, coalesce, ...) reads as not-jsonb and falls back to
// the text/numeric operator, mirroring how Postgres resolves operators
// on unknown-typed operands.
func staticJSONB(env *exEnv, e Expr) bool {
	switch n := e.(type) {
	case *ExCol:
		for ev := env; ev != nil; ev = ev.outer {
			if ev.sc == nil {
				continue
			}
			if ord, err := ev.sc.resolve(n.Col); err == nil {
				return ev.sc.column(ord).Type == bytdb.TJSONB
			}
		}
	case *ExCast:
		return n.Type == "json" || n.Type == "jsonb"
	case *ExArith:
		switch n.Op {
		case "->", "#>": // ->> and #>> produce text, not jsonb
			return true
		case "||", "-":
			if n.Kind != arithUndecided {
				return n.Kind == arithJSONB
			}
			return staticJSONB(env, n.L) || staticJSONB(env, n.R)
		}
	case *exGroupRef:
		return n.typ == bytdb.TJSONB
	case *exAccRef:
		return n.typ == bytdb.TJSONB
	case *exUpAgg:
		return n.typ == bytdb.TJSONB
	case *exWinRef:
		return n.typ == bytdb.TJSONB
	case *exOrd:
		return n.typ == bytdb.TJSONB
	}
	return false
}

func asFloat(v any) (float64, bool) {
	switch n := v.(type) {
	case int64:
		return float64(n), true
	case float64:
		return n, true
	case bytdb.Decimal:
		// numeric -> float8, where a float context demands it: float
		// arithmetic, and the math functions without a numeric
		// implementation (plan decision Q9).
		return n.Float64(), true
	}
	return 0, false
}

// valText is a value's text form, as ::text renders it.
func valText(v any) string {
	switch x := v.(type) {
	case string:
		return x
	case int64:
		return strconv.FormatInt(x, 10)
	case float64:
		// Postgres's float8 output, not Go's %g: 1000000, not 1e+06.
		return bytdb.FormatFloat(x)
	case bytdb.Decimal:
		return x.String()
	case bytdb.Interval:
		return x.String()
	case bytdb.CIText:
		return string(x)
	case bytdb.JSONB:
		return string(x) // the stored text; typedText gives jsonb's output form
	case bool:
		if x {
			return "true"
		}
		return "false"
	case []byte:
		return `\x` + fmt.Sprintf("%x", x)
	}
	return fmt.Sprint(v)
}

// typedText renders a value as text by its static type. Timestamps and
// dates are int64 at runtime and a uuid is a []byte, so only the type
// can say whether 19782 means a count or 2024-02-29; valText alone
// rendered the count (deep-look D-24).
func typedText(v any, t bytdb.ColType) string {
	switch t {
	case bytdb.TTimestamp, bytdb.TTimestampNTZ:
		if x, ok := v.(int64); ok {
			return bytdb.FormatTimestampKind(x, t)
		}
	case bytdb.TDate:
		if x, ok := v.(int64); ok {
			return bytdb.FormatDate(x)
		}
	case bytdb.TUUID:
		if x, ok := v.([]byte); ok && len(x) == 16 {
			return bytdb.FormatUUID(x)
		}
	case bytdb.TMoney:
		if x, ok := v.(int64); ok {
			return bytdb.FormatMoney(x)
		}
	case bytdb.TJSONB:
		// The runtime value is the canonical compact text (a JSONB); its text
		// form is Postgres's jsonb output, {"a": 1, "bb": 2} (N-098).
		// This is the one rendering behind jsonb::text, assignment of
		// a jsonb to a text column, concat/format arguments and array
		// elements. The value is a JSONB; a plain string can still meet
		// a jsonb-typed position where the typing pass left a value
		// untyped.
		switch x := v.(type) {
		case bytdb.JSONB:
			return bytdb.FormatJSONB(string(x))
		case string:
			return bytdb.FormatJSONB(x)
		}
	}
	return valText(v)
}

// microsPerDay converts between the date (days) and timestamp
// (microseconds) representations.
const microsPerDay = 86_400_000_000

// castValFrom is castVal with the operand's static type known
// (ExCast.From, set by the typed bind pass; "" when the operand was an
// untyped literal or could not be typed). The conversions that depend
// on what the value IS, not just its Go kind, happen here; everything
// else is castVal's (deep-look D-24):
//
//	timestamp → date        floor(micros / micros-per-day): ts::date
//	date → timestamp        days * micros-per-day (midnight UTC)
//	typed → text            rendered by type: 2024-02-29, not 19782
//	integer → boolean       nonzero is true; boolean → integer is 1/0
func castValFrom(env *exEnv, v any, from bytdb.ColType, typ string) (any, error) {
	if v == nil || from == "" {
		return castVal(env, v, typ)
	}
	switch typ {
	case "text", "varchar", "name", "char", "bpchar", "cstring":
		// An interval's text follows the session's IntervalStyle
		// (N-069); every other type has one text form.
		if iv, ok := v.(bytdb.Interval); ok && from == bytdb.TInterval {
			if st := env.intervalStyle(); st != interval.StylePostgres {
				return iv.StyleText(st), nil
			}
		}
		return typedText(v, from), nil
	}
	to := castColType(typ)
	switch {
	case to == bytdb.TDate && bytdb.IsTimestamp(from):
		if micros, ok := v.(int64); ok {
			return bytdb.TimestampToDate(micros), nil // floored; infinities kept
		}
	case bytdb.IsTimestamp(to) && from == bytdb.TDate:
		if days, ok := v.(int64); ok {
			return bytdb.DateToTimestamp(days), nil
		}
	case to == bytdb.TBool && from == bytdb.TInt:
		if n, ok := v.(int64); ok {
			return n != 0, nil
		}
	case to == bytdb.TInt && from == bytdb.TBool && castColType(typ) == bytdb.TInt:
		if b, ok := v.(bool); ok {
			if b {
				return int64(1), nil
			}
			return int64(0), nil
		}
	case temporalType(from) && (numericType(to) || to == bytdb.TMoney || bitType(to) || to == bytdb.TBool):
		// Postgres has no cast from date or timestamp to a number, money,
		// a bit string or a boolean; the runtime value would silently be
		// the day or microsecond count (numeric, money and bit joined
		// int/float8 here in NP-25).
		return nil, serr.New("cannot cast type " + pgTypeName(from) + " to " + pgTypeName(to))
	// money (N-053): its runtime value is cents, so a cast out of it
	// must say what the cents mean. money -> numeric is the amount
	// (scale 2), money -> money is the value itself (castVal would read
	// an int64 as whole units), and Postgres has no money -> integer or
	// float8 cast, nor float8 -> money.
	case from == bytdb.TMoney && to == bytdb.TMoney:
		return v, nil
	case from == bytdb.TMoney && to == bytdb.TNumeric:
		if c, ok := v.(int64); ok {
			return castToNumeric(bytdb.MoneyToDecimal(c), typ)
		}
	case from == bytdb.TMoney || (to == bytdb.TMoney && from == bytdb.TFloat):
		return nil, serr.New("cannot cast type " + pgTypeName(from) + " to " + pgTypeName(to))
	// A bit string's runtime value is its '0'/'1' text, which castVal
	// would read as a decimal number; bit -> int4/int8 reads the bits
	// (N-053). Postgres has no other casts out of bit, and none from
	// bit varying to an integer.
	case from == bytdb.TBit && to == bytdb.TInt:
		if b, ok := v.(string); ok {
			switch typ {
			case "int", "int4", "integer":
				return bytdb.BitsToInt(b, 32)
			case "bigint", "int8":
				return bytdb.BitsToInt(b, 64)
			}
		}
		return nil, serr.New("cannot cast type bit to " + typ)
	case bitType(from) && !bitType(to) && to != bytdb.TString:
		return nil, serr.New("cannot cast type " + pgTypeName(from) + " to " + pgTypeName(to))
	}
	return castVal(env, v, typ)
}

// --- casts ---

// runtimeTypeName names a value's SQL type from its Go representation,
// for cast errors raised where the static type is unknown. int64 is
// reported as bigint, though it may stand for a date or timestamp — the
// typed pass routes those through castValFrom, which knows better.
func runtimeTypeName(v any) string {
	switch v.(type) {
	case int64:
		return "bigint"
	case float64:
		return "double precision"
	case bytdb.Decimal:
		return "numeric"
	case bytdb.Interval:
		return "interval"
	case bytdb.JSONB:
		return "jsonb"
	case []byte:
		return "bytea"
	case [16]byte:
		return "uuid"
	}
	return fmt.Sprintf("%T", v)
}

// castVal applies E::type. Casts exist for catalog compatibility:
// numbers and digit strings move between the integer/oid families,
// anything renders as text, and the reg* object-identifier types stay
// numeric (a name string resolves through the catalog: regIn).
func castVal(env *exEnv, v any, typ string) (any, error) {
	if strings.HasSuffix(typ, "[]") {
		switch typ {
		case "text[]", "varchar[]", "character varying[]":
			// '{a,b}'::text[] validates and canonicalizes the literal —
			// the array-typed value IS its canonical text (see
			// bytdb.TTextArray), so the cast is a parse+re-render.
			switch x := v.(type) {
			case nil:
				return nil, nil
			case string:
				canon, err := bytdb.CanonTextArray(x)
				if err != nil {
					return nil, err
				}
				return canon, nil
			}
			return nil, serr.New("cannot cast to text[]", "from", fmt.Sprintf("%T", v))
		}
		return nil, serr.New("array casts are not supported", "type", typ)
	}
	switch typ {
	case "oid", "int", "integer", "bigint", "smallint", "int2", "int4", "int8":
		// Every integer is an int64 at run time, but the narrowing casts
		// still range-check as Postgres's do (N-058): 3000000000::int4
		// is 22003 "integer out of range" there, and was 3000000000
		// here. The value keeps its int64 form; only the check is the
		// named type's. oid is left alone: it is unsigned in Postgres,
		// and bytdb's OIDs are small.
		switch x := v.(type) {
		case nil:
			return nil, nil
		case int64:
			return narrowInt(x, typ)
		case float64:
			n, err := floatToInt(x)
			if err != nil {
				return nil, intRangeErr(typ)
			}
			return narrowInt(n.(int64), typ)
		case bytdb.Decimal:
			// numeric -> bigint rounds half away from zero (2.5 is 3),
			// unlike float8 -> bigint's half to even. NaN and the
			// infinities have no integer and their own error (N-051).
			if !x.IsFinite() {
				return nil, specialToIntErr(x, typ)
			}
			n, ok := x.Int64()
			if !ok {
				return nil, intRangeErr(typ)
			}
			return narrowInt(n, typ)
		case string:
			n, err := strconv.ParseInt(strings.TrimSpace(x), 10, 64)
			if err == nil {
				_, err = narrowInt(n, typ)
			}
			switch {
			case err == nil:
				return n, nil
			case isRangeErr(err) && typ != "oid":
				// Text input names the value, as int4in/int8in do:
				// value "3000000000" is out of range for type integer.
				return nil, serr.New(`value "` + strings.TrimSpace(x) +
					`" is out of range for type ` + intTypeName(typ))
			}
			// Postgres names the type (integer, smallint, bigint), not
			// the spelling the cast used; oid keeps its own name.
			name := typ
			if typ != "oid" {
				name = intTypeName(typ)
			}
			return nil, serr.New("invalid input syntax for type "+name, "value", x)
		}
	// The object-identifier types: the value is the oid, and a string is
	// the type's text input, a number or a name resolved through the
	// catalog the type reads (regIn, regtypes.go; regclass since
	// deep-look D-51, the others since N-092). regoperator joined for
	// psql's \dAo (amopopr::regoperator, N-091).
	case "regclass", "regtype", "regnamespace", "regproc", "regprocedure", "regoper", "regoperator", "regrole":
		switch x := v.(type) {
		case nil:
			return nil, nil
		case int64:
			return x, nil
		case string:
			oid, err := env.d.regIn(typ, x)
			if err != nil {
				return nil, err
			}
			return oid, nil
		}
	case "text", "varchar", "name", "char", "bpchar", "cstring":
		if v == nil {
			return nil, nil
		}
		return valText(v), nil
	case "bool", "boolean":
		// Only the values Postgres has a boolean cast from: text input,
		// an integer (nonzero is true), a jsonb boolean, a boolean.
		// coerceLit passes every non-string through untouched, so 1.5,
		// now() or a jsonb object came out typed boolean (NP-25).
		switch x := v.(type) {
		case nil:
			return nil, nil
		case bool:
			return x, nil
		case string:
			return coerceLit(x, bytdb.TBool)
		case bytdb.CIText:
			return coerceLit(string(x), bytdb.TBool)
		case int64:
			return x != 0, nil
		case bytdb.JSONB:
			switch strings.TrimSpace(string(x)) {
			case "true":
				return true, nil
			case "false":
				return false, nil
			}
			return nil, serr.New("cannot cast jsonb value to type boolean")
		}
		return nil, serr.New("cannot cast type " + runtimeTypeName(v) + " to boolean")
	case "float", "float4", "float8", "real":
		switch x := v.(type) {
		case nil:
			return nil, nil
		case int64:
			return float64(x), nil
		case float64:
			return x, nil
		case bytdb.Decimal:
			return x.Float64(), nil
		case string:
			return coerceLit(x, bytdb.TFloat)
		}
	case "timestamp", "timestamptz":
		// timestamp text keeps its written clock and drops any zone,
		// timestamptz text is placed in its zone (N-124). An int64 is
		// already microseconds: the kinds share them, the session time
		// zone being UTC.
		kind := castColType(typ)
		switch x := v.(type) {
		case nil:
			return nil, nil
		case int64: // already micros-since-epoch
			return x, nil
		case string:
			return bytdb.ParseTimestampKind(x, kind)
		case time.Time: // a bound Go time under an explicit cast ($1::timestamptz)
			return coerceLit(x, kind)
		}
	case "date":
		switch x := v.(type) {
		case nil:
			return nil, nil
		case int64: // already days-since-epoch
			return x, nil
		case string:
			return bytdb.ParseDate(x)
		case time.Time:
			return coerceLit(x, bytdb.TDate)
		}
	case "uuid":
		switch x := v.(type) {
		case nil:
			return nil, nil
		case []byte:
			if len(x) == 16 {
				return x, nil
			}
		case string:
			return bytdb.ParseUUID(x)
		}
	case "bytea":
		// '\x0203'::bytea reads bytea text input as a bytea column does
		// (coerceLit: the hex form, else the bytes as written). It used
		// to be "unsupported cast"; overlay's untyped replacement beside
		// a bytea needs it (N-067).
		switch x := v.(type) {
		case nil:
			return nil, nil
		case []byte:
			return x, nil
		case string:
			return coerceLit(x, bytdb.TBytes)
		}
	case "json", "jsonb":
		// '{"a":1}'::jsonb validates and canonicalizes — the jsonb
		// value is its canonical text as a JSONB (see bytdb.TJSONB), so
		// the cast is a parse+re-render, exactly like ::text[]. A JSONB
		// is canonical already: jsonb::jsonb is the identity.
		switch x := v.(type) {
		case nil:
			return nil, nil
		case bytdb.JSONB:
			return x, nil
		case string:
			return canonJSONBVal(x)
		}
	}
	if isNumericCast(typ) {
		return castToNumeric(v, typ)
	}
	if tm, ok := intervalCastTypmod(typ); ok {
		return castToInterval(v, tm, env.intervalStyle())
	}
	if varying, n, ok := bitCastSpec(typ); ok {
		return castToBits(v, varying, n)
	}
	if typ == "citext" {
		switch x := v.(type) {
		case nil:
			return nil, nil
		case bytdb.CIText:
			return x, nil
		case string:
			return bytdb.CIText(x), nil
		}
		return bytdb.CIText(valText(v)), nil // Postgres casts bool (and inet) to citext as their text
	}
	if typ == "money" {
		// An untyped or numeric source: text is money text, a number is
		// whole units (see moneyAssign). A money source never gets here:
		// castValFrom passes it through.
		if v == nil {
			return nil, nil
		}
		return moneyAssign(v)
	}
	return nil, serr.New("unsupported cast", "type", typ)
}

// castToBits is E::bit(n) or E::varbit(n) (N-053): text parses as bit
// text, an integer becomes its low n bits (bit(n) only), and the length
// applies as an explicit cast does — bit(n) pads with zeros or
// truncates, varbit(n) only truncates.
func castToBits(v any, varying bool, n int) (any, error) {
	switch x := v.(type) {
	case nil:
		return nil, nil
	case string:
		bits, err := bytdb.ParseBits(x)
		if err != nil {
			return nil, err
		}
		return bytdb.FitBits(bits, n, varying), nil
	case int64:
		if varying {
			return nil, serr.New("cannot cast type bigint to bit varying")
		}
		return bytdb.IntToBits(x, n), nil
	}
	return nil, serr.New("cannot cast to bit", "from", fmt.Sprintf("%T", v))
}

// castToInterval is E::interval[modifier] (N-053): text parses (a bare
// number in the modifier's last unit, a leading sign as the session's
// IntervalStyle reads it), an interval passes, and the modifier then
// truncates and rounds as Postgres's interval_scale does.
func castToInterval(v any, tm int32, st interval.Style) (any, error) {
	switch x := v.(type) {
	case nil:
		return nil, nil
	case string:
		return interval.ParseTypmodStyle(x, tm, st)
	case bytdb.Interval:
		return interval.Adjust(x, tm)
	}
	return nil, serr.New("cannot cast to interval", "from", fmt.Sprintf("%T", v))
}

// --- functions with arguments ---

// evalFunc applies a whitelisted catalog/utility function. Unknown
// names parse fine and error only here — if a query's rows never
// reach them (empty catalog tables), the query succeeds.
func evalFunc(env *exEnv, name string, args []any) (any, error) {
	// The function library (funcs.go) first; the switch below holds the
	// functions that predate it.
	if v, ok, err := callScalarFunc(env, name, args); ok {
		return v, err
	}
	argN := func(i int) any {
		if i < len(args) {
			return args[i]
		}
		return nil
	}
	switch name {
	case "now", "transaction_timestamp", "statement_timestamp", "clock_timestamp":
		// All four report the evaluation instant. Postgres freezes now()
		// per transaction; bytdb evaluates per call — documented, and
		// close enough for the dominant insert-a-timestamp use.
		return time.Now().UnixMicro(), nil
	case "current_date":
		u := time.Now().UTC()
		return time.Date(u.Year(), u.Month(), u.Day(), 0, 0, 0, 0, time.UTC).Unix() / 86400, nil
	case "gen_random_uuid":
		// A version-4 random UUID, as pgcrypto/Postgres 13+ define it.
		var b [16]byte
		if _, err := crand.Read(b[:]); err != nil {
			return nil, serr.Wrap(err, "op", "gen_random_uuid")
		}
		b[6] = (b[6] & 0x0f) | 0x40 // version 4
		b[8] = (b[8] & 0x3f) | 0x80 // RFC 4122 variant
		return b[:], nil
	case "coalesce":
		for _, a := range args {
			if a != nil {
				return a, nil
			}
		}
		return nil, nil
	case "nullif":
		t, err := checkPred(argN(0), OpEQ, argN(1))
		if err != nil {
			return nil, err
		}
		if t == triTrue {
			return nil, nil
		}
		return argN(0), nil
	case "lower":
		if s, ok := argN(0).(string); ok {
			return strings.ToLower(s), nil
		}
		return nil, nil
	case "upper":
		if s, ok := argN(0).(string); ok {
			return strings.ToUpper(s), nil
		}
		return nil, nil
	case "length", "char_length", "character_length":
		if s, ok := argN(0).(string); ok {
			return int64(utf8.RuneCountInString(s)), nil
		}
		if b, ok := argN(0).([]byte); ok && name == "length" {
			return int64(len(b)), nil // length(bytea) counts bytes
		}
		return nil, nil
	case "format_type":
		return formatType(argN(0), argN(1)), nil
	case "pg_get_userbyid":
		return sysDatabase, nil
	case "pg_table_is_visible", "pg_function_is_visible", "pg_type_is_visible":
		return true, nil
	case "pg_relation_is_publishable":
		return true, nil
	case "pg_get_indexdef":
		oid, ok := argN(0).(int64)
		if !ok {
			return nil, nil
		}
		colNo, _ := argN(1).(int64)
		return indexdef(env.d, oid, colNo), nil
	case "array_to_string":
		// array_to_string(array, delim [, nullStr]): joins the elements.
		// Postgres semantics: NULL array or delimiter yields NULL; NULL
		// elements are skipped in the 2-arg form and rendered as
		// nullStr in the 3-arg form.
		if len(args) < 2 || len(args) > 3 {
			return nil, serr.New("array_to_string requires 2 or 3 arguments")
		}
		if args[0] == nil || args[1] == nil {
			return nil, nil
		}
		arr, okA := args[0].(string)
		delim, okD := args[1].(string)
		if !okA || !okD {
			return nil, serr.New("array_to_string requires a text array and a text delimiter")
		}
		elems, err := bytdb.ParseTextArray(arr)
		if err != nil {
			return nil, err
		}
		nullStr, haveNullStr := "", false
		if len(args) == 3 && args[2] != nil {
			if nullStr, haveNullStr = args[2].(string); !haveNullStr {
				return nil, serr.New("array_to_string null-string must be text")
			}
		}
		parts := make([]string, 0, len(elems))
		for _, e := range elems {
			if e == nil {
				if haveNullStr {
					parts = append(parts, nullStr)
				}
				continue
			}
			parts = append(parts, e.(string))
		}
		return strings.Join(parts, delim), nil
	case "array_length":
		// array_length(array, dim): only dimension 1 exists, and — as
		// in Postgres — the length of an empty array is NULL, not 0.
		if len(args) != 2 {
			return nil, serr.New("array_length requires 2 arguments")
		}
		if args[0] == nil || args[1] == nil {
			return nil, nil
		}
		arr, okA := args[0].(string)
		dim, okD := args[1].(int64)
		if !okA || !okD {
			return nil, serr.New("array_length requires a text array and an integer dimension")
		}
		elems, err := bytdb.ParseTextArray(arr)
		if err != nil {
			return nil, err
		}
		if dim != 1 || len(elems) == 0 {
			return nil, nil
		}
		return int64(len(elems)), nil
	case "pg_get_constraintdef":
		oid, ok := argN(0).(int64)
		if !ok {
			return nil, nil
		}
		return constraintdef(env.d, oid), nil
	case "pg_get_expr":
		// bytdb's expression columns (pg_attrdef.adbin) hold rendered
		// SQL text, not node trees, so "decompiling" is the identity;
		// NULL in, NULL out covers the probes on empty columns
		// (indpred, prqual, ...).
		if s, ok := argN(0).(string); ok {
			return s, nil
		}
		return nil, nil
	case "pg_get_viewdef":
		if oid, ok := argN(0).(int64); ok {
			for i, vd := range env.d.e.Views() {
				if viewOID(i) == oid {
					return vd.Query, nil
				}
			}
		}
		return nil, nil
	case "pg_get_partkeydef",
		"pg_get_triggerdef", "pg_get_ruledef",
		"pg_get_statisticsobjdef_columns",
		"col_description", "shobj_description":
		return nil, nil
	case "pg_table_size", "pg_total_relation_size", "pg_relation_size",
		"pg_indexes_size", "pg_database_size", "pg_tablespace_size":
		// Sizes read as 0 bytes. pg_database_size and pg_tablespace_size
		// joined the others for psql's \l+ and \db+ Size columns (N-089).
		return int64(0), nil
	case "pg_size_pretty":
		return "0 bytes", nil
	case "pg_encoding_to_char":
		// Postgres's numbering (catfuncs.go): 6 is UTF8, the database's
		// encoding; a number that names no encoding is ''. It answered
		// UTF8 for every argument before N-091 added the table for
		// pg_char_to_encoding.
		switch x := argN(0).(type) {
		case int64:
			return encodingName(x), nil
		case string: // an untyped literal: pg_encoding_to_char('6')
			if n, err := strconv.ParseInt(strings.TrimSpace(x), 10, 64); err == nil {
				return encodingName(n), nil
			}
		}
		return nil, nil
	case "lastval":
		return env.d.seq.lastval()
	case "currval":
		s, ok := argN(0).(string)
		if !ok {
			return nil, serr.New("currval requires a sequence name")
		}
		return env.d.seq.currval(s)
	case "nextval":
		s, err := seqByArg(env, argN(0))
		if err != nil {
			return nil, err
		}
		// Backstop for validateRowExpr: an evaluation context with no
		// statement transaction must fail, not dereference nil.
		if env.tx == nil {
			return nil, serr.New("nextval is not allowed here", "sequence", s)
		}
		v, err := env.tx.NextVal(s)
		if err != nil {
			return nil, err
		}
		env.d.seq.record(s, v)
		return v, nil
	case "setval":
		s, err := seqByArg(env, argN(0))
		if err != nil {
			return nil, err
		}
		v, ok := argN(1).(int64)
		if !ok {
			return nil, serr.New("setval requires an integer value")
		}
		called := true // 2-arg setval: v counts as already returned
		if len(args) > 2 {
			b, ok := argN(2).(bool)
			if !ok {
				return nil, serr.New("setval's third argument must be a boolean")
			}
			called = b
		}
		if env.tx == nil { // see nextval
			return nil, serr.New("setval is not allowed here", "sequence", s)
		}
		if table, col, ok := identityBySeqName(env.d.e, s); ok {
			// An identity column's implied sequence (t_id_seq — what
			// information_schema and pg_get_serial_sequence report, and
			// what pg_dump's setval lines name): move the column's counter
			// so the next draw follows v, or is v when is_called is false.
			// RestartIdentityAfter, not RestartIdentity(v+1): v+1 wraps
			// at MaxInt64 (NP-25).
			restart := env.tx.RestartIdentity
			if called {
				restart = env.tx.RestartIdentityAfter
			}
			if err := restart(table, col, v); err != nil {
				return nil, err
			}
			env.d.seq.record(identitySeqName(table, col), v)
			return v, nil
		}
		if err := env.tx.SetVal(s, v, called); err != nil {
			return nil, err
		}
		// As in Postgres, setval also repositions the session's currval.
		env.d.seq.record(s, v)
		return v, nil
	}
	return nil, serr.New("function "+name+" does not exist", "function", name)
}

// formatType is pg_catalog.format_type(typid, typmod).
func formatType(typid, typmod any) any {
	oid, ok := typid.(int64)
	if !ok {
		return nil
	}
	name := ""
	switch oid {
	case 0:
		// InvalidOid, as in a prefix operator's oprleft (N-093).
		return "-"
	case 16:
		name = "boolean"
	case 17:
		name = "bytea"
	case 19:
		name = "name"
	case 20:
		name = "bigint"
	case 21:
		name = "smallint"
	case 23:
		name = "integer"
	case 25:
		name = "text"
	case 26:
		name = "oid"
	case 700:
		name = "real"
	case 701:
		name = "double precision"
	case 1043:
		name = "character varying"
		if m, ok := typmod.(int64); ok && m >= 4 {
			return fmt.Sprintf("character varying(%d)", m-4)
		}
	case 1009:
		name = "text[]"
	case 1082:
		name = "date"
	case 1114:
		name = "timestamp without time zone"
	case 1184:
		name = "timestamp with time zone"
	case 2950:
		name = "uuid"
	case 3802:
		name = "jsonb"
	case 790:
		name = "money"
	case 1560, 1562:
		// bit(n) and bit varying(n): the typmod is n itself.
		name = "bit"
		if oid == 1562 {
			name = "bit varying"
		}
		if m, ok := typmod.(int64); ok && m > 0 {
			return fmt.Sprintf("%s(%d)", name, m)
		}
	case bytdb.CITextOID:
		name = "citext"
	case 1186:
		// interval's typmod is Postgres's own packing of field range and
		// precision (see interval.Typmod).
		name = "interval"
		if m, ok := typmod.(int64); ok && m > 0 && m <= math.MaxInt32 {
			return name + interval.FormatTypmod(int32(m))
		}
	case 1700:
		// numeric's typmod packs precision in the high 16 bits and an
		// 11-bit two's-complement scale (Postgres 15+ allows negative
		// ones) in the low bits, plus the 4-byte header Postgres counts.
		name = "numeric"
		if m, ok := typmod.(int64); ok && m >= 4 {
			m -= 4
			scale := m & 0x7ff
			if scale >= 0x400 {
				scale -= 0x800
			}
			return fmt.Sprintf("numeric(%d,%d)", m>>16&0xffff, scale)
		}
	default:
		// The rest of pg_type (the reg* types, the pseudo-types) prints
		// as its typname, quoted where Postgres quotes it ("any"), and
		// an oid naming no type as ???, as in Postgres.
		if n, ok := regCatalog().typName[oid]; ok {
			return quoteIdent(n)
		}
		return "???"
	}
	return name
}

// indexdef renders pg_get_indexdef for one of the catalog's index
// oids; colNo > 0 returns just that key column, as an identifier. psql keeps the
// text after " USING " for its Indexes: listing.
func indexdef(d *DB, oid int64, colNo int64) any {
	for _, desc := range d.userDescs() {
		var name string
		var cols []int
		var descs []bool
		unique := false
		found := false
		if oid == indexOID(desc.ID, 0) {
			name, cols, unique, found = bytdb.PKConstraintName(desc.Name), desc.PKCols, true, true
		} else {
			for _, ix := range desc.Indexes {
				if oid == indexOID(desc.ID, ix.ID) {
					name, cols, unique, found = ix.Name, ix.Cols, ix.Unique, true
					descs = ix.Desc
					break
				}
			}
		}
		if !found {
			continue
		}
		if colNo > 0 {
			// The per-column form prints the key column as an identifier,
			// quoted when it needs to be ("Odd Col"), as Postgres's
			// pg_get_indexdef_worker does for a column key (N-141).
			if int(colNo) <= len(cols) {
				return quoteIdent(desc.Columns[cols[colNo-1]].Name)
			}
			return ""
		}
		return formatIndexDef(desc, name, cols, descs, unique)
	}
	return nil
}

// formatIndexDef renders pg_get_indexdef's text for one index of desc:
// its name, key columns (ordinals) in key order, which of them order
// descending (nil: none) and whether it is unique. The primary key's
// index is (PKConstraintName, PKCols, nil, true).
//
// It is indexdef's body, split out for pg_indexes (NP-46), which holds
// the descriptor and the index already. pg_indexes used to call
// indexdef by oid for every index, and indexdef finds an oid by walking
// every table: O(tables² × indexes) per build, rebuilt after every DDL.
func formatIndexDef(desc *bytdb.TableDesc, name string, cols []int, descs []bool, unique bool) string {
	keys := make([]string, len(cols))
	for i, o := range cols {
		keys[i] = quoteIdent(desc.Columns[o].Name) // identifiers quoted as pg_get_indexdef quotes them
		if i < len(descs) && descs[i] {
			keys[i] += " DESC"
		}
	}
	u := ""
	if unique {
		u = "UNIQUE "
	}
	return fmt.Sprintf("CREATE %sINDEX %s ON public.%s USING btree (%s)",
		u, quoteIdent(name), quoteIdent(desc.Name), strings.Join(keys, ", "))
}

// constraintdef renders pg_get_constraintdef for a pg_constraint oid,
// in Postgres's shape:
//
//	p  PRIMARY KEY (a, b)
//	u  UNIQUE (a)
//	c  CHECK ((expr))
//	f  FOREIGN KEY (a) REFERENCES t(b) [ON DELETE CASCADE]
//
// Key constraints share their backing index's oid (see pg_constraint
// in syscat.go), so the p/u arms match on indexOID. Only unique indexes
// qualify: a plain index's oid is not a constraint and renders NULL,
// as an unknown oid does in Postgres.
func constraintdef(d *DB, oid int64) any {
	colList := func(desc *bytdb.TableDesc, ords []int) string {
		names := make([]string, len(ords))
		for i, o := range ords {
			names[i] = desc.Columns[o].Name
		}
		return strings.Join(names, ", ")
	}
	for _, desc := range d.userDescs() {
		if oid == indexOID(desc.ID, 0) {
			return "PRIMARY KEY (" + colList(desc, desc.PKCols) + ")"
		}
		for _, ix := range desc.Indexes {
			if ix.Unique && !ix.IndexOnly && oid == indexOID(desc.ID, ix.ID) {
				return "UNIQUE (" + colList(desc, ix.Cols) + ")"
			}
		}
		for i, ck := range desc.Checks {
			if oid == checkOID(desc.ID, i) {
				return "CHECK ((" + ck.Expr + "))"
			}
		}
		for i := range desc.ForeignKeys {
			if oid != fkOID(desc.ID, i) {
				continue
			}
			fk := &desc.ForeignKeys[i]
			cols := make([]string, len(fk.Cols))
			for j, ord := range fk.Cols {
				cols[j] = desc.Columns[ord].Name
			}
			def := "FOREIGN KEY (" + strings.Join(cols, ", ") + ") REFERENCES " +
				fk.RefTable + "(" + strings.Join(fk.RefCols, ", ") + ")"
			if fk.OnDelete == bytdb.FKCascade {
				def += " ON DELETE CASCADE"
			}
			return def
		}
	}
	return nil
}

// --- scalar subqueries ---

// evalSubquery runs a scalar subquery for the current row. The
// subquery's FROM binds normally; any predicate that does not resolve
// in its own scope re-lowers to a Cond, whose eval-time resolution
// reaches the enclosing rows through the environment chain — that is
// the whole correlation mechanism. The result is the single item's
// value from the single row; zero rows read as NULL.
func runScalarSub(env *exEnv, sel *Select) (any, error) {
	if subNeedsExecutor(env.d, sel, subScalar) {
		return scalarFromExecutor(env, sel) // ORDER BY, LIMIT, GROUP BY, ...: D-27
	}
	if len(sel.Union) > 0 {
		return nil, serr.New("UNION in a scalar subquery is not supported")
	}
	if sel.Star || len(sel.Items) != 1 {
		return nil, serr.New("a scalar subquery must select exactly one column")
	}
	it := sel.Items[0]
	if sel.GroupBy != nil || sel.Having != nil {
		return nil, serr.New("GROUP BY in a scalar subquery is not supported")
	}
	fp, empty, err := prepareSubFrom(env, sel)
	if err != nil {
		return nil, err
	}

	// A single aggregate item — (SELECT count(*) FROM ... WHERE
	// correlated) — folds the matching rows into one accumulator. An
	// empty invocation still reports the accumulator's zero-row value
	// (count 0, min/max/sum/avg NULL).
	if it.Agg != AggNone {
		acc := accum{fn: it.Agg, ord: -1}
		if !it.Star {
			ord, err := fp.sc.resolve(it.Col)
			if err != nil {
				// (select sum(t.n) from t2): the enclosing query's
				// column alone, so the enclosing query's aggregate in
				// Postgres (aggQuery.outerOnly).
				if _, _, ok := fp.sc.resolveIn(outerScopes(env), it.Col); ok {
					return nil, outerOnlyAggErr()
				}
				return nil, err
			}
			t := fp.sc.column(ord).Type
			if err := aggArgCheck(it.Agg, t, ""); err != nil {
				return nil, err // avg(money), as Postgres words it
			}
			if (it.Agg == AggSum || it.Agg == AggAvg) && !numericType(t) && t != bytdb.TInterval && t != bytdb.TMoney {
				return nil, serr.New(it.Agg.name()+" requires a numeric column",
					"column", it.Col.String())
			}
			if err := aggArgCheck(it.Agg, t, ""); err != nil {
				return nil, err
			}
			tot := sumArgType(it.Agg, t, int8Col(fp.sc.column(ord), fp.sc.storedOrd(ord))) // N-094
			acc.ord, acc.intSum, acc.numArg = ord, intSumType(tot), tot == bytdb.TNumeric
			acc.money = t == bytdb.TMoney
			acc.spec = &accumSpec{elemType: t} // array_agg renders by it
		} else if it.Agg != AggCount {
			return nil, serr.New("only COUNT takes *", "function", it.Agg.name())
		}
		sub := &exEnv{d: env.d, tx: env.tx, sc: fp.sc, outer: env}
		// The scans decode only the columns sel can read (colneed.go),
		// as the SELECT executors' do (N-160): the run reads row values
		// only through names sel holds (the aggregate's argument, the
		// WHERE and ON, correlated or not), and a name that belongs to
		// an enclosing query counts as this level's when a table here
		// has such a column, so the mask can only hold too much. With a
		// mask, a scan its index covers fetches no row: (select
		// count(*) from c where a = 0) reads index entries alone, per
		// outer row when correlated. The plan is kept across outer rows
		// (prepareSubFrom), so the analysis is set once, on the plan's
		// first run, and its masks are computed once too (needCols).
		fp.readSubColumnsOf(sel, env)
		var addErr error
		if !empty {
			// The one call folds every row, so an order-free one lets
			// the scan fetch them in any order (N-153), as an
			// aggregate query's calls do (aggQuery.anyOrder).
			run := runJoinLent
			if it.Agg.orderFree() {
				run = runJoinAnyOrder
			}
			err = run(env.tx, fp, sub, func(vals []any) bool {
				sub.row = vals
				addErr = acc.add(sub, vals)
				return addErr == nil
			})
		}
		if err != nil {
			return nil, err
		}
		if addErr != nil {
			return nil, addErr
		}
		return acc.value(), nil
	}

	itemEx := itemToExpr(it)
	sub := &exEnv{d: env.d, tx: env.tx, sc: fp.sc, outer: env}

	// SELECT DISTINCT collapses duplicates before the one-row rule (and
	// before OFFSET/LIMIT) apply, so it cannot share the streaming
	// skip/take below — a thousand rows of the same value are one row.
	// Collection still stops early: OFFSET+2 distinct values decide the
	// outcome whatever LIMIT says (LIMIT only shrinks the set further).
	if sel.Distinct {
		seen := map[string]bool{}
		var vals []any
		var evalErr error
		budget := env.d.budget()
		var kb []byte // every row's key, reused (NP-42); only a new key is copied, into seen
		if !empty {
			err = runJoinLent(env.tx, fp, sub, func(rowVals []any) bool {
				rowEnv := *sub
				rowEnv.row = rowVals
				var v any
				if v, evalErr = evalEx(&rowEnv, itemEx); evalErr != nil {
					return false
				}
				var e error
				if kb, e = appendHashKey1(kb[:0], v); e != nil {
					evalErr = serr.Wrap(e, "op", "encode row for dedup")
					return false
				}
				if seen[string(kb)] {
					return true
				}
				seen[string(kb)] = true
				vals = append(vals, v)
				// A huge OFFSET keeps collecting up to OFFSET+2 distinct
				// values, so the set is charged like any other in-memory
				// row set (NP-19).
				if evalErr = budget.check(len(vals)); evalErr != nil {
					return false
				}
				return int64(len(vals)) < satAdd(sel.Offset, 2)
			})
		}
		if err != nil {
			return nil, err
		}
		if evalErr != nil {
			return nil, evalErr
		}
		if sel.Offset > 0 {
			if sel.Offset >= int64(len(vals)) {
				vals = nil
			} else {
				vals = vals[sel.Offset:]
			}
		}
		if sel.Limit >= 0 && int64(len(vals)) > sel.Limit {
			vals = vals[:sel.Limit]
		}
		switch len(vals) {
		case 0:
			return nil, nil
		case 1:
			return vals[0], nil
		}
		return nil, serr.New("more than one row returned by a scalar subquery")
	}

	var out any
	skip, take := sel.Offset, sel.Limit
	count := int64(0)
	var evalErr error
	if !empty {
		err = runJoinLent(env.tx, fp, sub, func(vals []any) bool {
			if skip > 0 {
				skip--
				return true
			}
			if take >= 0 && count >= take {
				return false
			}
			count++
			if count > 1 {
				return false
			}
			rowEnv := *sub
			rowEnv.row = vals
			out, evalErr = evalEx(&rowEnv, itemEx)
			return evalErr == nil
		})
	}
	if err != nil {
		return nil, err
	}
	if evalErr != nil {
		return nil, evalErr
	}
	if count > 1 {
		return nil, serr.New("more than one row returned by a scalar subquery")
	}
	return out, nil
}

// dedupScalars keeps each distinct value's first occurrence — the
// single-column analogue of dedupRows, for subquery shapes that
// materialize one value per row (ANY/ALL lists, ARRAY(SELECT ...)).
func dedupScalars(vals []any) ([]any, error) {
	seen := make(map[string]bool, len(vals))
	out := vals[:0]
	var kb []byte // every value's key, reused (NP-42); only a new key is copied, into seen
	for _, v := range vals {
		var err error
		if kb, err = appendHashKey1(kb[:0], v); err != nil {
			return nil, serr.Wrap(err, "op", "encode value for dedup")
		}
		if seen[string(kb)] {
			continue
		}
		seen[string(kb)] = true
		out = append(out, v)
	}
	return out, nil
}

// evalArraySub runs ARRAY(SELECT ...): every row's single value,
// rendered as a Postgres array literal ("{}" when empty). The
// subquery's single output column sorts ascending when it has any
// ORDER BY (the one psql writes is ORDER BY 1).
//
// typ is the column's static type (ExSub.Typ, "" when the typed bind
// pass could not tell), which every element renders by: a date column
// gives {2024-03-05}, not its day number (N-079).
func runArraySub(env *exEnv, sel *Select, typ bytdb.ColType) (any, error) {
	if subNeedsExecutor(env.d, sel, subArray) {
		res, err := runSubSelect(env, sel) // D-27: ORDER BY in full, LIMIT, ...
		if err != nil {
			return nil, err
		}
		if err := oneColumn(res, "ARRAY(SELECT ...)"); err != nil {
			return nil, err
		}
		// The executed subquery knows its column's type for certain;
		// the static one is only the fallback.
		if len(res.Types) > 0 && res.Types[0] != "" {
			typ = res.Types[0]
		}
		return textArrayValue(env, subColumnValues(res), func(int) bytdb.ColType { return typ }), nil
	}
	if sel.Star || len(sel.Items) != 1 {
		return nil, serr.New("ARRAY(SELECT ...) must select exactly one column")
	}
	it := sel.Items[0]
	if it.Agg != AggNone || sel.GroupBy != nil || sel.Having != nil || len(sel.Union) > 0 {
		return nil, serr.New("this ARRAY(SELECT ...) shape is not supported")
	}
	fp, empty, err := prepareSubFrom(env, sel)
	if err != nil {
		return nil, err
	}
	itemEx := itemToExpr(it)
	sub := &exEnv{d: env.d, tx: env.tx, sc: fp.sc, outer: env}
	// The whole value set is read, so a first scan its index covers
	// collects it from the entries alone (readSubColumnsOf, N-163).
	fp.readSubColumnsOf(sel, env)
	var vals []any
	var evalErr error
	// The subquery's value set is held in memory while the outer query
	// probes it, so it is charged like any row set (see rowbudget.go).
	budget := env.d.budget()
	if !empty {
		err = runJoinLent(env.tx, fp, sub, func(rowVals []any) bool {
			rowEnv := *sub
			rowEnv.row = rowVals
			var v any
			if v, evalErr = evalEx(&rowEnv, itemEx); evalErr != nil {
				return false
			}
			vals = append(vals, v)
			evalErr = budget.check(len(vals))
			return evalErr == nil
		})
	}
	if err != nil {
		return nil, err
	}
	if evalErr != nil {
		return nil, evalErr
	}
	// ARRAY(SELECT DISTINCT ...): dedup before the optional sort — the
	// surviving set is the same either way, and first-occurrence order
	// is what an unsorted DISTINCT yields.
	if sel.Distinct {
		if vals, err = dedupScalars(vals); err != nil {
			return nil, err
		}
	}
	if len(sel.OrderBy) > 0 {
		slices.SortStableFunc(vals, orderCmp)
	}
	return textArrayValue(env, vals, func(int) bytdb.ColType { return typ }), nil
}

// selectHasAgg reports whether any select item is or contains an
// aggregate call.
func selectHasAgg(sel *Select) bool {
	for _, it := range sel.Items {
		if it.Agg != AggNone || (it.Ex != nil && findAgg(it.Ex) != AggNone) {
			return true
		}
	}
	return false
}

// evalExistsSub runs EXISTS (SELECT ...): whether the (possibly
// correlated) subquery yields any row; its select list is irrelevant.
func runExistsSub(env *exEnv, sel *Select) (any, error) {
	if subNeedsExecutor(env.d, sel, subExists) {
		// GROUP BY, HAVING, UNION, LIMIT 0, ...: run it and see whether
		// any row comes back (deep-look D-27).
		res, err := runSubSelect(env, sel)
		if err != nil {
			return nil, err
		}
		return len(res.Rows) > 0, nil
	}
	// An ungrouped aggregate yields exactly one row whatever its input,
	// so EXISTS (SELECT count(*) ... WHERE false) is true (it was false:
	// deep-look D-21). A grouped one went to the executor above.
	if selectHasAgg(sel) {
		return true, nil
	}
	fp, empty, err := prepareSubFrom(env, sel)
	if err != nil {
		return nil, err
	}
	found := false
	if !empty {
		sub := &exEnv{d: env.d, tx: env.tx, sc: fp.sc, outer: env}
		err = runJoinLent(env.tx, fp, sub, func([]any) bool {
			found = true
			return false
		})
		if err != nil {
			return nil, err
		}
	}
	return found, nil
}

// decorrelate rewrites the predicates of a subquery condition that do
// not resolve in the subquery's own scope into Cond leaves. WHERE
// clauses go through decorrelateCollect (corrsub.go), which also
// extracts pushable correlated conjuncts as scan-bound templates.
func decorrelate(e BoolExpr, sc *scope) BoolExpr {
	switch n := e.(type) {
	case nil:
		return nil
	case *Pred:
		// A side counts as local when this scope resolves it or claims
		// it without resolving it (ambiguous, or a missing column of an
		// inner table): the latter stays a Pred so the subquery's own
		// executor reports the error, rather than becoming a Cond that
		// lookupVal would evaluate per outer row.
		local := func(c ColRef) bool {
			_, err := sc.resolve(c)
			return err == nil || sc.claims(c)
		}
		ok := n.Item.Agg == AggNone && local(n.Item.Col)
		if ok && n.RItem != nil {
			ok = local(n.RItem.Col)
		}
		if ok {
			return n
		}
		return &Cond{Ex: predExpr(n)}
	case *Not:
		return &Not{Expr: decorrelate(n.Expr, sc)}
	case *And:
		out := &And{Exprs: make([]BoolExpr, len(n.Exprs))}
		for i, sub := range n.Exprs {
			out.Exprs[i] = decorrelate(sub, sc)
		}
		return out
	case *Or:
		out := &Or{Exprs: make([]BoolExpr, len(n.Exprs))}
		for i, sub := range n.Exprs {
			out.Exprs[i] = decorrelate(sub, sc)
		}
		return out
	}
	return e // Cond resolves at eval time already
}

// predExpr renders a legacy predicate back as an expression.
func predExpr(pr *Pred) Expr {
	l := Expr(&ExCol{Col: pr.Item.Col})
	switch pr.Op {
	case OpIsNull:
		return &ExIsNull{E: l}
	case OpIsNotNull:
		return &ExIsNull{E: l, Not: true}
	}
	var r Expr
	if pr.RItem != nil {
		r = &ExCol{Col: pr.RItem.Col}
	} else {
		r = &ExLit{Val: pr.Val}
	}
	return &ExCmp{Op: pr.Op, L: l, R: r}
}

// itemToExpr renders a select item back as an expression (aggregates
// are rejected before this point).
func itemToExpr(it SelectItem) Expr {
	switch {
	case it.Ex != nil:
		return it.Ex
	case it.IsLit:
		return &ExLit{Val: it.Lit, Name: it.LitName}
	}
	return &ExCol{Col: it.Col}
}

// --- static shape (Describe) ---

// exprType is the column type an expression reports, best-effort;
// shapes with no static type read as text.
func exprType(sc *scope, e Expr) bytdb.ColType {
	switch n := e.(type) {
	case *ExLit:
		if n.Typ != "" {
			return n.Typ // converted by the typed bind pass
		}
		return litType(n.Val)
	case *ExSub:
		// The typed bind pass records a scalar subquery's column type;
		// this used to fall through to text, so (SELECT max(n) ...) was
		// described as text and pgx could not scan it into an int
		// (deep-look D-25).
		if n.Typ != "" {
			return n.Typ
		}
	case *ExArray:
		// ARRAY[...] is text[], bytdb's one array type (N-084); its
		// elements' own type lives in ExArray.Types.
		return bytdb.TTextArray
	case *ExIndex:
		if n.Elem != "" {
			return n.Elem // the typing pass's element type (N-097)
		}
	case *ExCol:
		if ord, err := sc.resolve(n.Col); err == nil {
			return sc.column(ord).Type
		}
		// An enclosing query's column (scope.outers): a correlated
		// aggregate argument types like a local one.
		if lvl, ord, ok := sc.resolveOuter(n.Col); ok {
			return sc.outers[lvl].column(ord).Type
		}
	case *ExCmp, *ExAny, *ExIsNull, *ExIn, *ExAnd, *ExOr, *ExNot, *ExBetween, *ExDistinct:
		return bytdb.TBool
	case *ExAgg:
		if t, ok := n.Fn.fixedType(); ok { // count, the D-53 aggregates
			return t
		}
		// Mirrors the accumulator: SUM keeps an integer or numeric
		// argument's type and is float otherwise; AVG is numeric over
		// integers and numerics, float otherwise; MIN/MAX surface the
		// argument's type.
		var t bytdb.ColType
		switch {
		case n.Arg != nil:
			t = sumArgType(n.Fn, exprType(sc, n.Arg), int8Expr(sc.colLookup(), n.Arg)) // N-094
		case !n.Star:
			if ord, err := sc.resolve(n.Col); err == nil {
				c := sc.column(ord)
				t = sumArgType(n.Fn, c.Type, int8Col(c, sc.storedOrd(ord)))
			}
		}
		if t != "" {
			return sumAvgType(n.Fn, t)
		}
	case *ExFunc:
		switch n.Name {
		case "coalesce", "greatest", "least":
			// The arguments' common type, as the bind pass unifies them:
			// coalesce(sum(x), 0) is a number, not text (D-25).
			return branchType(sc, n.Args)
		case "nullif":
			if len(n.Args) > 0 {
				return exprType(sc, n.Args[0])
			}
		case "exists":
			return bytdb.TBool
		}
		if f, ok := scalarFuncs[n.Name]; ok {
			return f.resultType(sc, n)
		}
		if t, ok := funcTypes[n.Name]; ok {
			return t
		}
	case *ExCase:
		// The first branch that has a type decides, skipping NULL and
		// untyped literals: CASE WHEN ... THEN NULL ELSE n END is n's
		// type, not text (D-25).
		branches := make([]Expr, 0, len(n.Whens)+1)
		for _, w := range n.Whens {
			branches = append(branches, w.Then)
		}
		if n.Else != nil {
			branches = append(branches, n.Else)
		}
		return branchType(sc, branches)
	case *ExCast:
		return castColType(n.Type)
	case *exGroupRef:
		return n.typ
	case *exAccRef:
		return n.typ
	case *exUpAgg:
		return n.typ
	case *exWinRef:
		return n.typ
	case *exOrd:
		return n.typ
	case *ExWindow:
		return n.resultType(sc)
	case *ExArith:
		switch n.Op {
		case "->", "#>":
			return bytdb.TJSONB
		case "->>", "#>>":
			return bytdb.TString
		}
		// Each operand's type is computed exactly once. The "-" arm
		// previously recursed into both operands for the JSONB check and
		// then again for the float check below; on a left-nested chain of
		// binary minus that doubling compounds to 2^depth calls, so a
		// 30-term `SELECT 0-0-0-...` burned seconds of CPU in type
		// derivation alone (surfaced by FuzzExec as a hung worker).
		lt, rt := exprType(sc, n.L), exprType(sc, n.R)
		// Date arithmetic: date ± integer is a date, date - date a day
		// count (D-23; it was described as an integer before).
		switch {
		case lt == bytdb.TDate && rt == bytdb.TInt && (n.Op == "+" || n.Op == "-"),
			lt == bytdb.TInt && rt == bytdb.TDate && n.Op == "+":
			return bytdb.TDate
		case lt == bytdb.TDate && rt == bytdb.TDate && n.Op == "-":
			return bytdb.TInt
		}
		switch n.Op {
		case "||":
			if arrayKind(n.Kind) {
				return bytdb.TTextArray // array_cat/append/prepend (N-088)
			}
			if lt == bytdb.TJSONB || rt == bytdb.TJSONB {
				return bytdb.TJSONB
			}
			if bitType(lt) && bitType(rt) {
				return bytdb.TVarBit // bit || bit (N-053)
			}
			if lt == bytdb.TBytes && rt == bytdb.TBytes {
				return bytdb.TBytes // bytea || bytea (N-095)
			}
			return bytdb.TString
		case "-":
			if lt == bytdb.TJSONB || rt == bytdb.TJSONB {
				return bytdb.TJSONB
			}
		}
		// Intervals (N-053), as the typed bind pass resolves them: with
		// a timestamp or date the result is a timestamp, otherwise an
		// interval; timestamp - timestamp is an interval.
		switch {
		case n.Kind == arithMoneyDiv:
			return bytdb.TFloat
		case n.Kind == arithMoney || n.Kind == arithMoneyFloat:
			return bytdb.TMoney
		case lt == bytdb.TMoney && rt == bytdb.TMoney && n.Op == "/":
			return bytdb.TFloat
		case lt == bytdb.TMoney || rt == bytdb.TMoney:
			return bytdb.TMoney
		case n.Kind == arithBit:
			return bytdb.TBit
		case n.Kind == arithIntervalNeg || n.Kind == arithTsMinusTs:
			return bytdb.TInterval
		case n.Kind == arithTsInterval:
			// The timestamp operand's kind; a date operand (cast by the
			// typing pass, or not yet typed) is date + interval, a
			// timestamp without time zone in Postgres (N-124).
			return tsKindOf(lt, rt)
		case lt == bytdb.TInterval || rt == bytdb.TInterval:
			if temporalType(lt) || temporalType(rt) {
				return tsKindOf(lt, rt)
			}
			return bytdb.TInterval
		case bytdb.IsTimestamp(lt) && bytdb.IsTimestamp(rt) && n.Op == "-":
			return bytdb.TInterval
		}
		if lt == bytdb.TFloat || rt == bytdb.TFloat {
			return bytdb.TFloat
		}
		if lt == bytdb.TNumeric || rt == bytdb.TNumeric {
			return bytdb.TNumeric
		}
		if n.Op == "^" {
			return bytdb.TFloat // integer ^ integer is float8 (powArith)
		}
		return bytdb.TInt
	}
	return bytdb.TString
}

// sumAvgType is an aggregate's result type given its argument's: SUM
// keeps an integer or numeric type and is float otherwise; AVG is
// numeric over integers and numerics (Postgres: avg(bigint) is
// numeric), float otherwise. Other aggregates (MIN, MAX) keep the
// argument's type.
func sumAvgType(fn AggFunc, arg bytdb.ColType) bytdb.ColType {
	if fn.bitOp() != "" && bitType(arg) {
		// bit_and/or/xor(bit) return bit, for a bit varying argument
		// too (N-067); over integers they keep the argument's type.
		return bytdb.TBit
	}
	if arg == bytdb.TInterval && (fn == AggSum || fn == AggAvg) {
		return bytdb.TInterval // interval totals and averages (N-053)
	}
	if arg == bytdb.TMoney && fn == AggSum {
		return bytdb.TMoney // money totals; avg(money) does not exist (aggArgCheck)
	}
	switch fn {
	case AggSum:
		if arg == bytdb.TInt || arg == bytdb.TNumeric {
			return arg
		}
		return bytdb.TFloat
	case AggAvg:
		if arg == bytdb.TInt || arg == bytdb.TNumeric {
			return bytdb.TNumeric
		}
		return bytdb.TFloat
	}
	return arg
}

// branchType is the common type of expressions that must agree (CASE
// branches, COALESCE arguments): the first that is not a NULL or an
// untyped string literal, widened to float when integer and float mix;
// text when every branch is untyped.
func branchType(sc *scope, es []Expr) bytdb.ColType {
	var out bytdb.ColType
	for _, e := range es {
		// Untyped literals take the other branches' type, so they don't
		// decide it. That includes an untyped placeholder, which is what
		// Describe sees: coalesce($1, now()) is a timestamptz column, as
		// the bound statement executes (N-078). Read as text, $1 made the
		// column text while the rows carried timestamps.
		if lit, ok := e.(*ExLit); ok && lit.Typ == "" {
			switch lit.Val.(type) {
			case nil, string, Param:
				continue
			}
		}
		t := exprType(sc, e)
		switch {
		case out == "":
			out = t
		case numericType(out) && numericType(t) && out != t:
			out = widerNumeric(out, t)
		}
	}
	if out == "" {
		return bytdb.TString
	}
	return out
}

var funcTypes = map[string]bytdb.ColType{
	// ARRAY(SELECT ...) parses as a call of "array" (funcCall) and is
	// text[], bytdb's one array type (N-084).
	"array":                      bytdb.TTextArray,
	"pg_table_is_visible":        bytdb.TBool,
	"pg_function_is_visible":     bytdb.TBool,
	"pg_type_is_visible":         bytdb.TBool,
	"pg_relation_is_publishable": bytdb.TBool,
	"pg_table_size":              bytdb.TInt,
	"pg_total_relation_size":     bytdb.TInt,
	"pg_relation_size":           bytdb.TInt,
	"pg_indexes_size":            bytdb.TInt,
	"pg_database_size":           bytdb.TInt,
	"pg_tablespace_size":         bytdb.TInt,
	"length":                     bytdb.TInt,
	"char_length":                bytdb.TInt,
	"character_length":           bytdb.TInt,
	"array_length":               bytdb.TInt, // was described as text (found with N-079)
	"lastval":                    bytdb.TInt,
	"currval":                    bytdb.TInt,
	"nextval":                    bytdb.TInt,
	"setval":                     bytdb.TInt,
	"now":                        bytdb.TTimestamp,
	"transaction_timestamp":      bytdb.TTimestamp,
	"statement_timestamp":        bytdb.TTimestamp,
	"clock_timestamp":            bytdb.TTimestamp,
	"current_date":               bytdb.TDate,
	"gen_random_uuid":            bytdb.TUUID,
	// Text, so pg_char_to_encoding(pg_encoding_to_char(n)) types: an
	// untyped result was refused by its argument check (N-091).
	"pg_encoding_to_char": bytdb.TString,
	// The rest of the catalog functions evalFunc's switch serves, text
	// in Postgres (pg_get_userbyid is name there, which bytdb's catalogs
	// carry as text). Untyped, they made an enclosing call fail to
	// resolve: regexp_replace(pg_get_indexdef(oid), ...) was 42883
	// (N-142).
	"format_type":                     bytdb.TString,
	"pg_get_userbyid":                 bytdb.TString,
	"pg_get_indexdef":                 bytdb.TString,
	"pg_get_constraintdef":            bytdb.TString,
	"pg_get_expr":                     bytdb.TString,
	"pg_get_viewdef":                  bytdb.TString,
	"pg_get_partkeydef":               bytdb.TString,
	"pg_get_triggerdef":               bytdb.TString,
	"pg_get_ruledef":                  bytdb.TString,
	"pg_get_statisticsobjdef_columns": bytdb.TString,
	"col_description":                 bytdb.TString,
	"shobj_description":               bytdb.TString,
	"pg_size_pretty":                  bytdb.TString,
	"array_to_string":                 bytdb.TString,
}

func castColType(typ string) bytdb.ColType {
	switch typ {
	case "oid", "int", "integer", "bigint", "smallint", "int2", "int4", "int8",
		"regclass", "regtype", "regnamespace", "regproc", "regprocedure",
		"regoper", "regoperator", "regrole":
		return bytdb.TInt
	case "bool", "boolean":
		return bytdb.TBool
	case "float", "float4", "float8", "real":
		return bytdb.TFloat
	case "numeric", "decimal":
		return bytdb.TNumeric
	case "timestamptz":
		return bytdb.TTimestamp
	case "timestamp":
		return bytdb.TTimestampNTZ // timestamp without time zone (N-124)
	case "date":
		return bytdb.TDate
	case "uuid":
		return bytdb.TUUID
	case "bytea":
		return bytdb.TBytes
	case "money":
		return bytdb.TMoney
	case "citext":
		return bytdb.TCIText
	case "json", "jsonb":
		return bytdb.TJSONB
	case "text[]", "varchar[]", "character varying[]":
		// castVal canonicalizes these into the one array type; typing
		// them as text let '{a}'::text[] slip past array-only checks.
		return bytdb.TTextArray
	}
	if isNumericCast(typ) { // numeric(p,s)
		return bytdb.TNumeric
	}
	if _, ok := intervalCastTypmod(typ); ok { // interval, interval day to second(3)
		return bytdb.TInterval
	}
	if varying, _, ok := bitCastSpec(typ); ok {
		if varying {
			return bytdb.TVarBit
		}
		return bytdb.TBit
	}
	return bytdb.TString
}

// exprName is the output column name an expression carries when no
// alias is given: Postgres's rule, in figureName (colnames.go).
func exprName(e Expr) string {
	name, _ := figureName(e)
	return name
}
