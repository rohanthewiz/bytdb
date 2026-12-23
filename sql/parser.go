package sql

import (
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"

	"github.com/rohanthewiz/bytdb"
	"github.com/rohanthewiz/bytdb/interval"
	"github.com/rohanthewiz/serr"
)

// Parse parses one SQL statement; a trailing semicolon is allowed.
// Identifiers longer than 63 bytes are truncated, as in Postgres; the
// notices that raises are dropped here (parseNoticed keeps them).
func Parse(src string) (Statement, error) {
	st, _, err := parseNoticed(src)
	return st, err
}

// parseHook, when set, is called with every text parseNoticed parses.
// Tests set it to count parses (TestNP46ViewBodiesParsedOnce); the sql
// tests never run in parallel, so it needs no lock. A nil check costs
// nothing beside a parse.
var parseHook func(src string)

// parseNoticed is Parse that also returns the lexer's notices, one line
// per identifier it truncated (N-063). They belong to the statement
// text, not to an execution: the parse cache keeps them with the tree,
// DB.Exec and Session.Exec put them ahead of the Result's own notice,
// and a prepared Stmt reports them once, from Stmt.Notice, the way
// Postgres raises them at PREPARE (or the wire Parse) and not again at
// each EXECUTE.
func parseNoticed(src string) (Statement, []string, error) {
	if parseHook != nil {
		parseHook(src)
	}
	toks, notices, err := lexNoticed(src)
	if err != nil {
		return nil, nil, err
	}
	p := &parser{toks: toks, src: src}
	st, err := p.statement()
	if err != nil {
		return nil, nil, err
	}
	p.acceptOp(";")
	if p.cur().kind != tEOF {
		return nil, nil, p.unexpected("end of statement")
	}
	if err := attachCTEs(st, p.ctes); err != nil {
		return nil, nil, err
	}
	// Locking clauses are checked once the whole statement is known:
	// one reaches into the derived tables of its FROM, whose bodies are
	// the WITH entries just attached (N-162).
	if p.locks > 0 {
		if err := checkStmtLocking(st); err != nil {
			return nil, nil, err
		}
	}
	return st, notices, nil
}

// attachCTEs hangs the statement's accumulated WITH entries (written
// and derived-table synthetics alike) on its top-level SELECT, where
// the executor materializes them. Statements without a SELECT to hang
// them on cannot host them.
func attachCTEs(st Statement, ctes []CTE) error {
	if len(ctes) == 0 {
		return nil
	}
	seen := map[string]bool{}
	for _, c := range ctes {
		if seen[c.Name] {
			return serr.New(`WITH query name "` + c.Name + `" specified more than once`)
		}
		seen[c.Name] = true
	}
	switch s := st.(type) {
	case *Select:
		s.With = ctes
		return nil
	case *Insert:
		// INSERT ... SELECT: the derived tables belong to its query.
		if s.Query != nil {
			s.Query.With = append(s.Query.With, ctes...)
			return nil
		}
	case *Explain:
		return attachCTEs(s.Stmt, ctes)
	}
	return serr.New("WITH and derived tables are only supported in SELECT statements")
}

// parseCheckExpr parses a stored CHECK constraint expression.
func parseCheckExpr(src string) (Expr, error) {
	toks, err := lex(src)
	if err != nil {
		return nil, err
	}
	p := &parser{toks: toks, src: src}
	ex, err := p.expression()
	if err != nil {
		return nil, err
	}
	if p.cur().kind != tEOF {
		return nil, p.unexpected("end of expression")
	}
	return ex, nil
}

// maxParseDepth bounds expression nesting. The parser is recursive
// descent, so input depth is call-stack depth: without a bound, a few
// MB of nested parens is a fatal stack overflow that recover() cannot
// catch — a remote kill for any server embedding the parser. The limit
// also bounds AST depth, protecting every later recursive walk
// (lowering, planning, evaluation). 1000 is far beyond any real query
// (Postgres's default max_stack_depth allows on the order of a hundred
// levels) while costing only a few thousand Go frames.
const maxParseDepth = 1000

// maxExprDepth bounds the depth of the expression tree a statement
// builds, which maxParseDepth alone does not. The binary-operator and
// postfix levels (+ - || * / %, ::, [], comparisons, IS NULL, IN, LIKE,
// BETWEEN) parse iteratively, so a chain like 1+1+1+... never nests the
// parser — but it builds a left-deep tree as deep as the chain, and
// every later walk (binding, typing, evaluation) recurses once per
// level. A million-term chain fits in pgwire's 64 MiB frame and
// overflowed the Go stack: a fatal error recover() cannot catch, so one
// statement killed the server (deep-look D-06).
//
// The bound is on depth, not on a statement-wide count of operators,
// because depth is what costs stack: a 50,000-row INSERT with a $n::int
// cast in every cell builds 50,000 shallow trees and must keep working.
// Depth is tracked during parsing (see parser.lastDepth) rather than by
// a walk afterwards, so the check needs no walker that knows every node
// type. 10,000 levels is far beyond any real query and costs a few MB
// of stack per walk at most.
const maxExprDepth = 10_000

// maxLogicalNodes bounds the logical size of an expression a desugaring
// builds by referencing one parsed subtree several times: the number of
// nodes a tree walk visits, counting a shared subtree once per
// reference. Depth bounds do not catch such sharing — a (a, b) IN
// ((...), (...)) list repeats the row once per entry, so nesting row
// INs multiplies the walk per level while the depth stays small — and
// every later pass (bind, type, eval) walks the shared DAG as a tree
// (NP-11). One million nodes is far beyond any real expression.
const maxLogicalNodes = 1 << 20

// rowInBudget is the logical-size limit for a row IN lowered within a
// statement of ntoks tokens: maxLogicalNodes plus a linear allowance
// that a flat list, however long, stays under (its lowering costs about
// two nodes per token).
func rowInBudget(ntoks int) int64 { return maxLogicalNodes + 4*int64(ntoks) }

// errTooComplex is the "statement too complex" refusal of an
// expression past its logical-size budget (SQLSTATE 54001 over pgwire).
func errTooComplex() error {
	return serr.New("statement too complex: expression expands to more than "+
		fmt.Sprint(maxLogicalNodes)+" nodes",
		"hint", "avoid nesting row comparisons inside row IN lists")
}

// logicalSize is e's node count with shared subtrees counted once per
// reference, saturating just past limit. memo holds each node's size,
// so a DAG costs time linear in its distinct nodes, never in the
// (possibly exponential) count it reports. Children are found through
// walkExpr, so every node kind it knows is covered.
func logicalSize(e Expr, limit int64, memo map[Expr]int64) int64 {
	if e == nil {
		return 0
	}
	if n, ok := memo[e]; ok {
		return n
	}
	size := int64(1)
	root := true
	walkExpr(e, func(x Expr) bool {
		if root {
			root = false
			return true // descend into e's direct children only
		}
		if size <= limit {
			size += logicalSize(x, limit, memo)
		}
		return false
	})
	if r, ok := e.(*exRow); ok { // a row is not a walkExpr container
		for _, el := range r.Elems {
			if size <= limit {
				size += logicalSize(el, limit, memo)
			}
		}
	}
	size = min(size, limit+1)
	memo[e] = size
	return size
}

// maxParamNumber bounds $n placeholders. 65535 is the wire protocol's
// own ceiling (Bind carries the parameter count as an int16), so no
// conforming client can bind more; see the tParam case in literal for
// why an unbounded $n is dangerous.
const maxParamNumber = 65535

type parser struct {
	toks []token
	src  string // for slicing verbatim expression text (CHECK constraints)
	i    int

	// depth is the current expression-nesting depth; see enter.
	depth int

	// lastDepth is the tree depth of the expression the most recent
	// expression-level parse step returned (a leaf is 1), and frameMax
	// the deepest such tree completed since the innermost enclosing
	// measure began. Each step that wraps operands in a new node computes
	// the node's depth as 1 + the deepest operand and refuses it past
	// maxExprDepth (see done). Constructs that parse operands through
	// helpers whose results they cannot see directly — a function call's
	// arguments, an IN list, a subquery — use measure, which reports the
	// deepest subtree completed inside them.
	lastDepth int
	frameMax  int

	// ctes accumulates the statement's WITH entries — written ones and
	// the synthetic ones derived tables lower to — in completion order,
	// which is dependency order (an inner query finishes parsing before
	// whatever contains it). Parse attaches them to the top-level
	// SELECT; nDerived numbers the synthetic names.
	ctes     []CTE
	nDerived int
	// subDepth counts the expression subqueries being parsed
	// (subSelect): a CTE hoisted while it is positive is marked
	// CTE.InSub, since its body may read an enclosing query's row.
	subDepth int

	// locks counts the locking clauses parsed (lockingClause). The
	// shape check (checkLocking) runs only when it is positive, so a
	// statement without one pays nothing for it.
	locks int

	// windows holds the named windows (WINDOW w AS (...)) of the SELECT
	// core being parsed, for OVER w and OVER (w ...) to resolve
	// (N-082). selectCore sets it from a pre-scan of its own clause;
	// every SELECT entry point (selectStmt, queryExpr) restores the
	// enclosing query's on return, so a subquery's windows never leak
	// out and its ORDER BY still sees its core's.
	windows map[string]*ExWindow

	// noPosForm records the token positions where POSITION(a IN b) was
	// tried and was not that form, so the ordinary-call re-parse does
	// not try again (NP-12). Without it, each nested position(...) call
	// re-parsed its argument once per enclosing attempt: 2^N parses for
	// N levels in a few hundred bytes. Allocated on first use.
	noPosForm map[int]bool
}

// enter counts one level of expression nesting, rejecting input past
// maxParseDepth; every call must pair with leave (via defer).
func (p *parser) enter() error {
	p.depth++
	if p.depth > maxParseDepth {
		return serr.New("expression is nested too deeply",
			"limit", fmt.Sprint(maxParseDepth), "pos", fmt.Sprint(p.cur().pos))
	}
	return nil
}

func (p *parser) leave() { p.depth-- }

// done records that the parse step just finishing built a tree of depth
// d, refusing it past maxExprDepth with Postgres's SQLSTATE 54001 class
// (pgwire keys it off "statement too complex").
func (p *parser) done(d int) error {
	if d > maxExprDepth {
		return serr.New("statement too complex: expression is nested more than "+
			fmt.Sprint(maxExprDepth)+" levels deep",
			"hint", "split the expression, or use a list (IN, ARRAY) instead of a chain of operators")
	}
	p.lastDepth = d
	p.frameMax = max(p.frameMax, d)
	return nil
}

// measure runs parse and returns the depth of the deepest expression
// tree completed during it (0 if none), leaving frameMax covering it.
func (p *parser) measure(parse func() error) (int, error) {
	saved := p.frameMax
	p.frameMax = 0
	err := parse()
	nested := p.frameMax
	p.frameMax = max(saved, nested)
	return nested, err
}

func (p *parser) cur() token { return p.toks[p.i] }

func (p *parser) advance() {
	if p.cur().kind != tEOF {
		p.i++
	}
}

// acceptKw consumes kw (an unquoted, lowercased keyword) if it is next.
func (p *parser) acceptKw(kw string) bool {
	if t := p.cur(); t.kind == tIdent && t.text == kw {
		p.advance()
		return true
	}
	return false
}

func (p *parser) expectKw(kw string) error {
	if !p.acceptKw(kw) {
		return p.unexpected(strings.ToUpper(kw))
	}
	return nil
}

func (p *parser) acceptOp(op string) bool {
	if t := p.cur(); t.kind == tOp && t.text == op {
		p.advance()
		return true
	}
	return false
}

func (p *parser) expectOp(op string) error {
	if !p.acceptOp(op) {
		return p.unexpected("'" + op + "'")
	}
	return nil
}

func (p *parser) unexpected(want string) error {
	t := p.cur()
	got := "'" + t.text + "'"
	// The message names the offending token, as Postgres's does —
	// `syntax error at or near "insrt"` — so err.Error() alone says
	// where parsing stopped (it was the bare "syntax error"); the
	// expectation and the 0-based offset stay fields (deep-look D-56).
	msg := `syntax error at or near "` + strings.ReplaceAll(t.text, `"`, `""`) + `"`
	if t.kind == tEOF {
		got, msg = "end of input", "syntax error at end of input"
	}
	return serr.New(msg, "want", want, "got", got, "pos", fmt.Sprint(t.pos))
}

// ident consumes an identifier, quoted or not.
func (p *parser) ident(what string) (string, error) {
	t := p.cur()
	switch t.kind {
	case tIdent:
		p.advance()
		return t.text, nil
	case tQIdent:
		if t.text == "" {
			return "", serr.New("empty quoted identifier", "pos", fmt.Sprint(t.pos))
		}
		p.advance()
		return t.text, nil
	}
	return "", p.unexpected(what)
}

func (p *parser) statement() (Statement, error) {
	switch {
	case p.acceptKw("create"):
		if p.acceptKw("table") {
			return p.createTable()
		}
		// Statements for things bytdb does not have run as no-ops
		// (deep-look D-54): a schema (everything lives in public) and
		// an extension (what pgcrypto and uuid-ossp provide that
		// migrations use — gen_random_uuid() — is built in).
		if p.acceptKw("schema") {
			return p.ignoreRest("CREATE SCHEMA"), nil
		}
		if p.acceptKw("extension") {
			return p.ignoreRest("CREATE EXTENSION"), nil
		}
		if p.acceptKw("sequence") {
			return p.createSequence()
		}
		if p.acceptKw("or") {
			if err := p.expectKw("replace"); err != nil {
				return nil, err
			}
			if err := p.expectKw("view"); err != nil {
				return nil, err
			}
			return p.createView(true)
		}
		if p.acceptKw("view") {
			return p.createView(false)
		}
		unique := p.acceptKw("unique")
		if p.acceptKw("index") {
			return p.createIndex(unique)
		}
		return nil, p.unexpected("TABLE, VIEW, SEQUENCE, or [UNIQUE] INDEX")
	case p.acceptKw("comment"):
		return p.ignoreRest("COMMENT"), nil
	case p.acceptKw("analyze"), p.acceptKw("analyse"):
		return p.ignoreRest("ANALYZE"), nil
	case p.acceptKw("lock"):
		// LOCK [TABLE] t [IN mode MODE] [NOWAIT]. In the default mode
		// writes already serialize on the writer lock; under concurrent
		// writes a LOCK used for mutual exclusion is NOT honored — see
		// docs/gotchas.md.
		return p.ignoreRest("LOCK TABLE"), nil
	case p.acceptKw("drop"):
		switch {
		case p.acceptKw("table"):
			dt := &DropTable{}
			if p.acceptKw("if") {
				if err := p.expectKw("exists"); err != nil {
					return nil, err
				}
				dt.IfExists = true
			}
			var err error
			if dt.Table, err = p.tableName(); err != nil {
				return nil, err
			}
			for p.acceptOp(",") {
				name, err := p.tableName()
				if err != nil {
					return nil, err
				}
				dt.More = append(dt.More, name)
			}
			dt.Cascade = p.dropBehavior()
			return dt, nil
		case p.acceptKw("view"):
			dv := &DropView{}
			if p.acceptKw("if") {
				if err := p.expectKw("exists"); err != nil {
					return nil, err
				}
				dv.IfExists = true
			}
			var err error
			if dv.Name, err = p.tableName(); err != nil {
				return nil, err
			}
			dv.Cascade = p.dropBehavior()
			return dv, nil
		case p.acceptKw("sequence"):
			return p.dropSequence()
		case p.acceptKw("index"):
			return p.dropIndex()
		}
		return nil, p.unexpected("TABLE, VIEW, SEQUENCE, or INDEX")
	case p.acceptKw("alter"):
		if p.acceptKw("sequence") {
			return p.alterSequence()
		}
		if p.acceptKw("index") {
			return p.alterIndex()
		}
		return p.alterTable()
	case p.acceptKw("truncate"):
		return p.truncateStmt()
	case p.acceptKw("vacuum"):
		return p.vacuumStmt()
	case p.acceptKw("show"):
		return p.showStmt()
	case p.acceptKw("insert"):
		return p.insert()
	case p.acceptKw("with"):
		return p.withStmt()
	case p.acceptKw("select"):
		return p.selectStmt()
	case p.cur().kind == tIdent && p.cur().text == "values",
		p.cur().kind == tOp && p.cur().text == "(":
		// VALUES as a query, and a query that opens with a parenthesized
		// operand: (SELECT ...) UNION (SELECT ...) (deep-look D-52).
		return p.queryExpr()
	case p.acceptKw("update"):
		return p.update()
	case p.acceptKw("delete"):
		return p.deleteStmt()
	case p.acceptKw("explain"):
		return p.explainStmt()
	case p.acceptKw("set"):
		return p.setStmt()
	case p.acceptKw("reset"):
		// RESET name (or RESET ALL) is SET name TO DEFAULT.
		if p.acceptKw("all") {
			return &SetVar{Name: "all", IsDefault: true, Tag: "RESET"}, nil
		}
		if p.cur().kind == tIdent && p.cur().text == "session" && p.tokAt(1).text == "authorization" {
			p.i += 2
			return &SetVar{Name: "session_authorization", IsDefault: true, Tag: "RESET"}, nil
		}
		name, err := p.paramName()
		if err != nil {
			return nil, err
		}
		return &SetVar{Name: name, IsDefault: true, Tag: "RESET"}, nil
	case p.acceptKw("discard"):
		return p.discardStmt()
	case p.acceptKw("deallocate"):
		// DEALLOCATE [PREPARE] name | ALL (deep-look D-51).
		p.acceptKw("prepare")
		if p.acceptKw("all") {
			return &Deallocate{}, nil
		}
		name, err := p.ident("a prepared statement name")
		if err != nil {
			return nil, err
		}
		return &Deallocate{Name: name}, nil
	case p.acceptKw("begin"):
		if !p.acceptKw("work") {
			p.acceptKw("transaction")
		}
		return p.txnModes(&TxnControl{Kind: TxnBegin, Tag: "BEGIN"})
	case p.acceptKw("start"):
		if err := p.expectKw("transaction"); err != nil {
			return nil, err
		}
		return p.txnModes(&TxnControl{Kind: TxnBegin, Tag: "START TRANSACTION"})
	case p.acceptKw("commit"), p.acceptKw("end"):
		return p.txnEnd(&TxnControl{Kind: TxnCommit, Tag: "COMMIT"})
	case p.acceptKw("rollback"), p.acceptKw("abort"):
		return p.txnEnd(&TxnControl{Kind: TxnRollback, Tag: "ROLLBACK"})
	case p.acceptKw("savepoint"):
		name, err := p.ident("a savepoint name")
		if err != nil {
			return nil, err
		}
		return &TxnControl{Kind: TxnSavepoint, Tag: "SAVEPOINT", Name: name}, nil
	case p.acceptKw("release"):
		p.acceptKw("savepoint")
		name, err := p.ident("a savepoint name")
		if err != nil {
			return nil, err
		}
		return &TxnControl{Kind: TxnRelease, Tag: "RELEASE", Name: name}, nil
	}
	return nil, p.unexpected("a SQL statement")
}

// explainStmt parses EXPLAIN [(option, ...)] | [ANALYZE] [VERBOSE]
// followed by an explainable statement. ANALYZE is rejected — bytdb
// does not instrument execution, and pretending to would lie about
// what ran; the other Postgres options parse and are ignored except
// FORMAT, which must be TEXT.
// setStmt parses SET [SESSION|LOCAL] name {=|TO} value[, ...] after
// the SET keyword. SESSION and LOCAL both scope to the session: bytdb
// has no transaction-scoped parameters, so LOCAL degrades to SESSION.
// SET TIME ZONE, the one grammar special case drivers actually send,
// parses as the timezone parameter.
func (p *parser) setStmt() (Statement, error) {
	session := p.acceptKw("session")
	if !session {
		p.acceptKw("local")
	}
	// SET SESSION CHARACTERISTICS AS TRANSACTION <modes> is the
	// statement JDBC's setTransactionIsolation issues: it sets the
	// session defaults, so it lowers to the default_transaction_*
	// parameters.
	if session && p.acceptKw("characteristics") {
		for _, kw := range []string{"as", "transaction"} {
			if err := p.expectKw(kw); err != nil {
				return nil, err
			}
		}
		return p.setTxnModes("default_")
	}
	// SET SESSION AUTHORIZATION name | DEFAULT: bytdb has no roles, so
	// the name is remembered for SHOW and otherwise changes nothing.
	if session && p.acceptKw("authorization") {
		if p.acceptKw("default") {
			return &SetVar{Name: "session_authorization", IsDefault: true, Tag: "SET"}, nil
		}
		v, err := p.setValue()
		if err != nil {
			return nil, err
		}
		return &SetVar{Name: "session_authorization", Value: v, Tag: "SET"}, nil
	}
	// SET TRANSACTION <modes> scopes to the open block only; each mode
	// lowers to its parameter (transaction_isolation,
	// transaction_read_only), which the Session treats transactionally
	// (Postgres defines the parameters and the statement as equivalent).
	if p.acceptKw("transaction") {
		return p.setTxnModes("")
	}
	// SET NAMES 'enc' is the standard spelling of client_encoding.
	if p.acceptKw("names") {
		if p.acceptKw("default") {
			return &SetVar{Name: "client_encoding", IsDefault: true, Tag: "SET"}, nil
		}
		v, err := p.setValue()
		if err != nil {
			return nil, err
		}
		return &SetVar{Name: "client_encoding", Value: v, Tag: "SET"}, nil
	}
	// SET ROLE name | NONE: remembered, like SESSION AUTHORIZATION.
	if p.acceptKw("role") {
		v, err := p.setValue()
		if err != nil {
			return nil, err
		}
		return &SetVar{Name: "role", Value: v, Tag: "SET"}, nil
	}
	if p.acceptKw("time") {
		if err := p.expectKw("zone"); err != nil {
			return nil, err
		}
		v, err := p.setValue()
		if err != nil {
			return nil, err
		}
		return &SetVar{Name: "timezone", Value: v, Tag: "SET"}, nil
	}
	name, err := p.paramName()
	if err != nil {
		return nil, err
	}
	if !p.acceptOp("=") {
		if err := p.expectKw("to"); err != nil {
			return nil, err
		}
	}
	if p.acceptKw("default") {
		return &SetVar{Name: name, IsDefault: true, Tag: "SET"}, nil
	}
	var vals []string
	for {
		v, err := p.setValue()
		if err != nil {
			return nil, err
		}
		vals = append(vals, v)
		if !p.acceptOp(",") {
			break
		}
	}
	return &SetVar{Name: name, Value: strings.Join(vals, ", "), Tag: "SET"}, nil
}

// paramName reads a configuration parameter name, including a dotted
// custom one (SET app.user_id = '5' — the placeholder namespace
// extensions and applications use, readable through current_setting).
func (p *parser) paramName() (string, error) {
	name, err := p.ident("a configuration parameter")
	if err != nil {
		return "", err
	}
	for p.acceptOp(".") {
		part, err := p.ident("a configuration parameter")
		if err != nil {
			return "", err
		}
		name += "." + part
	}
	return strings.ToLower(name), nil
}

// setTxnModes parses the transaction modes after SET TRANSACTION (prefix
// "") or SET SESSION CHARACTERISTICS AS TRANSACTION (prefix "default_")
// into the SETs of the parameters they stand for. Several modes chain
// through SetVar.Also. [NOT] DEFERRABLE is accepted and remembered: it
// only matters for serializable read-only waits Postgres performs and
// bytdb does not need.
func (p *parser) setTxnModes(prefix string) (Statement, error) {
	var vars []*SetVar
	set := func(name, v string) {
		vars = append(vars, &SetVar{Name: prefix + name, Value: v, Tag: "SET"})
	}
	for {
		switch {
		case p.acceptKw("isolation"):
			if err := p.expectKw("level"); err != nil {
				return nil, err
			}
			lvl, err := p.isolationLevel()
			if err != nil {
				return nil, err
			}
			set("transaction_isolation", lvl)
		case p.acceptKw("read"):
			switch {
			case p.acceptKw("only"):
				set("transaction_read_only", "on")
			case p.acceptKw("write"):
				set("transaction_read_only", "off")
			default:
				return nil, p.unexpected("ONLY or WRITE")
			}
		case p.acceptKw("not"):
			if err := p.expectKw("deferrable"); err != nil {
				return nil, err
			}
			set("transaction_deferrable", "off")
		case p.acceptKw("deferrable"):
			set("transaction_deferrable", "on")
		default:
			if len(vars) == 0 {
				return nil, p.unexpected("a transaction mode")
			}
			last := vars[len(vars)-1]
			last.Also = vars[:len(vars)-1]
			return last, nil
		}
		p.acceptOp(",")
	}
}

// discardStmt parses the target after DISCARD.
func (p *parser) discardStmt() (Statement, error) {
	for _, w := range []string{"all", "plans", "sequences", "temp", "temporary"} {
		if p.acceptKw(w) {
			if w == "temporary" {
				w = "temp"
			}
			return &Discard{What: w}, nil
		}
	}
	return nil, p.unexpected("ALL, PLANS, SEQUENCES, or TEMP")
}

// setValue consumes one SET value: a literal, an identifier (on, off,
// public, "$user"), or a signed number — value text only, since SET
// applies parameters rather than evaluating expressions.
func (p *parser) setValue() (string, error) {
	t := p.cur()
	switch t.kind {
	case tString, tNumber, tIdent, tQIdent:
		p.advance()
		return t.text, nil
	case tOp:
		if t.text == "-" {
			p.advance()
			if n := p.cur(); n.kind == tNumber {
				p.advance()
				return "-" + n.text, nil
			}
			return "", p.unexpected("a number")
		}
	}
	return "", p.unexpected("a parameter value")
}

func (p *parser) explainStmt() (Statement, error) {
	analyze := false
	if p.cur().kind == tOp && p.cur().text == "(" {
		p.advance()
		for {
			opt, err := p.ident("an EXPLAIN option")
			if err != nil {
				return nil, err
			}
			switch opt {
			case "analyze", "analyse":
				analyze = p.explainOptBool()
			case "verbose", "costs", "buffers", "timing", "summary",
				"settings", "wal", "generic_plan", "memory", "serialize":
				p.explainOptBool()
			case "format":
				f, err := p.ident("a format name")
				if err != nil {
					return nil, err
				}
				if f != "text" {
					return nil, serr.New("only EXPLAIN (FORMAT TEXT) is supported", "format", f)
				}
			default:
				return nil, serr.New("unrecognized EXPLAIN option", "option", opt)
			}
			if !p.acceptOp(",") {
				break
			}
		}
		if err := p.expectOp(")"); err != nil {
			return nil, err
		}
	} else {
		for {
			switch {
			case p.acceptKw("analyze"), p.acceptKw("analyse"):
				analyze = true
			case p.acceptKw("verbose"):
			default:
				goto stmt
			}
		}
	}
stmt:
	if analyze {
		return nil, serr.New("EXPLAIN ANALYZE is not supported")
	}
	// EXPLAIN EXPLAIN ... is a syntax error in Postgres. Rejecting it
	// here also caps the recursion explainStmt -> statement ->
	// explainStmt, which otherwise has no depth guard: a few hundred KiB
	// of repeated EXPLAIN keywords would overflow the goroutine stack,
	// which Go cannot recover from (NP-10). Only the four statement
	// kinds below are explainable anyway, so nothing legal is lost.
	if t := p.cur(); t.kind == tIdent && t.text == "explain" {
		return nil, p.unexpected("SELECT, INSERT, UPDATE, or DELETE")
	}
	st, err := p.statement()
	if err != nil {
		return nil, err
	}
	switch st.(type) {
	case *Select, *Insert, *Update, *Delete:
		return &Explain{Stmt: st}, nil
	}
	return nil, serr.New("EXPLAIN supports SELECT, INSERT, UPDATE, and DELETE")
}

// explainOptBool consumes an EXPLAIN option's optional boolean
// argument, defaulting to true (naming an option turns it on).
func (p *parser) explainOptBool() bool {
	t := p.cur()
	if t.kind == tIdent {
		switch t.text {
		case "true", "on", "yes":
			p.advance()
			return true
		case "false", "off", "no":
			p.advance()
			return false
		}
	}
	if t.kind == tNumber && (t.text == "0" || t.text == "1") {
		p.advance()
		return t.text == "1"
	}
	return true
}

// withStmt parses WITH name [(cols)] AS (query), ... SELECT ...;
// "with" is consumed. Entries land in p.ctes (dependency order — each
// may use the ones before it), and Parse attaches them to the SELECT.
// RECURSIVE is rejected: there is no iteration machinery behind it.
func (p *parser) withStmt() (Statement, error) {
	if p.acceptKw("recursive") {
		return nil, serr.New("WITH RECURSIVE is not supported")
	}
	for {
		name, err := p.ident("a WITH query name")
		if err != nil {
			return nil, err
		}
		var cols []string
		if p.cur().kind == tOp && p.cur().text == "(" {
			if cols, err = p.identList("an output column name"); err != nil {
				return nil, err
			}
		}
		if err := p.expectKw("as"); err != nil {
			return nil, err
		}
		if err := p.expectOp("("); err != nil {
			return nil, err
		}
		// The body is any query: SELECT, VALUES (N-071: WITH v(x) AS
		// (VALUES (1), (2)) was a syntax error) or a parenthesized one,
		// the same entry a derived table in FROM uses.
		sel, err := p.queryExpr()
		if err != nil {
			return nil, err
		}
		if err := p.expectOp(")"); err != nil {
			return nil, err
		}
		p.ctes = append(p.ctes, CTE{Name: name, Cols: cols, Sel: sel, InSub: p.subDepth > 0})
		if !p.acceptOp(",") {
			break
		}
	}
	if err := p.expectKw("select"); err != nil {
		return nil, err
	}
	return p.selectStmt()
}

// createView parses CREATE [OR REPLACE] VIEW name AS select; the
// leading keywords are consumed. The view stores the SELECT's source
// text, re-parsed at each use — so the body's derived-table synthetics
// are trimmed from p.ctes here (they re-hoist when the text is parsed
// again) rather than attached to this statement.
func (p *parser) createView(orReplace bool) (Statement, error) {
	name, err := p.tableName()
	if err != nil {
		return nil, err
	}
	if p.cur().kind == tOp && p.cur().text == "(" {
		return nil, serr.New("CREATE VIEW with a column list is not supported; alias the select items")
	}
	if err := p.expectKw("as"); err != nil {
		return nil, err
	}
	start := p.cur().pos
	preCTE := len(p.ctes)
	var body Statement
	switch {
	case p.acceptKw("with"):
		body, err = p.withStmt()
	case p.acceptKw("select"):
		body, err = p.selectStmt()
	default:
		return nil, p.unexpected("SELECT")
	}
	if err != nil {
		return nil, err
	}
	sel, ok := body.(*Select)
	if !ok {
		return nil, p.unexpected("SELECT")
	}
	cv := &CreateView{
		Name:      name,
		Query:     strings.TrimSpace(p.src[start:p.cur().pos]),
		OrReplace: orReplace,
	}
	// A body with a locking clause is checked here, as Postgres refuses
	// it at CREATE VIEW (N-162). Its WITH entries are still in p.ctes
	// (trimmed below), and are roots of their own since nothing attached
	// them to the body. The views the clause reaches are not checked:
	// Postgres accepts such a view, and refuses it when it is read, which
	// materializeView does from the reparsed body.
	if p.locks > 0 {
		body := p.ctes[preCTE:]
		roots := []*Select{sel}
		for i := range body {
			roots = append(roots, body[i].Sel)
		}
		if _, err := checkLocking(roots, cteIndex(body)); err != nil {
			return nil, err
		}
	}
	p.ctes = p.ctes[:preCTE]
	return cv, nil
}

// truncateStmt parses TRUNCATE [TABLE] name [, ...] [RESTART IDENTITY
// | CONTINUE IDENTITY] [RESTRICT]; "truncate" is consumed. CASCADE is
// rejected — there are no foreign-key cascades to follow, and
// accepting the keyword would promise them.
func (p *parser) truncateStmt() (Statement, error) {
	p.acceptKw("table")
	t := &Truncate{}
	for {
		name, err := p.tableName()
		if err != nil {
			return nil, err
		}
		t.Tables = append(t.Tables, name)
		if !p.acceptOp(",") {
			break
		}
	}
	switch {
	case p.acceptKw("restart"):
		if err := p.expectKw("identity"); err != nil {
			return nil, err
		}
		t.RestartIdentity = true
	case p.acceptKw("continue"): // the default, spelled out
		if err := p.expectKw("identity"); err != nil {
			return nil, err
		}
	}
	if p.acceptKw("cascade") {
		return nil, serr.New("TRUNCATE ... CASCADE is not supported")
	}
	p.acceptKw("restrict") // the default
	return t, nil
}

// showStmt parses SHOW name | SHOW ALL, plus the two multi-word
// parameters clients actually send: SHOW TIME ZONE and SHOW
// TRANSACTION ISOLATION LEVEL (JDBC probes the latter on connect).
func (p *parser) showStmt() (Statement, error) {
	switch {
	case p.acceptKw("all"):
		return &ShowVar{Name: "all"}, nil
	case p.acceptKw("time"):
		if err := p.expectKw("zone"); err != nil {
			return nil, err
		}
		return &ShowVar{Name: "timezone"}, nil
	case p.acceptKw("transaction"):
		if err := p.expectKw("isolation"); err != nil {
			return nil, err
		}
		if err := p.expectKw("level"); err != nil {
			return nil, err
		}
		return &ShowVar{Name: "transaction_isolation"}, nil
	}
	if p.cur().kind == tIdent && p.cur().text == "session" && p.tokAt(1).text == "authorization" {
		p.i += 2
		return &ShowVar{Name: "session_authorization"}, nil
	}
	name, err := p.paramName()
	if err != nil {
		return nil, err
	}
	return &ShowVar{Name: name}, nil
}

// txnModes parses BEGIN's transaction modes, in any order with
// optional commas: ISOLATION LEVEL ... (recorded — a Session opens a
// SERIALIZABLE block with read-set validation under concurrent
// writes; the weaker levels get the engine's default, which is at
// least as strong as any of them), READ ONLY / READ WRITE, and [NOT]
// DEFERRABLE (ignored; it only matters for concurrent serializable
// reads, which the engine gives for free).
func (p *parser) txnModes(tc *TxnControl) (Statement, error) {
	for {
		switch {
		case p.acceptKw("isolation"):
			if err := p.expectKw("level"); err != nil {
				return nil, err
			}
			lvl, err := p.isolationLevel()
			if err != nil {
				return nil, err
			}
			tc.Isolation = lvl
		case p.acceptKw("read"):
			switch {
			case p.acceptKw("only"):
				tc.ReadOnly = true
			case p.acceptKw("write"):
				tc.ReadOnly, tc.ReadWrite = false, true
			default:
				return nil, p.unexpected("ONLY or WRITE")
			}
		case p.acceptKw("not"):
			if err := p.expectKw("deferrable"); err != nil {
				return nil, err
			}
		case p.acceptKw("deferrable"):
		default:
			return tc, nil
		}
		p.acceptOp(",")
	}
}

// isolationLevel parses the level name after ISOLATION LEVEL,
// normalized to Postgres's lowercase spelling ("serializable",
// "repeatable read", ...). READ UNCOMMITTED normalizes to "read
// committed", as Postgres itself treats it.
func (p *parser) isolationLevel() (string, error) {
	switch {
	case p.acceptKw("serializable"):
		return "serializable", nil
	case p.acceptKw("repeatable"):
		if err := p.expectKw("read"); err != nil {
			return "", err
		}
		return "repeatable read", nil
	case p.acceptKw("read"):
		if !p.acceptKw("committed") && !p.acceptKw("uncommitted") {
			return "", p.unexpected("COMMITTED or UNCOMMITTED")
		}
		return "read committed", nil
	}
	return "", p.unexpected("an isolation level")
}

// txnEnd parses COMMIT/ROLLBACK's tail: [WORK | TRANSACTION]
// [AND [NO] CHAIN], or for ROLLBACK a TO [SAVEPOINT] name. AND CHAIN
// (immediately restarting a transaction with the same modes) is not
// supported.
func (p *parser) txnEnd(tc *TxnControl) (Statement, error) {
	if !p.acceptKw("work") {
		p.acceptKw("transaction")
	}
	if tc.Kind == TxnRollback && p.acceptKw("to") {
		p.acceptKw("savepoint")
		name, err := p.ident("a savepoint name")
		if err != nil {
			return nil, err
		}
		tc.Kind, tc.Name = TxnRollbackTo, name
		return tc, nil
	}
	if p.acceptKw("and") {
		no := p.acceptKw("no")
		if err := p.expectKw("chain"); err != nil {
			return nil, err
		}
		if !no {
			return nil, serr.New("AND CHAIN is not supported")
		}
	}
	return tc, nil
}

// --- DDL ---

func (p *parser) createTable() (Statement, error) {
	// CREATE TABLE [IF NOT EXISTS] name (...). The IF NOT EXISTS
	// clause is resolved by the executor (skip when the name is
	// taken), so the parse here only records the flag — same split
	// as createSequence's.
	ifNotExists := false
	if p.acceptKw("if") {
		if err := p.expectKw("not"); err != nil {
			return nil, err
		}
		if err := p.expectKw("exists"); err != nil {
			return nil, err
		}
		ifNotExists = true
	}
	name, err := p.tableName()
	if err != nil {
		return nil, err
	}
	if t := p.cur(); t.kind == tIdent && t.text == "as" {
		// CREATE TABLE t AS SELECT makes a table with no primary key,
		// which a bytdb table cannot be (deep-look D-54, Q5).
		return nil, serr.New("CREATE TABLE AS is not supported: a bytdb table needs a primary key",
			"hint", "CREATE TABLE "+name+" (...) with a PRIMARY KEY, then INSERT INTO "+name+" SELECT ...")
	}
	if err := p.expectOp("("); err != nil {
		return nil, err
	}
	ct := &CreateTable{Table: name, IfNotExists: ifNotExists}
	for {
		// A table-level constraint: [CONSTRAINT name] PRIMARY KEY (...)
		// or [CONSTRAINT name] CHECK (expr). Postgres has no stored name
		// for a bytdb primary key, so a name there is accepted and
		// dropped.
		cname := ""
		named := false
		if p.acceptKw("constraint") {
			if cname, err = p.ident("a constraint name"); err != nil {
				return nil, err
			}
			named = true
		}
		switch {
		case p.acceptKw("primary"):
			if err := p.expectKw("key"); err != nil {
				return nil, err
			}
			if ct.PK != nil {
				return nil, serr.New("multiple primary keys", "table", name)
			}
			if ct.PK, err = p.identList("a primary key column"); err != nil {
				return nil, err
			}
		case p.acceptKw("unique"):
			// [CONSTRAINT name] UNIQUE (a, b): a unique index over the
			// columns, listed as a constraint. The CONSTRAINT name is kept,
			// as Postgres keeps it, and becomes the index's name. GORM
			// writes CONSTRAINT "uni_t_c" UNIQUE ("c") and later drops
			// it by that name. Unnamed, it gets table_cols_key.
			cols, err := p.identList("a unique column")
			if err != nil {
				return nil, err
			}
			ct.Uniques = append(ct.Uniques, UniqueDef{Name: cname, Cols: cols})
		case p.acceptKw("foreign"):
			if err := p.expectKw("key"); err != nil {
				return nil, err
			}
			cols, err := p.identList("a foreign key column")
			if err != nil {
				return nil, err
			}
			if err := p.expectKw("references"); err != nil {
				return nil, err
			}
			fk, err := p.referencesClause(cols)
			if err != nil {
				return nil, err
			}
			fk.Name = cname
			ct.FKs = append(ct.FKs, fk)
		case p.acceptKw("check"):
			ex, text, err := p.checkExpr()
			if err != nil {
				return nil, err
			}
			ct.Checks = append(ct.Checks, CheckDef{Name: cname, Ex: ex, Text: text})
		case named:
			return nil, p.unexpected("PRIMARY KEY, UNIQUE, FOREIGN KEY, or CHECK after CONSTRAINT name")
		default:
			col, inlinePK, checks, err := p.colDef()
			if err != nil {
				return nil, err
			}
			if inlinePK {
				if ct.PK != nil {
					return nil, serr.New("multiple primary keys", "table", name)
				}
				ct.PK = []string{col.Name}
			}
			if col.Unique {
				ct.Uniques = append(ct.Uniques, UniqueDef{Cols: []string{col.Name}})
			}
			if col.Ref != nil {
				ct.FKs = append(ct.FKs, *col.Ref)
			}
			ct.Cols = append(ct.Cols, col)
			ct.Checks = append(ct.Checks, checks...)
		}
		if !p.acceptOp(",") {
			break
		}
	}
	if err := p.expectOp(")"); err != nil {
		return nil, err
	}
	return ct, nil
}

// colDef parses "name type" followed by column constraints: PRIMARY
// KEY, NOT NULL, NULL, GENERATED BY DEFAULT AS IDENTITY, and
// [CONSTRAINT name] CHECK (expr), in any order. SERIAL types make the
// column identity, as in Postgres. DEFAULT, UNIQUE, REFERENCES, and
// GENERATED ALWAYS are recognized and rejected with a clear error.
func (p *parser) colDef() (ColDef, bool, []CheckDef, error) {
	fail := func(err error) (ColDef, bool, []CheckDef, error) {
		return ColDef{}, false, nil, err
	}
	name, err := p.ident("a column name")
	if err != nil {
		return fail(err)
	}
	col := ColDef{Name: name}
	switch t := p.cur(); {
	case t.kind == tIdent && serialTypes[t.text] != 0:
		// SERIAL is Postgres sugar for an int identity column, NOT NULL
		// included, as wide as its name says (serial is integer).
		p.advance()
		col.Type, col.Identity, col.NotNull = bytdb.TInt, true, true
		col.IntBytes = serialTypes[t.text] % 8 // bigserial's 8 is bigint, stored as 0
	default:
		var mods typeMods
		if col.Type, mods, err = p.typeName(); err != nil {
			return fail(err)
		}
		col.MaxLen, col.Precision, col.Scale = mods.MaxLen, mods.Precision, mods.Scale
		col.IntervalTypmod = mods.IntervalTypmod
		col.IntBytes = mods.IntBytes
	}
	pk := false
	var checks []CheckDef
	for {
		cname := ""
		named := false
		if p.acceptKw("constraint") {
			if cname, err = p.ident("a constraint name"); err != nil {
				return fail(err)
			}
			named = true
		}
		switch {
		case p.acceptKw("primary"):
			if err := p.expectKw("key"); err != nil {
				return fail(err)
			}
			pk = true
		case p.acceptKw("not"):
			if err := p.expectKw("null"); err != nil {
				return fail(err)
			}
			col.NotNull = true
		case p.acceptKw("null"):
			if col.Identity {
				return fail(serr.New("conflicting NULL declaration for identity column", "column", name))
			}
			col.NotNull = false
		case p.acceptKw("check"):
			ex, text, err := p.checkExpr()
			if err != nil {
				return fail(err)
			}
			checks = append(checks, CheckDef{Name: cname, Col: name, Ex: ex, Text: text})
		case p.acceptKw("generated"):
			// GENERATED BY DEFAULT AS IDENTITY. ALWAYS is rejected: it
			// forbids explicit inserts, which we don't enforce — accepting
			// it would silently weaken the declared constraint.
			byDefault := false
			switch {
			case p.acceptKw("by"):
				if err := p.expectKw("default"); err != nil {
					return fail(err)
				}
				byDefault = true
			case p.acceptKw("always"):
			default:
				return fail(p.unexpected("BY DEFAULT or ALWAYS"))
			}
			if err := p.expectKw("as"); err != nil {
				return fail(err)
			}
			if err := p.expectKw("identity"); err != nil {
				return fail(err)
			}
			if !byDefault {
				return fail(serr.New(
					"GENERATED ALWAYS AS IDENTITY is not supported; use GENERATED BY DEFAULT AS IDENTITY",
					"column", name))
			}
			if col.Type != bytdb.TInt {
				return fail(serr.New("identity column must be an int column", "column", name))
			}
			if col.HasDefault {
				return fail(serr.New("conflicting DEFAULT for identity column", "column", name))
			}
			col.Identity, col.NotNull = true, true
		case p.acceptKw("default"):
			if col.Identity {
				return fail(serr.New("conflicting DEFAULT for identity column", "column", name))
			}
			v, err := p.defaultLiteral(name)
			if err != nil {
				return fail(err)
			}
			if v != nil { // DEFAULT NULL declares the absence of a default
				col.Default, col.HasDefault = v, true
			}
		case p.acceptKw("unique"):
			// Sugar for a single-column unique index (a CONSTRAINT name,
			// as with PRIMARY KEY, is accepted and dropped — the index
			// gets the conventional table_col_key name).
			col.Unique = true
		case p.acceptKw("references"):
			// A column-level foreign key; the CONSTRAINT name, if any,
			// names the constraint, as in Postgres.
			fk, err := p.referencesClause([]string{name})
			if err != nil {
				return fail(err)
			}
			fk.Name = cname
			col.Ref = &fk
		case named:
			return fail(p.unexpected("CHECK after CONSTRAINT name"))
		default:
			return col, pk, checks, nil
		}
	}
}

// referencesClause parses the tail of a foreign-key declaration after
// REFERENCES: the parent table, an optional referenced-column list
// (absent: the parent's primary key), and the MATCH / ON DELETE / ON
// UPDATE options. ON DELETE accepts NO ACTION, RESTRICT (both mean
// "refuse") and CASCADE; ON UPDATE accepts NO ACTION and RESTRICT
// only. SET NULL/DEFAULT and ON UPDATE CASCADE are rejected rather
// than silently weakened, and MATCH FULL/PARTIAL likewise (MATCH
// SIMPLE is the implemented default: any NULL child column satisfies
// the FK).
func (p *parser) referencesClause(cols []string) (FKDef, error) {
	table, err := p.tableName()
	if err != nil {
		return FKDef{}, err
	}
	fk := FKDef{Cols: cols, RefTable: table}
	if p.cur().kind == tOp && p.cur().text == "(" {
		if fk.RefCols, err = p.identList("a referenced column"); err != nil {
			return FKDef{}, err
		}
	}
	for {
		switch {
		case p.acceptKw("match"):
			if !p.acceptKw("simple") {
				return FKDef{}, serr.New("only MATCH SIMPLE foreign keys are supported")
			}
		case p.acceptKw("on"):
			action := "DELETE"
			if !p.acceptKw("delete") {
				if err := p.expectKw("update"); err != nil {
					return FKDef{}, err
				}
				action = "UPDATE"
			}
			switch {
			case p.acceptKw("no"):
				if err := p.expectKw("action"); err != nil {
					return FKDef{}, err
				}
			case p.acceptKw("restrict"):
			case p.acceptKw("cascade"):
				if action == "UPDATE" {
					return FKDef{}, serr.New("ON UPDATE CASCADE is not supported" +
						"; only NO ACTION/RESTRICT ON UPDATE foreign keys exist")
				}
				fk.OnDelete = bytdb.FKCascade
			case p.acceptKw("set"):
				return FKDef{}, serr.New("ON " + action + " SET NULL/DEFAULT is not supported")
			default:
				return FKDef{}, p.unexpected("NO ACTION, RESTRICT or CASCADE")
			}
		default:
			return fk, nil
		}
	}
}

// defaultLiteral parses a column DEFAULT: a constant, or one of the
// clock functions (now(), CURRENT_TIMESTAMP, CURRENT_DATE, ...),
// which parse to ExprDefault markers the insert path evaluates per
// statement. The clock functions are the only evaluated defaults —
// general expressions stay rejected, so a default is still either a
// stored constant or a marker, never an expression tree.
func (p *parser) defaultLiteral(col string) (any, error) {
	// A parenthesized default, DEFAULT (0), is the same constant.
	if p.acceptOp("(") {
		// Each paren level recurses, so it is charged against the same
		// maxParseDepth budget expressions use; without it DEFAULT
		// ((((... overflows the stack fatally (NP-10).
		if err := p.enter(); err != nil {
			return nil, err
		}
		v, err := p.defaultLiteral(col)
		p.leave()
		if err != nil {
			return nil, err
		}
		if err := p.expectOp(")"); err != nil {
			return nil, err
		}
		return v, p.defaultCasts(col)
	}
	if t := p.cur(); t.kind == tIdent {
		// All timestamp-valued spellings normalize to one marker, the
		// way Postgres normalizes CURRENT_TIMESTAMP to now(). The
		// keyword forms take no parens; the function forms require
		// them (a bare `now` is a column reference in Postgres too).
		switch t.text {
		case "now", "transaction_timestamp", "statement_timestamp", "clock_timestamp":
			p.advance()
			if err := p.expectOp("("); err != nil {
				return nil, err
			}
			if err := p.expectOp(")"); err != nil {
				return nil, err
			}
			return DefaultNow, nil
		case "current_timestamp", "localtimestamp":
			p.advance()
			return DefaultNow, nil
		case "current_date":
			p.advance()
			return DefaultCurrentDate, nil
		case "gen_random_uuid", "uuid_generate_v4":
			// pgcrypto's and uuid-ossp's random-uuid functions; both are
			// a version-4 uuid per row.
			p.advance()
			if err := p.expectOp("("); err != nil {
				return nil, err
			}
			if err := p.expectOp(")"); err != nil {
				return nil, err
			}
			return DefaultRandomUUID, nil
		case "current_time", "localtime":
			return nil, serr.New(
				"DEFAULT "+t.text+" is not supported: no time-of-day type exists"+
					"; use a timestamp column with DEFAULT now()", "column", col)
		}
	}
	if p.cur().kind == tParam {
		return nil, serr.New("placeholders are not allowed in DEFAULT", "column", col)
	}
	// INTERVAL '1 day' is a constant too; the text alone is kept, and
	// converted to the column's type (and its modifier) like any quoted
	// default. A qualifier on the literal is accepted and, as with the
	// :: annotations below, the column's own modifier is what applies.
	if t := p.cur(); t.kind == tIdent && t.text == "interval" {
		if e, ok, err := p.intervalLiteral(); err != nil {
			return nil, err
		} else if ok {
			return e.(*ExCast).E.(*ExLit).Val, p.defaultCasts(col)
		}
	}
	v, err := p.literal()
	if err != nil {
		return nil, serr.New("DEFAULT must be a constant", "column", col)
	}
	return v, p.defaultCasts(col)
}

// defaultCasts accepts the casts pg_dump and ORMs write on a DEFAULT's
// constant — 'active'::text, ”::character varying, '{}'::jsonb — as
// type annotations: the constant is then converted to the column's own
// type, exactly as an uncast one is, which is what the cast meant in
// the overwhelming case of it naming that type (deep-look D-54). A
// regclass or other catalog-lookup cast would make the default depend
// on the catalog, and is refused like any non-constant.
func (p *parser) defaultCasts(col string) error {
	for p.acceptOp("::") {
		typ, err := p.castType()
		if err != nil {
			return err
		}
		if strings.HasPrefix(typ, "reg") {
			return serr.New("DEFAULT must be a constant", "column", col, "cast", typ)
		}
	}
	return nil
}

// renderLit renders a constant as the SQL literal text a descriptor
// stores (DEFAULT values), the inverse of parseStoredLiteral.
func renderLit(v any) string {
	switch n := v.(type) {
	case int64:
		return strconv.FormatInt(n, 10)
	case float64:
		// NaN and the infinities have no literal: strconv's "NaN" and
		// "+Inf" lexed as an identifier and an operator, so a float
		// column with DEFAULT 'NaN' refused every INSERT that used the
		// default (found alongside N-051). Quoted, in Postgres's
		// spelling, the string coerces back into the float column.
		if math.IsNaN(n) || math.IsInf(n, 0) {
			return "'" + bytdb.FormatFloat(n) + "'"
		}
		return strconv.FormatFloat(n, 'g', -1, 64)
	case bytdb.Decimal:
		// Unquoted, so it reads back as a numeric literal, scale and all
		// (DEFAULT 0.00 stays 0.00). NaN and the infinities are not
		// literals (unquoted they would lex as identifiers), so they are
		// stored quoted: the string coerces back into the numeric column
		// as numeric_in reads it (N-051).
		if !n.IsFinite() {
			return "'" + n.String() + "'"
		}
		return n.String()
	case bool:
		return strconv.FormatBool(n)
	case string:
		return "'" + strings.ReplaceAll(n, "'", "''") + "'"
	case bytdb.JSONB:
		// The canonical text, quoted: it reads back as a string the
		// jsonb column coerces again (N-099).
		return "'" + strings.ReplaceAll(string(n), "'", "''") + "'"
	case bytdb.Interval:
		return "'" + n.String() + "'" // interval text has no quotes to double
	}
	return "null"
}

// parseStoredLiteral reads a descriptor-stored literal back to its
// value.
func parseStoredLiteral(src string) (any, error) {
	toks, err := lex(src)
	if err != nil {
		return nil, err
	}
	p := &parser{toks: toks, src: src}
	v, err := p.literal()
	if err != nil {
		return nil, err
	}
	if p.cur().kind != tEOF {
		return nil, serr.New("trailing tokens in stored literal", "text", src)
	}
	return v, nil
}

// checkExpr parses CHECK's "( expr )", returning both the parsed
// expression and its verbatim source text (what the table descriptor
// stores).
func (p *parser) checkExpr() (Expr, string, error) {
	if err := p.expectOp("("); err != nil {
		return nil, "", err
	}
	start := p.cur().pos
	ex, err := p.expression()
	if err != nil {
		return nil, "", err
	}
	end := p.cur().pos // the closing ")"
	if err := p.expectOp(")"); err != nil {
		return nil, "", err
	}
	return ex, strings.TrimSpace(p.src[start:end]), nil
}

// serialTypes are the Postgres serial pseudo-types: an int column
// that is identity and NOT NULL, mapped to the width in bytes of the
// integer type each stands for (N-072). Only valid in a column
// definition, so colDef handles them before typeName.
var serialTypes = map[string]int{
	"serial": 4, "bigserial": 8, "smallserial": 2,
	"serial2": 2, "serial4": 4, "serial8": 8,
}

// intTypeBytes is the width in bytes an integer type name declares
// (Column.IntBytes): 2 for smallint, 4 for integer, 0 for bigint, which
// is also every name that isn't an integer type.
func intTypeBytes(name string) int {
	switch name {
	case "smallint", "int2":
		return 2
	case "int", "integer", "int4":
		return 4
	}
	return 0
}

// typeName parses a column type, accepting common Postgres aliases,
// then an optional [] array suffix. Only text arrays exist (they ride
// on a string representation; see bytdb.TTextArray), so the suffix is
// legal on the text/varchar family alone and rejected elsewhere rather
// than parsing into a type the engine would refuse later.
//
// numeric / decimal / dec are handled here rather than in typeNameBase
// because their modifier is two numbers, carried in typeMods.
func (p *parser) typeName() (typ bytdb.ColType, mods typeMods, err error) {
	if t := p.cur(); t.kind == tIdent && t.text == "interval" {
		p.advance()
		tm, err := p.intervalMods()
		if err != nil {
			return "", typeMods{}, err
		}
		if p.cur().kind == tOp && p.cur().text == "[" {
			return "", typeMods{}, serr.New("only text[] arrays are supported", "type", "interval[]")
		}
		if tm != interval.NoTypmod {
			mods.IntervalTypmod = tm
		}
		return bytdb.TInterval, mods, nil
	}
	if t := p.cur(); t.kind == tIdent && numericTypeNames[t.text] {
		p.advance()
		prec, scale, err := p.numericMods()
		if err != nil {
			return "", typeMods{}, err
		}
		if p.cur().kind == tOp && p.cur().text == "[" {
			return "", typeMods{}, serr.New("only text[] arrays are supported", "type", "numeric[]")
		}
		return bytdb.TNumeric, typeMods{Precision: prec, Scale: scale}, nil
	}
	name := p.cur().text
	if typ, mods.MaxLen, err = p.typeNameBase(); err != nil {
		return "", typeMods{}, err
	}
	if typ == bytdb.TInt {
		mods.IntBytes = intTypeBytes(name) // the declared width (N-072)
	}
	if !p.acceptOp("[") {
		return typ, mods, nil
	}
	if err = p.expectOp("]"); err != nil {
		return "", typeMods{}, err
	}
	if typ != bytdb.TString {
		return "", typeMods{}, serr.New("only text[] arrays are supported",
			"type", string(typ)+"[]")
	}
	if mods.MaxLen != 0 {
		// A per-element length limit would need enforcement inside the
		// stored literal; refuse rather than silently drop the limit.
		return "", typeMods{}, serr.New("varchar(n)[] is not supported; use text[]")
	}
	return bytdb.TTextArray, typeMods{}, nil
}

// typeMods is a column type's modifiers: VARCHAR(n)'s length, or
// numeric(p, s)'s precision and scale (all zero: none), an interval's
// qualifier, or an integer type's width.
type typeMods struct {
	MaxLen           int
	Precision, Scale int32
	IntervalTypmod   int32 // 0: none (interval.NoTypmod is not stored)
	IntBytes         int   // 2 smallint, 4 integer, 0 bigint (bytdb.Column.IntBytes)
}

// intervalMods parses the modifiers that may follow INTERVAL (the word
// already consumed), returning the typmod (interval.NoTypmod when there
// are none). Postgres's grammar:
//
//	INTERVAL ( p )
//	INTERVAL YEAR | MONTH | DAY | HOUR | MINUTE | SECOND [( p )]
//	INTERVAL YEAR TO MONTH | DAY TO HOUR | DAY TO MINUTE | DAY TO SECOND [( p )]
//	INTERVAL HOUR TO MINUTE | HOUR TO SECOND [( p )] | MINUTE TO SECOND [( p )]
//
// A precision goes only with all fields or a range ending in SECOND.
func (p *parser) intervalMods() (int32, error) {
	prec := func() (int, error) {
		t := p.cur()
		if t.kind != tNumber {
			return 0, p.unexpected("an interval precision")
		}
		n, err := strconv.Atoi(t.text)
		if err != nil {
			return 0, serr.New("invalid INTERVAL type modifier", "got", t.text)
		}
		p.advance()
		return n, p.expectOp(")")
	}
	if p.acceptOp("(") {
		n, err := prec()
		if err != nil {
			return 0, err
		}
		return interval.Typmod("", n)
	}
	first := ""
	for _, w := range []string{"year", "month", "day", "hour", "minute", "second"} {
		if p.acceptKw(w) {
			first = w
			break
		}
	}
	if first == "" {
		return interval.NoTypmod, nil
	}
	q := first
	if p.acceptKw("to") {
		last := ""
		for _, w := range []string{"month", "hour", "minute", "second"} {
			if p.acceptKw(w) {
				last = w
				break
			}
		}
		if last == "" {
			return 0, p.unexpected("an interval field after TO")
		}
		q += " to " + last
	}
	n := -1
	if strings.HasSuffix(q, "second") && p.acceptOp("(") {
		var err error
		if n, err = prec(); err != nil {
			return 0, err
		}
	}
	tm, err := interval.Typmod(q, n)
	if err != nil {
		return 0, serr.New(err.Error())
	}
	return tm, nil
}

// bitCastType is the cast type string for bit(n) or varbit(n): "bit",
// "bit(4)", "varbit", "varbit(4)". castColType and castVal read it back
// (bitCastSpec).
func bitCastType(varying bool, n int) string {
	name := "bit"
	if varying {
		name = "varbit"
	}
	if n > 0 {
		return name + "(" + strconv.Itoa(n) + ")"
	}
	return name
}

// bitCastSpec reads a bit cast type string: varying, and n (bit's
// default 1, varbit's 0 for unlimited). ok is false for other types.
func bitCastSpec(typ string) (varying bool, n int, ok bool) {
	name, rest := typ, ""
	if i := strings.IndexByte(typ, '('); i >= 0 {
		name, rest = typ[:i], strings.TrimSuffix(typ[i+1:], ")")
	}
	switch name {
	case "bit":
	case "varbit":
		varying = true
	default:
		return false, 0, false
	}
	if rest != "" {
		v, err := strconv.Atoi(rest)
		if err != nil || v > bytdb.MaxBitLen {
			// The parser refuses such a length (bitLength); a type
			// string from elsewhere is not a bit cast at all.
			return false, 0, false
		}
		n = v
	} else if !varying {
		n = 1
	}
	return varying, n, true
}

// intervalCastType is the cast type string for an interval with typmod
// tm: "interval", "interval(3)", "interval day to second(3)" — the
// format_type spelling, which intervalCastTypmod reads back.
func intervalCastType(tm int32) string { return "interval" + interval.FormatTypmod(tm) }

// intervalCastTypmod reads a cast type string back to its interval
// typmod; ok is false when typ is not an interval type.
func intervalCastTypmod(typ string) (tm int32, ok bool) {
	rest, ok := strings.CutPrefix(typ, "interval")
	if !ok {
		return 0, false
	}
	if rest == "" {
		return interval.NoTypmod, true
	}
	if rest[0] != ' ' && rest[0] != '(' {
		return 0, false // "intervalx" is some other name
	}
	q, prec := strings.TrimSpace(rest), -1
	if i := strings.IndexByte(q, '('); i >= 0 {
		n, err := strconv.Atoi(strings.TrimSuffix(q[i+1:], ")"))
		if err != nil {
			return 0, false
		}
		q, prec = strings.TrimSpace(q[:i]), n
	}
	tm, err := interval.Typmod(q, prec)
	if err != nil {
		return 0, false
	}
	return tm, true
}

// numericTypeNames are the spellings of Postgres's numeric type.
var numericTypeNames = map[string]bool{"numeric": true, "decimal": true, "dec": true}

// numericMods parses numeric's optional "(p)" or "(p, s)" (the type
// name already consumed). Absent is (0, 0): unconstrained. (p) means
// scale 0. The scale may be negative (Postgres 15+); the ranges are
// the engine's to check (bytdb.Column), so the error comes out the same
// for CREATE TABLE and the Go API.
func (p *parser) numericMods() (prec, scale int32, err error) {
	if !p.acceptOp("(") {
		return 0, 0, nil
	}
	num := func(what string) (int32, error) {
		neg := p.acceptOp("-")
		t := p.cur()
		if t.kind != tNumber {
			return 0, p.unexpected(what)
		}
		n, err := strconv.ParseInt(t.text, 10, 32)
		if err != nil {
			return 0, serr.New("invalid NUMERIC type modifier", "got", t.text)
		}
		p.advance()
		if neg {
			n = -n
		}
		return int32(n), nil
	}
	if prec, err = num("a precision"); err != nil {
		return 0, 0, err
	}
	if err := checkNumericTypmod(prec, 0); err != nil {
		// Postgres refuses numeric(0) at parse; the engine would read a
		// zero precision as "unconstrained", so it must not get through.
		return 0, 0, err
	}
	if p.acceptOp(",") {
		if scale, err = num("a scale"); err != nil {
			return 0, 0, err
		}
		if err := checkNumericTypmod(prec, scale); err != nil {
			return 0, 0, err
		}
	}
	return prec, scale, p.expectOp(")")
}

// typeNameBase parses the scalar type name itself. maxLen is a
// VARCHAR(n) limit (0: none), enforced on writes; it was formerly
// parsed and dropped, which silently accepted schemas whose declared
// limits meant nothing.
func (p *parser) typeNameBase() (typ bytdb.ColType, maxLen int, err error) {
	t := p.cur()
	if t.kind != tIdent {
		return "", 0, p.unexpected("a column type")
	}
	p.advance()
	switch t.text {
	case "int", "integer", "bigint", "int8", "int4", "int2", "smallint":
		return bytdb.TInt, 0, nil
	case "float", "float4", "float8", "real":
		return bytdb.TFloat, 0, nil
	case "double":
		p.acceptKw("precision")
		return bytdb.TFloat, 0, nil
	case "text", "string":
		return bytdb.TString, 0, nil
	case "character":
		// CHARACTER VARYING(n) is varchar; blank-padded CHAR(n) is not
		// supported (padding on read would need its own type).
		if !p.acceptKw("varying") {
			return "", 0, serr.New("char(n) is not supported; use varchar(n) or text",
				"pos", fmt.Sprint(t.pos))
		}
		fallthrough
	case "varchar":
		if maxLen, err = p.typeLength(); err != nil {
			return "", 0, err
		}
		return bytdb.TString, maxLen, nil
	case "char":
		return "", 0, serr.New("char(n) is not supported; use varchar(n) or text",
			"pos", fmt.Sprint(t.pos))
	case "bool", "boolean":
		return bytdb.TBool, 0, nil
	case "bytea", "bytes":
		return bytdb.TBytes, 0, nil
	case "timestamp", "timestamptz":
		// An optional (p) precision parses and is ignored — storage is
		// always microseconds, Postgres's own maximum precision.
		if p.acceptOp("(") {
			if p.cur().kind != tNumber {
				return "", 0, p.unexpected("a precision")
			}
			p.advance()
			if err := p.expectOp(")"); err != nil {
				return "", 0, err
			}
		}
		// TIMESTAMP [WITH | WITHOUT TIME ZONE] (N-124): timestamptz and
		// timestamp with time zone are TTimestamp, an instant; timestamp
		// and timestamp without time zone are TTimestampNTZ, a wall
		// clock, as in Postgres. Until N-124 both folded to TTimestamp,
		// so a column created then is timestamptz whatever it said.
		withTZ := t.text == "timestamptz"
		with := p.acceptKw("with")
		if with || p.acceptKw("without") {
			if err := p.expectKw("time"); err != nil {
				return "", 0, err
			}
			if err := p.expectKw("zone"); err != nil {
				return "", 0, err
			}
			// The suffix decides for timestamp. timestamptz takes it as
			// before, without effect (Postgres refuses the spelling).
			withTZ = withTZ || with
		}
		if withTZ {
			return bytdb.TTimestamp, 0, nil
		}
		return bytdb.TTimestampNTZ, 0, nil
	case "date":
		return bytdb.TDate, 0, nil
	case "uuid":
		return bytdb.TUUID, 0, nil
	case "money":
		return bytdb.TMoney, 0, nil
	case "bit":
		// bit(n), a bare bit being bit(1); BIT VARYING(n) is varbit.
		typ, def := bytdb.TBit, 1
		if p.acceptKw("varying") {
			typ, def = bytdb.TVarBit, 0
		}
		n, err := p.bitLength()
		if err != nil {
			return "", 0, err
		}
		if n == 0 {
			n = def
		}
		return typ, n, nil
	case "varbit":
		n, err := p.bitLength()
		if err != nil {
			return "", 0, err
		}
		return bytdb.TVarBit, n, nil
	case "citext":
		// The citext extension's type. CREATE EXTENSION is accepted and
		// ignored, so the type is simply always there.
		return bytdb.TCIText, 0, nil
	case "json", "jsonb":
		// Both names land on TJSONB, with jsonb semantics: documents
		// canonicalize on write (key order and whitespace vanish).
		// Postgres's json type preserves the source text verbatim —
		// a distinction not worth a second type here, and jsonb is
		// what schemas mean when they reach for either.
		return bytdb.TJSONB, 0, nil
	case "time":
		return "", 0, serr.New("the time-of-day type is not supported; use timestamp",
			"pos", fmt.Sprint(t.pos))
	}
	return "", 0, serr.New("unknown column type", "type", t.text, "pos", fmt.Sprint(t.pos))
}

// bitLength parses bit's and varbit's optional "(n)", n at least 1 as
// Postgres requires; absent reads as 0.
func (p *parser) bitLength() (int, error) {
	if !p.acceptOp("(") {
		return 0, nil
	}
	t := p.cur()
	if t.kind != tNumber {
		return 0, p.unexpected("a length")
	}
	n, err := strconv.Atoi(t.text)
	if err != nil || n < 1 {
		return 0, serr.New("length for type bit must be at least 1", "got", t.text)
	}
	if err := bytdb.CheckBitLen(n, "bit"); err != nil {
		return 0, err
	}
	p.advance()
	return n, p.expectOp(")")
}

// typeLength parses an optional "(n)" type modifier; n must be a
// positive integer (varchar(0) admits nothing, as Postgres also
// rejects). Absent modifier reads as 0: unbounded.
func (p *parser) typeLength() (int, error) {
	if !p.acceptOp("(") {
		return 0, nil
	}
	t := p.cur()
	if t.kind != tNumber {
		return 0, p.unexpected("a length")
	}
	n, err := strconv.Atoi(t.text)
	if err != nil || n < 1 {
		return 0, serr.New("length for type varchar must be at least 1", "got", t.text)
	}
	p.advance()
	if err := p.expectOp(")"); err != nil {
		return 0, err
	}
	return n, nil
}

// identList parses "( ident [, ident]* )".
func (p *parser) identList(what string) ([]string, error) {
	if err := p.expectOp("("); err != nil {
		return nil, err
	}
	var out []string
	for {
		name, err := p.ident(what)
		if err != nil {
			return nil, err
		}
		out = append(out, name)
		if !p.acceptOp(",") {
			break
		}
	}
	if err := p.expectOp(")"); err != nil {
		return nil, err
	}
	return out, nil
}

func (p *parser) createIndex(unique bool) (Statement, error) {
	// CONCURRENTLY asks Postgres not to block writers while it builds.
	// bytdb builds an index in one transaction either way, so the word
	// is accepted and changes nothing (deep-look D-54).
	p.acceptKw("concurrently")
	// IF NOT EXISTS is resolved by the executor (skip when the name is
	// taken on the target table); the parse only records the flag —
	// same split as createTable's.
	ifNotExists := false
	if p.acceptKw("if") {
		if err := p.expectKw("not"); err != nil {
			return nil, err
		}
		if err := p.expectKw("exists"); err != nil {
			return nil, err
		}
		ifNotExists = true
	}
	// The name is optional (CREATE INDEX ON t (c)); the executor then
	// derives one as Postgres does. ON never names an index, so seeing
	// it first means the name was left out.
	name := ""
	if t := p.cur(); !(t.kind == tIdent && t.text == "on") {
		var err error
		if name, err = p.ident("an index name"); err != nil {
			return nil, err
		}
	} else if ifNotExists {
		return nil, serr.New("IF NOT EXISTS requires that you name the index")
	}
	if err := p.expectKw("on"); err != nil {
		return nil, err
	}
	p.acceptKw("only") // no inheritance in bytdb: every table is ONLY itself
	table, err := p.tableName()
	if err != nil {
		return nil, err
	}
	ci := &CreateIndex{Name: name, Table: table, Unique: unique, IfNotExists: ifNotExists}
	if p.acceptKw("using") {
		// Every bytdb index is an ordered tree, which is what btree asks
		// for; the other access methods index differently (hash has no
		// order, gin/gist index inside values) and are refused rather
		// than silently built as something else.
		method, err := p.ident("an index access method")
		if err != nil {
			return nil, err
		}
		if method != "btree" {
			return nil, serr.New(`access method "`+method+`" is not supported; bytdb indexes are btree`,
				"index", name)
		}
	}
	if err := p.expectOp("("); err != nil {
		return nil, err
	}
	anyDesc := false
	for {
		col, err := p.ident("an indexed column")
		if err != nil {
			return nil, err
		}
		desc := false
		if p.acceptKw("desc") {
			desc = true
		} else {
			p.acceptKw("asc")
		}
		if p.acceptKw("nulls") {
			return nil, serr.New("NULLS FIRST/LAST is not supported",
				"hint", "ascending columns put NULLs first, descending columns last")
		}
		ci.Cols = append(ci.Cols, col)
		ci.Desc = append(ci.Desc, desc)
		anyDesc = anyDesc || desc
		if !p.acceptOp(",") {
			break
		}
	}
	if err := p.expectOp(")"); err != nil {
		return nil, err
	}
	if !anyDesc {
		ci.Desc = nil
	}
	return ci, nil
}

func (p *parser) dropIndex() (Statement, error) {
	ifExists := false
	if p.acceptKw("if") {
		if err := p.expectKw("exists"); err != nil {
			return nil, err
		}
		ifExists = true
	}
	name, err := p.indexName()
	if err != nil {
		return nil, err
	}
	di := &DropIndex{Name: name, IfExists: ifExists}
	if p.acceptKw("on") {
		if di.Table, err = p.tableName(); err != nil {
			return nil, err
		}
	}
	di.Cascade = p.dropBehavior()
	return di, nil
}

// alterIndex parses the rest of ALTER INDEX; "alter index" is
// consumed. Only RENAME TO is supported. It is the form ORMs emit (GORM's
// Migrator.RenameIndex), and the other forms (SET TABLESPACE, storage
// parameters, ATTACH PARTITION, column statistics) tune physical storage
// bytdb doesn't have.
//
//	ALTER INDEX [IF EXISTS] name [ON t] RENAME TO new_name
func (p *parser) alterIndex() (Statement, error) {
	ri := &RenameIndex{}
	if p.acceptKw("if") {
		if err := p.expectKw("exists"); err != nil {
			return nil, err
		}
		ri.IfExists = true
	}
	var err error
	if ri.Name, err = p.indexName(); err != nil {
		return nil, err
	}
	if p.acceptKw("on") {
		if ri.Table, err = p.tableName(); err != nil {
			return nil, err
		}
	}
	if !p.acceptKw("rename") {
		return nil, p.unexpected("RENAME TO (the only ALTER INDEX form bytdb supports)")
	}
	if err := p.expectKw("to"); err != nil {
		return nil, err
	}
	// The new name is never schema-qualified, in Postgres too: an index
	// always stays in its table's schema.
	if ri.To, err = p.ident("the new index name"); err != nil {
		return nil, err
	}
	return ri, nil
}

// indexName parses an index name, optionally qualified by the public
// schema ("public"."idx", which GORM and pg_dump both write). Indexes
// live with their tables, so no other schema can hold one.
func (p *parser) indexName() (string, error) {
	first, err := p.ident("an index name")
	if err != nil {
		return "", err
	}
	if !p.acceptOp(".") {
		return first, nil
	}
	name, err := p.ident("an index name")
	if err != nil {
		return "", err
	}
	if first != "public" {
		return "", serr.New("no such schema", "schema", first)
	}
	return name, nil
}

// dropBehavior accepts a DROP's trailing CASCADE or RESTRICT and
// reports whether it was CASCADE. RESTRICT is the default, as in
// Postgres. Either way a drop takes the target's own parts with it
// (indexes and CHECKs over a dropped column, a dropped table's
// constraints). RESTRICT refuses the drop when a separate object depends
// on the target: another table's foreign key, or a view. CASCADE drops
// those too, with a "drop cascades to ..." notice each (N-056, which
// replaced deep-look D-54's RESTRICT-only rule; the engine side is
// drop.go).
func (p *parser) dropBehavior() bool {
	if p.acceptKw("cascade") {
		return true
	}
	p.acceptKw("restrict")
	return false
}

// ignoreRest consumes the rest of the statement — up to its ';' or the
// end of input — for a statement bytdb accepts without acting on it.
func (p *parser) ignoreRest(tag string) Statement {
	for t := p.cur(); t.kind != tEOF && !(t.kind == tOp && t.text == ";"); t = p.cur() {
		p.advance()
	}
	return &Ignored{Tag: tag}
}

func (p *parser) alterTable() (Statement, error) {
	if err := p.expectKw("table"); err != nil {
		return nil, err
	}
	// IF EXISTS skips the whole statement for a missing table (the
	// executor decides); ONLY is accepted because bytdb has no table
	// inheritance — pg_dump writes ALTER TABLE ONLY for constraints
	// (deep-look D-54).
	ifExists := false
	if t, nx := p.cur(), p.tokAt(1); t.kind == tIdent && t.text == "if" && nx.kind == tIdent && nx.text == "exists" {
		p.advance()
		p.advance()
		ifExists = true
	}
	p.acceptKw("only")
	table, err := p.tableName()
	if err != nil {
		return nil, err
	}
	st, err := p.alterTableAction(table)
	if err != nil || !ifExists {
		return st, err
	}
	return &AlterIfExists{Table: table, Stmt: st}, nil
}

// alterTableAction parses the action of ALTER TABLE t.
func (p *parser) alterTableAction(table string) (Statement, error) {
	var err error
	switch {
	case p.acceptKw("add"):
		// A table constraint: [CONSTRAINT name] CHECK (expr). Other
		// constraint kinds are recognized and rejected with a pointer
		// to what bytdb offers instead.
		cname := ""
		named := false
		if p.acceptKw("constraint") {
			if cname, err = p.ident("a constraint name"); err != nil {
				return nil, err
			}
			named = true
		}
		switch {
		case p.acceptKw("check"):
			ex, text, err := p.checkExpr()
			if err != nil {
				return nil, err
			}
			p.notValid()
			return &AddConstraint{Table: table, Check: CheckDef{Name: cname, Ex: ex, Text: text}}, nil
		case p.acceptKw("primary"):
			// Every bytdb table has a primary key from birth, so a lone
			// ADD PRIMARY KEY is always a second one — Postgres's error
			// for that case. Replacing the key is the two-action form
			// handled under DROP CONSTRAINT below.
			return nil, serr.New(`multiple primary keys for table "`+table+`" are not allowed`,
				"hint", "replace the key with ALTER TABLE "+table+" DROP CONSTRAINT "+
					bytdb.PKConstraintName(table)+", ADD PRIMARY KEY (...)")
		case p.acceptKw("unique"):
			// ADD [CONSTRAINT name] UNIQUE (cols). GORM's
			// Migrator.CreateConstraint emits it when a field gains a
			// `unique` tag. Postgres's UNIQUE USING INDEX and NULLS [NOT]
			// DISTINCT forms are not accepted.
			cols, err := p.identList("a unique column")
			if err != nil {
				return nil, err
			}
			return &AddUnique{Table: table, Unique: UniqueDef{Name: cname, Cols: cols}}, nil
		case p.acceptKw("foreign"):
			if err := p.expectKw("key"); err != nil {
				return nil, err
			}
			cols, err := p.identList("a foreign key column")
			if err != nil {
				return nil, err
			}
			if err := p.expectKw("references"); err != nil {
				return nil, err
			}
			fk, err := p.referencesClause(cols)
			if err != nil {
				return nil, err
			}
			p.notValid()
			fk.Name = cname
			return &AddFK{Table: table, FK: fk}, nil
		case named:
			return nil, p.unexpected("CHECK after CONSTRAINT name")
		}
		p.acceptKw("column")
		// ADD [COLUMN] IF NOT EXISTS c type. Two tokens of lookahead
		// ("if" then "not") keep a column literally named "if" legal
		// — ADD COLUMN if int still parses as a plain add — since a
		// real column definition can never continue with NOT where
		// the type belongs. The check itself is the executor's, same
		// split as CREATE TABLE IF NOT EXISTS.
		ifNotExists := false
		if t, nx := p.cur(), p.tokAt(1); t.kind == tIdent && t.text == "if" &&
			nx.kind == tIdent && nx.text == "not" {
			p.advance()
			p.advance()
			if err := p.expectKw("exists"); err != nil {
				return nil, err
			}
			ifNotExists = true
		}
		col, pk, checks, err := p.colDef()
		if err != nil {
			return nil, err
		}
		if pk {
			return nil, serr.New("cannot add a primary key column", "table", table, "column", col.Name)
		}
		if len(checks) > 0 {
			return nil, serr.New("ADD COLUMN with a CHECK constraint is not supported",
				"table", table, "column", col.Name)
		}
		return &AddColumn{Table: table, Col: col, IfNotExists: ifNotExists}, nil
	case p.acceptKw("alter"):
		// ALTER [COLUMN] c SET DEFAULT expr | DROP DEFAULT. The other
		// Postgres column alterations (SET/DROP NOT NULL, TYPE, and the
		// storage/statistics knobs) are rejected by name below rather
		// than as a bare parse error, so the message says what bytdb
		// does support. RESTART [[WITH] n] sets an identity column's
		// counter; of Postgres's identity options it is the only one,
		// because bytdb identities have no other settings to change.
		p.acceptKw("column")
		col, err := p.ident("a column name")
		if err != nil {
			return nil, err
		}
		switch {
		case p.acceptKw("type"):
			return p.alterColumnType(table, col)
		case p.acceptKw("restart"):
			// RESTART [[WITH] n], parsed as ALTER SEQUENCE's RESTART
			// is (seqOptions): WITH is optional before the number, and
			// a bare RESTART restarts at the start value. The range
			// check is the engine's (Txn.RestartIdentity).
			st := &AlterColumnRestart{Table: table, Col: col}
			if p.acceptKw("with") || p.cur().kind == tNumber ||
				(p.cur().kind == tOp && p.cur().text == "-") {
				n, err := p.signedInt("RESTART")
				if err != nil {
					return nil, err
				}
				st.With = &n
			}
			return st, nil
		case p.acceptKw("set"):
			switch {
			case p.acceptKw("data"):
				// SET DATA TYPE is the SQL-standard spelling of TYPE.
				if err := p.expectKw("type"); err != nil {
					return nil, err
				}
				return p.alterColumnType(table, col)
			case p.acceptKw("storage"), p.acceptKw("compression"):
				// Physical-storage knobs for Postgres's TOAST. bytdb keeps
				// every value inline in its row, so there is nothing to
				// configure; pg_dump emits these for non-default columns,
				// so they parse and execute as no-ops, like OWNER TO.
				what, err := p.ident("a storage mode")
				if err != nil {
					return nil, err
				}
				return &AlterColumnNoop{Table: table, Col: col, What: "SET STORAGE " + what}, nil
			case p.acceptKw("statistics"):
				// Planner sampling target; bytdb collects no statistics.
				// SET STATISTICS -1 restores the default target.
				n := ""
				if p.acceptOp("-") {
					n = "-"
				}
				if p.cur().kind != tNumber {
					return nil, p.unexpected("a statistics target")
				}
				n += p.cur().text
				p.advance()
				return &AlterColumnNoop{Table: table, Col: col, What: "SET STATISTICS " + n}, nil
			case p.acceptKw("default"):
				v, err := p.defaultLiteral(col)
				if err != nil {
					return nil, err
				}
				// SET DEFAULT NULL declares what a defaultless column
				// already does — the same normalization colDef applies.
				return &AlterColumnDefault{Table: table, Col: col, Default: v, Drop: v == nil}, nil
			case p.acceptKw("not"):
				if err := p.expectKw("null"); err != nil {
					return nil, err
				}
				return &AlterColumnNotNull{Table: table, Col: col, NotNull: true}, nil
			}
			return nil, serr.New("only SET DEFAULT, SET NOT NULL, SET DATA TYPE, SET STORAGE, "+
				"and SET STATISTICS are supported by ALTER COLUMN",
				"table", table, "column", col)
		case p.acceptKw("drop"):
			switch {
			case p.acceptKw("default"):
				return &AlterColumnDefault{Table: table, Col: col, Drop: true}, nil
			case p.acceptKw("not"):
				if err := p.expectKw("null"); err != nil {
					return nil, err
				}
				return &AlterColumnNotNull{Table: table, Col: col}, nil
			}
			return nil, serr.New("only DROP DEFAULT and DROP NOT NULL are supported by ALTER COLUMN",
				"table", table, "column", col)
		}
		return nil, p.unexpected("TYPE, RESTART, or SET or DROP of DEFAULT or NOT NULL")
	case p.acceptKw("rename"):
		// RENAME TO t | RENAME [COLUMN] c TO d.
		if p.acceptKw("to") {
			to, err := p.tableName()
			if err != nil {
				return nil, err
			}
			return &RenameTable{Table: table, To: to}, nil
		}
		p.acceptKw("column")
		col, err := p.ident("a column name")
		if err != nil {
			return nil, err
		}
		if err := p.expectKw("to"); err != nil {
			return nil, err
		}
		to, err := p.ident("the new column name")
		if err != nil {
			return nil, err
		}
		return &RenameColumn{Table: table, Col: col, To: to}, nil
	case p.acceptKw("drop"):
		if p.acceptKw("constraint") {
			dc := &DropConstraint{Table: table}
			if p.acceptKw("if") {
				if err := p.expectKw("exists"); err != nil {
					return nil, err
				}
				dc.IfExists = true
			}
			if dc.Name, err = p.ident("a constraint name"); err != nil {
				return nil, err
			}
			if p.acceptOp(",") {
				// Multi-action ALTER TABLE is supported for one pairing
				// only: DROP CONSTRAINT <pkey>, ADD [CONSTRAINT n] PRIMARY
				// KEY (cols) — Postgres's way to replace a primary key,
				// which bytdb (where a table cannot exist keyless) must
				// run as one atomic re-key.
				return p.replacePrimaryKey(table, dc)
			}
			dc.Cascade = p.dropBehavior()
			return dc, nil
		}
		p.acceptKw("column")
		// DROP [COLUMN] IF EXISTS c — two-token lookahead, as for ADD
		// COLUMN IF NOT EXISTS, keeps a column named "if" droppable.
		dc := &DropColumn{Table: table}
		if t, nx := p.cur(), p.tokAt(1); t.kind == tIdent && t.text == "if" && nx.kind == tIdent && nx.text == "exists" {
			p.advance()
			p.advance()
			dc.IfExists = true
		}
		if dc.Col, err = p.ident("a column name"); err != nil {
			return nil, err
		}
		dc.Cascade = p.dropBehavior()
		return dc, nil
	case p.acceptKw("owner"):
		// OWNER TO role — accepted for pg_dump/migration compatibility
		// and executed as a no-op (bytdb has no roles). The role is any
		// identifier, which also covers Postgres's CURRENT_USER /
		// SESSION_USER pseudo-roles since those lex as plain idents.
		if err := p.expectKw("to"); err != nil {
			return nil, err
		}
		owner, err := p.ident("a role name")
		if err != nil {
			return nil, err
		}
		return &AlterOwner{Table: table, Owner: owner}, nil
	}
	return nil, p.unexpected("ADD, ALTER, DROP, RENAME, or OWNER")
}

// alterColumnType parses the tail of ALTER [COLUMN] c [SET DATA] TYPE:
// the new type, then an optional USING expression computing each
// row's new value. COLLATE is not accepted — bytdb has one collation.
func (p *parser) alterColumnType(table, col string) (Statement, error) {
	typ, mods, err := p.typeName()
	if err != nil {
		return nil, err
	}
	st := &AlterColumnType{Table: table, Col: col, Type: typ, MaxLen: mods.MaxLen,
		Precision: mods.Precision, Scale: mods.Scale, IntervalTypmod: mods.IntervalTypmod,
		IntBytes: mods.IntBytes}
	if p.acceptKw("using") {
		start := p.cur().pos
		if st.Using, err = p.expression(); err != nil {
			return nil, err
		}
		st.UsingText = strings.TrimSpace(p.src[start:p.cur().pos])
	}
	return st, nil
}

// notValid accepts a constraint's trailing NOT VALID, with which
// Postgres skips checking the rows already in the table. bytdb checks
// them anyway: a constraint it records is one every row satisfies, and
// a NOT VALID constraint pg_dump emits is a valid one being restored in
// two steps (deep-look D-54).
func (p *parser) notValid() {
	if t, nx := p.cur(), p.tokAt(1); t.kind == tIdent && t.text == "not" && nx.kind == tIdent && nx.text == "valid" {
		p.advance()
		p.advance()
	}
}

// replacePrimaryKey parses the second action of
// DROP CONSTRAINT name, ADD [CONSTRAINT n] PRIMARY KEY (cols). The
// dropped name is checked at execution against the table's primary-key
// constraint name, since the parser does not know the table.
func (p *parser) replacePrimaryKey(table string, dc *DropConstraint) (Statement, error) {
	if dc.IfExists {
		// IF EXISTS would make the pair "add a second key" when the drop
		// skips — not a state a bytdb table can reach.
		return nil, serr.New("DROP CONSTRAINT IF EXISTS cannot be combined with ADD PRIMARY KEY",
			"table", table)
	}
	if err := p.expectKw("add"); err != nil {
		return nil, err
	}
	if p.acceptKw("constraint") {
		// The key's name is not stored: bytdb always reports <table>_pkey.
		if _, err := p.ident("a constraint name"); err != nil {
			return nil, err
		}
	}
	if err := p.expectKw("primary"); err != nil {
		return nil, err
	}
	if err := p.expectKw("key"); err != nil {
		return nil, err
	}
	cols, err := p.identList("a primary key column")
	if err != nil {
		return nil, err
	}
	return &ReplacePrimaryKey{Table: table, Dropped: dc.Name, Cols: cols}, nil
}

// --- DML ---

func (p *parser) insert() (Statement, error) {
	if err := p.expectKw("into"); err != nil {
		return nil, err
	}
	table, err := p.tableName()
	if err != nil {
		return nil, err
	}
	ins := &Insert{Table: table}
	// The alias needs its AS, unlike UPDATE's and DELETE's (targetAlias):
	// Postgres's grammar has no bare form here, because a word after the
	// table can start the rest of the statement (INSERT INTO t values).
	if p.acceptKw("as") {
		if ins.Alias, err = p.ident("an alias"); err != nil {
			return nil, err
		}
	}
	// INSERT INTO t (SELECT ...) — a parenthesized query, not a column list.
	queryNext := func() bool {
		t := p.cur()
		return (t.kind == tIdent && t.text == "select") ||
			(t.kind == tOp && t.text == "(" && p.tokAt(1).kind == tIdent &&
				(p.tokAt(1).text == "select" || p.tokAt(1).text == "values"))
	}
	if p.cur().kind == tOp && p.cur().text == "(" && !queryNext() {
		if ins.Cols, err = p.identList("a column name"); err != nil {
			return nil, err
		}
		seen := map[string]bool{}
		for _, c := range ins.Cols {
			if seen[c] {
				return nil, serr.New("duplicate column in INSERT", "column", c)
			}
			seen[c] = true
		}
	}
	if queryNext() {
		if ins.Query, err = p.queryExpr(); err != nil {
			return nil, err
		}
	} else if p.acceptKw("default") {
		// INSERT INTO t DEFAULT VALUES: one row, every column its
		// default (NULL without one) — modeled as an empty column list
		// with an empty row, which the executor already fills.
		if err := p.expectKw("values"); err != nil {
			return nil, err
		}
		ins.Cols, ins.Rows = []string{}, [][]any{{}}
	} else {
		if err := p.expectKw("values"); err != nil {
			return nil, err
		}
		for {
			if err := p.expectOp("("); err != nil {
				return nil, err
			}
			var row []any
			for {
				// DEFAULT as a value slots the column's default in at
				// execution (NULL without one), as in Postgres. It must be
				// checked before the expression grammar, which would read
				// the keyword as a column reference.
				if t := p.cur(); t.kind == tIdent && t.text == "default" {
					p.advance()
					row = append(row, defaultMarker{})
				} else {
					v, err := p.insertValue()
					if err != nil {
						return nil, err
					}
					row = append(row, v)
				}
				if !p.acceptOp(",") {
					break
				}
			}
			if err := p.expectOp(")"); err != nil {
				return nil, err
			}
			ins.Rows = append(ins.Rows, row)
			if !p.acceptOp(",") {
				break
			}
		}
	}
	if ins.Conflict, err = p.onConflictClause(targetName(table, ins.Alias)); err != nil {
		return nil, err
	}
	if err := p.returningClause(&ins.Returning); err != nil {
		return nil, err
	}
	return ins, nil
}

// insertValue parses one VALUES entry through the expression grammar.
// A bare literal (or $n placeholder) unwraps to its parsed value —
// the historical representation, which the binding, describe, and
// engine-coercion paths key off — while anything richer stays an Expr
// for per-row evaluation. Aggregates and windows have no row set to
// compute over in VALUES; Postgres rejects them here too.
func (p *parser) insertValue() (any, error) {
	ex, err := p.expression()
	if err != nil {
		return nil, err
	}
	if findAgg(ex) != AggNone {
		return nil, serr.New("aggregate functions are not allowed in VALUES")
	}
	if hasWindowExpr(ex) {
		return nil, serr.New("window functions are not allowed in VALUES")
	}
	if exprHasSRF(ex) {
		return nil, errSRFNotAllowed("VALUES") // Postgres's refusal (N-077)
	}
	if lit, ok := ex.(*ExLit); ok {
		return lit.Val, nil
	}
	return ex, nil
}

// onConflictClause parses an optional ON CONFLICT [(col, ...)]
// DO NOTHING | DO UPDATE SET ... [WHERE cond]; nil when absent.
// Unqualified column references in the DO UPDATE assignments and
// WHERE are qualified with target here, at parse time: at execution they
// resolve against a two-table scope (conflictScope: the table plus the
// excluded pseudo-table, both the same descriptor), where a bare name
// would otherwise be ambiguous. target is the name that scope has the
// table under, so the alias when the INSERT gives one (targetName).
//
// That is a bytdb extension, kept on purpose (N-185): in SET n = n + 1
// the row being updated is the only sensible reading, but Postgres does
// refuse the name (42702). Names in the clause's subqueries are left as
// written (qualifyExprCols), so a bare one that reaches this scope is
// ambiguous here too.
func (p *parser) onConflictClause(target string) (*OnConflict, error) {
	if !p.acceptKw("on") {
		return nil, nil
	}
	if err := p.expectKw("conflict"); err != nil {
		return nil, err
	}
	oc := &OnConflict{}
	if p.cur().kind == tOp && p.cur().text == "(" {
		cols, err := p.identList("a column name")
		if err != nil {
			return nil, err
		}
		oc.TargetCols = cols
	}
	if p.acceptKw("on") {
		return nil, serr.New("ON CONFLICT ON CONSTRAINT is not supported; name the conflict columns instead")
	}
	if p.acceptKw("where") {
		return nil, serr.New("ON CONFLICT with an index predicate is not supported (bytdb has no partial indexes)")
	}
	if err := p.expectKw("do"); err != nil {
		return nil, err
	}
	switch {
	case p.acceptKw("nothing"):
		return oc, nil
	case p.acceptKw("update"):
		if oc.TargetCols == nil {
			// Postgres's rule and wording: without a target there is no
			// way to know which existing row to update.
			return nil, serr.New("ON CONFLICT DO UPDATE requires the conflict target columns")
		}
		if err := p.expectKw("set"); err != nil {
			return nil, err
		}
		oc.Update = true
		var err error
		if oc.Set, oc.SetEx, err = p.setClause("ON CONFLICT DO UPDATE"); err != nil {
			return nil, err
		}
		if p.acceptKw("where") {
			if oc.Where, err = p.boolExpr(false); err != nil {
				return nil, err
			}
		}
		for _, ex := range oc.SetEx {
			qualifyExprCols(ex, target)
		}
		qualifyBoolCols(oc.Where, target)
		return oc, nil
	}
	return nil, p.unexpected("NOTHING or UPDATE after DO")
}

// qualifyExprCols stamps the table qualifier on every bare column
// reference in a freshly parsed expression, in place. Subqueries are
// left alone (walkExpr treats *ExSub as a leaf): their columns must
// resolve against their own FROM first, and genuinely correlated
// references still reach the outer scope through the environment
// chain at evaluation.
func qualifyExprCols(e Expr, table string) {
	walkExpr(e, func(sub Expr) bool {
		if c, ok := sub.(*ExCol); ok && c.Col.Table == "" {
			c.Col.Table = table
		}
		return true
	})
}

// qualifyBoolCols is qualifyExprCols over a condition tree: predicate
// operands and expression leaves alike.
func qualifyBoolCols(e BoolExpr, table string) {
	walkPreds(e, func(pr *Pred) error {
		if pr.Item.Col.Name != "" && pr.Item.Col.Table == "" {
			pr.Item.Col.Table = table
		}
		if pr.RItem != nil && pr.RItem.Col.Name != "" && pr.RItem.Col.Table == "" {
			pr.RItem.Col.Table = table
		}
		return nil
	})
	qualifyCondCols(e, table)
}

// qualifyCondCols descends to the Cond leaves walkPreds skips.
func qualifyCondCols(e BoolExpr, table string) {
	switch n := e.(type) {
	case *Cond:
		qualifyExprCols(n.Ex, table)
	case *Not:
		qualifyCondCols(n.Expr, table)
	case *And:
		for _, sub := range n.Exprs {
			qualifyCondCols(sub, table)
		}
	case *Or:
		for _, sub := range n.Exprs {
			qualifyCondCols(sub, table)
		}
	}
}

// returningClause parses an optional RETURNING * | item, ... into ret.
// Items are full select-list entries (expressions, aliases, t.*), but
// aggregates and window functions are rejected here as in Postgres:
// there is no row set to aggregate over — each affected row yields
// exactly one output row.
func (p *parser) returningClause(ret *Returning) error {
	if !p.acceptKw("returning") {
		return nil
	}
	// A bare * may sit anywhere in the list, as in a SELECT list (N-108)
	// and in Postgres: RETURNING *, b.tag. Beside other items it is a
	// star item with no table, which expands over the target and, under
	// UPDATE ... FROM / DELETE ... USING, every FROM item (N-138). Alone
	// it stays RetStar. It was accepted only as the whole list.
	for {
		if t := p.cur(); t.kind == tOp && t.text == "*" {
			p.advance()
			ret.RetItems = append(ret.RetItems, SelectItem{Star: true})
			if !p.acceptOp(",") {
				break
			}
			continue
		}
		item, err := p.selectListItem()
		if err != nil {
			return err
		}
		// The lowered legacy shape (COUNT(*) → item.Agg) and aggregates
		// buried in expressions both count.
		if item.Agg != AggNone || (item.Ex != nil && findAgg(item.Ex) != AggNone) {
			return serr.New("aggregate functions are not allowed in RETURNING")
		}
		if item.Ex != nil && hasWindowExpr(item.Ex) {
			return serr.New("window functions are not allowed in RETURNING")
		}
		ret.RetItems = append(ret.RetItems, item)
		if !p.acceptOp(",") {
			break
		}
	}
	if len(ret.RetItems) == 1 && ret.RetItems[0].Star && ret.RetItems[0].Col.Table == "" {
		ret.RetStar, ret.RetItems = true, nil
	}
	return nil
}

func (p *parser) selectStmt() (Statement, error) {
	// Bound recursion through nested SELECTs exactly as expression()
	// bounds nested expressions. A derived table or subquery in FROM
	// re-enters selectStmt via the cycle selectCore → fromClause →
	// tableRef → selectStmt — a path the expression-only depth guard
	// never covered. Every full-SELECT entry (derived table, scalar/IN/
	// EXISTS subquery, CTE body, UNION arm) funnels through here, so one
	// counter here bounds them all. Without it, deeply nested FROM
	// subqueries overflow the goroutine stack, and a stack overflow is a
	// fatal runtime error recover() cannot catch — a single crafted
	// query (well under the wire message-size cap) would take down the
	// whole server, not just its connection.
	if err := p.enter(); err != nil {
		return nil, err
	}
	defer p.leave()
	defer func(w map[string]*ExWindow) { p.windows = w }(p.windows) // N-082
	s, err := p.selectCore()
	if err != nil {
		return nil, err
	}
	return p.queryRest(s, false)
}

// queryExpr parses a whole query starting at SELECT, VALUES or '(' —
// the entry for a statement or derived table that does not begin with
// SELECT (deep-look D-52).
func (p *parser) queryExpr() (*Select, error) {
	if err := p.enter(); err != nil {
		return nil, err
	}
	defer p.leave()
	defer func(w map[string]*ExWindow) { p.windows = w }(p.windows) // N-082
	head, closed, err := p.setPrimary()
	if err != nil {
		return nil, err
	}
	st, err := p.queryRest(head, closed)
	if err != nil {
		return nil, err
	}
	return st.(*Select), nil
}

// setPrimary parses one operand of a set expression: a SELECT core,
// VALUES, or a parenthesized query. closed reports a parenthesized one,
// which may carry its own ORDER BY / LIMIT and so must be wrapped before
// anything outside it is attached (see queryRest).
func (p *parser) setPrimary() (s *Select, closed bool, err error) {
	switch {
	case p.acceptKw("select"):
		s, err = p.selectCore()
		return s, false, err
	case p.acceptKw("values"):
		s, err = p.valuesQuery()
		return s, false, err
	case p.cur().kind == tOp && p.cur().text == "(":
		p.advance()
		if s, err = p.queryExpr(); err != nil {
			return nil, false, err
		}
		return s, true, p.expectOp(")")
	}
	return nil, false, p.unexpected("SELECT, VALUES or a parenthesized query")
}

// setTerm parses an INTERSECT chain, which binds tighter than UNION and
// EXCEPT.
func (p *parser) setTerm() (s *Select, closed bool, err error) {
	if s, closed, err = p.setPrimary(); err != nil {
		return nil, false, err
	}
	for p.acceptKw("intersect") {
		all := p.setAll()
		if closed {
			s, closed = p.wrapDerived(s), false
		}
		r, _, err := p.setPrimary()
		if err != nil {
			return nil, false, err
		}
		s.Union = append(s.Union, UnionArm{Op: SetIntersect, All: all, Sel: p.asArm(r)})
	}
	return s, closed, nil
}

// setAll parses the ALL | DISTINCT after a set operator; DISTINCT is
// the default.
func (p *parser) setAll() bool {
	if p.acceptKw("all") {
		return true
	}
	p.acceptKw("distinct")
	return false
}

// asArm makes a set operand usable as one arm of a chain: a plain SELECT
// core is one already; anything with its own set operations, ORDER BY,
// LIMIT or OFFSET becomes a derived table, so it runs as the unit it was
// written as.
func (p *parser) asArm(s *Select) *Select {
	if len(s.Union) == 0 && len(s.OrderBy) == 0 && s.Limit < 0 && s.Offset == 0 &&
		s.LimitParam == 0 && s.OffsetParam == 0 && !s.ForUpdate {
		return s
	}
	return p.wrapDerived(s)
}

// wrapDerived lowers a query to SELECT * FROM (query): a synthetic CTE,
// exactly as a derived table in FROM lowers (tableRef).
func (p *parser) wrapDerived(s *Select) *Select {
	p.nDerived++
	name := fmt.Sprintf("*derived*%d", p.nDerived)
	p.ctes = append(p.ctes, CTE{Name: name, Sel: s, InSub: p.subDepth > 0})
	return &Select{Star: true, From: []FromItem{{Table: name, Alias: "*set*" + strconv.Itoa(p.nDerived)}}, Limit: -1}
}

// valuesQuery parses VALUES (row), (row), ... after VALUES as a query:
// one SELECT per row, chained with UNION ALL, columns named column1,
// column2, ... as Postgres names them. The rows' types unify the way a
// UNION's arms do.
func (p *parser) valuesQuery() (*Select, error) {
	var head *Select
	width := -1
	for {
		row, err := p.exprList()
		if err != nil {
			return nil, err
		}
		if width >= 0 && len(row) != width {
			return nil, serr.New("VALUES lists must all be the same length")
		}
		width = len(row)
		core := &Select{Limit: -1}
		for i, e := range row {
			// A VALUES row is one row: the lowering to SELECT would
			// otherwise expand a set function into several (N-077).
			if exprHasSRF(e) {
				return nil, errSRFNotAllowed("VALUES")
			}
			it := lowerItem(e)
			it.As = "column" + strconv.Itoa(i+1)
			core.Items = append(core.Items, it)
		}
		if head == nil {
			head = core
		} else {
			head.Union = append(head.Union, UnionArm{Op: SetUnion, All: true, Sel: core})
		}
		// Counted on the head so a locking clause can tell the lowered
		// rows from a set operation written after them (isValuesList).
		head.valuesRows++
		if !p.acceptOp(",") {
			return head, nil
		}
	}
}

// queryRest parses what follows a query's first operand: further set
// operations, then ORDER BY / LIMIT / OFFSET / FETCH / FOR UPDATE, which
// apply to the combined result. A parenthesized first operand (closed)
// is wrapped first when anything follows it, so its own ORDER BY or
// LIMIT keeps applying to it alone.
func (p *parser) queryRest(s *Select, closed bool) (Statement, error) {
	var err error
	follows := func() bool {
		t := p.cur()
		if t.kind != tIdent {
			return false
		}
		switch t.text {
		case "union", "except", "intersect", "order", "limit", "offset", "fetch", "for":
			return true
		}
		return false
	}
	if closed && follows() {
		s = p.wrapDerived(s)
	}
	for p.cur().kind == tIdent && p.cur().text == "intersect" {
		p.advance()
		all := p.setAll()
		r, _, err := p.setPrimary()
		if err != nil {
			return nil, err
		}
		s.Union = append(s.Union, UnionArm{Op: SetIntersect, All: all, Sel: p.asArm(r)})
	}
	for {
		op := SetUnion
		switch {
		case p.acceptKw("union"):
		case p.acceptKw("except"):
			op = SetExcept
		default:
			goto tail
		}
		all := p.setAll()
		r, _, err := p.setTerm()
		if err != nil {
			return nil, err
		}
		s.Union = append(s.Union, UnionArm{Op: op, All: all, Sel: p.asArm(r)})
	}
tail:
	if p.acceptKw("order") {
		if err := p.expectKw("by"); err != nil {
			return nil, err
		}
		for {
			si, err := p.selectItem()
			if err != nil {
				return nil, err
			}
			// ORDER BY $1 is an expression, a constant sort key, not a
			// select-list position. Postgres reads only an integer
			// literal as a position. selectItem lowers a bare $n to a
			// literal item, which noteSelectVals and bindSelect skip in
			// ORDER BY, so the placeholder was never declared (the
			// statement took no parameter) or bound (NP-32). As an
			// expression leaf it is declared, bound and typed like any
			// other, and sorts as a hidden constant key.
			if p, ok := si.Lit.(Param); si.IsLit && ok {
				si = SelectItem{Ex: &ExLit{Val: p}}
			}
			item := OrderItem{SelectItem: si}
			if p.acceptKw("desc") {
				item.Desc = true
			} else {
				p.acceptKw("asc")
			}
			if item.Nulls, err = p.nullsOrder(); err != nil {
				return nil, err
			}
			s.OrderBy = append(s.OrderBy, item)
			if !p.acceptOp(",") {
				break
			}
		}
	}
	for {
		switch {
		case p.acceptKw("limit"):
			// LIMIT ALL and LIMIT NULL are "no limit" (deep-look D-52).
			if p.acceptKw("all") || p.acceptKw("null") {
				s.Limit, s.LimitParam = -1, 0
				continue
			}
			if s.Limit, s.LimitParam, err = p.nonNegInt("LIMIT"); err != nil {
				return nil, err
			}
		case p.acceptKw("offset"):
			if s.Offset, s.OffsetParam, err = p.nonNegInt("OFFSET"); err != nil {
				return nil, err
			}
			if !p.acceptKw("rows") {
				p.acceptKw("row") // the SQL-standard OFFSET n ROWS
			}
		case p.acceptKw("fetch"):
			// FETCH {FIRST | NEXT} [n] {ROW | ROWS} ONLY, the standard
			// spelling of LIMIT; n defaults to 1.
			if !p.acceptKw("first") {
				if err := p.expectKw("next"); err != nil {
					return nil, err
				}
			}
			s.Limit, s.LimitParam = 1, 0
			if t := p.cur(); t.kind == tNumber || t.kind == tParam {
				if s.Limit, s.LimitParam, err = p.nonNegInt("FETCH"); err != nil {
					return nil, err
				}
			}
			if !p.acceptKw("rows") {
				if err := p.expectKw("row"); err != nil {
					return nil, err
				}
			}
			if p.acceptKw("with") {
				return nil, serr.New("FETCH ... WITH TIES is not supported")
			}
			if err := p.expectKw("only"); err != nil {
				return nil, err
			}
		case p.acceptKw("for"):
			if err := p.lockingClause(s); err != nil {
				return nil, err
			}
		default:
			return s, nil
		}
	}
}

// lockingClause parses FOR {UPDATE | NO KEY UPDATE | SHARE | KEY SHARE}
// [OF t, ...] [NOWAIT | SKIP LOCKED] after FOR (deep-look D-52, plan
// Q3). bytdb has no row locks: in the default mode one writer runs at a
// time, which already gives the clause's guarantee, and under
// concurrent writes the executor turns it into serializable reads of
// the rows it selects (Select.ForUpdate). NOWAIT and SKIP LOCKED then
// change nothing, as nothing is ever locked.
//
// The clause is kept as written (Select.Locks) for the shape check,
// which refuses it on a query whose rows are not table rows, as
// Postgres does (checkLocking, N-162).
func (p *parser) lockingClause(s *Select) error {
	lc := LockClause{}
	switch {
	case p.acceptKw("update"):
		lc.Strength = "FOR UPDATE"
	case p.acceptKw("share"):
		lc.Strength = "FOR SHARE"
	case p.acceptKw("no"):
		if err := p.expectKw("key"); err != nil {
			return err
		}
		if err := p.expectKw("update"); err != nil {
			return err
		}
		lc.Strength = "FOR NO KEY UPDATE"
	case p.acceptKw("key"):
		if err := p.expectKw("share"); err != nil {
			return err
		}
		lc.Strength = "FOR KEY SHARE"
	default:
		return p.unexpected("UPDATE, NO KEY UPDATE, SHARE or KEY SHARE after FOR")
	}
	if p.acceptKw("of") {
		for {
			name, err := p.tableName()
			if err != nil {
				return err
			}
			lc.Of = append(lc.Of, name)
			if !p.acceptOp(",") {
				break
			}
		}
	}
	if !p.acceptKw("nowait") && p.acceptKw("skip") {
		if err := p.expectKw("locked"); err != nil {
			return err
		}
	}
	s.ForUpdate = true
	s.Locks = append(s.Locks, lc)
	p.locks++
	return nil
}

// selectCore parses one SELECT's items, FROM, WHERE, GROUP BY, and
// HAVING — the part a UNION arm owns; ORDER BY, LIMIT, and OFFSET
// belong to the whole statement.
// targetListEnd are the reserved words that can follow SELECT [ALL]
// when the select list is empty: the clauses after it, and the set
// operators (N-150).
var targetListEnd = map[string]bool{
	"from": true, "where": true, "group": true, "having": true, "window": true,
	"order": true, "limit": true, "offset": true, "fetch": true, "for": true,
	"union": true, "intersect": true, "except": true,
}

// emptyTargetList reports whether the select list is empty: the next
// token ends it (a closing parenthesis, the statement's end, or a clause
// keyword).
//
// Every word in targetListEnd is reserved in Postgres, so there it can
// only be a clause. bytdb has always accepted them as unquoted column
// names too (SELECT order FROM items, SELECT offset, id FROM t), so a
// keyword ends the list only when the token after it reads as the
// clause's, which keeps those queries working:
//
//	order, group   only before BY
//	the rest       not before what follows a bare column item:
//	               , FROM AS, an operator (other than '('), or the end
//
// So SELECT FROM t, SELECT WHERE false, SELECT LIMIT 1 and SELECT UNION
// ALL SELECT are empty lists, while SELECT limit FROM t still names the
// column. A column named from must be quoted to begin a select list
// with an alias (SELECT "from" x), as in Postgres.
func (p *parser) emptyTargetList() bool {
	t := p.cur()
	switch t.kind {
	case tEOF:
		return true
	case tOp:
		return t.text == ")" || t.text == ";"
	case tIdent:
		if !targetListEnd[t.text] {
			return false
		}
	default:
		return false
	}
	next := p.toks[min(p.i+1, len(p.toks)-1)]
	if t.text == "order" || t.text == "group" {
		return next.kind == tIdent && next.text == "by"
	}
	switch next.kind {
	case tEOF:
		return false
	case tOp:
		return next.text == "("
	case tIdent:
		return next.text != "from" && next.text != "as"
	}
	return true // a number, string, quoted name or placeholder
}

func (p *parser) selectCore() (*Select, error) {
	s := &Select{Limit: -1}
	// The WINDOW clause follows HAVING but names windows the select list
	// already uses, so it is parsed first, from a pre-scan, and skipped
	// when the parse reaches it (N-082).
	winStart, winEnd, err := p.windowClause()
	if err != nil {
		return nil, err
	}
	// SELECT [ALL | DISTINCT]: ALL is the explicit spelling of the
	// default. DISTINCT ON (...) — Postgres's keep-first-per-group form
	// — is a different feature (it needs ORDER BY-driven row choice,
	// not a dedup) and is rejected outright rather than misread.
	if p.acceptKw("distinct") {
		if p.acceptKw("on") {
			return nil, serr.New("SELECT DISTINCT ON is not supported")
		}
		s.Distinct = true
	} else {
		p.acceptKw("all")
	}
	// A bare * may sit anywhere in the list, as in Postgres: select *,
	// count(*) over () from t (N-108). Beside other items it is a star
	// item with no table (SelectItem.Star, Col.Table ""), which expands
	// over every FROM table where t.* expands over one (scope.starTables).
	// Alone it stays Select.Star, the form every consumer has always
	// read. It is parsed here, not in selectListItem, which RETURNING
	// shares; returningClause takes a bare * the same way (N-138).
	// An empty select list (SELECT FROM t, SELECT;) is a zero-column
	// query, as in Postgres, which yields its rows with no columns
	// (N-150). Its grammar's target list is optional except after
	// DISTINCT, so SELECT DISTINCT FROM t stays a syntax error.
	if s.Distinct && p.emptyTargetList() {
		return nil, p.unexpected("a select list")
	}
	// The check is made before the first item; after a comma an item
	// must follow (SELECT a, FROM t is a syntax error).
	for empty := p.emptyTargetList(); !empty; {
		var item SelectItem
		if t := p.cur(); t.kind == tOp && t.text == "*" {
			p.advance()
			item = SelectItem{Star: true}
		} else {
			var err error
			if item, err = p.selectListItem(); err != nil {
				return nil, err
			}
		}
		s.Items = append(s.Items, item)
		if !p.acceptOp(",") {
			break
		}
		if p.emptyTargetList() { // SELECT a, FROM t
			return nil, p.unexpected("a select list item")
		}
	}
	if len(s.Items) == 1 && s.Items[0].Star && s.Items[0].Agg == AggNone && s.Items[0].Col.Table == "" {
		s.Star, s.Items = true, nil
	}
	if p.acceptKw("from") { // FROM is optional: SELECT 1, SELECT version()
		if s.From, err = p.fromClause(); err != nil {
			return nil, err
		}
	}
	if p.acceptKw("where") {
		if s.Where, err = p.boolExpr(false); err != nil {
			return nil, err
		}
	}
	if p.acceptKw("group") {
		if err := p.expectKw("by"); err != nil {
			return nil, err
		}
		for {
			g, err := p.groupItem()
			if err != nil {
				return nil, err
			}
			s.GroupBy = append(s.GroupBy, g)
			if !p.acceptOp(",") {
				break
			}
		}
	}
	if p.acceptKw("having") {
		if s.Having, err = p.boolExpr(true); err != nil {
			return nil, err
		}
	}
	if winStart >= 0 {
		if p.i != winStart {
			return nil, p.unexpected("the end of the query") // something between HAVING and WINDOW
		}
		p.i = winEnd // already parsed by windowClause
	}
	return s, nil
}

// windowClause finds this SELECT core's WINDOW clause (N-082) by a
// pre-scan of the tokens at its own nesting depth, stopping at the
// first token that ends the core (a set operator, ORDER BY, LIMIT, a
// closing parenthesis, ';'), and parses its definitions into
// p.windows. start and end bound the clause's tokens, -1 when there is
// none. A definition may build on an earlier one, as Postgres allows:
// WINDOW w1 AS (PARTITION BY a), w2 AS (w1 ORDER BY b).
func (p *parser) windowClause() (start, end int, err error) {
	p.windows = nil
	depth := 0
	start = -1
scan:
	for j := p.i; j < len(p.toks); j++ {
		t := p.toks[j]
		switch t.kind {
		case tEOF:
			break scan
		case tOp:
			switch t.text {
			case "(", "[":
				depth++
			case ")", "]":
				if depth--; depth < 0 {
					break scan
				}
			case ";":
				if depth == 0 {
					break scan
				}
			}
		case tIdent:
			if depth != 0 {
				continue
			}
			switch t.text {
			case "union", "intersect", "except", "order", "limit", "offset", "fetch", "for":
				break scan
			case "window":
				if j+2 < len(p.toks) && (p.toks[j+1].kind == tIdent || p.toks[j+1].kind == tQIdent) &&
					p.toks[j+2].kind == tIdent && p.toks[j+2].text == "as" {
					start = j
					break scan
				}
			}
		}
	}
	if start < 0 {
		return -1, -1, nil
	}
	save := p.i
	p.i = start + 1 // past WINDOW
	defs := map[string]*ExWindow{}
	for {
		name, err := p.ident("a window name")
		if err != nil {
			return -1, -1, err
		}
		if _, dup := defs[name]; dup {
			return -1, -1, serr.New(`window "` + name + `" is already defined`)
		}
		if err := p.expectKw("as"); err != nil {
			return -1, -1, err
		}
		if err := p.expectOp("("); err != nil {
			return -1, -1, err
		}
		p.windows = defs // earlier definitions are visible to later ones
		w := &ExWindow{}
		if err := p.windowSpec(w); err != nil {
			return -1, -1, err
		}
		defs[name] = w
		if !p.acceptOp(",") {
			break
		}
	}
	end = p.i
	p.i = save
	p.windows = defs
	return start, end, nil
}

// groupItem parses one GROUP BY key through the expression grammar.
// A bare integer constant is an ordinal naming a select-list position
// (GROUP BY 1); any other bare constant draws the same complaint
// Postgres makes; a column stays a column, anything richer is a
// general expression key.
func (p *parser) groupItem() (GroupItem, error) {
	e, err := p.expression()
	if err != nil {
		return GroupItem{}, err
	}
	switch n := e.(type) {
	case *ExLit:
		v, ok := n.Val.(int64)
		if !ok {
			return GroupItem{}, serr.New("non-integer constant in GROUP BY",
				"got", fmt.Sprint(n.Val))
		}
		if v < 1 {
			return GroupItem{}, serr.New("GROUP BY position is not in the select list",
				"position", fmt.Sprint(v))
		}
		return GroupItem{Pos: v}, nil
	case *ExCol:
		return GroupItem{Col: n.Col}, nil
	}
	return GroupItem{Ex: e}, nil
}

// nonNegInt parses a LIMIT/OFFSET count: a non-negative integer
// literal, or a $n placeholder to be resolved at bind time. A
// placeholder returns the clause's no-op default as the int (LIMIT -1
// means "no limit", OFFSET 0 means "skip nothing") so the AST reads
// safely even before binding fills the real value in.
func (p *parser) nonNegInt(clause string) (int64, Param, error) {
	t := p.cur()
	if t.kind == tParam {
		// literal owns the $n grammar (numbering from 1, the wire
		// protocol's 65535 cap); it cannot yield anything but a Param
		// for a tParam token.
		v, err := p.literal()
		if err != nil {
			return 0, 0, err
		}
		def := int64(0)
		if clause == "LIMIT" {
			def = -1
		}
		return def, v.(Param), nil
	}
	if t.kind == tString {
		// A quoted count: Postgres types the literal as unknown, then
		// coerces it to bigint, so LIMIT '10' works there and 'ten' fails
		// as bigint input. pgx's simple protocol (QueryExecModeSimpleProtocol)
		// sends every bound argument this way: GORM's Migrator.ColumnTypes
		// probes `SELECT * FROM t LIMIT $1` with 1 bound and gets
		// LIMIT '1' on the wire. int8in allows surrounding whitespace, so
		// that is trimmed too.
		n, err := strconv.ParseInt(strings.TrimSpace(t.text), 10, 64)
		if err != nil {
			return 0, 0, serr.New("invalid input syntax for type bigint", "value", t.text)
		}
		if n < 0 {
			// Postgres's wording and class (2201W / 2201X via pgwire). The
			// coercion runs at execution there, so this is an execution
			// error, not the syntax error a bare negative number gets.
			return 0, 0, serr.New(clause+" must not be negative", "got", t.text)
		}
		p.advance()
		return n, 0, nil
	}
	if t.kind != tNumber {
		return 0, 0, p.unexpected("a count after " + clause)
	}
	n, err := strconv.ParseInt(t.text, 10, 64)
	if err != nil || n < 0 {
		return 0, 0, serr.New(clause+" requires a non-negative integer", "got", t.text)
	}
	p.advance()
	return n, 0, nil
}

func (p *parser) update() (Statement, error) {
	p.acceptKw("only") // no table inheritance in bytdb
	table, err := p.tableName()
	if err != nil {
		return nil, err
	}
	u := &Update{Table: table}
	if u.Alias, err = p.targetAlias("set"); err != nil {
		return nil, err
	}
	if err := p.expectKw("set"); err != nil {
		return nil, err
	}
	if u.Set, u.SetEx, err = p.setClause("UPDATE"); err != nil {
		return nil, err
	}
	if p.acceptKw("from") {
		if u.From, err = p.fromClause(); err != nil {
			return nil, err
		}
	}
	if p.acceptKw("where") {
		if u.Where, err = p.boolExpr(false); err != nil {
			return nil, err
		}
	}
	if err := p.returningClause(&u.Returning); err != nil {
		return nil, err
	}
	return u, nil
}

// targetAlias parses an UPDATE or DELETE target's optional [AS] alias;
// stops are the keywords that may follow the table instead.
func (p *parser) targetAlias(stops ...string) (string, error) {
	if p.acceptKw("as") {
		return p.ident("an alias")
	}
	t := p.cur()
	if t.kind == tQIdent || (t.kind == tIdent && !slices.Contains(stops, t.text) && !noAlias[t.text]) {
		return p.ident("an alias")
	}
	return "", nil
}

// setClause parses SET col = expr, ... into the literal / expression
// assignment split Update documents (shared by UPDATE and ON CONFLICT
// DO UPDATE). stmt names the statement in rejection errors.
func (p *parser) setClause(stmt string) (map[string]any, map[string]Expr, error) {
	set := map[string]any{}
	setEx := map[string]Expr{}
	for {
		col, err := p.ident("a column name")
		if err != nil {
			return nil, nil, err
		}
		if err := p.expectOp("="); err != nil {
			return nil, nil, err
		}
		// SET col = DEFAULT: the column's default, as in Postgres
		// (deep-look D-52). Checked before the expression grammar, which
		// would read the keyword as a column name.
		if t := p.cur(); t.kind == tIdent && t.text == "default" &&
			(p.tokAt(1).kind == tEOF || (p.tokAt(1).kind == tOp && (p.tokAt(1).text == "," || p.tokAt(1).text == ";")) ||
				(p.tokAt(1).kind == tIdent && (p.tokAt(1).text == "where" || p.tokAt(1).text == "from" || p.tokAt(1).text == "returning"))) {
			p.advance()
			// Both maps (NP-36): an earlier expression assignment lives
			// in setEx, so SET n = n + 1, n = DEFAULT got past a check of
			// set alone and DEFAULT silently won.
			if err := dupAssign(set, setEx, col); err != nil {
				return nil, nil, err
			}
			set[col] = defaultMarker{}
			if !p.acceptOp(",") {
				return set, setEx, nil
			}
			continue
		}
		ex, err := p.expression()
		if err != nil {
			return nil, nil, err
		}
		// Aggregates and windows have no row set to aggregate over in an
		// UPDATE; Postgres rejects them here too.
		if findAgg(ex) != AggNone {
			return nil, nil, serr.New("aggregate functions are not allowed in " + stmt)
		}
		if hasWindowExpr(ex) {
			return nil, nil, serr.New("window functions are not allowed in " + stmt)
		}
		if err := dupAssign(set, setEx, col); err != nil {
			return nil, nil, err
		}
		// A bare literal (or $n placeholder) keeps the pre-expression
		// representation: Set values coerce once per statement and skip
		// per-row evaluation. Everything else evaluates per row.
		if lit, ok := ex.(*ExLit); ok {
			set[col] = lit.Val
		} else {
			setEx[col] = ex
		}
		if !p.acceptOp(",") {
			return set, setEx, nil
		}
	}
}

// dupAssign refuses a second assignment to col in one SET list, with
// Postgres's message (42601). The earlier one may sit in either map.
func dupAssign(set map[string]any, setEx map[string]Expr, col string) error {
	_, inSet := set[col]
	_, inEx := setEx[col]
	if inSet || inEx {
		return serr.New(`multiple assignments to same column "` + col + `"`)
	}
	return nil
}

func (p *parser) deleteStmt() (Statement, error) {
	if err := p.expectKw("from"); err != nil {
		return nil, err
	}
	p.acceptKw("only")
	table, err := p.tableName()
	if err != nil {
		return nil, err
	}
	d := &Delete{Table: table}
	if d.Alias, err = p.targetAlias("using", "where", "returning"); err != nil {
		return nil, err
	}
	if p.acceptKw("using") {
		if d.Using, err = p.fromClause(); err != nil {
			return nil, err
		}
	}
	if p.acceptKw("where") {
		if d.Where, err = p.boolExpr(false); err != nil {
			return nil, err
		}
	}
	if err := p.returningClause(&d.Returning); err != nil {
		return nil, err
	}
	return d, nil
}

// fromClause parses a FROM clause: comma-separated operands, each a
// table and the joins that follow it (joinChain).
//
// JOIN binds tighter than the comma, so an operand's joins are its own,
// and a comma reads as CROSS JOIN with parentheses around what follows
// (N-183):
//
//	a, c JOIN d ON p JOIN e ON q     a CROSS JOIN (c JOIN d ON p JOIN e ON q)
//
// It used to be one chain, which put a on the left side of p and q.
// Only the first operand needs no parentheses, being on the left.
func (p *parser) fromClause() ([]FromItem, error) {
	items, err := p.joinChain()
	if err != nil {
		return nil, err
	}
	for p.acceptOp(",") {
		right, err := p.joinChain()
		if err != nil {
			return nil, err
		}
		right[0].Join = JoinCross
		items = appendOperand(items, right)
	}
	return items, nil
}

// appendOperand adds the right operand of a join to the items on its
// left, marking one of several items as parenthesised (FromItem.Span).
// The operand's first item already says how it joins.
func appendOperand(items, right []FromItem) []FromItem {
	if len(right) > 1 {
		right[0].Span = int32(len(right))
	}
	return append(items, right...)
}

// joinChain parses one FROM operand and the joins that follow it. It
// stops at a comma, which Postgres allows between the operands of a FROM
// clause but not inside a parenthesised join. RIGHT and FULL joins are
// rejected.
func (p *parser) joinChain() ([]FromItem, error) {
	items, err := p.fromOperand()
	if err != nil {
		return nil, err
	}
	for {
		var right []FromItem
		switch {
		case p.acceptKw("cross"):
			if err := p.expectKw("join"); err != nil {
				return nil, err
			}
			if right, err = p.fromOperand(); err != nil {
				return nil, err
			}
			right[0].Join = JoinCross
		case p.acceptKw("inner"):
			if err := p.expectKw("join"); err != nil {
				return nil, err
			}
			if right, err = p.joinOn(JoinInner); err != nil {
				return nil, err
			}
		case p.acceptKw("left"):
			p.acceptKw("outer")
			if err := p.expectKw("join"); err != nil {
				return nil, err
			}
			if right, err = p.joinOn(JoinLeft); err != nil {
				return nil, err
			}
		case p.acceptKw("join"):
			if right, err = p.joinOn(JoinInner); err != nil {
				return nil, err
			}
		case p.cur().kind == tIdent && (p.cur().text == "right" || p.cur().text == "full"):
			return nil, serr.New("only INNER, LEFT [OUTER], and CROSS joins are supported",
				"join", strings.ToUpper(p.cur().text))
		default:
			return items, nil
		}
		items = appendOperand(items, right)
	}
}

// joinOn parses "t [alias] ON expr" (or "USING (cols)") after a JOIN
// keyword; t may be a parenthesised join. The condition goes on the
// operand's first item (FromItem.Span).
func (p *parser) joinOn(jt JoinType) ([]FromItem, error) {
	items, err := p.fromOperand()
	if err != nil {
		return nil, err
	}
	it := &items[0]
	it.Join = jt
	if p.acceptKw("using") {
		if it.Using, err = p.identList("a join column"); err != nil {
			return nil, err
		}
		return items, nil
	}
	if err := p.expectKw("on"); err != nil {
		return nil, err
	}
	if it.On, err = p.boolExpr(false); err != nil {
		return nil, err
	}
	return items, nil
}

// fromOperand parses one operand of a join: a single table, function or
// derived table (tableRef), or a parenthesised join, returned as its
// items (N-176). The first item's Join, On and Using are free for the
// caller: nothing inside the parentheses joins to it.
func (p *parser) fromOperand() ([]FromItem, error) {
	if !p.atJoinParen() {
		it, err := p.tableRef()
		if err != nil {
			return nil, err
		}
		return []FromItem{it}, nil
	}
	// The nesting is recursion, so it is counted like any other.
	if err := p.enter(); err != nil {
		return nil, err
	}
	defer p.leave()
	p.advance() // (
	items, err := p.joinChain()
	if err != nil {
		return nil, err
	}
	if len(items) == 1 {
		// FROM (t) is a syntax error in Postgres too.
		return nil, p.unexpected("a join")
	}
	if err := p.expectOp(")"); err != nil {
		return nil, err
	}
	// Postgres lets the join take an alias, which hides the names inside
	// it. Reading past one would leave those names visible, so it is
	// refused; without the check it would be a syntax error at the alias.
	if t := p.cur(); t.kind == tQIdent || (t.kind == tIdent && (t.text == "as" || !noAlias[t.text])) {
		return nil, serr.New("an alias on a parenthesized join is not supported",
			"hint", "alias the tables inside the parentheses, or join a derived table: (SELECT ... FROM a JOIN b ON ...) alias")
	}
	return items, nil
}

// atJoinParen reports whether the parser is at the '(' of a
// parenthesised join rather than a derived table's. The first token past
// the opening parentheses decides, except when it starts a query, where
// the outer ones may still belong to either:
//
//	((SELECT 1) UNION SELECT 2) d        a derived table
//	((SELECT 1) d JOIN t ON true)        a join whose first table is one
//
// What follows the inner query's ')' tells them apart: an alias or a join
// keyword can only follow a table, while after a set operator, a query
// clause or another ')' the level around is a query as well, and the
// question moves one level out.
func (p *parser) atJoinParen() bool {
	n := 0
	for p.peekOpAt(n, "(") {
		n++
	}
	if n == 0 {
		return false
	}
	switch t := p.tokAt(n); {
	case t.kind == tQIdent:
		return true
	case t.kind != tIdent:
		return false // no table starts so; the query parser reports it
	case t.text != "select" && t.text != "values" && t.text != "with":
		return true
	}
	// open counts the leading parentheses not yet closed, inner those
	// opened later. Closing the last leading one ends the scan.
	open, inner := n, 0
	for i := n; ; i++ {
		t := p.tokAt(i)
		switch {
		case t.kind == tEOF:
			return false // unbalanced: the query parser reports it
		case t.kind != tOp:
			continue
		case t.text == "(":
			inner++
		case t.text == ")" && inner > 0:
			inner--
		case t.text == ")":
			if open--; open == 0 {
				return false // the whole operand was one query
			}
			next := p.tokAt(i + 1)
			if next.kind == tOp && next.text == ")" || next.kind == tIdent && afterQuery[next.text] {
				continue // the level around this one is a query too
			}
			return true
		}
	}
}

// afterQuery is the keywords that continue a query after one of its
// parenthesised operands.
var afterQuery = map[string]bool{
	"union": true, "intersect": true, "except": true, "order": true,
	"limit": true, "offset": true, "fetch": true, "for": true,
}

// noAlias is the keywords that cannot follow a table name as a bare
// alias; an alias spelled like one needs AS or double quotes.
var noAlias = map[string]bool{
	"where": true, "group": true, "having": true, "order": true,
	"limit": true, "offset": true, "on": true, "join": true,
	"inner": true, "left": true, "right": true, "full": true,
	"cross": true, "union": true, "as": true, "and": true, "or": true,
	"not": true, "using": true, "natural": true, "set": true,
	"values": true, "returning": true,
	// The clauses deep-look D-52 added after FROM.
	"for": true, "fetch": true, "intersect": true, "except": true, "window": true,
}

// tableName parses a table name with an optional schema qualifier:
// public.t normalizes to t; pg_catalog.t and information_schema.t
// stay qualified (they name the virtual system catalog); any other
// schema is an error.
// createSequence parses CREATE SEQUENCE [IF NOT EXISTS] name
// [options]; "create sequence" is consumed.
func (p *parser) createSequence() (Statement, error) {
	s := &CreateSequence{}
	if p.acceptKw("if") {
		if err := p.expectKw("not"); err != nil {
			return nil, err
		}
		if err := p.expectKw("exists"); err != nil {
			return nil, err
		}
		s.IfNotExists = true
	}
	var err error
	if s.Name, err = p.tableName(); err != nil {
		return nil, err
	}
	s.Opts, err = p.seqOptions(false)
	return s, err
}

// dropSequence parses DROP SEQUENCE [IF EXISTS] name [RESTRICT];
// "drop sequence" is consumed. CASCADE is rejected — nothing can
// depend on a bytdb sequence yet, so accepting it would be a lie.
func (p *parser) dropSequence() (Statement, error) {
	s := &DropSequence{}
	if p.acceptKw("if") {
		if err := p.expectKw("exists"); err != nil {
			return nil, err
		}
		s.IfExists = true
	}
	var err error
	if s.Name, err = p.tableName(); err != nil {
		return nil, err
	}
	if p.acceptKw("cascade") {
		return nil, serr.New("DROP SEQUENCE ... CASCADE is not supported")
	}
	p.acceptKw("restrict") // the default
	return s, nil
}

// alterSequence parses ALTER SEQUENCE name options; "alter sequence"
// is consumed. At least one option is required, as in Postgres.
func (p *parser) alterSequence() (Statement, error) {
	s := &AlterSequence{}
	var err error
	if s.Name, err = p.tableName(); err != nil {
		return nil, err
	}
	if s.Opts, err = p.seqOptions(true); err != nil {
		return nil, err
	}
	empty := SeqOptions{}
	if s.Opts == empty {
		return nil, p.unexpected("a sequence option")
	}
	return s, nil
}

// seqOptions parses the CREATE/ALTER SEQUENCE option list. alter
// additionally admits RESTART [[WITH] n]. Unmentioned options stay
// nil pointers, so ALTER can tell "keep" from "set".
func (p *parser) seqOptions(alter bool) (SeqOptions, error) {
	var o SeqOptions
	set := func(dst **int64, clause string) error {
		n, err := p.signedInt(clause)
		if err != nil {
			return err
		}
		*dst = &n
		return nil
	}
	for {
		switch {
		case p.acceptKw("as"):
			t, err := p.ident("a sequence data type")
			if err != nil {
				return o, err
			}
			switch t {
			case "smallint", "int2":
				o.AsType = "smallint"
			case "int", "integer", "int4":
				o.AsType = "integer"
			case "bigint", "int8":
				o.AsType = "bigint"
			default:
				return o, serr.New("sequence type must be smallint, integer, or bigint",
					"type", t)
			}
		case p.acceptKw("increment"):
			p.acceptKw("by")
			if err := set(&o.Increment, "INCREMENT"); err != nil {
				return o, err
			}
		case p.acceptKw("minvalue"):
			if err := set(&o.Min, "MINVALUE"); err != nil {
				return o, err
			}
		case p.acceptKw("maxvalue"):
			if err := set(&o.Max, "MAXVALUE"); err != nil {
				return o, err
			}
		case p.acceptKw("start"):
			p.acceptKw("with")
			if err := set(&o.Start, "START"); err != nil {
				return o, err
			}
		case p.acceptKw("cache"):
			if err := set(&o.Cache, "CACHE"); err != nil {
				return o, err
			}
		case p.acceptKw("cycle"):
			t := true
			o.Cycle = &t
		case p.acceptKw("no"):
			switch {
			case p.acceptKw("minvalue"):
				o.NoMin = true
			case p.acceptKw("maxvalue"):
				o.NoMax = true
			case p.acceptKw("cycle"):
				f := false
				o.Cycle = &f
			default:
				return o, p.unexpected("MINVALUE, MAXVALUE, or CYCLE")
			}
		case alter && p.acceptKw("restart"):
			o.Restart = true
			// RESTART [[WITH] n]: bare RESTART reuses START.
			if p.acceptKw("with") {
				if err := set(&o.RestartWith, "RESTART"); err != nil {
					return o, err
				}
			} else if t := p.cur(); t.kind == tNumber || (t.kind == tOp && t.text == "-") {
				if err := set(&o.RestartWith, "RESTART"); err != nil {
					return o, err
				}
			}
		case p.acceptKw("owned"):
			if err := p.expectKw("by"); err != nil {
				return o, err
			}
			// OWNED BY NONE is the default; column ownership would tie
			// the sequence's life to a table bytdb doesn't track yet.
			if !p.acceptKw("none") {
				return o, serr.New("OWNED BY a column is not supported")
			}
		default:
			return o, nil
		}
	}
}

// signedInt parses an optionally negated integer literal for a
// sequence option.
func (p *parser) signedInt(clause string) (int64, error) {
	neg := p.acceptOp("-")
	t := p.cur()
	if t.kind != tNumber {
		return 0, p.unexpected("an integer after " + clause)
	}
	// Parse with the sign attached: -9223372036854775808 is a valid
	// bigint whose magnitude alone is not, so negating after parsing
	// refused MINVALUE -9223372036854775808 (NP-25).
	text := t.text
	if neg {
		text = "-" + text
	}
	n, err := strconv.ParseInt(text, 10, 64)
	if err != nil {
		return 0, serr.New(clause+" requires an integer", "got", text)
	}
	p.advance()
	return n, nil
}

func (p *parser) tableName() (string, error) {
	first, err := p.ident("a table name")
	if err != nil {
		return "", err
	}
	if !p.acceptOp(".") {
		return first, nil
	}
	name, err := p.ident("a table name")
	if err != nil {
		return "", err
	}
	switch first {
	case "public":
		return name, nil
	case "pg_catalog", "information_schema":
		return first + "." + name, nil
	}
	return "", serr.New("no such schema", "schema", first)
}

// vacuumStmt parses the rest of VACUUM. Both of Postgres's option
// spellings are accepted:
//
//	VACUUM [FULL] [FREEZE] [VERBOSE] [ANALYZE] [table [, ...]]   (legacy)
//	VACUUM ( option [value] [, ...] ) [table [, ...]]            (current)
//
// Options are discarded (see Vacuum), except VERBOSE. A parenthesized
// option's value is at most one token — a boolean word, a number like PARALLEL 4, or a
// string like BUFFER_USAGE_LIMIT '256kB' — so it is skipped as one
// token rather than parsed per option; that keeps options Postgres adds
// later working without a parser change. The legacy keywords must come
// in Postgres's fixed order, which acceptKw in sequence enforces: an
// out-of-order keyword is left for the table list and fails there as
// an unknown table rather than being silently misread.
//
// Postgres's per-table column list (VACUUM ANALYZE t (a, b)) is not
// accepted: it only scopes ANALYZE's statistics, which bytdb doesn't
// gather, and leaving it out keeps "(" after a table unambiguous.
func (p *parser) vacuumStmt() (Statement, error) {
	v := &Vacuum{}
	if p.acceptOp("(") {
		for {
			opt, err := p.ident("a VACUUM option")
			if err != nil {
				return nil, err
			}
			// An option with no value means true, as in Postgres.
			on := true
			if t := p.cur(); t.kind != tEOF && !(t.kind == tOp && (t.text == "," || t.text == ")")) {
				// Postgres's boolean spellings for false. Anything else
				// counts as true, which only matters for VERBOSE; Postgres
				// would reject a non-boolean, but the other options' values
				// are skipped unchecked too.
				switch strings.ToLower(t.text) {
				case "false", "off", "0", "no":
					on = false
				}
				p.advance() // the option's value
			}
			switch strings.ToLower(opt) {
			case "verbose":
				v.Verbose = on
			case "verify":
				v.Verify = on
			}
			if !p.acceptOp(",") {
				break
			}
		}
		if err := p.expectOp(")"); err != nil {
			return nil, err
		}
	} else {
		for _, kw := range []string{"full", "freeze", "verbose", "analyze"} {
			if p.acceptKw(kw) && kw == "verbose" {
				v.Verbose = true
			}
		}
	}
	// No table list: the statement ends here (optionally with ";",
	// which Parse consumes).
	if t := p.cur(); t.kind == tEOF || (t.kind == tOp && t.text == ";") {
		return v, nil
	}
	for {
		name, err := p.tableName()
		if err != nil {
			return nil, err
		}
		v.Tables = append(v.Tables, name)
		if !p.acceptOp(",") {
			break
		}
	}
	return v, nil
}

// tokAt is the token n places ahead (saturating at EOF).
func (p *parser) tokAt(n int) token {
	if p.i+n >= len(p.toks) {
		return p.toks[len(p.toks)-1]
	}
	return p.toks[p.i+n]
}

// sysFuncCall folds a whitelisted zero-argument function call —
// version(), current_schema(), ..., optionally pg_catalog-qualified —
// to its constant. ok reports whether a call was consumed (or began
// and failed).
func (p *parser) sysFuncCall() (val, name string, ok bool, err error) {
	t := p.cur()
	if t.kind != tIdent {
		return "", "", false, nil
	}
	name, at := t.text, 0
	if name == "pg_catalog" && p.peekOpAt(1, ".") && p.tokAt(2).kind == tIdent {
		name, at = p.tokAt(2).text, 2
	}
	if v, bare := bareSysWords[name]; bare && at == 0 && !p.peekOpAt(1, "(") && !p.peekOpAt(1, ".") {
		// current_user, session_user, user, current_role, current_schema,
		// current_catalog: SQL's parenthesis-free functions (reserved
		// words in Postgres, so never a column there) — deep-look D-51.
		p.advance()
		return v, name, true, nil
	}
	v, isFn := sysFuncs[name]
	if !isFn || !p.peekOpAt(at+1, "(") {
		return "", "", false, nil
	}
	p.i += at + 2 // the name (with any qualifier) and '('
	if err := p.expectOp(")"); err != nil {
		return "", "", true, serr.Wrap(err, "msg", name+" takes no arguments")
	}
	return v, name, true, nil
}

// subSelect parses an expression subquery's SELECT ("select" is
// consumed) — scalar, EXISTS, IN, ANY/ALL, ARRAY — counting the nesting
// so the CTEs its derived tables hoist to are marked CTE.InSub (N-103).
func (p *parser) subSelect() (Statement, error) {
	p.subDepth++
	defer func() { p.subDepth-- }()
	return p.selectStmt()
}

// tableRef parses "t", "t alias", "t AS alias", or a derived table
// "(SELECT ...) [AS] alias" — which lowers to a synthetic CTE (see
// parser.ctes): the subquery materializes once and joins like any
// virtual table. A function call in FROM parses as
//
//	f(args) [WITH ORDINALITY] [[AS] alias [(col, ...)]]
//
// and stays a FROM item rather than lowering to a CTE: its arguments
// may read an enclosing query's row (psql's catalog queries pass a
// correlated column to generate_series), so its rows are produced each
// time the scan starts, not once per statement (srf.go, N-077).
func (p *parser) tableRef() (FromItem, error) {
	if lat, err := p.lateralRef(); lat != nil || err != nil {
		if err != nil {
			return FromItem{}, err
		}
		return *lat, nil
	}
	if t := p.cur(); t.kind == tOp && t.text == "(" {
		p.advance()
		// (SELECT ...), (VALUES ...), or a parenthesized set expression.
		st, err := p.queryExpr()
		if err != nil {
			return FromItem{}, err
		}
		if err := p.expectOp(")"); err != nil {
			return FromItem{}, err
		}
		it := FromItem{}
		if p.acceptKw("as") {
			if it.Alias, err = p.ident("an alias"); err != nil {
				return FromItem{}, err
			}
		} else if t := p.cur(); t.kind == tQIdent || (t.kind == tIdent && !noAlias[t.text]) {
			it.Alias, _ = p.ident("an alias")
		}
		// No alias is fine since Postgres 16 (N-152): the item then has
		// only its synthetic name below, which no qualifier can spell,
		// so its columns are read unqualified, as Postgres's
		// unnamed_subquery cannot be named either.
		// AS v(a, b) renames the derived columns — how a VALUES list in
		// FROM gets names other than column1, column2.
		var cols []string
		if p.cur().kind == tOp && p.cur().text == "(" {
			if cols, err = p.identList("a column alias"); err != nil {
				return FromItem{}, err
			}
		}
		p.nDerived++
		it.Table = fmt.Sprintf("*derived*%d", p.nDerived) // '*' cannot appear in identifiers
		p.ctes = append(p.ctes, CTE{Name: it.Table, Cols: cols, Sel: st, InSub: p.subDepth > 0, alias: it.Alias})
		return it, nil
	}
	name, err := p.tableName()
	if err != nil {
		return FromItem{}, err
	}
	it := FromItem{Table: name}
	if p.cur().kind == tOp && p.cur().text == "(" {
		p.advance()
		it.FuncArgs = []Expr{}
		if !p.acceptOp(")") {
			for {
				a, err := p.expression()
				if err != nil {
					return FromItem{}, err
				}
				it.FuncArgs = append(it.FuncArgs, a)
				if !p.acceptOp(",") {
					break
				}
			}
			if err := p.expectOp(")"); err != nil {
				return FromItem{}, err
			}
		}
		// WITH ORDINALITY comes before the alias, as in Postgres. No FROM
		// item can otherwise be followed by WITH, so the keyword pair
		// cannot be misread.
		if p.cur().kind == tIdent && p.cur().text == "with" && p.tokAt(1).kind == tIdent && p.tokAt(1).text == "ordinality" {
			p.advance()
			p.advance()
			it.Ordinality = true
		}
	}
	if p.acceptKw("as") {
		if it.Alias, err = p.ident("an alias"); err != nil {
			return FromItem{}, err
		}
	} else if t := p.cur(); t.kind == tQIdent || (t.kind == tIdent && !noAlias[t.text]) {
		it.Alias, _ = p.ident("an alias")
	}
	// A function's alias may name its columns: generate_series(1, 3)
	// AS g(n). Only function items take the list; a table's column
	// aliases are not supported, and "(" after a table is an error.
	if it.FuncArgs != nil && it.Alias != "" && p.cur().kind == tOp && p.cur().text == "(" {
		if it.ColAliases, err = p.identList("a column alias"); err != nil {
			return FromItem{}, err
		}
	}
	return it, nil
}

// lateralTable starts the Table of every LATERAL subquery item (N-110),
// followed by a number unique in the statement. It has a '*', which no
// identifier can, so it never meets a catalog name and no qualifier
// can spell it: an item with no alias (allowed, N-152) is read through
// unqualified names only, and two such items do not collide.
const lateralTable = "*lateral*"

// lateralRef parses a FROM item that starts with LATERAL (N-110), and
// returns nil, nil when the item does not:
//
//	LATERAL ( query ) [AS] alias [(col, ...)]   a lateral subquery
//	LATERAL f(args) ...                         a function item, as without the keyword
//
// A function in FROM is already lateral when its arguments name an
// earlier item (implicit LATERAL, N-083), so the keyword only has to
// be skipped there. A lateral subquery may name the FROM items to its
// left, so it cannot lower to a CTE materialized once per statement
// as a plain derived table does: it becomes a function item whose one
// argument is the subquery (FromItem.Lateral), run per combined row of
// the items before it.
//
// LATERAL is a reserved word in Postgres, but not here: a table named
// lateral keeps working (FROM lateral, FROM lateral l), because the
// keyword is only read when "(" or a function call follows it.
func (p *parser) lateralRef() (*FromItem, error) {
	t := p.cur()
	if t.kind != tIdent || t.text != "lateral" {
		return nil, nil
	}
	next := p.tokAt(1)
	switch {
	case next.kind == tOp && next.text == "(":
	case next.kind == tIdent && (p.peekOpAt(2, "(") ||
		(p.peekOpAt(2, ".") && p.tokAt(3).kind == tIdent && p.peekOpAt(4, "("))):
		// LATERAL f(...) or LATERAL schema.f(...): a function item.
		p.advance()
		it, err := p.tableRef()
		if err != nil {
			return nil, err
		}
		return &it, nil
	default:
		return nil, nil
	}
	p.advance() // lateral
	p.advance() // (
	// The body is parsed one subquery level down, as an expression
	// subquery is (subSelect): a derived table inside it may read the
	// items this item is lateral to, which do not exist when the
	// statement materializes its CTEs, so it must be marked InSub and
	// deferred to each run of the body (N-103).
	p.subDepth++
	st, err := p.queryExpr()
	p.subDepth--
	if err != nil {
		return nil, err
	}
	if err := p.expectOp(")"); err != nil {
		return nil, err
	}
	p.nDerived++
	it := &FromItem{Table: lateralTable + strconv.Itoa(p.nDerived), Lateral: true, FuncArgs: []Expr{&ExSub{Sel: st}}}
	if p.acceptKw("as") {
		if it.Alias, err = p.ident("an alias"); err != nil {
			return nil, err
		}
	} else if t := p.cur(); t.kind == tQIdent || (t.kind == tIdent && !noAlias[t.text]) {
		it.Alias, _ = p.ident("an alias")
	}
	if p.cur().kind == tOp && p.cur().text == "(" {
		if it.ColAliases, err = p.identList("a column alias"); err != nil {
			return nil, err
		}
	}
	return it, nil
}

// colRef parses a column reference: col or table.col.
func (p *parser) colRef() (ColRef, error) {
	first, err := p.ident("a column name")
	if err != nil {
		return ColRef{}, err
	}
	if !p.acceptOp(".") {
		return ColRef{Name: first}, nil
	}
	name, err := p.ident("a column name")
	if err != nil {
		return ColRef{}, err
	}
	if p.acceptOp(".") {
		// schema.table.column. Every user table lives in public, so that
		// qualifier drops; any other schema names nothing (deep-look D-52).
		col, err := p.ident("a column name")
		if err != nil {
			return ColRef{}, err
		}
		if first != "public" {
			return ColRef{}, serr.New(`schema "`+first+`" does not exist`, "column", first+"."+name+"."+col)
		}
		return ColRef{Table: name, Name: col}, nil
	}
	return ColRef{Table: first, Name: name}, nil
}

// itemEnd is the keywords that cannot follow a select item as a bare
// output alias; an alias spelled like one needs AS or double quotes.
var itemEnd = map[string]bool{
	"from": true, "where": true, "group": true, "having": true,
	"order": true, "limit": true, "offset": true, "union": true,
	"as": true, "for": true, "fetch": true, "intersect": true, "except": true,
	// Reserved in Postgres, so never a bare output name (NP-32). Each
	// can follow a FROM-less select list: INSERT ... SELECT 1, 2
	// RETURNING id, INSERT ... SELECT ... ON CONFLICT, and SELECT ...
	// WINDOW w AS (...). Without them the keyword became the last
	// item's alias and what followed was a syntax error.
	"returning": true, "on": true, "window": true,
}

// selectListItem parses one select-list entry: t.*, or an expression
// with an optional [AS] output alias.
func (p *parser) selectListItem() (SelectItem, error) {
	if t := p.cur(); (t.kind == tIdent || t.kind == tQIdent) && p.peekOpAt(1, ".") && p.peekOpAt(2, "*") {
		qual, err := p.ident("a table name")
		if err != nil {
			return SelectItem{}, err
		}
		p.advance() // .
		p.advance() // *
		return SelectItem{Col: ColRef{Table: qual}, Star: true}, nil
	}
	item, err := p.selectItem()
	if err != nil {
		return item, err
	}
	if p.acceptKw("as") {
		item.As, err = p.ident("an output name")
	} else if t := p.cur(); t.kind == tQIdent || (t.kind == tIdent && !itemEnd[t.text]) {
		item.As, err = p.ident("an output name")
	}
	return item, err
}

// selectItem parses one select-list or ORDER BY entry through the
// expression grammar, lowering the simple shapes — a column, an
// aggregate call, a literal (in ORDER BY an integer literal is a
// select-list position) — to their legacy item kinds; anything richer
// stays a general expression.
func (p *parser) selectItem() (SelectItem, error) {
	e, err := p.expression()
	if err != nil {
		return SelectItem{}, err
	}
	return lowerItem(e), nil
}

// lowerItem maps an expression to a select item, keeping the legacy
// shapes where they fit.
func lowerItem(e Expr) SelectItem {
	switch n := e.(type) {
	case *ExCol:
		return SelectItem{Col: n.Col}
	case *ExAgg:
		if !n.plainAgg() { // beyond the legacy shape: stays an expression
			return SelectItem{Ex: e}
		}
		return SelectItem{Agg: n.Fn, Col: n.Col, Star: n.Star}
	case *ExLit:
		if n.Typ != "" {
			// A literal that carries its type (B'0101' is bit, though its
			// value is '0'/'1' text) stays an expression, so the column is
			// described by that type rather than by the value's Go kind.
			return SelectItem{Ex: e}
		}
		name := n.Name
		if name == "" {
			name = "?column?"
		}
		return SelectItem{IsLit: true, Lit: n.Val, LitName: name}
	}
	return SelectItem{Ex: e}
}

// peekOp reports whether the token after the current one is op.
func (p *parser) peekOp(op string) bool { return p.peekOpAt(1, op) }

// peekOpAt reports whether the token n places ahead is op.
func (p *parser) peekOpAt(n int, op string) bool {
	if p.i+n >= len(p.toks) {
		return false
	}
	t := p.toks[p.i+n]
	return t.kind == tOp && t.text == op
}

// --- expressions ---

// boolExpr parses a condition (WHERE, ON, HAVING) through the
// expression grammar, then lowers it: AND/OR/NOT map to the legacy
// tree, simple comparisons become Pred leaves (keeping index pushdown
// and literal coercion), and everything else becomes a Cond leaf for
// the expression evaluator. allowAgg is set for HAVING, where an
// aggregate call may take a Pred leaf's item.
//
// An aggregate in WHERE or ON is not refused here: which query it
// belongs to depends on the columns it reads, which only the typing
// pass can resolve (N-105). In a subquery, where gs2.y < avg(gs.n) over
// the enclosing query's gs.n is that query's aggregate, a constant to
// the subquery, and Postgres runs it. The typing pass refuses a call of
// the condition's own level with Postgres's words (tscope.noAgg), and
// such a call is kept in a Cond leaf here, never lowered to a Pred: a
// Pred reads its item as a column, so a call that reached a WHERE's
// evaluation undetected (a tree the pass did not type) would compare
// the column's value, while a Cond fails on it (evalEx's ExAgg case).
func (p *parser) boolExpr(allowAgg bool) (BoolExpr, error) {
	e, err := p.expression()
	if err != nil {
		return nil, err
	}
	return lowerBool(e, allowAgg)
}

// lowerBool lowers a parsed condition (see boolExpr). aggItems lets an
// aggregate call be a Pred leaf's item (HAVING).
func lowerBool(e Expr, aggItems bool) (BoolExpr, error) {
	switch n := e.(type) {
	case *ExAnd:
		out := &And{Exprs: make([]BoolExpr, len(n.Exprs))}
		for i, sub := range n.Exprs {
			var err error
			if out.Exprs[i], err = lowerBool(sub, aggItems); err != nil {
				return nil, err
			}
		}
		return out, nil
	case *ExOr:
		out := &Or{Exprs: make([]BoolExpr, len(n.Exprs))}
		for i, sub := range n.Exprs {
			var err error
			if out.Exprs[i], err = lowerBool(sub, aggItems); err != nil {
				return nil, err
			}
		}
		return out, nil
	case *ExNot:
		sub, err := lowerBool(n.E, aggItems)
		if err != nil {
			return nil, err
		}
		return &Not{Expr: sub}, nil
	case *ExIsNull:
		if it, ok := simpleItem(n.E, aggItems); ok {
			op := OpIsNull
			if n.Not {
				op = OpIsNotNull
			}
			return &Pred{Item: it, Op: op}, nil
		}
		return &Cond{Ex: n}, nil
	case *ExCmp:
		lIt, lOK := simpleItem(n.L, aggItems)
		rIt, rOK := simpleItem(n.R, aggItems)
		lLit, lIsLit := n.L.(*ExLit)
		rLit, rIsLit := n.R.(*ExLit)
		switch {
		case lOK && rOK:
			r := rIt
			return &Pred{Item: lIt, Op: n.Op, RItem: &r}, nil
		case lOK && rIsLit:
			// x = NULL is legal SQL whose answer is NULL for every row,
			// so the query returns nothing, as in Postgres; it was a hard
			// error (deep-look D-22). It evaluates per row as a Cond,
			// which also keeps the NULL away from the planner's key
			// encoding.
			if rLit.Val == nil {
				return &Cond{Ex: n}, nil
			}
			return &Pred{Item: lIt, Op: n.Op, Val: rLit.Val}, nil
		case rOK && lIsLit && flippable(n.Op):
			if lLit.Val == nil {
				return &Cond{Ex: n}, nil
			}
			return &Pred{Item: rIt, Op: flip(n.Op), Val: lLit.Val}, nil
		}
		// Anything else — including WHERE 1 = 1 — evaluates per row.
		return &Cond{Ex: n}, nil
	}
	return &Cond{Ex: e}, nil
}

// simpleItem recognizes the operands the legacy Pred shape carries: a
// plain column, or an aggregate call when aggs is set (HAVING).
func simpleItem(e Expr, aggs bool) (SelectItem, bool) {
	switch n := e.(type) {
	case *ExCol:
		return SelectItem{Col: n.Col}, true
	case *ExAgg:
		if !aggs {
			break // stays in a Cond: see boolExpr
		}
		// Only a plain aggregate fits the legacy item: FILTER, an
		// in-call ORDER BY and string_agg's separator have no slot in
		// SelectItem, and converting dropped them silently — HAVING
		// count(*) FILTER (WHERE ...) > 1 counted every row (NP-24).
		if n.plainAgg() { // beyond the legacy shape: stays an expression
			return SelectItem{Agg: n.Fn, Col: n.Col, Star: n.Star}, true
		}
	}
	return SelectItem{}, false
}

// findAgg reports an aggregate call anywhere in an expression, not
// descending into subqueries (their aggregates are their own).
func findAgg(e Expr) AggFunc {
	found := AggNone
	walkExpr(e, func(sub Expr) bool {
		if _, isSub := sub.(*ExSub); isSub {
			return false
		}
		if a, ok := sub.(*ExAgg); ok && found == AggNone {
			found = a.Fn
		}
		return true
	})
	return found
}

// hasWindowExpr reports a window call anywhere in an expression, not
// descending into subqueries (their windows are their own).
func hasWindowExpr(e Expr) bool {
	found := false
	walkExpr(e, func(sub Expr) bool {
		if _, isSub := sub.(*ExSub); isSub {
			return false
		}
		if _, ok := sub.(*ExWindow); ok {
			found = true
		}
		return !found
	})
	return found
}

// flippable reports whether a comparison can mirror across its
// operands (the regex operators cannot).
func flippable(op PredOp) bool {
	switch op {
	case OpEQ, OpNE, OpLT, OpLE, OpGT, OpGE:
		return true
	}
	return false
}

// expression parses a full scalar/boolean expression: OR binds
// loosest, then AND, NOT, comparisons (with IS NULL, IN, ANY, and
// COLLATE postfixes), additive (+ - ||), multiplicative (* / %),
// unary sign, and the :: cast and [] subscript postfixes.
//
// Every nesting construct — parens, subqueries, CASE, function and
// list arguments — re-enters through here, so this single depth guard
// bounds them all. The one exception is NOT, which recurses inside
// exprNot without coming back through expression; exprNot guards
// itself.
func (p *parser) expression() (Expr, error) {
	if err := p.enter(); err != nil {
		return nil, err
	}
	defer p.leave()
	return p.exprOr()
}

func (p *parser) exprOr() (Expr, error) {
	e, err := p.exprAnd()
	if err != nil {
		return nil, err
	}
	d := p.lastDepth
	for p.acceptKw("or") {
		r, err := p.exprAnd()
		if err != nil {
			return nil, err
		}
		// OR is n-ary, so a long OR chain stays shallow: appending
		// deepens the node only if the new term is deeper than the rest.
		if or, ok := e.(*ExOr); ok {
			or.Exprs = append(or.Exprs, r)
			d = max(d, p.lastDepth+1)
		} else {
			e = &ExOr{Exprs: []Expr{e, r}}
			d = max(d, p.lastDepth) + 1
		}
	}
	return e, p.done(d)
}

func (p *parser) exprAnd() (Expr, error) {
	e, err := p.exprNot()
	if err != nil {
		return nil, err
	}
	d := p.lastDepth
	for p.acceptKw("and") {
		r, err := p.exprNot()
		if err != nil {
			return nil, err
		}
		if and, ok := e.(*ExAnd); ok { // n-ary: see exprOr
			and.Exprs = append(and.Exprs, r)
			d = max(d, p.lastDepth+1)
		} else {
			e = &ExAnd{Exprs: []Expr{e, r}}
			d = max(d, p.lastDepth) + 1
		}
	}
	return e, p.done(d)
}

func (p *parser) exprNot() (Expr, error) {
	if p.acceptKw("not") {
		// NOT chains recurse here directly, bypassing expression's
		// depth guard, so each NOT counts its own level.
		if err := p.enter(); err != nil {
			return nil, err
		}
		defer p.leave()
		e, err := p.exprNot()
		if err != nil {
			return nil, err
		}
		return &ExNot{E: e}, p.done(p.lastDepth + 1)
	}
	return p.exprCmp()
}

// exprCmp parses an additive expression followed by comparison-level
// postfixes: COLLATE (parsed and ignored), IS [NOT] NULL, [NOT] IN
// (...), and one comparison operator — plain or OPERATOR-qualified —
// whose right side may be ANY(...).
func (p *parser) exprCmp() (Expr, error) {
	e, err := p.exprOther()
	if err != nil {
		return nil, err
	}
	// d is e's tree depth; every postfix below wraps e, so it grows by
	// one (or by the depth of the operands the postfix parsed, if more).
	d := p.lastDepth
	for {
		switch {
		case p.acceptKw("collate"):
			if _, err := p.ident("a collation name"); err != nil {
				return nil, err
			}
			if p.acceptOp(".") {
				if _, err := p.ident("a collation name"); err != nil {
					return nil, err
				}
			}
		case p.acceptKw("is"):
			not := p.acceptKw("not")
			switch {
			case p.acceptKw("null"), p.acceptKw("unknown"):
				// IS UNKNOWN is IS NULL for a boolean.
				e = &ExIsNull{E: e, Not: not}
				d++
			case p.acceptKw("true"), p.acceptKw("false"):
				e = isTruth(e, p.toks[p.i-1].text == "true", not)
				d += 3
			case p.acceptKw("distinct"):
				if err := p.expectKw("from"); err != nil {
					return nil, err
				}
				r, err := p.exprOther()
				if err != nil {
					return nil, err
				}
				e = isDistinct(e, r, not)
				d = max(d, p.lastDepth) + 3
			default:
				return nil, p.unexpected("NULL, TRUE, FALSE, UNKNOWN or DISTINCT FROM after IS")
			}
		case p.cur().kind == tIdent && p.cur().text == "in" && isRow(e):
			p.advance()
			r, err := p.rowInTail(e.(*exRow), false)
			if err != nil {
				return nil, err
			}
			e, d = r, d+4
		case p.cur().kind == tIdent && p.cur().text == "not" &&
			p.tokAt(1).kind == tIdent && p.tokAt(1).text == "in" && isRow(e):
			p.advance()
			p.advance()
			r, err := p.rowInTail(e.(*exRow), true)
			if err != nil {
				return nil, err
			}
			e, d = r, d+5
		case p.cur().kind == tIdent && p.cur().text == "in":
			p.advance()
			var r Expr
			nested, err := p.measure(func() (err error) { r, err = p.inTail(e, false); return err })
			if err != nil {
				return nil, err
			}
			e, d = r, max(d, nested)+1
		case p.cur().kind == tIdent && p.cur().text == "not" &&
			p.tokAt(1).kind == tIdent && p.tokAt(1).text == "in":
			p.advance()
			p.advance()
			var r Expr
			nested, err := p.measure(func() (err error) { r, err = p.inTail(e, true); return err })
			if err != nil {
				return nil, err
			}
			e, d = r, max(d, nested)+2 // NOT IN wraps in a negation too
		case p.cur().kind == tIdent && (p.cur().text == "like" || p.cur().text == "ilike"):
			ilike := p.cur().text == "ilike"
			p.advance()
			var r Expr
			nested, err := p.measure(func() (err error) { r, err = p.likeTail(e, ilike, false); return err })
			if err != nil {
				return nil, err
			}
			e, d = r, max(d, nested)+2
		case p.cur().kind == tIdent && p.cur().text == "not" &&
			p.tokAt(1).kind == tIdent && (p.tokAt(1).text == "like" || p.tokAt(1).text == "ilike"):
			ilike := p.tokAt(1).text == "ilike"
			p.advance()
			p.advance()
			var r Expr
			nested, err := p.measure(func() (err error) { r, err = p.likeTail(e, ilike, true); return err })
			if err != nil {
				return nil, err
			}
			e, d = r, max(d, nested)+2
		case p.cur().kind == tIdent && p.cur().text == "between":
			p.advance()
			var r Expr
			nested, err := p.measure(func() (err error) { r, err = p.betweenTail(e, false); return err })
			if err != nil {
				return nil, err
			}
			e, d = r, max(d, nested)+2 // lowered to an AND of two comparisons
		case p.cur().kind == tIdent && p.cur().text == "not" &&
			p.tokAt(1).kind == tIdent && p.tokAt(1).text == "between":
			p.advance()
			p.advance()
			var r Expr
			nested, err := p.measure(func() (err error) { r, err = p.betweenTail(e, true); return err })
			if err != nil {
				return nil, err
			}
			e, d = r, max(d, nested)+3
		default:
			op, ok, err := p.cmpOp()
			if err != nil {
				return nil, err
			}
			if !ok {
				return e, p.done(d)
			}
			if t := p.cur(); t.kind == tIdent && (t.text == "any" || t.text == "all") && p.peekOp("(") {
				all := t.text == "all"
				p.advance() // any / all
				p.advance() // (
				var r Expr
				nested, err := p.measure(func() error {
					if c := p.cur(); c.kind == tIdent && c.text == "select" {
						p.advance()
						st, err := p.subSelect()
						if err != nil {
							return err
						}
						r = &ExSub{Sel: st.(*Select)}
						return nil
					}
					var err error
					r, err = p.expression()
					return err
				})
				if err != nil {
					return nil, err
				}
				if err := p.expectOp(")"); err != nil {
					return nil, err
				}
				e = &ExAny{Op: op, L: e, R: r, All: all}
				d = max(d, nested+1) + 1 // the subquery node sits above its body
				if err := p.done(d); err != nil {
					return nil, err
				}
				continue
			}
			r, err := p.exprOther()
			if err != nil {
				return nil, err
			}
			if isRow(e) || isRow(r) {
				if e, err = rowCompare(op, e, r); err != nil {
					return nil, err
				}
				d = max(d, p.lastDepth) + 3
				break
			}
			e = &ExCmp{Op: op, L: e, R: r}
			d = max(d, p.lastDepth) + 1
		}
		// Refuse as soon as a chain passes the bound, not at its end: a
		// million-term chain should cost one check per term, and the tree
		// it would build is exactly what must never exist.
		if err := p.done(d); err != nil {
			return nil, err
		}
	}
}

// inTail parses what follows [NOT] IN: a value list, or a subquery —
// which lowers to the ANY machinery (e IN (SELECT ...) is exactly
// e = ANY (SELECT ...), and NOT IN is its three-valued negation).
func (p *parser) inTail(e Expr, not bool) (Expr, error) {
	if p.cur().kind == tOp && p.cur().text == "(" &&
		p.tokAt(1).kind == tIdent && p.tokAt(1).text == "select" {
		p.advance() // (
		p.advance() // select
		st, err := p.subSelect()
		if err != nil {
			return nil, err
		}
		if err := p.expectOp(")"); err != nil {
			return nil, err
		}
		var out Expr = &ExAny{Op: OpEQ, L: e, R: &ExSub{Sel: st.(*Select)}}
		if not {
			out = &ExNot{E: out}
		}
		return out, nil
	}
	list, err := p.exprList()
	if err != nil {
		return nil, err
	}
	return &ExIn{E: e, List: list, Not: not}, nil
}

// likeTail parses what follows [NOT] LIKE / [NOT] ILIKE: the pattern
// (an additive expression, so `col LIKE '%' || $1 || '%'` composes)
// and an optional ESCAPE clause, which rewrites the pattern through
// like_escape as Postgres's grammar does (like_escape.go, N-136). It
// used to accept only the default backslash.
func (p *parser) likeTail(e Expr, ilike, not bool) (Expr, error) {
	r, err := p.exprOther()
	if err != nil {
		return nil, err
	}
	if p.acceptKw("escape") {
		esc, err := p.exprOther()
		if err != nil {
			return nil, err
		}
		if r, err = likeEscapeExpr(r, esc); err != nil {
			return nil, err
		}
	}
	op := OpLike
	switch {
	case ilike && not:
		op = OpNotILike
	case ilike:
		op = OpILike
	case not:
		op = OpNotLike
	}
	return &ExCmp{Op: op, L: e, R: r}, nil
}

// betweenTail parses what follows [NOT] BETWEEN [SYMMETRIC]: the two
// bounds separated by AND.
//
// When the operands it would duplicate are plain columns or literals,
// the form desugars to the comparisons it is defined as, so the planner
// still sees ExCmp leaves it can push into an index range scan, and
// evaluation, parameter binding, and CHECK validation see plain
// ExAnd/ExOr/ExCmp trees:
//
//	x BETWEEN a AND b      ->  x >= a AND x <= b
//	x NOT BETWEEN a AND b  ->  x < a OR x > b
//	SYMMETRIC              ->  in-range against (a,b) OR (b,a)
//
// Any other operand becomes one ExBetween node instead. Desugaring
// references x twice (four times, and a and b twice each, under
// SYMMETRIC); duplicating a leaf costs nothing, but duplicating a
// subtree multiplies the logical tree per nesting level — a chain of
// BETWEEN SYMMETRIC grew 4^N — and evaluates a volatile operand
// (nextval) once per reference (NP-11).
//
// Both bounds parse at the additive level (like likeTail's pattern):
// the separating AND must stay the boolean AND, exactly Postgres's
// b_expr restriction.
func (p *parser) betweenTail(e Expr, not bool) (Expr, error) {
	sym := p.acceptKw("symmetric")
	if !sym {
		p.acceptKw("asymmetric") // the explicit spelling of the default
	}
	lo, err := p.exprOther()
	if err != nil {
		return nil, err
	}
	if err := p.expectKw("and"); err != nil {
		return nil, err
	}
	hi, err := p.exprOther()
	if err != nil {
		return nil, err
	}
	// Only e is duplicated by the asymmetric forms; SYMMETRIC also
	// repeats both bounds.
	if !dupSafe(e) || (sym && (!dupSafe(lo) || !dupSafe(hi))) {
		return &ExBetween{E: e, Lo: lo, Hi: hi, Not: not, Sym: sym}, nil
	}
	// inRange is the ordered form: e >= lo AND e <= hi.
	inRange := func(lo, hi Expr) Expr {
		return &ExAnd{Exprs: []Expr{
			&ExCmp{Op: OpGE, L: e, R: lo},
			&ExCmp{Op: OpLE, L: e, R: hi},
		}}
	}
	if sym {
		// SYMMETRIC tries both bound orders. Its negation wraps ExNot
		// rather than distributing De Morgan by hand — three-valued NOT
		// gives the same NULL behavior either way.
		var out Expr = &ExOr{Exprs: []Expr{inRange(lo, hi), inRange(hi, lo)}}
		if not {
			out = &ExNot{E: out}
		}
		return out, nil
	}
	if not {
		// Spelled as the definition (x < lo OR x > hi) rather than
		// NOT(AND): identical semantics, one less node to evaluate.
		return &ExOr{Exprs: []Expr{
			&ExCmp{Op: OpLT, L: e, R: lo},
			&ExCmp{Op: OpGT, L: e, R: hi},
		}}, nil
	}
	return inRange(lo, hi), nil
}

// dupSafe reports whether a parsed operand may be referenced more than
// once by a desugaring: a column reference or a literal (placeholders
// included) is a leaf, so sharing it cannot multiply the tree, and
// reading it twice has no side effect.
func dupSafe(e Expr) bool {
	switch e.(type) {
	case *ExCol, *ExLit:
		return true
	}
	return false
}

// exprList parses "( expr [, expr]* )".
func (p *parser) exprList() ([]Expr, error) {
	if err := p.expectOp("("); err != nil {
		return nil, err
	}
	var out []Expr
	for {
		e, err := p.expression()
		if err != nil {
			return nil, err
		}
		out = append(out, e)
		if !p.acceptOp(",") {
			break
		}
	}
	return out, p.expectOp(")")
}

// exprOther parses Postgres's "any other operator" level: || and the
// jsonb accessors (-> ->> #> #>>). Postgres puts it below + and - and
// above the comparisons (and LIKE, BETWEEN, IN), so 2 || 3 + 4 is
// 2 || (3 + 4) = '27'. It used to share the additive level, which read
// that as (2 || 3) + 4 and failed (deep-look D-22). One level for all of
// them keeps chains like j->'a'->>'b' and j->'a' || j->'b'
// left-associative.
func (p *parser) exprOther() (Expr, error) {
	e, err := p.exprAdd()
	if err != nil {
		return nil, err
	}
	d := p.lastDepth
	for {
		t := p.cur()
		if t.kind != tOp {
			return e, p.done(d)
		}
		switch t.text {
		case "||", "->", "->>", "#>", "#>>",
			"&", "|", "#", "<<", ">>": // bitwise, on integers and bit strings (N-053)
		default:
			return e, p.done(d)
		}
		p.advance()
		r, err := p.exprAdd()
		if err != nil {
			return nil, err
		}
		e = &ExArith{Op: t.text, L: e, R: r}
		d = max(d, p.lastDepth) + 1
		if err := p.done(d); err != nil { // per term: see exprCmp
			return nil, err
		}
	}
}

// exprAdd parses the additive level: binary + and -.
func (p *parser) exprAdd() (Expr, error) {
	e, err := p.exprMul()
	if err != nil {
		return nil, err
	}
	d := p.lastDepth
	for {
		t := p.cur()
		if t.kind != tOp {
			return e, p.done(d)
		}
		switch t.text {
		case "+", "-":
		default:
			return e, p.done(d)
		}
		p.advance()
		r, err := p.exprMul()
		if err != nil {
			return nil, err
		}
		e = &ExArith{Op: t.text, L: e, R: r}
		d = max(d, p.lastDepth) + 1
		if err := p.done(d); err != nil { // per term: see exprCmp
			return nil, err
		}
	}
}

func (p *parser) exprMul() (Expr, error) {
	e, err := p.exprPow()
	if err != nil {
		return nil, err
	}
	d := p.lastDepth
	for {
		t := p.cur()
		if t.kind != tOp || (t.text != "*" && t.text != "/" && t.text != "%") {
			return e, p.done(d)
		}
		p.advance()
		r, err := p.exprPow()
		if err != nil {
			return nil, err
		}
		e = &ExArith{Op: t.text, L: e, R: r}
		d = max(d, p.lastDepth) + 1
		if err := p.done(d); err != nil { // per term: see exprCmp
			return nil, err
		}
	}
}

// exprPow parses the exponentiation level: binary ^ (N-057). Postgres
// puts it between the multiplicative operators and unary minus, and
// makes it left-associative:
//
//	2 * 3 ^ 2    is 2 * (3 ^ 2) = 18
//	2 ^ 3 ^ 2    is (2 ^ 3) ^ 2 = 64, not 2 ^ 9
//	-2 ^ 2       is (-2) ^ 2 = 4: the sign binds tighter
//
// The operator is power() under another name (typer.arith types it,
// arith evaluates it through powerOp), but it stays an ExArith so the
// output column is ?column? as in Postgres, not "power".
func (p *parser) exprPow() (Expr, error) {
	e, err := p.exprUnary()
	if err != nil {
		return nil, err
	}
	d := p.lastDepth
	for {
		t := p.cur()
		if t.kind != tOp || t.text != "^" {
			return e, p.done(d)
		}
		p.advance()
		r, err := p.exprUnary()
		if err != nil {
			return nil, err
		}
		e = &ExArith{Op: "^", L: e, R: r}
		d = max(d, p.lastDepth) + 1
		if err := p.done(d); err != nil { // per term: see exprCmp
			return nil, err
		}
	}
}

func (p *parser) exprUnary() (Expr, error) {
	t := p.cur()
	if t.kind == tOp && (t.text == "-" || t.text == "+") {
		// A signed number folds to a literal, which then takes postfix
		// operators like any primary: -1::int is a cast of -1. (Postgres
		// binds :: tighter than unary minus, -(1::int), which is the same
		// value for every number.) The fold used to return before the
		// postfix loop, so -1::int was a syntax error (deep-look D-22).
		if p.tokAt(1).kind == tNumber {
			v, err := p.literal()
			if err != nil {
				return nil, err
			}
			e, err := p.postfixLoop(&ExLit{Val: v}, 1)
			if c, ok := e.(*ExCast); ok && t.text == "-" {
				// Named as Postgres's -(1::int) is: ?column? (N-087).
				c.SignFold = true
			}
			return e, err
		}
		// Any other operand becomes 0 - E (or passes through for unary
		// +). The operand is itself a unary expression, so signs repeat:
		// - - 1 and 1+-+1 parse as in Postgres (they were syntax errors).
		// Each sign recurses, so each counts a level of nesting.
		p.advance()
		if err := p.enter(); err != nil {
			return nil, err
		}
		defer p.leave()
		e, err := p.exprUnary()
		if err != nil {
			return nil, err
		}
		if t.text == "-" {
			return &ExArith{Op: "-", L: &ExLit{Val: int64(0)}, R: e}, p.done(p.lastDepth + 1)
		}
		return e, nil
	}
	if t.kind == tOp && t.text == "~" {
		// Bitwise NOT (N-053): ~5, ~B'1100'. Read as the operator "~"
		// with a placeholder left operand, as unary minus reads as 0 - E;
		// binary ~ (regex match) is a predicate and never reaches here.
		p.advance()
		if err := p.enter(); err != nil {
			return nil, err
		}
		defer p.leave()
		e, err := p.exprUnary()
		if err != nil {
			return nil, err
		}
		return &ExArith{Op: "~", L: &ExLit{Val: int64(0)}, R: e}, p.done(p.lastDepth + 1)
	}
	return p.exprPostfix()
}

func (p *parser) exprPostfix() (Expr, error) {
	e, err := p.exprPrimary()
	if err != nil {
		return nil, err
	}
	return p.postfixLoop(e, p.lastDepth)
}

// postfixLoop applies the :: cast and [] subscript postfixes to e, a
// tree of depth d.
func (p *parser) postfixLoop(e Expr, d int) (Expr, error) {
	for {
		switch {
		case p.cur().kind == tIdent && p.cur().text == "at" &&
			p.tokAt(1).kind == tIdent && p.tokAt(1).text == "time" &&
			p.tokAt(2).kind == tIdent && p.tokAt(2).text == "zone":
			// x AT TIME ZONE z is timezone(z, x) (deep-look D-53).
			p.i += 3
			zone, err := p.exprPrimary()
			if err != nil {
				return nil, err
			}
			e = &ExFunc{Name: "timezone", Args: []Expr{zone, e}}
			d = max(d, p.lastDepth) + 1
		case p.acceptOp("::"):
			typ, err := p.castType()
			if err != nil {
				return nil, err
			}
			e = &ExCast{E: e, Type: typ}
			d++
		case p.acceptOp("["):
			idx, err := p.expression()
			if err != nil {
				return nil, err
			}
			if err := p.expectOp("]"); err != nil {
				return nil, err
			}
			e = &ExIndex{E: e, Idx: idx}
			d = max(d, p.lastDepth) + 1
		default:
			return e, p.done(d)
		}
		if err := p.done(d); err != nil { // per postfix: see exprCmp
			return nil, err
		}
	}
}

// castType parses [schema.]name[[]]; the schema qualifier drops, a
// trailing [] is kept on the name.
func (p *parser) castType() (string, error) {
	name, err := p.ident("a type name")
	if err != nil {
		return "", err
	}
	if p.acceptOp(".") {
		if name, err = p.ident("a type name"); err != nil {
			return "", err
		}
	}
	switch name {
	case "double":
		p.acceptKw("precision")
		name = "float8"
	case "character":
		if p.acceptKw("varying") {
			name = "varchar"
		} else {
			name = "char"
		}
	case "char":
		// char varying is varchar too, as in Postgres (N-159). It read
		// as char, leaving "varying" to be taken for a column alias.
		if p.acceptKw("varying") {
			name = "varchar"
		}
	}
	// float(p) is real for 1-24 bits of precision and double precision
	// for 25-53, Postgres's rule (also regtypes.go's, for regtype
	// input), and anything else is refused with Postgres's wording.
	// bytdb has one float type, so p only decides the name a column
	// takes, float4 or float8; it used to parse as an ignored modifier,
	// any p, always float8 (N-159).
	if name == "float" && p.acceptOp("(") {
		t := p.cur()
		prec, err := strconv.Atoi(t.text)
		if t.kind != tNumber || err != nil {
			return "", p.unexpected("a precision")
		}
		p.advance()
		if err := p.expectOp(")"); err != nil {
			return "", err
		}
		switch {
		case prec < 1:
			return "", serr.New("precision for type float must be at least 1 bit")
		case prec > 53:
			return "", serr.New("precision for type float must be less than 54 bits")
		case prec <= 24:
			name = "float4"
		default:
			name = "float8"
		}
	}
	// interval's modifiers (N-053) apply too: '1 day 02:30'::interval
	// hour is 1 day 02:00:00. They ride in the type string the same way,
	// spelled as format_type spells them.
	// bit(n) and bit varying(n) apply their lengths, padding or
	// truncating (N-053); a bare ::bit is bit(1), a bare ::varbit
	// unlimited. The type string is "bit(n)" or "varbit(n)".
	if name == "bit" || name == "varbit" {
		varying := name == "varbit" || p.acceptKw("varying")
		n, err := p.bitLength()
		if err != nil {
			return "", err
		}
		return bitCastType(varying, n), nil
	}
	if name == "interval" {
		tm, err := p.intervalMods()
		if err != nil {
			return "", err
		}
		if p.acceptOp("[") {
			return "", serr.New("array casts are not supported", "type", "interval[]")
		}
		return intervalCastType(tm), nil
	}
	// numeric(p, s) is the one modifier a cast applies (N-048): the
	// cast rounds to the scale and refuses an overflow, which is how
	// SQL rounds money (avg(x)::numeric(10,2)). It rides in the type
	// string as "numeric(p,s)", which castVal and castColType read back,
	// so ExCast needs no new field. decimal and dec are numeric.
	if numericTypeNames[name] {
		prec, scale, err := p.numericMods()
		if err != nil {
			return "", err
		}
		if p.acceptOp("[") {
			return "", serr.New("array casts are not supported", "type", "numeric[]")
		}
		if prec == 0 {
			return "numeric", nil
		}
		return fmt.Sprintf("numeric(%d,%d)", prec, scale), nil
	}
	// The other modifiers — varchar(10), timestamp(3) — parse and are
	// not applied: a cast converts to the base type (deep-look D-52;
	// docs/gotchas.md lists it).
	if p.acceptOp("(") {
		for {
			if p.cur().kind != tNumber {
				return "", p.unexpected("a type modifier")
			}
			p.advance()
			if !p.acceptOp(",") {
				break
			}
		}
		if err := p.expectOp(")"); err != nil {
			return "", err
		}
	}
	// timestamp/time WITH|WITHOUT TIME ZONE: with time zone names
	// timestamptz, without (or neither) timestamp, the kind without a
	// zone (N-124).
	if name == "timestamp" || name == "time" {
		with := p.acceptKw("with")
		if with || p.acceptKw("without") {
			if err := p.expectKw("time"); err != nil {
				return "", err
			}
			if err := p.expectKw("zone"); err != nil {
				return "", err
			}
		}
		// timestamp with time zone is timestamptz, the name its column
		// takes too, as in Postgres (N-087).
		if with && name == "timestamp" {
			name = "timestamptz"
		}
	}
	if p.acceptOp("[") {
		if err := p.expectOp("]"); err != nil {
			return "", err
		}
		name += "[]"
	}
	return name, nil
}

// exprPrimary parses one primary and records its tree depth: one more
// than the deepest expression parsed inside it (its arguments, list
// elements, CASE arms, subquery body), or 1 for a leaf.
func (p *parser) exprPrimary() (Expr, error) {
	var e Expr
	nested, err := p.measure(func() (err error) { e, err = p.primary(); return err })
	if err != nil {
		return nil, err
	}
	return e, p.done(nested + 1)
}

func (p *parser) primary() (Expr, error) {
	// Folded zero-argument system functions: version(), ...
	if v, name, ok, err := p.sysFuncCall(); err != nil {
		return nil, err
	} else if ok {
		return &ExLit{Val: v, Name: name}, nil
	}
	// pg_catalog.name(...) is the built-in itself, so the qualifier
	// drops here, before the checks below that look at a bare name:
	// aggregates, window functions and the SQL special forms. Only the
	// generic call path further down dropped it before, so
	// pg_catalog.string_agg(x, ', '), which psql 17's \dAf sends, was
	// read as an unknown scalar function, and pg_catalog.count(*) was a
	// syntax error (N-091). Postgres accepts both, and
	// pg_catalog.row_number() OVER (...).
	if c := p.cur(); c.kind == tIdent && c.text == "pg_catalog" && p.peekOpAt(1, ".") &&
		p.tokAt(2).kind == tIdent && p.peekOpAt(3, "(") {
		p.i += 2 // pg_catalog and '.'; cur is now the bare name
	}
	t := p.cur()
	if t.kind == tBits {
		// B'0101' / X'1F': a bit constant of exactly its own length.
		p.advance()
		bits, err := bytdb.ParseBits(t.text)
		if err != nil {
			return nil, err
		}
		return &ExLit{Val: bits, Typ: bytdb.TBit}, nil
	}
	if t.kind == tNumber || t.kind == tString || t.kind == tParam ||
		(t.kind == tIdent && (t.text == "true" || t.text == "false" || t.text == "null")) {
		v, err := p.literal()
		return &ExLit{Val: v}, err
	}
	if t.kind == tOp && t.text == "(" {
		p.advance()
		if c := p.cur(); c.kind == tIdent && c.text == "select" {
			p.advance()
			st, err := p.subSelect()
			if err != nil {
				return nil, err
			}
			if err := p.expectOp(")"); err != nil {
				return nil, err
			}
			return &ExSub{Sel: st.(*Select)}, nil
		}
		e, err := p.expression()
		if err != nil {
			return nil, err
		}
		if p.acceptOp(",") {
			// A row constructor, (a, b): only comparisons and IN take
			// one, and exprCmp lowers it away there (deep-look D-52).
			row := &exRow{Elems: []Expr{e}}
			for {
				el, err := p.expression()
				if err != nil {
					return nil, err
				}
				row.Elems = append(row.Elems, el)
				if !p.acceptOp(",") {
					break
				}
			}
			return row, p.expectOp(")")
		}
		return e, p.expectOp(")")
	}
	if t.kind == tIdent && t.text == "cast" && p.peekOp("(") {
		// CAST(x AS t), the standard spelling of x::t.
		p.advance()
		p.advance()
		e, err := p.expression()
		if err != nil {
			return nil, err
		}
		if err := p.expectKw("as"); err != nil {
			return nil, err
		}
		typ, err := p.castType()
		if err != nil {
			return nil, err
		}
		return &ExCast{E: e, Type: typ}, p.expectOp(")")
	}
	if e, ok, err := p.typedLiteral(); ok || err != nil {
		return e, err
	}
	if t.kind == tIdent && t.text == "case" {
		p.advance()
		return p.caseExpr()
	}
	// The parenthesis-free SQL date/time keywords, lowered to their
	// function forms (now() and current_date) before the column-ref
	// fallback would misread them as column names.
	if t.kind == tIdent && !p.peekOp("(") {
		switch t.text {
		case "current_timestamp":
			p.advance()
			return &ExFunc{Name: "now"}, nil
		case "localtimestamp":
			// The session's wall clock, a timestamp without time zone:
			// now()::timestamp, UTC's clock here (N-124). Named after the
			// keyword, as Postgres names the column.
			p.advance()
			return &ExCast{E: &ExFunc{Name: "now"}, Type: "timestamp", From: bytdb.TTimestamp, Func: "localtimestamp"}, nil
		case "current_date":
			p.advance()
			return &ExFunc{Name: "current_date"}, nil
		}
	}
	if t.kind == tIdent && t.text == "array" && p.peekOp("[") {
		p.advance() // array
		p.advance() // [
		arr := &ExArray{}
		if !p.acceptOp("]") {
			for {
				el, err := p.expression()
				if err != nil {
					return nil, err
				}
				arr.Elems = append(arr.Elems, el)
				if !p.acceptOp(",") {
					break
				}
			}
			if err := p.expectOp("]"); err != nil {
				return nil, err
			}
		}
		return arr, nil
	}
	if t.kind == tIdent && aggNames[t.text] != AggNone && p.peekOp("(") {
		fn := aggNames[t.text]
		p.advance() // function name
		p.advance() // (
		agg := &ExAgg{Fn: fn}
		var err error
		if p.acceptKw("distinct") {
			agg.Distinct = true
		} else {
			p.acceptKw("all") // the default
		}
		if fn == AggCount && !agg.Distinct && p.acceptOp("*") {
			agg.Star = true
		} else {
			e, err := p.expression()
			if err != nil {
				return nil, err
			}
			if c, ok := e.(*ExCol); ok {
				agg.Col = c.Col
			} else {
				agg.Arg = e
			}
		}
		// string_agg(x, delimiter [ORDER BY ...]); any aggregate takes
		// an ORDER BY, which only string_agg and array_agg observe —
		// deep-look D-53.
		if fn == AggStringAgg {
			if err := p.expectOp(","); err != nil {
				return nil, err
			}
			if agg.Sep, err = p.expression(); err != nil {
				return nil, err
			}
		}
		if p.cur().kind == tIdent && p.cur().text == "order" {
			p.advance()
			if err := p.expectKw("by"); err != nil {
				return nil, err
			}
			for {
				e, err := p.expression()
				if err != nil {
					return nil, err
				}
				o := OrderItem{SelectItem: SelectItem{Ex: e}}
				if p.acceptKw("desc") {
					o.Desc = true
				} else {
					p.acceptKw("asc")
				}
				if o.Nulls, err = p.nullsOrder(); err != nil {
					return nil, err
				}
				agg.OrderBy = append(agg.OrderBy, o)
				if !p.acceptOp(",") {
					break
				}
			}
		}
		if err := p.expectOp(")"); err != nil {
			return nil, err
		}
		if p.cur().kind == tIdent && p.cur().text == "filter" && p.peekOp("(") {
			p.advance() // filter
			p.advance() // (
			if err := p.expectKw("where"); err != nil {
				return nil, err
			}
			if agg.Filter, err = p.expression(); err != nil {
				return nil, err
			}
			if err := p.expectOp(")"); err != nil {
				return nil, err
			}
		}
		if p.cur().kind == tIdent && p.cur().text == "over" {
			// A window's FILTER runs per frame row: an aggregate there
			// has no group to belong to.
			if agg.Filter != nil && findAgg(agg.Filter) != AggNone {
				return nil, serr.New("aggregate functions are not allowed in FILTER")
			}
			if len(agg.OrderBy) > 0 {
				return nil, serr.New("aggregate ORDER BY is not implemented for window functions")
			}
			// Every aggregate runs as a window, FILTER included (N-104):
			// the frame code feeds each frame's rows to the same
			// accumulator a group uses. An ORDER BY inside the call is
			// refused above, with Postgres's own wording.
			for _, e := range []Expr{agg.Arg, agg.Sep, agg.Filter} {
				if e != nil && hasWindowExpr(e) {
					return nil, serr.New("window function calls cannot be nested")
				}
			}
			// An aggregate directly inside a window aggregate is legal —
			// SUM(SUM(x)) OVER (...) aggregates the groups' sums — so the
			// nesting check waits until OVER is ruled out. (Deeper
			// nesting inside that inner aggregate is caught at resolve.)
			// DISTINCT in an aggregate window dedups within each row's
			// frame — a bytdb extension (Postgres does not implement it;
			// DuckDB does).
			w := &ExWindow{Agg: agg.Fn, Arg: agg.Arg, Star: agg.Star, Distinct: agg.Distinct,
				Sep: agg.Sep, Filter: agg.Filter}
			if agg.Arg == nil && !agg.Star {
				w.Arg = &ExCol{Col: agg.Col}
			}
			return p.windowOver(w)
		}
		// An aggregate inside this call's argument, delimiter, ORDER BY
		// or FILTER is refused by the typing pass, not here: Postgres
		// refuses it only when it belongs to the same query level as
		// this call (sum(max(x)), "aggregate function calls cannot be
		// nested"; in FILTER, "not allowed in FILTER"). One over an
		// enclosing query's columns is that query's, a constant here:
		// (select sum(t2.y + max(t.n)) from t2) runs (N-105,
		// typer.aggNesting). accumFor still refuses any that reaches it.
		return agg, nil
	}
	// Window-only functions: the ranking family (row_number/rank/
	// dense_rank, no arguments) and the value family (lag/lead/
	// first_value/last_value/nth_value, which surface another row of
	// the partition). Both require an OVER clause; winArity validates
	// argument counts here so the executor can trust the AST shape.
	if t.kind == tIdent && winNames[t.text] != WinNone && p.peekOp("(") {
		fn := winNames[t.text]
		name := t.text
		p.advance() // name
		p.advance() // (
		var args []Expr
		if !p.acceptOp(")") {
			for {
				a, err := p.expression()
				if err != nil {
					return nil, err
				}
				args = append(args, a)
				if !p.acceptOp(",") {
					break
				}
			}
			if err := p.expectOp(")"); err != nil {
				return nil, err
			}
		}
		lo, hi := winArity(fn)
		if len(args) < lo || len(args) > hi {
			return nil, serr.New("wrong number of arguments for window function",
				"function", name, "got", strconv.Itoa(len(args)),
				"want", strconv.Itoa(lo)+".."+strconv.Itoa(hi))
		}
		for _, a := range args {
			if hasWindowExpr(a) {
				return nil, serr.New("window function calls cannot be nested")
			}
		}
		w := &ExWindow{Win: fn}
		// Positional meaning is per-family: LAG/LEAD are (value, offset,
		// default); NTH_VALUE is (value, n) with n riding in Offset.
		if len(args) > 0 {
			w.Arg = args[0]
		}
		if len(args) > 1 {
			w.Offset = args[1]
		}
		if len(args) > 2 {
			w.Default = args[2]
		}
		return p.windowOver(w)
	}
	if t.kind == tIdent && p.peekOp("(") {
		if e, ok, err := p.sqlFuncForm(t.text); ok || err != nil {
			return e, err
		}
		name := t.text
		p.advance()
		return p.funcCall(name)
	}
	if t.kind == tQIdent && p.peekOp("(") {
		// A quoted function name: "int8"(x), or "numeric"(x) for a type
		// whose name is a keyword and so cannot be called unquoted. A
		// quoted name is never one of the SQL forms (extract, trim,
		// position ...), which are keywords, so it goes straight to the
		// call; its case is kept, so "Now"() names no function, as in
		// Postgres.
		p.advance()
		return p.funcCall(t.text)
	}
	if (t.kind == tIdent || t.kind == tQIdent) && p.peekOpAt(1, ".") &&
		(p.tokAt(2).kind == tIdent || p.tokAt(2).kind == tQIdent) && p.peekOpAt(3, "(") {
		// A schema-qualified function call; the schema drops.
		name := p.tokAt(2).text
		p.i += 3
		return p.funcCall(name)
	}
	if t.kind == tIdent || t.kind == tQIdent {
		col, err := p.colRef()
		return &ExCol{Col: col}, err
	}
	return nil, p.unexpected("an expression")
}

// funcCall parses the argument list of name(...); the caller has
// consumed the name, cur is '('. An argument may itself be a bare
// subquery — the ARRAY(SELECT ...) constructor psql writes (which,
// like any unknown function, errors only if evaluated).
func (p *parser) funcCall(name string) (Expr, error) {
	p.advance() // (
	f := &ExFunc{Name: name}
	if p.acceptOp(")") {
		return f, nil
	}
	if params, ok := namedArgFuncs[name]; ok {
		return p.namedArgCall(f, params)
	}
	for {
		a, err := p.funcArg()
		if err != nil {
			return nil, err
		}
		f.Args = append(f.Args, a)
		if !p.acceptOp(",") {
			break
		}
	}
	return f, p.expectOp(")")
}

// funcArg parses one positional argument of a call: an expression, or a
// bare subquery.
func (p *parser) funcArg() (Expr, error) {
	if t := p.cur(); t.kind == tIdent && t.text == "select" {
		p.advance()
		st, err := p.subSelect()
		if err != nil {
			return nil, err
		}
		return &ExSub{Sel: st.(*Select)}, nil
	}
	return p.expression()
}

// funcCallRest finishes an ordinary call whose leading arguments a SQL
// keyword form (sqlFuncForm) already parsed into f.Args: the rest of
// the comma-separated list and the closing paren. It reports ok=true,
// as sqlFuncForm's callers expect of a call it consumed.
func (p *parser) funcCallRest(f *ExFunc) (Expr, bool, error) {
	for p.acceptOp(",") {
		a, err := p.funcArg()
		if err != nil {
			return nil, true, err
		}
		f.Args = append(f.Args, a)
	}
	return f, true, p.expectOp(")")
}

// namedArgFuncs are the functions called with named arguments (name =>
// value), with their parameter names in order. Postgres allows the
// notation for any function; bytdb only for make_interval, whose
// every parameter has a default and which is mostly written that way
// (make_interval(days => 7)).
var namedArgFuncs = map[string][]string{
	"make_interval": {"years", "months", "weeks", "days", "hours", "mins", "secs"},
}

// namedArgCall parses the rest of a call to a namedArgFuncs function
// (cur is just past '('): positional arguments first, then named ones,
// as Postgres requires. Every parameter not given takes its default, 0,
// so evaluation always sees the full positional list.
func (p *parser) namedArgCall(f *ExFunc, params []string) (Expr, error) {
	args := make([]Expr, len(params))
	named := false
	for i := 0; ; i++ {
		if t := p.cur(); t.kind == tIdent && p.tokAt(1).kind == tOp && p.tokAt(1).text == "=>" {
			pos := slices.Index(params, t.text)
			if pos < 0 {
				return nil, serr.New("function " + f.Name + " has no parameter named \"" + t.text + "\"")
			}
			if args[pos] != nil {
				return nil, serr.New("argument name \"" + t.text + "\" used more than once")
			}
			p.advance()
			p.advance()
			e, err := p.expression()
			if err != nil {
				return nil, err
			}
			args[pos], named = e, true
		} else {
			if named {
				return nil, serr.New("positional argument cannot follow named argument")
			}
			if i >= len(params) {
				return nil, serr.New("function " + f.Name + " takes at most " + strconv.Itoa(len(params)) + " arguments")
			}
			e, err := p.expression()
			if err != nil {
				return nil, err
			}
			args[i] = e
		}
		if !p.acceptOp(",") {
			break
		}
	}
	for i := range args {
		if args[i] == nil {
			args[i] = &ExLit{Val: int64(0)}
		}
	}
	f.Args = args
	return f, p.expectOp(")")
}

// windowOver parses the OVER (PARTITION BY ... ORDER BY ... [frame])
// clause and attaches it to w; cur is the "over" keyword.
func (p *parser) windowOver(w *ExWindow) (Expr, error) {
	// The aggregate caller has already seen "over"; the window-only
	// path has not, and e.g. lag(x) with no OVER must error clearly.
	if t := p.cur(); !(t.kind == tIdent && t.text == "over") {
		return nil, serr.New("window function requires an OVER clause", "function", w.fnName())
	}
	p.advance() // over
	// OVER w: the named window as defined, frame included (N-082).
	if t := p.cur(); t.kind == tIdent || t.kind == tQIdent {
		name, err := p.ident("a window name")
		if err != nil {
			return nil, err
		}
		def, err := p.namedWindow(name)
		if err != nil {
			return nil, err
		}
		w.Partition, w.OrderBy, w.Frame = def.Partition, def.OrderBy, def.Frame
		return w, nil
	}
	if err := p.expectOp("("); err != nil {
		return nil, err
	}
	return w, p.windowSpec(w)
}

// namedWindow looks up a window the query's WINDOW clause defines.
func (p *parser) namedWindow(name string) (*ExWindow, error) {
	if def, ok := p.windows[name]; ok {
		return def, nil
	}
	return nil, serr.New(`window "` + name + `" does not exist`)
}

// windowSpec parses a window definition after its "(", through the
// closing ")": [existing_window] [PARTITION BY ...] [ORDER BY ...]
// [frame]. Naming an existing window (N-082) copies its PARTITION BY
// and ORDER BY, which the definition may not override (it may add an
// ORDER BY when the named one has none), and is refused when the named
// window has a frame, all as Postgres rules (OVER w, without
// parentheses, copies a frame too: see windowOver).
func (p *parser) windowSpec(w *ExWindow) error {
	var ref string
	if t := p.cur(); t.kind == tQIdent || (t.kind == tIdent && !windowSpecWords[t.text]) {
		name, err := p.ident("a window name")
		if err != nil {
			return err
		}
		base, err := p.namedWindow(name)
		if err != nil {
			return err
		}
		if base.Frame != nil {
			return serr.New(`cannot copy window "`+name+`" because it has a frame clause`,
				"hint", "Omit the parentheses in this OVER clause.")
		}
		ref = name
		w.Partition, w.OrderBy = base.Partition, base.OrderBy
	}
	if p.acceptKw("partition") {
		if ref != "" {
			return serr.New(`cannot override PARTITION BY clause of window "` + ref + `"`)
		}
		if err := p.expectKw("by"); err != nil {
			return err
		}
		for {
			e, err := p.expression()
			if err != nil {
				return err
			}
			w.Partition = append(w.Partition, e)
			if !p.acceptOp(",") {
				break
			}
		}
	}
	if p.acceptKw("order") {
		if ref != "" && len(w.OrderBy) > 0 {
			return serr.New(`cannot override ORDER BY clause of window "` + ref + `"`)
		}
		if err := p.expectKw("by"); err != nil {
			return err
		}
		for {
			e, err := p.expression()
			if err != nil {
				return err
			}
			o := OrderItem{SelectItem: SelectItem{Ex: e}}
			if p.acceptKw("desc") {
				o.Desc = true
			} else {
				p.acceptKw("asc")
			}
			if o.Nulls, err = p.nullsOrder(); err != nil {
				return err
			}
			w.OrderBy = append(w.OrderBy, o)
			if !p.acceptOp(",") {
				break
			}
		}
	}
	if t := p.cur(); t.kind == tIdent && (t.text == "rows" || t.text == "range" || t.text == "groups") {
		f, err := p.windowFrame(len(w.OrderBy))
		if err != nil {
			return err
		}
		w.Frame = f
	}
	return p.expectOp(")")
}

// windowSpecWords are the words that open a window definition's
// clauses; any other identifier first in one names an existing window.
var windowSpecWords = map[string]bool{"partition": true, "order": true, "rows": true, "range": true, "groups": true}

// windowFrame parses an explicit frame clause; cur is the mode keyword
// (rows/range/groups). Both forms are accepted — BETWEEN <start> AND
// <end>, and the single-bound shorthand whose end is CURRENT ROW.
// Bound-pair validity is checked here with Postgres' wording, so an
// impossible frame fails at parse rather than producing empty frames
// everywhere. An EXCLUDE clause (CURRENT ROW/GROUP/TIES, or the
// default NO OTHERS) removes rows near the current row after the
// bounds have chosen the frame.
func (p *parser) windowFrame(nOrderBy int) (*WindowFrame, error) {
	f := &WindowFrame{}
	switch {
	case p.acceptKw("rows"):
		f.Mode = FrameRows
	case p.acceptKw("groups"):
		f.Mode = FrameGroups
		// GROUPS offsets count peer groups, which only exist under an
		// ORDER BY; Postgres rejects the mode outright without one.
		if nOrderBy == 0 {
			return nil, serr.New("GROUPS mode requires an ORDER BY clause")
		}
	default:
		p.advance() // range
		f.Mode = FrameRange
	}
	if p.acceptKw("between") {
		start, err := p.frameBound(f.Mode, nOrderBy)
		if err != nil {
			return nil, err
		}
		if err = p.expectKw("and"); err != nil {
			return nil, err
		}
		end, err := p.frameBound(f.Mode, nOrderBy)
		if err != nil {
			return nil, err
		}
		f.Start, f.End = start, end
	} else {
		start, err := p.frameBound(f.Mode, nOrderBy)
		if err != nil {
			return nil, err
		}
		f.Start, f.End = start, FrameBound{Type: BoundCurrentRow}
	}
	// A frame's start must not lie after its end; the specific illegal
	// pairs get Postgres' messages. (Equal-offset cases like BETWEEN 2
	// FOLLOWING AND 1 FOLLOWING are legal — they yield empty frames.)
	switch {
	case f.Start.Type == BoundUnboundedFollowing:
		return nil, serr.New("frame start cannot be UNBOUNDED FOLLOWING")
	case f.End.Type == BoundUnboundedPreceding:
		return nil, serr.New("frame end cannot be UNBOUNDED PRECEDING")
	case f.Start.Type == BoundCurrentRow && f.End.Type == BoundOffsetPreceding:
		return nil, serr.New("frame starting from current row cannot have preceding rows")
	case f.Start.Type == BoundOffsetFollowing && f.End.Type == BoundOffsetPreceding:
		return nil, serr.New("frame starting from following row cannot have preceding rows")
	case f.Start.Type == BoundOffsetFollowing && f.End.Type == BoundCurrentRow:
		return nil, serr.New("frame starting from following row cannot reference current row")
	}
	// The EXCLUDE clause. GROUP and TIES are defined through ORDER BY
	// peers but stay legal without one (the whole partition is a single
	// peer group then), matching Postgres — only GROUPS *mode* demands
	// an ORDER BY, checked above.
	if p.acceptKw("exclude") {
		switch {
		case p.acceptKw("current"):
			if err := p.expectKw("row"); err != nil {
				return nil, err
			}
			f.Exclude = ExcludeCurrentRow
		case p.acceptKw("group"):
			f.Exclude = ExcludeGroup
		case p.acceptKw("ties"):
			f.Exclude = ExcludeTies
		case p.acceptKw("no"):
			if err := p.expectKw("others"); err != nil {
				return nil, err
			}
		default:
			return nil, p.unexpected("CURRENT ROW, GROUP, TIES, or NO OTHERS")
		}
	}
	return f, nil
}

// frameBound parses one frame endpoint: UNBOUNDED PRECEDING/FOLLOWING,
// CURRENT ROW, or <expr> PRECEDING/FOLLOWING.
func (p *parser) frameBound(mode FrameMode, nOrderBy int) (FrameBound, error) {
	if p.acceptKw("unbounded") {
		if p.acceptKw("preceding") {
			return FrameBound{Type: BoundUnboundedPreceding}, nil
		}
		if p.acceptKw("following") {
			return FrameBound{Type: BoundUnboundedFollowing}, nil
		}
		return FrameBound{}, p.unexpected("PRECEDING or FOLLOWING")
	}
	if p.acceptKw("current") {
		if err := p.expectKw("row"); err != nil {
			return FrameBound{}, err
		}
		return FrameBound{Type: BoundCurrentRow}, nil
	}
	// An offset bound. A RANGE offset is a distance measured on the
	// window ORDER BY key (added in Postgres 11), so it only makes
	// sense against a single sort key; the key's type is checked at
	// execution, where the scope is known.
	if mode == FrameRange && nOrderBy != 1 {
		return FrameBound{}, serr.New("RANGE with offset PRECEDING/FOLLOWING requires exactly one ORDER BY column")
	}
	off, err := p.expression()
	if err != nil {
		return FrameBound{}, err
	}
	if err = checkFrameOffset(off, mode); err != nil {
		return FrameBound{}, err
	}
	b := FrameBound{Offset: off}
	switch {
	case p.acceptKw("preceding"):
		b.Type = BoundOffsetPreceding
	case p.acceptKw("following"):
		b.Type = BoundOffsetFollowing
	default:
		return FrameBound{}, p.unexpected("PRECEDING or FOLLOWING")
	}
	return b, nil
}

// checkFrameOffset enforces that a frame offset is row-independent.
// Postgres evaluates frame offsets once per window, not per row, so
// anything needing row context — columns, aggregates, window calls,
// subqueries — is rejected at parse; the executor can then evaluate
// the offset without a current row.
func checkFrameOffset(e Expr, mode FrameMode) error {
	var err error
	walkExpr(e, func(sub Expr) bool {
		switch sub.(type) {
		case *ExCol:
			err = serr.New("argument of " + mode.name() + " must not contain variables")
		case *ExAgg, *ExWindow, *ExSub:
			err = serr.New("argument of " + mode.name() + " must be a simple expression")
		}
		return err == nil
	})
	return err
}

// caseExpr parses both CASE forms; "case" is consumed.
func (p *parser) caseExpr() (Expr, error) {
	c := &ExCase{}
	if t := p.cur(); !(t.kind == tIdent && t.text == "when") {
		op, err := p.expression()
		if err != nil {
			return nil, err
		}
		c.Operand = op
	}
	for {
		if err := p.expectKw("when"); err != nil {
			return nil, err
		}
		w, err := p.expression()
		if err != nil {
			return nil, err
		}
		if err := p.expectKw("then"); err != nil {
			return nil, err
		}
		th, err := p.expression()
		if err != nil {
			return nil, err
		}
		c.Whens = append(c.Whens, ExWhen{When: w, Then: th})
		if t := p.cur(); !(t.kind == tIdent && t.text == "when") {
			break
		}
	}
	if p.acceptKw("else") {
		var err error
		if c.Else, err = p.expression(); err != nil {
			return nil, err
		}
	}
	return c, p.expectKw("end")
}

// cmpOp consumes a comparison operator if one is next; ok is false
// when the next token is not one. The OPERATOR(pg_catalog.op) form
// reads as the operator it names.
func (p *parser) cmpOp() (op PredOp, ok bool, err error) {
	t := p.cur()
	if t.kind == tIdent && t.text == "operator" && p.peekOp("(") {
		p.advance()
		p.advance()
		if p.cur().kind == tIdent {
			if _, err := p.ident("an operator schema"); err != nil {
				return 0, false, err
			}
			if err := p.expectOp("."); err != nil {
				return 0, false, err
			}
		}
		op, ok := predOpFor(p.cur())
		if !ok {
			return 0, false, p.unexpected("an operator")
		}
		p.advance()
		return op, true, p.expectOp(")")
	}
	op, ok = predOpFor(t)
	if !ok {
		return 0, false, nil
	}
	p.advance()
	return op, true, nil
}

func predOpFor(t token) (PredOp, bool) {
	if t.kind != tOp {
		return 0, false
	}
	switch t.text {
	case "=":
		return OpEQ, true
	case "!=", "<>":
		return OpNE, true
	case "<":
		return OpLT, true
	case "<=":
		return OpLE, true
	case ">":
		return OpGT, true
	case ">=":
		return OpGE, true
	case "~":
		return OpRegex, true
	case "!~":
		return OpNotRegex, true
	case "~*":
		return OpRegexI, true
	case "!~*":
		return OpNotRegexI, true
	case "~~": // LIKE's operator spellings (N-096)
		return OpLike, true
	case "!~~":
		return OpNotLike, true
	case "~~*":
		return OpILike, true
	case "!~~*":
		return OpNotILike, true
	case "@>":
		return OpContains, true
	case "<@":
		return OpContainedBy, true
	case "?":
		return OpKeyExists, true
	case "?|":
		return OpKeyExistsAny, true
	case "?&":
		return OpKeyExistsAll, true
	}
	return 0, false
}

// flip mirrors a comparison across its operands (5 < id  ==>  id > 5).
func flip(op PredOp) PredOp {
	switch op {
	case OpLT:
		return OpGT
	case OpLE:
		return OpGE
	case OpGT:
		return OpLT
	case OpGE:
		return OpLE
	}
	return op // EQ, NE are symmetric
}

// literal parses one literal value — [+|-] number, 'string', TRUE,
// FALSE, or NULL — or a $n placeholder, which becomes a Param marker.
// Numbers become int64 when they fit, else float64.
func (p *parser) literal() (any, error) {
	neg := false
	if p.acceptOp("-") {
		neg = true
	} else {
		p.acceptOp("+")
	}
	t := p.cur()
	switch t.kind {
	case tNumber:
		p.advance()
		// The sign is parsed with the digits, not applied afterwards:
		// -9223372036854775808 is in int64's range though its magnitude
		// is not, and negating after the range check made it a float
		// (deep-look D-22).
		text := t.text
		if neg {
			text = "-" + text
		}
		if n, err := strconv.ParseInt(text, 10, 64); err == nil {
			return n, nil
		}
		// Anything else — a point, an exponent, or an integer too big
		// for bigint — is numeric, as in Postgres (N-048): 0.1 + 0.2 is
		// exactly 0.3, and a numeric column takes the literal digit for
		// digit. The typing pass converts it to float8 where the
		// context is float (a float column, float arithmetic), the
		// implicit numeric -> float8 cast Postgres applies there.
		d, err := bytdb.ParseDecimal(text)
		if err != nil {
			return nil, serr.New("bad numeric literal", "text", t.text, "pos", fmt.Sprint(t.pos))
		}
		return d, nil
	case tString:
		if neg {
			return nil, p.unexpected("a number after '-'")
		}
		p.advance()
		return t.text, nil
	case tBits:
		// A bit constant where a bare literal is read (DEFAULT, VALUES):
		// its '0'/'1' text, which a bit column then takes as written.
		if neg {
			return nil, p.unexpected("a number after '-'")
		}
		p.advance()
		return bytdb.ParseBits(t.text)
	case tIdent:
		if !neg {
			switch t.text {
			case "true":
				p.advance()
				return true, nil
			case "false":
				p.advance()
				return false, nil
			case "null":
				p.advance()
				return nil, nil
			}
		}
	case tParam:
		if neg {
			return nil, p.unexpected("a number after '-'")
		}
		n, err := strconv.Atoi(t.text[1:])
		if err != nil || n < 1 {
			return nil, serr.New("parameter numbers start at $1", "param", t.text, "pos", fmt.Sprint(t.pos))
		}
		// Cap $n at the wire protocol's limit (Bind counts parameters in
		// an int16). The statement's parameter count is the highest $n it
		// mentions, and Describe allocates one slot per parameter — an
		// unbounded $n would let a 30-byte query demand a terabyte-sized
		// allocation, which is a fatal OOM, not a recoverable error.
		// (Found by FuzzMessageParse.)
		if n > maxParamNumber {
			return nil, serr.New("parameter number out of range",
				"param", t.text, "max", fmt.Sprint(maxParamNumber), "pos", fmt.Sprint(t.pos))
		}
		p.advance()
		return Param(n), nil
	}
	return nil, p.unexpected("a literal value")
}

// --- deep-look D-52: syntax lowered at parse time ---

// exRow is a row constructor, (a, b, ...). exprCmp lowers a row
// comparison or row IN into plain comparisons; a row anywhere else
// survives the parse and is refused by the typing pass and the
// evaluator (errRowConstructor).
type exRow struct{ Elems []Expr }

func (*exRow) expr() {}

// errRowConstructor refuses a row constructor outside = , <> and IN.
func errRowConstructor() error {
	return serr.New("a row constructor ( a, b ) is supported only in = , <> and IN comparisons")
}

func isRow(e Expr) bool {
	_, ok := e.(*exRow)
	return ok
}

// rowCompare lowers (a, b) = (c, d) to a = c AND b = d, and <> to its
// negation — the row comparisons with Postgres's three-valued meaning
// (a NULL pair leaves an equality unknown, exactly as the AND/OR of the
// element comparisons does). Ordering comparisons of rows are not
// supported.
func rowCompare(op PredOp, l, r Expr) (Expr, error) {
	lr, lok := l.(*exRow)
	rr, rok := r.(*exRow)
	if !lok || !rok {
		return nil, serr.New("a row can be compared only with another row")
	}
	if len(lr.Elems) != len(rr.Elems) {
		return nil, serr.New("unequal number of entries in row expressions")
	}
	if op != OpEQ && op != OpNE {
		return nil, serr.New("row comparisons support only = and <>")
	}
	eq := &ExAnd{}
	for i := range lr.Elems {
		eq.Exprs = append(eq.Exprs, &ExCmp{Op: OpEQ, L: lr.Elems[i], R: rr.Elems[i]})
	}
	if op == OpNE {
		return &ExNot{E: eq}, nil
	}
	return eq, nil
}

// rowInTail parses the list after (a, b) [NOT] IN and lowers it to an
// OR of row equalities (each an AND), negated for NOT IN: the meaning
// Postgres gives a row IN, NULLs included. A subquery on the right is
// not supported.
func (p *parser) rowInTail(row *exRow, not bool) (Expr, error) {
	if err := p.expectOp("("); err != nil {
		return nil, err
	}
	if t := p.cur(); t.kind == tIdent && t.text == "select" {
		return nil, serr.New("(a, b) IN (SELECT ...) is not supported; join, or compare columns one by one")
	}
	any := &ExOr{}
	for {
		el, err := p.expression()
		if err != nil {
			return nil, err
		}
		eq, err := rowCompare(OpEQ, row, el)
		if err != nil {
			return nil, err
		}
		any.Exprs = append(any.Exprs, eq)
		if !p.acceptOp(",") {
			break
		}
	}
	if err := p.expectOp(")"); err != nil {
		return nil, err
	}
	// Every list entry's equality references the row's elements again
	// (rowCompare shares them), so the lowered OR is a DAG whose walk
	// grows with entries x row size, multiplied per nesting level.
	// The budget grows with the statement's own length (a flat list
	// costs a few nodes per token), so only multiplication trips it,
	// never a long list.
	if limit := rowInBudget(len(p.toks)); logicalSize(any, limit, map[Expr]int64{}) > limit {
		return nil, errTooComplex()
	}
	if not {
		return &ExNot{E: any}, nil
	}
	return any, nil
}

// isTruth lowers x IS [NOT] TRUE / FALSE. Unlike x = true, the result
// is never NULL: a NULL x is neither true nor false.
//
//	x IS TRUE      CASE WHEN x     THEN true  ELSE false END
//	x IS NOT TRUE  CASE WHEN x     THEN false ELSE true  END
//	x IS FALSE     CASE WHEN NOT x THEN true  ELSE false END
//	x IS NOT FALSE CASE WHEN NOT x THEN false ELSE true  END
func isTruth(x Expr, want, not bool) Expr {
	cond := x
	if !want {
		cond = &ExNot{E: x}
	}
	return &ExCase{
		Whens:     []ExWhen{{When: cond, Then: &ExLit{Val: !not}}},
		Else:      &ExLit{Val: not},
		OpLowered: true,
	}
}

// isDistinct builds a IS [NOT] DISTINCT FROM b: equality that treats
// two NULLs as equal and a NULL against a value as different, never
// NULL. It is one ExDistinct node, evaluating each operand once; it was
// lowered to a CASE over IS NULL tests that referenced both operands
// twice (see ExDistinct, NP-11).
func isDistinct(a, b Expr, not bool) Expr {
	return &ExDistinct{L: a, R: b, Not: not}
}

// typedLitTypes are the type names that may prefix a string constant as
// a typed literal, date '2024-01-02' — the same as '2024-01-02'::date.
var typedLitTypes = map[string]bool{
	"date": true, "timestamp": true, "timestamptz": true, "uuid": true,
	"text": true, "varchar": true, "bool": true, "boolean": true,
	"int": true, "integer": true, "bigint": true, "smallint": true,
	"numeric": true, "decimal": true, "real": true, "float8": true, "float4": true,
	"json": true, "jsonb": true, "bytea": true, "money": true, "citext": true,
}

// typedLitCastTypes are further type names that prefix a string constant
// as a typed literal (N-159): int4 '5', double precision '1.5', char(1)
// 'x', name 'x', regclass 't'. Postgres reads its keyword types through
// ConstTypename and any other type name through func_name Sconst; these
// are the rest of the names bytdb's cast reads. Unlike typedLitTypes,
// castType always reads their spelling, since it may be two words
// (double precision, character varying, char varying, bit varying) and
// needs normalizing (dec is numeric, float(24) float4, char varying
// varchar); the literal is then exactly the '...'::type cast.
//
// A fixed list, rather than Postgres's "any type name, then a string",
// because bytdb keeps no list of reserved words to tell a type name from
// a keyword such as CASE ('x' may follow it), and an unknown type would
// fail as "unsupported cast", where Postgres says the type does not
// exist. time and timetz are not here: bytdb has no time-of-day type.
var typedLitCastTypes = map[string]bool{
	"int2": true, "int4": true, "int8": true, "dec": true,
	"float": true, "double": true,
	"char": true, "character": true, "bpchar": true, "name": true,
	"bit": true, "varbit": true,
	"oid": true, "regclass": true, "regtype": true, "regnamespace": true,
	"regproc": true, "regprocedure": true, "regoper": true, "regoperator": true,
	"regrole": true,
}

// typedLitModTypes are the typed-literal type names that take a type
// modifier, varchar(2) 'abc' or timestamp(3) '2024-01-01 12:00:00.1234':
// the ones Postgres gives a modifier, of those in typedLitTypes and
// typedLitCastTypes. date(3) 'x' stays a syntax error, where Postgres
// says a modifier is not allowed for type date (N-154); so do int4(5)
// 'x' and name(2) 'x'. A two-word name is keyed by its first word, the
// modifier following the second: character varying(2) 'ab'.
var typedLitModTypes = map[string]bool{
	"timestamp": true, "timestamptz": true, "varchar": true,
	"numeric": true, "decimal": true,
	// N-159's: precision for float, a length for the character and bit
	// types, precision and scale for dec.
	"dec": true, "float": true, "char": true, "character": true, "bpchar": true,
	"bit": true, "varbit": true,
}

// typedLiteral parses type 'string' (including timestamp WITH[OUT] TIME
// ZONE 'string', and a type modifier, timestamp(3) 'string') as a cast
// of the string. ok is false, consuming nothing, when the tokens are not
// that shape.
//
// The shape is decided by lookahead before anything is consumed, since
// the same leading tokens are often something else: numeric(3) is a
// function-style cast, varchar on its own a column. Only a string
// constant right after the whole type spelling makes it a literal. The
// token offsets the lookahead walks, for the longest spelling:
//
//	timestamp ( 3 ) without time zone '2024-01-01 12:00:00.1234'
//	0         1 2 3 4       5    6    7
//
// n = 4 is the first token past the modifier, tz = 3 counts WITH|WITHOUT
// TIME ZONE, and the string sits at n+tz = 7.
//
// A two-word name (N-159) moves the modifier one token on, words = 2:
//
//	character varying ( 2 ) 'ab'
//	0         1       2 3 4 5        n = 5, tz = 0
func (p *parser) typedLiteral() (Expr, bool, error) {
	t := p.cur()
	if t.kind == tIdent && t.text == "interval" {
		return p.intervalLiteral()
	}
	if t.kind != tIdent || !typedLitTypes[t.text] && !typedLitCastTypes[t.text] {
		return nil, false, nil
	}
	// words counts the tokens of the type's name. double is a type only
	// with precision after it (Postgres: type "double" does not exist);
	// char, character and bit may take varying.
	words := 1
	if w := p.tokAt(1); w.kind == tIdent {
		switch {
		case t.text == "double" && w.text == "precision":
			words = 2
		case (t.text == "char" || t.text == "character" || t.text == "bit") && w.text == "varying":
			words = 2
		}
	}
	if t.text == "double" && words == 1 {
		return nil, false, nil
	}
	n := words
	mods := false
	if typedLitModTypes[t.text] && p.peekOpAt(n, "(") {
		// ( number [, number]... ): numeric constants only, as Postgres's
		// modifiers are, so a call's argument list, numeric(x) or
		// numeric('1'), is never taken for one. castType then reads them
		// as it reads a cast's (it does not insist on integers either).
		// A miss returns without consuming.
		k := n + 1
		for {
			if p.tokAt(k).kind != tNumber {
				return nil, false, nil
			}
			k++
			if !p.peekOpAt(k, ",") {
				break
			}
			k++
		}
		if !p.peekOpAt(k, ")") {
			return nil, false, nil
		}
		n, mods = k+1, true
	}
	tz := 0 // tokens of WITH|WITHOUT TIME ZONE, after any modifier
	if t.text == "timestamp" {
		if w := p.tokAt(n); w.kind == tIdent && (w.text == "with" || w.text == "without") &&
			p.tokAt(n+1).kind == tIdent && p.tokAt(n+1).text == "time" &&
			p.tokAt(n+2).kind == tIdent && p.tokAt(n+2).text == "zone" {
			tz = 3
		}
	}
	if p.tokAt(n+tz).kind != tString {
		return nil, false, nil
	}
	if t.text == "bit" && words == 1 && !mods {
		// A bare bit constant is the string's own length, B'101' named
		// bit: Postgres types the constant bit without a length, so the
		// input keeps every bit, where the cast '101'::bit is bit(1) and
		// truncates to '1'. Read now, as the B'...' token is (primary):
		// a bad digit is the same 22P02, raised for the statement.
		s := p.tokAt(1).text
		bits, err := bytdb.ParseBits(s)
		if err != nil {
			return nil, true, err
		}
		p.i += 2
		return &ExLit{Val: bits, Typ: bytdb.TBit, Name: "bit"}, true, nil
	}
	var typ string
	if mods || typedLitCastTypes[t.text] {
		// With a modifier the type is spelled as a cast's would be, so
		// castType reads it, and the literal is exactly '...'::type(n):
		// numeric(p, s) rounds and range-checks, the other modifiers
		// parse and are not applied (docs/gotchas.md, "Type modifiers
		// on casts"), and WITH TIME ZONE names timestamptz. The
		// lookahead has shown castType will stop at the string. N-159's
		// names always come this way, modifier or not: castType joins
		// their two-word spellings and normalizes them, so dec '1.5' is
		// numeric and char varying 'x' varchar, as their casts are.
		var err error
		if typ, err = p.castType(); err != nil {
			return nil, true, err
		}
	} else {
		typ = t.text
		if tz > 0 && p.tokAt(1).text == "with" {
			typ = "timestamptz" // timestamp with time zone 'x' names its column timestamptz (N-087)
		}
		p.i += n + tz
	}
	s := p.cur().text
	p.advance()
	return &ExCast{E: &ExLit{Val: s}, Type: typ}, true, nil
}

// intervalLiteral parses INTERVAL 'text' [qualifier] and INTERVAL (p)
// 'text' as a cast of the text, the qualifier becoming the cast's type
// modifier: INTERVAL '5' MINUTE reads '5' as minutes. ok is false,
// consuming nothing, when no string follows (INTERVAL is then some other
// use of the word).
func (p *parser) intervalLiteral() (Expr, bool, error) {
	n := 1
	if p.tokAt(1).kind == tOp && p.tokAt(1).text == "(" {
		n = 4 // interval ( p ) 'text'
	}
	if p.tokAt(n).kind != tString {
		return nil, false, nil
	}
	p.advance() // interval
	tm := interval.NoTypmod
	if n == 4 {
		var err error
		if tm, err = p.intervalMods(); err != nil {
			return nil, true, err
		}
	}
	s := p.cur().text
	p.advance()
	if tm == interval.NoTypmod {
		var err error
		if tm, err = p.intervalMods(); err != nil {
			return nil, true, err
		}
	}
	return &ExCast{E: &ExLit{Val: s}, Type: intervalCastType(tm)}, true, nil
}

// nullsOrder parses an ORDER BY key's optional NULLS FIRST | NULLS LAST
// (deep-look D-52).
func (p *parser) nullsOrder() (NullsOrder, error) {
	if !p.acceptKw("nulls") {
		return NullsDefault, nil
	}
	switch {
	case p.acceptKw("first"):
		return NullsFirst, nil
	case p.acceptKw("last"):
		return NullsLast, nil
	}
	return NullsDefault, p.unexpected("FIRST or LAST after NULLS")
}

// sqlFuncForm parses the SQL-standard call syntaxes that use keywords
// between their arguments, lowering each to the library function of the
// same meaning (deep-look D-53):
//
//	EXTRACT(field FROM x)                         extract('field', x)
//	SUBSTRING(s FROM a [FOR n]), SUBSTRING(s FOR n) substring(s, a, n)
//	POSITION(a IN b)                              position(b, a), strpos's alias
//	TRIM([BOTH|LEADING|TRAILING] [chars] FROM s)  btrim / ltrim / rtrim(s, chars)
//
// ok is false, consuming nothing, for a plain call (SUBSTRING(s, 1, 2)
// is one), which the generic function-call path then parses.
func (p *parser) sqlFuncForm(name string) (Expr, bool, error) {
	switch name {
	case "extract":
		p.advance() // extract
		p.advance() // (
		var field string
		switch t := p.cur(); t.kind {
		case tIdent, tString, tQIdent:
			field = t.text
			p.advance()
		default:
			return nil, true, p.unexpected("a field name after EXTRACT(")
		}
		if err := p.expectKw("from"); err != nil {
			return nil, true, err
		}
		x, err := p.expression()
		if err != nil {
			return nil, true, err
		}
		// Its own function, not date_part: Postgres 14+'s EXTRACT is
		// numeric where date_part stays float8, and the column is named
		// "extract" (N-065).
		return &ExFunc{Name: "extract", Args: []Expr{&ExLit{Val: field}, x}}, true, p.expectOp(")")
	case "position":
		// The first operand is parsed below the comparison level, so its
		// IN is the keyword, not an IN-list predicate. That level is why
		// a miss must rewind rather than continue from the operand: in
		// position(a = b, ...) the ordinary call's first argument is the
		// whole comparison, which exprOther stopped short of. The rewind
		// is made safe and cheap by two things (NP-12): the WITH entries
		// a derived table in the operand hoisted are dropped, since the
		// re-parse hoists them again, and the miss is remembered, so the
		// re-parse (and every enclosing attempt's) goes straight to the
		// ordinary call, keeping nested calls linear.
		save := p.i
		if p.noPosForm[save] {
			return nil, false, nil
		}
		nctes, nDerived := len(p.ctes), p.nDerived
		p.advance()
		p.advance()
		sub, err := p.exprOther()
		if err != nil || !p.acceptKw("in") {
			p.i = save
			p.ctes, p.nDerived = p.ctes[:nctes], nDerived
			if p.noPosForm == nil {
				p.noPosForm = map[int]bool{}
			}
			p.noPosForm[save] = true
			return nil, false, nil
		}
		s, err := p.expression()
		if err != nil {
			return nil, true, err
		}
		// "position" is strpos under the name the column takes (N-087).
		return &ExFunc{Name: "position", Args: []Expr{s, sub}}, true, p.expectOp(")")
	case "substring":
		p.advance()
		p.advance()
		s, err := p.expression()
		if err != nil {
			return nil, true, err
		}
		var from, count Expr = &ExLit{Val: int64(1)}, nil
		switch {
		case p.acceptKw("from"):
			if from, err = p.expression(); err != nil {
				return nil, true, err
			}
			if p.acceptKw("for") {
				if count, err = p.expression(); err != nil {
					return nil, true, err
				}
			}
		case p.acceptKw("for"):
			if count, err = p.expression(); err != nil {
				return nil, true, err
			}
		default:
			// substring(s, a, n): the ordinary call, continued from the
			// argument already parsed. Rewinding to re-parse it as a call
			// (as this once did) parsed s twice per nesting level — 2^N
			// for substring(substring(...)) — and hoisted any derived
			// table in s twice (NP-12).
			return p.funcCallRest(&ExFunc{Name: "substring", Args: []Expr{s}})
		}
		args := []Expr{s, from}
		if count != nil {
			args = append(args, count)
		}
		return &ExFunc{Name: "substring", Args: args}, true, p.expectOp(")")
	case "overlay":
		// OVERLAY(s PLACING r FROM n [FOR m]) (N-067); without PLACING
		// it is the ordinary call overlay(s, r, n[, m]), which Postgres
		// 14+ accepts too.
		p.advance()
		p.advance()
		s, err := p.expression()
		if err != nil {
			return nil, true, err
		}
		if !p.acceptKw("placing") {
			// The ordinary call, continued from s (see substring).
			return p.funcCallRest(&ExFunc{Name: "overlay", Args: []Expr{s}})
		}
		r, err := p.expression()
		if err != nil {
			return nil, true, err
		}
		if err := p.expectKw("from"); err != nil {
			return nil, true, err
		}
		from, err := p.expression()
		if err != nil {
			return nil, true, err
		}
		args := []Expr{s, r, from}
		if p.acceptKw("for") {
			count, err := p.expression()
			if err != nil {
				return nil, true, err
			}
			args = append(args, count)
		}
		return &ExFunc{Name: "overlay", Args: args}, true, p.expectOp(")")
	case "trim":
		p.advance()
		p.advance()
		fn := "btrim"
		switch {
		case p.acceptKw("leading"):
			fn = "ltrim"
		case p.acceptKw("trailing"):
			fn = "rtrim"
		default:
			p.acceptKw("both")
		}
		var s, chars Expr
		var err error
		if p.acceptKw("from") {
			s, err = p.expression()
		} else {
			first, ferr := p.expression()
			if ferr != nil {
				return nil, true, ferr
			}
			if p.acceptKw("from") {
				chars = first
				s, err = p.expression()
			} else {
				s = first
				if p.acceptOp(",") {
					chars, err = p.expression()
				}
			}
		}
		if err != nil {
			return nil, true, err
		}
		args := []Expr{s}
		if chars != nil {
			args = append(args, chars)
		}
		return &ExFunc{Name: fn, Args: args}, true, p.expectOp(")")
	}
	return nil, false, nil
}
