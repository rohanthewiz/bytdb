package sql

import (
	"cmp"
	"math"
	"slices"
	"strings"

	"github.com/rohanthewiz/bytdb"
	"github.com/rohanthewiz/bytdb/decimal"
	"github.com/rohanthewiz/bytdb/interval"
	"github.com/rohanthewiz/serr"
)

// window.go: window functions — fn(...) OVER (PARTITION BY ... ORDER BY
// ... [frame]). Unlike aggregates, windows emit every input row, so the
// query materializes all post-filter rows, partitions them by the
// order-preserving tuple encoding (the same equivalence GROUP BY uses),
// sorts each partition by the window ORDER BY, and assigns a per-row
// value. Ranking functions (ROW_NUMBER/RANK/DENSE_RANK), value
// functions (LAG/LEAD/FIRST_VALUE/LAST_VALUE/NTH_VALUE), and aggregate
// windows are supported. Frame-sensitive functions (the aggregates and
// FIRST/LAST/NTH_VALUE) evaluate over each row's frame: an explicit
// ROWS/RANGE/GROUPS clause (RANGE offsets are distances on the sort
// key) with optional EXCLUDE CURRENT ROW/GROUP/TIES, or the SQL
// default — RANGE UNBOUNDED PRECEDING .. CURRENT ROW, which
// with ORDER BY ends at the current row's last peer, so LAST_VALUE is
// the last peer (not the partition end) — same surprise as PG.

// hasWindow reports whether the query uses any window function in its
// select list or ORDER BY.
func hasWindow(s *Select) bool {
	found := false
	visit := func(e Expr) bool {
		if _, ok := e.(*ExWindow); ok {
			found = true
		}
		return !found
	}
	for _, it := range s.Items {
		walkExpr(it.Ex, visit)
	}
	for _, o := range s.OrderBy {
		walkExpr(o.Ex, visit)
	}
	return found
}

// resultType is the type of a window function's output column.
func (w *ExWindow) resultType(sc *scope) bytdb.ColType {
	switch w.Win {
	case WinRowNumber, WinRank, WinDenseRank, WinNtile:
		return bytdb.TInt // ranking functions count rows; ntile numbers buckets
	case WinPercentRank, WinCumeDist:
		return bytdb.TFloat // fractions of the partition, double precision as in Postgres
	case WinLag, WinLead, WinFirstValue, WinLastValue, WinNthValue:
		return exprType(sc, w.Arg) // value functions surface another row's Arg
	}
	if t, ok := w.Agg.fixedType(); ok {
		return t // count, string_agg, array_agg, bool_and/or, every (N-104)
	}
	if w.Arg != nil {
		// SUM/AVG by the accumulator's rule (numeric over integers and
		// numerics for AVG); MIN/MAX and the rest keep the argument's.
		return sumAvgType(w.Agg, sumArgType(w.Agg, exprType(sc, w.Arg), int8Expr(sc.colLookup(), w.Arg))) // N-094
	}
	if w.Agg == AggAvg {
		return bytdb.TFloat
	}
	return bytdb.TInt
}

// windowText renders a window call for EXPLAIN.
func windowText(w *ExWindow) string {
	var b strings.Builder
	b.WriteString(w.fnName())
	b.WriteByte('(')
	if w.Distinct {
		b.WriteString("DISTINCT ")
	}
	switch {
	case w.Star:
		b.WriteByte('*')
	case w.Arg != nil:
		b.WriteString(exprText(w.Arg))
		if w.Offset != nil {
			b.WriteString(", ")
			b.WriteString(exprText(w.Offset))
		}
		if w.Default != nil {
			b.WriteString(", ")
			b.WriteString(exprText(w.Default))
		}
		if w.Sep != nil {
			b.WriteString(", ")
			b.WriteString(exprText(w.Sep))
		}
	}
	b.WriteString(")")
	if w.Filter != nil {
		b.WriteString(" FILTER (WHERE ")
		b.WriteString(exprText(w.Filter))
		b.WriteString(")")
	}
	b.WriteString(" OVER (")
	sep := ""
	if len(w.Partition) > 0 {
		txts := make([]string, len(w.Partition))
		for i, e := range w.Partition {
			txts[i] = exprText(e)
		}
		b.WriteString("PARTITION BY ")
		b.WriteString(strings.Join(txts, ", "))
		sep = " "
	}
	if len(w.OrderBy) > 0 {
		txts := make([]string, len(w.OrderBy))
		for i, o := range w.OrderBy {
			txts[i] = exprText(o.Ex)
			if o.Desc {
				txts[i] += " DESC"
			}
		}
		b.WriteString(sep)
		b.WriteString("ORDER BY ")
		b.WriteString(strings.Join(txts, ", "))
		sep = " "
	}
	if w.Frame != nil {
		// Always the canonical BETWEEN form; the single-bound shorthand
		// already normalized to it at parse.
		b.WriteString(sep)
		b.WriteString(w.Frame.Mode.name())
		b.WriteString(" BETWEEN ")
		b.WriteString(boundText(w.Frame.Start))
		b.WriteString(" AND ")
		b.WriteString(boundText(w.Frame.End))
		if w.Frame.Exclude != ExcludeNoOthers {
			b.WriteString(" ")
			b.WriteString(w.Frame.Exclude.name())
		}
	}
	b.WriteByte(')')
	return b.String()
}

// boundText renders one frame endpoint for EXPLAIN.
func boundText(fb FrameBound) string {
	switch fb.Type {
	case BoundUnboundedPreceding:
		return "UNBOUNDED PRECEDING"
	case BoundOffsetPreceding:
		return exprText(fb.Offset) + " PRECEDING"
	case BoundCurrentRow:
		return "CURRENT ROW"
	case BoundOffsetFollowing:
		return exprText(fb.Offset) + " FOLLOWING"
	}
	return "UNBOUNDED FOLLOWING"
}

// rewriteWindows returns a copy of e with each ExWindow replaced by an
// exWinRef placeholder, appending the windows found to *out in order.
// It mirrors bindExpr's container coverage; a window nested somewhere
// not handled here survives to the evaluator, which reports it clearly.
func rewriteWindows(e Expr, sc *scope, out *[]*ExWindow) Expr {
	rw := func(x Expr) Expr { return rewriteWindows(x, sc, out) }
	switch n := e.(type) {
	case *ExWindow:
		*out = append(*out, n)
		return &exWinRef{idx: len(*out) - 1, typ: n.resultType(sc), name: n.fnName()}
	case *ExAnd:
		c := &ExAnd{Exprs: make([]Expr, len(n.Exprs))}
		for i, s := range n.Exprs {
			c.Exprs[i] = rw(s)
		}
		return c
	case *ExOr:
		c := &ExOr{Exprs: make([]Expr, len(n.Exprs))}
		for i, s := range n.Exprs {
			c.Exprs[i] = rw(s)
		}
		return c
	case *ExNot:
		return &ExNot{E: rw(n.E)}
	case *ExCmp:
		return &ExCmp{Op: n.Op, L: rw(n.L), R: rw(n.R)}
	case *ExAny:
		return &ExAny{Op: n.Op, L: rw(n.L), R: rw(n.R), All: n.All}
	case *ExIsNull:
		return &ExIsNull{E: rw(n.E), Not: n.Not}
	case *ExBetween:
		c := *n
		c.E, c.Lo, c.Hi = rw(n.E), rw(n.Lo), rw(n.Hi)
		return &c
	case *ExDistinct:
		return &ExDistinct{L: rw(n.L), R: rw(n.R), Not: n.Not}
	case *ExIn:
		c := &ExIn{E: rw(n.E), Not: n.Not, List: make([]Expr, len(n.List))}
		for i, s := range n.List {
			c.List[i] = rw(s)
		}
		return c
	case *ExCase:
		c := &ExCase{Operand: rw(n.Operand), Else: rw(n.Else), Whens: make([]ExWhen, len(n.Whens)), OpLowered: n.OpLowered}
		for i, w := range n.Whens {
			c.Whens[i] = ExWhen{When: rw(w.When), Then: rw(w.Then)}
		}
		return c
	case *ExFunc:
		c := &ExFunc{Name: n.Name, Args: make([]Expr, len(n.Args))}
		for i, a := range n.Args {
			c.Args[i] = rw(a)
		}
		return c
	case *ExCast:
		return &ExCast{E: rw(n.E), Type: n.Type, From: n.From, Func: n.Func, SignFold: n.SignFold}
	case *ExIndex:
		return &ExIndex{E: rw(n.E), Idx: rw(n.Idx), Kind: n.Kind, Elem: n.Elem}
	case *ExArray:
		// Types is the typing pass's record of each element's type;
		// it must survive the copy, as ExArith.Kind must (N-079).
		c := &ExArray{Elems: make([]Expr, len(n.Elems)), Types: n.Types}
		for i, el := range n.Elems {
			c.Elems[i] = rw(el)
		}
		return c
	case *ExArith:
		// Kind is the typing pass's operator decision (jsonb, and the
		// interval and money operators whose runtime operands are
		// ambiguous); dropping it made a windowed SELECT evaluate
		// timestamp - timestamp as bigint and money * 1.5 as float.
		// A struct copy keeps Elem too, the array || operators' element
		// type (N-088), and whatever the pass records next.
		c := *n
		c.L, c.R = rw(n.L), rw(n.R)
		return &c
	}
	return e
}

func (d *DB) execSelectWindow(s *Select) (*Result, error) {
	res := &Result{}
	var full [][]any     // combined rows (base columns + evaluated exprs)
	var proj []projEntry // projection into the combined rows
	var keys []sortKey
	err := d.read(func(tx *bytdb.Txn) error {
		fp, err := prepareFrom(d.lookup(tx.TableShared), s.From, s.Where)
		if err != nil {
			return err
		}
		fp.flip = true             // base rows are partitioned and sorted, whatever their order (NP-44)
		fp.readColumnsOf(s, d, tx) // scans decode only what s can read (D-39, N-117)
		sc := fp.sc
		env := &exEnv{d: d, tx: tx, sc: sc, subs: newSubMemo(), outer: d.outer}

		// Materialize the base (post-filter, post-join) rows; only the
		// join columns are kept — window values and select expressions
		// are computed after all rows are known.
		var base [][]any
		budget := d.budget() // see rowbudget.go
		var capErr error
		// Each kept row is a copy of the joined columns, so the joined
		// rows themselves can be lent (NP-39) and copied once, here.
		//
		// The copy leaves room for the select list and ORDER BY values
		// the projection below appends to it (at most one each, star
		// items aside, which read base columns), so building the
		// combined row does not reallocate it: one allocation per row
		// where there were two (NP-43). A guess too small only means
		// append grows the row, as it always did.
		room := sc.width + len(s.Items) + len(s.OrderBy)
		if err = runJoinLent(tx, fp, env, func(vals []any) bool {
			row := make([]any, sc.width, room)
			copy(row, vals[:sc.width])
			base = append(base, row)
			capErr = budget.check(len(base))
			return capErr == nil
		}); err != nil {
			return err
		}
		if capErr != nil {
			return capErr
		}

		// Rewrite window calls in a shallow copy of the select list and
		// ORDER BY into exWinRef placeholders, collecting the windows.
		var wins []*ExWindow
		s2 := *s
		s2.Items = make([]SelectItem, len(s.Items))
		for i, it := range s.Items {
			if it.Ex != nil {
				it.Ex = rewriteWindows(it.Ex, sc, &wins)
			}
			s2.Items[i] = it
		}
		s2.OrderBy = make([]OrderItem, len(s.OrderBy))
		for i, o := range s.OrderBy {
			if o.Ex != nil {
				o.Ex = rewriteWindows(o.Ex, sc, &wins)
			}
			s2.OrderBy[i] = o
		}

		// A set function in a window's PARTITION BY or ORDER BY expands
		// the base rows before any window runs (N-101, srf_window.go):
		// each base row becomes one row per step, its FROM columns
		// followed by the definitions' values, which the rewritten
		// definitions read. Every window then sees the expanded rows.
		winIn, wins := windowSRFInputs(sc, wins, sc.width)
		if winIn != nil {
			if base, err = winIn.expand(env, base); err != nil {
				return err
			}
		}

		// Compute every window's value for every row.
		winvals := newWinVals(len(base), len(wins))
		for wi, w := range wins {
			if err = computeWindow(env, sc, base, w, wi, winvals); err != nil {
				return err
			}
		}

		// Project the rewritten select list and ORDER BY, then build the
		// combined rows: base columns plus each expression evaluated with
		// the row's window values visible through env.win.
		var exprs []Expr
		if proj, exprs, err = projectSelect(sc, &s2, res); err != nil {
			return err
		}
		if keys, exprs, err = buildSortKeys(sc, &s2, res.Cols, proj, exprs); err != nil {
			return err
		}
		// Names and types are settled; now a subexpression equal to a
		// window-definition expression reads its column instead of
		// expanding again (N-101), as Postgres's setrefs matches it.
		if winIn != nil {
			winIn.matchAll(exprs)
		}
		// Set functions in the select list or ORDER BY expand each row
		// once its windows are known (N-083): a window sees the
		// unexpanded rows, as below Postgres's ProjectSet. Each expanded
		// row is the base columns followed by the expressions, the
		// combined-row shape proj and keys index. A base row's window
		// input columns (N-101) are not part of that shape: they sit past
		// sc.width, and only env.row reads them.
		if set := selectSRFs(exprs); set != nil {
			full, err = srfExpand(env, set, len(base), func(i int) []any {
				env.row, env.win = base[i], winvals[i]
				return base[i][:sc.width]
			}, exprs)
			return err
		}
		full = make([][]any, len(base))
		// One environment copy serves every row, its row and window
		// values moved along (a copy per row escaped: an allocation each).
		rowEnv := *env
		for i, row := range base {
			rowEnv.row = row
			rowEnv.win = winvals[i]
			combined := row
			if winIn != nil {
				// Drop the window input columns from the combined row,
				// with a capacity cut so the appends below land in a new
				// array rather than over the columns env.row still reads.
				combined = row[:sc.width:sc.width]
			}
			for _, ex := range exprs {
				v, e := evalEx(&rowEnv, ex)
				if e != nil {
					return e
				}
				combined = append(combined, v)
			}
			full[i] = combined
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	sortOffsetProject(res, full, keys, proj, s.Offset, s.Limit)
	return res, nil
}

// rewriteWindow maps one window call onto the group phase: every
// row-dependent sub-expression — the argument, LAG/LEAD/NTH offsets
// and defaults, PARTITION BY, and the window ORDER BY — is rewritten
// against the group keys and accumulators, so a raw column that is
// neither grouped nor aggregated gets the classic "must appear in the
// GROUP BY clause" error, exactly as Postgres reports it for window
// arguments. Frame offsets stay as parsed: they are row-independent
// (parse-enforced), so there is nothing to map.
func (q *aggQuery) rewriteWindow(w *ExWindow) (*ExWindow, error) {
	c := *w
	var err error
	if c.Arg, err = q.rewrite(w.Arg); err != nil {
		return nil, err
	}
	if c.Offset, err = q.rewrite(w.Offset); err != nil {
		return nil, err
	}
	if c.Default, err = q.rewrite(w.Default); err != nil {
		return nil, err
	}
	if c.Sep, err = q.rewrite(w.Sep); err != nil {
		return nil, err
	}
	if c.Filter, err = q.rewrite(w.Filter); err != nil {
		return nil, err
	}
	c.Partition = make([]Expr, len(w.Partition))
	for i, e := range w.Partition {
		if c.Partition[i], err = q.rewrite(e); err != nil {
			return nil, err
		}
	}
	c.OrderBy = make([]OrderItem, len(w.OrderBy))
	for i, o := range w.OrderBy {
		if o.Ex, err = q.rewrite(o.Ex); err != nil {
			return nil, err
		}
		c.OrderBy[i] = o
	}
	return &c, nil
}

// execSelectAggWindow executes a SELECT that both aggregates and uses
// window functions. Windows evaluate after grouping (Postgres' order:
// WHERE -> GROUP BY/aggregates -> HAVING -> windows -> ORDER BY ->
// LIMIT), so their inputs are the groups, not the base rows — RANK()
// OVER (ORDER BY SUM(x) DESC) ranks whole groups by their sums. The
// bridge is aggQuery's row mode: each HAVING-surviving group
// materializes as a synthetic row (key values then accumulator
// results), every group-phase expression rewrites to positional reads
// into it, and the ordinary window machinery runs over those rows
// unchanged.
func (d *DB) execSelectAggWindow(s *Select) (*Result, error) {
	res := &Result{}
	err := d.read(func(tx *bytdb.Txn) error {
		fp, err := prepareFrom(d.lookup(tx.TableShared), s.From, s.Where)
		if err != nil {
			return err
		}
		fp.flip = true                                     // groups take rows in any order (NP-44)
		if s, err = expandAggStars(fp.sc, s); err != nil { // N-107
			return err
		}
		fp.readColumnsOf(s, d, tx) // scans decode only what s can read (D-39, N-117)
		sc := fp.sc
		// As execSelectAgg: a correlated subquery's outer references
		// pass the rewriter and key, rather than failing to resolve.
		sc.setOuter(d.outer)
		env := &exEnv{d: d, tx: tx, sc: sc, subs: newSubMemo(), outer: d.outer}

		// Extract window calls from a shallow copy of the select list
		// and ORDER BY, as the plain window path does.
		var wins []*ExWindow
		s2 := *s
		s2.Items = make([]SelectItem, len(s.Items))
		for i, it := range s.Items {
			if it.Ex != nil {
				it.Ex = rewriteWindows(it.Ex, sc, &wins)
			}
			s2.Items[i] = it
		}
		s2.OrderBy = make([]OrderItem, len(s.OrderBy))
		for i, o := range s.OrderBy {
			if o.Ex != nil {
				o.Ex = rewriteWindows(o.Ex, sc, &wins)
			}
			s2.OrderBy[i] = o
		}

		// Resolve the aggregate query in row mode, then map each
		// window's own expressions onto the group phase. Both must
		// happen before the scan: they register the accumulators that
		// newGroup clones per group.
		q, err := resolveAgg(sc, &s2, true)
		if err != nil {
			return err
		}
		q.resultCols(&s2, res)
		wins2 := make([]*ExWindow, len(wins))
		for i, w := range wins {
			if wins2[i], err = q.rewriteWindow(w); err != nil {
				return err
			}
		}
		// A set function in a window's PARTITION BY or ORDER BY expands
		// the group rows HAVING keeps before the windows run (N-101), a
		// ProjectSet between Postgres's Agg and WindowAgg. A group row is
		// its key values then its accumulator results, so the input
		// columns start after those; the outputs and sort keys read them
		// where they match.
		winIn, wins2 := windowSRFInputs(sc, wins2, len(q.keys)+len(q.accums))
		if winIn != nil {
			q.matchWindowInputs(winIn)
		}

		groups, err := aggScanGroups(tx, fp, q, env)
		if err != nil {
			return err
		}

		// Materialize each group as a synthetic row and apply HAVING
		// (rewritten to positional reads like everything else). Windows
		// see only the surviving groups, per the evaluation order.
		base := make([][]any, 0, len(groups))
		for _, g := range groups {
			row := make([]any, 0, len(q.keys)+len(g.accs))
			row = append(row, g.keyVals...)
			for i := range g.accs {
				row = append(row, g.accs[i].value())
			}
			if q.having != nil {
				env.row = row
				t, err := evalTruth(env, q.having)
				if err != nil {
					return err
				}
				if t != triTrue {
					continue
				}
			}
			base = append(base, row)
		}
		env.row = nil
		if winIn != nil {
			if base, err = winIn.expand(env, base); err != nil {
				return err
			}
		}

		// Compute every window's value for every group row.
		winvals := newWinVals(len(base), len(wins2))
		for wi, w := range wins2 {
			if err = computeWindow(env, sc, base, w, wi, winvals); err != nil {
				return err
			}
		}

		// Set functions in the select list or ORDER BY expand each
		// group row after its windows are known, and the sort and
		// OFFSET/LIMIT apply to the expanded rows (N-083), as with
		// Postgres's ProjectSet above the WindowAgg.
		if exprs, set := q.groupSRFs(); set != nil {
			rows, err := srfExpand(env, set, len(base), func(i int) []any {
				env.row, env.win = base[i], winvals[i]
				return nil
			}, exprs)
			if err != nil {
				return err
			}
			keys, proj := q.expandedLayout()
			sortOffsetProject(res, rows, keys, proj, s.Offset, s.Limit)
			return nil
		}

		// ORDER BY, OFFSET/LIMIT, and projection over the group rows,
		// with each row's window values visible through env.win. The
		// stable sort keeps key-byte order as the tiebreak, matching
		// the aggregate path's emission order.
		order := make([]int, len(base))
		for i := range order {
			order[i] = i
		}
		if len(q.sorts) > 0 {
			sortVals := make([][]any, len(base))
			for i, row := range base {
				env.row, env.win = row, winvals[i]
				vs := make([]any, len(q.sorts))
				for k, sk := range q.sorts {
					if vs[k], err = evalEx(env, sk.ex); err != nil {
						return err
					}
				}
				sortVals[i] = vs
			}
			slices.SortStableFunc(order, func(a, b int) int {
				for k, sk := range q.sorts {
					c := keyCmpArr(sortVals[a][k], sortVals[b][k], sk.desc, sk.nulls, sk.arr)
					if c != 0 {
						return c
					}
				}
				return 0
			})
		}
		if s.Offset > 0 {
			if s.Offset >= int64(len(order)) {
				order = nil
			} else {
				order = order[s.Offset:]
			}
		}
		if s.Limit >= 0 && int64(len(order)) > s.Limit {
			order = order[:s.Limit]
		}
		res.Rows = make([][]any, len(order))
		for i, ri := range order {
			env.row, env.win = base[ri], winvals[ri]
			out := make([]any, len(q.outs))
			for j, ex := range q.outs {
				if out[j], err = evalEx(env, ex); err != nil {
					return err
				}
			}
			res.Rows[i] = out
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return res, nil
}

// newWinVals makes the per-row window value slots, winvals[i][wi] for
// base row i and window wi: rows slices over one backing array, so the
// slots cost two allocations rather than one per row. Each slice is
// capacity-cut to its own row (nothing appends to them; env.win only
// reads).
func newWinVals(rows, cols int) [][]any {
	flat := make([]any, rows*cols)
	out := make([][]any, rows)
	for i := range out {
		out[i] = flat[i*cols : (i+1)*cols : (i+1)*cols]
	}
	return out
}

// winExec is one window call's execution over all of its partitions:
// the environment its per-row expressions evaluate in, the call and its
// resolved frame, and scratch buffers each partition reuses (NP-43).
//
// env is a copy of the statement's environment whose row moves from row
// to row. A fresh copy per evaluation, as the window code made before,
// is a heap allocation each time (an exEnv escapes through evalEx), and
// a sliding aggregate frame evaluated its argument once per frame row,
// which made it one allocation per row of every frame.
//
// The scratch buffers (sort entries, key values, peer groups, frame
// keys, memoized inputs) belong to the partition being assigned and are
// overwritten by the next, so nothing that outlives assign may keep them.
type winExec struct {
	env     *exEnv
	sc      *scope
	w       *ExWindow
	fs      frameSpec
	wi      int
	base    [][]any
	winvals [][]any

	ents    []winEnt
	flat    []any
	keys    [][]any
	groups  []peerGroup
	groupOf []int
	fr      framer
	segbuf  []seg

	// agg is an aggregate window's per-call setup (window_agg.go), built
	// by the first partition that needs it.
	agg *aggWin

	// obArr flags the window ORDER BY keys that are text[], ordered
	// element by element (N-139); typed once, in computeWindow.
	obArr []bool
}

// eval evaluates e against one base row.
func (wx *winExec) eval(e Expr, row []any) (any, error) {
	wx.env.row = row
	return evalEx(wx.env, e)
}

// computeWindow fills column wi of winvals with one window's per-row
// values: resolve the frame, partition, sort each partition by the
// window ORDER BY, then assign.
func computeWindow(env *exEnv, sc *scope, base [][]any, w *ExWindow, wi int, winvals [][]any) error {
	// Frame offsets are row-independent (enforced at parse), so the
	// frame resolves once per window — and a bad offset (negative,
	// NULL, non-integer) errors even over zero rows.
	fs, err := resolveFrame(env, w)
	if err != nil {
		return err
	}
	re := *env
	wx := &winExec{env: &re, sc: sc, w: w, fs: fs, wi: wi, base: base, winvals: winvals}
	wx.obArr = make([]bool, len(w.OrderBy))
	for j, o := range w.OrderBy {
		wx.obArr[j] = o.Ex != nil && exprType(sc, o.Ex) == bytdb.TTextArray
	}
	parts, err := wx.partitions()
	if err != nil {
		return err
	}
	for _, idxs := range parts {
		keys, err := wx.sortPartition(idxs)
		if err != nil {
			return err
		}
		if err := wx.assign(idxs, keys); err != nil {
			return err
		}
	}
	return nil
}

// partitions splits the base rows into the window's partitions by their
// PARTITION BY values, under the order-preserving tuple encoding GROUP
// BY uses (NULLs partition together). Partitions come in first-seen
// order, each listing its base row indexes ascending; no PARTITION BY
// is one partition of every row.
//
// It is a counting sort over one index array, in two passes:
//
//	pass 1: row i -> partition number pid[i]; sizes[p] counts p's rows
//	carve:  all = [ p0 rows | p1 rows | ... ], parts[p] = its stretch,
//	        empty, with capacity sizes[p]
//	pass 2: parts[pid[i]] = append(parts[pid[i]], i)  (never reallocates)
//
// so the partitions cost four allocations however many there are,
// where a map of growing slices cost several per partition. The key is
// built in one reused buffer and looked up in place; only a new
// partition's key is copied, into the map (NP-42's probe pattern).
func (wx *winExec) partitions() ([][]int, error) {
	base, part := wx.base, wx.w.Partition
	all := make([]int, len(base))
	if len(part) == 0 {
		for i := range all {
			all[i] = i
		}
		return [][]int{all}, nil
	}
	ids := map[string]int{}
	var sizes []int
	pid := make([]int32, len(base))
	vals := make([]any, len(part))
	var kb []byte
	for i, row := range base {
		wx.env.row = row
		for j, e := range part {
			v, err := evalEx(wx.env, e)
			if err != nil {
				return nil, err
			}
			vals[j] = v
		}
		var err error
		if kb, err = appendHashKey(kb[:0], vals); err != nil {
			return nil, serr.Wrap(err, "op", "encode window partition key")
		}
		id, ok := ids[string(kb)]
		if !ok {
			id = len(sizes)
			ids[string(kb)] = id
			sizes = append(sizes, 0)
		}
		sizes[id]++
		pid[i] = int32(id)
	}
	parts := make([][]int, len(sizes))
	off := 0
	for id, n := range sizes {
		parts[id] = all[off : off : off+n]
		off += n
	}
	for i, id := range pid {
		parts[id] = append(parts[id], i)
	}
	return parts, nil
}

// winEnt is one partition row while the partition sorts: its base row
// index and its window ORDER BY values.
type winEnt struct {
	ri  int
	key []any
}

// sortPartition evaluates the window ORDER BY once per row of a
// partition and sorts the partition by it. It leaves idxs in sorted
// order and returns each sorted position's ORDER BY values, keys[n] for
// position n; nil without ORDER BY, when the partition keeps base order.
//
// The values are evaluated once here and handed to everything that
// reads them: the sort, rank's tie test, the peer groups and the RANGE
// frame's key column. Each of those evaluated the ORDER BY again per row
// before (NP-43), and the sort read the values from a map keyed by row
// index, two lookups per comparison. The values of all rows share one
// backing array, and the entries sorted carry their key slice along, so
// a comparison reads two slices and no map.
//
// The sort is pdqsort, which is not stable, with the base row index as
// the last key: idxs arrives ascending (partitions files rows in base
// order), so that tiebreak is exactly the stable sort's order.
func (wx *winExec) sortPartition(idxs []int) ([][]any, error) {
	ob := wx.w.OrderBy
	if len(ob) == 0 {
		return nil, nil
	}
	k, m := len(ob), len(idxs)
	flat := slices.Grow(wx.flat[:0], m*k)[:m*k]
	ents := slices.Grow(wx.ents[:0], m)[:m]
	for n, ri := range idxs {
		wx.env.row = wx.base[ri]
		kv := flat[n*k : (n+1)*k : (n+1)*k]
		for j := range ob {
			v, err := evalEx(wx.env, ob[j].Ex)
			if err != nil {
				return nil, err
			}
			kv[j] = v
		}
		ents[n] = winEnt{ri: ri, key: kv}
	}
	if k == 1 {
		desc, nulls, arr := ob[0].Desc, ob[0].Nulls, wx.obArr[0]
		slices.SortFunc(ents, func(a, b winEnt) int {
			if c := keyCmpArr(a.key[0], b.key[0], desc, nulls, arr); c != 0 {
				return c
			}
			return cmp.Compare(a.ri, b.ri)
		})
	} else {
		slices.SortFunc(ents, func(a, b winEnt) int {
			for j := range ob {
				if c := keyCmpArr(a.key[j], b.key[j], ob[j].Desc, ob[j].Nulls, wx.obArr[j]); c != 0 {
					return c
				}
			}
			return cmp.Compare(a.ri, b.ri)
		})
	}
	keys := slices.Grow(wx.keys[:0], m)[:m]
	for n, e := range ents {
		idxs[n], keys[n] = e.ri, e.key
	}
	wx.flat, wx.ents, wx.keys = flat, ents, keys
	return keys, nil
}

// peers reports whether sorted positions a and b tie on the window
// ORDER BY: always, without one (keys == nil).
func peers(keys [][]any, a, b int) bool {
	return keys == nil || equalVals(keys[a], keys[b])
}

// assign writes the window's value for each row of a single,
// already-sorted partition (idxs, with keys as sortPartition returned
// them). The ranking family and LAG/LEAD ignore the frame (as in
// Postgres — a frame clause on them parses but has no effect);
// everything else evaluates over each row's frame.
func (wx *winExec) assign(idxs []int, keys [][]any) error {
	w, wi, winvals := wx.w, wx.wi, wx.winvals
	switch w.Win {
	case WinRowNumber:
		for n, ri := range idxs {
			winvals[ri][wi] = int64(n + 1)
		}
		return nil
	case WinRank, WinDenseRank:
		var rank, dense int64
		for n, ri := range idxs {
			if n == 0 || !peers(keys, n-1, n) {
				dense++
				rank = int64(n + 1)
			}
			if w.Win == WinRank {
				winvals[ri][wi] = rank
			} else {
				winvals[ri][wi] = dense
			}
		}
		return nil
	case WinLag, WinLead:
		return wx.assignLagLead(idxs)
	case WinNtile:
		return wx.assignNtile(idxs)
	case WinPercentRank, WinCumeDist:
		// Both read the row's peer group (rows tying on the window ORDER
		// BY; the whole partition without one) and ignore the frame, as
		// in Postgres:
		//
		//	percent_rank = (rank - 1) / (rows - 1), 0 for a one-row partition
		//	cume_dist    = (rows up to the last peer of this row) / rows
		//
		// rank is the peer group's first position, 1-based.
		groups, groupOf := wx.peerGroups(keys, len(idxs))
		total := float64(len(idxs))
		for n, ri := range idxs {
			g := groups[groupOf[n]]
			if w.Win == WinCumeDist {
				winvals[ri][wi] = float64(g.hi) / total
			} else if len(idxs) > 1 {
				winvals[ri][wi] = float64(g.lo) / (total - 1)
			} else {
				winvals[ri][wi] = 0.0
			}
		}
		return nil
	}

	// Frame-sensitive: FIRST_VALUE/LAST_VALUE/NTH_VALUE and aggregate
	// windows. RANGE and GROUPS bounds resolve through peer groups (and
	// RANGE offsets through the sort keys), so a framer bundles those
	// once per partition here.
	groups, groupOf := wx.peerGroups(keys, len(idxs))
	fr := wx.newFramer(keys, groups, groupOf)
	if w.Win != WinNone {
		return wx.assignValueFrame(fr, idxs)
	}
	return wx.assignAggFrame(fr, idxs)
}

// assignNtile fills ntile(n) for one sorted partition: the rows split
// into n buckets numbered from 1, as evenly as they go, the first
// rows%n buckets taking one row more than the rest (Postgres's
// window_ntile). n is read once, at the partition's first row, so
// ntile(id) over (order by id) is ntile(1) for the whole partition, as
// in Postgres. A NULL n makes every row NULL; n < 1 is Postgres's
// "argument of ntile must be greater than zero" (22014). More buckets
// than rows numbers the rows 1..rows. The frame is ignored.
//
//	7 rows, ntile(3):  rows/n = 2, rows%n = 1 ─▶  1 1 1 | 2 2 | 3 3
func (wx *winExec) assignNtile(idxs []int) error {
	w, wi, winvals := wx.w, wx.wi, wx.winvals
	if len(idxs) == 0 {
		return nil
	}
	nv, err := wx.eval(w.Arg, wx.base[idxs[0]])
	if err != nil {
		return err
	}
	if nv == nil {
		for _, ri := range idxs {
			winvals[ri][wi] = nil
		}
		return nil
	}
	n, ok := nv.(int64)
	if !ok {
		return serr.New("argument of ntile must be an integer")
	}
	if n <= 0 {
		return serr.New("argument of ntile must be greater than zero")
	}
	rows := int64(len(idxs))
	per, extra := rows/n, rows%n
	bucket, left := int64(1), per
	if extra > 0 {
		left++ // bucket 1 is one of the larger ones
	}
	for _, ri := range idxs {
		if left == 0 {
			bucket++
			left = per
			if bucket <= extra {
				left++
			}
		}
		winvals[ri][wi] = bucket
		left--
	}
	return nil
}

// assignLagLead fills LAG/LEAD values for one sorted partition. Both
// address the whole partition regardless of frame, as in Postgres:
// LAG(v, o) reads o rows back, LEAD(v, o) o rows ahead. The offset is
// evaluated per row (it may be an expression), may be negative (which
// flips direction, as in PG), and a NULL offset yields NULL. Rows past
// either partition edge take the Default expression, or NULL.
func (wx *winExec) assignLagLead(idxs []int) error {
	w, wi, winvals, base := wx.w, wx.wi, wx.winvals, wx.base
	for n, ri := range idxs {
		off := int64(1) // Postgres default offset
		if w.Offset != nil {
			ov, err := wx.eval(w.Offset, base[ri])
			if err != nil {
				return err
			}
			if ov == nil {
				winvals[ri][wi] = nil
				continue
			}
			o, ok := ov.(int64)
			if !ok {
				return serr.New("window function offset must be an integer", "function", w.fnName())
			}
			off = o
		}
		if w.Win == WinLead {
			off = -off
		}
		// Guard the subtraction: |off| bounded by the partition size
		// keeps int64(n)-off well inside int64, so a huge or MinInt64
		// offset can't overflow — it is simply out of the partition.
		t := int64(-1)
		if off >= -int64(len(idxs)) && off <= int64(len(idxs)) {
			t = int64(n) - off
		}
		if t >= 0 && t < int64(len(idxs)) {
			v, err := wx.eval(w.Arg, base[idxs[t]])
			if err != nil {
				return err
			}
			winvals[ri][wi] = v
		} else if w.Default != nil {
			v, err := wx.eval(w.Default, base[ri])
			if err != nil {
				return err
			}
			winvals[ri][wi] = v
		}
	}
	return nil
}

// frameSpec is a window frame ready for per-row use: the bound types
// plus their offsets already evaluated, so computing a row's frame is
// position arithmetic (ROWS/GROUPS) or a sort-key search (RANGE).
type frameSpec struct {
	mode             FrameMode
	start, end       FrameBoundType
	startOff, endOff int64 // ROWS/GROUPS offsets: row / peer-group counts
	startNum, endNum any   // RANGE offsets: distances on the sort key, in the key's family
	// keyType is the window ORDER BY key's type when the frame has RANGE
	// offsets ("" otherwise): it picks the offset's type and, for a date
	// key, the timestamp form newFramer gives the keys (N-064).
	keyType bytdb.ColType
	exclude FrameExclusion
}

// hasRangeOffsets reports whether the frame has RANGE offset bounds,
// which measure distances on the window ORDER BY key and so need the
// key values (and their type checked) rather than just positions.
func (fs frameSpec) hasRangeOffsets() bool {
	return fs.mode == FrameRange &&
		(fs.start == BoundOffsetPreceding || fs.start == BoundOffsetFollowing ||
			fs.end == BoundOffsetPreceding || fs.end == BoundOffsetFollowing)
}

// resolveFrame turns a window's frame clause into a frameSpec,
// evaluating the offset expressions. No clause means the SQL default:
// RANGE UNBOUNDED PRECEDING .. CURRENT ROW. RANGE offsets are typed
// differently from ROWS/GROUPS ones — they are distances on the sort
// key, so they may be fractional, and the key itself must be numeric
// for the arithmetic to exist (the parser already guaranteed exactly
// one ORDER BY column).
func resolveFrame(env *exEnv, w *ExWindow) (frameSpec, error) {
	if w.Frame == nil {
		return frameSpec{mode: FrameRange, start: BoundUnboundedPreceding, end: BoundCurrentRow}, nil
	}
	fs := frameSpec{mode: w.Frame.Mode, start: w.Frame.Start.Type, end: w.Frame.End.Type, exclude: w.Frame.Exclude}
	var err error
	if fs.hasRangeOffsets() {
		// Number keys take distances of their own kind: integer, float8
		// and (N-061) numeric, as Postgres's in_range_int8_int8,
		// in_range_float8_float8 and in_range_numeric_numeric do.
		// Timestamp, interval and (N-064) date keys take interval ones:
		// RANGE BETWEEN INTERVAL '7 days' PRECEDING AND CURRENT ROW.
		t := exprType(env.sc, w.OrderBy[0].Ex)
		switch t {
		case bytdb.TInt, bytdb.TFloat, bytdb.TNumeric, bytdb.TTimestamp, bytdb.TTimestampNTZ, bytdb.TDate, bytdb.TInterval:
		default:
			return fs, serr.New("RANGE with offset PRECEDING/FOLLOWING is not supported for column type " + string(t))
		}
		fs.keyType = t
		if fs.startNum, err = rangeOffset(env, w.Frame.Start.Offset, "starting", t); err != nil {
			return fs, err
		}
		fs.endNum, err = rangeOffset(env, w.Frame.End.Offset, "ending", t)
		return fs, err
	}
	if fs.startOff, err = frameOffset(env, w.Frame.Start.Offset, "starting"); err != nil {
		return fs, err
	}
	fs.endOff, err = frameOffset(env, w.Frame.End.Offset, "ending")
	return fs, err
}

// frameOffset evaluates one ROWS/GROUPS frame offset. The parse-time
// row-independence check makes a nil row safe here; Postgres'
// runtime rules apply — the offset must be a non-null, non-negative
// integer.
func frameOffset(env *exEnv, e Expr, which string) (int64, error) {
	if e == nil {
		return 0, nil
	}
	v, err := evalOn(env, e, nil)
	if err != nil {
		return 0, err
	}
	if v == nil {
		return 0, serr.New("frame " + which + " offset must not be null")
	}
	n, ok := v.(int64)
	if !ok {
		return 0, serr.New("frame " + which + " offset must be an integer")
	}
	if n < 0 {
		return 0, serr.New("frame " + which + " offset must not be negative")
	}
	return n, nil
}

// rangeOffset evaluates one RANGE frame offset: a non-null distance on
// the sort key, converted to the key's family so the in_range test
// (rangeTest) compares like with like:
//
//	key type                    offset becomes
//	timestamp, date, interval   an interval
//	float8                      a float64 (from any number)
//	numeric                     a Decimal (an integer exactly; N-061)
//	integer                     itself (an int64, or a fractional
//	                            number, which compares as a number)
//
// An untyped quoted offset reads as the key's offset type, as Postgres
// resolves it to the in_range function's argument: '1 day' over a
// timestamp, 'Infinity' over a float8 or numeric (N-061; it used to be
// refused as "must be numeric"). A negative or NaN size is Postgres's
// 22013 runtime error, numeric's -Infinity included.
func rangeOffset(env *exEnv, e Expr, which string, keyType bytdb.ColType) (any, error) {
	if e == nil {
		return nil, nil
	}
	v, err := evalOn(env, e, nil)
	if err != nil {
		return nil, err
	}
	if v == nil {
		return nil, serr.New("frame " + which + " offset must not be null")
	}
	badSize := func() error { return serr.New("invalid preceding or following size in window function") }
	switch keyType {
	case bytdb.TTimestamp, bytdb.TTimestampNTZ, bytdb.TDate, bytdb.TInterval:
		// An interval distance; an untyped '1 day' reads as one, as
		// Postgres resolves the offset to the in_range function's type.
		// The text reads under the session's IntervalStyle (N-069 (2)).
		if s, ok := v.(string); ok {
			if v, err = interval.ParseTypmodStyle(s, interval.NoTypmod, env.intervalStyle()); err != nil {
				return nil, err
			}
		}
		iv, ok := v.(bytdb.Interval)
		if !ok {
			return nil, serr.New("frame " + which + " offset must be an interval")
		}
		if iv.Cmp(bytdb.Interval{}) < 0 {
			return nil, badSize()
		}
		return iv, nil
	case bytdb.TFloat, bytdb.TNumeric, bytdb.TInt:
		if s, ok := v.(string); ok {
			if v, err = coerceLit(s, keyType); err != nil {
				return nil, err
			}
		}
	}
	if keyType == bytdb.TNumeric {
		var d bytdb.Decimal
		switch x := v.(type) {
		case bytdb.Decimal:
			d = x
		case int64:
			d = decimal.FromInt64(x)
		case float64:
			// Postgres has no in_range(numeric, float8); bytdb takes the
			// float as numeric, as its float8 -> numeric cast reads it.
			if d, err = decimal.FromFloat64(x, 15); err != nil {
				return nil, err
			}
		default:
			return nil, serr.New("frame " + which + " offset must be numeric")
		}
		if d.IsNaN() || d.Sign() < 0 || d.IsInf(-1) {
			return nil, badSize()
		}
		return d, nil
	}
	f, ok := asFloat(v)
	if !ok {
		return nil, serr.New("frame " + which + " offset must be numeric")
	}
	if f < 0 || math.IsNaN(f) {
		return nil, badSize()
	}
	if keyType == bytdb.TFloat {
		return f, nil // in_range_float8_float8 takes a float8 distance
	}
	return v, nil
}

// peerGroup is one run of ORDER BY peers, as a half-open range of
// partition positions.
type peerGroup struct{ lo, hi int }

// peerGroups splits a sorted partition into ORDER BY peer groups:
// groups[g] is group g's position range and groupOf[k] the group of
// partition position k. With no ORDER BY every row is a peer — one
// group spanning the partition — which is exactly what makes the
// default frame cover the whole partition in that case. The peer test
// reads the ORDER BY values sortPartition evaluated (keys), and both
// slices are wx's scratch, valid for this partition only.
func (wx *winExec) peerGroups(keys [][]any, size int) (groups []peerGroup, groupOf []int) {
	groupOf = slices.Grow(wx.groupOf[:0], size)[:size]
	groups = wx.groups[:0]
	if keys == nil {
		clear(groupOf)
		groups = append(groups, peerGroup{0, size})
	} else {
		for i := 0; i < size; {
			j := i + 1
			for j < size && equalVals(keys[i], keys[j]) {
				j++
			}
			for k := i; k < j; k++ {
				groupOf[k] = len(groups)
			}
			groups = append(groups, peerGroup{lo: i, hi: j})
			i = j
		}
	}
	wx.groupOf, wx.groups = groupOf, groups
	return groups, groupOf
}

// framer computes per-row frames for one sorted partition. It bundles
// the resolved frameSpec with the partition context every bound type
// needs: peer groups for RANGE/GROUPS CURRENT ROW and GROUPS offsets,
// and — only when the frame has RANGE offset bounds — the sort-key
// value of every row, since those offsets are distances on the key.
type framer struct {
	fs      frameSpec
	size    int
	groups  []peerGroup
	groupOf []int
	// RANGE-offset context (nil/zero otherwise): keys[k] is the single
	// window ORDER BY key at partition position k, desc its direction,
	// and [nnLo, nnHi) the contiguous run of non-NULL keys (NULLs sort
	// last ascending, first descending, so one run at one end).
	keys       []any
	desc       bool
	nnLo, nnHi int
	// heads[k] / tails[k] are row k's RANGE offset start and end
	// positions, resolved for the whole partition up front by
	// rangeEdges (N-125). Each is set only when that bound is a RANGE
	// offset; bounds reads them in place of a per-row search.
	heads, tails []int
}

// newFramer builds a partition's framer in wx's reused one, taking the
// sort keys from the partition's ORDER BY values when the frame has
// RANGE offset bounds (sortPartition evaluated them once; this read
// them a second time per row before NP-43).
func (wx *winExec) newFramer(keys [][]any, groups []peerGroup, groupOf []int) *framer {
	fs, size := wx.fs, len(groupOf)
	fr := &wx.fr
	*fr = framer{fs: fs, size: size, groups: groups, groupOf: groupOf,
		keys: fr.keys[:0], heads: fr.heads[:0], tails: fr.tails[:0]}
	if !fs.hasRangeOffsets() {
		return fr
	}
	fr.desc = wx.w.OrderBy[0].Desc
	fr.keys = slices.Grow(fr.keys, size)[:size]
	for k := range size {
		v := keys[k][0]
		// A date key is held as its midnight timestamp (N-064), which
		// is what Postgres's in_range_date_interval compares: it
		// converts both dates with date2timestamp and defers to the
		// timestamp version. Done once per row here, the interval
		// threshold is then exact (date + interval '36 hours' lands
		// mid-day, between two dates) with no rounding toward the
		// frame edge. The conversion keeps the order and the
		// infinities, so the sorted run and its NULL ends are unchanged.
		if days, ok := v.(int64); ok && fs.keyType == bytdb.TDate {
			v = bytdb.DateToTimestamp(days)
		}
		fr.keys[k] = v
	}
	// Trim the NULL run off whichever end it sorted to.
	fr.nnLo, fr.nnHi = 0, size
	for fr.nnHi > fr.nnLo && fr.keys[fr.nnHi-1] == nil {
		fr.nnHi--
	}
	for fr.nnLo < fr.nnHi && fr.keys[fr.nnLo] == nil {
		fr.nnLo++
	}
	// hasRangeOffsets put the frame in RANGE mode, so an offset bound
	// here is a RANGE offset; the other side may be UNBOUNDED or
	// CURRENT ROW and needs no edges.
	if fs.start == BoundOffsetPreceding || fs.start == BoundOffsetFollowing {
		fr.heads = fr.rangeEdges(fr.heads, fs.startNum, fs.start == BoundOffsetPreceding, false)
	}
	if fs.end == BoundOffsetPreceding || fs.end == BoundOffsetFollowing {
		fr.tails = fr.rangeEdges(fr.tails, fs.endNum, fs.end == BoundOffsetPreceding, true)
	}
	return fr
}

// bounds computes the frame of the row at partition position n as a
// half-open position range [lo, hi) over a partition of size rows.
// ROWS bounds are plain position arithmetic; GROUPS bounds (and every
// mode's CURRENT ROW) resolve through peer groups — CURRENT ROW means
// the current row's whole peer group, and a GROUPS offset steps whole
// groups; RANGE offset bounds are distances on the sort key, which
// newFramer resolved for every row (rangeEdges):
//
//	positions: 0 1 | 2 3 4 | 5      (| = peer-group boundary)
//	ROWS   BETWEEN 1 PRECEDING AND 1 FOLLOWING  at n=3 -> [2,5)
//	GROUPS BETWEEN 1 PRECEDING AND CURRENT ROW  at n=3 -> [0,5)
//
//	keys:      1 2 | 4 4 | 7                    (RANGE, ORDER BY key)
//	RANGE  BETWEEN 2 PRECEDING AND 2 FOLLOWING  at key=4 -> keys in [2,6] -> [1,4)
//
// Bounds past a partition edge clamp to it, and a start past the end
// yields an empty frame (lo == hi) — legal, and NULL/zero-count
// downstream.
func (fr *framer) bounds(n int) (lo, hi int) {
	fs, size := fr.fs, fr.size
	g := fr.groupOf[n]
	// Clamp offsets to the position/group count first: anything larger
	// lands past an edge regardless, and clamping keeps the arithmetic
	// below far from int overflow even for absurd literal offsets.
	// (RANGE offsets never enter position arithmetic, so they are not
	// clamped — rangeEdges saturates its key arithmetic instead.)
	so := int(min(fs.startOff, int64(size)))
	eo := int(min(fs.endOff, int64(size)))
	switch fs.start {
	case BoundUnboundedPreceding:
		lo = 0
	case BoundOffsetPreceding:
		switch {
		case fs.mode == FrameRows:
			lo = n - so
		case fs.mode == FrameRange:
			lo = fr.heads[n]
		default:
			if pg := g - so; pg < 0 {
				lo = 0 // group before the partition: frame starts at its head
			} else {
				lo = fr.groups[pg].lo
			}
		}
	case BoundCurrentRow:
		if fs.mode == FrameRows {
			lo = n
		} else {
			lo = fr.groups[g].lo
		}
	case BoundOffsetFollowing:
		switch {
		case fs.mode == FrameRows:
			lo = n + so
		case fs.mode == FrameRange:
			lo = fr.heads[n]
		default:
			if pg := g + so; pg >= len(fr.groups) {
				lo = size // group after the partition: empty frame
			} else {
				lo = fr.groups[pg].lo
			}
		}
	}
	switch fs.end {
	case BoundOffsetPreceding:
		switch {
		case fs.mode == FrameRows:
			hi = n - eo + 1
		case fs.mode == FrameRange:
			hi = fr.tails[n]
		default:
			if pg := g - eo; pg < 0 {
				hi = 0 // group before the partition: empty frame
			} else {
				hi = fr.groups[pg].hi
			}
		}
	case BoundCurrentRow:
		if fs.mode == FrameRows {
			hi = n + 1
		} else {
			hi = fr.groups[g].hi
		}
	case BoundOffsetFollowing:
		switch {
		case fs.mode == FrameRows:
			hi = n + eo + 1
		case fs.mode == FrameRange:
			hi = fr.tails[n]
		default:
			if pg := g + eo; pg >= len(fr.groups) {
				hi = size // group after the partition: frame ends at its tail
			} else {
				hi = fr.groups[pg].hi
			}
		}
	case BoundUnboundedFollowing:
		hi = size
	}
	lo = max(0, min(lo, size))
	hi = max(lo, min(hi, size))
	return lo, hi
}

// rangeEdges resolves one RANGE offset bound for every row of the
// partition, into buf (reused): buf[n] is the boundary position where
// the sort key crosses key(n) ± off — the first in-frame row for a
// start bound, one past the last in-frame row for an end bound (end).
//
// Each row's walk resumes at the previous row's edge and only moves
// forward, as Postgres's update_frameheadpos / update_frametailpos
// walk theirs (N-125). Over sorted keys that is the same edge an exact
// search finds, as long as key(n) ± off grows with key(n). Calendar
// arithmetic breaks that: a month offset clamps the day to the shorter
// month, so a later key can reach back further than an earlier one.
// Postgres then keeps the previous edge, and so does bytdb, since
// Postgres is its reference here:
//
//	row  ts (sorted)    ts - 1 mon     exact head    head
//	#4   02-29 00:00
//	#5   02-29 06:00
//	#6   02-29 22:00
//	#8   03-29 22:00    02-29 22:00    #6            #6
//	#9   03-30 00:00    02-29 00:00    #4  (back)    #6  (stays)
//	#10  03-31 12:00    02-29 12:00    #6            #6
//
// Every edge is therefore the running maximum of the exact ones, for
// either bound, either direction and either sort order (head and tail
// alike: Postgres's tail never moves back either), which makes every
// frame's head and tail non-decreasing in the row position. The exact
// definition would take rows #4 and #5 into #9's frame; Postgres's
// executor assumes no edge ever moves back ("the frame head should
// never move backwards", in eval_windowaggregates), and its walks are
// written so that none can.
//
// The walk also makes the whole partition O(rows): the edge only
// advances, so the in_range tests across all rows number about two per
// row, against a binary search's log2(rows) a row.
//
// Confining the walk to [nnLo, nnHi) is what implements Postgres'
// NULL semantics for a non-NULL current row: NULL keys sort to one
// end and act as infinitely preceding/following there, so an offset
// bound never reaches them — yet an UNBOUNDED or over-the-edge bound
// on the other side still takes them in, because these positions
// only ever clamp the NULL side of the partition off via nnLo/nnHi.
// A NULL current row is within any distance of NULL and of nothing
// else (Postgres' in_range), so its offset bounds are just its peer
// group's edges. Those never fall below the running edge: with NULLs
// last, the NULL group starts at nnHi, which no non-NULL row's walk
// passes; with NULLs first, the NULL rows come first and their edges
// (0 and nnLo) are where the walk starts.
func (fr *framer) rangeEdges(buf []int, off any, preceding, end bool) []int {
	buf = slices.Grow(buf, fr.size)[:fr.size]
	// The bound is an in_range test, set up as Postgres's
	// nodeWindowAgg sets it up (update_frameheadpos / tailpos):
	//
	//	bound              sub (v - off)   less (key <= threshold)
	//	start, PRECEDING   true            false: key >= v - off
	//	start, FOLLOWING   false           false: key >= v + off
	//	end,   PRECEDING   true            true:  key <= v - off
	//	end,   FOLLOWING   false           true:  key <= v + off
	//
	// and under DESC both flags flip, since the frame then runs toward
	// smaller keys. Over the sorted non-NULL run, a start bound's test
	// is false and then true (the edge is the first row that passes)
	// and an end bound's true and then false (the edge is the first row
	// that fails): either way the walk advances while in() == end.
	sub, less := preceding, end
	if fr.desc {
		sub, less = !sub, !less
	}
	p := 0 // the previous row's edge, where this row's walk resumes
	for n := range fr.size {
		v := fr.keys[n]
		if v == nil {
			g := fr.groups[fr.groupOf[n]]
			if end {
				p = max(p, g.hi)
			} else {
				p = max(p, g.lo)
			}
			buf[n] = p
			continue
		}
		p = max(p, fr.nnLo)
		rt := newRangeTest(v, off, sub, less)
		for p < fr.nnHi && rt.in(fr.keys[p]) == end {
			p++
		}
		buf[n] = p
	}
	return buf
}

// rangeTest is in_range(·, base, off, sub, less) for one current row's
// key base: whether a key lies on the frame side of base ± off (key >=
// base ± off, or <= when less). newRangeTest computes the threshold
// once per row, not per probe. It is a plain value rather than a
// closure, so building one per row and bound allocates nothing (a
// returned closure would escape to the heap: 4 allocations a row).
//
// Float and numeric distances follow Postgres's in_range_float8_float8
// and in_range_numeric_numeric, whose special values the threshold
// alone would get wrong (N-061):
//
//   - NaN sorts after every other value, so a NaN key is within any
//     distance of a NaN base and beyond (after) any other base. A
//     non-NaN key is before a NaN base.
//   - An infinite distance from the infinity on its own side (+Inf -
//     Infinity PRECEDING, -Inf + Infinity FOLLOWING) would be NaN.
//     Postgres takes in every non-NaN key there, consistent with +Inf
//     infinitely following +Inf.
//   - Otherwise base ± off is ordinary arithmetic, infinities included
//     (-1 - Infinity is -Infinity), and compares as usual.
//
// Integer, timestamp (and date, held as timestamps) and interval keys
// have no NaN, and their thresholds saturate instead of overflowing
// (rangeThreshold), so the plain comparison is exact for them.
type rangeTest struct {
	kind rangeTestKind
	less bool
	td   bytdb.Decimal // rtDecimal's threshold
	tf   float64       // rtFloat's threshold
	t    any           // rtPlain's threshold
}

type rangeTestKind uint8

const (
	rtPlain   rangeTestKind = iota // compareVals against t
	rtDecimal                      // numeric: NaN rules, then Cmp against td
	rtFloat                        // float8: NaN rules, then against tf
	rtNaNBase                      // base is NaN: only NaN keys are at it
	rtAllIn                        // ±Inf distance from its own infinity
)

func newRangeTest(base, off any, sub, less bool) rangeTest {
	rt := rangeTest{less: less}
	switch o := off.(type) {
	case bytdb.Decimal:
		b, _ := asDecimal(base)
		switch {
		case b.IsNaN():
			rt.kind = rtNaNBase
		case o.IsInf(1) && ((sub && b.IsInf(1)) || (!sub && b.IsInf(-1))):
			rt.kind = rtAllIn
		default:
			rt.kind = rtDecimal
			var err error
			if sub {
				rt.td, err = b.Sub(o)
			} else {
				rt.td, err = b.Add(o)
			}
			if err != nil { // beyond numeric's range: past every key on that side
				rt.td = decimal.Inf(1)
				if sub {
					rt.td = decimal.Inf(-1)
				}
			}
		}
		return rt
	case float64:
		b, _ := asFloat(base)
		switch {
		case math.IsNaN(b):
			rt.kind = rtNaNBase
		case math.IsInf(o, 1) && ((sub && math.IsInf(b, 1)) || (!sub && math.IsInf(b, -1))):
			rt.kind = rtAllIn
		default:
			rt.kind = rtFloat
			if rt.tf = b + o; sub {
				rt.tf = b - o
			}
		}
		return rt
	case bytdb.Interval:
		// Postgres 17's in_range_timestamp_interval and
		// in_range_interval_interval: +infinity PRECEDING from a
		// +infinity key, or FOLLOWING from a -infinity key, would be
		// ∞ − ∞ (an error in the arithmetic), so like the float case it
		// takes in every key. (A -infinity offset never gets here:
		// rangeOffset refuses a negative size.)
		if o.IsInf(1) && infiniteKey(base, sub) {
			rt.kind = rtAllIn
			return rt
		}
	}
	rt.kind, rt.t = rtPlain, rangeThreshold(base, off, sub)
	return rt
}

// infiniteKey reports whether a timestamp, date or interval key is the
// infinity an infinite offset cannot move away from: +infinity when the
// offset is subtracted (sub), -infinity when it is added.
func infiniteKey(base any, sub bool) bool {
	switch b := base.(type) {
	case int64: // a timestamp or date, as microseconds
		if sub {
			return b == bytdb.TimestampInfinity
		}
		return b == bytdb.TimestampNegInfinity
	case bytdb.Interval:
		if sub {
			return b.IsInf(1)
		}
		return b.IsInf(-1)
	}
	return false
}

// in reports whether key (non-NULL) passes the test.
func (rt *rangeTest) in(key any) bool {
	var c int
	switch rt.kind {
	case rtPlain:
		c, _ = compareVals(key, rt.t) // both non-NULL
	case rtNaNBase:
		// A NaN key is at a NaN base (within any distance); any other
		// key is before it, so it passes only a "<=" test.
		return keyIsNaN(key) || rt.less
	case rtAllIn:
		// Every non-NaN key; a NaN key is after even an infinity, so it
		// passes only a ">=" test.
		return !keyIsNaN(key) || !rt.less
	case rtDecimal:
		d, _ := asDecimal(key)
		if d.IsNaN() {
			return !rt.less // NaN sorts after every threshold
		}
		c = d.Cmp(rt.td)
	case rtFloat:
		f, _ := asFloat(key)
		switch {
		case math.IsNaN(f):
			return !rt.less
		case f < rt.tf:
			c = -1
		case f > rt.tf:
			c = 1
		}
	}
	if rt.less {
		return c <= 0
	}
	return c >= 0
}

// keyIsNaN reports whether a float or numeric key is NaN.
func keyIsNaN(key any) bool {
	switch x := key.(type) {
	case float64:
		return math.IsNaN(x)
	case bytdb.Decimal:
		return x.IsNaN()
	}
	return false
}

// seg is one contiguous run of frame positions; frame exclusion can
// split a row's frame into at most three of these.
type seg struct{ lo, hi int }

// segs computes the frame of the row at partition position n as an
// ordered list of disjoint, non-empty position segments. Without an
// EXCLUDE clause that is just bounds(n); with one, the excluded run —
// the current row, its whole peer group, or the peers minus the row
// itself (TIES) — is clipped out of [lo, hi):
//
//	bounds  [lo...............hi)    peers [pLo ..n.. pHi)
//	EXCLUDE CURRENT ROW  ->  [lo, n)   ∪ [n+1, hi)
//	EXCLUDE GROUP        ->  [lo, pLo) ∪ [pHi, hi)
//	EXCLUDE TIES         ->  [lo, pLo) ∪ [n, n+1) ∪ [pHi, hi)
//
// Every piece is intersected with [lo, hi): exclusion only removes
// rows the bounds selected, so TIES does not re-admit a current row
// the frame never contained. buf is appended to and returned, letting
// callers reuse one backing array across rows.
func (fr *framer) segs(n int, buf []seg) []seg {
	lo, hi := fr.bounds(n)
	xLo, xHi := n, n+1 // the excluded run; CURRENT ROW's case
	switch fr.fs.exclude {
	case ExcludeNoOthers:
		if lo < hi {
			buf = append(buf, seg{lo, hi})
		}
		return buf
	case ExcludeGroup, ExcludeTies:
		g := fr.groups[fr.groupOf[n]]
		xLo, xHi = g.lo, g.hi
	}
	if l := (seg{lo, min(hi, xLo)}); l.lo < l.hi {
		buf = append(buf, l)
	}
	if fr.fs.exclude == ExcludeTies {
		if m := (seg{max(lo, n), min(hi, n+1)}); m.lo < m.hi {
			buf = append(buf, m)
		}
	}
	if r := (seg{max(lo, xHi), hi}); r.lo < r.hi {
		buf = append(buf, r)
	}
	return buf
}

// segPos maps the k-th frame row (0-based) to its partition position
// by walking the segments in order.
func segPos(segs []seg, k int) int {
	for _, s := range segs {
		if k < s.hi-s.lo {
			return s.lo + k
		}
		k -= s.hi - s.lo
	}
	return -1 // unreachable: callers bound k by the summed length
}

// rangeThreshold computes the sort-key boundary v ± off for a RANGE
// offset bound (sub chooses the sign), for rangeTest's integer,
// timestamp and interval keys. Pure-int arithmetic stays exact, with a
// saturation guard: off is validated non-negative, so wraparound is
// detectable by direction, and an overflowed threshold lies past every
// representable key — ±Inf compares the same way. A float or numeric
// distance never reaches here since N-061 (rangeTest applies their
// special-value rules); the float branch below remains for a mixed
// key and offset that matched neither, as a plain number comparison.
func rangeThreshold(v, off any, sub bool) any {
	if iv, ok := off.(bytdb.Interval); ok {
		return intervalThreshold(v, iv, sub)
	}
	vi, vok := v.(int64)
	oi, ook := off.(int64)
	if vok && ook {
		if sub {
			if r := vi - oi; r <= vi {
				return r
			}
			return math.Inf(-1)
		}
		if r := vi + oi; r >= vi {
			return r
		}
		return math.Inf(1)
	}
	vf, _ := asFloat(v)
	of, _ := asFloat(off)
	if sub {
		return vf - of
	}
	return vf + of
}

// intervalThreshold is rangeThreshold for an interval distance (N-053):
// a timestamp key moves on the calendar (timestamp ± interval), an
// interval key by interval arithmetic. A threshold that leaves its
// type's range lies past every key, and saturates to the extreme on
// that side (±Inf against a timestamp's int64, the interval infinity
// against an interval), as the integer path does; Postgres raises
// "out of range" there instead. An infinite timestamp key stays
// infinite, so it is within any distance of its own infinity.
//
// Infinite offsets and keys (N-069) go through the same arithmetic,
// which follows Postgres 17: a finite key ± infinity is that infinity,
// and an infinite key keeps its sign. The one ∞ − ∞ case that
// arithmetic refuses, Postgres answers "every key", and newRangeTest
// catches it before this runs.
func intervalThreshold(v any, off bytdb.Interval, sub bool) any {
	switch x := v.(type) {
	case int64:
		var t int64
		var err error
		if sub {
			t, err = interval.SubFrom(x, off)
		} else {
			t, err = interval.AddTo(x, off)
		}
		if err != nil {
			if sub {
				return math.Inf(-1)
			}
			return math.Inf(1)
		}
		return t
	case bytdb.Interval:
		var t bytdb.Interval
		var err error
		if sub {
			t, err = x.Sub(off)
		} else {
			t, err = x.Add(off)
		}
		if err != nil {
			if sub {
				return interval.NegInfinity
			}
			return interval.Infinity
		}
		return t
	}
	return v
}

// assignValueFrame fills FIRST_VALUE/LAST_VALUE/NTH_VALUE for one
// sorted partition: each row surfaces one row of its own frame. Under
// the default frame LAST_VALUE lands on the current row's last peer
// (the famous PG surprise — not the partition end); explicit bounds
// (or an EXCLUDE clause, which can hollow the frame into segments)
// can make any frame, including an empty one, which yields NULL.
func (wx *winExec) assignValueFrame(fr *framer, idxs []int) error {
	w, wi, winvals, base := wx.w, wx.wi, wx.winvals, wx.base
	segbuf := wx.segbuf[:0]
	defer func() { wx.segbuf = segbuf }()
	for n, ri := range idxs {
		segbuf = fr.segs(n, segbuf[:0])
		total := 0
		for _, s := range segbuf {
			total += s.hi - s.lo
		}
		var t int // frame position to surface
		switch w.Win {
		case WinFirstValue:
			if total == 0 {
				continue // empty frame -> NULL
			}
			t = segbuf[0].lo
		case WinLastValue:
			if total == 0 {
				continue
			}
			t = segbuf[len(segbuf)-1].hi - 1
		default: // NTH_VALUE: n evaluates per row, so peers can differ
			nv, err := wx.eval(w.Offset, base[ri])
			if err != nil {
				return err
			}
			if nv == nil {
				continue // NULL n -> NULL, as in Postgres
			}
			nth, ok := nv.(int64)
			if !ok {
				return serr.New("nth_value argument must be an integer")
			}
			if nth < 1 {
				return serr.New("argument of nth_value must be greater than zero")
			}
			if nth > int64(total) {
				continue // frame shorter than n (or empty) -> NULL
			}
			t = segPos(segbuf, int(nth)-1)
		}
		v, err := wx.eval(w.Arg, base[idxs[t]])
		if err != nil {
			return err
		}
		winvals[ri][wi] = v
	}
	return nil
}

// evalOn evaluates a single expression against one row in a copy of
// env, leaving the caller's row alone. Only the frame offsets use it,
// once per window; per-row evaluation goes through winExec.eval, whose
// one environment copy serves every row.
func evalOn(env *exEnv, e Expr, row []any) (any, error) {
	re := *env
	re.row = row
	return evalEx(&re, e)
}

// equalVals reports whether two value slices are equal under the
// comparison ordering, with NULLs equal to each other (peer grouping).
func equalVals(a, b []any) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] == nil && b[i] == nil {
			continue
		}
		if a[i] == nil || b[i] == nil {
			return false
		}
		if c, ok := compareVals(a[i], b[i]); !ok || c != 0 {
			return false
		}
	}
	return true
}
