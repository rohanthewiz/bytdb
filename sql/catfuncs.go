package sql

// catfuncs.go: the catalog functions psql 17's remaining meta-commands
// call (N-091), beside the catalogs they read (syscat_psql.go):
//
//   - the *_is_visible family for the object kinds those catalogs list
//     (operators, operator classes and families, collations,
//     conversions, extended statistics, text search objects). They
//     answer true, as pg_table_is_visible does: bytdb has one schema on
//     the search path, so nothing a catalog lists is ever shadowed;
//   - getdatabaseencoding and pg_char_to_encoding (\dO), with
//     Postgres's encoding numbering, which pg_encoding_to_char shares;
//   - the pg_get_function_* renderers \df and \sf call, over the
//     built-in functions pg_proc lists (N-093, builtins.go);
//   - pg_options_to_table, the set-returning function the foreign-data
//     listings (\des+ \dew+ \det+ \deu+) run over their option arrays.
//
// The functions are strict, as in Postgres: a NULL argument gives NULL
// (and pg_options_to_table no rows).

import (
	"strings"

	"github.com/rohanthewiz/bytdb"
	"github.com/rohanthewiz/serr"
)

// pgEncodings is Postgres's encoding numbering (enum pg_enc in
// pg_wchar.h): pgEncodings[i] is encoding i's canonical name, as
// pg_encoding_to_char(i) returns it. Checked against Postgres 17,
// which has 42 (0..41).
var pgEncodings = []string{
	"SQL_ASCII", "EUC_JP", "EUC_CN", "EUC_KR", "EUC_TW", "EUC_JIS_2004",
	"UTF8", "MULE_INTERNAL", "LATIN1", "LATIN2", "LATIN3", "LATIN4",
	"LATIN5", "LATIN6", "LATIN7", "LATIN8", "LATIN9", "LATIN10",
	"WIN1256", "WIN1258", "WIN866", "WIN874", "KOI8R", "WIN1251",
	"WIN1252", "ISO_8859_5", "ISO_8859_6", "ISO_8859_7", "ISO_8859_8",
	"WIN1250", "WIN1253", "WIN1254", "WIN1255", "WIN1257", "KOI8U",
	"SJIS", "BIG5", "GBK", "UHC", "GB18030", "JOHAB", "SHIFT_JIS_2004",
}

// pgUTF8 is UTF8's encoding number: the database's (pg_database.encoding)
// and the only encoding bytdb speaks.
const pgUTF8 = int64(6)

// encodingAliases are the names pg_char_to_encoding accepts besides
// the canonical ones, cleaned as cleanEncodingName cleans them, from
// Postgres's pg_encname_tbl (encnames.c): the ISO 8859 spellings of the
// LATINn sets, the Windows code-page spellings, and a few historical
// names. The canonical names themselves are matched through
// pgEncodings.
var encodingAliases = map[string]string{
	"abc": "WIN1258", "alt": "WIN866", "koi8": "KOI8R", "mskanji": "SJIS",
	"shiftjis": "SJIS", "tcvn": "WIN1258", "tcvn5712": "WIN1258",
	"unicode": "UTF8", "vscii": "WIN1258", "win": "WIN1251",
	"iso88591": "LATIN1", "iso88592": "LATIN2", "iso88593": "LATIN3",
	"iso88594": "LATIN4", "iso88599": "LATIN5", "iso885910": "LATIN6",
	"iso885913": "LATIN7", "iso885914": "LATIN8", "iso885915": "LATIN9",
	"iso885916": "LATIN10", "win932": "SJIS", "win936": "GBK",
	"win949": "UHC", "win950": "BIG5",
	"windows1250": "WIN1250", "windows1251": "WIN1251", "windows1252": "WIN1252",
	"windows1253": "WIN1253", "windows1254": "WIN1254", "windows1255": "WIN1255",
	"windows1256": "WIN1256", "windows1257": "WIN1257", "windows1258": "WIN1258",
	"windows866": "WIN866", "windows874": "WIN874", "windows932": "SJIS",
	"windows936": "GBK", "windows949": "UHC", "windows950": "BIG5",
}

// cleanEncodingName is Postgres's clean_encoding_name: lowercase, with
// everything but letters and digits dropped, so 'UTF-8', 'utf8' and
// 'Utf_8' are one name.
func cleanEncodingName(s string) string {
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		switch c := s[i]; {
		case c >= 'a' && c <= 'z', c >= '0' && c <= '9':
			b.WriteByte(c)
		case c >= 'A' && c <= 'Z':
			b.WriteByte(c + 'a' - 'A')
		}
	}
	return b.String()
}

// encodingNumber is pg_char_to_encoding: the encoding a name (or alias)
// denotes, or -1 for one Postgres does not know.
func encodingNumber(name string) int64 {
	key := cleanEncodingName(name)
	if canon, ok := encodingAliases[key]; ok {
		key = cleanEncodingName(canon)
	}
	for i, n := range pgEncodings {
		if cleanEncodingName(n) == key {
			return int64(i)
		}
	}
	return -1
}

// encodingName is pg_encoding_to_char: an encoding number's canonical
// name, or the empty string for a number that names none (Postgres's
// answer too).
func encodingName(n int64) string {
	if n < 0 || n >= int64(len(pgEncodings)) {
		return ""
	}
	return pgEncodings[n]
}

// compositeSRFs are the set-returning functions whose rows have several
// named columns. bytdb's set functions yield one value per row, so a
// FROM item calling one expands into one internal call per column,
// "name~column", stepped in lock-step as ROWS FROM steps its calls
// (fromFuncCalls). Each internal call walks the same input in the same
// order, so the columns of a row always come from the same element.
var compositeSRFs = map[string][]string{
	"pg_options_to_table": {"option_name", "option_value"},
	"pg_partition_tree":   {"relid", "parentrelid", "isleaf", "level"},
	// One column, listed for its name: in FROM it is relid, whatever the
	// function is called.
	"pg_partition_ancestors": {"relid"},
}

// partitionTreeCol types pg_partition_ancestors(regclass) and one column
// of pg_partition_tree(regclass), the function psql's \dP+ reads each
// relation's size through (N-110). The argument is a relation's oid, or a
// name an untyped literal resolves as regclass, as Postgres's one regclass
// overload takes it. bytdb has no partitioned tables, and Postgres returns
// no rows for a relation that is not one (or names nothing), so the
// functions yield no rows whatever the argument; the column types are
// Postgres's, with regclass carried as bigint like bytdb's other reg*
// values.
func partitionTreeCol(ret bytdb.ColType) *scalarFunc {
	return &scalarFunc{min: 1, max: 1,
		typ: func(f *funcCall) (bytdb.ColType, error) {
			if len(f.types) != 1 {
				return "", noFunc(funcDisplayName(f.name), f.types)
			}
			switch f.types[0] {
			case bytdb.TInt, "", tyNull:
			case tyUnknown:
				f.castArg(0, "regclass")
			default:
				return "", noFunc(funcDisplayName(f.name), f.types)
			}
			return ret, nil
		},
		set: func([]any) (srfIter, error) { return sliceIter(nil), nil }}
}

// optionsTyp types pg_options_to_table's one argument: a text[] of
// "name=value" strings (reloptions, srvoptions, ...). Its one overload
// takes text[], so an untyped literal resolves to that.
func optionsTyp(f *funcCall) (bytdb.ColType, error) {
	if len(f.types) != 1 {
		return "", noFunc(funcDisplayName(f.name), f.types)
	}
	switch f.types[0] {
	case bytdb.TTextArray, "", tyNull:
	case tyUnknown:
		f.castArg(0, "text[]")
	default:
		return "", noFunc(funcDisplayName(f.name), f.types)
	}
	return bytdb.TString, nil
}

// optionsColumn opens one column of pg_options_to_table: each element
// splits at its first '='; option_name is the part before it and
// option_value the part after, NULL when there is no '='.
func optionsColumn(value bool) func(a []any) (srfIter, error) {
	return func(a []any) (srfIter, error) {
		s, ok := a[0].(string)
		if !ok {
			return nil, serr.New("pg_options_to_table expects a text array")
		}
		elems, err := bytdb.ParseTextArray(s)
		if err != nil {
			return nil, err
		}
		out := make([]any, len(elems))
		for i, e := range elems {
			opt, _ := e.(string) // a NULL element yields NULL in both columns
			name, val, hasEq := strings.Cut(opt, "=")
			switch {
			case e == nil:
				out[i] = nil
			case !value:
				out[i] = name
			case hasEq:
				out[i] = val
			default:
				out[i] = nil
			}
		}
		return sliceIter(out), nil
	}
}

// registerCatalogFuncs adds the N-091 catalog functions to the library.
func registerCatalogFuncs(lib map[string]*scalarFunc) {
	visible := &scalarFunc{min: 1, max: 1, ret: bytdb.TBool, typ: argKinds(bytdb.TBool, "bigint"),
		eval: func([]any) (any, error) { return true, nil }}
	for _, name := range []string{
		"pg_operator_is_visible", "pg_opclass_is_visible", "pg_opfamily_is_visible",
		"pg_collation_is_visible", "pg_conversion_is_visible",
		"pg_statistics_obj_is_visible",
		"pg_ts_parser_is_visible", "pg_ts_dict_is_visible",
		"pg_ts_template_is_visible", "pg_ts_config_is_visible",
	} {
		lib[name] = visible
	}

	lib["getdatabaseencoding"] = &scalarFunc{min: 0, max: 0, ret: bytdb.TString,
		eval: func([]any) (any, error) { return encodingName(pgUTF8), nil }}
	lib["pg_char_to_encoding"] = &scalarFunc{min: 1, max: 1, ret: bytdb.TInt, typ: argKinds(bytdb.TInt, ""),
		eval: func(a []any) (any, error) { return encodingNumber(textOf(a[0])), nil }}

	// The function renderers read pg_proc's rows (N-093): the strings
	// Postgres gives for the argument list, the identity arguments and
	// the result, and the CREATE text rendered from the row. An oid
	// that names no function is NULL, as in Postgres.
	procString := func(field func(*builtinProc) string) *scalarFunc {
		return &scalarFunc{min: 1, max: 1, ret: bytdb.TString, typ: argKinds(bytdb.TString, "bigint"),
			eval: func(a []any) (any, error) {
				oid, _ := a[0].(int64)
				p, ok := builtins().proc[oid]
				if !ok {
					return nil, nil
				}
				return field(p), nil
			}}
	}
	lib["pg_get_function_arguments"] = procString(func(p *builtinProc) string { return p.args })
	lib["pg_get_function_identity_arguments"] = procString(func(p *builtinProc) string { return p.identArgs })
	lib["pg_get_function_result"] = procString(func(p *builtinProc) string { return p.result })
	lib["pg_get_functiondef"] = &scalarFunc{min: 1, max: 1, ret: bytdb.TString, typ: argKinds(bytdb.TString, "bigint"),
		eval: func(a []any) (any, error) {
			oid, _ := a[0].(int64)
			p, ok := builtins().proc[oid]
			if !ok {
				return nil, nil
			}
			if p.kind == "a" {
				// Postgres has no CREATE text for an aggregate here
				// (wrong_object_type, 42809); \sf count says the same.
				return nil, serr.New(`"` + p.name + `" is an aggregate function`)
			}
			return functionDef(p), nil
		}}

	// obj_description(oid [, catalog]): the built-in functions',
	// operators' and languages' descriptions (N-093); COMMENT ON is
	// accepted and ignored, so nothing else has one. In the registry,
	// not evalFunc's switch, so its arguments are typed: a placeholder
	// oid describes and binds as bigint (it arrived as text, and found
	// nothing, when the call was untyped).
	lib["obj_description"] = &scalarFunc{min: 1, max: 2, ret: bytdb.TString, typ: argKinds(bytdb.TString, "bigint", ""),
		eval: func(a []any) (any, error) {
			oid, ok := a[0].(int64)
			if !ok {
				return nil, nil
			}
			if len(a) < 2 {
				return builtinDescription(oid, 0), nil
			}
			catalog, _ := a[1].(string)
			return builtinDescription(oid, sysRelOIDs["pg_catalog."+catalog]), nil
		}}

	lib["pg_options_to_table~option_name"] = &scalarFunc{min: 1, max: 1, typ: optionsTyp, set: optionsColumn(false)}
	lib["pg_options_to_table~option_value"] = &scalarFunc{min: 1, max: 1, typ: optionsTyp, set: optionsColumn(true)}
	// The set of a relation's partition ancestors, itself included; psql
	// 18's \d TABLE unions it with the table's own oid to find the foreign
	// keys pointing at it (N-180). Empty for a relation that is neither a
	// partition nor partitioned, in Postgres too, so for every one here.
	// The plain name is its call in a select list, as psql writes it.
	lib["pg_partition_ancestors"] = partitionTreeCol(bytdb.TInt)
	lib["pg_partition_ancestors~relid"] = partitionTreeCol(bytdb.TInt)
	lib["pg_partition_tree~relid"] = partitionTreeCol(bytdb.TInt)
	lib["pg_partition_tree~parentrelid"] = partitionTreeCol(bytdb.TInt)
	lib["pg_partition_tree~isleaf"] = partitionTreeCol(bytdb.TBool)
	lib["pg_partition_tree~level"] = partitionTreeCol(bytdb.TInt)
}
