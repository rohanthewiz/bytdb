package sql

import "github.com/rohanthewiz/bytdb"

// Statement is one parsed SQL statement.
type Statement interface{ stmt() }

// PredOp is a predicate's comparison operator.
type PredOp int

const (
	OpEQ PredOp = iota
	OpNE
	OpLT
	OpLE
	OpGT
	OpGE
	OpIsNull
	OpIsNotNull
	OpRegex     // ~   POSIX regex match
	OpNotRegex  // !~
	OpRegexI    // ~*  case-insensitive
	OpNotRegexI // !~*
	// The LIKE family shares the regex ops' execution path: the
	// pattern (%: any run, _: any one character, backslash escapes)
	// compiles to an anchored regex in checkPred. Postgres's operator
	// spellings (~~, ~~*) appear in EXPLAIN output.
	OpLike     // LIKE
	OpNotLike  // NOT LIKE
	OpILike    // ILIKE (case-insensitive)
	OpNotILike // NOT ILIKE
	// The jsonb boolean operators ride the Pred machinery like the
	// pattern family: never pushed into scans, evaluated by checkPred
	// (see jsonb_ops.go). The value-producing operators (-> ->> #> #>>
	// || -) are ExArith ops instead — they yield jsonb/text, not
	// booleans, so they live in expressions.
	OpContains     // @>  left document contains right
	OpContainedBy  // <@  left document is contained in right
	OpKeyExists    // ?   text key/element exists
	OpKeyExistsAny // ?|  any of a text[] of keys exists
	OpKeyExistsAll // ?&  all of a text[] of keys exist
)

// Param is a $n placeholder (1-based), parsed wherever a literal may
// appear and replaced by the n-th bound argument at execution.
type Param int

// BoolExpr is a WHERE or HAVING condition: a tree of AND/OR/NOT over
// Pred leaves, evaluated with SQL three-valued logic (a comparison
// against NULL is unknown; a row or group matches only when the tree
// is definitely true).
type BoolExpr interface{ boolExpr() }

// And and Or are n-ary: the parser flattens chains of the same
// operator.
type And struct{ Exprs []BoolExpr }
type Or struct{ Exprs []BoolExpr }
type Not struct{ Expr BoolExpr }

// Pred is a leaf predicate: item op literal, item op item, or item
// IS [NOT] NULL. Items are plain columns in WHERE and ON; in HAVING
// they may also be aggregate calls. A literal-first comparison is
// normalized at parse time, so the left side is always an item.
type Pred struct {
	Item  SelectItem
	Op    PredOp
	Val   any         // literal right side; nil for IS [NOT] NULL or when RItem is set
	RItem *SelectItem // column (in HAVING: aggregate) right side; nil when comparing with Val
	// Bound marks a Val a placeholder was bound to, as ExLit.Bound
	// does for an expression leaf (N-080).
	Bound bool
}

// Cond is a leaf evaluated by the general expression evaluator: any
// condition the legacy Pred shape cannot express (function calls,
// CASE, IN, casts, subqueries, bare boolean operands, ...). Cond
// leaves never push into scans; they filter rows after retrieval.
type Cond struct{ Ex Expr }

func (*And) boolExpr()  {}
func (*Or) boolExpr()   {}
func (*Not) boolExpr()  {}
func (*Pred) boolExpr() {}
func (*Cond) boolExpr() {}

// Expr is a general scalar expression, evaluated per row with
// eval-time name resolution (an unresolved column falls back to the
// enclosing query's scope, which is what makes correlated subqueries
// work). Boolean operators are expressions too, so one grammar parses
// every context; simple shapes are lowered back to Pred/SelectItem
// after parsing to keep index pushdown and literal coercion.
type Expr interface{ expr() }

// ExLit is a literal value or a $n Param; Name is the output column
// name a folded system function carries ("" reads as "?column?").
//
// Typ is set by the typed bind pass (typecheck.go) when it converted
// an untyped literal for its context: '2024-01-01' compared with a date
// column becomes an int64 day number, and Typ records that it is a date
// — the runtime value alone cannot say (an int64 is also an int or a
// timestamp). "" means the value's Go kind is its type (litType).
type ExLit struct {
	Val  any
	Name string
	Typ  bytdb.ColType
	// Bound marks a value a placeholder was bound to ($1), rather than
	// one written in the SQL. An embedded caller binds a date or
	// timestamp as its runtime form, an int64 of days or microseconds,
	// so such an integer still compares with a date or timestamp; an
	// integer written in the SQL does not, as in Postgres (N-080,
	// compatible).
	Bound bool
}

// ExCol is a column reference.
type ExCol struct{ Col ColRef }

// ExAgg is an aggregate call inside an expression; only supported
// where aggregates may appear (it errors elsewhere). The argument is
// Col (a plain column), Star (COUNT(*)), or Arg (a general
// expression, evaluated per input row). Distinct makes the aggregate
// consume each distinct non-NULL argument value once (COUNT(DISTINCT
// x), SUM(DISTINCT x), ...).
type ExAgg struct {
	Fn       AggFunc
	Col      ColRef
	Star     bool
	Arg      Expr
	Distinct bool
	// Sep is string_agg's delimiter, evaluated per row (deep-look D-53).
	Sep Expr
	// Filter is FILTER (WHERE cond): only rows for which cond is true
	// feed the aggregate.
	Filter Expr
	// OrderBy is the ORDER BY inside the call — string_agg(x, ',' ORDER
	// BY y), array_agg(x ORDER BY y) — the order values are combined in.
	OrderBy []OrderItem
	// LevelsUp is how many query levels out from the one it is written
	// in the call belongs to: Postgres's agglevelsup, the innermost
	// level among the columns its argument, ORDER BY and FILTER read,
	// and 0 when they read none (count(*), sum(1)). The typing pass sets
	// it (aggLevel, outer_agg.go); the parser leaves it 0. A call with
	// LevelsUp > 0 is moved to the query that owns it (Select.OuterAggs)
	// when that query is a SELECT and the call sits where it may;
	// one that reaches an executor still in place is refused there.
	LevelsUp int
	// upTyp is the call's result type as the typing pass found it, kept
	// for a call with LevelsUp > 0: the exUpAgg that replaces it is typed
	// by it, since the subquery it sits in cannot resolve the owner's
	// columns to type the call again.
	upTyp bytdb.ColType
	// deepLevel is set when the typing pass counted toward LevelsUp what
	// the subqueries in the call's parts read (N-164, levelFrame): the
	// executor's outerOnly check looks at the call's own columns only,
	// so it must not overrule LevelsUp then (accumFor).
	deepLevel bool
	// pinned keeps the call where it is written: its level is in doubt
	// (part of a subquery in its parts went untyped). The hoist leaves it
	// in place, and one with LevelsUp > 0 is refused when it runs (N-164).
	pinned bool
	// moved is how many levels out the hoist carried the call (its
	// LevelsUp then), 0 for a call that sits where it was written. The
	// calls it holds keep the levels typing gave them, counted from
	// where they were written, so a walk of its parts for a query further
	// out starts this much deeper than the owner (aggHoist.upCalls,
	// N-165).
	moved int
}

// plainAgg reports whether a call is the legacy shape a SelectItem can
// carry (Agg + Col or Star): none of the extended parts.
func (n *ExAgg) plainAgg() bool {
	return n.Arg == nil && !n.Distinct && n.Sep == nil && n.Filter == nil && len(n.OrderBy) == 0
}

// ExAnd / ExOr / ExNot are boolean operators within an expression.
type ExAnd struct{ Exprs []Expr }
type ExOr struct{ Exprs []Expr }
type ExNot struct{ E Expr }

// ExCmp compares two subexpressions (including the regex operators).
type ExCmp struct {
	Op   PredOp
	L, R Expr
}

// ExAny is L op ANY(R) or, when All is set, L op ALL(R). R is an
// ARRAY[...] constructor, a subquery, or a value that reads as an
// array (a []any or a Postgres '{...}' array-literal string). ANY is
// true when the comparison holds for some element; ALL when it holds
// for every element.
type ExAny struct {
	Op   PredOp
	L, R Expr
	All  bool
}

// ExArray is the ARRAY[e1, e2, ...] constructor. bytdb has no
// first-class array type: on the right of op ANY(...) / op ALL(...) the
// elements are compared one by one, and anywhere else the constructor
// evaluates to the text form of a one-dimensional array ("{a,b}").
//
// Types holds each element's static type, recorded by the typed bind
// pass (typer.array) after it has resolved the elements to one common
// type, as Postgres does. Evaluation needs it because the runtime
// values cannot say what they are: a timestamp and a date are both
// int64, a uuid is a []byte, money is int64 cents. Without it,
// ARRAY[now()] rendered the timestamp's microseconds (N-079). It is nil
// when the pass did not run over the node, and an entry is "" where the
// pass could not type the element; either way those elements render by
// their Go kind, as before.
type ExArray struct {
	Elems []Expr
	Types []bytdb.ColType
}

// ExIsNull is E IS [NOT] NULL.
type ExIsNull struct {
	E   Expr
	Not bool
}

// ExBetween is E [NOT] BETWEEN [SYMMETRIC] Lo AND Hi, kept as one node
// so E, Lo and Hi are each evaluated exactly once (NP-11).
//
// The parser used to desugar every BETWEEN into the comparisons it is
// defined as (E >= Lo AND E <= Hi; SYMMETRIC tries both bound orders),
// which references E two or four times. The references shared one
// pointer, so the tree was really a DAG, but every later pass (bind,
// type, eval, EXPLAIN) walks it as a tree: chaining BETWEEN SYMMETRIC
// fifteen deep — about 400 bytes of SQL — made 4^15 paths and hung the
// process, and a volatile operand (nextval) drew two to four times per
// row. The parser still desugars when every duplicated operand is a
// plain column or literal (betweenTail), so col BETWEEN a AND b keeps
// its index range pushdown; this node carries every other shape.
//
//	asymmetric  E >= Lo AND E <= Hi
//	SYMMETRIC   (E >= Lo AND E <= Hi) OR (E >= Hi AND E <= Lo)
//	NOT         the three-valued negation of either
//
// LoConv and HiConv are set by the typing pass when comparing E with
// that bound converts E first (a date E against a timestamp bound is
// widened to timestamp; a citext E against a text bound is cast to
// text). Each is a cast template whose E is nil: evaluation applies it
// to E's single value, rather than wrapping E in a cast and evaluating
// it once per bound. nil means E's value compares as is.
type ExBetween struct {
	E, Lo, Hi      Expr
	Not, Sym       bool
	LoConv, HiConv *ExCast
}

// ExDistinct is L IS [NOT] DISTINCT FROM R: equality that treats two
// NULLs as equal and a NULL against a value as different, never NULL.
// It was a CASE over IS NULL tests and a comparison, which referenced
// each operand twice: a chain of 35 doubled to 2^35 paths, and nextval
// drew twice (NP-11). As one node each operand is evaluated once.
type ExDistinct struct {
	L, R Expr
	Not  bool
}

// ExIn is E [NOT] IN (list...).
type ExIn struct {
	E    Expr
	List []Expr
	Not  bool
}

// ExCase is both CASE forms: with Operand, each When compares = to
// it; without, each When is a boolean condition. A missing ELSE is
// NULL.
type ExCase struct {
	Operand Expr
	Whens   []ExWhen
	Else    Expr
	// OpLowered marks a CASE the parser built for an operator, x IS
	// [NOT] TRUE/FALSE or a IS [NOT] DISTINCT FROM b: Postgres names
	// those columns ?column?, not case (N-087, figureName).
	OpLowered bool
}

type ExWhen struct{ When, Then Expr }

// ExFunc is a function call by (lowercased, unqualified) name.
// Unknown functions parse fine and error only if evaluated.
type ExFunc struct {
	Name string
	Args []Expr
}

// ExCast is E::type; Type is the lowercased base name, keeping a
// trailing "[]" for array types (which parse but do not evaluate).
//
// From is the operand's static type, filled in by the typed bind pass
// ("" when unknown — an untyped literal, parsed as text input of the
// target type). Timestamps and dates are both int64 at runtime and a
// uuid is a []byte, so without it ts::date returned raw microseconds and
// u::text raw bytes (deep-look D-24). The pass also inserts casts of its
// own: date to timestamp where the two are compared, and typed values to
// text under ||.
type ExCast struct {
	E    Expr
	Type string
	From bytdb.ColType
	// Func is the function name a function-style cast was written with
	// (int8(x), date(ts): see funcStyleCast), which Postgres names the
	// output column after; "" for an x::type or CAST(x AS type) cast.
	Func string
	// SignFold marks a cast of a number whose sign the parser folded
	// into it: -1::int, which runs as (-1)::int. Postgres reads it as
	// -(1::int), an operator, and names the column ?column? rather than
	// int4; only the name follows that reading (N-087, figureName).
	SignFold bool
}

// ExIndex is E[Idx], an array or vector subscript (N-097). Kind and
// Elem are the typing pass's decision (subscript.go): how E's text is
// indexed and the element's type. An undecided node (a tree the pass
// did not type) refuses to evaluate, as every subscript did before.
type ExIndex struct {
	E, Idx Expr
	Kind   idxKind
	Elem   bytdb.ColType
}

// ExArith is arithmetic, string concatenation, or a jsonb value
// operator: + - * / % || and -> ->> #> #>>. A unary minus parses as
// 0 - E. The shared spellings (|| and -) pick jsonb semantics at
// evaluation when an operand is statically jsonb (see staticJSONB).
type ExArith struct {
	Op   string
	L, R Expr
	// Kind, for the shared spellings || and -, is the typing pass's
	// decision between the jsonb operator and the text/numeric one
	// (deep-look D-44). Deciding per row re-derived both operands'
	// static types at every node of a chain — quadratic in its length.
	// arithUndecided (what the parser builds) defers to that runtime
	// derivation (staticJSONB), for trees the pass did not type.
	Kind arithKind
	// Elem, for the array kinds of || (N-088), is the static type of
	// the result array's elements ("" when the pass could not tell).
	// Evaluation renders the appended or prepended element through it
	// (arrayElemText), since its runtime value cannot always say what it
	// is (a timestamp is an int64); typing reads it back when the result
	// is itself an operand of ||, as in array[1] || 2 || 3.
	Elem bytdb.ColType
	// Fn, for an array kind, is the function the operator was written
	// as — array_cat, array_append or array_prepend (N-090) — and ""
	// for ||. The call types and evaluates as the operator does, but
	// names its output column and shows in EXPLAIN as the call, and
	// re-typing it applies the function's argument rules, not ||'s
	// (arrayConcatCall): its untyped second argument is an element.
	Fn string
}

// arithKind is ExArith.Kind.
type arithKind uint8

const (
	arithUndecided arithKind = iota
	arithJSONB               // jsonb || jsonb, jsonb - key
	arithPlain               // text concatenation or arithmetic
	// The interval operators whose operands' runtime values cannot say
	// which operator was meant (N-053): a timestamp is an int64, so
	// int64 - int64 could be bigint subtraction or timestamp -
	// timestamp, and int64 - Interval could be a timestamp minus an
	// interval or the parser's 0 - E for unary minus. Typing decides
	// and records it here; evaluation dispatches on it.
	arithTsMinusTs   // timestamp - timestamp: an interval
	arithTsInterval  // timestamp ± interval, interval + timestamp: a timestamp
	arithIntervalNeg // -interval (the parser's 0 - E)
	// money (N-053) is an int64 of cents at runtime, so its operators
	// are typed apart from bigint's: their overflow is "money out of
	// range", a float factor rounds back to cents, and money / money is
	// a float8 ratio rather than integer division.
	arithMoney      // money ± money, money * / integer, integer * money
	arithMoneyFloat // money * / float8 (or numeric), float8 * money
	arithMoneyDiv   // money / money: float8
	// arithBit is & | # ~ << >> on bit strings (N-053), whose runtime
	// values are '0'/'1' strings — text to the untyped evaluator.
	arithBit
	// The array operators || resolves to when an operand is an array
	// (N-088), Postgres's three functions behind it. An array's runtime
	// value is its text ("{a,b}"), so without them || joined the two
	// texts: {a,b}{c}. Unlike every other kind they are not NULL-strict
	// (see arrayConcat).
	arithArrayCat     // array || array: array_cat
	arithArrayAppend  // array || element: array_append
	arithArrayPrepend // element || array: array_prepend
)

// arrayKind reports whether k is one of the array || operators.
func arrayKind(k arithKind) bool {
	return k == arithArrayCat || k == arithArrayAppend || k == arithArrayPrepend
}

// ExSub is a scalar subquery, executed lazily per row with the
// enclosing scopes visible for correlation. Typ is its single output
// column's static type, recorded by the typed bind pass so the result
// can be described without re-typing the subquery ("" when unknown).
type ExSub struct {
	Sel *Select
	Typ bytdb.ColType
}

// walkExpr visits e and its subexpressions pre-order; visit returning
// false skips a node's children. A subquery's own expressions are not
// entered — an *ExSub is visited as a leaf (callers that care recurse
// into its Select themselves).
func walkExpr(e Expr, visit func(Expr) bool) {
	if e == nil || !visit(e) {
		return
	}
	switch n := e.(type) {
	case *exRow:
		// A row constructor outside a comparison survives the parse to
		// be refused later (errRowConstructor). Its elements are walked
		// (NP-36) so that numParams counts their placeholders. Otherwise
		// select ($1, $2) declared no parameters, and the caller saw
		// "wrong number of parameters" instead of the real refusal.
		for _, el := range n.Elems {
			walkExpr(el, visit)
		}
	case *ExAgg:
		walkExpr(n.Arg, visit)
		walkExpr(n.Sep, visit)
		walkExpr(n.Filter, visit)
		for _, o := range n.OrderBy {
			walkExpr(o.Ex, visit)
		}
	case *ExAnd:
		for _, sub := range n.Exprs {
			walkExpr(sub, visit)
		}
	case *ExOr:
		for _, sub := range n.Exprs {
			walkExpr(sub, visit)
		}
	case *ExNot:
		walkExpr(n.E, visit)
	case *ExCmp:
		walkExpr(n.L, visit)
		walkExpr(n.R, visit)
	case *ExAny:
		walkExpr(n.L, visit)
		walkExpr(n.R, visit)
	case *ExIsNull:
		walkExpr(n.E, visit)
	case *ExBetween:
		walkExpr(n.E, visit)
		walkExpr(n.Lo, visit)
		walkExpr(n.Hi, visit)
	case *ExDistinct:
		walkExpr(n.L, visit)
		walkExpr(n.R, visit)
	case *ExIn:
		walkExpr(n.E, visit)
		for _, sub := range n.List {
			walkExpr(sub, visit)
		}
	case *ExCase:
		walkExpr(n.Operand, visit)
		for _, w := range n.Whens {
			walkExpr(w.When, visit)
			walkExpr(w.Then, visit)
		}
		walkExpr(n.Else, visit)
	case *ExFunc:
		for _, a := range n.Args {
			walkExpr(a, visit)
		}
	case *ExCast:
		walkExpr(n.E, visit)
	case *ExIndex:
		walkExpr(n.E, visit)
		walkExpr(n.Idx, visit)
	case *ExArray:
		for _, sub := range n.Elems {
			walkExpr(sub, visit)
		}
	case *ExWindow:
		walkExpr(n.Arg, visit)
		walkExpr(n.Offset, visit)
		walkExpr(n.Default, visit)
		walkExpr(n.Sep, visit)
		walkExpr(n.Filter, visit)
		for _, sub := range n.Partition {
			walkExpr(sub, visit)
		}
		for _, o := range n.OrderBy {
			walkExpr(o.Ex, visit)
		}
		if n.Frame != nil {
			walkExpr(n.Frame.Start.Offset, visit)
			walkExpr(n.Frame.End.Offset, visit)
		}
	case *ExArith:
		walkExpr(n.L, visit)
		walkExpr(n.R, visit)
	}
}

func (*ExLit) expr()      {}
func (*ExCol) expr()      {}
func (*ExAgg) expr()      {}
func (*ExAnd) expr()      {}
func (*ExOr) expr()       {}
func (*ExNot) expr()      {}
func (*ExCmp) expr()      {}
func (*ExAny) expr()      {}
func (*ExIsNull) expr()   {}
func (*ExIn) expr()       {}
func (*ExBetween) expr()  {}
func (*ExDistinct) expr() {}
func (*ExCase) expr()     {}
func (*ExFunc) expr()     {}
func (*ExCast) expr()     {}
func (*ExIndex) expr()    {}
func (*ExArray) expr()    {}
func (*ExWindow) expr()   {}
func (*ExArith) expr()    {}
func (*ExSub) expr()      {}

// walkPreds visits every leaf predicate in the tree.
func walkPreds(e BoolExpr, visit func(*Pred) error) error {
	switch n := e.(type) {
	case nil:
		return nil
	case *Pred:
		return visit(n)
	case *Not:
		return walkPreds(n.Expr, visit)
	case *And:
		for _, sub := range n.Exprs {
			if err := walkPreds(sub, visit); err != nil {
				return err
			}
		}
	case *Or:
		for _, sub := range n.Exprs {
			if err := walkPreds(sub, visit); err != nil {
				return err
			}
		}
	}
	return nil
}

// AggFunc is an aggregate function in a select list, HAVING, or
// ORDER BY.
type AggFunc int

const (
	AggNone AggFunc = iota
	AggCount
	AggSum
	AggAvg
	AggMin
	AggMax
	// deep-look D-53
	AggStringAgg // string_agg(text, delimiter)
	AggArrayAgg  // array_agg(x): bytdb's text[] (elements as text)
	AggBoolAnd   // bool_and(bool)
	AggBoolOr    // bool_or(bool)
	// AggEvery is bool_and spelled every: it runs as bool_and and keeps
	// its own name for its output column, as Postgres's every(bool)
	// does (N-087). Last among the values so the others keep theirs.
	// N-067: the bitwise aggregates, over integers and bit strings.
	AggBitAnd // bit_and(x): x & x & ...
	AggBitOr  // bit_or(x)
	AggBitXor // bit_xor(x), Postgres 14+
	AggEvery  // every(bool): bool_and under the SQL-standard name
)

var aggNames = map[string]AggFunc{
	"count": AggCount, "sum": AggSum, "avg": AggAvg, "min": AggMin, "max": AggMax,
	"string_agg": AggStringAgg, "array_agg": AggArrayAgg,
	"bool_and": AggBoolAnd, "every": AggEvery, "bool_or": AggBoolOr,
	"bit_and": AggBitAnd, "bit_or": AggBitOr, "bit_xor": AggBitXor,
}

func (f AggFunc) name() string {
	switch f {
	case AggCount:
		return "count"
	case AggSum:
		return "sum"
	case AggAvg:
		return "avg"
	case AggMin:
		return "min"
	case AggMax:
		return "max"
	case AggStringAgg:
		return "string_agg"
	case AggArrayAgg:
		return "array_agg"
	case AggBoolAnd:
		return "bool_and"
	case AggEvery:
		return "every"
	case AggBoolOr:
		return "bool_or"
	case AggBitAnd:
		return "bit_and"
	case AggBitOr:
		return "bit_or"
	case AggBitXor:
		return "bit_xor"
	}
	return ""
}

// bitOp is a bitwise aggregate's operator, the scalar one it folds
// with ("" for every other aggregate): & for bit_and, | for bit_or and
// # for bit_xor, Postgres's spelling of xor.
func (f AggFunc) bitOp() string {
	switch f {
	case AggBitAnd:
		return "&"
	case AggBitOr:
		return "|"
	case AggBitXor:
		return "#"
	}
	return ""
}

// fixedType is an aggregate's result type when it does not depend on
// the argument's: count, avg, and the D-53 aggregates. ok is false for
// sum/min/max.
func (f AggFunc) fixedType() (bytdb.ColType, bool) {
	switch f {
	case AggCount:
		return bytdb.TInt, true
	case AggStringAgg:
		return bytdb.TString, true
	case AggArrayAgg:
		return bytdb.TTextArray, true
	case AggBoolAnd, AggBoolOr, AggEvery:
		return bytdb.TBool, true
	}
	return "", false
}

// WinFunc identifies a window-only function: the ranking family
// (argument-free row counters) and the value family (functions that
// surface another row of the partition — LAG/LEAD and friends).
// Aggregate windows (SUM(x) OVER ...) carry an AggFunc instead.
type WinFunc int

const (
	WinNone WinFunc = iota
	WinRowNumber
	WinRank
	WinDenseRank
	WinLag
	WinLead
	WinFirstValue
	WinLastValue
	WinNthValue
	// The distribution family (N-104): ranking-like, but read the
	// partition's size. ntile's bucket count rides in Arg.
	WinNtile
	WinPercentRank
	WinCumeDist
)

var winNames = map[string]WinFunc{
	"row_number": WinRowNumber, "rank": WinRank, "dense_rank": WinDenseRank,
	"lag": WinLag, "lead": WinLead,
	"first_value": WinFirstValue, "last_value": WinLastValue, "nth_value": WinNthValue,
	"ntile": WinNtile, "percent_rank": WinPercentRank, "cume_dist": WinCumeDist,
}

// winArity gives a window-only function's argument-count range. The
// parser validates counts here so the executor can trust the shape:
// Arg is always set for the value family, and Offset only where it
// means something (LAG/LEAD's offset, NTH_VALUE's n).
func winArity(f WinFunc) (lo, hi int) {
	switch f {
	case WinLag, WinLead:
		return 1, 3 // value [, offset [, default]]
	case WinFirstValue, WinLastValue:
		return 1, 1
	case WinNthValue:
		return 2, 2 // value, n
	case WinNtile:
		return 1, 1 // the bucket count
	}
	return 0, 0 // ranking family, percent_rank, cume_dist
}

func (f WinFunc) name() string {
	for n, fn := range winNames {
		if fn == f {
			return n
		}
	}
	return ""
}

// FrameMode selects how an explicit window frame measures its bounds:
// ROWS counts physical rows, GROUPS counts peer groups (rows tying on
// the window ORDER BY), and RANGE is peer-aware — its CURRENT ROW
// bound covers the whole peer group, and its offset bounds are
// distances measured on the (single, numeric) ORDER BY key rather
// than row counts.
type FrameMode int

const (
	FrameRange FrameMode = iota // the SQL default mode
	FrameRows
	FrameGroups
)

func (m FrameMode) name() string {
	switch m {
	case FrameRows:
		return "ROWS"
	case FrameGroups:
		return "GROUPS"
	}
	return "RANGE"
}

// FrameBoundType is one endpoint kind of a window frame. The order is
// meaningful: it matches the direction a frame extends, so validity
// checks read as ordering (a start bound must not sort after its end
// bound — the parser enforces the specific illegal pairs).
type FrameBoundType int

const (
	BoundUnboundedPreceding FrameBoundType = iota
	BoundOffsetPreceding
	BoundCurrentRow
	BoundOffsetFollowing
	BoundUnboundedFollowing
)

// FrameExclusion is a frame's EXCLUDE clause: after the bounds pick a
// row's frame, exclusion removes rows near the current row from it.
// The zero value is EXCLUDE NO OTHERS (the default — nothing removed),
// so an absent clause needs no special casing. GROUP removes the
// current row and its ORDER BY peers, TIES removes only the peers
// (the current row stays, if the bounds included it at all), CURRENT
// ROW removes just the current row.
type FrameExclusion int

const (
	ExcludeNoOthers FrameExclusion = iota
	ExcludeCurrentRow
	ExcludeGroup
	ExcludeTies
)

func (x FrameExclusion) name() string {
	switch x {
	case ExcludeCurrentRow:
		return "EXCLUDE CURRENT ROW"
	case ExcludeGroup:
		return "EXCLUDE GROUP"
	case ExcludeTies:
		return "EXCLUDE TIES"
	}
	return "EXCLUDE NO OTHERS"
}

// FrameBound is one frame endpoint; Offset is set only for the
// offset-taking bound types, and must be row-independent (the parser
// rejects column references inside it, so the executor can evaluate
// it once per window rather than per row, as Postgres does).
type FrameBound struct {
	Type   FrameBoundType
	Offset Expr
}

// WindowFrame is an explicit frame clause:
// {ROWS|RANGE|GROUPS} BETWEEN <start> AND <end> [EXCLUDE ...]. The
// single-bound form (no BETWEEN) parses with End = CURRENT ROW, its
// SQL meaning.
type WindowFrame struct {
	Mode    FrameMode
	Start   FrameBound
	End     FrameBound
	Exclude FrameExclusion
}

// ExWindow is a window function call: fn(args) OVER (PARTITION BY ...
// ORDER BY ... [frame]). Exactly one of Win (ranking/value family) or
// Agg (an aggregate evaluated over the frame) is set. With no explicit
// Frame the SQL default applies: RANGE UNBOUNDED PRECEDING .. CURRENT
// ROW — the whole partition when there is no ORDER BY, else running
// with peer sharing. Ranking functions and LAG/LEAD ignore the frame
// and address the whole partition, as in Postgres.
type ExWindow struct {
	Win      WinFunc
	Agg      AggFunc // AggNone unless an aggregate window
	Arg      Expr    // aggregate / value-function argument, or ntile's bucket count; nil for COUNT(*) and ranking fns
	Offset   Expr    // LAG/LEAD offset (default 1) or NTH_VALUE's n; nil otherwise
	Default  Expr    // LAG/LEAD out-of-partition fallback; nil means NULL
	Star     bool    // COUNT(*) OVER (...)
	Distinct bool    // aggregate windows only: dedup within each row's frame
	// Sep and Filter extend an aggregate window past the classic five
	// (N-104): string_agg's delimiter, evaluated per row as in the
	// grouped form, and FILTER (WHERE ...), which gates each frame row.
	// nil when absent.
	Sep       Expr
	Filter    Expr
	Partition []Expr
	OrderBy   []OrderItem
	Frame     *WindowFrame // nil: the default frame
}

// fnName is the window function's name, ranking or aggregate.
func (w *ExWindow) fnName() string {
	if w.Win != WinNone {
		return w.Win.name()
	}
	return w.Agg.name()
}

// ColRef names a column, optionally qualified by a table name or
// alias: c or t.c.
type ColRef struct {
	Table string // qualifier; "" when unqualified
	Name  string
}

func (c ColRef) String() string {
	if c.Table == "" {
		return c.Name
	}
	return c.Table + "." + c.Name
}

// SelectItem is one select-list entry: a plain column, an aggregate
// over a column, COUNT(*) (Agg with Star), t.* (Star with Col.Table,
// select lists only), a literal (IsLit — parsed literals and folded
// zero-argument functions like version()), or, when none of those
// shapes fit, a general expression (Ex non-nil), evaluated per row.
type SelectItem struct {
	Col     ColRef
	Agg     AggFunc
	Star    bool
	IsLit   bool
	Lit     any
	LitName string // output column name; "?column?" for plain literals
	Ex      Expr   // general expression; nil for the legacy shapes
	As      string // output alias from AS (or a bare alias); "" for none
}

// ColDef is one column of a CREATE TABLE or ALTER TABLE ADD COLUMN.
// Identity marks an auto-increment column (SERIAL or GENERATED BY
// DEFAULT AS IDENTITY); it implies NotNull.
type ColDef struct {
	Name     string
	Type     bytdb.ColType
	NotNull  bool
	Identity bool
	// MaxLen is a VARCHAR(n) length limit in characters (0: none).
	MaxLen int
	// Precision and Scale are numeric(p, s) (0, 0: unconstrained).
	Precision, Scale int32
	// IntervalTypmod is an interval column's modifier (interval day to
	// second(3)); 0 when none (see bytdb.Column.IntervalTypmod).
	IntervalTypmod int32
	// IntBytes is an int column's declared width: 2 for smallint, 4 for
	// integer, 0 for bigint (see bytdb.Column.IntBytes).
	IntBytes int
	// Unique marks a UNIQUE column constraint — sugar the executor
	// lowers to a single-column unique index named table_col_key.
	Unique bool
	// Ref is a column-level REFERENCES constraint (Cols filled with
	// this column by the CREATE TABLE parser); nil when absent.
	Ref *FKDef
	// Default is the column's DEFAULT constant; HasDefault
	// distinguishes an absent clause (DEFAULT NULL parses as absent —
	// it declares what a defaultless column already does). An
	// ExprDefault value marks the evaluated (non-constant) defaults.
	Default    any
	HasDefault bool
}

// ExprDefault is a DEFAULT that is evaluated at insert time rather
// than stored as a constant — the closed set of clock functions,
// normalized to one canonical spelling each (CURRENT_TIMESTAMP parses
// to DefaultNow, exactly as Postgres normalizes it to now()). It is a
// distinct type, not a bare string, so a string DEFAULT whose value
// happens to spell "now()" can never be mistaken for the marker; the
// descriptor stores the marker text unquoted, which renderLit can
// never produce for a string constant.
type ExprDefault string

const (
	DefaultNow         ExprDefault = "now()"
	DefaultCurrentDate ExprDefault = "current_date"
	// DefaultRandomUUID is DEFAULT gen_random_uuid() (or uuid-ossp's
	// uuid_generate_v4()): a fresh version-4 uuid for every row, which
	// is what makes id uuid DEFAULT gen_random_uuid() PRIMARY KEY work
	// (deep-look D-54). Unlike the clock markers it is evaluated per row,
	// not per statement.
	DefaultRandomUUID ExprDefault = "gen_random_uuid()"
)

// CheckDef is one CHECK constraint of a CREATE TABLE: the parsed
// expression plus its source text (which is what the descriptor
// stores). Col names the column a column-level check was declared on, ""
// for a table-level check. Nothing depends on it: the expression may
// reference any column, and an unnamed check is named after what it
// reads (checkName), as in Postgres.
type CheckDef struct {
	Name string // from CONSTRAINT name; "": named by convention
	Col  string
	Ex   Expr
	Text string
}

// FKDef is one FOREIGN KEY constraint as parsed: the child columns
// and the referenced table/columns (RefCols nil: the parent's primary
// key). OnDelete is "" (NO ACTION/RESTRICT) or bytdb.FKCascade; ON
// UPDATE parses NO ACTION/RESTRICT only.
type FKDef struct {
	Name     string // from CONSTRAINT name; "": named table_col1_col2_fkey
	Cols     []string
	RefTable string
	RefCols  []string
	OnDelete string
}

// CreateTable is CREATE TABLE [IF NOT EXISTS] t (col type
// [constraints], ..., [PRIMARY KEY (col, ...)],
// [[CONSTRAINT name] CHECK (expr)], ...).
// Uniques collects UNIQUE constraints, column-level and table-level
// alike. The executor lowers each to a unique index that the catalog
// lists as a constraint (bytdb.IndexDesc.IndexOnly false), unlike CREATE
// UNIQUE INDEX's. FKs collects FOREIGN KEY constraints, column-
// level REFERENCES included. IfNotExists makes the statement a no-op
// when a table of that name exists — a name check only; as in
// Postgres, the existing table's schema is not compared to this one.
type CreateTable struct {
	Table       string
	Cols        []ColDef
	PK          []string
	Checks      []CheckDef
	Uniques     []UniqueDef
	FKs         []FKDef
	IfNotExists bool
}

// DropTable is DROP TABLE [IF EXISTS] t.
type DropTable struct {
	Table    string
	IfExists bool
	// More holds the further names of DROP TABLE a, b, ...: every table
	// is checked before any is dropped, so a missing one (without IF
	// EXISTS) drops nothing, as in Postgres.
	More []string
	// Cascade is DROP ... CASCADE: dependents (other tables' foreign
	// keys, views) are dropped too instead of refusing the drop.
	Cascade bool
}

// Ignored is a statement bytdb accepts and does nothing for, because
// the thing it configures does not exist in bytdb: CREATE SCHEMA,
// CREATE EXTENSION, COMMENT ON, ANALYZE, LOCK TABLE (deep-look D-54).
// Migration tools and pg_dump output send them as a matter of course,
// and a run that stops at the first one is worse than one that skips
// it. Tag is the command tag the statement reports.
type Ignored struct{ Tag string }

// AlterIfExists is ALTER TABLE IF EXISTS t <action>: the action runs
// only when the table exists; otherwise a notice, as in Postgres.
type AlterIfExists struct {
	Table string
	Stmt  Statement
}

// Truncate is TRUNCATE [TABLE] t [, ...] [RESTART|CONTINUE IDENTITY]
// [RESTRICT]: delete every row (and index entry) of each named table
// in one statement, schema untouched. It is DML, not DDL — it runs
// inside transaction blocks, and all tables truncate atomically.
// CASCADE is rejected (bytdb has no foreign-key cascades to follow).
type Truncate struct {
	Tables          []string
	RestartIdentity bool // RESTART IDENTITY: identity counters draw from 1 again
}

// Vacuum is VACUUM [FULL] [FREEZE] [VERBOSE] [ANALYZE] [table [, ...]]
// or VACUUM (option [value] [, ...]) [table [, ...]]: reclaim the space
// held by overwritten and deleted rows by compacting the storage log
// (bytdb.Engine.Compact).
//
// bytdb keeps one log file for the whole database, so there is no
// per-table vacuum: naming tables only validates them, and any named
// table triggers the same whole-file compaction. The options are
// Postgres's knobs for its heap/visibility-map machinery, none of which
// bytdb has — they parse (so pg_dump scripts, migration tools, and
// maintenance jobs run unmodified) and are ignored, except VERBOSE,
// which reports the log's size before and after as an INFO notice.
// Like Postgres, VACUUM cannot run inside a transaction block:
// compaction rewrites the file under every open snapshot and cannot be
// rolled back.
type Vacuum struct {
	Tables  []string // nil: the whole database (the only granularity there is)
	Verbose bool     // VERBOSE, or (VERBOSE [true|on|1]): report what the compaction reclaimed
	// Verify is bytdb's VACUUM (VERIFY): instead of compacting, re-check
	// every CHECK constraint against every stored row of the named
	// tables (all tables when none are named) and report each violation
	// as a notice. It exists for databases written before CHECKs over
	// dates and timestamps were enforced (deep-look D-23): such a row
	// was admitted while its check was inert and stays until found.
	Verify bool
}

// ShowVar is SHOW name (or SHOW ALL): report a configuration
// parameter as a one-row result. A Session answers from its SET state
// over the built-in defaults; a bare DB reports the defaults.
type ShowVar struct{ Name string } // "all" for SHOW ALL

// CreateView is CREATE [OR REPLACE] VIEW name AS select. The view
// stores the SELECT's source text; executing a statement that names
// the view materializes that query at that moment (bytdb views are
// unmaterialized, like Postgres's).
type CreateView struct {
	Name      string
	Query     string // the SELECT's verbatim source text
	Sel       *Select
	OrReplace bool
}

// DropView is DROP VIEW [IF EXISTS] name [CASCADE | RESTRICT].
type DropView struct {
	Name     string
	IfExists bool
	Cascade  bool // views reading this one are dropped too
}

// AddColumn is ALTER TABLE t ADD [COLUMN] [IF NOT EXISTS] col type.
// IfNotExists makes the statement a no-op (with a notice) when the
// table already has a column of that name; the table itself must
// still exist, as in Postgres.
type AddColumn struct {
	Table       string
	Col         ColDef
	IfNotExists bool
}

// DropColumn is ALTER TABLE t DROP [COLUMN] col [CASCADE | RESTRICT].
type DropColumn struct {
	Table, Col string
	IfExists   bool // DROP COLUMN IF EXISTS: a missing column is a notice
	Cascade    bool // foreign keys referencing the column are dropped too
}

// RenameTable is ALTER TABLE t RENAME TO u.
type RenameTable struct{ Table, To string }

// RenameColumn is ALTER TABLE t RENAME [COLUMN] c TO d.
type RenameColumn struct{ Table, Col, To string }

// AddConstraint is ALTER TABLE t ADD [CONSTRAINT name] CHECK (expr).
type AddConstraint struct {
	Table string
	Check CheckDef
}

// UniqueDef is one UNIQUE constraint: its columns and its CONSTRAINT
// name. Name is "" when none was given, and the executor then uses
// Postgres's table_cols_key.
type UniqueDef struct {
	Name string
	Cols []string
}

// AddUnique is ALTER TABLE t ADD [CONSTRAINT name] UNIQUE (cols). Like
// a CREATE TABLE UNIQUE, it lowers to a unique index listed as a
// constraint. Existing rows are checked by the index backfill, which
// fails on the first duplicate.
type AddUnique struct {
	Table  string
	Unique UniqueDef
}

// AddFK is ALTER TABLE t ADD [CONSTRAINT name] FOREIGN KEY (cols)
// REFERENCES parent [(cols)]. Existing rows are validated in the
// transaction that publishes the constraint.
type AddFK struct {
	Table string
	FK    FKDef
}

// DropConstraint is ALTER TABLE t DROP CONSTRAINT [IF EXISTS] name
// [CASCADE | RESTRICT].
type DropConstraint struct {
	Table    string
	Name     string
	IfExists bool
	// Cascade drops the foreign keys that relied on a dropped UNIQUE
	// constraint's uniqueness; the other kinds have no dependents.
	Cascade bool
}

// AlterColumnDefault is ALTER TABLE t ALTER [COLUMN] c
// SET DEFAULT expr | DROP DEFAULT. Drop marks the DROP form; SET
// DEFAULT NULL parses to Drop as well, since a NULL default is
// exactly what a defaultless column already supplies (the same
// normalization ColDef applies to DEFAULT NULL in CREATE TABLE).
// Default holds the constant, or an ExprDefault marker for the clock
// functions, and is nil when Drop is set.
type AlterColumnDefault struct {
	Table   string
	Col     string
	Default any
	Drop    bool
}

// AlterColumnNotNull is ALTER TABLE t ALTER [COLUMN] c
// SET NOT NULL | DROP NOT NULL. NotNull distinguishes the two forms.
type AlterColumnNotNull struct {
	Table   string
	Col     string
	NotNull bool
}

// AlterColumnType is ALTER TABLE t ALTER [COLUMN] c [SET DATA] TYPE
// type [USING expr]. Using is nil without the clause; UsingText keeps
// its source for EXPLAIN-style rendering.
type AlterColumnType struct {
	Table     string
	Col       string
	Type      bytdb.ColType
	MaxLen    int
	Precision int32 // numeric(p, s); 0, 0 when unconstrained or not numeric
	Scale     int32
	// IntervalTypmod is the new interval modifier; 0 when none.
	IntervalTypmod int32
	// IntBytes is the new integer width (2, 4, or 0 for bigint).
	IntBytes  int
	Using     Expr
	UsingText string
}

// AlterColumnRestart is ALTER TABLE t ALTER [COLUMN] c RESTART
// [[WITH] n]: set the next value identity column c draws. With is nil
// for bare RESTART, which restarts at the column's start value (1 for
// every bytdb identity). Unlike the other ALTER COLUMN forms it moves
// counter state, not the schema, so it runs as a write in the
// statement's transaction (like TRUNCATE ... RESTART IDENTITY) and is
// allowed inside a transaction block.
type AlterColumnRestart struct {
	Table string
	Col   string
	With  *int64
}

// AlterColumnNoop is an ALTER COLUMN form that configures something
// bytdb does not have — SET STORAGE / SET COMPRESSION (TOAST) and SET
// STATISTICS (planner sampling). Accepted so pg_dump output and
// migration tools run unmodified; What records the requested setting.
type AlterColumnNoop struct{ Table, Col, What string }

// ReplacePrimaryKey is ALTER TABLE t DROP CONSTRAINT t_pkey,
// ADD [CONSTRAINT n] PRIMARY KEY (cols): Postgres's two-action spelling
// of replacing a primary key, executed as one atomic re-key. Dropped is
// the constraint name the statement drops, checked at execution.
type ReplacePrimaryKey struct {
	Table   string
	Dropped string
	Cols    []string
}

// AlterOwner is ALTER TABLE t OWNER TO role. bytdb has no roles or
// ownership, but pg_dump output and migration tools (goose, etc.) emit
// these routinely, so the statement is parsed and executed as a no-op
// rather than forcing every consumer to strip it from otherwise-valid
// Postgres DDL. The fields are retained so EXPLAIN/describe can still
// show what was requested.
type AlterOwner struct{ Table, Owner string }

// CreateIndex is CREATE [UNIQUE] INDEX [IF NOT EXISTS] name ON t
// (col [ASC|DESC], ...). Desc is parallel to Cols (nil: all
// ascending). IfNotExists turns a name collision on the target table
// into a notice, as with CreateTable — the requested columns are
// never compared to the existing index's.
type CreateIndex struct {
	Name        string
	Table       string
	Unique      bool
	Cols        []string
	Desc        []bool
	IfNotExists bool
}

// DropIndex is DROP INDEX [IF EXISTS] name [ON t]. With no ON clause
// the index is resolved by name across tables. IfExists turns a
// missing index into a notice instead of an error.
type DropIndex struct {
	Name, Table string
	IfExists    bool
	Cascade     bool // foreign keys that relied on the index's uniqueness are dropped too
}

// RenameIndex is ALTER INDEX [IF EXISTS] name [ON t] RENAME TO new.
// As with DropIndex, no ON clause resolves the index by name across
// tables; ON is bytdb's extension for when that is ambiguous, since
// bytdb names indexes per table. IfExists turns a missing index into a
// notice.
type RenameIndex struct {
	Name, Table, To string
	IfExists        bool
}

// SeqOptions is the option list of CREATE or ALTER SEQUENCE. Pointer
// fields distinguish "not mentioned" (nil — keep the default, or on
// ALTER the current value) from an explicit setting; NoMin/NoMax are
// the explicit NO MINVALUE / NO MAXVALUE spellings, which reset the
// bound to its default.
type SeqOptions struct {
	AsType    string // "": bigint; else the declared int type's name
	Increment *int64
	Min, Max  *int64
	NoMin     bool
	NoMax     bool
	Start     *int64
	Cache     *int64
	Cycle     *bool
	// ALTER SEQUENCE only: RESTART [WITH n]. Restart without a value
	// reuses the sequence's START.
	Restart     bool
	RestartWith *int64
}

// CreateSequence is CREATE SEQUENCE [IF NOT EXISTS] name [options].
type CreateSequence struct {
	Name        string
	IfNotExists bool
	Opts        SeqOptions
}

// DropSequence is DROP SEQUENCE [IF EXISTS] name [RESTRICT].
type DropSequence struct {
	Name     string
	IfExists bool
}

// AlterSequence is ALTER SEQUENCE name options.
type AlterSequence struct {
	Name string
	Opts SeqOptions
}

// defaultMarker is the DEFAULT keyword as an INSERT value: resolved
// at execution to the column's default, or NULL without one.
type defaultMarker struct{}

// Insert is INSERT INTO t [AS x] [(cols)] VALUES (expr, ...), ...
// [RETURNING ...]. Plain literals stay parsed values — int64, float64,
// string, bool, nil, a Param, or a defaultMarker — the fast path: they
// coerce once at the engine and need no evaluation. Anything richer
// (nextval('s'), 1+2, 'a'||'b', a scalar subquery) is stored as an
// Expr and evaluated per row at execution, against an empty scope:
// VALUES has no input row, so column references fail there, as in
// Postgres. INSERT ... DEFAULT VALUES parses as an empty column list
// with one empty row.
type Insert struct {
	Table string
	// Alias is INSERT INTO t AS x (N-186). ON CONFLICT DO UPDATE and
	// RETURNING name the target row by it, and by nothing else: it hides
	// Table there (targetName). The rows' own source, VALUES or Query,
	// sees neither name.
	Alias string
	Cols  []string // nil: values in declared column order
	Rows  [][]any
	// Query is INSERT ... SELECT (or a parenthesized query): its rows
	// are the values, computed inside the insert's own transaction
	// (deep-look D-52). Rows is nil when it is set.
	Query    *Select
	Conflict *OnConflict // nil: a collision is an error, as ever
	Returning
	lockViews []lockRef // see Select.lockViews
}

// OnConflict is INSERT's ON CONFLICT clause: what to do instead of
// erroring when a proposed row collides with an existing one on the
// primary key or a unique index. TargetCols names the conflict target
// — the column set of the PK or of one unique index (nil: any of
// them, allowed only with DO NOTHING, as in Postgres). Update false
// is DO NOTHING: the proposed row is silently dropped. Update true is
// DO UPDATE: the existing row gets Set/SetEx applied (the same split
// as Update's), where unqualified column references read the existing
// row (a bytdb extension: parser.onConflictClause) and excluded.col
// reads the proposed one; Where, when present,
// limits which conflicting rows update.
type OnConflict struct {
	TargetCols []string
	Update     bool
	Set        map[string]any
	SetEx      map[string]Expr
	Where      BoolExpr
}

// Returning is the optional RETURNING clause of INSERT, UPDATE, and
// DELETE: select items evaluated against each affected row (as stored
// for INSERT/UPDATE — identity values filled, SET applied — and as it
// was for DELETE). Star is RETURNING *; the two are exclusive, as in
// a select list. A statement with neither returns no rows.
type Returning struct {
	RetItems []SelectItem
	RetStar  bool
}

// hasReturning reports whether the statement carries a RETURNING
// clause at all — the executor's switch between "count only" and
// "count plus rows".
func (r *Returning) hasReturning() bool { return r.RetStar || len(r.RetItems) > 0 }

// retSelect wraps the clause as a synthetic single-table SELECT so the
// projection machinery (projectSelect, describeSelect's typing) can be
// reused verbatim: RETURNING is exactly a select list whose FROM is
// the statement's target table.
func (r *Returning) retSelect() *Select { return &Select{Star: r.RetStar, Items: r.RetItems} }

// GroupItem is one GROUP BY key: a column reference, an integer
// ordinal naming a select-list position (Pos > 0, as in GROUP BY 1),
// or a general expression (Ex non-nil).
type GroupItem struct {
	Col ColRef
	Pos int64 // 1-based select-list position; 0: Col or Ex is the key
	Ex  Expr
}

// OrderItem is one ORDER BY key: a column, or (in an aggregate
// query) an aggregate call.
type OrderItem struct {
	SelectItem
	Desc bool
	// Nulls is an explicit NULLS FIRST or NULLS LAST; the default puts
	// NULLs last ascending and first descending, as Postgres does.
	Nulls NullsOrder
}

// NullsOrder is an ORDER BY key's NULLS FIRST / NULLS LAST choice.
type NullsOrder uint8

const (
	NullsDefault NullsOrder = iota // last for ASC, first for DESC
	NullsFirst
	NullsLast
)

// JoinType is how a FROM item combines with the tables before it. One
// byte, so it packs with FromItem's other small fields.
type JoinType uint8

const (
	JoinInner JoinType = iota
	JoinLeft           // LEFT [OUTER] JOIN: unmatched left rows extend with NULLs
	JoinCross          // CROSS JOIN, or a comma-separated table
)

// FromItem is one table of a FROM clause. Joins are left-deep: each
// item after the first joins to the combination of all items before
// it. The first item's Join and On are unset; CROSS JOIN has no On.
//
// A parenthesised join on the right of another join is the exception,
// and Span records it (N-176). So is a comma's right side when it has
// joins of its own, and the whole FROM of an UPDATE or USING of a DELETE
// beside its target: both read as if parenthesised (N-183).
type FromItem struct {
	Table    string
	Alias    string // "" : referenced by the table name
	On       BoolExpr
	FuncArgs []Expr // non-nil: a set-returning function call in FROM
	// (generate_series(1, 3) g): Table is the function's name and its
	// rows are produced when the scan starts (N-077, srf.go). The
	// arguments may reference an enclosing query's row, and the FROM
	// items to the function's left (implicit LATERAL, N-083).
	// Using is JOIN ... USING (cols): equality of each named column
	// between this table and the one earlier table that has it, ANDed
	// into On when the FROM is prepared (prepareFrom), since only then
	// are the tables' columns known.
	Using []string
	// ColAliases is a function's AS alias(c1, c2) column list, and
	// Ordinality its WITH ORDINALITY: a trailing bigint column counting
	// the function's rows from 1. Both are set only on function items.
	ColAliases []string
	Ordinality bool
	// Lateral marks a LATERAL (subquery) item (N-110): FuncArgs holds
	// exactly one *ExSub, the subquery, and Table is lateralTable and a
	// number. It
	// rides as a function item because that is what it is at run time:
	// a virtual table whose rows are produced per combined row of the
	// FROM items to its left, which the lateral function path (N-083)
	// already does. Carrying the body as an expression argument also
	// lets every walker that visits FuncArgs (parameters, column
	// masks, view dependencies, correlation, sequences) reach it
	// through its existing *ExSub case. See srf.go's lateral subquery
	// section.
	Lateral bool
	// Join is how this item (with those its Span covers) joins the ones
	// before it.
	Join JoinType
	// Span is set (above 1) on the first item of a parenthesised join
	// that is itself the right side of a join: this item's Join, On and
	// Using join the combination of the Span items starting here, not
	// this item alone. The list stays flat, in written order:
	//
	//	a LEFT JOIN (b JOIN c ON p) ON q
	//
	//	[0] a
	//	[1] b   LEFT, On q, Span 2
	//	[2] c   INNER, On p
	//
	// Every join has a right side, and every item but the first starts
	// exactly one of them, so each join's condition has an item of its
	// own to sit on and code that only visits conditions needs to know
	// nothing about nesting. joinWindow gives what a condition may see.
	// Parentheses on the left change nothing and leave no mark.
	//
	// int32, it packs with the fields above into one word. The size
	// matters because every prepared FROM copies its items
	// (fromPlanOfOne). Read it through span.
	Span int32
	// fn is the typing pass's verdict on a function item: the typed
	// calls, one per output column, or the typing error, which is raised
	// only when the scan is built (srf.go). nil before typing.
	fn *fromFuncType
}

// span is how many items the right side of the join it starts holds.
func (it *FromItem) span() int { return max(int(it.Span), 1) }

// grouped reports whether running a FROM has to treat the items of a
// parenthesised join as a group: its join has a condition to judge once
// they are all there, or NULLs to extend them with. Otherwise (CROSS
// JOIN or a comma) the parentheses only limit which names the conditions
// inside see, and the rows are those of the plain chain. Ask it once
// USING is folded into On (foldUsing).
func (it *FromItem) grouped() bool { return it.Span > 1 && (it.On != nil || it.Join == JoinLeft) }

// targetFrom is the FROM an UPDATE or DELETE runs over: the target table
// first, then the statement's own FROM or USING items. Those are one
// operand beside the target, as if parenthesised, because the target is
// in none of their joins (N-183):
//
//	DELETE FROM a USING c JOIN d USING (x)     a CROSS JOIN (c JOIN d USING (x))
//
// Only WHERE, SET and RETURNING see the two together. The items are
// copied, as they belong to a parsed tree that may be shared.
func targetFrom(table, alias string, more []FromItem) []FromItem {
	items := make([]FromItem, 1, 1+len(more))
	items[0] = FromItem{Table: table, Alias: alias}
	if len(more) == 0 {
		return items
	}
	items = append(items, more...)
	// The first of them starts no join of its own, so its Join and Span
	// are free to say how the whole operand joins.
	items[1].Join, items[1].Span = JoinCross, int32(len(more))
	return items
}

// CTE is one WITH entry: a named subquery materialized once, before
// the statement body runs, and visible as a table everywhere in the
// statement. Derived tables (FROM (SELECT ...) alias) lower to
// synthetic CTEs at parse — their names contain '*', which no real
// identifier can, so they can never collide. Cols, when non-empty,
// renames the output columns (WITH x(a, b) AS ...), the first of them
// when it is the shorter list (cteDesc).
type CTE struct {
	Name string
	Cols []string
	Sel  *Select
	// alias is a derived table's alias as written, which its errors name
	// (its Name is synthetic); "" for a WITH entry.
	alias string
	// InSub marks an entry hoisted from inside an expression subquery
	// (a derived table in a scalar, EXISTS, IN or ARRAY subquery's
	// FROM). Its body may read the enclosing query's row, which does
	// not exist when the statement materializes its CTEs, so one that
	// fails there is deferred and materialized per run of the
	// subquery instead (N-103; execSelectWith, DB.withDeferred).
	InSub bool
	// Untyped is an InSub entry's body as bound, before the statement's
	// typing pass, which typed it without the enclosing query's scope
	// (its outer columns had no type, and a call over one could fail to
	// resolve). A deferred entry is typed again from this, against the
	// real enclosing scopes, when it materializes. nil when not InSub.
	Untyped *Select
	// scoped is an InSub entry's body as the typing pass typed it with
	// the enclosing scopes of the FROM that names it (typer.typePending),
	// kept so that an enclosing query's hoist can move out of it the
	// aggregate calls that belong to that query (N-164, outer_agg.go).
	// nil when the pass never typed it so.
	scoped *Select
	// hoisted is set once a hoist moved a call out of scoped (and left an
	// exUpAgg in its place). The deferred entry then runs scoped as it
	// stands instead of typing Untyped again per run, which would bring
	// the moved call back (deferredBody).
	hoisted bool
	// settled is set when the pass typed all of scoped and the body holds
	// an aggregate call. The deferred entry then runs scoped as well: a
	// call's level counts what the derived tables its subqueries read
	// (ExAgg.LevelsUp), and those are typed in place only by the
	// statement's pass; typing Untyped again per run sees their names
	// alone, and refused a call it could not place (N-165).
	settled bool
	// colTypes are the types of the entry's columns as the pass resolved
	// them against the enclosing scopes (typePending); nil when it did
	// not. A run's own rows report no type for a column that is only an
	// enclosing query's (select t.k), so materializeDeferred takes it
	// from here (N-173).
	colTypes []bytdb.ColType
}

// Select is SELECT over one table or a chain of joins. A query with
// any aggregate item, a GROUP BY, or a HAVING is an aggregate query.
// A non-empty Union makes this the first arm of a UNION chain;
// OrderBy, Limit, and Offset then apply to the combined result, and
// the arms' own OrderBy/Limit/Offset are unset. With holds the
// statement's CTEs — written and synthetic — in dependency order
// (each may reference the ones before it; recursion is rejected).
type Select struct {
	With []CTE
	From []FromItem
	// Distinct is SELECT DISTINCT: the projected rows dedup before
	// ORDER BY / OFFSET / LIMIT apply, which is why ORDER BY is then
	// restricted to output columns and positions — sorting by a value
	// the projection dropped would make "which duplicate survived"
	// observable, so Postgres forbids it and bytdb follows.
	Distinct bool
	Star     bool
	Items    []SelectItem
	Where    BoolExpr // nil: all rows
	GroupBy  []GroupItem
	Having   BoolExpr // nil: all groups; leaves may be aggregates
	OrderBy  []OrderItem
	Limit    int64 // -1: no limit
	Offset   int64
	// LimitParam / OffsetParam are set (nonzero) when the clause's
	// count is a $n placeholder rather than a literal. The executor
	// only ever reads the int64 fields; binding resolves each
	// placeholder into its int64 twin (and zeroes the Param) on the
	// per-execution copy, so every consumer downstream of bindParams
	// keeps seeing plain integers. Until then Limit/Offset hold their
	// defaults (-1 / 0), which is also the safe reading — "no limit" —
	// should an unbound copy ever reach execution.
	LimitParam  Param
	OffsetParam Param
	Union       []UnionArm
	// ForUpdate is a FOR UPDATE / FOR SHARE locking clause (any
	// strength). See parser.lockingClause for what it means in bytdb.
	ForUpdate bool
	// Locks are the locking clauses as written, in order (ForUpdate is
	// set when there is any). Only the shape check reads them
	// (checkLocking, N-162): the strength names the clause in its
	// errors, and an OF list limits which FROM items it reaches.
	Locks []LockClause
	// valuesRows is the row count when this SELECT is the head of a
	// lowered VALUES list (valuesQuery), else 0. A locking clause
	// cannot be applied to VALUES, and the lowering's UNION ALL chain
	// must not read as a set operation (Select.isValuesList).
	valuesRows int
	// lockViews are the FROM names locking clauses reached that may be
	// views, for dispatch to check (checkLocking); set on the
	// statement's top-level node only.
	lockViews []lockRef
	// OuterAggs are the aggregate calls written inside this query's
	// subqueries that belong to this query (N-105): their columns are
	// all this query's, as sum(t.n) in select x, (select sum(t.n)) from
	// t group by x. The typing pass moves each one here (hoistOuterAggs,
	// outer_agg.go) and leaves an exUpAgg in its place, which reads the
	// result for the current group. They make this an aggregate query
	// (isAggregate), and resolveAgg gives each an accumulator. A copy
	// of the Select shares the slice, and the exUpAgg nodes point at
	// these calls, so copies keep finding them.
	OuterAggs []*ExAgg
}

// UnionArm is one set-operation continuation — UNION, INTERSECT or
// EXCEPT, [ALL] — combined left to right with everything before it:
// a UNION arm appends (and, unless ALL, dedups the accumulation), an
// INTERSECT arm keeps the accumulated rows that also appear in the arm,
// an EXCEPT arm keeps those that do not. INTERSECT's higher precedence
// and parenthesized operands are resolved at parse time, so a chain is
// always evaluated in order (parser.queryRest).
type UnionArm struct {
	Op  SetOp
	All bool
	Sel *Select
}

// SetOp is a UnionArm's operation.
type SetOp uint8

const (
	SetUnion SetOp = iota
	SetIntersect
	SetExcept
)

func (o SetOp) String() string {
	switch o {
	case SetIntersect:
		return "INTERSECT"
	case SetExcept:
		return "EXCEPT"
	}
	return "UNION"
}

// Update is UPDATE t SET col = expr, ... [WHERE ...] [RETURNING ...].
// Plain literal (and $n placeholder) assignments live in Set — the
// fast path: they coerce once per statement and need no per-row
// evaluation. Anything else (SET age = age + 1, a CASE, a scalar
// subquery) lands in SetEx and is evaluated against each matching row
// at execution. A column appears in at most one of the two maps.
type Update struct {
	Table string
	// Alias is UPDATE t [AS] x: the name the statement's clauses
	// qualify the target's columns with ("" means Table).
	Alias string
	Set   map[string]any
	SetEx map[string]Expr
	// From is UPDATE ... FROM: further tables joined with the target
	// under WHERE; SET may read their columns. A target row matching
	// several joined rows is updated once, from the first (Postgres
	// leaves which one unspecified). RETURNING reads the target only.
	From  []FromItem
	Where BoolExpr
	Returning
	lockViews []lockRef // see Select.lockViews
}

// targetName is the qualifier an INSERT, UPDATE or DELETE's clauses use
// for its target table: the alias, which hides the table's own name, or
// that name.
func targetName(table, alias string) string {
	if alias != "" {
		return alias
	}
	return table
}

// Delete is DELETE FROM t [WHERE ...] [RETURNING ...].
type Delete struct {
	Table string
	Alias string // DELETE FROM t [AS] x
	// Using is DELETE ... USING: further tables joined with the target
	// under WHERE; a target row is deleted if any combination matches.
	Using []FromItem
	Where BoolExpr
	Returning
	lockViews []lockRef // see Select.lockViews
}

// TxnKind distinguishes the transaction-control statements.
type TxnKind int

const (
	TxnBegin TxnKind = iota
	TxnCommit
	TxnRollback
	TxnSavepoint  // SAVEPOINT name
	TxnRelease    // RELEASE [SAVEPOINT] name
	TxnRollbackTo // ROLLBACK [WORK|TRANSACTION] TO [SAVEPOINT] name
)

// TxnControl is BEGIN / START TRANSACTION, COMMIT / END, ROLLBACK /
// ABORT, or a savepoint statement, executed by a Session (a bare DB
// rejects it). READ ONLY is honored, and so is the isolation level
// where it can matter: under an engine opened WithConcurrentWrites,
// BEGIN ISOLATION LEVEL SERIALIZABLE opens the block with read-set
// validation (see bytdb.BeginSerializable); every other level — and
// every level in the default single-writer mode — gets the engine's
// default isolation, which is at least as strong as what was asked
// for. Tag is the Postgres command tag of the form used (END reports
// COMMIT, ABORT reports ROLLBACK).
type TxnControl struct {
	Kind     TxnKind
	ReadOnly bool
	// ReadWrite records an explicit READ WRITE, which overrides
	// default_transaction_read_only (ReadOnly false alone means the
	// BEGIN named no access mode).
	ReadWrite bool
	// Isolation is the normalized requested level ("serializable",
	// "repeatable read", "read committed") or "" when the BEGIN named
	// none — distinct from an explicit weaker level, because "" defers
	// to the session's default_transaction_isolation.
	Isolation string
	Tag       string
	Name      string // savepoint name for the savepoint kinds
}

// Explain is EXPLAIN <statement>: describe the statement's access
// plan without executing it. ANALYZE is rejected (bytdb does not
// instrument execution); VERBOSE, COSTS, and FORMAT TEXT parse and
// are ignored.
type Explain struct{ Stmt Statement }

// SetVar is SET [SESSION|LOCAL] name {=|TO} value, or RESET name.
// bytdb gives semantics to statement_timeout (a Session honors it on
// every following statement); any other parameter is accepted and
// remembered but changes nothing, so the housekeeping SETs drivers
// and ORMs send on connect succeed. Value holds the rendered value
// text, comma-joined for list parameters like search_path; IsDefault
// marks SET ... TO DEFAULT and RESET, which restore the parameter's
// default (for statement_timeout: no timeout).
type SetVar struct {
	Name      string
	Value     string
	IsDefault bool
	Tag       string // command tag: SET or RESET
	// Also holds further parameters the same statement sets, applied
	// first: SET TRANSACTION ISOLATION LEVEL x, READ ONLY lowers to two.
	Also []*SetVar
}

// Discard is DISCARD ALL | PLANS | SEQUENCES | TEMP[ORARY]; What is the
// lowercased target, TEMPORARY folded to "temp".
type Discard struct{ What string }

// Deallocate is DEALLOCATE [PREPARE] name | ALL; Name "" means ALL.
type Deallocate struct{ Name string }

func (*Discard) stmt()    {}
func (*Deallocate) stmt() {}

func (*CreateTable) stmt()        {}
func (*Explain) stmt()            {}
func (*DropTable) stmt()          {}
func (*Truncate) stmt()           {}
func (*Vacuum) stmt()             {}
func (*ShowVar) stmt()            {}
func (*CreateView) stmt()         {}
func (*DropView) stmt()           {}
func (*AddColumn) stmt()          {}
func (*DropColumn) stmt()         {}
func (*RenameTable) stmt()        {}
func (*RenameColumn) stmt()       {}
func (*AddConstraint) stmt()      {}
func (*AddFK) stmt()              {}
func (*DropConstraint) stmt()     {}
func (*AlterColumnDefault) stmt() {}
func (*AlterColumnNotNull) stmt() {}
func (*AlterOwner) stmt()         {}
func (*Ignored) stmt()            {}
func (*AlterIfExists) stmt()      {}
func (*AlterColumnType) stmt()    {}
func (*AlterColumnNoop) stmt()    {}
func (*AlterColumnRestart) stmt() {}
func (*ReplacePrimaryKey) stmt()  {}
func (*CreateIndex) stmt()        {}
func (*DropIndex) stmt()          {}
func (*RenameIndex) stmt()        {}
func (*AddUnique) stmt()          {}
func (*CreateSequence) stmt()     {}
func (*DropSequence) stmt()       {}
func (*AlterSequence) stmt()      {}
func (*Insert) stmt()             {}
func (*Select) stmt()             {}
func (*Update) stmt()             {}
func (*Delete) stmt()             {}
func (*TxnControl) stmt()         {}
func (*SetVar) stmt()             {}
