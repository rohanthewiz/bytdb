package sql

// builtins_gen_test.go: generating builtins_gen.go from Postgres 17's
// catalogs, and the probes that decide which rows bytdb accepts (N-093;
// see builtins.go for the design). TestBuiltinCatalog re-runs the
// probes over the generated rows on every test run; TestGenerateBuiltins
// rewrites the file and runs only when asked:
//
//	BYTDB_GEN_BUILTINS=bytdb-pg17 go test ./sql -run TestGenerateBuiltins -v
//
// where the value names a running Docker container with Postgres 17
// (the difftest reference, postgres:17), whose psql the generator runs
// through `docker exec`. Rerun it when bytdb gains a function, an
// operator or a cast, or a type in pg_type: rows bytdb newly accepts
// are picked up, and none is ever written by hand.

import (
	"encoding/json"
	"errors"
	"fmt"
	"go/format"
	"os"
	osexec "os/exec"
	"regexp"
	"slices"
	"sort"
	"strings"
	"testing"

	"github.com/rohanthewiz/bytdb"
)

// The pseudo-type oids catalogued functions are declared with.
const (
	oidAny                = 2276
	oidAnyElement         = 2283
	oidAnyArray           = 2277
	oidAnyNonArray        = 2776
	oidAnyCompatible      = 5077
	oidAnyCompatibleArray = 5078
	oidRecord             = 2249
	oidVoid               = 2278
)

func isPolyElem(oid int64) bool {
	return oid == oidAny || oid == oidAnyElement || oid == oidAnyNonArray || oid == oidAnyCompatible
}

func isPolyArray(oid int64) bool { return oid == oidAnyArray || oid == oidAnyCompatibleArray }

// polyElem is the type a probe binds a signature's polymorphic element
// positions to. bytdb's one array type is text[], so a signature with
// an array position binds its elements as text (array_append(text[],
// text)); one without binds them as bigint, so that "any" and
// anynonarray are tried with something other than text (format('%s',
// 1), 1 || 'a').
func polyElem(types ...int64) string {
	for _, t := range types {
		if isPolyArray(t) {
			return "text"
		}
	}
	return "int8"
}

// typeSpelling is how a probe writes pg_type oid t in a cast, with
// polymorphic types bound as polyElem chose.
func typeSpelling(t int64, elem string) string {
	switch {
	case isPolyElem(t):
		return elem
	case isPolyArray(t), t == 1009:
		return "text[]"
	}
	return regCatalog().typName[t]
}

// builtinTypeClass is the bytdb type a value of pg_type oid t has: its
// cast type's, so int2, int4, int8 and oid are all bigint, and text,
// varchar and name all text. "" for a pseudo-type.
func builtinTypeClass(t int64) bytdb.ColType {
	if t == 1009 {
		return bytdb.TTextArray
	}
	cat := regCatalog()
	if n, ok := cat.typName[t]; ok && cat.typType[t] == "b" {
		return castColType(n)
	}
	return ""
}

// isRegType reports whether t is one of the reg* types.
func isRegType(t int64) bool {
	n, ok := regCatalog().typName[t]
	return ok && regTypes[n]
}

// builtinProbe is the statement that shows whether bytdb accepts a
// catalog row, and the result type it must describe.
type builtinProbe struct {
	sqls []string // spellings to try; the row is accepted if one is
	// want is the result type, "" to accept any. A reg* result also
	// accepts text: a top-level reg* value prints as its name
	// (regOutputs), so it describes as text.
	want    bytdb.ColType
	wantReg bool
	// nulls and samples are the typed NULLs in sqls and sample values
	// to put in their place: the generator runs the accepted spelling
	// with real values, so failures on them can be reviewed.
	nulls, samples string
}

// sample is the accepted spelling q with sample values.
func (pr builtinProbe) sample(q string) string {
	return strings.Replace(q, pr.nulls, pr.samples, 1)
}

// resultWant is the result type a probe expects for pg_type oid t.
func resultWant(t int64, elem string) bytdb.ColType {
	switch {
	case isPolyElem(t):
		return castColType(elem)
	case isPolyArray(t):
		return bytdb.TTextArray
	case t == oidRecord || t == oidVoid:
		return ""
	}
	return builtinTypeClass(t)
}

// sampleValues are values of each spelled type for the review run.
var sampleValues = map[string]string{
	"bool": "t", "bytea": `\x01`, "name": "a", "text": "a", "varchar": "a",
	"int2": "1", "int4": "1", "int8": "1", "oid": "1", "float4": "1.5", "float8": "1.5",
	"text[]": "{a,b}", "date": "2020-01-02", "timestamp": "2020-01-02 03:04:05",
	"timestamptz": "2020-01-02 03:04:05+00", "uuid": "00000000-0000-0000-0000-000000000001",
	"jsonb": `{"a":1}`, "numeric": "1.5", "interval": "1 day", "money": "1",
	"bit": "1", "varbit": "101", "regclass": "pg_class", "regtype": "int4",
	"regproc": "now", "regprocedure": "now()", "regoper": "||/",
	"regoperator": "+(integer,integer)", "regnamespace": "public", "regrole": "bytdb",
}

func sampleLit(spell string) string {
	return "'" + strings.ReplaceAll(sampleValues[spell], "'", "''") + "'::" + spell
}

var simpleIdent = regexp.MustCompile(`^[a-z_][a-z0-9_]*$`)

// procProbe calls p with a typed NULL per argument: select
// left(null::text, null::int4). A VARIADIC parameter gets one element.
// An aggregate with no arguments is name(*), and a window function
// runs over (). The name is tried as written and, failing that, quoted
// ("numeric"(...)), as a keyword-named function must be called in
// Postgres.
func procProbe(p *builtinProc) builtinProbe {
	elem := polyElem(append(slices.Clone(p.argtypes), p.rettype)...)
	var nulls, samples []string
	for i, a := range p.argtypes {
		if p.variadic != 0 && i == len(p.argtypes)-1 {
			a = p.variadic
		}
		spell := typeSpelling(a, elem)
		nulls = append(nulls, "null::"+spell)
		samples = append(samples, sampleLit(spell))
	}
	call := func(name string, args []string) string {
		s := name + "(" + strings.Join(args, ", ") + ")"
		if p.kind == "a" && len(args) == 0 {
			s = name + "(*)"
		}
		if p.kind == "w" {
			s += " over ()"
		}
		return "select " + s
	}
	var sqls []string
	if simpleIdent.MatchString(p.name) {
		sqls = append(sqls, call(p.name, nulls))
	}
	sqls = append(sqls, call(`"`+p.name+`"`, nulls))
	return builtinProbe{sqls: sqls, want: resultWant(p.rettype, elem),
		wantReg: isRegType(p.rettype), nulls: strings.Join(nulls, ", "), samples: strings.Join(samples, ", ")}
}

// operProbe applies o to typed NULLs: select null::int4 + null::int4,
// or select - null::int4 for a prefix operator.
func operProbe(o *builtinOper) builtinProbe {
	elem := polyElem(o.left, o.right, o.result)
	r := typeSpelling(o.right, elem)
	nulls, samples := o.name+" null::"+r, o.name+" "+sampleLit(r)
	if o.kind == "b" {
		l := typeSpelling(o.left, elem)
		nulls = "null::" + l + " " + nulls
		samples = sampleLit(l) + " " + samples
	}
	return builtinProbe{sqls: []string{"select " + nulls}, want: resultWant(o.result, elem),
		wantReg: isRegType(o.result), nulls: nulls, samples: samples}
}

// castProbe casts a typed NULL: select null::int4::int8.
func castProbe(c *builtinCast) builtinProbe {
	s, t := typeSpelling(c.source, ""), typeSpelling(c.target, "")
	return builtinProbe{sqls: []string{"select null::" + s + "::" + t},
		want: builtinTypeClass(c.target), wantReg: isRegType(c.target),
		nulls: "null::" + s, samples: sampleLit(s)}
}

// run reports whether bytdb accepts the probe: one of its spellings
// prepares and describes one column of the wanted type. It returns the
// spelling that did, or every spelling's failure.
func (pr builtinProbe) run(d *DB) (string, error) {
	var fails []string
	for _, q := range pr.sqls {
		st, err := d.Prepare(q)
		if err != nil {
			fails = append(fails, fmt.Sprintf("%s: %v", q, err))
			continue
		}
		info, err := st.Describe()
		if err != nil {
			fails = append(fails, fmt.Sprintf("%s: %v", q, err))
			continue
		}
		if len(info.Types) != 1 {
			fails = append(fails, fmt.Sprintf("%s: %d columns", q, len(info.Types)))
			continue
		}
		got := info.Types[0]
		if pr.want != "" && got != pr.want && !(pr.wantReg && got == bytdb.TString) {
			fails = append(fails, fmt.Sprintf("%s: result %s, want %s", q, got, pr.want))
			continue
		}
		return q, nil
	}
	return "", errors.New(strings.Join(fails, " | "))
}

// TestBuiltinCatalog holds the generated catalog to its promise: bytdb
// accepts every row it lists, and every type a row names is in pg_type.
func TestBuiltinCatalog(t *testing.T) {
	d := openDB(t)
	cat := regCatalog()
	known := func(what string, oids ...int64) {
		t.Helper()
		for _, o := range oids {
			if _, ok := cat.typName[o]; !ok && o != 0 {
				t.Errorf("%s: type %d is not in pg_type", what, o)
			}
		}
	}
	for i := range builtinProcs {
		p := &builtinProcs[i]
		if _, err := procProbe(p).run(d); err != nil {
			t.Errorf("pg_proc %d %s(%s): %v", p.oid, p.name, p.identArgs, err)
		}
		known(p.name, append(append([]int64{p.rettype}, p.argtypes...), p.allargtypes...)...)
	}
	for i := range builtinOpers {
		o := &builtinOpers[i]
		if _, err := operProbe(o).run(d); err != nil {
			t.Errorf("pg_operator %d %s: %v", o.oid, o.name, err)
		}
		known(o.name, o.left, o.right, o.result)
	}
	for i := range builtinCasts {
		c := &builtinCasts[i]
		if _, err := castProbe(c).run(d); err != nil {
			t.Errorf("pg_cast %d: %v", c.oid, err)
		}
		known("cast", c.source, c.target)
	}
	if len(builtinProcs) < 200 || len(builtinOpers) < 100 || len(builtinCasts) < 30 {
		t.Errorf("catalog shrank: %d functions, %d operators, %d casts",
			len(builtinProcs), len(builtinOpers), len(builtinCasts))
	}
}

// --- the generator ---

const envGenBuiltins = "BYTDB_GEN_BUILTINS"

// builtinExclusions are rows bytdb's probe accepts that are left out
// anyway, keyed "proc:oid", "oper:oid" or "cast:oid", with the reason.
// They were found by the generator's review run (sample values), and
// each is a call that types but does the wrong thing.
var builtinExclusions = map[string]string{
	// @> and <@ are jsonb containment in bytdb: text[] @> text[] types
	// (the operands are text underneath) and then fails parsing them as
	// JSON. bytdb has no array containment.
	"oper:2751": "text[] @> text[] runs jsonb containment",
	"oper:2752": "text[] <@ text[] runs jsonb containment",
	// bytdb has no composite values for record's operators to compare
	// (null::record is an unsupported cast). Its (a, b) = (c, d)
	// expands element by element, which in Postgres is a row
	// comparison too (RowCompareExpr), not these operators.
	"oper:2988": "no record values",
	"oper:2989": "no record values",
	"oper:2990": "no record values",
	"oper:2991": "no record values",
	"oper:2992": "no record values",
	"oper:2993": "no record values",
}

// pgJSON runs query in the container's psql and decodes its rows, one
// JSON object each (row_to_json), into T.
func pgJSON[T any](t *testing.T, container, query string) []T {
	t.Helper()
	cmd := osexec.Command("docker", "exec", "-i", container,
		"psql", "-U", "postgres", "-X", "-q", "-At", "-v", "ON_ERROR_STOP=1")
	cmd.Stdin = strings.NewReader("select row_to_json(x) from (" + query + ") x;\n")
	cmd.Stderr = os.Stderr
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("psql: %v", err)
	}
	var rows []T
	for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		if line == "" {
			continue
		}
		var r T
		if err := json.Unmarshal([]byte(line), &r); err != nil {
			t.Fatalf("decode %q: %v", line, err)
		}
		rows = append(rows, r)
	}
	return rows
}

type pgProcRow struct {
	Oid, Prolang, Provariadic, Prosupport int64
	Proname, Prokind                      string
	Supportname                           *string
	Procost, Prorows                      float64
	Prosecdef, Proleakproof, Proisstrict  bool
	Proretset                             bool
	Provolatile, Proparallel              string
	Pronargs, Pronargdefaults, Prorettype int64
	Proargtypes, Proallargtypes           []int64
	Proargmodes, Proargnames              []string
	Prosrc                                string
	Args, Identargs, Result               string
	Def, Descr                            *string
}

type pgOperRow struct {
	Oid                          int64
	Oprname, Oprkind             string
	Oprcanmerge, Oprcanhash      bool
	Oprleft, Oprright, Oprresult int64
	Oprcom, Oprnegate            int64
	Oprcode, Oprrest, Oprjoin    int64
	Descr                        *string
}

type pgCastRow struct {
	Oid, Castsource, Casttarget, Castfunc int64
	Castcontext, Castmethod               string
}

func deref(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

func TestGenerateBuiltins(t *testing.T) {
	container := os.Getenv(envGenBuiltins)
	if container == "" {
		t.Skipf("%s not set; not regenerating builtins_gen.go", envGenBuiltins)
	}
	d := openDB(t)

	// The types a catalogued row may name: bytdb's pg_type, less citext
	// (an extension type, outside pg_catalog in Postgres).
	cat := regCatalog()
	var all, base []string
	for oid := range cat.typName {
		if oid == bytdb.CITextOID {
			continue
		}
		all = append(all, fmt.Sprint(oid))
		if cat.typType[oid] == "b" {
			base = append(base, fmt.Sprint(oid))
		}
	}
	sort.Strings(all)
	sort.Strings(base)
	allTypes := "'{" + strings.Join(all, ",") + "}'::oid[]"
	baseTypes := "'{" + strings.Join(base, ",") + "}'::oid[]"

	procRows := pgJSON[pgProcRow](t, container, `
select p.oid::int8 as oid, p.proname, p.prokind, p.prolang::int8 as prolang, p.procost, p.prorows,
       p.provariadic::int8 as provariadic, p.prosupport::oid::int8 as prosupport,
       case when p.prosupport <> 0 then p.prosupport::text end as supportname,
       p.prosecdef, p.proleakproof, p.proisstrict, p.proretset,
       p.provolatile, p.proparallel, p.pronargs, p.pronargdefaults, p.prorettype::int8 as prorettype,
       array_to_json(p.proargtypes::oid[]::int8[]) as proargtypes,
       array_to_json(p.proallargtypes::int8[]) as proallargtypes,
       array_to_json(p.proargmodes) as proargmodes,
       array_to_json(p.proargnames) as proargnames,
       p.prosrc,
       pg_get_function_arguments(p.oid) as args,
       pg_get_function_identity_arguments(p.oid) as identargs,
       pg_get_function_result(p.oid) as result,
       case when p.prokind <> 'a' then pg_get_functiondef(p.oid) end as def,
       obj_description(p.oid, 'pg_proc') as descr
from pg_proc p
where p.pronamespace = 'pg_catalog'::regnamespace and p.prokind in ('f', 'a', 'w')
  and p.prorettype = any(`+allTypes+`)
  and p.proargtypes::oid[] <@ `+allTypes+`
  and (p.proallargtypes is null or p.proallargtypes <@ `+allTypes+`)
order by p.oid`)
	operRows := pgJSON[pgOperRow](t, container, `
select o.oid::int8 as oid, o.oprname, o.oprkind, o.oprcanmerge, o.oprcanhash,
       o.oprleft::int8 as oprleft, o.oprright::int8 as oprright, o.oprresult::int8 as oprresult,
       o.oprcom::int8 as oprcom, o.oprnegate::int8 as oprnegate,
       o.oprcode::oid::int8 as oprcode, o.oprrest::oid::int8 as oprrest, o.oprjoin::oid::int8 as oprjoin,
       obj_description(o.oid, 'pg_operator') as descr
from pg_operator o
where o.oprnamespace = 'pg_catalog'::regnamespace
  and o.oprleft = any(array_append(`+allTypes+`, 0::oid))
  and o.oprright = any(`+allTypes+`) and o.oprresult = any(`+allTypes+`)
order by o.oid`)
	castRows := pgJSON[pgCastRow](t, container, `
select c.oid::int8 as oid, c.castsource::int8 as castsource, c.casttarget::int8 as casttarget,
       c.castfunc::int8 as castfunc, c.castcontext, c.castmethod
from pg_cast c
where c.castsource = any(`+baseTypes+`) and c.casttarget = any(`+baseTypes+`)
order by c.oid`)
	t.Logf("candidates: %d functions, %d operators, %d casts", len(procRows), len(operRows), len(castRows))

	// review runs a kept row's sample statement and logs a failure:
	// a call that types but fails on real values may be a domain error
	// (set_bit past the end) or a row bytdb only appears to support.
	review := func(what string, pr builtinProbe, q string) {
		if _, err := d.Exec(pr.sample(q)); err != nil {
			t.Logf("REVIEW %s: %s: %v", what, pr.sample(q), err)
		}
	}

	var procs []builtinProc
	for _, r := range procRows {
		p := builtinProc{
			oid: r.Oid, name: r.Proname, kind: r.Prokind, lang: r.Prolang,
			cost: r.Procost, rows: r.Prorows, variadic: r.Provariadic,
			support: r.Prosupport, supportName: deref(r.Supportname),
			secdef: r.Prosecdef, leakproof: r.Proleakproof, strict: r.Proisstrict,
			retset: r.Proretset, volatile: r.Provolatile, parallel: r.Proparallel,
			nargs: r.Pronargs, nargdefaults: r.Pronargdefaults, rettype: r.Prorettype,
			argtypes: r.Proargtypes, allargtypes: r.Proallargtypes,
			argmodes: r.Proargmodes, argnames: r.Proargnames, src: r.Prosrc,
			args: r.Args, identArgs: r.Identargs, result: r.Result, descr: deref(r.Descr),
		}
		what := fmt.Sprintf("proc:%d %s(%s)", p.oid, p.name, p.identArgs)
		if why, ok := builtinExclusions[fmt.Sprintf("proc:%d", p.oid)]; ok {
			t.Logf("excluded %s: %s", what, why)
			continue
		}
		pr := procProbe(&p)
		q, err := pr.run(d)
		if err != nil {
			t.Logf("dropped %s: %v", what, err)
			continue
		}
		// The definition: Postgres's text must be the head functionDef
		// renders followed by a body, which is the dollar-quoted source
		// or else a SQL-standard body kept as is.
		if r.Def != nil {
			head := functionDefHead(&p)
			if !strings.HasPrefix(*r.Def, head) {
				t.Fatalf("%s: functionDef head\n%s\ndoes not start Postgres's\n%s", what, head, *r.Def)
			}
			if body := (*r.Def)[len(head):]; body != functionDefBody(&p) {
				p.sqlBody = body
			}
			if functionDef(&p) != *r.Def {
				t.Fatalf("%s: functionDef\n%s\nPostgres\n%s", what, functionDef(&p), *r.Def)
			}
		}
		review(what, pr, q)
		procs = append(procs, p)
	}

	var opers []builtinOper
	for _, r := range operRows {
		o := builtinOper{
			oid: r.Oid, name: r.Oprname, kind: r.Oprkind, canMerge: r.Oprcanmerge,
			canHash: r.Oprcanhash, left: r.Oprleft, right: r.Oprright, result: r.Oprresult,
			com: r.Oprcom, negate: r.Oprnegate, code: r.Oprcode, rest: r.Oprrest,
			join: r.Oprjoin, descr: deref(r.Descr),
		}
		what := fmt.Sprintf("oper:%d %s(%s,%s)", o.oid, o.name, typeName(o.left), typeName(o.right))
		if why, ok := builtinExclusions[fmt.Sprintf("oper:%d", o.oid)]; ok {
			t.Logf("excluded %s: %s", what, why)
			continue
		}
		pr := operProbe(&o)
		q, err := pr.run(d)
		if err != nil {
			t.Logf("dropped %s: %v", what, err)
			continue
		}
		review(what, pr, q)
		opers = append(opers, o)
	}

	var casts []builtinCast
	for _, r := range castRows {
		c := builtinCast{oid: r.Oid, source: r.Castsource, target: r.Casttarget,
			fn: r.Castfunc, context: r.Castcontext, method: r.Castmethod}
		what := fmt.Sprintf("cast:%d %s -> %s", c.oid, typeName(c.source), typeName(c.target))
		if why, ok := builtinExclusions[fmt.Sprintf("cast:%d", c.oid)]; ok {
			t.Logf("excluded %s: %s", what, why)
			continue
		}
		pr := castProbe(&c)
		q, err := pr.run(d)
		if err != nil {
			t.Logf("dropped %s: %v", what, err)
			continue
		}
		review(what, pr, q)
		casts = append(casts, c)
	}
	t.Logf("kept: %d functions, %d operators, %d casts", len(procs), len(opers), len(casts))

	src, err := format.Source([]byte(renderBuiltins(procs, opers, casts)))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile("builtins_gen.go", src, 0o644); err != nil {
		t.Fatal(err)
	}
}

// typeName is a pg_type oid's typname for the generator's log lines.
func typeName(oid int64) string {
	if oid == 0 {
		return "NONE"
	}
	return regCatalog().typName[oid]
}

// renderBuiltins is builtins_gen.go: one keyed literal per row, zero
// fields left out.
func renderBuiltins(procs []builtinProc, opers []builtinOper, casts []builtinCast) string {
	var b strings.Builder
	b.WriteString("// Code generated by TestGenerateBuiltins (builtins_gen_test.go) from PostgreSQL 17's catalogs. DO NOT EDIT.\n\n")
	b.WriteString("package sql\n\n")
	b.WriteString("// builtinProcs are pg_proc's rows: the built-in functions bytdb accepts\n// under Postgres's signatures (see builtins.go).\n")
	b.WriteString("var builtinProcs = []builtinProc{\n")
	for _, p := range procs {
		b.WriteString("\t{" + fields(
			"oid", p.oid, "name", p.name, "kind", p.kind, "lang", p.lang,
			"cost", p.cost, "rows", p.rows, "variadic", p.variadic,
			"support", p.support, "supportName", p.supportName,
			"secdef", p.secdef, "leakproof", p.leakproof, "strict", p.strict,
			"retset", p.retset, "volatile", p.volatile, "parallel", p.parallel,
			"nargs", p.nargs, "nargdefaults", p.nargdefaults, "rettype", p.rettype,
			"argtypes", p.argtypes, "allargtypes", p.allargtypes,
			"argmodes", p.argmodes, "argnames", p.argnames, "src", p.src,
			"sqlBody", p.sqlBody, "args", p.args, "identArgs", p.identArgs,
			"result", p.result, "descr", p.descr) + "},\n")
	}
	b.WriteString("}\n\n")
	b.WriteString("// builtinOpers are pg_operator's rows.\n")
	b.WriteString("var builtinOpers = []builtinOper{\n")
	for _, o := range opers {
		b.WriteString("\t{" + fields(
			"oid", o.oid, "name", o.name, "kind", o.kind, "canMerge", o.canMerge,
			"canHash", o.canHash, "left", o.left, "right", o.right, "result", o.result,
			"com", o.com, "negate", o.negate, "code", o.code, "rest", o.rest,
			"join", o.join, "descr", o.descr) + "},\n")
	}
	b.WriteString("}\n\n")
	b.WriteString("// builtinCasts are pg_cast's rows.\n")
	b.WriteString("var builtinCasts = []builtinCast{\n")
	for _, c := range casts {
		b.WriteString("\t{" + fields(
			"oid", c.oid, "source", c.source, "target", c.target, "fn", c.fn,
			"context", c.context, "method", c.method) + "},\n")
	}
	b.WriteString("}\n")
	return b.String()
}

// fields renders name/value pairs as a keyed literal's fields, leaving
// out zero values.
func fields(kv ...any) string {
	var parts []string
	for i := 0; i < len(kv); i += 2 {
		name, v := kv[i].(string), kv[i+1]
		var s string
		switch x := v.(type) {
		case int64:
			if x == 0 {
				continue
			}
			s = fmt.Sprint(x)
		case float64:
			if x == 0 {
				continue
			}
			s = fmt.Sprint(x)
		case bool:
			if !x {
				continue
			}
			s = "true"
		case string:
			if x == "" {
				continue
			}
			s = fmt.Sprintf("%q", x)
		case []int64:
			if len(x) == 0 {
				continue
			}
			s = fmt.Sprintf("%#v", x)
		case []string:
			if len(x) == 0 {
				continue
			}
			s = fmt.Sprintf("%#v", x)
		default:
			panic(fmt.Sprintf("field %s: %T", name, v))
		}
		parts = append(parts, name+": "+s)
	}
	return strings.Join(parts, ", ")
}
