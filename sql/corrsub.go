package sql

// Outer-value binding for correlated subqueries.
//
// decorrelate lowers a subquery predicate that references an enclosing
// query's column into a Cond leaf, and Cond leaves never push into
// scans (ast.go). That made `WHERE t.x = outer.y` a full scan of t per
// outer row even when t.x is the primary key — the correlated analogue
// of the quadratic nested-loop join fixed by joinStep's predTmpl
// machinery. This file closes the gap the same way: the correlated
// conjunct becomes a template Pred whose Val is bound from the current
// outer row just before each subquery invocation, so planScan can turn
// the inner scan into a point get or bounded range, and plan.rebind
// refreshes the pushed bounds across invocations without re-planning.
//
// The shape, per correlated conjunct `inner.col op outer.ref`:
//
//	prepare (once per statement, cached in the subMemo):
//	    WHERE tree  ──decorrelateCollect──►  Cond leaf (residual truth,
//	                        │                exactly as before)
//	                        └──────────────► template Pred on the inner
//	                                         table's joinStep.static
//	each invocation (one outer row):
//	    bind: pred.Val = env.lookupVal(outer.ref)   ── the same climb
//	    runJoin: rowPlan pushes/rebinds the bound value into the scan
//
// Correctness leans on two existing invariants rather than new ones:
//
//  1. The Cond leaf stays in the WHERE tree untouched, so the final
//     row filter is byte-for-byte today's. The template only narrows
//     what the step's scan visits and pre-filters via plan.matches —
//     and both of those evaluate the template through checkPred, the
//     same comparison core the Cond's ExCmp reaches (expr.go), with
//     the same operand values (bind resolves the outer reference with
//     env.lookupVal, the exact climb the Cond's ExCol performs after
//     failing inner resolution). Agreement is by construction, not by
//     parallel reimplementation.
//
//  2. plan.rebind's soundness argument — the access path depends only
//     on which columns are bound and each bound value's Go type —
//     transfers intact: the outer reference names a fixed column, so
//     its value type is fixed too. Where that can wobble (untyped
//     virtual-table rows), bind detects the type change and drops the
//     step's cached plan so it re-plans instead of pushing a wrongly
//     encoded bound.
//
// Templates are extracted only from top-level AND conjuncts of the
// subquery's WHERE (a predicate under OR or NOT is not individually
// required, so pushing it would wrongly narrow the scan), only for the
// strict comparison operators planScan can push, and only onto steps
// that take WHERE pushdown at all — prepareFrom's own rule excludes
// NULL-extended (LEFT JOIN) tables, and virtual tables have no scans
// to push into. Correlated ON conjuncts keep today's Cond-only path.

import (
	"github.com/rohanthewiz/serr"
)

// corrSpec is one extraction from the WHERE walk: the inner side as a
// pushable item, the operator oriented inner-side-first, and the outer
// column reference to bind per invocation.
type corrSpec struct {
	item SelectItem
	op   PredOp
	ref  ColRef
}

// corrTmpl is a live template: the Pred sitting in a step's static
// list (allocated once; Val mutated by bind) plus what bind needs.
type corrTmpl struct {
	step int      // fp.steps index of the inner table the Pred pushes into
	pred *Pred    // shared with fp.steps[step].static
	ref  ColRef   // outer side, re-resolved against the live env each bind
	typ  pushKind // kind (pushKindOf) last bound; a change invalidates the step's plan
}

// subPrep is a subquery's prepared FROM, reusable across invocations
// within one statement. Reuse is sound because everything cached here
// derives from the subquery's own AST and its tables' descriptors
// (plus any virtual tables' rows, which are materialized per
// statement); nothing outer-row-dependent is baked in — outer values
// arrive through bind, and outer name resolution is redone per bind.
type subPrep struct {
	fp    *fromPlan
	tmpls []corrTmpl
	// envSC is the enclosing scope the templates were extracted under.
	// Template existence is the one prepare-time decision that looks
	// outward (resolvesOutward), so a different enclosing scope —
	// possible when the enclosing query itself re-prepares — re-runs
	// extraction rather than trusting a stale verdict.
	envSC *scope
}

// prepareSubFrom is the shared front half of the four subquery runners
// (scalar, ANY/ALL column, ARRAY, EXISTS): scope, decorrelation,
// prepareFrom, template extraction, caching, and per-invocation
// binding. empty=true means the subquery provably yields no rows this
// invocation (a correlated operand is NULL) and runJoin can be skipped
// outright — the caller still applies its own empty-result semantics
// (NULL scalar, count()=0, empty array, EXISTS false).
func prepareSubFrom(env *exEnv, sel *Select) (fp *fromPlan, empty bool, err error) {
	m := env.subMemo()
	var sp *subPrep
	if m != nil {
		if cached, ok := m.plans[sel]; ok && cached.envSC == env.sc {
			sp = cached
		}
	}
	if sp == nil {
		sp = &subPrep{envSC: env.sc}
		if sp.fp, err = buildSubFrom(env, sel, sp); err != nil {
			return nil, false, err
		}
		// Statement paths that never seed a memo still get within-
		// invocation pushdown from the fresh templates; they just
		// re-prepare per invocation, the pre-existing cost.
		if m != nil {
			m.setPlan(sel, sp)
		}
	}
	empty, ok := sp.bind(env)
	if !ok {
		// An outer reference did not evaluate here (e.g. its column is
		// past the end of a partial row during ON evaluation). Fall back
		// to the untemplated preparation, preserving lazy resolution:
		// a name only errors when a row actually reaches its Cond.
		fp, err = buildSubFrom(env, sel, nil)
		return fp, false, err
	}
	return sp.fp, empty, nil
}

// buildSubFrom prepares a subquery's FROM and WHERE. With sp non-nil
// it also extracts correlated templates and attaches them to their
// steps; with sp nil it is exactly the legacy preparation.
func buildSubFrom(env *exEnv, sel *Select, sp *subPrep) (*fromPlan, error) {
	lk := env.d.lookup(env.tx.TableShared)
	sc, err := buildScope(lk, sel.From)
	if err != nil {
		return nil, err
	}
	from := make([]FromItem, len(sel.From))
	copy(from, sel.From)
	for k := range from {
		from[k].On = decorrelate(from[k].On, sc.onScope(sel.From, k))
	}
	var specs []corrSpec
	var where BoolExpr
	if sp != nil {
		where = decorrelateCollect(sel.Where, sc, env, &specs)
	} else {
		where = decorrelate(sel.Where, sc)
	}
	fp, err := prepareFrom(lk, from, where)
	if err != nil {
		return nil, err
	}
	var corr []bool // steps given a template: their scans read the outer row
	for _, spec := range specs {
		ord, err := sc.resolve(spec.item.Col)
		if err != nil {
			// Unreachable: collection required inner resolution. Surface
			// it rather than push a misresolved bound.
			return nil, serr.Wrap(err, "op", "attach correlated template")
		}
		k := sc.tableOf(ord)
		step := &fp.steps[k]
		if nullable(from, k) || step.st.rows != nil {
			// prepareFrom's WHERE-pushdown rule: a NULL-extended table's
			// WHERE conjuncts wait for the post-join filter. Virtual
			// tables take no pushdown at all. The Cond still filters.
			continue
		}
		pred := &Pred{Item: spec.item, Op: spec.op}
		step.static = append(step.static, pred)
		sp.tmpls = append(sp.tmpls, corrTmpl{step: k, pred: pred, ref: spec.ref})
		if corr == nil {
			corr = make([]bool, len(fp.steps))
		}
		corr[k] = true
	}
	if m := env.subMemo(); sp != nil && m != nil && !m.writesBetween {
		keepHashes(fp, corr)
	}
	return fp, nil
}

// keepHashTables switches keepHashes on. Tests turn it off to check a
// kept table's answers against a table built per outer row.
var keepHashTables = true

// keepHashes marks the hash-join steps of a correlated subquery's plan
// whose build table may serve every outer row (joinStep.keepHash, NP-44).
// The tables are kept in the statement's memo, beside the plan cached
// there (subMemo.plans), so they live exactly as long.
// The plan runs once per outer row, and each run used to hash its
// tables afresh: (SELECT count(*) FROM a JOIN b ON a.x = b.y
// WHERE a.id = outer.id) rebuilt b's whole table per outer row, though
// nothing about b depends on that row.
//
// A step's build reads its table (stored, or a virtual table's rows),
// its static conjuncts and its IN-list probes. Within one statement:
//
//   - a stored table reads the statement's snapshot (UPDATE and DELETE
//     evaluate every row's expressions before writing, D-29, as the
//     memo of uncorrelated subqueries already relies on);
//   - a virtual table here is one this plan keeps across runs anyway (a
//     derived table that reads the outer row is deferred and runs
//     through the full executor per row, see deferredRefs, so it never
//     reaches a plan cached here);
//   - static conjuncts are Preds against literals or parameters,
//     except the correlated templates attached here, which take a new
//     outer value each run (corr marks their steps);
//   - IN-list probes hold constants only (inShape).
//
// So a hash step is kept unless it carries a template or is a FROM
// function, whose rows a run produces from the outer row. Postgres
// keeps a hash join's table across rescans the same way, when the
// rescan changes no parameter of its inner side.
//
// The snapshot argument fails where a statement writes between runs
// (ON CONFLICT DO UPDATE, RETURNING): those memos are marked
// writesBetween, and buildSubFrom keeps nothing under them. A plan
// with no memo is rebuilt per run, so it has nothing to keep for.
func keepHashes(fp *fromPlan, corr []bool) {
	if !keepHashTables {
		return
	}
	for k := range fp.steps {
		step := &fp.steps[k]
		if len(step.hashEq) == 0 || step.st.fn != nil || (corr != nil && corr[k]) {
			continue
		}
		step.keepHash = true
	}
}

// decorrelateCollect is decorrelate plus template extraction at
// conjunct positions. Only nil/Pred/And are walked for collection:
// anything under OR or NOT is not individually required by the WHERE,
// so it must not narrow a scan, and plain decorrelate handles it.
func decorrelateCollect(e BoolExpr, sc *scope, env *exEnv, out *[]corrSpec) BoolExpr {
	switch n := e.(type) {
	case nil:
		return nil
	case *Pred:
		if spec, ok := corrTemplate(n, sc, env); ok {
			*out = append(*out, spec)
		}
		return decorrelate(n, sc)
	case *And:
		res := &And{Exprs: make([]BoolExpr, len(n.Exprs))}
		for i, sub := range n.Exprs {
			res.Exprs[i] = decorrelateCollect(sub, sc, env, out)
		}
		return res
	}
	return decorrelate(e, sc)
}

// corrTemplate recognizes the pushable correlated shape: a strict
// comparison between a column that resolves in the subquery's own
// scope and one that does not but does resolve somewhere up the
// enclosing chain. The template is oriented inner-side-first (flip
// mirrors the operator when the outer side was on the left), matching
// the parser's own literal-first normalization, so checkPred sees the
// same comparison the Cond's ExCmp evaluates.
func corrTemplate(n *Pred, sc *scope, env *exEnv) (corrSpec, bool) {
	switch n.Op {
	case OpEQ, OpLT, OpLE, OpGT, OpGE:
		// The operators planScan pushes; also exactly the strict set
		// bind's NULL short-circuit is sound for.
	default:
		return corrSpec{}, false
	}
	if n.RItem == nil || n.Item.Agg != AggNone || n.RItem.Agg != AggNone {
		return corrSpec{}, false
	}
	_, lErr := sc.resolve(n.Item.Col)
	_, rErr := sc.resolve(n.RItem.Col)
	// A side this scope claims but cannot resolve (ambiguous) is not an
	// outer reference: templating it would bind the enclosing query's
	// column of that name. Leave the predicate to the Cond, whose
	// lookupVal reports the ambiguity.
	if (lErr != nil && sc.claims(n.Item.Col)) || (rErr != nil && sc.claims(n.RItem.Col)) {
		return corrSpec{}, false
	}
	switch {
	case lErr == nil && rErr != nil && resolvesOutward(n.RItem.Col, env):
		return corrSpec{item: n.Item, op: n.Op, ref: n.RItem.Col}, true
	case rErr == nil && lErr != nil && resolvesOutward(n.Item.Col, env):
		return corrSpec{item: *n.RItem, op: flip(n.Op), ref: n.Item.Col}, true
	}
	return corrSpec{}, false
}

// resolvesOutward reports whether the reference resolves in some
// enclosing scope — the same climb lookupVal performs after inner
// resolution fails. Purely an existence check: bind re-resolves per
// invocation, so a chain that shifts between prepare and bind yields
// the value the Cond would see, never a stale one.
func resolvesOutward(c ColRef, env *exEnv) bool {
	for e := env; e != nil; e = e.outer {
		if e.sc == nil {
			continue
		}
		if _, err := e.sc.resolve(c); err == nil {
			return true
		}
	}
	return false
}

// bind installs the current outer row's values into the templates.
// empty=true short-circuits the whole invocation; ok=false tells the
// caller to fall back to untemplated preparation.
func (sp *subPrep) bind(env *exEnv) (empty, ok bool) {
	for i := range sp.tmpls {
		tm := &sp.tmpls[i]
		v, err := env.lookupVal(tm.ref)
		if err != nil {
			return false, false
		}
		if v == nil {
			// A strict comparison against NULL matches no row, and every
			// template sits on a step whose rows all combined rows need
			// (LEFT-joined steps never get templates), so the subquery
			// yields nothing. Returning before installing values also
			// keeps a nil from ever reaching plan construction.
			return true, true
		}
		if t := pushKindOf(v); t != tm.typ {
			// The value's Go type decides litFits and the pushed key
			// encoding, and plan.rebind assumes both are fixed. Column
			// values have fixed types, so this fires once on the first
			// bind and again only for untyped virtual-table sources —
			// dropping the cached plan makes rowPlan re-plan with the
			// new type instead of rebinding a wrongly encoded bound.
			tm.typ = t
			step := &sp.fp.steps[tm.step]
			step.tmplPlan, step.tmplPreds = nil, nil
		}
		tm.pred.Val = v
	}
	return false, true
}
