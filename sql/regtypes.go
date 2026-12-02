package sql

// regtypes.go: text input and output of the object-identifier types —
// regclass, regtype, regnamespace, regrole, regproc, regprocedure,
// regoper and regoperator (N-092; regclass since deep-look D-51).
//
// bytdb has no reg* value types. A reg* value is its oid, an int64, so
// it compares with oid columns directly (atttypid = 'integer'::regtype).
// The two conversions Postgres gives each type are:
//
//	input   'integer'::regtype       -> 23     regIn, at evaluation
//	output  23::regtype::text        -> integer regOut, chosen by the
//	        select 23::regtype       -> integer expression's shape
//
// Output cannot be chosen by the value: an int64 does not know it came
// from a regtype. So it keys off the expression instead. x::reg*::text
// (any text type) renders the name wherever it appears, and a top-level
// select item whose expression is a reg* cast or a to_reg* call is
// rewritten to that form by regOutputs. Everywhere else — a WHERE
// clause, a subquery, a view — the value stays the oid.
//
// Each type resolves names against the catalog rows bytdb lists, so a
// name resolves exactly when the catalog shows it:
//
//	regclass      pg_class      relOID / relName (syscat_more.go)
//	regtype       pg_type       plus SQL's type keywords (integer, ...)
//	regnamespace  pg_namespace
//	regrole       pg_roles      the one role, bytdb
//	regproc*      pg_proc       the built-in functions (N-093, builtins.go)
//	regoper*      pg_operator   the built-in operators, likewise
//
// so a function or operator bytdb does not have is reported missing
// with Postgres's own error, the answer Postgres gives for a function it
// does not have. The parsers follow Postgres's input functions (regproc.c):
// the dotted-name splitting of SplitIdentifierString, the type grammar's
// keywords, and parseNameAndArgTypes for name(argtype, ...).

import (
	"errors"
	"slices"
	"strconv"
	"strings"
	"sync"

	"github.com/rohanthewiz/bytdb"
	"github.com/rohanthewiz/serr"
)

// regTypes are the object-identifier types castVal resolves.
var regTypes = map[string]bool{
	"regclass": true, "regtype": true, "regnamespace": true, "regrole": true,
	"regproc": true, "regprocedure": true, "regoper": true, "regoperator": true,
}

// errRegMissing classifies an input that parsed but names nothing (a
// type, schema, role, function or operator), and errRegHard the input
// errors to_reg* still raises. Postgres 16 made the reg* input
// functions report most errors softly, so to_regtype('nope') and
// to_regnamespace('a.b') are NULL. Two kinds stay hard: the type
// grammar's syntax errors (to_regtype('int4 garbage') raises), and a
// dotted name with too many parts.
var (
	errRegMissing = errors.New("reg* name does not exist")
	errRegHard    = errors.New("reg* input error raised by to_reg*")
)

// regMissing is a not-found error in Postgres's wording.
func regMissing(msg string) error {
	return bytdb.KindErr(1, msg, []error{errRegMissing})
}

// regHard is an input error to_reg* raises rather than answering NULL.
func regHard(msg string, fields ...string) error {
	return bytdb.KindErr(1, msg, []error{errRegHard}, fields...)
}

// badTypeName is regtype's syntax error. Postgres reports the grammar's
// "syntax error at or near" token with the context invalid type name
// "s"; bytdb has no context field, so the message names the input.
func badTypeName(s string) error { return regHard(`invalid type name "` + s + `"`) }

// invalidNameSyntax is the error for a name list that does not split
// (a b, a., an unbalanced quote) or has the wrong number of parts.
func invalidNameSyntax() error { return serr.New("invalid name syntax") }

func noSuchSchema(name string) error { return regMissing(`schema "` + name + `" does not exist`) }

// --- catalog lookups ---

// regNames holds the name/oid pairs of the constant catalogs regtype,
// regnamespace and regrole resolve against. It is built once, from the
// same rows those catalogs list, so the two cannot drift apart.
type regNames struct {
	typOID   map[string]int64 // pg_type.typname -> oid
	typArray map[int64]int64  // element type oid -> its array type's oid
	typName  map[int64]string // oid -> typname
	typType  map[int64]string // oid -> typtype: "b" base, "p" pseudo-type (N-093)
	nspOID   map[string]int64 // pg_namespace.nspname -> oid
	nspName  map[int64]string
	roleOID  map[string]int64 // pg_roles.rolname -> oid
	roleName map[int64]string
}

// regCatalog reads pg_type, pg_namespace and pg_roles. Their rows
// functions ignore their *DB (the rows are constants), which is what
// makes building this once at first use correct; a catalog whose rows
// came to depend on the database could not be read here.
var regCatalog = sync.OnceValue(func() *regNames {
	n := &regNames{
		typOID: map[string]int64{}, typArray: map[int64]int64{}, typName: map[int64]string{},
		typType: map[int64]string{},
		nspOID:  map[string]int64{}, nspName: map[int64]string{},
		roleOID: map[string]int64{}, roleName: map[int64]string{},
	}
	rows, ix := staticCatalog("pg_catalog.pg_type", "oid", "typname", "typarray", "typtype")
	for _, r := range rows {
		oid, name := r[ix[0]].(int64), r[ix[1]].(string)
		n.typOID[name], n.typName[oid] = oid, name
		n.typType[oid], _ = r[ix[3]].(string)
		if arr, _ := r[ix[2]].(int64); arr != 0 {
			n.typArray[oid] = arr
		}
	}
	rows, ix = staticCatalog("pg_catalog.pg_namespace", "oid", "nspname")
	for _, r := range rows {
		oid, name := r[ix[0]].(int64), r[ix[1]].(string)
		n.nspOID[name], n.nspName[oid] = oid, name
	}
	rows, ix = staticCatalog("pg_catalog.pg_roles", "oid", "rolname")
	for _, r := range rows {
		oid, name := r[ix[0]].(int64), r[ix[1]].(string)
		n.roleOID[name], n.roleName[oid] = oid, name
	}
	return n
})

// staticCatalog returns a constant system catalog's rows and the
// positions of the named columns in them.
func staticCatalog(table string, cols ...string) ([][]any, []int) {
	def := sysTables[table]
	ix := make([]int, len(cols))
	for i, c := range cols {
		ix[i] = slices.IndexFunc(def.desc.Columns, func(col bytdb.Column) bool { return col.Name == c })
	}
	return def.rows(nil), ix
}

// --- input ---

// regIn is typ's text input: the oid s names. A string of digits is
// the oid itself, unchecked, and "-" is oid 0 (InvalidOid) for every
// type but the operator ones, where "-" is an operator's name. The
// digit form keeps castVal's earlier leniency (surrounding spaces and a
// sign are accepted; Postgres takes bare digits only).
func (d *DB) regIn(typ, s string) (int64, error) {
	if s == "-" && typ != "regoper" && typ != "regoperator" {
		return 0, nil
	}
	if n, err := strconv.ParseInt(strings.TrimSpace(s), 10, 64); err == nil {
		return n, nil
	}
	cat := regCatalog()
	switch typ {
	case "regclass":
		// Tables, sequences (nextval's 'name'::regclass argument),
		// views, indexes and system tables share the relation
		// namespace; "Quoted" names keep their case (deep-look D-51).
		if oid, ok := d.relOID(s); ok {
			return oid, nil
		}
		return 0, noSuchTable(s)
	case "regtype":
		return regTypeIn(s)
	case "regnamespace":
		names, ok := splitNameList(s)
		if !ok || len(names) != 1 {
			return 0, invalidNameSyntax()
		}
		if oid, ok := cat.nspOID[names[0]]; ok {
			return oid, nil
		}
		return 0, noSuchSchema(names[0])
	case "regrole":
		names, ok := splitNameList(s)
		if !ok || len(names) != 1 {
			return 0, invalidNameSyntax()
		}
		if oid, ok := cat.roleOID[names[0]]; ok {
			return oid, nil
		}
		return 0, regMissing(`role "` + names[0] + `" does not exist`)
	case "regproc", "regoper":
		names, ok := splitNameList(s)
		if !ok {
			return 0, invalidNameSyntax()
		}
		schema, name, err := qualifiedName(names)
		if err != nil {
			return 0, err
		}
		// The built-in functions and operators (N-093), all in
		// pg_catalog. Postgres's lookup skips a schema that holds no
		// match rather than raising, so 'public.now' and 'nope.now' are
		// missing; the messages quote the input as given. A name with
		// several overloads is ambiguous: 'abs'::regproc names none of
		// them, and to_regproc('abs') is NULL.
		if typ == "regproc" {
			var cands []*builtinProc
			if schema == "" || schema == "pg_catalog" {
				cands = builtins().procByName[name]
			}
			switch len(cands) {
			case 0:
				return 0, regMissing(`function "` + s + `" does not exist`)
			case 1:
				return cands[0].oid, nil
			}
			return 0, serr.New(`more than one function named "` + s + `"`)
		}
		var cands []*builtinOper
		if schema == "" || schema == "pg_catalog" {
			cands = builtins().operByName[name]
		}
		switch len(cands) {
		case 0:
			return 0, regMissing("operator does not exist: " + s)
		case 1:
			return cands[0].oid, nil
		}
		return 0, serr.New("more than one operator named " + s)
	case "regprocedure", "regoperator":
		names, args, err := nameAndArgTypes(s, typ == "regoperator")
		if err != nil {
			return 0, err
		}
		if typ == "regoperator" {
			// An operator takes exactly two argument types; NONE stands
			// in for a prefix operator's missing left side.
			switch {
			case len(args) == 1:
				return 0, serr.New("missing argument",
					"hint", "Use NONE to denote the missing argument of a unary operator.")
			case len(args) != 2:
				return 0, serr.New("too many arguments",
					"hint", "Provide two argument types for operator.")
			}
		}
		schema, name, err := qualifiedName(names)
		if err != nil {
			return 0, err
		}
		// An exact match on the name and the argument types: NONE (0)
		// for a prefix operator's left side.
		if schema == "" || schema == "pg_catalog" {
			ix := builtins()
			if typ == "regprocedure" {
				for _, p := range ix.procByName[name] {
					if slices.Equal(p.argtypes, args) {
						return p.oid, nil
					}
				}
			} else {
				for _, o := range ix.operByName[name] {
					if o.left == args[0] && o.right == args[1] {
						return o.oid, nil
					}
				}
			}
		}
		if typ == "regprocedure" {
			return 0, regMissing(`function "` + s + `" does not exist`)
		}
		return 0, regMissing("operator does not exist: " + s)
	}
	return 0, serr.New("unsupported cast", "type", typ)
}

// typeKeywords are SQL's type keywords that are not themselves pg_type
// names, mapped to the typname the grammar gives them. They apply only
// to an unquoted, unqualified word: '"integer"'::regtype and
// 'pg_catalog.integer'::regtype name no type, in Postgres as here. The
// multi-word keywords (double precision, character varying, bit
// varying, timestamp with time zone) and float(p) are read in
// regTypeIn.
var typeKeywords = map[string]string{
	"int": "int4", "integer": "int4", "smallint": "int2", "bigint": "int8",
	"real": "float4", "decimal": "numeric", "dec": "numeric", "boolean": "bool",
	"character": "bpchar", "char": "bpchar",
}

// intervalFields are the words interval's field restriction is spelled
// with (interval day to second): accepted and ignored, as a regtype
// carries no typmod.
var intervalFields = map[string]bool{
	"year": true, "month": true, "day": true, "hour": true, "minute": true,
	"second": true, "to": true,
}

// regTypeIn resolves a type name the way Postgres's parseTypeString
// reads one: [[db.]schema.]name, an optional typmod (n[, n...]) that is
// ignored, and [] array bounds. The grammar's keywords map onto pg_type
// names (typeKeywords); anything else is looked up as a pg_type name,
// in pg_catalog, the one schema that holds types. Grammar:
//
//	typename := name-part { "." name-part } [ "(" n { "," n } ")" ]
//	            [ (with | without) time zone ] { "[" [n] "]" }
//
// with the keyword forms "double precision", "character varying",
// "bit varying", "float(p)" and "interval <fields>" for an unquoted,
// unqualified first word.
func regTypeIn(s string) (int64, error) {
	toks, err := lex(s)
	if err != nil {
		return 0, badTypeName(s)
	}
	i := 0
	isOp := func(op string) bool { return toks[i].kind == tOp && toks[i].text == op }
	isWord := func(w string) bool { return toks[i].kind == tIdent && toks[i].text == w }

	// The dotted name. Postgres's empty-input error is soft (to_regtype('')
	// is NULL); its syntax errors are hard.
	if toks[0].kind == tEOF {
		return 0, serr.New(`invalid type name "` + s + `"`)
	}
	var parts []string
	for {
		if t := toks[i]; t.kind == tIdent || t.kind == tQIdent {
			parts = append(parts, t.text)
			i++
		} else {
			return 0, badTypeName(s)
		}
		if !isOp(".") {
			break
		}
		i++
	}
	schema, name, err := qualifiedName(parts)
	if err != nil {
		return 0, err
	}
	// spelled is the name as written (folded), for the not-found error.
	spelled := strings.Join(parts, ".")
	keyword := len(parts) == 1 && toks[0].kind == tIdent

	// The keyword spellings, before the typmod: double precision,
	// character [varying], bit varying, and the single-word aliases.
	isFloat := false
	if keyword {
		switch {
		case name == "double":
			if !isWord("precision") {
				return 0, badTypeName(s)
			}
			i++
			name, spelled = "float8", "double precision"
		case (name == "character" || name == "char") && isWord("varying"):
			i++
			name, spelled = "varchar", name+" varying"
		case name == "bit" && isWord("varying"):
			i++
			name, spelled = "varbit", "bit varying"
		case name == "float":
			isFloat = true
		case name == "interval":
			for toks[i].kind == tIdent && intervalFields[toks[i].text] {
				i++
			}
		default:
			if k, ok := typeKeywords[name]; ok {
				name = k
			}
		}
	}

	// The typmod: numbers in parentheses, read and dropped, except
	// float(p), whose precision picks real or double precision.
	var mods []int64
	if isOp("(") {
		i++
		for {
			if toks[i].kind != tNumber {
				return 0, badTypeName(s)
			}
			m, err := strconv.ParseInt(toks[i].text, 10, 64)
			if err != nil {
				return 0, badTypeName(s)
			}
			mods = append(mods, m)
			i++
			if !isOp(",") {
				break
			}
			i++
		}
		if !isOp(")") {
			return 0, badTypeName(s)
		}
		i++
	}
	if isFloat {
		// Postgres's rule for float(p): 1-24 bits is real, 25-53 is
		// double precision, and a bare float is double precision.
		name = "float8"
		if len(mods) > 0 {
			switch p := mods[0]; {
			case p < 1:
				return 0, regHard("precision for type float must be at least 1 bit")
			case p > 53:
				return 0, regHard("precision for type float must be less than 54 bits")
			case p <= 24:
				name = "float4"
			}
		}
	}
	// timestamp [(p)] with time zone is timestamptz; without time zone
	// (or neither) is timestamp. time's forms parse the same way, and
	// resolve to nothing: pg_type lists no time types.
	if keyword && (name == "timestamp" || name == "time") && (isWord("with") || isWord("without")) {
		with := isWord("with")
		i++
		if !isWord("time") {
			return 0, badTypeName(s)
		}
		i++
		if !isWord("zone") {
			return 0, badTypeName(s)
		}
		i++
		if with {
			spelled = name + " with time zone"
			name += "tz"
		}
	}

	// Array bounds: any number of [] or [n], all meaning the one array
	// type (Postgres does not distinguish dimensions in a type).
	array := false
	for isOp("[") {
		i++
		if toks[i].kind == tNumber {
			i++
		}
		if !isOp("]") {
			return 0, badTypeName(s)
		}
		i++
		array = true
	}
	if toks[i].kind != tEOF {
		return 0, badTypeName(s)
	}

	cat := regCatalog()
	if schema != "" {
		if _, ok := cat.nspOID[schema]; !ok {
			return 0, noSuchSchema(schema)
		}
	}
	if array {
		spelled += "[]"
	}
	oid, ok := int64(0), false
	if schema == "" || schema == "pg_catalog" {
		oid, ok = cat.typOID[name]
	}
	if ok && array {
		// Only the types pg_type lists an array type for (text, whose
		// array is text[]) have one.
		oid, ok = cat.typArray[oid]
	}
	if !ok {
		return 0, regMissing(`type "` + spelled + `" does not exist`)
	}
	return oid, nil
}

// qualifiedName splits a dotted name into schema and name as Postgres's
// DeconstructQualifiedName does: name, schema.name, or db.schema.name
// where db must be this database (current_database(), bytdb). Its two
// errors are hard ones, raised by to_reg* too.
func qualifiedName(parts []string) (schema, name string, err error) {
	switch len(parts) {
	case 1:
		return "", parts[0], nil
	case 2:
		return parts[0], parts[1], nil
	case 3:
		if parts[0] != sysDatabase {
			return "", "", regHard("cross-database references are not implemented: " + strings.Join(parts, "."))
		}
		return parts[1], parts[2], nil
	}
	return "", "", regHard("improper qualified name (too many dotted names): " + strings.Join(parts, "."))
}

// isNameSpace is Postgres's scanner_isspace: the whitespace a name list
// may have around its parts.
func isNameSpace(c byte) bool {
	switch c {
	case ' ', '\t', '\n', '\r', '\f', '\v':
		return true
	}
	return false
}

const nameSpaces = " \t\n\r\f\v"

// splitNameList splits a dotted name list the way Postgres's
// SplitIdentifierString does for regnamespace, regrole, regproc and
// regoper input. Each part is a "quoted" identifier (a doubled quote
// is one quote, the case is kept) or a run of characters other than
// whitespace and the dot, folded to lowercase; whitespace may surround
// the parts. Unquoted parts are not identifiers in the SQL sense, so
// operator names (+, ~~) and even now() split as one part each. ok is
// false for an empty input or part, an unterminated quote, or text
// after a part that is not a dot.
func splitNameList(s string) (parts []string, ok bool) {
	i := 0
	skip := func() {
		for i < len(s) && isNameSpace(s[i]) {
			i++
		}
	}
	skip()
	for {
		// Each part must have something in it. At the start this
		// refuses "" (Postgres splits it to no parts, which every reg*
		// input refuses); after a dot it refuses "a." and "a. ".
		if i == len(s) {
			return nil, false
		}
		if s[i] == '"' {
			var b strings.Builder
			i++
			for {
				j := strings.IndexByte(s[i:], '"')
				if j < 0 {
					return nil, false
				}
				b.WriteString(s[i : i+j])
				i += j + 1
				if i < len(s) && s[i] == '"' {
					b.WriteByte('"')
					i++
					continue
				}
				break
			}
			parts = append(parts, b.String())
		} else {
			start := i
			for i < len(s) && s[i] != '.' && !isNameSpace(s[i]) {
				i++
			}
			if i == start {
				return nil, false
			}
			parts = append(parts, strings.ToLower(s[start:i]))
		}
		skip()
		if i == len(s) {
			return parts, true
		}
		if s[i] != '.' {
			return nil, false
		}
		i++
		skip()
	}
}

// nameAndArgTypes reads regprocedure and regoperator input,
// name(argtype, ...), as Postgres's parseNameAndArgTypes does. The
// first unquoted "(" ends the name, which splits as a name list; the
// text must end with ")" (trailing whitespace aside); the arguments
// split at commas outside quotes, parentheses and brackets (so
// numeric(10,2) is one), and each resolves as regtype input. allowNone
// admits NONE as an argument, oid 0: the missing side of a prefix
// operator.
func nameAndArgTypes(s string, allowNone bool) (names []string, args []int64, err error) {
	open, inQ := -1, false
	for i := 0; i < len(s) && open < 0; i++ {
		switch {
		case s[i] == '"':
			inQ = !inQ
		case s[i] == '(' && !inQ:
			open = i
		}
	}
	if open < 0 {
		return nil, nil, serr.New("expected a left parenthesis")
	}
	names, ok := splitNameList(s[:open])
	if !ok {
		return nil, nil, invalidNameSyntax()
	}
	rest := strings.TrimRight(s[open+1:], nameSpaces)
	if !strings.HasSuffix(rest, ")") {
		return nil, nil, serr.New("expected a right parenthesis")
	}
	rest = rest[:len(rest)-1]

	hadComma := false
	for {
		rest = strings.TrimLeft(rest, nameSpaces)
		if rest == "" {
			if hadComma {
				return nil, nil, serr.New("expected a type name")
			}
			return names, args, nil
		}
		// One type name: up to a comma at depth 0 outside quotes.
		end, depth, inQ := len(rest), 0, false
	scan:
		for j := 0; j < len(rest); j++ {
			switch c := rest[j]; {
			case c == '"':
				inQ = !inQ
			case inQ:
			case c == ',' && depth == 0:
				end = j
				break scan
			case c == '(' || c == '[':
				depth++
			case c == ')' || c == ']':
				depth--
			}
		}
		if inQ || depth != 0 {
			return nil, nil, serr.New("improper type name")
		}
		typ := strings.TrimRight(rest[:end], nameSpaces)
		hadComma = end < len(rest)
		if hadComma {
			rest = rest[end+1:]
		} else {
			rest = ""
		}
		if allowNone && strings.EqualFold(typ, "none") {
			args = append(args, 0)
			continue
		}
		oid, err := regTypeIn(typ)
		if err != nil {
			return nil, nil, err
		}
		args = append(args, oid)
	}
}

// --- output ---

// regOut is typ's text output for oid: the object's name, or the oid's
// number when it names nothing. Oid 0 prints as "-" (as an operator
// type's 0 prints as "0", "-" being an operator name). A function or
// operator prints as Postgres's regprocout and regoperout print it:
// the bare name when it alone has that name, else qualified
// (pg_catalog.abs, pg_catalog.+), so that the text reads back as the
// same object; regprocedure and regoperator add the argument types
// (abs(integer), -(NONE,integer)).
func (d *DB) regOut(typ string, oid int64) string {
	if oid == 0 {
		if typ == "regoper" || typ == "regoperator" {
			return "0"
		}
		return "-"
	}
	cat := regCatalog()
	switch typ {
	case "regclass":
		return d.relName(oid)
	case "regtype":
		// format_type's names (integer, character varying, text[]) for
		// the types it knows; typname for any pg_type row it does not.
		if s, ok := formatType(oid, nil).(string); ok && s != "???" {
			return s
		}
		if n, ok := cat.typName[oid]; ok {
			return quoteIdent(n)
		}
	case "regnamespace":
		if n, ok := cat.nspName[oid]; ok {
			return quoteIdent(n)
		}
	case "regrole":
		if n, ok := cat.roleName[oid]; ok {
			return quoteIdent(n)
		}
	case "regproc", "regprocedure":
		ix := builtins()
		p, ok := ix.proc[oid]
		if !ok {
			break
		}
		if typ == "regprocedure" {
			// format_procedure: the name, visible so unqualified, and
			// the argument types without typmods, comma-separated.
			args := make([]string, len(p.argtypes))
			for i, a := range p.argtypes {
				args[i], _ = formatType(a, nil).(string)
			}
			return quoteIdent(p.name) + "(" + strings.Join(args, ",") + ")"
		}
		if len(ix.procByName[p.name]) == 1 {
			return quoteIdent(p.name)
		}
		return "pg_catalog." + quoteIdent(p.name)
	case "regoper", "regoperator":
		ix := builtins()
		o, ok := ix.oper[oid]
		if !ok {
			break
		}
		if typ == "regoperator" {
			left := "NONE"
			if o.left != 0 {
				left, _ = formatType(o.left, nil).(string)
			}
			right, _ := formatType(o.right, nil).(string)
			return o.name + "(" + left + "," + right + ")"
		}
		if len(ix.operByName[o.name]) == 1 {
			return o.name
		}
		return "pg_catalog." + o.name
	}
	return strconv.FormatInt(oid, 10)
}

// toRegFuncs maps each to_reg* function to the type whose input it
// applies.
var toRegFuncs = map[string]string{
	"to_regclass": "regclass", "to_regtype": "regtype", "to_regnamespace": "regnamespace",
	"to_regrole": "regrole", "to_regproc": "regproc", "to_regprocedure": "regprocedure",
	"to_regoper": "regoper", "to_regoperator": "regoperator",
}

// toRegFunc is to_regclass and its siblings: the type's text input,
// NULL where the cast would raise for a name that is missing or does
// not split, and the cast's error for the hard cases (errRegHard).
func toRegFunc(typ string) *scalarFunc {
	return &scalarFunc{min: 1, max: 1, ret: bytdb.TInt, envEval: func(env *exEnv, a []any) (any, error) {
		s, ok := a[0].(string)
		if !ok {
			return nil, nil
		}
		oid, err := env.d.regIn(typ, s)
		switch {
		case err == nil:
			return oid, nil
		case errors.Is(err, errRegHard):
			return nil, err
		}
		return nil, nil
	}}
}

// regOutType is the reg* type whose output e's value takes: the type of
// a reg* cast or a to_reg* call, or "".
func regOutType(e Expr) string {
	switch x := e.(type) {
	case *ExCast:
		if regTypes[x.Type] {
			return x.Type
		}
	case *ExFunc:
		return toRegFuncs[x.Name]
	}
	return ""
}

// regOutputs makes a top-level select item of a reg* type render as
// its output does (relation, type, schema or role name): the item
// becomes (x::regtype)::text under its original column name. Only the
// statement's own select list is rewritten — inside a subquery, a view
// or a WHERE clause the value stays an oid, so comparisons with oid
// columns keep working (bytdb has no reg* value type to carry both).
// The parsed tree is shared through the parse cache, so the rewrite
// copies.
func regOutputs(s *Select) *Select {
	if len(s.Union) > 0 {
		return s // arms must agree on types; leave set operations alone
	}
	var items []SelectItem
	for i, it := range s.Items {
		if regOutType(it.Ex) == "" {
			continue
		}
		if items == nil {
			items = slices.Clone(s.Items)
		}
		if items[i].As == "" {
			items[i].As = exprName(it.Ex)
		}
		items[i].Ex = &ExCast{E: it.Ex, Type: "text", From: bytdb.TInt}
	}
	if items == nil {
		return s
	}
	cp := *s
	cp.Items = items
	return &cp
}
