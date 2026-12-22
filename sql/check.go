package sql

// check.go: CHECK constraints. The table descriptor stores each
// check's expression as source text (the engine treats it as opaque);
// this file validates and names checks at CREATE TABLE, re-parses
// them at write time, and evaluates them per row — a row is rejected
// only when a check is definitely false, so NULLs pass, per SQL.

import (
	"fmt"
	"strings"

	"github.com/rohanthewiz/bytdb"
	"github.com/rohanthewiz/serr"
)

// resolveChecks validates a CREATE TABLE's check constraints against
// its declared columns and returns them named and rendered for the
// descriptor. Default names follow Postgres (checkName).
func resolveChecks(ct *CreateTable, cols []bytdb.Column) ([]bytdb.CheckDesc, error) {
	if len(ct.Checks) == 0 {
		return nil, nil
	}
	synth := &bytdb.TableDesc{Name: ct.Table, Columns: cols}
	sc := &scope{tables: []scopeTable{{name: ct.Table, desc: synth}}, width: len(cols)}
	taken := map[string]bool{}
	for _, ck := range ct.Checks {
		if ck.Name != "" {
			if taken[ck.Name] {
				return nil, serr.New("duplicate constraint name", "table", ct.Table, "constraint", ck.Name)
			}
			taken[ck.Name] = true
		}
	}
	out := make([]bytdb.CheckDesc, len(ct.Checks))
	for i, ck := range ct.Checks {
		if _, err := validateCheckExpr(sc, ck.Ex); err != nil {
			return nil, err
		}
		name := ck.Name
		if name == "" {
			name = checkName(ct.Table, ck.Ex, taken)
			taken[name] = true
		}
		out[i] = bytdb.CheckDesc{Name: name, Expr: ck.Text}
	}
	return out, nil
}

// checkName is the name Postgres gives an unnamed CHECK: table_col_check
// when the expression reads exactly one column, table_check when it reads
// none or several, numbered in the label (check1, check2) past a taken
// name, and shortened to 63 bytes by makeObjectName's rule (N-063).
//
// Only the expression decides. Where the CHECK was written does not
// (N-182): a int CHECK (b > 0) is t_b_check, and CHECK (a > 0) after the
// columns is t_a_check, the same as beside a.
func checkName(table string, ex Expr, taken map[string]bool) string {
	col, several := "", false
	walkExpr(ex, func(sub Expr) bool {
		if c, ok := sub.(*ExCol); ok {
			several = several || col != "" && col != c.Col.Name
			col = c.Col.Name
		}
		return true
	})
	if several {
		col = ""
	}
	name := bytdb.MakeObjectName(table, col, "check")
	for n := 1; taken[name]; n++ {
		name = bytdb.MakeObjectName(table, col, fmt.Sprintf("check%d", n))
	}
	return name
}

// validateCheckExpr enforces what a check expression may contain:
// columns of its own table, literals, and row-level operations — no
// aggregates, subqueries, or placeholders — and returns it typed
// against the table.
func validateCheckExpr(sc *scope, ex Expr) (Expr, error) {
	if err := validateRowExpr(sc, ex, "check constraints", "check constraint"); err != nil {
		return nil, err
	}
	// Type it now so a comparison Postgres has no operator for is
	// refused at CREATE/ADD, not on the first insert. ADD CHECK
	// evaluates the typed tree against existing rows; the stored text
	// is retyped the same way (tableChecks) for later writes.
	return typeRowExpr(sc, ex)
}

// validateRowExpr is the shared rule for expressions evaluated against
// one stored row with no statement around them — CHECK constraints and
// ALTER COLUMN TYPE's USING: own-table columns, literals, and row-level
// operations only. plural and singular name the construct in messages
// the way Postgres does ("... not allowed in check constraints",
// "cannot use subquery in check constraint").
func validateRowExpr(sc *scope, ex Expr, plural, singular string) error {
	if fn := findAgg(ex); fn != AggNone {
		return serr.New("aggregate functions are not allowed in "+plural,
			"function", fn.name())
	}
	var fail error
	walkExpr(ex, func(sub Expr) bool {
		if fail != nil {
			return false
		}
		// A set-returning call or a window function needs rows around it
		// (a FROM, a partition), and a row expression has exactly one
		// row. Postgres refuses both at definition time, and so does this
		// (NP-36). They used to be accepted. A window function then failed
		// on every later insert, and a set function's first value was
		// taken silently.
		if isSRFCall(sub) {
			fail = errSRFNotAllowed(plural)
			return false
		}
		switch n := sub.(type) {
		case *ExWindow:
			fail = serr.New("window functions are not allowed in " + plural)
			return false
		case *ExSub:
			fail = serr.New("cannot use subquery in " + singular)
			return false
		case *ExLit:
			if _, ok := n.Val.(Param); ok {
				fail = serr.New("placeholders are not allowed in " + plural)
				return false
			}
		case *ExFunc:
			// Row expressions are evaluated where no statement
			// transaction exists — inside a DDL transaction (USING, a new
			// CHECK's validation) or per row of other statements (CHECK)
			// — so a sequence function has no transaction to draw in
			// (it panicked on the nil one: deep-look D-18), and a draw
			// from inside DDL would be an engine write the DDL itself
			// blocks. A CHECK that consumes sequence values on every
			// evaluation would be wrong regardless.
			switch n.Name {
			case "nextval", "setval", "currval", "lastval":
				fail = serr.New("sequence functions are not allowed in "+plural, "function", n.Name)
				return false
			}
		case *ExCol:
			if _, err := sc.resolve(n.Col); err != nil {
				fail = err
				return false
			}
		}
		return true
	})
	return fail
}

// namedCheck is one stored check, parsed back for evaluation.
type namedCheck struct {
	name string
	ex   Expr
}

// tableChecks parses a table's stored check constraints; nil when the
// table has none.
func tableChecks(desc *bytdb.TableDesc) ([]namedCheck, error) {
	if len(desc.Checks) == 0 {
		return nil, nil
	}
	out := make([]namedCheck, len(desc.Checks))
	sc := tableScope(desc.Name, desc)
	for i, ck := range desc.Checks {
		ex, err := parseCheckExpr(ck.Expr)
		if err != nil {
			return nil, serr.Wrap(err, "op", "parse check constraint", "constraint", ck.Name)
		}
		// Typed against the table, so CHECK (day >= '2000-01-01') on a
		// date column compares dates. The literal used to stay a string
		// the comparison could not use, and the check never failed: a
		// declared constraint that was not enforced (deep-look D-23).
		if ex, err = typeRowExpr(sc, ex); err != nil {
			return nil, serr.Wrap(err, "op", "type check constraint", "constraint", ck.Name)
		}
		out[i] = namedCheck{ck.Name, ex}
	}
	return out, nil
}

// checkRow evaluates every check against one row of desc's table (vals
// in declared column order), erroring on the first definitely-false
// one. The error's DETAIL is the row, as Postgres reports it: "Failing
// row contains (5, v, -1)." (N-073).
func checkRow(env *exEnv, desc *bytdb.TableDesc, checks []namedCheck, vals []any) error {
	table := desc.Name
	rowEnv := *env // one copy per row, not per check
	rowEnv.row = vals
	for _, ck := range checks {
		t, err := evalTruth(&rowEnv, ck.ex)
		if err != nil {
			return serr.Wrap(err, "constraint", ck.name)
		}
		if t == triFalse {
			// table and constraint become the ErrorResponse's t and n
			// fields (N-062), which ORMs read to map the violation.
			return bytdb.KindErr(0, `new row for relation "`+table+
				`" violates check constraint "`+ck.name+`"`, []error{bytdb.ErrCheck},
				"detail", bytdb.FailingRowDetail(desc, vals),
				"table", table, "constraint", ck.name)
		}
	}
	return nil
}

// execAddConstraint handles ALTER TABLE ... ADD CHECK: the expression
// is validated against the table's columns, named by convention when
// unnamed, and every existing row must satisfy it — evaluated in the
// transaction that publishes the descriptor, so no write slips in
// between.
func (d *DB) execAddConstraint(s *AddConstraint) (*Result, error) {
	desc := d.e.TableShared(s.Table)
	if desc == nil {
		return nil, noSuchTable(s.Table)
	}
	sc := &scope{tables: []scopeTable{{name: s.Table, desc: desc}}, width: len(desc.Columns)}
	// The typed tree, not the parsed one: untyped, d >= '2020-01-01'
	// compared a date with a string and failed, ts::date compared raw
	// microseconds, and m1 / m2 on money did integer division — so the
	// validation scan judged existing rows differently from the writes
	// that would later be judged by the retyped stored text (NP-23).
	typed, err := validateCheckExpr(sc, s.Check.Ex)
	if err != nil {
		return nil, err
	}
	name := s.Check.Name
	if name == "" {
		taken := map[string]bool{}
		for _, ck := range desc.Checks {
			taken[ck.Name] = true
		}
		name = checkName(s.Table, s.Check.Ex, taken)
	}
	// Checks cannot hold subqueries, so evaluation never needs a
	// transaction in the environment.
	env := &exEnv{d: d, sc: sc}
	rowEnv := *env // reused across the validation scan; only .row varies
	err = d.e.AddCheck(s.Table, bytdb.CheckDesc{Name: name, Expr: s.Check.Text},
		func(row bytdb.Row) error {
			rowEnv.row = row.Vals
			t, err := evalTruth(&rowEnv, typed)
			if err != nil {
				return serr.Wrap(err, "constraint", name)
			}
			if t == triFalse {
				return serr.New(`check constraint "` + name + `" of relation "` +
					s.Table + `" is violated by some row`)
			}
			return nil
		})
	if err != nil {
		return nil, err
	}
	return &Result{}, nil
}

// execDropConstraint handles ALTER TABLE ... DROP CONSTRAINT for
// CHECK, FOREIGN KEY and UNIQUE constraints (they share a namespace,
// as in Postgres). The primary key is structural in bytdb — it can be
// replaced (ReplacePrimaryKey) but never dropped alone.
//
// Lookup order is check → FK → unique index → pkey hint. Each kind
// drops in its own engine transaction; only the first match runs, so
// no statement ever touches two kinds.
func (d *DB) execDropConstraint(s *DropConstraint) (*Result, error) {
	desc := d.e.TableShared(s.Table)
	if desc == nil {
		return nil, noSuchTable(s.Table)
	}
	existed, err := d.e.DropCheck(s.Table, s.Name)
	if err != nil {
		return nil, err
	}
	if !existed {
		if existed, err = d.e.DropForeignKey(s.Table, s.Name); err != nil {
			return nil, err
		}
	}
	// A unique constraint is a unique index in bytdb: UNIQUE (cols)
	// lowers to one, which pg_constraint and table_constraints list as a
	// UNIQUE constraint. The name those catalogs show must therefore be
	// droppable here, or a migration tool diffing pg_constraint would
	// emit a DROP CONSTRAINT that fails.
	//
	// A unique index made by CREATE UNIQUE INDEX (IndexOnly) is no
	// constraint, and the catalogs no longer list it. Postgres would
	// refuse to drop it as one. bytdb still accepts it, as it did when
	// the catalog listed every unique index as a constraint. Accepting
	// keeps those statements working and only turns Postgres's error into
	// success. A plain index still falls through to "does not exist", as
	// in Postgres. Engine.DropIndex refuses when a foreign key depends on
	// the index's uniqueness, the same guard DROP INDEX gets, and
	// CASCADE drops those foreign keys as it does there.
	var deps []bytdb.Dependent
	if !existed {
		if ix := desc.Index(s.Name); ix != nil && ix.Unique {
			if deps, err = d.e.DropIndexWith(s.Table, s.Name, dropOpts(s.Cascade)); err != nil {
				return nil, err
			}
			existed = true
		}
	}
	if !existed {
		if s.Name == bytdb.PKConstraintName(s.Table) {
			return nil, serr.New(`cannot drop constraint "`+s.Name+`" of relation "`+s.Table+`"`,
				"hint", "a bytdb table always has a primary key; replace it with DROP CONSTRAINT "+
					s.Name+", ADD PRIMARY KEY (...)")
		}
		if s.IfExists {
			return &Result{Notice: `constraint "` + s.Name + `" of relation "` +
				s.Table + `" does not exist, skipping`}, nil
		}
		return nil, serr.New(`constraint "` + s.Name + `" of relation "` +
			s.Table + `" does not exist`)
	}
	return &Result{Notice: strings.Join(cascadeNotices(deps), "\n")}, nil
}

// checkColumnUnmentioned rejects renaming a column a check constraint
// mentions: check expressions are stored as text, so the rename would
// silently orphan the constraint. Postgres allows it, since it stores
// the expression by column number. Dropping such a column is no longer
// refused here: the engine drops the CHECK with the column, as Postgres
// does (N-056, drop.go). verb names the change in the message.
func (d *DB) checkColumnUnmentioned(table, col, verb string) error {
	desc := d.e.TableShared(table)
	if desc == nil {
		return nil // the engine reports the missing table
	}
	checks, err := tableChecks(desc)
	if err != nil {
		return err
	}
	for _, ck := range checks {
		used := false
		walkExpr(ck.ex, func(sub Expr) bool {
			if c, ok := sub.(*ExCol); ok && c.Col.Name == col &&
				(c.Col.Table == "" || c.Col.Table == table) {
				used = true
			}
			return !used
		})
		if used {
			return serr.New(`cannot `+verb+` column "`+col+`" of table "`+table+
				`" because other objects depend on it`, "constraint", ck.name)
		}
	}
	return nil
}

// requalifyCheck rewrites a stored CHECK text for a table renamed from
// one name to another: every qualifier naming the old table — an
// identifier, quoted or not, followed by "." — is replaced by the new
// name, quoted as needed; the rest of the text is kept byte for byte.
// A check can name no other table (validateRowExpr), so any such
// qualifier is the table's own. The token's span runs from its start to
// the ".", so a quoted spelling ("Old"."a") is replaced whole.
func requalifyCheck(text, from, to string) (string, error) {
	toks, err := lex(text)
	if err != nil {
		return "", err
	}
	var b strings.Builder
	last := 0
	for i := 0; i+1 < len(toks); i++ {
		t, next := toks[i], toks[i+1]
		if (t.kind != tIdent && t.kind != tQIdent) || t.text != from ||
			next.kind != tOp || next.text != "." {
			continue
		}
		// Not the column part of a qualified name (x.t.a): the token
		// before must not be a ".".
		if i > 0 && toks[i-1].kind == tOp && toks[i-1].text == "." {
			continue
		}
		b.WriteString(text[last:t.pos])
		b.WriteString(quoteIdent(to))
		last = next.pos
	}
	if last == 0 {
		return text, nil
	}
	b.WriteString(text[last:])
	return b.String(), nil
}
