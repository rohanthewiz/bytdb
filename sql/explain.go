package sql

// explain.go: EXPLAIN renders the plan the executor would run —
// which access path each table gets (point get, index scan, seq
// scan), what pushes into the scan (Index Cond) versus filters per
// row (Filter), and the join, aggregate, sort, and limit structure on
// top — as the indented tree Postgres prints. Costs are never shown:
// bytdb has no cost model, and inventing numbers would be worse than
// omitting them. Scalar subqueries render inline as (subquery)
// without their own plan nodes.

import (
	"fmt"
	"strconv"
	"strings"

	"github.com/rohanthewiz/bytdb"
	"github.com/rohanthewiz/serr"
)

// planNode is one node of the rendered plan tree.
type planNode struct {
	title    string
	details  []string
	children []*planNode
}

// renderPlan flattens the tree into Postgres's text shape: children
// prefixed with "->", detail lines indented two past their node.
func renderPlan(n *planNode, level int, out *[]string) {
	if level == 0 {
		*out = append(*out, n.title)
	} else {
		*out = append(*out, strings.Repeat(" ", level*6-4)+"->  "+n.title)
	}
	pad := strings.Repeat(" ", level*6+2)
	for _, d := range n.details {
		*out = append(*out, pad+d)
	}
	for _, c := range n.children {
		renderPlan(c, level+1, out)
	}
}

func (d *DB) execExplain(s *Explain) (*Result, error) {
	res := &Result{Cols: []string{"QUERY PLAN"}, Types: []bytdb.ColType{bytdb.TString}}
	err := d.read(func(tx *bytdb.Txn) error {
		x := &explainer{d: d, tx: tx, tmpl: map[*Pred]string{}}
		var root *planNode
		var err error
		switch st := s.Stmt.(type) {
		case *Select:
			root, err = x.selectNode(st)
		case *Insert:
			root, err = x.insertNode(st)
		case *Update:
			root, err = x.writeNode("Update", st.Table, st.Alias, st.From, st.Where)
		case *Delete:
			root, err = x.writeNode("Delete", st.Table, st.Alias, st.Using, st.Where)
		default:
			err = serr.New("EXPLAIN supports SELECT, INSERT, UPDATE, and DELETE")
		}
		if err != nil {
			return err
		}
		var lines []string
		renderPlan(root, 0, &lines)
		for _, l := range lines {
			res.Rows = append(res.Rows, []any{l})
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return res, nil
}

// explainer carries the plan-building context: tmpl maps the
// placeholder predicates synthesized for join templates to their real
// rendering ("(user_id = u.id)" instead of "(user_id = 0)").
type explainer struct {
	d    *DB
	tx   *bytdb.Txn
	tmpl map[*Pred]string
	// predType is the column type of each scan predicate's left column,
	// filled by scanNode, so a literal stored in its runtime form (a
	// timestamp's microsecond count, a uuid's 16 bytes) renders as the
	// typed literal Postgres prints instead.
	predType map[*Pred]bytdb.ColType
	// Set for a single-table SELECT whose scan yields ORDER BY order:
	// scanNode renders step0Plan instead of re-planning, and selectNode
	// drops the Sort node. Reset per SELECT core.
	step0Plan *plan
	orderElim bool
}

// --- statement nodes ---

// insertNode explains an INSERT. INSERT ... SELECT shows the query
// that produces its rows, as Postgres does (NP-32). It used to show a
// Values Scan whatever the source, so the plan never showed the scan
// that actually feeds the insert.
func (x *explainer) insertNode(s *Insert) (*planNode, error) {
	if x.tx.TableShared(s.Table) == nil {
		return nil, noSuchTable(s.Table)
	}
	src := &planNode{title: `Values Scan on "*VALUES*"`}
	if s.Query != nil {
		var err error
		if src, err = x.selectNode(s.Query); err != nil {
			return nil, err
		}
	}
	return &planNode{title: "Insert on " + targetDisplay(s.Table, s.Alias), children: []*planNode{src}}, nil
}

// targetDisplay is how a plan names the table a statement writes:
// Postgres's "Update on t x" for one with an alias, the bare name for
// one without (or whose alias repeats it).
func targetDisplay(table, alias string) string {
	if name := targetName(table, alias); name != table {
		return table + " " + name
	}
	return table
}

// writeNode explains an UPDATE or DELETE: the write on top of the
// scan, or join, that finds its rows.
//
// The target is read under its alias when it has one (UPDATE t AS x),
// and UPDATE ... FROM / DELETE ... USING join further tables (NP-32).
// The scan used to resolve the WHERE against the bare table name with
// no other tables in scope, so x.id, or any FROM table's column, failed
// with "no such table in FROM". That made both EXPLAIN and Describe
// (and with it every extended-protocol Parse) fail for those
// statements. The join plan is the one prepareFrom builds for
// execution, with the target as its first item, as execution joins it.
func (x *explainer) writeNode(verb, table, alias string, more []FromItem, where BoolExpr) (*planNode, error) {
	desc := x.tx.TableShared(table)
	if desc == nil {
		return nil, noSuchTable(table)
	}
	name := targetName(table, alias)
	display := targetDisplay(table, alias)
	var scan *planNode
	var err error
	// A write's scans fetch whole rows, never index entries alone: the
	// write needs every column of the rows it changes, and its FROM has
	// no SELECT's column analysis, so runJoinWith's coveredFirst never
	// takes it (N-161). Hence false below.
	if len(more) == 0 {
		scan, err = x.scanNode(desc, name, display, where, nil, nil, false)
	} else {
		items := targetFrom(table, alias, more)
		var fp *fromPlan
		if fp, err = prepareFrom(x.d.lookup(x.tx.TableShared), items, where); err != nil {
			return nil, err
		}
		x.step0Plan, x.orderElim = nil, false
		scan, err = x.fromNode(fp, false)
	}
	if err != nil {
		return nil, err
	}
	return &planNode{title: verb + " on " + display, children: []*planNode{scan}}, nil
}

// selectNode explains a whole SELECT: UNION arms under an Append,
// then Sort and Limit on top.
func (x *explainer) selectNode(s *Select) (*planNode, error) {
	var n *planNode
	var err error
	if len(s.Union) > 0 {
		app := &planNode{title: "Append"}
		head := *s
		head.Union, head.OrderBy = nil, nil
		head.Limit, head.Offset = -1, 0
		arm, err := x.armNode(&head)
		if err != nil {
			return nil, err
		}
		app.children = append(app.children, arm)
		distinct := false
		setOp := ""
		for _, u := range s.Union {
			if arm, err = x.armNode(u.Sel); err != nil {
				return nil, err
			}
			app.children = append(app.children, arm)
			switch u.Op {
			case SetIntersect:
				setOp = "Intersect"
			case SetExcept:
				setOp = "Except"
			default:
				distinct = distinct || !u.All
			}
		}
		n = app
		if distinct {
			n = &planNode{title: "Unique", children: []*planNode{app}}
		}
		if setOp != "" {
			// Postgres's name for the hashed INTERSECT/EXCEPT over its inputs.
			n = &planNode{title: "HashSetOp " + setOp, children: []*planNode{n}}
		}
	} else if n, err = x.armNode(s); err != nil {
		return nil, err
	}
	if len(s.OrderBy) > 0 && !x.orderElim {
		keys := make([]string, len(s.OrderBy))
		for i, o := range s.OrderBy {
			keys[i] = itemText(o.SelectItem)
			if o.Desc {
				keys[i] += " DESC"
			}
		}
		n = &planNode{title: "Sort", details: []string{"Sort Key: " + strings.Join(keys, ", ")},
			children: []*planNode{n}}
	}
	if s.Limit >= 0 || s.Offset > 0 {
		n = &planNode{title: "Limit", children: []*planNode{n}}
	}
	return n, nil
}

// armNode explains one SELECT body (a UNION arm or a whole statement's
// core): the core plan, under a Unique node when it is SELECT
// DISTINCT. Mirroring execution, a DISTINCT body's core runs with
// ORDER BY / OFFSET / LIMIT stripped — dedup happens on the projected
// rows first, then the statement-level Sort and Limit nodes apply
// above the Unique (so an order-eliminating scan is never claimed:
// the sort runs after dedup, not in the scan).
func (x *explainer) armNode(s *Select) (*planNode, error) {
	if !s.Distinct {
		return x.coreNode(s)
	}
	core := *s
	core.Distinct = false
	core.OrderBy, core.Limit, core.Offset = nil, -1, 0
	n, err := x.coreNode(&core)
	if err != nil {
		return nil, err
	}
	return &planNode{title: "Unique", children: []*planNode{n}}, nil
}

// coreNode explains one SELECT core: the FROM tree, wrapped in an
// aggregation node when the query aggregates rows, and in ProjectSet
// nodes when its select list expands set-returning functions (N-077):
// one per nesting level, as Postgres stacks them (N-083), and above the
// aggregation and windows, which run first.
func (x *explainer) coreNode(s *Select) (*planNode, error) {
	n, levels, err := x.coreNodeInner(s)
	if err != nil {
		return nil, err
	}
	return projectSetNodes(n, levels), nil
}

// projectSetNodes stacks levels ProjectSet nodes over n.
func projectSetNodes(n *planNode, levels int) *planNode {
	for range levels {
		n = &planNode{title: "ProjectSet", children: []*planNode{n}}
	}
	return n
}

// selectSRFLevels is the ProjectSet depth of a non-aggregate core's
// select list and ORDER BY, the calls execSelect and the window path
// expand.
func selectSRFLevels(s *Select) int {
	var exprs []Expr
	for _, it := range s.Items {
		exprs = append(exprs, it.Ex)
	}
	for _, o := range s.OrderBy {
		exprs = append(exprs, o.Ex)
	}
	return srfLevels(exprs)
}

// coreNodeInner explains the core below its select-list expansion, and
// reports how many ProjectSet levels that expansion needs.
func (x *explainer) coreNodeInner(s *Select) (*planNode, int, error) {
	if len(s.From) == 0 {
		// A FROM-less aggregate (select generate_series(1, count(*)))
		// still expands above its one group.
		levels := selectSRFLevels(s)
		if s.isAggregate() {
			levels = 0
			if q, err := resolveAgg(&scope{}, s, false); err == nil {
				levels = q.srfLevels()
			}
		}
		return &planNode{title: "Result"}, levels, nil
	}
	fp, err := prepareFrom(x.d.lookup(x.tx.TableShared), s.From, s.Where)
	if err != nil {
		return nil, 0, err
	}
	fp.flip = true                        // as execSelect, execSelectAgg and the window paths set it
	x.step0Plan, x.orderElim = nil, false // reset per core (UNION reuses the explainer)
	if s.isAggregate() {
		es, err := expandAggStars(fp.sc, s) // N-107, as execution expands
		if err != nil {
			return nil, 0, err
		}
		// The columns the statement reads bound what its scans decode,
		// and so whether its first scan's index covers it (N-161): set
		// as execSelectAgg sets them, from the expanded statement.
		fp.readColumnsOf(es, x.d, x.tx)
		q, err := resolveAgg(fp.sc, es, false) // validate as execution would
		if err != nil {
			return nil, 0, err
		}
		// A window's definition may hold aggregates of its own, which
		// its rewrite registers as accumulators (execSelectAggWindow
		// does so before the scan), and one that keeps its input order
		// takes the any-order scan away; so it runs before the FROM node
		// asks q.anyOrder. It touches only q's outputs and sort keys,
		// which nothing reads until srfLevels at the end.
		win := hasWindow(es)
		winBelow := 0
		if win {
			if in := q.windowSRFs(es); in != nil {
				winBelow = in.levels()
				q.matchWindowInputs(in)
			}
		}
		// The FROM after the query resolves, as execution meets them:
		// a grouping error is reported before a scan's. The first step
		// reads index entries alone when the run would (firstCovered):
		// an order-free aggregate's any-order scan, else the SELECT
		// executors' covered one.
		n, err := x.fromNode(fp, fp.firstCovered(q.anyOrder()))
		if err != nil {
			return nil, 0, err
		}
		// A GROUP BY set function expands the rows below the
		// aggregation (aggScanGroups), Postgres's ProjectSet under the
		// Agg; the select list's expand above it.
		keyExprs := make([]Expr, len(q.keys))
		for i, k := range q.keys {
			keyExprs[i] = k.ex
		}
		n = projectSetNodes(n, srfLevels(keyExprs))
		agg := &planNode{title: "Aggregate", children: []*planNode{n}}
		if q.grouping > 0 {
			agg.title = "HashAggregate"
			// The keys the query wrote; the dependent columns a grouped
			// primary key adds (N-106) are not keys to Postgres either.
			keys := make([]string, q.grouping)
			for i, k := range q.keys[:q.grouping] {
				keys[i] = exprText(k.ex)
			}
			agg.details = append(agg.details, "Group Key: "+strings.Join(keys, ", "))
		}
		if s.Having != nil {
			agg.details = append(agg.details, "Filter: "+x.condText(boolParts(s.Having)))
		}
		// Windows evaluate after grouping, so the WindowAgg node sits
		// above the aggregation, as in Postgres. A set function in a
		// window's definition expands the group rows between the two
		// (N-101), and the select list's calls that read its columns
		// no longer expand above (winBelow, from above).
		if win {
			return windowNode(es, projectSetNodes(agg, winBelow)), q.srfLevels(), nil
		}
		return agg, q.srfLevels(), nil
	}
	// The columns the statement reads, as execSelectMode and
	// execSelectWindow set them: they decide whether the first scan's
	// index covers it (N-161), and the ordered plan below takes its mask
	// from them.
	fp.readColumnsOf(s, x.d, x.tx)
	// Validate the select list as execution would; pres keeps the
	// output names ORDER BY resolves bare names against (buildSortKeys).
	pres := &Result{}
	proj, exprs, err := projectSelect(fp.sc, s, pres)
	if err != nil {
		return nil, 0, err
	}
	// Decide the order-eliminating scan before building the FROM node,
	// so scanNode can render it (and selectNode can drop the sort).
	if !hasWindow(s) {
		keys, _, err := buildSortKeys(fp.sc, s, pres.Cols, proj, exprs)
		if err != nil {
			return nil, 0, err
		}
		if p, elim, err := orderedScan(fp, s, keys); err != nil {
			return nil, 0, err
		} else if elim {
			x.step0Plan, x.orderElim = p, true
			// Kept in the step as execSelectMode keeps it, where
			// coveredFirst finds the plan the run would read.
			fp.steps[0].plan = p
		}
	}
	// No aggregate: the run is runJoinWith's, which reads the first
	// step from its index entries when coveredFirst says so.
	n, err := x.fromNode(fp, fp.firstCovered(false))
	if err != nil {
		return nil, 0, err
	}
	if hasWindow(s) {
		below, above := windowSRFLevels(fp.sc, s)
		return windowNode(s, projectSetNodes(n, below)), above, nil
	}
	return n, selectSRFLevels(s), nil
}

// windowSRFLevels splits a window query's ProjectSet levels (N-101):
// below the WindowAgg, those of the set functions in its windows'
// PARTITION BY and ORDER BY; above it, those of the select list and
// ORDER BY once their subexpressions that match a window-definition
// expression read its column, as execSelectWindow evaluates them.
func windowSRFLevels(sc *scope, s *Select) (below, above int) {
	var wins []*ExWindow
	var exprs []Expr
	for _, it := range s.Items {
		exprs = append(exprs, rewriteWindows(it.Ex, sc, &wins))
	}
	for _, o := range s.OrderBy {
		exprs = append(exprs, rewriteWindows(o.Ex, sc, &wins))
	}
	in, _ := windowSRFInputs(sc, wins, sc.width)
	if in == nil {
		return 0, srfLevels(exprs)
	}
	in.matchAll(exprs)
	return in.levels(), srfLevels(exprs)
}

// windowSRFs is the window input expansion of an aggregate query's
// windows (N-101), their definitions mapped onto the group phase as
// execSelectAggWindow maps them; nil when none holds a set function or
// a definition does not map (execution reports that error).
func (q *aggQuery) windowSRFs(s *Select) *winSRFInputs {
	var wins []*ExWindow
	for _, it := range s.Items {
		rewriteWindows(it.Ex, q.sc, &wins)
	}
	for _, o := range s.OrderBy {
		rewriteWindows(o.Ex, q.sc, &wins)
	}
	for i, w := range wins {
		w2, err := q.rewriteWindow(w)
		if err != nil {
			return nil
		}
		wins[i] = w2
	}
	in, _ := windowSRFInputs(q.sc, wins, len(q.keys)+len(q.accums))
	return in
}

// windowNode wraps a plan node in a WindowAgg listing the query's
// window calls (from the select list and ORDER BY).
func windowNode(s *Select, n *planNode) *planNode {
	win := &planNode{title: "WindowAgg", children: []*planNode{n}}
	visit := func(e Expr) bool {
		if w, ok := e.(*ExWindow); ok {
			win.details = append(win.details, "Window: "+windowText(w))
		}
		return true
	}
	for _, it := range s.Items {
		walkExpr(it.Ex, visit)
	}
	for _, o := range s.OrderBy {
		walkExpr(o.Ex, visit)
	}
	return win
}

// fromNode explains a prepared FROM clause as the left-deep chain of
// nested loops runJoin executes, replaying each step's conjunct
// assignment so every scan shows the access path it gets per outer
// row.
//
// coverFirst says the run reads the first step's rows from its index's
// entries alone (fromPlan.firstCovered, decided by the caller, which
// knows how the rows are consumed), so that scan renders as Postgres's
// Index Only Scan (N-161). A later step's scans always fetch their rows
// (one short range per outer row, where the covered path's setup costs
// more than the fetches it saves), so only step 0 can be one.
func (x *explainer) fromNode(fp *fromPlan, coverFirst bool) (*planNode, error) {
	// Conjuncts a step consumed (pushed or per-scan filter); whatever
	// remains of the WHERE applies at the top of the join.
	claimed := map[BoolExpr]bool{}
	// A two-table hash join that execution would build on its left
	// table (NP-44) is shown that way round: the scanned (probe) table
	// first and the hashed one second, as every hash join is drawn here
	// and in Postgres. buildLeft counts as execution does, against the
	// same transaction, so the plan shown is the plan run.
	flipped := false
	if fp.flipShape() {
		var err error
		if flipped, err = buildLeft(x.tx, fp.steps[0].it.Table, fp.steps[1].it.Table); err != nil {
			return nil, err
		}
	}
	// chain renders steps lo to hi (exclusive), a parenthesised join in it
	// (FromItem.Span) as a subtree on the right of its own join. The
	// steps are still visited in order, so conjuncts are claimed in the
	// order execution applies them. Where a parenthesised join's first
	// table is hashed, its join node carries the Hash Cond.
	var chain func(lo, hi int) (*planNode, error)
	chain = func(lo, hi int) (*planNode, error) {
		n, err := x.stepScan(fp, &fp.steps[lo], claimed, lo == 0 && coverFirst)
		if err != nil {
			return nil, err
		}
		for k, end := lo+1, 0; k < hi; k = end {
			end = k + fp.steps[k].it.span()
			right, err := chain(k, end)
			if err != nil {
				return nil, err
			}
			n = x.joinNode(fp, k, n, right, claimed, flipped)
		}
		return n, nil
	}
	n, err := chain(0, len(fp.steps))
	if err != nil {
		return nil, err
	}
	// WHERE parts no scan consumed apply after the join — on the top
	// node (which for one table is the scan itself).
	if parts := unclaimed(boolParts(fp.where), claimed); len(parts) > 0 {
		n.details = append(n.details, "Filter: "+x.condText(parts))
	}
	return n, nil
}

// joinNode renders the join step k starts, over the nodes of its two
// sides. flipped is fromNode's: a two-table hash join built on its left.
func (x *explainer) joinNode(fp *fromPlan, k int, left, right *planNode, claimed map[BoolExpr]bool, flipped bool) *planNode {
	step := &fp.steps[k]
	title := "Nested Loop"
	if step.it.Join == JoinLeft {
		title = "Nested Loop Left Join"
	}
	var hashCond string
	if len(step.hashEq) > 0 {
		title = "Hash Join"
		if step.it.Join == JoinLeft {
			title = "Hash Left Join"
		}
		var conds []string
		for _, tp := range step.tmpls {
			if !step.isHashKey(tp) {
				continue // an equality left out of the key renders as Join Filter or Filter
			}
			src := fp.sc.tableOf(tp.srcOrd)
			st := fp.sc.tables[src]
			// The hashed table's column comes first.
			inner, outer := tp.item.Col.String(), st.name+"."+st.desc.Columns[tp.srcOrd-st.off].Name
			if flipped {
				inner, outer = outer, inner
			}
			conds = append(conds, "("+inner+" = "+outer+")")
		}
		hashCond = strings.Join(conds, " AND ")
	}
	loop := &planNode{title: title, children: []*planNode{left, right}}
	if flipped {
		loop.children = []*planNode{right, left}
	}
	if hashCond != "" {
		loop.details = append(loop.details, "Hash Cond: "+hashCond)
	}
	if parts := unclaimed(boolParts(step.it.On), claimed); len(parts) > 0 {
		loop.details = append(loop.details, "Join Filter: "+x.condText(parts))
	}
	return loop
}

// stepScan explains one join step's table access, synthesizing the
// per-outer-row template predicates with placeholder values of the
// source column's type — the chosen path depends only on the shape,
// so the plan matches what each outer row will get. indexOnly is
// scanNode's.
func (x *explainer) stepScan(fp *fromPlan, step *joinStep, claimed map[BoolExpr]bool, indexOnly bool) (*planNode, error) {
	display := step.it.Table
	if alias := step.st.name; alias != display {
		display += " " + alias
	}
	if step.st.fn != nil && step.st.fn.sub != nil {
		// A LATERAL subquery (N-110), run per row of the steps before
		// it; its internal Table name means nothing to a reader.
		name := step.st.name
		if strings.HasPrefix(name, lateralTable) {
			name = "unnamed_subquery" // no alias (N-152): Postgres's name for it
		}
		return &planNode{title: "Subquery Scan on " + name}, nil
	}
	if step.st.fn != nil { // a function in FROM, Postgres's node name
		return &planNode{title: "Function Scan on " + display}, nil
	}
	if step.st.rows != nil { // a virtual system table materializes
		return &planNode{title: "Seq Scan on " + display}, nil
	}
	exprs := make([]BoolExpr, 0, len(step.static)+len(step.tmpls))
	exprs = append(exprs, step.static...)
	for _, e := range step.static {
		claimed[e] = true
	}
	for _, tp := range step.tmpls {
		// A hash step consumes its key equalities as the hash condition
		// (rendered on the join node), not as per-row scan predicates;
		// its other templates, an equality left out of the key (NP-44)
		// included, fall through to Join Filter.
		if len(step.hashEq) > 0 {
			if step.isHashKey(tp) {
				claimed[tp.pr] = true
			}
			continue
		}
		src := fp.sc.tableOf(tp.srcOrd)
		st := fp.sc.tables[src]
		srcName := st.name + "." + st.desc.Columns[tp.srcOrd-st.off].Name
		pr := &Pred{Item: tp.item, Op: tp.op, Val: placeholderVal(fp.sc.column(tp.srcOrd).Type)}
		x.tmpl[pr] = "(" + tp.item.Col.String() + " " + opText(tp.op) + " " + srcName + ")"
		exprs = append(exprs, pr)
		claimed[tp.pr] = true
	}
	var where BoolExpr
	switch {
	case len(exprs) == 1:
		where = exprs[0]
	case len(exprs) > 1:
		where = &And{Exprs: exprs}
	}
	return x.scanNode(step.st.desc, step.st.name, display, where, step.probes, claimed, indexOnly)
}

// scanNode explains one table read: planScan picks the path exactly
// as execution will; its pushed conjuncts render as the Index Cond
// (or point-get Key) and the rest as the scan's Filter.
//
// probes are the step's IN-list conjuncts (see joinStep.probes); the one
// that drives key probes, if any, is the Index Cond and is added to
// claimed (when non-nil) so the WHERE's Filter line does not repeat it.
//
// indexOnly says the run reads this scan's rows from its index's entries
// and fetches none (fromNode's coverFirst): Postgres's Index Only Scan,
// [Backward] and Index Cond as for an Index Scan. Only a secondary
// index's scan can be one (an IN-list's probes over one included): the
// primary key's entries are the rows, and a point get reads one.
func (x *explainer) scanNode(desc *bytdb.TableDesc, alias, display string, where BoolExpr, probes []BoolExpr, claimed map[BoolExpr]bool, indexOnly bool) (*planNode, error) {
	pl := x.step0Plan // the order-aware plan, when this is the sorted single-table scan
	if pl == nil {
		var err error
		if pl, err = planScan(desc, alias, where, probes...); err != nil {
			return nil, err
		}
	}
	if pl.in != nil && claimed != nil {
		claimed[pl.in.cond] = true
	}
	pushed := map[BoolExpr]bool{}
	for _, pr := range pl.pushed {
		pushed[pr] = true
	}
	if pl.in != nil {
		// The IN-list conjunct drives the probes: it is the Index Cond
		// (shown as Postgres prints it, = ANY of the probed keys), so it
		// is not also a Filter.
		pushed[pl.in.cond] = true
		if x.tmpl == nil {
			x.tmpl = map[*Pred]string{}
		}
		x.tmpl[pl.in.pred] = inProbeText(pl.in, desc)
	}
	walkPreds(where, func(pr *Pred) error {
		if pr.Item.Col.Table != "" && pr.Item.Col.Table != alias {
			return nil
		}
		if ord := desc.ColIndex(pr.Item.Col.Name); ord >= 0 {
			if x.predType == nil {
				x.predType = map[*Pred]bytdb.ColType{}
			}
			x.predType[pr] = desc.Columns[ord].Type
		}
		return nil
	})
	n := &planNode{}
	cond := "Index Cond: "
	backward := ""
	if pl.reverse {
		backward = " Backward"
	}
	ordered := pl == x.step0Plan // this scan is read in ORDER BY order
	switch {
	case pl.get != nil && pl.in == nil:
		n.title = "Point Get on " + display
		cond = "Key: "
	case pl.get != nil: // one point get per IN key: an index scan in Postgres's terms
		n.title = "Index Scan using " + desc.Name + "_pkey on " + display
	case pl.index != "":
		scan := "Index Scan"
		if indexOnly { // the cases above took every point get
			scan = "Index Only Scan"
		}
		n.title = scan + backward + " using " + pl.index + " on " + display
	case len(pl.from) > 0 || len(pl.stops) > 0 || ordered:
		n.title = "Index Scan" + backward + " using " + desc.Name + "_pkey on " + display
	default:
		n.title = "Seq Scan on " + display
	}
	if len(pl.pushed) > 0 {
		parts := make([]BoolExpr, len(pl.pushed))
		for i, pr := range pl.pushed {
			parts[i] = pr
		}
		n.details = append(n.details, cond+x.condText(parts))
	}
	if parts := unclaimed(boolParts(where), pushed); len(parts) > 0 {
		n.details = append(n.details, "Filter: "+x.condText(parts))
	}
	return n, nil
}

// boolParts flattens a condition into the parts that must all hold:
// the children of its top-level AND chain.
func boolParts(e BoolExpr) []BoolExpr {
	switch n := e.(type) {
	case nil:
		return nil
	case *And:
		var out []BoolExpr
		for _, sub := range n.Exprs {
			out = append(out, boolParts(sub)...)
		}
		return out
	}
	return []BoolExpr{e}
}

// unclaimed filters parts down to those not in the claimed set.
func unclaimed(parts []BoolExpr, claimed map[BoolExpr]bool) []BoolExpr {
	var out []BoolExpr
	for _, p := range parts {
		if !claimed[p] {
			out = append(out, p)
		}
	}
	return out
}

// inProbeText renders an IN-list probe as Postgres's Index Cond does:
// col = ANY (keys), with the keys de-duplicated and in scan order.
func inProbeText(in *inProbe, desc *bytdb.TableDesc) string {
	t := desc.Columns[in.ord].Type
	parts := make([]string, len(in.keys))
	for i, k := range in.keys {
		if txt, ok := typedLitText(k, t); ok {
			parts[i] = txt
		} else {
			parts[i] = litText(k)
		}
	}
	return "(" + in.pred.Item.Col.Name + " = ANY (ARRAY[" + strings.Join(parts, ", ") + "]))"
}

// typedLitText renders a value held in a column's runtime form as the
// typed literal Postgres prints in a plan — '2024-01-02'::date rather
// than the day count 19724. ok is false for every other type or value,
// which render as they are.
func typedLitText(v any, t bytdb.ColType) (string, bool) {
	var txt string
	switch t {
	case bytdb.TTimestamp, bytdb.TTimestampNTZ:
		n, ok := v.(int64)
		if !ok {
			return "", false
		}
		txt = bytdb.FormatTimestampKind(n, t)
	case bytdb.TDate:
		n, ok := v.(int64)
		if !ok {
			return "", false
		}
		txt = bytdb.FormatDate(n)
	case bytdb.TUUID:
		b, ok := v.([]byte)
		if !ok || len(b) != 16 {
			return "", false
		}
		txt = bytdb.FormatUUID(b)
	case bytdb.TInterval:
		iv, ok := v.(bytdb.Interval)
		if !ok {
			return "", false
		}
		txt = iv.String()
	case bytdb.TMoney:
		n, ok := v.(int64)
		if !ok {
			return "", false
		}
		txt = bytdb.FormatMoney(n)
	case bytdb.TCIText:
		c, ok := v.(bytdb.CIText)
		if !ok {
			return "", false
		}
		txt = strings.ReplaceAll(string(c), "'", "''")
	case bytdb.TJSONB:
		j, ok := v.(bytdb.JSONB)
		if !ok {
			return "", false
		}
		txt = strings.ReplaceAll(bytdb.FormatJSONB(string(j)), "'", "''")
	case bytdb.TBit, bytdb.TVarBit:
		b, ok := v.(string)
		if !ok {
			return "", false
		}
		txt = b
	default:
		return "", false
	}
	return "'" + txt + "'::" + pgTypeName(t), true
}

// placeholderVal is a stand-in of a source column's value kind, so a
// synthesized template predicate pushes down exactly when the real
// per-row value would. Timestamps and dates hold int64 counts and
// uuids 16 bytes at runtime (litFits pushes exactly those).
func placeholderVal(t bytdb.ColType) any {
	switch t {
	case bytdb.TInt, bytdb.TTimestamp, bytdb.TTimestampNTZ, bytdb.TDate, bytdb.TMoney:
		return int64(0)
	case bytdb.TFloat:
		return 0.0
	case bytdb.TBool:
		return false
	case bytdb.TBytes:
		return []byte{}
	case bytdb.TUUID:
		return make([]byte, 16)
	case bytdb.TInterval:
		return bytdb.Interval{}
	case bytdb.TCIText:
		return bytdb.CIText("")
	case bytdb.TJSONB:
		return bytdb.JSONB("")
	}
	return ""
}

// condText renders parts joined with AND, parenthesized when there is
// more than one.
func (x *explainer) condText(parts []BoolExpr) string {
	txts := make([]string, len(parts))
	for i, p := range parts {
		txts[i] = x.boolText(p)
	}
	out := strings.Join(txts, " AND ")
	if len(txts) > 1 {
		out = "(" + out + ")"
	}
	return out
}

// boolText renders one condition subtree.
func (x *explainer) boolText(e BoolExpr) string {
	switch n := e.(type) {
	case nil:
		return ""
	case *Pred:
		if t, ok := x.tmpl[n]; ok {
			return t
		}
		if n.RItem == nil {
			if lit, ok := typedLitText(n.Val, x.predType[n]); ok {
				return "(" + exprText(itemToAggExpr(n.Item)) + " " + opText(n.Op) + " " + lit + ")"
			}
		}
		return exprText(predToExpr(n))
	case *Cond:
		return exprText(n.Ex)
	case *Not:
		return "(NOT " + x.boolText(n.Expr) + ")"
	case *And:
		return x.joinBool(n.Exprs, " AND ")
	case *Or:
		return x.joinBool(n.Exprs, " OR ")
	}
	return "?"
}

func (x *explainer) joinBool(subs []BoolExpr, sep string) string {
	txts := make([]string, len(subs))
	for i, s := range subs {
		txts[i] = x.boolText(s)
	}
	return "(" + strings.Join(txts, sep) + ")"
}

// predToExpr renders a predicate leaf back as an expression,
// aggregate items included (predExpr handles only column items).
func predToExpr(pr *Pred) Expr {
	l := itemToAggExpr(pr.Item)
	switch pr.Op {
	case OpIsNull:
		return &ExIsNull{E: l}
	case OpIsNotNull:
		return &ExIsNull{E: l, Not: true}
	}
	var r Expr
	if pr.RItem != nil {
		r = itemToAggExpr(*pr.RItem)
	} else {
		r = &ExLit{Val: pr.Val}
	}
	return &ExCmp{Op: pr.Op, L: l, R: r}
}

func itemToAggExpr(it SelectItem) Expr {
	if it.Agg != AggNone {
		return &ExAgg{Fn: it.Agg, Col: it.Col, Star: it.Star}
	}
	return itemToExpr(it)
}

// itemText renders a select item (for Sort Key and Group Key lines).
func itemText(it SelectItem) string {
	return exprText(itemToAggExpr(it))
}

// opText is a comparison operator's SQL spelling (!= normalizes to
// <>, as Postgres prints it).
func opText(op PredOp) string {
	switch op {
	case OpEQ:
		return "="
	case OpNE:
		return "<>"
	case OpLT:
		return "<"
	case OpLE:
		return "<="
	case OpGT:
		return ">"
	case OpGE:
		return ">="
	case OpRegex:
		return "~"
	case OpNotRegex:
		return "!~"
	case OpRegexI:
		return "~*"
	case OpNotRegexI:
		return "!~*"
	// Postgres prints LIKE through its operator names (~~ family) in
	// plan output; matching that keeps EXPLAIN diff-able against it.
	case OpLike:
		return "~~"
	case OpNotLike:
		return "!~~"
	case OpILike:
		return "~~*"
	case OpNotILike:
		return "!~~*"
	case OpContains:
		return "@>"
	case OpContainedBy:
		return "<@"
	case OpKeyExists:
		return "?"
	case OpKeyExistsAny:
		return "?|"
	case OpKeyExistsAll:
		return "?&"
	}
	return "?"
}

// exprText renders an expression as SQL-shaped text for plan lines.
func exprText(e Expr) string {
	switch n := e.(type) {
	case nil:
		return ""
	case *ExLit:
		return litText(n.Val)
	case *ExCol:
		return n.Col.String()
	case *ExAgg:
		arg := "*"
		switch {
		case n.Arg != nil:
			arg = exprText(n.Arg)
		case !n.Star:
			arg = n.Col.String()
		}
		if n.Distinct {
			arg = "DISTINCT " + arg
		}
		if n.Sep != nil {
			arg += ", " + exprText(n.Sep)
		}
		if len(n.OrderBy) > 0 {
			keys := make([]string, len(n.OrderBy))
			for i, o := range n.OrderBy {
				keys[i] = exprText(o.Ex)
				if o.Desc {
					keys[i] += " DESC"
				}
			}
			arg += " ORDER BY " + strings.Join(keys, ", ")
		}
		out := n.Fn.name() + "(" + arg + ")"
		if n.Filter != nil {
			out += " FILTER (WHERE " + exprText(n.Filter) + ")"
		}
		return out
	case *ExAnd:
		return joinExprs(n.Exprs, " AND ")
	case *ExOr:
		return joinExprs(n.Exprs, " OR ")
	case *ExNot:
		return "(NOT " + exprText(n.E) + ")"
	case *ExCmp:
		return "(" + exprText(n.L) + " " + opText(n.Op) + " " + exprText(n.R) + ")"
	case *ExAny:
		kw := "ANY"
		if n.All {
			kw = "ALL"
		}
		return "(" + exprText(n.L) + " " + opText(n.Op) + " " + kw + "(" + exprText(n.R) + "))"
	case *ExIsNull:
		if n.Not {
			return "(" + exprText(n.E) + " IS NOT NULL)"
		}
		return "(" + exprText(n.E) + " IS NULL)"
	case *ExBetween:
		// Shown as written rather than as the comparisons Postgres's
		// ruleutils expands it to: the expansion repeats E (and, for
		// SYMMETRIC, the bounds), so its text would grow 4x per nesting
		// level, the very blowup the node exists to avoid.
		kw := " BETWEEN "
		if n.Not {
			kw = " NOT BETWEEN "
		}
		if n.Sym {
			kw += "SYMMETRIC "
		}
		return "(" + exprText(n.E) + kw + exprText(n.Lo) + " AND " + exprText(n.Hi) + ")"
	case *ExDistinct:
		kw := " IS DISTINCT FROM "
		if n.Not {
			kw = " IS NOT DISTINCT FROM "
		}
		return "(" + exprText(n.L) + kw + exprText(n.R) + ")"
	case *ExIn:
		txts := make([]string, len(n.List))
		for i, le := range n.List {
			txts[i] = exprText(le)
		}
		not := ""
		if n.Not {
			not = " NOT"
		}
		return "(" + exprText(n.E) + not + " IN (" + strings.Join(txts, ", ") + "))"
	case *ExCase:
		var b strings.Builder
		b.WriteString("CASE")
		if n.Operand != nil {
			b.WriteString(" ")
			b.WriteString(exprText(n.Operand))
		}
		for _, w := range n.Whens {
			b.WriteString(" WHEN ")
			b.WriteString(exprText(w.When))
			b.WriteString(" THEN ")
			b.WriteString(exprText(w.Then))
		}
		if n.Else != nil {
			b.WriteString(" ELSE ")
			b.WriteString(exprText(n.Else))
		}
		b.WriteString(" END")
		return b.String()
	case *ExFunc:
		if n.Name == arrayKeyFunc && len(n.Args) == 1 {
			// The typer's wrapper for a text[] ordering comparison
			// (N-139) is not part of the query: show the operand.
			return exprText(n.Args[0])
		}
		name := funcDisplayName(n.Name)
		if field, ok := extractField(n); ok && name == "extract" {
			// Shown in the SQL form it came from, as Postgres's ruleutils
			// shows it, since extract('year', ts) is no call a query can
			// write (EXTRACT is a keyword form).
			return "EXTRACT(" + bytdb.QuoteIdent(field) + " FROM " + exprText(n.Args[1]) + ")"
		}
		txts := make([]string, len(n.Args))
		for i, a := range n.Args {
			txts[i] = exprText(a)
		}
		return name + "(" + strings.Join(txts, ", ") + ")"
	case *ExCast:
		return exprText(n.E) + "::" + n.Type
	case *ExIndex:
		return exprText(n.E) + "[" + exprText(n.Idx) + "]"
	case *ExArray:
		txts := make([]string, len(n.Elems))
		for i, el := range n.Elems {
			txts[i] = exprText(el)
		}
		return "ARRAY[" + strings.Join(txts, ", ") + "]"
	case *ExWindow:
		return windowText(n)
	case *ExArith:
		if n.Fn != "" {
			// An array function typed as its || (N-090) shows as written.
			return n.Fn + "(" + exprText(n.L) + ", " + exprText(n.R) + ")"
		}
		return "(" + exprText(n.L) + " " + n.Op + " " + exprText(n.R) + ")"
	case *ExSub:
		return "(subquery)"
	case *exUpAgg:
		return exprText(n.call) // an outer query's aggregate, shown as written (N-105)
	}
	return "?"
}

func joinExprs(subs []Expr, sep string) string {
	txts := make([]string, len(subs))
	for i, s := range subs {
		txts[i] = exprText(s)
	}
	return "(" + strings.Join(txts, sep) + ")"
}

// litText renders a literal as Postgres prints it in plan quals.
func litText(v any) string {
	switch t := v.(type) {
	case nil:
		return "NULL"
	case string:
		return "'" + strings.ReplaceAll(t, "'", "''") + "'"
	case bytdb.JSONB:
		// The canonical text a predicate compares with (EXPLAIN printed
		// it this way when a jsonb was a plain string).
		return "'" + strings.ReplaceAll(string(t), "'", "''") + "'"
	case int64:
		return strconv.FormatInt(t, 10)
	case float64:
		return strconv.FormatFloat(t, 'g', -1, 64)
	case bool:
		return strconv.FormatBool(t)
	case []byte:
		return fmt.Sprintf(`'\x%x'`, t)
	case Param:
		return "$" + strconv.Itoa(int(t))
	}
	return fmt.Sprint(v)
}

// extractField is the field word of an extract call as the parser builds
// it (extract('field', x)), for printing it back as EXTRACT(field FROM
// x); ok is false for any other shape.
func extractField(n *ExFunc) (string, bool) {
	if len(n.Args) != 2 {
		return "", false
	}
	lit, ok := n.Args[0].(*ExLit)
	if !ok {
		return "", false
	}
	field, ok := lit.Val.(string)
	return field, ok
}
