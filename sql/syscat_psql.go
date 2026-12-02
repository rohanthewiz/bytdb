package sql

// syscat_psql.go: the catalogs psql 17's remaining meta-commands read
// (N-091): \df \da (pg_proc), \do (pg_operator), \dC (pg_cast), \dc
// (pg_conversion), \dL (pg_language), \dF \dFd \dFp \dFt (the text
// search catalogs), \dy (pg_event_trigger), \dRs (pg_subscription),
// \des \dew \det \deu (the foreign-data catalogs), \drds
// (pg_db_role_setting), \dl and \lo_list (pg_largeobject_metadata),
// \ddp (pg_default_acl), \dAc \dAf \dAo \dAp (the operator-class
// catalogs) and \dd (pg_rewrite, pg_trigger, plus the opclass ones).
//
// Every table here is empty, and that is the right answer, not a
// placeholder: bytdb has none of these objects. There is no CREATE
// FUNCTION, OPERATOR, CAST, LANGUAGE, TRIGGER, RULE, EVENT TRIGGER,
// SUBSCRIPTION, SERVER, FOREIGN DATA WRAPPER, TEXT SEARCH ..., OPERATOR
// CLASS or ALTER DEFAULT PRIVILEGES, and no large objects. psql filters
// most of these listings to objects outside pg_catalog, where a fresh
// Postgres database has none either, so `\df`, `\do`, `\dT` and the
// rest print the same empty table they print on Postgres. The listings
// psql does not filter that way (\dC, \dF, \dL, \dAc ...) show
// Postgres's built-in objects there, and are empty here: bytdb's
// built-in functions, casts and operators are compiled in, not
// catalogued, and it has no text search or procedural language.
//
// Each table carries the columns psql's queries (plain and `+`) read,
// with Postgres's types where bytdb has them: oid-typed columns are
// bigint, aclitem[] and the option arrays are text[] (psql runs
// array_length / array_to_string / pg_options_to_table over them),
// char columns are text. Their oids are Postgres's own (sysRelOIDs),
// so 'pg_catalog.pg_proc'::regclass and pg_description.classoid
// comparisons line up.
//
// tableoid: psql joins pg_description on `d.classoid = x.tableoid`
// (\dd, \dL, \dC+, \dc+, \dD+, \des+, \dew+, \det+). In Postgres that
// is a hidden system column every table has. bytdb's descriptors have
// no hidden columns, so the catalogs psql reads it from list it as an
// ordinary last column holding the table's own oid, and SELECT * over
// them shows it where Postgres would not. Making it hidden would mean
// teaching every star expansion (projection, Describe, column-need,
// typing) to skip it, and a miss there sends a RowDescription that
// disagrees with the DataRows; a visible column cannot. The tables
// that list rows (pg_class, pg_type, pg_constraint) fill it per row in
// syscat.go.

import "github.com/rohanthewiz/bytdb"

// Postgres's oids for the catalogs whose rows carry tableoid; the
// values are also what sysRelOIDs reports for them. They are constants
// rather than sysRelOID calls because sysTables' row builders cannot
// reach sysRelOID without an initialization cycle (it reads sysTables).
const (
	oidPgTypeRel       = int64(1247)
	oidPgClassRel      = int64(1259)
	oidPgConstraintRel = int64(2606)
)

func init() {
	for name, def := range psqlSysTables() {
		sysTables[name] = def
	}
}

// psqlSysTables builds the N-091 catalogs. All are empty (rows nil).
func psqlSysTables() map[string]*sysTableDef {
	str, i64, boolean, f64, arr := bytdb.TString, bytdb.TInt, bytdb.TBool, bytdb.TFloat, bytdb.TTextArray
	empty := func(name string, cols ...bytdb.Column) *sysTableDef {
		return &sysTableDef{desc: sysDesc(name, cols...)}
	}
	c := sysCol
	return map[string]*sysTableDef{
		// Functions and the languages they are written in. bytdb's
		// functions are built in and uncatalogued (see the file
		// comment), so \df lists nothing and \df <name> finds nothing.
		"pg_catalog.pg_proc": empty("pg_proc",
			c("oid", i64), c("proname", str), c("pronamespace", i64),
			c("proowner", i64), c("prolang", i64), c("procost", f64),
			c("prorows", f64), c("provariadic", i64), c("prosupport", i64),
			c("prokind", str), c("prosecdef", boolean), c("proleakproof", boolean),
			c("proisstrict", boolean), c("proretset", boolean), c("provolatile", str),
			c("proparallel", str), c("pronargs", i64), c("pronargdefaults", i64),
			c("prorettype", i64), c("proargtypes", str), c("proallargtypes", arr),
			c("proargmodes", arr), c("proargnames", arr), c("proargdefaults", str),
			c("prosrc", str), c("probin", str), c("prosqlbody", str),
			c("proconfig", arr), c("proacl", arr)),
		"pg_catalog.pg_language": empty("pg_language",
			c("oid", i64), c("lanname", str), c("lanowner", i64),
			c("lanispl", boolean), c("lanpltrusted", boolean), c("lanplcallfoid", i64),
			c("laninline", i64), c("lanvalidator", i64), c("lanacl", arr),
			c("tableoid", i64)),
		"pg_catalog.pg_operator": empty("pg_operator",
			c("oid", i64), c("oprname", str), c("oprnamespace", i64),
			c("oprowner", i64), c("oprkind", str), c("oprcanmerge", boolean),
			c("oprcanhash", boolean), c("oprleft", i64), c("oprright", i64),
			c("oprresult", i64), c("oprcom", i64), c("oprnegate", i64),
			c("oprcode", i64), c("oprrest", i64), c("oprjoin", i64)),
		"pg_catalog.pg_cast": empty("pg_cast",
			c("oid", i64), c("castsource", i64), c("casttarget", i64),
			c("castfunc", i64), c("castcontext", str), c("castmethod", str),
			c("tableoid", i64)),
		"pg_catalog.pg_conversion": empty("pg_conversion",
			c("oid", i64), c("conname", str), c("connamespace", i64),
			c("conowner", i64), c("conforencoding", i64), c("contoencoding", i64),
			c("conproc", i64), c("condefault", boolean), c("tableoid", i64)),
		// pg_enum: \dT+ lists an enum type's labels. bytdb has no enum
		// types.
		"pg_catalog.pg_enum": empty("pg_enum",
			c("oid", i64), c("enumtypid", i64), c("enumsortorder", f64),
			c("enumlabel", str)),

		// Text search: bytdb has none (no tsvector, no configurations).
		"pg_catalog.pg_ts_config": empty("pg_ts_config",
			c("oid", i64), c("cfgname", str), c("cfgnamespace", i64),
			c("cfgowner", i64), c("cfgparser", i64)),
		"pg_catalog.pg_ts_dict": empty("pg_ts_dict",
			c("oid", i64), c("dictname", str), c("dictnamespace", i64),
			c("dictowner", i64), c("dicttemplate", i64), c("dictinitoption", str)),
		"pg_catalog.pg_ts_parser": empty("pg_ts_parser",
			c("oid", i64), c("prsname", str), c("prsnamespace", i64),
			c("prsstart", i64), c("prstoken", i64), c("prsend", i64),
			c("prsheadline", i64), c("prslextype", i64)),
		"pg_catalog.pg_ts_template": empty("pg_ts_template",
			c("oid", i64), c("tmplname", str), c("tmplnamespace", i64),
			c("tmplinit", i64), c("tmpllexize", i64)),

		// Triggers, rules and event triggers. A Postgres view has a
		// "_RETURN" rule in pg_rewrite; bytdb stores a view's query
		// directly (pg_views.definition), so there is no rule to list,
		// and \dd filters _RETURN out anyway.
		"pg_catalog.pg_event_trigger": empty("pg_event_trigger",
			c("oid", i64), c("evtname", str), c("evtevent", str),
			c("evtowner", i64), c("evtfoid", i64), c("evtenabled", str),
			c("evttags", arr)),
		"pg_catalog.pg_trigger": empty("pg_trigger",
			c("oid", i64), c("tgrelid", i64), c("tgparentid", i64),
			c("tgname", str), c("tgfoid", i64), c("tgtype", i64),
			c("tgenabled", str), c("tgisinternal", boolean), c("tgconstrrelid", i64),
			c("tgconstrindid", i64), c("tgconstraint", i64), c("tgdeferrable", boolean),
			c("tginitdeferred", boolean), c("tgnargs", i64), c("tgattr", str),
			c("tgargs", str), c("tgqual", str), c("tgoldtable", str),
			c("tgnewtable", str), c("tableoid", i64)),
		"pg_catalog.pg_rewrite": empty("pg_rewrite",
			c("oid", i64), c("rulename", str), c("ev_class", i64),
			c("ev_type", str), c("ev_enabled", str), c("is_instead", boolean),
			c("ev_qual", str), c("ev_action", str), c("tableoid", i64)),

		// Logical replication subscriptions. bytdb replicates through
		// its own log shipping (replicate package), not subscriptions.
		"pg_catalog.pg_subscription": empty("pg_subscription",
			c("oid", i64), c("subdbid", i64), c("subskiplsn", str),
			c("subname", str), c("subowner", i64), c("subenabled", boolean),
			c("subbinary", boolean), c("substream", str), c("subtwophasestate", str),
			c("subdisableonerr", boolean), c("subpasswordrequired", boolean),
			c("subrunasowner", boolean), c("subfailover", boolean),
			c("subconninfo", str), c("subslotname", str), c("subsynccommit", str),
			c("subpublications", arr), c("suborigin", str)),

		// Foreign data: no FDWs, servers, foreign tables or user
		// mappings. pg_user_mappings is a view in Postgres (so it keeps
		// a synthetic oid here, as the other views do).
		"pg_catalog.pg_foreign_data_wrapper": empty("pg_foreign_data_wrapper",
			c("oid", i64), c("fdwname", str), c("fdwowner", i64),
			c("fdwhandler", i64), c("fdwvalidator", i64), c("fdwacl", arr),
			c("fdwoptions", arr), c("tableoid", i64)),
		"pg_catalog.pg_foreign_server": empty("pg_foreign_server",
			c("oid", i64), c("srvname", str), c("srvowner", i64),
			c("srvfdw", i64), c("srvtype", str), c("srvversion", str),
			c("srvacl", arr), c("srvoptions", arr), c("tableoid", i64)),
		"pg_catalog.pg_foreign_table": empty("pg_foreign_table",
			c("ftrelid", i64), c("ftserver", i64), c("ftoptions", arr)),
		"pg_catalog.pg_user_mappings": empty("pg_user_mappings",
			c("umid", i64), c("srvid", i64), c("srvname", str),
			c("umuser", i64), c("usename", str), c("umoptions", arr)),

		// Per-role/database settings (ALTER ROLE ... SET), large
		// objects and default privileges: none of them exist in bytdb.
		"pg_catalog.pg_db_role_setting": empty("pg_db_role_setting",
			c("setdatabase", i64), c("setrole", i64), c("setconfig", arr)),
		"pg_catalog.pg_largeobject_metadata": empty("pg_largeobject_metadata",
			c("oid", i64), c("lomowner", i64), c("lomacl", arr)),
		"pg_catalog.pg_default_acl": empty("pg_default_acl",
			c("oid", i64), c("defaclrole", i64), c("defaclnamespace", i64),
			c("defaclobjtype", str), c("defaclacl", arr)),

		// Operator classes and families. bytdb's indexes order keys by
		// its own codec, so there are no opclasses to list (pg_am's
		// btree is the access method every index reports).
		"pg_catalog.pg_opclass": empty("pg_opclass",
			c("oid", i64), c("opcmethod", i64), c("opcname", str),
			c("opcnamespace", i64), c("opcowner", i64), c("opcfamily", i64),
			c("opcintype", i64), c("opcdefault", boolean), c("opckeytype", i64),
			c("tableoid", i64)),
		"pg_catalog.pg_opfamily": empty("pg_opfamily",
			c("oid", i64), c("opfmethod", i64), c("opfname", str),
			c("opfnamespace", i64), c("opfowner", i64), c("tableoid", i64)),
		"pg_catalog.pg_amop": empty("pg_amop",
			c("oid", i64), c("amopfamily", i64), c("amoplefttype", i64),
			c("amoprighttype", i64), c("amopstrategy", i64), c("amoppurpose", str),
			c("amopopr", i64), c("amopmethod", i64), c("amopsortfamily", i64)),
		"pg_catalog.pg_amproc": empty("pg_amproc",
			c("oid", i64), c("amprocfamily", i64), c("amproclefttype", i64),
			c("amprocrighttype", i64), c("amprocnum", i64), c("amproc", i64)),
	}
}
