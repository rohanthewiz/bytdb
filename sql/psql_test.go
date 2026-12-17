package sql

import (
	"fmt"
	"os"
	"reflect"
	"slices"
	"strings"
	"testing"
)

// The queries psql 17 actually sends for \dt, \d, \d <name>, and
// (further down) \l+, \dp, \dx, \db+, \dn+, \d <sequence>, \sv and \dT
// against bytdb, verbatim; `psql -E` prints them. Most were captured
// while bytdb advertised 16; since it advertises 17 (N-081) psql 17
// sends the same text for all of them except \l and \dO, whose locale
// column 17 renamed, and those are recaptured (with the 16 form kept
// as a variant, for psql 15/16 clients). The listings
// of object kinds bytdb has none of (\df, \do, \dC, ... N-091) live in
// testdata/psql17_catalog_lists.sql, run by TestPsqlCatalogLists. They exercise the whole expression
// language at once: CASE, IN, regex operators, OPERATOR()/COLLATE,
// functions with arguments, casts, correlated scalar subqueries,
// EXISTS, ARRAY(SELECT ...), and UNION.

func seedCatalog(t *testing.T, d *DB) {
	t.Helper()
	exec(t, d, `create table users (id int primary key, name text, age int)`)
	exec(t, d, `create index users_age on users (age)`)
}

func usersOID(t *testing.T, d *DB) int64 {
	t.Helper()
	res := exec(t, d, `select oid from pg_class where relname = 'users'`)
	return res.Rows[0][0].(int64)
}

func TestPsqlListTables(t *testing.T) {
	d := openDB(t)
	seedCatalog(t, d)

	res := exec(t, d, `SELECT n.nspname as "Schema",
  c.relname as "Name",
  CASE c.relkind WHEN 'r' THEN 'table' WHEN 'v' THEN 'view' WHEN 'm' THEN 'materialized view' WHEN 'i' THEN 'index' WHEN 'S' THEN 'sequence' WHEN 't' THEN 'TOAST table' WHEN 'f' THEN 'foreign table' WHEN 'p' THEN 'partitioned table' WHEN 'I' THEN 'partitioned index' END as "Type",
  pg_catalog.pg_get_userbyid(c.relowner) as "Owner"
FROM pg_catalog.pg_class c
     LEFT JOIN pg_catalog.pg_namespace n ON n.oid = c.relnamespace
     LEFT JOIN pg_catalog.pg_am am ON am.oid = c.relam
WHERE c.relkind IN ('r','p','')
      AND n.nspname <> 'pg_catalog'
      AND n.nspname !~ '^pg_toast'
      AND n.nspname <> 'information_schema'
  AND pg_catalog.pg_table_is_visible(c.oid)
ORDER BY 1,2`)
	if !reflect.DeepEqual(res.Rows, [][]any{{"public", "users", "table", "bytdb"}}) {
		t.Fatalf("got %v", res.Rows)
	}
	if !reflect.DeepEqual(res.Cols, []string{"Schema", "Name", "Type", "Owner"}) {
		t.Fatalf("cols %v", res.Cols)
	}
}

func TestPsqlDescribeTable(t *testing.T) {
	d := openDB(t)
	seedCatalog(t, d)
	oid := usersOID(t, d)

	// Name resolution.
	res := exec(t, d, `SELECT c.oid, n.nspname, c.relname
FROM pg_catalog.pg_class c
     LEFT JOIN pg_catalog.pg_namespace n ON n.oid = c.relnamespace
WHERE c.relname OPERATOR(pg_catalog.~) '^(users)$' COLLATE pg_catalog.default
  AND pg_catalog.pg_table_is_visible(c.oid)
ORDER BY 2, 3`)
	if !reflect.DeepEqual(res.Rows, [][]any{{oid, "public", "users"}}) {
		t.Fatalf("got %v", res.Rows)
	}

	// Relation details: CASE, casts, a literal-only item, am join.
	res = exec(t, d, fmt.Sprintf(`SELECT c.relchecks, c.relkind, c.relhasindex, c.relhasrules, c.relhastriggers, c.relrowsecurity, c.relforcerowsecurity, false AS relhasoids, c.relispartition, '', c.reltablespace, CASE WHEN c.reloftype = 0 THEN '' ELSE c.reloftype::pg_catalog.regtype::pg_catalog.text END, c.relpersistence, c.relreplident, am.amname
FROM pg_catalog.pg_class c
 LEFT JOIN pg_catalog.pg_class tc ON (c.reltoastrelid = tc.oid)
LEFT JOIN pg_catalog.pg_am am ON (c.relam = am.oid)
WHERE c.oid = '%d'`, oid))
	want := [][]any{{int64(0), "r", true, false, false, false, false, false, false,
		"", int64(0), "", "p", "d", "heap"}}
	if !reflect.DeepEqual(res.Rows, want) {
		t.Fatalf("got %v", res.Rows)
	}

	// Columns: format_type plus two correlated scalar subqueries.
	res = exec(t, d, fmt.Sprintf(`SELECT a.attname,
  pg_catalog.format_type(a.atttypid, a.atttypmod),
  (SELECT pg_catalog.pg_get_expr(d.adbin, d.adrelid, true)
   FROM pg_catalog.pg_attrdef d
   WHERE d.adrelid = a.attrelid AND d.adnum = a.attnum AND a.atthasdef),
  a.attnotnull,
  (SELECT c.collname FROM pg_catalog.pg_collation c, pg_catalog.pg_type t
   WHERE c.oid = a.attcollation AND t.oid = a.atttypid AND a.attcollation <> t.typcollation) AS attcollation,
  a.attidentity,
  a.attgenerated
FROM pg_catalog.pg_attribute a
WHERE a.attrelid = '%d' AND a.attnum > 0 AND NOT a.attisdropped
ORDER BY a.attnum`, oid))
	wantCols := [][]any{
		{"id", "integer", nil, true, nil, "", ""}, // declared int (N-072)
		{"name", "text", nil, false, nil, "", ""},
		{"age", "integer", nil, false, nil, "", ""},
	}
	if !reflect.DeepEqual(res.Rows, wantCols) {
		t.Fatalf("got %v", res.Rows)
	}

	// Index listing: IN inside a LEFT JOIN's ON, pg_get_indexdef.
	res = exec(t, d, fmt.Sprintf(`SELECT c2.relname, i.indisprimary, i.indisunique, i.indisclustered, i.indisvalid, pg_catalog.pg_get_indexdef(i.indexrelid, 0, true),
  pg_catalog.pg_get_constraintdef(con.oid, true), contype, condeferrable, condeferred, i.indisreplident, c2.reltablespace
FROM pg_catalog.pg_class c, pg_catalog.pg_class c2, pg_catalog.pg_index i
  LEFT JOIN pg_catalog.pg_constraint con ON (conrelid = i.indrelid AND conindid = i.indexrelid AND contype IN ('p','u','x'))
WHERE c.oid = '%d' AND c.oid = i.indrelid AND i.indexrelid = c2.oid
ORDER BY i.indisprimary DESC, c2.relname`, oid))
	if len(res.Rows) != 2 {
		t.Fatalf("got %v", res.Rows)
	}
	if res.Rows[0][0] != "users_pkey" || res.Rows[0][1] != true ||
		!strings.Contains(res.Rows[0][5].(string), "UNIQUE INDEX users_pkey ON public.users USING btree (id)") {
		t.Fatalf("pkey row %v", res.Rows[0])
	}
	if res.Rows[1][0] != "users_age" || res.Rows[1][1] != false ||
		!strings.Contains(res.Rows[1][5].(string), "INDEX users_age ON public.users USING btree (age)") {
		t.Fatalf("index row %v", res.Rows[1])
	}
	// The LEFT JOIN now finds the key constraint behind the pkey index;
	// a plain index still joins to nothing.
	if res.Rows[0][6] != "PRIMARY KEY (id)" || res.Rows[0][7] != "p" || res.Rows[0][8] != false {
		t.Fatalf("pkey constraint cols %v", res.Rows[0])
	}
	if res.Rows[1][6] != nil || res.Rows[1][7] != nil {
		t.Fatalf("plain index constraint cols %v", res.Rows[1])
	}

	// Publications: the three-arm UNION with never-evaluated exotica
	// (generate_series in FROM, array subscripts, string_agg).
	res = exec(t, d, fmt.Sprintf(`SELECT pubname
     , NULL
     , NULL
FROM pg_catalog.pg_publication p
     JOIN pg_catalog.pg_publication_namespace pn ON p.oid = pn.pnpubid
     JOIN pg_catalog.pg_class pc ON pc.relnamespace = pn.pnnspid
WHERE pc.oid ='%d' and pg_catalog.pg_relation_is_publishable('%d')
UNION
SELECT pubname
     , pg_get_expr(pr.prqual, c.oid)
     , (CASE WHEN pr.prattrs IS NOT NULL THEN
         (SELECT string_agg(attname, ', ')
           FROM pg_catalog.generate_series(0, pg_catalog.array_upper(pr.prattrs::pg_catalog.int2[], 1)) s,
                pg_catalog.pg_attribute
          WHERE attrelid = pr.prrelid AND attnum = prattrs[s+1])
        ELSE NULL END) FROM pg_catalog.pg_publication p
     JOIN pg_catalog.pg_publication_rel pr ON p.oid = pr.prpubid
     JOIN pg_catalog.pg_class c ON c.oid = pr.prrelid
WHERE pr.prrelid = '%d'
UNION
SELECT pubname
     , NULL
     , NULL
FROM pg_catalog.pg_publication p
WHERE p.puballtables AND pg_catalog.pg_relation_is_publishable('%d')
ORDER BY 1`, oid, oid, oid, oid))
	if len(res.Rows) != 0 {
		t.Fatalf("got %v", res.Rows)
	}
}

// TestPsqlDescribeTableVerbose: \d+ asks for the relation's options as
// c.reloptions || ARRAY(SELECT 'toast.' || x FROM unnest(tc.reloptions)
// x). Once || over arrays became array_cat (N-088), a NULL left side no
// longer skipped the subquery, and with reloptions typed as text the
// subquery failed: "function unnest(text) does not exist". reloptions
// is text[] now, as in Postgres, and the query gets NULL || '{}' = '{}'
// and an empty options string.
func TestPsqlDescribeTableVerbose(t *testing.T) {
	d := openDB(t)
	seedCatalog(t, d)
	oid := usersOID(t, d)
	res := exec(t, d, fmt.Sprintf(`SELECT c.relchecks, c.relkind, c.relhasindex, c.relhasrules, c.relhastriggers, c.relrowsecurity, c.relforcerowsecurity, false AS relhasoids, c.relispartition, pg_catalog.array_to_string(c.reloptions || array(select 'toast.' || x from pg_catalog.unnest(tc.reloptions) x), ', ')
, c.reltablespace, CASE WHEN c.reloftype = 0 THEN '' ELSE c.reloftype::pg_catalog.regtype::pg_catalog.text END, c.relpersistence, c.relreplident, am.amname
FROM pg_catalog.pg_class c
 LEFT JOIN pg_catalog.pg_class tc ON (c.reltoastrelid = tc.oid)
LEFT JOIN pg_catalog.pg_am am ON (c.relam = am.oid)
WHERE c.oid = '%d';`, oid))
	want := [][]any{{int64(0), "r", true, false, false, false, false, false, false,
		"", int64(0), "", "p", "d", "heap"}}
	if !reflect.DeepEqual(res.Rows, want) {
		t.Fatalf("got %v", res.Rows)
	}
}

func TestPsqlDescribeIndex(t *testing.T) {
	d := openDB(t)
	seedCatalog(t, d)
	res := exec(t, d, `select oid from pg_class where relname = 'users_pkey'`)
	oid := res.Rows[0][0].(int64)

	// The deferrable checks are EXISTS over correlated subqueries.
	res = exec(t, d, fmt.Sprintf(`SELECT i.indisunique, i.indisprimary, i.indisclustered, i.indisvalid,
  (NOT i.indimmediate) AND EXISTS (SELECT 1 FROM pg_catalog.pg_constraint WHERE conrelid = i.indrelid AND conindid = i.indexrelid AND contype IN ('p','u','x') AND condeferrable) AS condeferrable,
  (NOT i.indimmediate) AND EXISTS (SELECT 1 FROM pg_catalog.pg_constraint WHERE conrelid = i.indrelid AND conindid = i.indexrelid AND contype IN ('p','u','x') AND condeferred) AS condeferred,
i.indisreplident,
i.indnullsnotdistinct,
  a.amname, c2.relname, pg_catalog.pg_get_expr(i.indpred, i.indrelid, true)
FROM pg_catalog.pg_index i, pg_catalog.pg_class c, pg_catalog.pg_class c2, pg_catalog.pg_am a
WHERE i.indexrelid = c.oid AND c.oid = '%d' AND c.relam = a.oid
AND i.indrelid = c2.oid`, oid))
	want := [][]any{{true, true, false, true, false, false, false, false,
		"btree", "users", nil}}
	if !reflect.DeepEqual(res.Rows, want) {
		t.Fatalf("got %v", res.Rows)
	}

	// The is_key column reads indnkeyatts through a scalar subquery.
	res = exec(t, d, fmt.Sprintf(`SELECT a.attname,
  pg_catalog.format_type(a.atttypid, a.atttypmod),
  CASE WHEN a.attnum <= (SELECT i.indnkeyatts FROM pg_catalog.pg_index i WHERE i.indexrelid = '%d') THEN 'yes' ELSE 'no' END AS is_key,
  pg_catalog.pg_get_indexdef(a.attrelid, a.attnum, TRUE) AS indexdef
FROM pg_catalog.pg_attribute a
WHERE a.attrelid = '%d' AND a.attnum > 0 AND NOT a.attisdropped
ORDER BY a.attnum`, oid, oid))
	if !reflect.DeepEqual(res.Rows, [][]any{{"id", "integer", "yes", "id"}}) {
		t.Fatalf("got %v", res.Rows)
	}
}

func TestPsqlRolesAndDatabases(t *testing.T) {
	d := openDB(t)

	// \du: ARRAY(SELECT ...) over the (empty) membership table.
	res := exec(t, d, `SELECT r.rolname, r.rolsuper, r.rolinherit,
  r.rolcreaterole, r.rolcreatedb, r.rolcanlogin,
  r.rolconnlimit, r.rolvaliduntil,
  ARRAY(SELECT b.rolname
        FROM pg_catalog.pg_auth_members m
        JOIN pg_catalog.pg_roles b ON (m.roleid = b.oid)
        WHERE m.member = r.oid) as memberof
, r.rolreplication
, r.rolbypassrls
FROM pg_catalog.pg_roles r
WHERE r.rolname !~ '^pg_'
ORDER BY 1`)
	if len(res.Rows) != 1 || res.Rows[0][0] != "bytdb" || res.Rows[0][8] != "{}" {
		t.Fatalf("got %v", res.Rows)
	}

	// \l: E'\n' strings and array functions over NULL. psql 17 reads
	// the locale as datlocale against a server reporting 17 (N-081);
	// psql 15 and 16 read the old name, daticulocale, which bytdb keeps
	// so their \l still runs. Both spellings must work.
	const listDBs = `SELECT
  d.datname as "Name",
  pg_catalog.pg_get_userbyid(d.datdba) as "Owner",
  pg_catalog.pg_encoding_to_char(d.encoding) as "Encoding",
  CASE d.datlocprovider WHEN 'b' THEN 'builtin' WHEN 'c' THEN 'libc' WHEN 'i' THEN 'icu' END AS "Locale Provider",
  d.datcollate as "Collate",
  d.datctype as "Ctype",
  d.datlocale as "Locale",
  d.daticurules as "ICU Rules",
  CASE WHEN pg_catalog.array_length(d.datacl, 1) = 0 THEN '(none)' ELSE pg_catalog.array_to_string(d.datacl, E'\n') END AS "Access privileges"
FROM pg_catalog.pg_database d
ORDER BY 1;`
	for _, q := range []string{listDBs, strings.Replace(listDBs, "d.datlocale", "d.daticulocale", 1)} {
		res = exec(t, d, q)
		if len(res.Rows) != 1 || res.Rows[0][0] != "bytdb" || res.Rows[0][3] != "libc" ||
			res.Rows[0][6] != nil {
			t.Fatalf("got %v for\n%s", res.Rows, q)
		}
	}
}

// psql 17's \l+, \dp and \dx, verbatim (N-089). Each failed on a
// catalog gap: \l+ joined a missing pg_tablespace on a missing
// pg_database.dattablespace and called pg_has_role and
// pg_database_size; \dp read pg_class.relacl and pg_attribute.attacl;
// \dx read a missing pg_extension. \db+, \dn+ and \d <sequence> were
// found by the same sweep and fixed with them: \db+ needed
// pg_tablespace_location and pg_tablespace_size, \dn+
// pg_namespace.nspacl, \d <sequence> pg_depend.

func TestPsqlListDatabasesVerbose(t *testing.T) {
	d := openDB(t)
	// psql 17's query against a server reporting 17 (N-081) reads
	// datlocale; psql 15 and 16 send the same text with daticulocale,
	// the column's Postgres 16 name, which bytdb keeps for them.
	const q17 = `SELECT
  d.datname as "Name",
  pg_catalog.pg_get_userbyid(d.datdba) as "Owner",
  pg_catalog.pg_encoding_to_char(d.encoding) as "Encoding",
  CASE d.datlocprovider WHEN 'b' THEN 'builtin' WHEN 'c' THEN 'libc' WHEN 'i' THEN 'icu' END AS "Locale Provider",
  d.datcollate as "Collate",
  d.datctype as "Ctype",
  d.datlocale as "Locale",
  d.daticurules as "ICU Rules",
  CASE WHEN pg_catalog.array_length(d.datacl, 1) = 0 THEN '(none)' ELSE pg_catalog.array_to_string(d.datacl, E'\n') END AS "Access privileges",
  CASE WHEN pg_catalog.has_database_privilege(d.datname, 'CONNECT')
       OR pg_catalog.pg_has_role('pg_read_all_stats', 'USAGE')
       THEN pg_catalog.pg_size_pretty(pg_catalog.pg_database_size(d.datname))
       ELSE 'No Access'
  END as "Size",
  t.spcname as "Tablespace",
  pg_catalog.shobj_description(d.oid, 'pg_database') as "Description"
FROM pg_catalog.pg_database d
  JOIN pg_catalog.pg_tablespace t on d.dattablespace = t.oid
ORDER BY 1;`
	want := [][]any{{"bytdb", "bytdb", "UTF8", "libc", "C", "C", nil, nil, nil,
		"0 bytes", "pg_default", nil}}
	for _, q := range []string{q17, strings.Replace(q17, "d.datlocale", "d.daticulocale", 1)} {
		res := exec(t, d, q)
		if !reflect.DeepEqual(res.Rows, want) {
			t.Fatalf("got %v for\n%s", res.Rows, q)
		}
	}
}

func TestPsqlAccessPrivileges(t *testing.T) {
	d := openDB(t)
	seedCatalog(t, d)
	exec(t, d, `create view v as select id from users`)
	exec(t, d, `create sequence s`)
	res := exec(t, d, `SELECT n.nspname as "Schema",
  c.relname as "Name",
  CASE c.relkind WHEN 'r' THEN 'table' WHEN 'v' THEN 'view' WHEN 'm' THEN 'materialized view' WHEN 'S' THEN 'sequence' WHEN 'f' THEN 'foreign table' WHEN 'p' THEN 'partitioned table' END as "Type",
  CASE WHEN pg_catalog.array_length(c.relacl, 1) = 0 THEN '(none)' ELSE pg_catalog.array_to_string(c.relacl, E'\n') END AS "Access privileges",
  pg_catalog.array_to_string(ARRAY(
    SELECT attname || E':\n  ' || pg_catalog.array_to_string(attacl, E'\n  ')
    FROM pg_catalog.pg_attribute a
    WHERE attrelid = c.oid AND NOT attisdropped AND attacl IS NOT NULL
  ), E'\n') AS "Column privileges",
  pg_catalog.array_to_string(ARRAY(
    SELECT polname
    || CASE WHEN NOT polpermissive THEN
       E' (RESTRICTIVE)'
       ELSE '' END
    || CASE WHEN polcmd != '*' THEN
           E' (' || polcmd::pg_catalog.text || E'):'
       ELSE E':'
       END
    || CASE WHEN polqual IS NOT NULL THEN
           E'\n  (u): ' || pg_catalog.pg_get_expr(polqual, polrelid)
       ELSE E''
       END
    || CASE WHEN polwithcheck IS NOT NULL THEN
           E'\n  (c): ' || pg_catalog.pg_get_expr(polwithcheck, polrelid)
       ELSE E''
       END    || CASE WHEN polroles <> '{0}' THEN
           E'\n  to: ' || pg_catalog.array_to_string(
               ARRAY(
                   SELECT rolname
                   FROM pg_catalog.pg_roles
                   WHERE oid = ANY (polroles)
                   ORDER BY 1
               ), E', ')
       ELSE E''
       END
    FROM pg_catalog.pg_policy pol
    WHERE polrelid = c.oid), E'\n')
    AS "Policies"
FROM pg_catalog.pg_class c
     LEFT JOIN pg_catalog.pg_namespace n ON n.oid = c.relnamespace
WHERE c.relkind IN ('r','v','m','S','f','p')
      AND n.nspname <> 'pg_catalog'
      AND n.nspname <> 'information_schema'
  AND pg_catalog.pg_table_is_visible(c.oid)
ORDER BY 1, 2;`)
	// Default privileges everywhere: relacl NULL renders as an empty
	// cell, and no column or policy rows.
	want := [][]any{
		{"public", "s", "sequence", nil, "", ""},
		{"public", "users", "table", nil, "", ""},
		{"public", "v", "view", nil, "", ""},
	}
	if !reflect.DeepEqual(res.Rows, want) {
		t.Fatalf("got %v", res.Rows)
	}
}

func TestPsqlListExtensions(t *testing.T) {
	d := openDB(t)
	exec(t, d, `create extension if not exists citext`) // a no-op: nothing to list
	res := exec(t, d, `SELECT e.extname AS "Name", e.extversion AS "Version", n.nspname AS "Schema", c.description AS "Description"
FROM pg_catalog.pg_extension e LEFT JOIN pg_catalog.pg_namespace n ON n.oid = e.extnamespace LEFT JOIN pg_catalog.pg_description c ON c.objoid = e.oid AND c.classoid = 'pg_catalog.pg_extension'::pg_catalog.regclass
ORDER BY 1;`)
	if len(res.Rows) != 0 {
		t.Fatalf("got %v", res.Rows)
	}
	if !reflect.DeepEqual(res.Cols, []string{"Name", "Version", "Schema", "Description"}) {
		t.Fatalf("cols %v", res.Cols)
	}
	// The regclass the join compares classoid with is Postgres's own.
	res = exec(t, d, `select 'pg_catalog.pg_extension'::pg_catalog.regclass::oid`)
	if !reflect.DeepEqual(res.Rows, [][]any{{int64(3079)}}) {
		t.Fatalf("pg_extension oid %v", res.Rows)
	}
}

func TestPsqlListTablespaces(t *testing.T) {
	d := openDB(t)
	res := exec(t, d, `SELECT spcname AS "Name",
  pg_catalog.pg_get_userbyid(spcowner) AS "Owner",
  pg_catalog.pg_tablespace_location(oid) AS "Location",
  CASE WHEN pg_catalog.array_length(spcacl, 1) = 0 THEN '(none)' ELSE pg_catalog.array_to_string(spcacl, E'\n') END AS "Access privileges",
  spcoptions AS "Options",
  pg_catalog.pg_size_pretty(pg_catalog.pg_tablespace_size(oid)) AS "Size",
  pg_catalog.shobj_description(oid, 'pg_tablespace') AS "Description"
FROM pg_catalog.pg_tablespace
ORDER BY 1;`)
	want := [][]any{
		{"pg_default", "bytdb", "", nil, nil, "0 bytes", nil},
		{"pg_global", "bytdb", "", nil, nil, "0 bytes", nil},
	}
	if !reflect.DeepEqual(res.Rows, want) {
		t.Fatalf("got %v", res.Rows)
	}
}

func TestPsqlListSchemasVerbose(t *testing.T) {
	d := openDB(t)
	res := exec(t, d, `SELECT n.nspname AS "Name",
  pg_catalog.pg_get_userbyid(n.nspowner) AS "Owner",
  CASE WHEN pg_catalog.array_length(n.nspacl, 1) = 0 THEN '(none)' ELSE pg_catalog.array_to_string(n.nspacl, E'\n') END AS "Access privileges",
  pg_catalog.obj_description(n.oid, 'pg_namespace') AS "Description"
FROM pg_catalog.pg_namespace n
WHERE n.nspname !~ '^pg_' AND n.nspname <> 'information_schema'
ORDER BY 1;`)
	if !reflect.DeepEqual(res.Rows, [][]any{{"public", "bytdb", nil, nil}}) {
		t.Fatalf("got %v", res.Rows)
	}
}

// TestPsqlDescribeSequenceOwner: after the sequence's parameters, \d
// <sequence> looks for the column that owns it through pg_depend. bytdb
// refuses OWNED BY a column, so there is never one, and psql prints no
// "Owned by" footer.
func TestPsqlDescribeSequenceOwner(t *testing.T) {
	d := openDB(t)
	exec(t, d, `create sequence s`)
	res := exec(t, d, `select oid from pg_class where relname = 's'`)
	oid := res.Rows[0][0].(int64)
	res = exec(t, d, fmt.Sprintf(`SELECT pg_catalog.quote_ident(nspname) || '.' ||
   pg_catalog.quote_ident(relname) || '.' ||
   pg_catalog.quote_ident(attname),
   d.deptype
FROM pg_catalog.pg_class c
INNER JOIN pg_catalog.pg_depend d ON c.oid=d.refobjid
INNER JOIN pg_catalog.pg_namespace n ON n.oid=c.relnamespace
INNER JOIN pg_catalog.pg_attribute a ON (
 a.attrelid=c.oid AND
 a.attnum=d.refobjsubid)
WHERE d.classid='pg_catalog.pg_class'::pg_catalog.regclass
 AND d.refclassid='pg_catalog.pg_class'::pg_catalog.regclass
 AND d.objid='%d'
 AND d.deptype IN ('a', 'i')`, oid))
	if len(res.Rows) != 0 {
		t.Fatalf("got %v", res.Rows)
	}
}

// TestPsqlShowView: psql 17's \sv <view>, verbatim (N-090). It strips
// the check-option entries from c.reloptions with two array_remove
// calls, and failed with "function array_remove(text[], unknown) does
// not exist" before bytdb had the function. A view's reloptions are
// NULL here, so the options and the check option are NULL and psql
// prints CREATE OR REPLACE VIEW with the stored body.
func TestPsqlShowView(t *testing.T) {
	d := openDB(t)
	seedCatalog(t, d)
	exec(t, d, `create view adults as select id, name from users where age >= 18`)
	res := exec(t, d, `SELECT 'adults'::pg_catalog.regclass::pg_catalog.oid`)
	oid := res.Rows[0][0].(int64)
	res = exec(t, d, fmt.Sprintf(`SELECT nspname, relname, relkind, pg_catalog.pg_get_viewdef(c.oid, true), pg_catalog.array_remove(pg_catalog.array_remove(c.reloptions,'check_option=local'),'check_option=cascaded') AS reloptions, CASE WHEN 'check_option=local' = ANY (c.reloptions) THEN 'LOCAL'::text WHEN 'check_option=cascaded' = ANY (c.reloptions) THEN 'CASCADED'::text ELSE NULL END AS checkoption FROM pg_catalog.pg_class c LEFT JOIN pg_catalog.pg_namespace n ON c.relnamespace = n.oid WHERE c.oid = %d`, oid))
	want := [][]any{{"public", "adults", "v", "select id, name from users where age >= 18", nil, nil}}
	if !reflect.DeepEqual(res.Rows, want) {
		t.Fatalf("got %#v", res.Rows)
	}
	if !reflect.DeepEqual(res.Cols, []string{"nspname", "relname", "relkind", "pg_get_viewdef", "reloptions", "checkoption"}) {
		t.Fatalf("cols %v", res.Cols)
	}
}

// TestPsqlCatalogLists runs psql 17's catalog query for each
// meta-command in testdata/psql17_catalog_lists.sql (N-091): \df \da
// \dT+ \dD \do \dC \dc \dL \dF* \dy \dRs \des \dew \det \deu \drds \dl
// \ddp \dX \dd \dO \dA* \lo_list and their + forms, and (N-110) \dP+
// \dA+ \dconfig+. Each failed on a
// missing catalog, column or function: pg_proc, pg_type.typrelid,
// tableoid, getdatabaseencoding(), format(), pg_options_to_table, a
// pg_catalog-qualified string_agg, and more. They list object kinds
// bytdb has none of, so each must answer psql's column headers and no
// rows, and its Describe must agree with what it returns (the prepared
// path pgx-based tools take).
func TestPsqlCatalogLists(t *testing.T) {
	data, err := os.ReadFile("testdata/psql17_catalog_lists.sql")
	if err != nil {
		t.Fatal(err)
	}
	d := openDB(t)
	seedCatalog(t, d)
	exec(t, d, `create view adults as select id, name from users where age >= 18`)
	exec(t, d, `create sequence s`)

	type block struct {
		cmd  string
		cols []string
		sql  strings.Builder
		// rows are the rows the listing must return, in order (@row);
		// has, rows it must include (@has). With neither, it must
		// return none.
		rows, has []string
	}
	var blocks []*block
	for _, line := range strings.Split(string(data), "\n") {
		switch {
		case strings.HasPrefix(line, "-- @cmd "):
			blocks = append(blocks, &block{cmd: strings.TrimPrefix(line, "-- @cmd ")})
		case strings.HasPrefix(line, "-- @cols "):
			blocks[len(blocks)-1].cols = strings.Split(strings.TrimPrefix(line, "-- @cols "), "|")
		case strings.HasPrefix(line, "-- @row "):
			blocks[len(blocks)-1].rows = append(blocks[len(blocks)-1].rows, strings.TrimPrefix(line, "-- @row "))
		case strings.HasPrefix(line, "-- @has "):
			blocks[len(blocks)-1].has = append(blocks[len(blocks)-1].has, strings.TrimPrefix(line, "-- @has "))
		case len(blocks) > 0:
			blocks[len(blocks)-1].sql.WriteString(line + "\n")
		}
	}
	// rowLine renders a row as the directives spell it: cells joined by
	// "|", NULL as <nil>.
	rowLine := func(r []any) string {
		cells := make([]string, len(r))
		for i, v := range r {
			cells[i] = fmt.Sprint(v)
		}
		return strings.Join(cells, "|")
	}
	if len(blocks) < 50 {
		t.Fatalf("parsed %d blocks; the file has 59", len(blocks))
	}
	for _, b := range blocks {
		q := strings.TrimSpace(b.sql.String())
		res, err := d.Exec(q)
		if err != nil {
			t.Errorf("%s: %v", b.cmd, err)
			continue
		}
		if !reflect.DeepEqual(res.Cols, b.cols) {
			t.Errorf("%s: cols %q, want %q", b.cmd, res.Cols, b.cols)
		}
		got := make([]string, len(res.Rows))
		for i, r := range res.Rows {
			got[i] = rowLine(r)
		}
		switch {
		case b.rows != nil:
			if !slices.Equal(got, b.rows) {
				t.Errorf("%s: rows\n%s\nwant\n%s", b.cmd, strings.Join(got, "\n"), strings.Join(b.rows, "\n"))
			}
		case b.has != nil:
			for _, h := range b.has {
				if !slices.Contains(got, h) {
					t.Errorf("%s: no row %s among %d", b.cmd, h, len(got))
				}
			}
		case len(got) != 0:
			t.Errorf("%s: rows %v, want none", b.cmd, res.Rows)
		}
		if info := describe(t, d, q); !reflect.DeepEqual(info.Cols, res.Cols) ||
			!reflect.DeepEqual(info.Types, res.Types) {
			t.Errorf("%s: Describe %q %q, Exec %q %q", b.cmd, info.Cols, info.Types, res.Cols, res.Types)
		}
	}
}

// \dT and \dTS run the same query, \dT with pg_catalog hidden. Every
// bytdb type is a base type in pg_catalog, so \dT is empty, as on a
// fresh Postgres database, and \dTS / \dT <pattern> list the types.
// text[] is left out because it is text's array type (typelem and
// typarray link the two), which is how Postgres keeps _int4 off the
// list beside int4.
const psqlListTypes = `SELECT n.nspname as "Schema",
  pg_catalog.format_type(t.oid, NULL) AS "Name",
  pg_catalog.obj_description(t.oid, 'pg_type') as "Description"
FROM pg_catalog.pg_type t
     LEFT JOIN pg_catalog.pg_namespace n ON n.oid = t.typnamespace
WHERE (t.typrelid = 0 OR (SELECT c.relkind = 'c' FROM pg_catalog.pg_class c WHERE c.oid = t.typrelid))
  AND NOT EXISTS(SELECT 1 FROM pg_catalog.pg_type el WHERE el.oid = t.typelem AND el.typarray = t.oid)
%s  AND pg_catalog.pg_type_is_visible(t.oid)
ORDER BY 1, 2;`

func TestPsqlListTypes(t *testing.T) {
	d := openDB(t)
	// \dT: user types only.
	res := exec(t, d, fmt.Sprintf(psqlListTypes, `      AND n.nspname <> 'pg_catalog'
      AND n.nspname <> 'information_schema'
`))
	if len(res.Rows) != 0 {
		t.Fatalf("\\dT got %v", res.Rows)
	}
	// \dT int*: the pattern matches typname or the formatted name.
	res = exec(t, d, fmt.Sprintf(psqlListTypes, `  AND (t.typname OPERATOR(pg_catalog.~) '^(int.*)$' COLLATE pg_catalog.default
        OR pg_catalog.format_type(t.oid, NULL) OPERATOR(pg_catalog.~) '^(int.*)$' COLLATE pg_catalog.default)
`))
	want := [][]any{
		{"pg_catalog", "bigint", nil}, {"pg_catalog", "integer", nil},
		{"pg_catalog", "interval", nil}, {"pg_catalog", "smallint", nil},
	}
	if !reflect.DeepEqual(res.Rows, want) {
		t.Fatalf("\\dT int* got %v", res.Rows)
	}
	// \dTS: every type but text[].
	res = exec(t, d, fmt.Sprintf(psqlListTypes, ""))
	var names []string
	for _, r := range res.Rows {
		names = append(names, r[1].(string))
	}
	all := exec(t, d, `select count(*) from pg_type`).Rows[0][0].(int64)
	if int64(len(names)) != all-1 || slices.Contains(names, "text[]") || !slices.Contains(names, "text") {
		t.Fatalf("\\dTS listed %d of %d types: %v", len(names), all, names)
	}
}

// TestPsqlTableoid: the catalogs psql joins pg_description through
// carry tableoid, holding the catalog's own oid as Postgres's system
// column does, so classoid = x.tableoid compares the right numbers.
func TestPsqlTableoid(t *testing.T) {
	d := openDB(t)
	seedCatalog(t, d)
	res := exec(t, d, `select
  (select min(tableoid) from pg_class) = 'pg_catalog.pg_class'::regclass,
  (select max(tableoid) from pg_class) = 1259,
  (select min(tableoid) from pg_type) = 'pg_type'::regclass::oid,
  (select min(tableoid) from pg_constraint) = 'pg_constraint'::regclass,
  'pg_catalog.pg_proc'::regclass::oid, 'pg_language'::regclass::oid`)
	if !reflect.DeepEqual(res.Rows, [][]any{{true, true, true, true, int64(1255), int64(2612)}}) {
		t.Fatalf("got %v", res.Rows)
	}
}

// TestPgCatalogQualifiedAggregates: pg_catalog.string_agg(...) in
// psql's \dAf read as an unknown scalar function, and
// pg_catalog.count(*) was a syntax error: the qualifier only dropped on
// the generic function-call path, after the aggregate, window and
// special-form checks had looked for a bare name (N-091).
func TestPgCatalogQualifiedAggregates(t *testing.T) {
	d := openDB(t)
	seedCatalog(t, d)
	exec(t, d, `insert into users values (1, 'ann', 30), (2, 'bob', 40)`)
	res := exec(t, d, `select pg_catalog.count(*), pg_catalog.count(distinct name),
  pg_catalog.sum(age), pg_catalog.max(name),
  pg_catalog.string_agg(name, ', ' order by name desc), pg_catalog.array_agg(id order by id),
  pg_catalog.substring('hello' from 2 for 3)
from users`)
	want := [][]any{{int64(2), int64(2), int64(70), "bob", "bob, ann", "{1,2}", "ell"}}
	if !reflect.DeepEqual(res.Rows, want) {
		t.Fatalf("got %v", res.Rows)
	}
	res = exec(t, d, `select id, pg_catalog.row_number() over (order by id desc), pg_catalog.sum(age) over () from users order by id`)
	if !reflect.DeepEqual(res.Rows, [][]any{{int64(1), int64(2), int64(70)}, {int64(2), int64(1), int64(70)}}) {
		t.Fatalf("window got %v", res.Rows)
	}
}

// TestPgOptionsToTable: the composite set function psql's foreign-data
// listings run over option arrays, expanded into one column call per
// output column (compositeSRFs).
func TestPgOptionsToTable(t *testing.T) {
	d := openDB(t)
	res := exec(t, d, `select * from pg_catalog.pg_options_to_table('{fillfactor=70,autovacuum_enabled,x=a=b}') o`)
	want := [][]any{{"fillfactor", "70"}, {"autovacuum_enabled", nil}, {"x", "a=b"}}
	if !reflect.DeepEqual(res.Rows, want) || !reflect.DeepEqual(res.Cols, []string{"option_name", "option_value"}) {
		t.Fatalf("got %v %v", res.Cols, res.Rows)
	}
	// NULL options (every reloptions here): no rows. The correlated form
	// psql writes under a CASE.
	res = exec(t, d, `select array(select quote_ident(option_name) || ' ' || quote_literal(option_value)
  from pg_options_to_table(c.reloptions)) from pg_class c limit 1`)
	if len(res.Rows) > 0 && res.Rows[0][0] != "{}" {
		t.Fatalf("got %v", res.Rows)
	}
	if _, err := d.Exec(`select * from pg_options_to_table(5)`); err == nil ||
		!strings.Contains(err.Error(), "pg_options_to_table(bigint) does not exist") {
		t.Fatalf("err %v", err)
	}
}
