package sql

// builtins.go: bytdb's built-in functions, operators and casts as
// Postgres catalogues them, in pg_proc, pg_operator and pg_cast (N-093),
// and function-style casts.
//
// Where the rows come from:
//
//	PostgreSQL 17 catalogs ──► TestGenerateBuiltins ──► builtins_gen.go
//	(every function,            probes each row         builtinProcs
//	 operator and cast whose    against bytdb; keeps    builtinOpers
//	 types bytdb's pg_type      the ones it accepts     builtinCasts
//	 lists)                     with the same result
//	                            type
//
// The rows are Postgres's own: oids, argument and result types,
// volatility, strictness, descriptions, and the text psql shows
// (pg_get_function_arguments and friends). A row is kept only when bytdb
// accepts it: its call (or operator expression, or cast) types in bytdb
// and yields the declared result type, compared as bytdb's types
// compare (int2, int4 and int8 are all bigint here; see
// builtinTypeClass). So the catalog lists exactly what a statement can
// call, under Postgres's signature for it, and TestBuiltinCatalog
// re-probes every row on each test run, so a change that stops bytdb
// accepting one fails there. Rows that probe as accepted but fail on
// real values were reviewed by hand when generating and are excluded
// in the generator (builtinExclusions), each with its reason.
//
// The catalog is consulted by:
//
//   - pg_proc, pg_operator, pg_cast, pg_description (syscat_psql.go,
//     syscat_more.go): psql's \df \da \do \dC and their S forms;
//   - pg_get_function_arguments / _identity_arguments / _result /
//     pg_get_functiondef (catfuncs.go): Postgres's strings for each
//     function, kept from Postgres, and its CREATE text, rendered here
//     from the row (functionDef) the way ruleutils.c renders it;
//   - regproc, regprocedure, regoper and regoperator input and output
//     (regtypes.go): \sf now runs 'now'::regproc, then
//     pg_get_functiondef.
//
// What is not catalogued: functions whose argument or result types
// bytdb's pg_type does not list (json, time, the range types ...), the
// functions behind operators (int4pl and the like: Postgres can call
// them by name, bytdb cannot, so oprcode refers to a function pg_proc
// does not list), and bytdb's syntax-only forms that Postgres has no
// pg_proc row for either (coalesce, greatest, nullif, ...).

import (
	"cmp"
	"slices"
	"strconv"
	"strings"
	"sync"
)

// builtinProc is one pg_proc row. Field names follow pg_proc's columns.
type builtinProc struct {
	oid          int64
	name         string // proname
	kind         string // prokind: f function, a aggregate, w window
	lang         int64  // prolang: 12 internal, 14 sql
	cost, rows   float64
	variadic     int64 // provariadic: the variadic element type, or 0
	support      int64 // prosupport: the planner support function's oid
	supportName  string
	secdef       bool
	leakproof    bool
	strict       bool
	retset       bool
	volatile     string // provolatile: i, s, v
	parallel     string // proparallel: s, r, u
	nargs        int64
	nargdefaults int64
	rettype      int64
	argtypes     []int64  // proargtypes: the input arguments
	allargtypes  []int64  // proallargtypes: set only with OUT arguments
	argmodes     []string // proargmodes: i, o, b, v, t; set with allargtypes
	argnames     []string // proargnames; "" for an unnamed argument
	src          string   // prosrc: the C symbol, or a SQL function's text
	// sqlBody is the deparsed SQL-standard body (RETURN ... or BEGIN
	// ATOMIC ... END) of a function that has one (prosqlbody), as
	// pg_get_functiondef prints it; "" for the rest, whose body is
	// AS $function$src$function$.
	sqlBody string
	// args, identArgs and result are pg_get_function_arguments,
	// pg_get_function_identity_arguments and pg_get_function_result
	// as Postgres returns them; they deparse argument defaults, which
	// bytdb cannot.
	args, identArgs, result string
	descr                   string // obj_description(oid, 'pg_proc'); "" for none
}

// builtinOper is one pg_operator row.
type builtinOper struct {
	oid                 int64
	name                string // oprname
	kind                string // oprkind: b infix, l prefix
	canMerge, canHash   bool
	left, right, result int64 // oprleft (0 for prefix), oprright, oprresult
	com, negate         int64 // commutator and negator operators, or 0
	code, rest, join    int64 // implementing function and estimators
	descr               string
}

// builtinCast is one pg_cast row.
type builtinCast struct {
	oid, source, target int64
	fn                  int64  // castfunc, or 0
	context             string // castcontext: e explicit, a assignment, i implicit
	method              string // castmethod: f function, b binary, i inout
}

// builtinLangs are pg_language's rows: the languages Postgres has
// built in, which its built-in functions are written in. plpgsql, an
// extension every Postgres database installs, is left out: bytdb runs
// no procedural language.
var builtinLangs = []struct {
	oid       int64
	name      string
	trusted   bool
	validator int64
	descr     string // pg_description's, which \dLS shows
}{
	{12, "internal", false, 2246, "built-in functions"},
	{13, "c", false, 2247, "dynamically-loaded C functions"},
	{14, "sql", true, 2248, "SQL-language functions"},
}

// langName is a pg_language oid's name.
func langName(oid int64) string {
	for _, l := range builtinLangs {
		if l.oid == oid {
			return l.name
		}
	}
	return strconv.FormatInt(oid, 10)
}

// builtinIndex finds catalog rows by oid and by name.
type builtinIndex struct {
	proc       map[int64]*builtinProc
	procByName map[string][]*builtinProc
	oper       map[int64]*builtinOper
	operByName map[string][]*builtinOper
	// descr is pg_description's rows: (objoid, classoid) -> text, for
	// the functions, operators, languages and access methods.
	descr map[[2]int64]string
}

// builtins indexes the generated tables at first use.
var builtins = sync.OnceValue(func() *builtinIndex {
	ix := &builtinIndex{
		proc: map[int64]*builtinProc{}, procByName: map[string][]*builtinProc{},
		oper: map[int64]*builtinOper{}, operByName: map[string][]*builtinOper{},
		descr: map[[2]int64]string{},
	}
	for i := range builtinProcs {
		p := &builtinProcs[i]
		ix.proc[p.oid] = p
		ix.procByName[p.name] = append(ix.procByName[p.name], p)
		if p.descr != "" {
			ix.descr[[2]int64{p.oid, oidPgProcRel}] = p.descr
		}
	}
	for i := range builtinOpers {
		o := &builtinOpers[i]
		ix.oper[o.oid] = o
		ix.operByName[o.name] = append(ix.operByName[o.name], o)
		if o.descr != "" {
			ix.descr[[2]int64{o.oid, oidPgOperatorRel}] = o.descr
		}
	}
	for _, l := range builtinLangs {
		ix.descr[[2]int64{l.oid, oidPgLanguageRel}] = l.descr
	}
	// pg_am's two rows, with Postgres 17's text for the same oids, which
	// psql's \dA+ shows as their Description (N-110).
	ix.descr[[2]int64{amHeap, oidPgAmRel}] = "heap table access method"
	ix.descr[[2]int64{amBtree, oidPgAmRel}] = "b-tree index access method"
	return ix
})

// builtinDescription is obj_description's answer for objoid in the
// catalog whose oid is classoid (0 for any, the one-argument form):
// the description Postgres gives a built-in function, operator,
// language or access method, or nil.
func builtinDescription(objoid, classoid int64) any {
	ix := builtins()
	for _, cls := range []int64{oidPgProcRel, oidPgOperatorRel, oidPgLanguageRel, oidPgAmRel} {
		if classoid != 0 && classoid != cls {
			continue
		}
		if d, ok := ix.descr[[2]int64{objoid, cls}]; ok {
			return d
		}
	}
	return nil
}

// descriptionRows are pg_description's rows: the built-in functions',
// operators' and languages' descriptions, by objoid then classoid.
func descriptionRows() [][]any {
	ix := builtins()
	rows := make([][]any, 0, len(ix.descr))
	for k, d := range ix.descr {
		rows = append(rows, []any{k[0], k[1], int64(0), d})
	}
	slices.SortFunc(rows, func(a, b []any) int {
		if c := cmp.Compare(a[0].(int64), b[0].(int64)); c != 0 {
			return c
		}
		return cmp.Compare(a[1].(int64), b[1].(int64))
	})
	return rows
}

// functionDef is pg_get_functiondef's text for p, as Postgres's
// ruleutils.c prints it:
//
//	CREATE OR REPLACE FUNCTION pg_catalog.now()
//	 RETURNS timestamp with time zone
//	 LANGUAGE internal
//	 STABLE PARALLEL SAFE STRICT
//	AS $function$now$function$
//
// The options line lists, in order, WINDOW, the volatility (VOLATILE
// is the default and is left out), the parallel mode (likewise UNSAFE),
// STRICT, SECURITY DEFINER, LEAKPROOF, a cost other than the language's
// default (1 for internal and C, 100 otherwise), a row estimate other
// than 1000 for a set-returning function, and the support function.
// The generator checks this rendering against Postgres's for every
// catalogued function.
func functionDef(p *builtinProc) string {
	var b strings.Builder
	b.WriteString(functionDefHead(p))
	b.WriteString(functionDefBody(p))
	return b.String()
}

// functionDefHead is functionDef up to the body.
func functionDefHead(p *builtinProc) string {
	var b strings.Builder
	b.WriteString("CREATE OR REPLACE FUNCTION pg_catalog." + quoteIdent(p.name) + "(" + p.args + ")\n")
	b.WriteString(" RETURNS " + p.result + "\n")
	b.WriteString(" LANGUAGE " + quoteIdent(langName(p.lang)) + "\n")
	var opts strings.Builder
	if p.kind == "w" {
		opts.WriteString(" WINDOW")
	}
	switch p.volatile {
	case "i":
		opts.WriteString(" IMMUTABLE")
	case "s":
		opts.WriteString(" STABLE")
	}
	switch p.parallel {
	case "s":
		opts.WriteString(" PARALLEL SAFE")
	case "r":
		opts.WriteString(" PARALLEL RESTRICTED")
	}
	if p.strict {
		opts.WriteString(" STRICT")
	}
	if p.secdef {
		opts.WriteString(" SECURITY DEFINER")
	}
	if p.leakproof {
		opts.WriteString(" LEAKPROOF")
	}
	defCost := 100.0
	if p.lang == 12 || p.lang == 13 {
		defCost = 1
	}
	if p.cost != defCost {
		opts.WriteString(" COST " + strconv.FormatFloat(p.cost, 'g', -1, 64))
	}
	if p.rows > 0 && p.rows != 1000 {
		opts.WriteString(" ROWS " + strconv.FormatFloat(p.rows, 'g', -1, 64))
	}
	if p.supportName != "" {
		opts.WriteString(" SUPPORT " + quoteIdent(p.supportName))
	}
	if opts.Len() > 0 {
		b.WriteString(opts.String() + "\n")
	}
	return b.String()
}

// functionDefBody is functionDef's body: the SQL-standard body, or the
// source between dollar quotes whose tag ($function$, then
// $functionx$ ...) does not occur in it.
func functionDefBody(p *builtinProc) string {
	if p.sqlBody != "" {
		return p.sqlBody
	}
	tag := "$function"
	for strings.Contains(p.src, tag+"$") {
		tag += "x"
	}
	tag += "$"
	return "AS " + tag + p.src + tag + "\n"
}

// funcStyleCast reports whether a call to name with nargs arguments is
// a function-style cast, and the type it casts to. Postgres reads a
// one-argument call whose name is a type name, when no function
// matches, as a cast to that type (func_get_detail's coercion case):
// int8(x), date(ts), text(true), "numeric"(5). The name must be a
// pg_type name, so SQL's keyword spellings (integer, double precision)
// do not count, as in Postgres, where they are not function names at
// all. Pseudo-types (anyelement, record, ...) name no value to cast
// to. An array type's internal name (_text) casts to its array.
//
// bytdb applies this only when no function of that name exists at all.
// Postgres's rule is narrower: a function of that name taking another
// argument type still loses to the cast. bytdb has no such names (none
// of its functions is named after a type), so the two agree.
//
// The cast functions pg_cast names (int8(integer), date(timestamp with
// time zone), ...) are catalogued because of this: each is callable,
// as this cast.
func funcStyleCast(name string, nargs int) (string, bool) {
	if nargs != 1 {
		return "", false
	}
	cat := regCatalog()
	oid, ok := cat.typOID[name]
	if !ok || cat.typType[oid] != "b" {
		return "", false
	}
	for elem, arr := range cat.typArray {
		if arr == oid {
			return cat.typName[elem] + "[]", true
		}
	}
	return name, true
}
