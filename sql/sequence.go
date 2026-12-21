package sql

import (
	"math"
	"slices"
	"strconv"
	"strings"

	"github.com/rohanthewiz/bytdb"
	"github.com/rohanthewiz/serr"
)

// sequence.go: standalone sequences — CREATE/DROP/ALTER SEQUENCE and
// the nextval/setval functions over the engine's sequence objects.
// Option defaulting follows Postgres: the declared AS type bounds the
// value range, an ascending sequence defaults to [1, typemax] starting
// at 1, a descending one to [typemin, -1] starting at -1. nextval and
// setval are session-recorded, so lastval() and currval('name') read
// them back exactly like identity draws.

// seqTypeBounds is the value range of a sequence's declared type.
func seqTypeBounds(asType string) (int64, int64) {
	switch asType {
	case "smallint":
		return math.MinInt16, math.MaxInt16
	case "integer":
		return math.MinInt32, math.MaxInt32
	}
	return math.MinInt64, math.MaxInt64
}

// checkSeqTypeRange enforces that declared bounds fit the declared
// type, with Postgres' wording.
func checkSeqTypeRange(d *bytdb.SeqDesc) error {
	tmin, tmax := seqTypeBounds(d.Type)
	if d.Min < tmin {
		return serr.New("MINVALUE (" + fmtI(d.Min) + ") is out of range for sequence data type " + seqTypeName(d.Type))
	}
	if d.Max > tmax {
		return serr.New("MAXVALUE (" + fmtI(d.Max) + ") is out of range for sequence data type " + seqTypeName(d.Type))
	}
	return nil
}

func seqTypeName(t string) string {
	if t == "" {
		return "bigint"
	}
	return t
}

// buildSeqDesc resolves a CREATE SEQUENCE's options into a full
// descriptor, applying the Postgres defaults.
func buildSeqDesc(s *CreateSequence) (*bytdb.SeqDesc, error) {
	d := &bytdb.SeqDesc{Name: s.Name, Type: s.Opts.AsType, Increment: 1, Cache: 1}
	if s.Opts.Increment != nil {
		d.Increment = *s.Opts.Increment
	}
	tmin, tmax := seqTypeBounds(d.Type)
	if d.Increment >= 0 { // ==0 errors in the engine's validation
		d.Min, d.Max = 1, tmax
	} else {
		d.Min, d.Max = tmin, -1
	}
	if s.Opts.Min != nil {
		d.Min = *s.Opts.Min
	}
	if s.Opts.Max != nil {
		d.Max = *s.Opts.Max
	}
	switch {
	case s.Opts.Start != nil:
		d.Start = *s.Opts.Start
	case d.Increment >= 0:
		d.Start = d.Min
	default:
		d.Start = d.Max
	}
	if s.Opts.Cache != nil {
		d.Cache = *s.Opts.Cache
	}
	if s.Opts.Cycle != nil {
		d.Cycle = *s.Opts.Cycle
	}
	if err := checkSeqTypeRange(d); err != nil {
		return nil, err
	}
	return d, nil
}

// applySeqOptions maps an ALTER SEQUENCE's options onto the stored
// descriptor. Explicit NO MINVALUE / NO MAXVALUE reset the bound to
// its default for the (possibly just-changed) increment direction and
// type; RESTART repositions the sequence the way its creation did.
func applySeqOptions(d *bytdb.SeqDesc, o SeqOptions) error {
	if o.AsType != "" {
		d.Type = o.AsType
	}
	if o.Increment != nil {
		d.Increment = *o.Increment
	}
	tmin, tmax := seqTypeBounds(d.Type)
	if o.Min != nil {
		d.Min = *o.Min
	} else if o.NoMin {
		if d.Increment >= 0 {
			d.Min = 1
		} else {
			d.Min = tmin
		}
	}
	if o.Max != nil {
		d.Max = *o.Max
	} else if o.NoMax {
		if d.Increment >= 0 {
			d.Max = tmax
		} else {
			d.Max = -1
		}
	}
	if o.Start != nil {
		d.Start = *o.Start
	}
	if o.Cache != nil {
		d.Cache = *o.Cache
	}
	if o.Cycle != nil {
		d.Cycle = *o.Cycle
	}
	if err := checkSeqTypeRange(d); err != nil {
		return err
	}
	if o.Restart {
		v := d.Start
		if o.RestartWith != nil {
			v = *o.RestartWith
		}
		if v < d.Min {
			return serr.New("RESTART value (" + fmtI(v) + ") cannot be less than MINVALUE (" + fmtI(d.Min) + ")")
		}
		if v > d.Max {
			return serr.New("RESTART value (" + fmtI(v) + ") cannot be greater than MAXVALUE (" + fmtI(d.Max) + ")")
		}
		d.Last, d.Called = v, false
	}
	return nil
}

func (d *DB) execCreateSequence(s *CreateSequence) (*Result, error) {
	// Any relation of any kind holding the name makes this a no-op —
	// see relationExists for why the check is not sequence-only.
	if s.IfNotExists && d.relationExists(s.Name) {
		return &Result{Notice: `relation "` + s.Name + `" already exists, skipping`}, nil
	}
	desc, err := buildSeqDesc(s)
	if err != nil {
		return nil, err
	}
	if err := d.e.CreateSequence(desc); err != nil {
		return nil, err
	}
	return &Result{}, nil
}

func (d *DB) execDropSequence(s *DropSequence) (*Result, error) {
	existed, err := d.e.DropSequence(s.Name)
	if err != nil {
		return nil, err
	}
	if !existed {
		if s.IfExists {
			return &Result{Notice: `sequence "` + s.Name + `" does not exist, skipping`}, nil
		}
		return nil, serr.New(`sequence "` + s.Name + `" does not exist`)
	}
	return &Result{}, nil
}

func (d *DB) execAlterSequence(s *AlterSequence) (*Result, error) {
	// Match Postgres' error class for a missing sequence (the engine
	// would say "relation" — psql scripts test for "sequence").
	if d.e.Sequence(s.Name) == nil {
		return nil, serr.New(`sequence "` + s.Name + `" does not exist`)
	}
	err := d.e.AlterSequence(s.Name, func(sd *bytdb.SeqDesc) error {
		return applySeqOptions(sd, s.Opts)
	})
	if err != nil {
		return nil, err
	}
	return &Result{}, nil
}

// seqByArg resolves nextval/setval's first argument: a sequence name,
// or an oid (int64) from a 'name'::regclass cast, which is how psql
// and drivers commonly spell it.
func seqByArg(env *exEnv, v any) (string, error) {
	switch a := v.(type) {
	case string:
		// public. is the one schema; pg_dump qualifies every name with it
		// (SELECT pg_catalog.setval('public.s', 42, true)).
		return strings.TrimPrefix(a, "public."), nil
	case int64:
		for _, sd := range env.d.e.Sequences() {
			if int64(sd.ID) == a {
				return sd.Name, nil
			}
		}
		return "", serr.New("no sequence with the given oid", "oid", fmtI(a))
	}
	return "", serr.New("a sequence name is required")
}

// selectWritesSequences reports whether any expression of the SELECT
// (subqueries and UNION arms included) calls nextval or setval — such
// a query must run in a writable transaction even though it is a
// SELECT, since drawing a value writes the sequence record.
func selectWritesSequences(s *Select) bool {
	return selectCalls(s, func(name string) bool { return name == "nextval" || name == "setval" })
}

// selectCallsFunc reports whether the SELECT calls the named function
// anywhere selectWritesSequences looks (used to name the function in a
// read-only refusal).
func selectCallsFunc(s *Select, fn string) bool {
	return selectCalls(s, func(name string) bool { return name == fn })
}

// selectCalls walks every expression of the SELECT — CTEs, items,
// ORDER BY, GROUP BY, WHERE, HAVING, ON, FROM function arguments,
// subqueries and UNION arms — and reports whether any function call
// satisfies match.
func selectCalls(s *Select, match func(string) bool) bool {
	if s == nil {
		return false
	}
	// CTEs run as part of this statement — and derived tables (FROM
	// (SELECT ...) alias) lower to synthetic CTEs at parse — so a
	// nextval inside either must make the whole statement writable too.
	for _, c := range s.With {
		if selectCalls(c.Sel, match) {
			return true
		}
	}
	for _, it := range s.Items {
		if exprCalls(it.Ex, match) {
			return true
		}
	}
	for _, o := range s.OrderBy {
		if exprCalls(o.Ex, match) {
			return true
		}
	}
	for _, g := range s.GroupBy {
		if exprCalls(g.Ex, match) {
			return true
		}
	}
	if boolCalls(s.Where, match) || boolCalls(s.Having, match) {
		return true
	}
	for _, f := range s.From {
		if boolCalls(f.On, match) {
			return true
		}
		for _, a := range f.FuncArgs {
			if exprCalls(a, match) {
				return true
			}
		}
	}
	for _, u := range s.Union {
		if selectCalls(u.Sel, match) {
			return true
		}
	}
	// The calls moved here from its subqueries (N-105) run in its scan.
	for _, a := range s.OuterAggs {
		if exprCalls(a, match) {
			return true
		}
	}
	return false
}

func exprCalls(e Expr, match func(string) bool) bool {
	found := false
	walkExpr(e, func(sub Expr) bool {
		switch n := sub.(type) {
		case *ExFunc:
			if match(n.Name) {
				found = true
			}
		case *ExSub:
			if selectCalls(n.Sel, match) {
				found = true
			}
		}
		return !found
	})
	return found
}

func boolCalls(b BoolExpr, match func(string) bool) bool {
	switch n := b.(type) {
	case *Pred:
		return exprCalls(n.Item.Ex, match) ||
			(n.RItem != nil && exprCalls(n.RItem.Ex, match))
	case *Cond:
		return exprCalls(n.Ex, match)
	case *Not:
		return boolCalls(n.Expr, match)
	case *And:
		return slices.ContainsFunc(n.Exprs, func(x BoolExpr) bool { return boolCalls(x, match) })
	case *Or:
		return slices.ContainsFunc(n.Exprs, func(x BoolExpr) bool { return boolCalls(x, match) })
	}
	return false
}

// fmtI renders an int64 for sequence error messages.
func fmtI(v int64) string {
	return strconv.FormatInt(v, 10)
}
