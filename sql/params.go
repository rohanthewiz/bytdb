package sql

import (
	"errors"
	"fmt"
	"math"
	"reflect"
	"slices"
	"strings"
	"time"

	"github.com/rohanthewiz/bytdb"
	"github.com/rohanthewiz/serr"
)

// numParams is the number of values a statement's placeholders
// require: the highest $n it mentions (the same $n may appear more
// than once). DDL never parses a literal, so it is always 0 there.
func numParams(st Statement) int {
	n := 0
	note := func(v any) {
		if p, ok := v.(Param); ok && int(p) > n {
			n = int(p)
		}
	}
	switch s := st.(type) {
	case *Insert:
		if s.Query != nil {
			noteSelectVals(s.Query, note)
		}
		for _, row := range s.Rows {
			for _, v := range row {
				// An expression value carries its placeholders inside the
				// tree (as ExLit leaves); a plain value may itself be one.
				if ex, ok := v.(Expr); ok {
					noteExprVals(ex, note)
				} else {
					note(v)
				}
			}
		}
		if oc := s.Conflict; oc != nil {
			for _, v := range oc.Set {
				note(v)
			}
			for _, ex := range oc.SetEx {
				noteExprVals(ex, note)
			}
			notePredVals(oc.Where, note)
		}
		noteReturningVals(&s.Returning, note)
	case *Update:
		for _, v := range s.Set {
			note(v)
		}
		for _, ex := range s.SetEx {
			noteExprVals(ex, note)
		}
		for _, f := range s.From {
			notePredVals(f.On, note)
			for _, a := range f.FuncArgs {
				noteExprVals(a, note)
			}
		}
		notePredVals(s.Where, note)
		noteReturningVals(&s.Returning, note)
	case *Delete:
		for _, f := range s.Using {
			notePredVals(f.On, note)
			for _, a := range f.FuncArgs {
				noteExprVals(a, note)
			}
		}
		notePredVals(s.Where, note)
		noteReturningVals(&s.Returning, note)
	case *Select:
		noteSelectVals(s, note)
	case *Explain:
		return numParams(s.Stmt)
	}
	return n
}

// noteSelectVals feeds every literal in a SELECT — predicates,
// expression items, subqueries, union arms, WITH bodies — to note.
func noteSelectVals(s *Select, note func(any)) {
	for _, c := range s.With {
		noteSelectVals(c.Sel, note)
	}
	for _, f := range s.From {
		notePredVals(f.On, note)
		// A function in FROM takes placeholders like any call:
		// generate_series(1, $1).
		for _, a := range f.FuncArgs {
			noteExprVals(a, note)
		}
	}
	notePredVals(s.Where, note)
	notePredVals(s.Having, note)
	for _, it := range s.Items {
		if it.IsLit {
			note(it.Lit)
		}
		noteExprVals(it.Ex, note)
	}
	for _, g := range s.GroupBy {
		noteExprVals(g.Ex, note)
	}
	for _, o := range s.OrderBy {
		noteExprVals(o.Ex, note)
	}
	for _, arm := range s.Union {
		noteSelectVals(arm.Sel, note)
	}
	// LIMIT/OFFSET placeholders live outside the expression fields the
	// walks above cover — they are the statement's only value positions
	// held as bare Params rather than ExLit leaves.
	if s.LimitParam != 0 {
		note(s.LimitParam)
	}
	if s.OffsetParam != 0 {
		note(s.OffsetParam)
	}
}

// noteReturningVals feeds a RETURNING clause's literals to note —
// items carry the same shapes as select-list entries.
func noteReturningVals(r *Returning, note func(any)) {
	for _, it := range r.RetItems {
		if it.IsLit {
			note(it.Lit)
		}
		noteExprVals(it.Ex, note)
	}
}

// notePredVals feeds every leaf predicate's literal side to note,
// descending into expression leaves.
func notePredVals(e BoolExpr, note func(any)) {
	walkPreds(e, func(pr *Pred) error { note(pr.Val); return nil })
	noteCondVals(e, note)
}

// noteCondVals visits the Cond leaves walkPreds skips.
func noteCondVals(e BoolExpr, note func(any)) {
	switch n := e.(type) {
	case *Cond:
		noteExprVals(n.Ex, note)
	case *Not:
		noteCondVals(n.Expr, note)
	case *And:
		for _, sub := range n.Exprs {
			noteCondVals(sub, note)
		}
	case *Or:
		for _, sub := range n.Exprs {
			noteCondVals(sub, note)
		}
	}
}

func noteExprVals(e Expr, note func(any)) {
	walkExpr(e, func(sub Expr) bool {
		switch n := sub.(type) {
		case *ExLit:
			note(n.Val)
		case *ExSub:
			noteSelectVals(n.Sel, note)
		}
		return true
	})
}

// TypedArg is a statement argument with a declared SQL type, for a
// value whose Go kind cannot say what it is. The wire protocol decodes
// a timestamptz parameter to int64 microseconds and a date to int64 days
// (their runtime forms), and a bare int64 binds as bigint: extract(epoch
// from $1) then failed with 42883 function extract(unknown, bigint) even
// though Describe had told the client $1 was a timestamp (N-078). A
// TypedArg keeps the type with the value, so the placeholder binds as a
// literal of that type, as Postgres types a parameter by its declaration
// and never by its value.
//
// Val is first normalized as a plain argument is (an int becomes int64,
// a [16]byte a uuid's []byte), then must be Type's runtime form:
//
//	Type                   Val
//	TInt                   int64
//	TFloat                 float64
//	TNumeric               bytdb.Decimal
//	TBool                  bool
//	TBytes                 []byte
//	TUUID                  []byte, 16 bytes
//	TTimestamp             int64 microseconds since the Unix epoch, or a time.Time
//	TTimestampNTZ          the same (a time.Time gives its UTC clock)
//	TDate                  int64 days since the Unix epoch, or a time.Time (its UTC day)
//	TInterval              bytdb.Interval
//	TCIText                bytdb.CIText
//	TBit, TVarBit          string of '0'/'1' (bytdb.ParseBits's form)
//
// or nil, a NULL of that type. Any other pairing is an error.
//
// Text-form types (text, jsonb, money, text[]) and types outside the
// table do not fix a type: their values are text, which bytdb reads
// as an untyped literal that adapts to its context, as a quoted string
// does ('2024-01-01' compared with a date column is a date). That is
// more lenient than Postgres, which refuses timestamp > text for a
// parameter declared text, and drivers that declare every string as
// text or varchar (Npgsql, JDBC's setString) rely on it.
type TypedArg struct {
	Val  any
	Type bytdb.ColType
}

// fixesType reports whether a declared parameter type t fixes the
// placeholder's type (see TypedArg). A positive list, so a type added
// later stays untyped until its runtime form is listed in
// declaredValue.
func fixesType(t bytdb.ColType) bool {
	switch t {
	case bytdb.TInt, bytdb.TFloat, bytdb.TNumeric, bytdb.TBool, bytdb.TBytes,
		bytdb.TUUID, bytdb.TTimestamp, bytdb.TTimestampNTZ, bytdb.TDate, bytdb.TInterval,
		bytdb.TCIText, bytdb.TBit, bytdb.TVarBit:
		return true
	}
	return false
}

// declaredValue checks a normalized argument v against its declared
// type t and returns the value with the type it binds as: t when t
// fixes a type, "" (untyped, as a plain argument) when it does not.
// A time.Time converts to a timestamp's microseconds or a date's day
// number, as coerceLit converts one for a column of that type.
func declaredValue(v any, t bytdb.ColType) (any, bytdb.ColType, error) {
	if !fixesType(t) {
		return v, "", nil
	}
	if v == nil {
		return nil, t, nil // a typed NULL: select $1 is still a t column
	}
	fits := false
	switch t {
	case bytdb.TInt:
		_, fits = v.(int64)
	case bytdb.TFloat:
		_, fits = v.(float64)
	case bytdb.TNumeric:
		_, fits = v.(bytdb.Decimal)
	case bytdb.TBool:
		_, fits = v.(bool)
	case bytdb.TBytes:
		_, fits = v.([]byte)
	case bytdb.TUUID:
		b, ok := v.([]byte)
		fits = ok && len(b) == 16
	case bytdb.TTimestamp, bytdb.TTimestampNTZ, bytdb.TDate:
		switch x := v.(type) {
		case int64:
			fits = true
		case time.Time:
			cv, err := coerceLit(x, t)
			return cv, t, err
		}
	case bytdb.TInterval:
		_, fits = v.(bytdb.Interval)
	case bytdb.TCIText:
		_, fits = v.(bytdb.CIText)
	case bytdb.TBit, bytdb.TVarBit:
		s, ok := v.(string)
		fits = ok && strings.Trim(s, "01") == ""
	}
	if !fits {
		return nil, "", serr.New("parameter value does not fit its declared type",
			"type", pgTypeName(t), "value", fmt.Sprintf("%T", v))
	}
	return v, t, nil
}

// bindParams replaces every $n placeholder with args[n-1]. It returns
// a copy and leaves the parsed statement untouched, so a prepared
// statement re-binds cleanly on every execution; a statement with no
// placeholders passes through as is.
//
// A TypedArg binds its value with its declared type (see binder.lit);
// any other argument binds untyped, its Go kind being its type.
func bindParams(st Statement, args []any) (Statement, error) {
	n := numParams(st)
	if len(args) != n {
		return nil, serr.New("wrong number of parameters",
			"want", fmt.Sprint(n), "got", fmt.Sprint(len(args)))
	}
	if n == 0 {
		return st, nil
	}
	b := &binder{vals: make([]any, len(args))}
	for i, a := range args {
		var (
			v   any
			t   bytdb.ColType
			err error
		)
		if ta, ok := a.(TypedArg); ok {
			if v, err = bindArg(ta.Val); err == nil {
				v, t, err = declaredValue(v, ta.Type)
			}
		} else {
			v, err = bindArg(a)
		}
		if err != nil {
			return nil, serr.Wrap(err, "param", fmt.Sprintf("$%d", i+1))
		}
		b.vals[i] = v
		if t != "" {
			// Allocated on the first typed argument only: the embedded
			// API's plain arguments never pay for it.
			if b.typs == nil {
				b.typs = make([]bytdb.ColType, len(args))
			}
			b.typs[i] = t
		}
	}
	return b.bind(st)
}

// declareParams returns st with its placeholders typed by declared
// types (types[i] is $i+1's; "" or a missing entry leaves it untyped),
// still as placeholders: Describe types the result so that select $1
// declared timestamptz describes a timestamptz column, as the bound
// statement will execute. Only types that fix a type count (fixesType);
// with none, st comes back as is.
func declareParams(st Statement, n int, types []bytdb.ColType) (Statement, error) {
	b := &binder{vals: make([]any, n), keep: true}
	for i := range n {
		b.vals[i] = Param(i + 1)
		if i < len(types) && fixesType(types[i]) {
			if b.typs == nil {
				b.typs = make([]bytdb.ColType, n)
			}
			b.typs[i] = types[i]
		}
	}
	if b.typs == nil {
		return st, nil
	}
	return b.bind(st)
}

// bind clones st with its placeholders substituted from b.
func (b *binder) bind(st Statement) (Statement, error) {
	// Every arm assigns into out rather than returning, so the one
	// error check below covers them all: a bad LIMIT/OFFSET value can
	// surface from any statement shape (a subquery deep inside an
	// UPDATE's WHERE binds through the same walk).
	out := st
	switch s := st.(type) {
	case *Insert:
		c := *s
		if s.Query != nil {
			c.Query = bindSelect(s.Query, b)
		}
		c.Rows = make([][]any, len(s.Rows))
		for i, row := range s.Rows {
			r := make([]any, len(row))
			for j, v := range row {
				// Expression values re-bind as expressions do everywhere
				// else: a cloned tree with ExLit placeholders substituted.
				if ex, ok := v.(Expr); ok {
					r[j] = bindExpr(ex, b)
				} else {
					r[j] = b.sub(v)
				}
			}
			c.Rows[i] = r
		}
		if oc := s.Conflict; oc != nil {
			oc2 := *oc
			oc2.Set = make(map[string]any, len(oc.Set))
			for k, v := range oc.Set {
				oc2.Set[k] = b.sub(v)
			}
			oc2.SetEx = make(map[string]Expr, len(oc.SetEx))
			for k, ex := range oc.SetEx {
				oc2.SetEx[k] = bindExpr(ex, b)
			}
			oc2.Where = bindBool(oc.Where, b)
			c.Conflict = &oc2
		}
		c.Returning = bindReturning(s.Returning, b)
		out = &c
	case *Update:
		c := *s
		c.Set = make(map[string]any, len(s.Set))
		for k, v := range s.Set {
			c.Set[k] = b.sub(v)
		}
		c.SetEx = make(map[string]Expr, len(s.SetEx))
		for k, ex := range s.SetEx {
			c.SetEx[k] = bindExpr(ex, b)
		}
		c.From = bindFromItems(s.From, b)
		c.Where = bindBool(s.Where, b)
		c.Returning = bindReturning(s.Returning, b)
		out = &c
	case *Delete:
		c := *s
		c.Using = bindFromItems(s.Using, b)
		c.Where = bindBool(s.Where, b)
		c.Returning = bindReturning(s.Returning, b)
		out = &c
	case *Select:
		out = bindSelect(s, b)
	case *Explain:
		inner, err := b.bind(s.Stmt)
		if err != nil {
			return nil, err
		}
		out = &Explain{Stmt: inner}
	}
	if b.err != nil {
		return nil, b.err
	}
	return out, nil
}

// bindFromItems binds the ON conditions of a FROM list (UPDATE ...
// FROM, DELETE ... USING) into a copy; nil stays nil.
func bindFromItems(items []FromItem, b *binder) []FromItem {
	if items == nil {
		return nil
	}
	out := make([]FromItem, len(items))
	copy(out, items)
	for i := range out {
		out[i].On = bindBool(out[i].On, b)
		out[i].FuncArgs = bindFuncArgs(out[i].FuncArgs, b)
	}
	return out
}

// bindFuncArgs binds a FROM function's arguments into a copy; nil (a
// table, not a function) stays nil, and an empty list stays empty and
// non-nil, since non-nil is what marks the item a function.
func bindFuncArgs(args []Expr, b *binder) []Expr {
	if args == nil {
		return nil
	}
	out := make([]Expr, len(args))
	for i, a := range args {
		out[i] = bindExpr(a, b)
	}
	return out
}

// binder carries one execution's normalized argument values through
// the clone-and-substitute walk. Substitution itself cannot fail, so
// the walk helpers stay error-free; the few value positions that
// demand a specific shape once bound (LIMIT/OFFSET counts) record
// their complaint in err, checked once when bindParams finishes.
//
// A placeholder lands in one of two kinds of position, and a typed
// value (typs) binds differently in each:
//
//	position                       typed by       typed value binds as
//	expression leaf (ExLit):       the value      ExLit{Val, Typ: t}
//	  function argument, operand,
//	  cast, CASE branch, select-
//	  list $1 (see litItem)
//	raw value: a comparison's      its column     the value, a finite
//	  Val, an INSERT value, a                     timestamp or date as
//	  SET value                                   the time.Time it denotes
type binder struct {
	vals []any
	// typs[i] is $i+1's declared type when its value has one (a
	// TypedArg), else ""; nil when no argument is typed.
	typs []bytdb.ColType
	// keep marks declareParams' walk, whose values are the placeholders
	// themselves: LIMIT/OFFSET stay placeholders for Describe to note.
	keep bool
	err  error
}

// typ is $p's declared type, or "".
func (b *binder) typ(p Param) bytdb.ColType {
	if b.typs == nil {
		return ""
	}
	return b.typs[p-1]
}

// sub replaces a Param marker in a raw value position with its bound
// value; any other value passes through untouched.
//
// A raw position is typed by its column, which reads an int64 as its
// own kind: as days in a date column, microseconds in a timestamp one.
// A timestamp bound to a date column (psycopg sends a datetime as
// timestamptz) stored microseconds as days, the year 4388158669, and a
// date bound to a timestamp column stored 1970-01-01 00:00:00.019787.
// So a typed finite timestamp or date becomes the time.Time it denotes,
// which coerceLit converts for whichever column it meets, as it does
// for the embedded API's time.Time arguments. The infinities stay
// sentinels: no time.Time denotes them, and a column of their own type
// reads them as before.
func (b *binder) sub(v any) any {
	p, ok := v.(Param)
	if !ok {
		return v
	}
	val := b.vals[p-1]
	switch b.typ(p) {
	case bytdb.TTimestamp, bytdb.TTimestampNTZ:
		// A timestamp without time zone's clock read as UTC is the
		// time.Time whose UTC clock coerceLit takes back (N-124).
		if us, ok := val.(int64); ok && us != bytdb.TimestampInfinity && us != bytdb.TimestampNegInfinity {
			return time.UnixMicro(us).UTC()
		}
	case bytdb.TDate:
		if d, ok := val.(int64); ok && d != bytdb.DateInfinity && d != bytdb.DateNegInfinity {
			return time.Unix(d*86400, 0).UTC()
		}
	}
	return val
}

// lit binds a literal expression leaf. A placeholder takes its value
// and, when the value is typed, the type: ExLit.Typ is what the typed
// bind pass reads in place of the value's Go kind, so extract(epoch
// from $1) over a bound timestamp resolves against a timestamp rather
// than a bigint.
func (b *binder) lit(n *ExLit) *ExLit {
	c := *n
	if p, ok := n.Val.(Param); ok {
		c.Val = b.vals[p-1]
		c.Bound = true // an argument, not SQL text (N-080)
		if t := b.typ(p); t != "" {
			c.Typ = t
		}
	}
	return &c
}

// litItem binds a bare literal select-list (or RETURNING) entry. The
// parser lowers select $1 to one (lowerItem), which reports its value's
// Go kind as the column type; a typed placeholder becomes an expression
// entry instead, as lowerItem keeps a literal that carries its type, so
// the column is the declared type: a bound timestamp is a timestamptz
// column, not bigint microseconds.
func (b *binder) litItem(it SelectItem) SelectItem {
	p, ok := it.Lit.(Param)
	if !ok {
		return it
	}
	if b.typ(p) == "" {
		it.Lit = b.vals[p-1]
		return it
	}
	name := it.LitName
	if name == "?column?" {
		name = "" // exprName's default; keep the leaf a plain literal
	}
	return SelectItem{Ex: b.lit(&ExLit{Val: p, Name: name}), As: it.As}
}

// count resolves a LIMIT/OFFSET placeholder. NULL means the clause's
// no-op default — Postgres reads LIMIT NULL as "no limit" and OFFSET
// NULL as "skip nothing"; anything else must be a non-negative
// integer, the same rule the grammar enforces for inline counts.
func (b *binder) count(p Param, clause string, nullDefault int64) int64 {
	switch v := b.vals[p-1].(type) {
	case nil:
		return nullDefault
	case int64:
		if v >= 0 {
			return v
		}
		if b.err == nil {
			b.err = serr.New(clause+" must not be negative",
				"param", fmt.Sprintf("$%d", p), "got", fmt.Sprint(v))
		}
	default:
		if b.err == nil {
			b.err = serr.New(clause+" requires a non-negative integer",
				"param", fmt.Sprintf("$%d", p), "got", fmt.Sprintf("%v (%T)", v, v))
		}
	}
	return nullDefault
}

// bindReturning clones a RETURNING clause with placeholders
// substituted, mirroring bindSelect's item handling.
func bindReturning(r Returning, b *binder) Returning {
	if len(r.RetItems) == 0 {
		return r
	}
	c := r
	c.RetItems = make([]SelectItem, len(r.RetItems))
	copy(c.RetItems, r.RetItems)
	for i := range c.RetItems {
		if c.RetItems[i].IsLit {
			c.RetItems[i] = b.litItem(c.RetItems[i])
		}
		c.RetItems[i].Ex = bindExpr(c.RetItems[i].Ex, b)
	}
	return c
}

// bindSelect clones a SELECT with placeholders substituted, including
// expression items, subqueries, and union arms.
func bindSelect(s *Select, b *binder) *Select {
	c := *s
	if len(s.With) > 0 {
		c.With = make([]CTE, len(s.With))
		copy(c.With, s.With)
		for i := range c.With {
			c.With[i].Sel = bindSelect(c.With[i].Sel, b)
		}
	}
	c.From = make([]FromItem, len(s.From))
	copy(c.From, s.From)
	for i := range c.From {
		c.From[i].On = bindBool(c.From[i].On, b)
		c.From[i].FuncArgs = bindFuncArgs(c.From[i].FuncArgs, b)
	}
	c.Where = bindBool(s.Where, b)
	c.Having = bindBool(s.Having, b)
	c.Items = make([]SelectItem, len(s.Items))
	copy(c.Items, s.Items)
	for i := range c.Items {
		if c.Items[i].IsLit {
			c.Items[i] = b.litItem(c.Items[i])
		}
		c.Items[i].Ex = bindExpr(c.Items[i].Ex, b)
	}
	if len(s.GroupBy) > 0 { // preserve nil: it means "not an aggregate"
		c.GroupBy = make([]GroupItem, len(s.GroupBy))
		copy(c.GroupBy, s.GroupBy)
		for i := range c.GroupBy {
			c.GroupBy[i].Ex = bindExpr(c.GroupBy[i].Ex, b)
		}
	}
	c.OrderBy = make([]OrderItem, len(s.OrderBy))
	copy(c.OrderBy, s.OrderBy)
	for i := range c.OrderBy {
		c.OrderBy[i].Ex = bindExpr(c.OrderBy[i].Ex, b)
	}
	c.Union = make([]UnionArm, len(s.Union))
	copy(c.Union, s.Union)
	for i := range c.Union {
		c.Union[i].Sel = bindSelect(c.Union[i].Sel, b)
	}
	// LIMIT/OFFSET placeholders resolve into their int64 twins here,
	// on the per-execution copy — everything downstream (sorting,
	// slicing, EXPLAIN) keeps reading plain integers. declareParams'
	// walk has no values yet and leaves them for Describe.
	if b.keep {
		return &c
	}
	if c.LimitParam != 0 {
		c.Limit = b.count(c.LimitParam, "LIMIT", -1)
		c.LimitParam = 0
	}
	if c.OffsetParam != 0 {
		c.Offset = b.count(c.OffsetParam, "OFFSET", 0)
		c.OffsetParam = 0
	}
	return &c
}

// bindBool clones a condition tree, substituting placeholder leaves.
func bindBool(e BoolExpr, b *binder) BoolExpr {
	switch n := e.(type) {
	case nil:
		return nil
	case *Pred:
		c := *n
		if _, ok := c.Val.(Param); ok {
			// An argument, not SQL text (N-080). A typed one counts too:
			// a timestamp argument bound to infinity stays the int64
			// sentinel (sub), which only this lets meet a timestamp.
			c.Bound = true
		}
		c.Val = b.sub(c.Val)
		return &c
	case *Cond:
		return &Cond{Ex: bindExpr(n.Ex, b)}
	case *Not:
		return &Not{Expr: bindBool(n.Expr, b)}
	case *And:
		exprs := make([]BoolExpr, len(n.Exprs))
		for i, s := range n.Exprs {
			exprs[i] = bindBool(s, b)
		}
		return &And{Exprs: exprs}
	case *Or:
		exprs := make([]BoolExpr, len(n.Exprs))
		for i, s := range n.Exprs {
			exprs[i] = bindBool(s, b)
		}
		return &Or{Exprs: exprs}
	}
	return e
}

// bindExpr clones an expression with placeholders substituted.
func bindExpr(e Expr, b *binder) Expr {
	switch n := e.(type) {
	case nil:
		return nil
	case *ExLit:
		return b.lit(n)
	case *exRow:
		// Bound like any expression (NP-36; see walkExpr), so the row
		// reaches the typing pass and evaluator that refuse it with
		// their own message.
		c := &exRow{Elems: make([]Expr, len(n.Elems))}
		for i, el := range n.Elems {
			c.Elems[i] = bindExpr(el, b)
		}
		return c
	case *ExCol:
		return e
	case *ExAgg:
		if n.plainAgg() {
			return e
		}
		c := *n
		if n.Arg != nil {
			c.Arg = bindExpr(n.Arg, b)
		}
		if n.Sep != nil {
			c.Sep = bindExpr(n.Sep, b)
		}
		if n.Filter != nil {
			c.Filter = bindExpr(n.Filter, b)
		}
		if len(n.OrderBy) > 0 {
			// A fresh slice: the parsed tree is shared through the parse
			// cache and must never be written through.
			c.OrderBy = slices.Clone(n.OrderBy)
			for i := range c.OrderBy {
				c.OrderBy[i].Ex = bindExpr(n.OrderBy[i].Ex, b)
			}
		}
		return &c
	case *ExAnd:
		c := &ExAnd{Exprs: make([]Expr, len(n.Exprs))}
		for i, s := range n.Exprs {
			c.Exprs[i] = bindExpr(s, b)
		}
		return c
	case *ExOr:
		c := &ExOr{Exprs: make([]Expr, len(n.Exprs))}
		for i, s := range n.Exprs {
			c.Exprs[i] = bindExpr(s, b)
		}
		return c
	case *ExNot:
		return &ExNot{E: bindExpr(n.E, b)}
	case *ExCmp:
		return &ExCmp{Op: n.Op, L: bindExpr(n.L, b), R: bindExpr(n.R, b)}
	case *ExAny:
		return &ExAny{Op: n.Op, L: bindExpr(n.L, b), R: bindExpr(n.R, b), All: n.All}
	case *ExIsNull:
		return &ExIsNull{E: bindExpr(n.E, b), Not: n.Not}
	case *ExBetween:
		// A struct copy keeps Not/Sym and the typing pass's per-bound
		// conversions (LoConv/HiConv, immutable templates, safe to share).
		c := *n
		c.E, c.Lo, c.Hi = bindExpr(n.E, b), bindExpr(n.Lo, b), bindExpr(n.Hi, b)
		return &c
	case *ExDistinct:
		return &ExDistinct{L: bindExpr(n.L, b), R: bindExpr(n.R, b), Not: n.Not}
	case *ExIn:
		c := &ExIn{E: bindExpr(n.E, b), Not: n.Not, List: make([]Expr, len(n.List))}
		for i, s := range n.List {
			c.List[i] = bindExpr(s, b)
		}
		return c
	case *ExCase:
		c := &ExCase{Operand: bindExpr(n.Operand, b), Else: bindExpr(n.Else, b),
			Whens: make([]ExWhen, len(n.Whens)), OpLowered: n.OpLowered}
		for i, w := range n.Whens {
			c.Whens[i] = ExWhen{When: bindExpr(w.When, b), Then: bindExpr(w.Then, b)}
		}
		return c
	case *ExFunc:
		c := &ExFunc{Name: n.Name, Args: make([]Expr, len(n.Args))}
		for i, a := range n.Args {
			c.Args[i] = bindExpr(a, b)
		}
		return c
	case *ExCast:
		return &ExCast{E: bindExpr(n.E, b), Type: n.Type, From: n.From, Func: n.Func, SignFold: n.SignFold}
	case *ExIndex:
		return &ExIndex{E: bindExpr(n.E, b), Idx: bindExpr(n.Idx, b), Kind: n.Kind, Elem: n.Elem}
	case *ExArray:
		// Types is the typing pass's record of each element's type;
		// it must survive the copy, as ExArith.Kind must (N-079).
		c := &ExArray{Elems: make([]Expr, len(n.Elems)), Types: n.Types}
		for i, el := range n.Elems {
			c.Elems[i] = bindExpr(el, b)
		}
		return c
	case *ExWindow:
		c := *n
		c.Arg = bindExpr(n.Arg, b)
		c.Offset = bindExpr(n.Offset, b)
		c.Default = bindExpr(n.Default, b)
		c.Sep = bindExpr(n.Sep, b)
		c.Filter = bindExpr(n.Filter, b)
		c.Partition = make([]Expr, len(n.Partition))
		for i, e := range n.Partition {
			c.Partition[i] = bindExpr(e, b)
		}
		c.OrderBy = make([]OrderItem, len(n.OrderBy))
		for i, o := range n.OrderBy {
			o.Ex = bindExpr(o.Ex, b)
			c.OrderBy[i] = o
		}
		if n.Frame != nil {
			// Deep-copy the frame: the shallow struct copy above shares
			// the pointer, and binding must not mutate the cached AST.
			f := *n.Frame
			f.Start.Offset = bindExpr(n.Frame.Start.Offset, b)
			f.End.Offset = bindExpr(n.Frame.End.Offset, b)
			c.Frame = &f
		}
		return &c
	case *ExArith:
		// A struct copy, so every typing decision on the node (Kind, and
		// Elem for the array operators) survives without being listed.
		c := *n
		c.L, c.R = bindExpr(n.L, b), bindExpr(n.R, b)
		return &c
	case *ExSub:
		return &ExSub{Sel: bindSelect(n.Sel, b)}
	}
	return e
}

// bindArg normalizes one argument to the value kinds the executor
// compares and the engine stores: int64, float64, string, bool,
// []byte, or nil (SQL NULL). A time.Time stays itself — whether it
// means timestamp micros or date days depends on the column it meets,
// so the conversion happens where the type is known (coerceLit, the
// engine's coerce); a [16]byte is a UUID's natural Go shape.
func bindArg(a any) (any, error) {
	switch v := a.(type) {
	case nil, int64, float64, string, bool, []byte, time.Time, bytdb.Decimal, bytdb.Interval, bytdb.CIText,
		bytdb.JSONB:
		return v, nil
	case [16]byte:
		return v[:], nil
	case int:
		return int64(v), nil
	case int8:
		return int64(v), nil
	case int16:
		return int64(v), nil
	case int32:
		return int64(v), nil
	case uint8:
		return int64(v), nil
	case uint16:
		return int64(v), nil
	case uint32:
		return int64(v), nil
	case uint:
		if uint64(v) > math.MaxInt64 {
			return nil, serr.New("integer parameter overflows int64", "value", fmt.Sprint(v))
		}
		return int64(v), nil
	case uint64:
		if v > math.MaxInt64 {
			return nil, serr.New("integer parameter overflows int64", "value", fmt.Sprint(v))
		}
		return int64(v), nil
	case float32:
		return float64(v), nil
	}
	// Named types, pointers, driver.Valuer, 16-byte arrays and []string
	// reduce to the kinds above (deep-look D-56); a []string becomes the
	// text[] literal, the SQL layer's runtime form of an array.
	nv, err := bytdb.NormalizeValue(a)
	if errors.Is(err, bytdb.ErrUnsupportedValue) {
		return nil, serr.New("unsupported parameter type", "type", fmt.Sprintf("%T", a))
	}
	if err != nil {
		return nil, err
	}
	if ss, ok := nv.([]string); ok {
		elems := make([]any, len(ss))
		for i, s := range ss {
			elems[i] = s
		}
		return bytdb.FormatTextArray(elems), nil
	}
	// Recurse only on a value NormalizeValue actually changed. Every kind
	// it returns as is must be bound by the switch above; one that is not
	// would recurse forever (a Decimal did, before N-048 listed it), so
	// refuse it instead of overflowing the stack.
	if reflect.TypeOf(nv) == reflect.TypeOf(a) {
		return nil, serr.New("unsupported parameter type", "type", fmt.Sprintf("%T", a))
	}
	return bindArg(nv)
}
