package sql

import (
	"strings"

	"github.com/rohanthewiz/serr"
)

// Locking clauses: which query shapes may carry FOR UPDATE / FOR SHARE
// (N-162).
//
// bytdb has no row locks. A locking clause makes the block's reads
// serializable reads under concurrent writes, and makes the locked rows
// be read from their tables, not from an index's entries (DB.lockRows,
// N-160). Neither means anything for a query whose rows are not table
// rows: a count, a group, a deduplicated or combined row stands for
// many table rows, or none. Postgres refuses such a query outright
// (analyze.c's CheckSelectLocking and transformSetOperationStmt), and
// so does bytdb, with the same wording and SQLSTATE 0A000. Running it
// was worse than useless here: an order-free aggregate's covered scan
// (N-158) claims only its index range, so the "lock" held less than
// the rows it counted.
//
// The rule reaches past the block that names the clause, as in
// Postgres. A clause with no OF list applies to every FROM item, and a
// clause applies to the FROM items its OF list names. For a derived
// table, a LATERAL subquery or a view, "applies" means its body is
// locked in turn, and must pass the same check:
//
//	SELECT * FROM (SELECT count(*) FROM t) s FOR UPDATE
//	  -> FOR UPDATE is not allowed with aggregate functions
//
// A WITH query is not entered (a clause without OF skips it; OF naming
// it is refused), nor is a VALUES list or a function in FROM, and
// neither is a subquery in an expression: those lock nothing in
// Postgres either.
//
// Where it runs:
//
//	parse (checkLocking)   every block with its own clause, every
//	                       derived table and LATERAL body it reaches;
//	                       names it reaches that are not WITH queries
//	                       may be views, kept on the statement
//	                       (lockViews)
//	dispatch (lockedViews) those names that are views, against the
//	                       catalog, recursively through their bodies;
//	                       a view body's own (materializeView), when
//	                       the view is read
//
// The parse-time half costs nothing for a statement with no locking
// clause (parser.locks counts them). Views are left to execution
// because the catalog is not known at parse; a view's body is parsed
// once and cached (DB.parseView), so the check adds a walk, not a parse.

// LockClause is one FOR {UPDATE | NO KEY UPDATE | SHARE | KEY SHARE}
// [OF t, ...] clause of a SELECT, in the order written.
type LockClause struct {
	// Strength is the clause's words as Postgres's messages spell them:
	// "FOR UPDATE", "FOR NO KEY UPDATE", "FOR SHARE" or "FOR KEY SHARE".
	Strength string
	// Of is the OF list: the FROM items' reference names (an alias,
	// else the table name). nil applies the clause to every item.
	Of []string
}

// lockRef is a FROM name a locking clause reached that the parser could
// not resolve: a table or a view. Execution looks it up; a view's body
// is then checked as locked with strength.
type lockRef struct {
	strength string
	name     string
}

// derivedTable is the prefix of a derived table's synthetic CTE name
// (tableRef), and setWrapper the alias of the wrapper a set operation
// puts around an operand that has its own ORDER BY, LIMIT or locking
// clause (wrapDerived).
const (
	derivedTable = "*derived*"
	setWrapper   = "*set*"
)

// checkLocking checks every locking clause in the SELECTs under roots,
// and returns the names they reach that may be views. ctes maps the
// statement's WITH entries, written and synthetic, by name: a derived
// table is reached through its entry.
func checkLocking(roots []*Select, ctes map[string]*CTE) ([]lockRef, error) {
	var refs []lockRef
	var err error
	for _, root := range roots {
		eachSelect(root, func(s *Select) {
			if err != nil {
				return
			}
			// A set operation's operand with its own clause is refused
			// before the operand is looked at (transformSetOperationTree).
			// The parser has wrapped such an operand in a derived table
			// (asArm, or queryRest for a parenthesized first operand),
			// so the clause sits on the wrapped body.
			if len(s.Union) > 0 {
				if st := lockedSetOperand(s, ctes); st != "" {
					err = errLockNotAllowed(st, "UNION/INTERSECT/EXCEPT")
					return
				}
				for _, arm := range s.Union {
					if st := lockedSetOperand(arm.Sel, ctes); st != "" {
						err = errLockNotAllowed(st, "UNION/INTERSECT/EXCEPT")
						return
					}
				}
			}
			// Each clause in order, as Postgres's transformLockingClause
			// goes: the first one that fails names its own strength.
			for _, lc := range s.Locks {
				if err = lockBlock(s, lc.Strength, lc.Of, ctes, &refs); err != nil {
					return
				}
			}
		})
		if err != nil {
			return nil, err
		}
	}
	return refs, nil
}

// lockedSetOperand returns the strength of the first locking clause on
// a set operation's operand, or "": only a wrapper the parser made
// around an operand can carry one (asArm), and the clause is then on
// the wrapped body.
func lockedSetOperand(s *Select, ctes map[string]*CTE) string {
	if s == nil || len(s.From) != 1 || !strings.HasPrefix(s.From[0].Alias, setWrapper) {
		return ""
	}
	if c := ctes[s.From[0].Table]; c != nil && c.Sel != nil && len(c.Sel.Locks) > 0 {
		return c.Sel.Locks[0].Strength
	}
	return ""
}

// lockBlock checks one SELECT block locked with strength, then the FROM
// items the clause applies to: of names them (by alias, else table
// name), and nil means all of them. A derived table's or LATERAL
// subquery's body is checked as locked in turn, with no OF list, as
// Postgres's transformLockingClause recurses into an RTE_SUBQUERY.
// Names it cannot resolve here (tables and views) are appended to refs.
func lockBlock(s *Select, strength string, of []string, ctes map[string]*CTE, refs *[]lockRef) error {
	// A VALUES list: the parser lowers one to a chain of one-row
	// SELECTs, which would otherwise read as a set operation.
	if s.isValuesList() {
		return serr.New(strength + " cannot be applied to VALUES")
	}
	if err := lockShape(s, strength); err != nil {
		return err
	}
	// apply locks one FROM item; named is true when an OF list named
	// it, which turns the items Postgres skips silently into errors.
	apply := func(it FromItem, named bool) error {
		switch {
		case it.Lateral:
			if len(it.FuncArgs) == 1 {
				if sub, ok := it.FuncArgs[0].(*ExSub); ok && sub.Sel != nil {
					return lockBlock(sub.Sel, strength, nil, ctes, refs)
				}
			}
			return nil
		case it.FuncArgs != nil:
			// A function in FROM has no rows to lock.
			if named {
				return serr.New(strength + " cannot be applied to a function")
			}
			return nil
		}
		if c := ctes[it.Table]; c != nil {
			if !strings.HasPrefix(it.Table, derivedTable) {
				// A WITH query is skipped, as in Postgres, unless OF
				// names it.
				if named {
					return serr.New(strength + " cannot be applied to a WITH query")
				}
				return nil
			}
			if c.Sel == nil || (c.Sel.isValuesList() && !named) {
				return nil // (VALUES ...) AS v: skipped unless named
			}
			return lockBlock(c.Sel, strength, nil, ctes, refs)
		}
		*refs = append(*refs, lockRef{strength: strength, name: it.Table})
		return nil
	}
	if len(of) == 0 {
		for _, it := range s.From {
			if err := apply(it, false); err != nil {
				return err
			}
		}
		return nil
	}
	// OF names in their order, each matching the items whose reference
	// name it is (an aliased item answers to its alias only, as in
	// Postgres: FROM v x ... FOR UPDATE OF v is not found).
	for _, name := range of {
		found := false
		for _, it := range s.From {
			ref := it.Alias
			if ref == "" {
				ref = it.Table
			}
			if ref != name {
				continue
			}
			found = true
			if err := apply(it, true); err != nil {
				return err
			}
		}
		if !found {
			return serr.New(`relation "` + name + `" in ` + strength + ` clause not found in FROM clause`)
		}
	}
	return nil
}

// lockShape refuses a locked block whose rows are not table rows, in
// CheckSelectLocking's order and words.
func lockShape(s *Select, strength string) error {
	switch {
	case len(s.Union) > 0:
		return errLockNotAllowed(strength, "UNION/INTERSECT/EXCEPT")
	case s.Distinct:
		return errLockNotAllowed(strength, "DISTINCT clause")
	case s.GroupBy != nil:
		return errLockNotAllowed(strength, "GROUP BY clause")
	case s.Having != nil:
		return errLockNotAllowed(strength, "HAVING clause")
	case s.isAggregate():
		// GROUP BY and HAVING were reported above, so this is an
		// aggregate in the select list or ORDER BY.
		return errLockNotAllowed(strength, "aggregate functions")
	case hasWindow(s):
		return errLockNotAllowed(strength, "window functions")
	}
	for _, it := range s.Items {
		if exprHasSRF(it.Ex) {
			return errLockNotAllowed(strength, "set-returning functions in the target list")
		}
	}
	return nil
}

// errLockNotAllowed is Postgres's refusal of a locking clause on a query
// shape (0A000 on the wire).
func errLockNotAllowed(strength, with string) error {
	return serr.New(strength + " is not allowed with " + with)
}

// isValuesList reports whether s is a lowered VALUES list and nothing
// more: a set operation the parser appended after the rows
// (VALUES (1) UNION SELECT 2) makes it a set operation instead.
func (s *Select) isValuesList() bool {
	return s.valuesRows > 0 && len(s.Union) == s.valuesRows-1
}

// cteIndex maps WITH entries by name for checkLocking.
func cteIndex(ctes []CTE) map[string]*CTE {
	if len(ctes) == 0 {
		return nil
	}
	m := make(map[string]*CTE, len(ctes))
	for i := range ctes {
		m[ctes[i].Name] = &ctes[i]
	}
	return m
}

// stmtLockRoots returns the SELECTs of a parsed statement that can carry
// a locking clause, for checkLocking. UPDATE, DELETE and INSERT ...
// VALUES hold theirs in expressions (a WHERE subquery and the like),
// which a synthetic SELECT over those parts lets eachSelect reach; the
// synthetic block has no clause of its own.
func stmtLockRoots(st Statement) []*Select {
	switch s := st.(type) {
	case *Select:
		return []*Select{s}
	case *Insert:
		syn := &Select{Items: s.RetItems}
		for _, row := range s.Rows {
			for _, v := range row {
				if ex, ok := v.(Expr); ok {
					syn.Items = append(syn.Items, SelectItem{Ex: ex})
				}
			}
		}
		if oc := s.Conflict; oc != nil {
			for _, ex := range oc.SetEx {
				syn.Items = append(syn.Items, SelectItem{Ex: ex})
			}
			syn.Where = oc.Where
		}
		if s.Query != nil {
			return []*Select{s.Query, syn}
		}
		return []*Select{syn}
	case *Update:
		syn := &Select{From: s.From, Where: s.Where, Items: s.RetItems}
		for _, ex := range s.SetEx {
			syn.Items = append(syn.Items, SelectItem{Ex: ex})
		}
		return []*Select{syn}
	case *Delete:
		return []*Select{{From: s.Using, Where: s.Where, Items: s.RetItems}}
	case *Explain:
		return stmtLockRoots(s.Stmt)
	}
	return nil
}

// checkStmtLocking is checkLocking over a whole parsed statement (its
// WITH entries already attached), keeping the names that may be views
// on the statement for dispatch.
func checkStmtLocking(st Statement) error {
	roots := stmtLockRoots(st)
	var with []CTE
	switch s := st.(type) {
	case *Select:
		with = s.With
	case *Insert:
		if s.Query != nil {
			with = s.Query.With
		}
	case *Explain:
		return checkStmtLocking(s.Stmt)
	}
	refs, err := checkLocking(roots, cteIndex(with))
	if err != nil {
		return err
	}
	setLockViews(st, refs)
	return nil
}

// setLockViews keeps refs on the statement node dispatch reads them
// from (lockViewsOf).
func setLockViews(st Statement, refs []lockRef) {
	if len(refs) == 0 {
		return
	}
	switch s := st.(type) {
	case *Select:
		s.lockViews = refs
	case *Insert:
		s.lockViews = refs
	case *Update:
		s.lockViews = refs
	case *Delete:
		s.lockViews = refs
	case *Explain:
		setLockViews(s.Stmt, refs)
	}
}

// lockViewsOf returns what setLockViews kept on st.
func lockViewsOf(st Statement) []lockRef {
	switch s := st.(type) {
	case *Select:
		return s.lockViews
	case *Insert:
		return s.lockViews
	case *Update:
		return s.lockViews
	case *Delete:
		return s.lockViews
	case *Explain:
		return lockViewsOf(s.Stmt)
	}
	return nil
}

// lockedViews checks the bodies of the views among refs as locked
// (the execution half of checkLocking). A name that is not a view is a
// table, or missing, which the executor reports in its own words; a
// view whose body does not parse is left to it the same way. depth
// bounds a cycle of views, which materialization refuses.
func (d *DB) lockedViews(refs []lockRef, depth int) error {
	for _, ref := range refs {
		vd := d.e.View(ref.name)
		if vd == nil || depth >= maxViewDepth {
			continue
		}
		st, err := d.parseView(vd.Query)
		if err != nil {
			continue
		}
		sel, ok := st.(*Select)
		if !ok {
			continue
		}
		var inner []lockRef
		if err := lockBlock(sel, ref.strength, nil, cteIndex(sel.With), &inner); err != nil {
			return err
		}
		if err := d.lockedViews(inner, depth+1); err != nil {
			return err
		}
	}
	return nil
}
