package sql

import (
	"strings"

	"github.com/rohanthewiz/bytdb"
	"github.com/rohanthewiz/serr"
)

// StmtInfo describes a prepared statement without executing it — what
// a wire protocol needs at Parse and Describe time: the command word,
// the inferred type of each placeholder, and the output shape a
// SELECT will produce.
type StmtInfo struct {
	// Command is the statement's command tag word(s): SELECT, INSERT,
	// UPDATE, DELETE, EXPLAIN, CREATE TABLE, DROP TABLE, ALTER TABLE,
	// CREATE INDEX, DROP INDEX, BEGIN, START TRANSACTION, COMMIT, or
	// ROLLBACK.
	Command string
	// Params holds one inferred type per placeholder, $1 first: the
	// type of the column each placeholder is compared against,
	// inserted into, or assigned to (a HAVING placeholder compared to
	// an aggregate takes the aggregate's result type). When the same
	// $n appears in differently-typed positions the first position
	// wins; a $n the statement never mentions stays "".
	Params []bytdb.ColType
	// Cols and Types are the output columns a SELECT will produce, in
	// order; empty for statements that return no rows.
	Cols  []string
	Types []bytdb.ColType
}

// Describe resolves the prepared statement against the current
// catalog. It fails where execution would: on tables or columns the
// statement names that do not exist.
func (s *Stmt) Describe() (*StmtInfo, error) { return s.DescribeParams(nil) }

// DescribeParams is Describe for a statement whose placeholders have
// declared types, as the wire protocol's Parse declares them: types[i]
// is $i+1's, and "" or a missing entry leaves it to inference. A
// declared type is reported in Params as given, and one that fixes a
// type (see TypedArg) types the statement as executing it with a
// TypedArg of that type will: select $1 declared timestamptz describes
// a timestamptz column, and $1 + interval '1 day' resolves as timestamp
// arithmetic. A declared text-form type (text, jsonb, money, text[])
// leaves the placeholder untyped, as its TypedArg binds.
func (s *Stmt) DescribeParams(types []bytdb.ColType) (*StmtInfo, error) {
	info := &StmtInfo{Command: command(s.st), Params: make([]bytdb.ColType, s.n)}
	// Declarations win over inference: note fills only what is still "".
	copy(info.Params, types)
	note := func(v any, t bytdb.ColType) {
		if p, ok := v.(Param); ok && info.Params[p-1] == "" {
			info.Params[p-1] = t
		}
	}
	st, err := declareParams(s.st, s.n, types)
	if err != nil {
		return nil, err
	}
	if err := s.db.describeInto(st, note, info); err != nil {
		return nil, err
	}
	return info, nil
}

// describeInto infers a statement's parameter types and output shape
// into info.
func (d *DB) describeInto(st Statement, note func(any, bytdb.ColType), info *StmtInfo) error {
	// Describe sees the statement as execution will: typed by the bind
	// pass, whose context typing is also what gives placeholders their
	// types — $1 in id IN ($1, $2), in i + $1, under a cast, in a
	// subquery (deep-look D-23/D-25). The specific inferences below then
	// fill in what the pass leaves (INSERT targets, LIMIT counts).
	noteNestedLimitParams(st, note)
	typed, err := d.typeStatement(st, note)
	if err != nil {
		return err
	}
	st = typed
	lk := d.shapeLookup(d.e.TableShared)
	switch st := st.(type) {
	case *Explain:
		// Parameters are the inner statement's; the output is always
		// one text column of plan lines.
		if err := d.describeInto(st.Stmt, note, &StmtInfo{}); err != nil {
			return err
		}
		info.Cols = []string{"QUERY PLAN"}
		info.Types = []bytdb.ColType{bytdb.TString}
	case *Insert:
		desc, _ := lk(st.Table)
		if desc == nil {
			return noSuchTable(st.Table)
		}
		var colTypes []bytdb.ColType
		if st.Cols == nil {
			for _, c := range desc.Columns {
				colTypes = append(colTypes, c.Type)
			}
		} else {
			for _, name := range st.Cols {
				i := desc.ColIndex(name)
				if i < 0 {
					return noSuchColumn(st.Table, name)
				}
				colTypes = append(colTypes, desc.Columns[i].Type)
			}
		}
		for _, row := range st.Rows {
			for j, v := range row {
				if j >= len(colTypes) { // arity mismatches error at execution
					continue
				}
				// As in UPDATE's SET expressions: a placeholder inside an
				// expression value infers as the target column's type,
				// best-effort ($1 + 1 in an int column infers int).
				if ex, ok := v.(Expr); ok {
					t := colTypes[j]
					noteExprVals(ex, func(v any) { note(v, t) })
				} else {
					note(v, colTypes[j])
				}
			}
		}
		if oc := st.Conflict; oc != nil && oc.Update {
			for name, v := range oc.Set {
				i := desc.ColIndex(name)
				if i < 0 {
					return noSuchColumn(st.Table, name)
				}
				note(v, desc.Columns[i].Type)
			}
			// As in UPDATE: a placeholder inside a SET expression infers
			// as the target column's type, best-effort.
			for name, ex := range oc.SetEx {
				i := desc.ColIndex(name)
				if i < 0 {
					return noSuchColumn(st.Table, name)
				}
				t := desc.Columns[i].Type
				noteExprVals(ex, func(v any) { note(v, t) })
			}
			ocSc := &scope{tables: []scopeTable{
				{name: st.Table, desc: desc},
				{name: "excluded", desc: desc, off: len(desc.Columns)},
			}, width: 2 * len(desc.Columns)}
			if err := inferPredParams(oc.Where, columnType(ocSc), note); err != nil {
				return err
			}
		}
		// INSERT ... SELECT: a bare placeholder in the query's output
		// takes its target column's type (NP-32), as Postgres coerces
		// an unknown parameter to the column it is inserted into. It was
		// left unknown, so a driver encoded insert into t (id) select $1
		// as text. Placeholders deeper in the query (its WHERE, say)
		// are the typing pass's, already noted above.
		if st.Query != nil {
			noteInsertQueryParams(st.Query, colTypes, note)
		}
		sc, err := buildScope(lk, []FromItem{{Table: st.Table}})
		if err != nil {
			return err
		}
		if err := describeReturning(sc, &st.Returning, info); err != nil {
			return err
		}
	case *Update:
		// SET and WHERE see the target under its alias plus the FROM
		// tables. RETURNING sees the target alone, as execution and the
		// typing pass scope them (NP-32). Both used to be the bare table
		// name with no FROM, so an aliased or joined UPDATE failed to
		// Describe, and with it every extended-protocol Parse of one.
		sc, retSc, err := dmlScopes(lk, st.Table, st.Alias, st.From)
		if err != nil {
			return err
		}
		desc := sc.tables[0].desc
		for name, v := range st.Set {
			i := desc.ColIndex(name)
			if i < 0 {
				return noSuchColumn(st.Table, name)
			}
			note(v, desc.Columns[i].Type)
		}
		// Placeholders inside a SET expression infer as the target
		// column's type — best-effort, but right for the dominant shape
		// (SET age = age + $1), and note keeps the first inference, so a
		// $n also compared against a column elsewhere is unaffected.
		for name, ex := range st.SetEx {
			i := desc.ColIndex(name)
			if i < 0 {
				return noSuchColumn(st.Table, name)
			}
			t := desc.Columns[i].Type
			noteExprVals(ex, func(v any) { note(v, t) })
		}
		if err := inferPredParams(st.Where, columnType(sc), note); err != nil {
			return err
		}
		if err := describeReturning(retSc, &st.Returning, info); err != nil {
			return err
		}
	case *Delete:
		sc, retSc, err := dmlScopes(lk, st.Table, st.Alias, st.Using) // as UPDATE's
		if err != nil {
			return err
		}
		if err := inferPredParams(st.Where, columnType(sc), note); err != nil {
			return err
		}
		if err := describeReturning(retSc, &st.Returning, info); err != nil {
			return err
		}
	case *ShowVar:
		// The output column is named after the parameter, as Postgres
		// names it; the shape is knowable without touching the catalog.
		if st.Name == "all" {
			info.Cols = []string{"name", "setting", "description"}
			info.Types = []bytdb.ColType{bytdb.TString, bytdb.TString, bytdb.TString}
		} else {
			info.Cols = []string{st.Name}
			info.Types = []bytdb.ColType{bytdb.TString}
		}
	case *Select:
		// CTEs and referenced views register as statically shaped
		// virtual tables so their names resolve without execution.
		dd, err := d.staticViews(st)
		if err != nil {
			return err
		}
		if dd, err = dd.staticWith(st); err != nil {
			return err
		}
		lk = dd.shapeLookup(dd.e.TableShared)
		// A UNION's names are its first arm's and its types are
		// resolved across every arm (describeSelect, N-070); each arm
		// contributes its parameter positions.
		res := &Result{}
		if err := describeSelect(lk, st, note, res); err != nil {
			return err
		}
		info.Cols, info.Types = res.Cols, res.Types
	}
	return nil
}

// dmlScopes builds an UPDATE or DELETE's two scopes: the one SET and
// WHERE resolve against (the target under its alias, then the FROM /
// USING tables, as typer.targetScope builds it) and the RETURNING one.
// RETURNING sees the same joined scope when there are FROM / USING
// tables (N-138: RETURNING b.w, and * listing every item's columns, as
// execution's prepareReturningJoined resolves it), and the target alone,
// under the same name, otherwise.
func dmlScopes(lk tableLookup, table, alias string, more []FromItem) (*scope, *scope, error) {
	items := append([]FromItem{{Table: table, Alias: alias}}, more...)
	sc, err := buildScope(lk, items)
	if err != nil {
		return nil, nil, err
	}
	if len(more) > 0 {
		return sc, sc, nil
	}
	return sc, tableScope(targetName(table, alias), sc.tables[0].desc), nil
}

// noteInsertQueryParams notes each bare placeholder among an INSERT ...
// SELECT query's outputs as its target column's type. Every arm of a
// set operation feeds the same columns, so each is walked.
func noteInsertQueryParams(q *Select, colTypes []bytdb.ColType, note func(any, bytdb.ColType)) {
	for i, it := range q.Items {
		if i >= len(colTypes) {
			break // an arity mismatch errors at execution
		}
		switch {
		case it.IsLit:
			if p, ok := it.Lit.(Param); ok {
				note(p, colTypes[i])
			}
		case it.Ex != nil:
			if l, ok := it.Ex.(*ExLit); ok {
				if p, ok := l.Val.(Param); ok {
					note(p, colTypes[i])
				}
			}
		}
	}
	for _, arm := range q.Union {
		noteInsertQueryParams(arm.Sel, colTypes, note)
	}
}

// describeReturning fills a DML statement's output shape from its
// RETURNING clause — the piece that makes INSERT ... RETURNING work
// over the extended protocol, where clients learn the row description
// from Describe before any row is produced. Without the clause the
// statement keeps its rowless shape.
func describeReturning(sc *scope, r *Returning, info *StmtInfo) error {
	if !r.hasReturning() {
		return nil
	}
	res := &Result{}
	if _, _, err := projectSelect(sc, r.retSelect(), res); err != nil {
		return err
	}
	info.Cols, info.Types = res.Cols, res.Types
	return nil
}

// describeSelect infers a SELECT's parameter types and output shape
// without executing it. For a set-operation chain (UNION, INTERSECT,
// EXCEPT, VALUES) the column names are the first arm's and the types
// are resolved across all arms by setOpTypes, exactly as execUnion
// resolves them, so a statement's Describe, a CTE's static shape and
// a view's shape all match the rows execution produces (N-070).
// Before N-070 only the first arm's types were reported, and SELECT 1
// UNION SELECT 2.5 described as bigint while its rows were numeric.
func describeSelect(lk tableLookup, st *Select, note func(any, bytdb.ColType), res *Result) error {
	if err := describeCore(lk, st, note, res); err != nil {
		return err
	}
	if len(st.Union) == 0 {
		return nil
	}
	armTypes := make([][]bytdb.ColType, 1, len(st.Union)+1)
	armTypes[0] = res.Types
	for _, arm := range st.Union {
		ar := &Result{}
		if err := describeCore(lk, arm.Sel, note, ar); err != nil {
			return err
		}
		if len(ar.Cols) != len(res.Cols) {
			return serr.New("each " + arm.Op.String() + " query must have the same number of columns")
		}
		armTypes = append(armTypes, ar.Types)
	}
	types, err := setOpTypes(armTypes, chainOps(st.Union), true)
	if err != nil {
		return err
	}
	res.Types = types
	return nil
}

// describeCore infers one SELECT core's parameter types and output
// shape without executing it; a chain's arms are describeSelect's.
func describeCore(lk tableLookup, st *Select, note func(any, bytdb.ColType), res *Result) error {
	// LIMIT/OFFSET counts are integers by definition; declaring the
	// type here lets wire drivers that encode bindings by the described
	// OID send them as int8 rather than text.
	if st.LimitParam != 0 {
		note(st.LimitParam, bytdb.TInt)
	}
	if st.OffsetParam != 0 {
		note(st.OffsetParam, bytdb.TInt)
	}
	sc, err := buildScope(lk, st.From)
	if err != nil {
		return err
	}
	for k, it := range st.From {
		if it.On != nil {
			if err := inferPredParams(it.On, columnType(sc.onScope(st.From, k)), note); err != nil {
				return err
			}
		}
	}
	if err := inferPredParams(st.Where, columnType(sc), note); err != nil {
		return err
	}
	if err := inferPredParams(st.Having, itemType(sc), note); err != nil {
		return err
	}
	// Select-list placeholders are generally untyped (they present as
	// text on the wire), but a window function's extra arguments are
	// knowable: LAG/LEAD's offset and NTH_VALUE's n are integers, and
	// LAG/LEAD's default takes the value argument's type. Inferring
	// them keeps the lag(v, $1, $2) shape working for wire drivers
	// that encode bindings by the described type.
	noteWin := func(e Expr) {
		walkExpr(e, func(sub Expr) bool {
			if w, ok := sub.(*ExWindow); ok {
				if l, ok := w.Offset.(*ExLit); ok {
					note(l.Val, bytdb.TInt)
				}
				if l, ok := w.Arg.(*ExLit); ok && w.Win == WinNtile {
					note(l.Val, bytdb.TInt) // ntile's bucket count (N-104)
				}
				if l, ok := w.Default.(*ExLit); ok {
					note(l.Val, exprType(sc, w.Arg))
				}
				// ROWS/GROUPS frame offsets count rows/groups — integers.
				// A RANGE offset is a distance on the window ORDER BY key,
				// so it takes the key's type: int offsets over a float key
				// still execute (mixed numerics compare), but a driver
				// encoding by described type needs the float OID to send
				// fractional offsets.
				if w.Frame != nil {
					ft := bytdb.TInt
					if w.Frame.Mode == FrameRange && len(w.OrderBy) == 1 {
						ft = exprType(sc, w.OrderBy[0].Ex)
						// A timestamp key's distance is an interval
						// (N-053), as is an interval key's and (N-064)
						// a date key's.
						if bytdb.IsTimestamp(ft) || ft == bytdb.TDate {
							ft = bytdb.TInterval
						}
					}
					if l, ok := w.Frame.Start.Offset.(*ExLit); ok {
						note(l.Val, ft)
					}
					if l, ok := w.Frame.End.Offset.(*ExLit); ok {
						note(l.Val, ft)
					}
				}
			}
			return true
		})
	}
	for _, it := range st.Items {
		noteWin(it.Ex)
	}
	for _, o := range st.OrderBy {
		noteWin(o.Ex)
	}
	if st.isAggregate() {
		// The star expansion execution does (N-107), so the described
		// columns are the ones the rows carry.
		est, err := expandAggStars(sc, st)
		if err != nil {
			return err
		}
		q, err := resolveAgg(sc, est, false)
		if err != nil {
			return err
		}
		q.resultCols(est, res)
		return nil
	}
	_, _, err = projectSelect(sc, st, res)
	return err
}

// Command is the statement's command tag word(s) — SELECT, INSERT,
// CREATE TABLE, ... — from the parse alone, without catalog access.
func (s *Stmt) Command() string { return command(s.st) }

// ReturnsRows reports whether the statement is a query, whose result
// is rows under a row description even when it has no columns: SELECT
// FROM t yields one empty row per row of t (N-150). A wire server
// describes such a statement with a RowDescription of zero fields and
// sends its empty DataRows, as Postgres does, where a statement that
// is not a query gets NoData. A nil Stmt (the empty query) is none.
func (s *Stmt) ReturnsRows() bool {
	if s == nil {
		return false
	}
	_, ok := s.st.(*Select)
	return ok
}

// command is the statement's command tag word(s).
func command(st Statement) string {
	if tc, ok := st.(*TxnControl); ok {
		return tc.Tag
	}
	if sv, ok := st.(*SetVar); ok {
		return sv.Tag
	}
	if ig, ok := st.(*Ignored); ok {
		return ig.Tag
	}
	switch st := st.(type) {
	case *Discard:
		if st.What == "temp" {
			return "DISCARD TEMP"
		}
		return "DISCARD " + strings.ToUpper(st.What)
	case *Deallocate:
		if st.Name == "" {
			return "DEALLOCATE ALL"
		}
		return "DEALLOCATE"
	}
	if ai, ok := st.(*AlterIfExists); ok {
		return command(ai.Stmt)
	}
	switch st.(type) {
	case *CreateTable:
		return "CREATE TABLE"
	case *DropTable:
		return "DROP TABLE"
	case *Truncate:
		return "TRUNCATE TABLE"
	case *Vacuum:
		return "VACUUM"
	case *ShowVar:
		return "SHOW"
	case *CreateView:
		return "CREATE VIEW"
	case *DropView:
		return "DROP VIEW"
	case *AddColumn, *DropColumn, *RenameTable, *RenameColumn,
		*AddConstraint, *AddFK, *AddUnique, *DropConstraint, *AlterOwner,
		*AlterColumnDefault, *AlterColumnNotNull, *AlterColumnType,
		*AlterColumnNoop, *AlterColumnRestart, *ReplacePrimaryKey:
		return "ALTER TABLE"
	case *CreateIndex:
		return "CREATE INDEX"
	case *DropIndex:
		return "DROP INDEX"
	case *RenameIndex:
		return "ALTER INDEX"
	case *CreateSequence:
		return "CREATE SEQUENCE"
	case *DropSequence:
		return "DROP SEQUENCE"
	case *AlterSequence:
		return "ALTER SEQUENCE"
	case *Insert:
		return "INSERT"
	case *Select:
		return "SELECT"
	case *Update:
		return "UPDATE"
	case *Delete:
		return "DELETE"
	case *Explain:
		return "EXPLAIN"
	}
	return ""
}

// inferPredParams notes, for every leaf predicate comparing an item
// to a placeholder, the item's type as the placeholder's.
func inferPredParams(e BoolExpr, typeOf func(SelectItem) (bytdb.ColType, error), note func(any, bytdb.ColType)) error {
	return walkPreds(e, func(pr *Pred) error {
		if _, ok := pr.Val.(Param); !ok {
			return nil
		}
		// jsonb's key-existence operators take keys, not documents:
		// Postgres types the right side of ? as text and of ?| / ?& as
		// text[]. Taking the left item's type here described doc ? $1's
		// placeholder as jsonb, so a driver encoding its argument by the
		// described OID sent 'k' as json input and got 22P02 (N-131).
		// The types are fixed, so the left item need not be typed.
		switch pr.Op {
		case OpKeyExists:
			note(pr.Val, bytdb.TString)
			return nil
		case OpKeyExistsAny, OpKeyExistsAll:
			note(pr.Val, bytdb.TTextArray)
			return nil
		}
		t, err := typeOf(pr.Item)
		if err != nil {
			return err
		}
		note(pr.Val, t)
		return nil
	})
}

// columnType types a plain column item against a scope (WHERE and ON
// predicates).
func columnType(sc *scope) func(SelectItem) (bytdb.ColType, error) {
	return func(it SelectItem) (bytdb.ColType, error) {
		ord, err := sc.resolve(it.Col)
		if err != nil {
			return "", err
		}
		return sc.column(ord).Type, nil
	}
}

// itemType types a HAVING item: a plain column, or an aggregate with
// resultCols' typing — COUNT -> int, AVG -> float, SUM/MIN/MAX -> the
// argument's type.
func itemType(sc *scope) func(SelectItem) (bytdb.ColType, error) {
	return func(it SelectItem) (bytdb.ColType, error) {
		if t, ok := it.Agg.fixedType(); ok { // count, the D-53 aggregates
			return t, nil
		}
		ord, err := sc.resolve(it.Col)
		if err != nil {
			return "", err
		}
		c := sc.column(ord)
		return sumAvgType(it.Agg, sumArgType(it.Agg, c.Type, int8Col(c, sc.storedOrd(ord)))), nil // N-094
	}
}

// noteNestedLimitParams notes every LIMIT/OFFSET placeholder in a
// statement as bigint, wherever its SELECT sits: a derived table (the
// parser wraps one as a synthetic CTE), a WITH body, a UNION arm, a
// subquery in an expression, an INSERT's query, an UPDATE or DELETE's
// WHERE. describeCore notes the top level's; a nested one stayed
// unknown, so a driver sent its value as text and binding refused it
// ("LIMIT requires a non-negative integer", got "3" (string)), where
// Postgres types the parameter bigint everywhere (N-147).
//
// It runs before the typing pass because note keeps a placeholder's
// first inference, and a count is a bigint whatever else the pass might
// guess. For UPDATE and DELETE the walk starts at a synthetic SELECT
// carrying their WHERE (and SET expressions as items), which eachSelect
// then descends like any other; the root itself has no LIMIT.
func noteNestedLimitParams(st Statement, note func(any, bytdb.ColType)) {
	visit := func(s *Select) {
		if s.LimitParam != 0 {
			note(s.LimitParam, bytdb.TInt)
		}
		if s.OffsetParam != 0 {
			note(s.OffsetParam, bytdb.TInt)
		}
	}
	switch st := st.(type) {
	case *Select:
		eachSelect(st, visit)
	case *Insert:
		eachSelect(st.Query, visit) // nil-safe: VALUES has no query
	case *Update:
		root := &Select{Where: st.Where}
		for _, ex := range st.SetEx {
			root.Items = append(root.Items, SelectItem{Ex: ex})
		}
		eachSelect(root, visit)
	case *Delete:
		eachSelect(&Select{Where: st.Where}, visit)
	case *Explain:
		noteNestedLimitParams(st.Stmt, note)
	}
}
