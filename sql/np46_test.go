package sql

// NP-46: caches, catalog builds and multicore scaling. Each change keeps
// every answer, so each test compares the new path with the old one or
// with an independent statement of the same fact:
//
//	block DB          a full copy of the session's DB (cat and parses
//	                  included), field by field
//	catalog in block  memo hits inside a block, and rows built from the
//	                  latest catalog, not the block's snapshot
//	static catalogs   built once, shared, independent of the DB
//	pg_indexes        each indexdef against pg_get_indexdef(oid)
//	pg_settings       each setting against current_setting(name)
//	checks, defaults  descDerivedOn=false (parse per statement), across
//	                  DDL that changes them, and the shared trees stay
//	                  pristine under concurrent writers (-race)
//	view bodies       served from the parse cache, trees pristine
//	parse cache       hits take no lock and make no allocation

import (
	"fmt"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/rohanthewiz/bytdb"
)

// --- 1. the block's DB ---

// TestNP46BlockDBCarriesSessionState: after BEGIN, the block's DB is
// the session's DB with the transaction threaded in, every other field
// equal. The field-by-field construction it replaces dropped cat and
// parses; comparing every field catches a field added later too.
func TestNP46BlockDBCarriesSessionState(t *testing.T) {
	d := openDB(t)
	s := d.NewSession()
	defer s.Close()
	if _, err := s.Exec(`begin`); err != nil {
		t.Fatal(err)
	}
	if s.sdb == nil || s.sdb.tx == nil {
		t.Fatal("no block DB after BEGIN")
	}
	a, b := reflect.ValueOf(s.db).Elem(), reflect.ValueOf(s.sdb).Elem()
	for i := range a.NumField() {
		name := a.Type().Field(i).Name
		if name == "tx" {
			continue
		}
		fa, fb := a.Field(i), b.Field(i)
		var same bool
		switch fa.Kind() {
		case reflect.Pointer, reflect.Map, reflect.Func, reflect.Chan, reflect.UnsafePointer:
			same = fa.Pointer() == fb.Pointer()
		case reflect.Bool:
			same = fa.Bool() == fb.Bool()
		case reflect.Interface:
			same = fa.IsNil() == fb.IsNil() && (fa.IsNil() || fa.Elem().Pointer() == fb.Elem().Pointer())
		default:
			t.Fatalf("field %s: kind %s not compared; extend the test", name, fa.Kind())
		}
		if !same {
			t.Errorf("block DB field %s differs from the session's", name)
		}
	}
	if s.sdb.cat == nil || s.sdb.parses == nil {
		t.Fatal("block DB lost the shared caches")
	}
}

// TestNP46CatalogMemoInBlock: a catalog table read twice inside a block
// is built once (the same rows), and its answer matches autocommit's.
func TestNP46CatalogMemoInBlock(t *testing.T) {
	d := openDB(t)
	for i := range 5 {
		exec(t, d, fmt.Sprintf(`create table c%d (id int primary key, v text)`, i))
	}
	want := exec(t, d, `select table_name, column_name from information_schema.columns where table_schema = 'public' order by 1, 2`)
	s := d.NewSession()
	defer s.Close()
	if _, err := s.Exec(`begin`); err != nil {
		t.Fatal(err)
	}
	st := sysLookup("information_schema.columns")
	r1, r2 := s.sdb.sysRows(st), s.sdb.sysRows(st)
	if len(r1) == 0 || &r1[0] != &r2[0] {
		t.Fatal("a block rebuilt information_schema.columns instead of reading the memo")
	}
	got, err := s.Exec(`select table_name, column_name from information_schema.columns where table_schema = 'public' order by 1, 2`)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got.Rows, want.Rows) {
		t.Fatalf("in block %v, autocommit %v", got.Rows, want.Rows)
	}
}

// TestNP46BlockCatalogFollowsLatest: once blocks read the shared memo,
// a block whose snapshot predates another session's DDL builds the rows
// for the new version. They must be the latest catalog's, as that
// version says, for the block and for every session that reads them
// after it: a column added under a view, and a view over a table the
// snapshot lacks. (The memo build clears tx; view shapes would hold
// even without that, since describeSelect reads the latest catalog.)
func TestNP46BlockCatalogFollowsLatest(t *testing.T) {
	d := openDB(t)
	exec(t, d, `create table bt (id int primary key, x int)`)
	exec(t, d, `create view bv as select * from bt`)
	cols := `select column_name from information_schema.columns where table_name = 'bv' order by ordinal_position`
	exec(t, d, cols) // memoized at this version

	a := d.NewSession()
	defer a.Close()
	if _, err := a.Exec(`begin read only`); err != nil {
		t.Fatal(err)
	}
	if _, err := a.Exec(`select count(*) from bt`); err != nil { // the snapshot is taken
		t.Fatal(err)
	}
	// Another session's DDL: a column added under bv, and a view over a
	// table the block's snapshot does not have. Typed in the snapshot,
	// bv2's body fails (no bt2), and the view would be stored with no
	// columns.
	exec(t, d, `alter table bt add column z int`)
	exec(t, d, `create table bt2 (k int primary key, w text)`)
	exec(t, d, `create view bv2 as select * from bt2`)

	cols2 := strings.Replace(cols, "'bv'", "'bv2'", 1)
	inBlock, err := a.Exec(cols2) // the first build at the new version
	if err != nil {
		t.Fatal(err)
	}
	inBlock1, err := a.Exec(cols)
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		q       string
		inBlock *Result
		want    [][]any
	}{
		{cols2, inBlock, [][]any{{"k"}, {"w"}}},
		{cols, inBlock1, [][]any{{"id"}, {"x"}, {"z"}}},
	} {
		if after := exec(t, d, c.q); !reflect.DeepEqual(after.Rows, c.want) {
			t.Errorf("autocommit after the block's build reads %v, want %v (the block's snapshot reached the memo)", after.Rows, c.want)
		}
		if !reflect.DeepEqual(c.inBlock.Rows, c.want) {
			t.Errorf("the block reads %v, want the latest catalog's %v", c.inBlock.Rows, c.want)
		}
	}
	if _, err := a.Exec(`commit`); err != nil {
		t.Fatal(err)
	}
}

// --- 2. static catalogs ---

// TestNP46StaticCatalogs: every static table builds with a nil DB (its
// rows cannot depend on one), equals a fresh build, is built once and
// shared, and is not also memoized per version.
func TestNP46StaticCatalogs(t *testing.T) {
	d := openDB(t)
	exec(t, d, `create table st1 (id int primary key)`)
	n := 0
	for name, st := range sysTables {
		if !st.static {
			continue
		}
		n++
		if st.byVersion {
			t.Errorf("%s is both static and byVersion", name)
		}
		if st.rows == nil {
			t.Errorf("%s is static but has no rows", name)
			continue
		}
		fresh := st.rows(nil) // panics if the builder reads the DB
		shared := d.sysRows(st)
		if !reflect.DeepEqual(fresh, shared) && !(len(fresh) == 0 && len(shared) == 0) {
			t.Errorf("%s: shared rows differ from a fresh build", name)
		}
		if len(shared) > 0 && &d.sysRows(st)[0] != &shared[0] {
			t.Errorf("%s: rebuilt on the second lookup", name)
		}
		// Another DB gets the same slice.
		other := openDB(t)
		if len(shared) > 0 && &other.sysRows(st)[0] != &shared[0] {
			t.Errorf("%s: not shared across DBs", name)
		}
	}
	if n != 12 {
		t.Errorf("%d static tables, want 12 (update the test when adding one)", n)
	}
	// The queries drivers send read the same answers as before.
	for _, q := range []string{
		`select typname from pg_type where oid = 1700`,
		`select count(*) > 900 from pg_proc`,
		`select nspname from pg_namespace order by oid`,
		`select count(*) > 0 from pg_description`,
	} {
		r := exec(t, d, q)
		if len(r.Rows) == 0 {
			t.Errorf("%s: no rows", q)
		}
	}
}

// --- 3. pg_indexes and pg_settings ---

// TestNP46PgIndexesMatchesIndexdef: each pg_indexes row's definition is
// pg_get_indexdef's for that index (indexdef by oid, the code pg_indexes
// called before), over unique, descending, multi-column, quoted and
// primary-key indexes, and the per-column form still names the column.
func TestNP46PgIndexesMatchesIndexdef(t *testing.T) {
	d := openDB(t)
	for _, q := range []string{
		`create table ia (id int primary key, a text, b int, "Odd Col" text)`,
		`create index ia_a on ia (a)`,
		`create unique index ia_ab on ia (a, b desc)`,
		`create index "Ia Odd" on ia ("Odd Col" desc, id)`,
		`create table "Ib" (k1 int, k2 text, v int, primary key (k2, k1))`,
		`create unique index ib_v on "Ib" (v)`,
		`alter table ia add constraint ia_b_key unique (b)`,
	} {
		exec(t, d, q)
	}
	rows := exec(t, d, `select tablename, indexname, indexdef from pg_indexes order by 1, 2`).Rows
	if len(rows) != 7 {
		t.Fatalf("%d pg_indexes rows, want 7: %v", len(rows), rows)
	}
	for _, desc := range d.userDescs() {
		check := func(name string, oid int64) {
			var got any
			for _, r := range rows {
				if r[0] == desc.Name && r[1] == name {
					got = r[2]
				}
			}
			if want := indexdef(d, oid, 0); got != want {
				t.Errorf("%s.%s: pg_indexes %v, pg_get_indexdef %v", desc.Name, name, got, want)
			}
		}
		check(bytdb.PKConstraintName(desc.Name), indexOID(desc.ID, 0))
		for _, ix := range desc.Indexes {
			check(ix.Name, indexOID(desc.ID, ix.ID))
		}
	}
	want := map[string]string{
		"ia_ab":   `CREATE UNIQUE INDEX ia_ab ON public.ia USING btree (a, b DESC)`,
		"Ia Odd":  `CREATE INDEX "Ia Odd" ON public.ia USING btree ("Odd Col" DESC, id)`,
		"Ib_pkey": `CREATE UNIQUE INDEX "Ib_pkey" ON public."Ib" USING btree (k2, k1)`,
	}
	for _, r := range rows {
		if w, ok := want[r[1].(string)]; ok && r[2] != w {
			t.Errorf("%s: %v, want %s", r[1], r[2], w)
		}
	}
	// pg_get_indexdef(oid, n, true): the n-th key column as an
	// identifier, quoted when it needs to be, as in Postgres (N-141).
	r := exec(t, d, `select pg_get_indexdef(c.oid, 1, true), pg_get_indexdef(c.oid, 2, true), pg_get_indexdef(c.oid, 3, true)
		from pg_class c where c.relname = 'Ia Odd'`)
	if got := fmt.Sprint(r.Rows); got != `[["Odd Col" id ]]` {
		t.Errorf("per-column forms: %s", got)
	}
}

// TestNP46PgSettingsMatchesSettingValue: each pg_settings row's value is
// current_setting's, in a session with SET values, in and out of a
// block (the live parameters change inside one), and on a bare DB.
func TestNP46PgSettingsMatchesSettingValue(t *testing.T) {
	d := openDB(t)
	compare := func(label string, run func(string) (*Result, error)) {
		t.Helper()
		res, err := run(`select name, setting from pg_settings`)
		if err != nil {
			t.Fatal(err)
		}
		if len(res.Rows) < 10 {
			t.Fatalf("%s: %d settings", label, len(res.Rows))
		}
		for _, row := range res.Rows {
			cur, err := run(fmt.Sprintf(`select current_setting('%s')`, row[0]))
			if err != nil {
				t.Fatal(err)
			}
			if cur.Rows[0][0] != row[1] {
				t.Errorf("%s: pg_settings %s = %v, current_setting %v", label, row[0], row[1], cur.Rows[0][0])
			}
		}
	}
	compare("bare DB", func(q string) (*Result, error) { return d.Exec(q) })
	s := d.NewSession()
	defer s.Close()
	for _, q := range []string{
		`set application_name = 'np46'`, `set statement_timeout = '7s'`,
		`set default_transaction_isolation = 'repeatable read'`, `set myapp.flag = 'yes'`,
	} {
		if _, err := s.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	compare("session", func(q string) (*Result, error) { return s.Exec(q) })
	if _, err := s.Exec(`begin isolation level serializable read only`); err != nil {
		t.Fatal(err)
	}
	compare("block", func(q string) (*Result, error) { return s.Exec(q) })
	r, err := s.Exec(`select setting from pg_settings where name = 'transaction_read_only'`)
	if err != nil || len(r.Rows) != 1 || r.Rows[0][0] != "on" {
		t.Fatalf("transaction_read_only in a read-only block: %v %v", r, err)
	}
	if _, err := s.Exec(`commit`); err != nil {
		t.Fatal(err)
	}
}

// --- 4. checks and defaults per descriptor ---

// np46DML is a write workload over checks and defaults of every kind,
// with DDL between statements that changes them (each DDL publishes a
// new descriptor, so the cache must miss).
var np46DML = []string{
	`create table dk (id int primary key,
		qty int not null default 1 check (qty > 0),
		price numeric(6,2) default 9.999 check (price >= 0),
		status text default 'new' check (status in ('new', 'paid', 'void')),
		day date default '2024-01-02' check (day >= '2000-01-01'),
		span interval default '1 day 2 hours',
		doc jsonb default '{"b": 1, "a": [1, 2.50]}',
		flag boolean default true,
		ratio float default 0.5,
		cash money default 3,
		note varchar(5) default 'n/a',
		tag citext default 'x')`,
	`insert into dk (id) values (1)`,
	`insert into dk (id, qty) values (2, 5), (3, 7)`,
	`insert into dk values (4, default, default, 'paid')`,
	`insert into dk (id, qty) values (5, 0)`,
	`insert into dk (id, status) values (6, 'lost')`,
	`insert into dk (id, day) values (7, '1999-12-31')`,
	`insert into dk (id, price) values (8, -1)`,
	`insert into dk (id) values (1) on conflict (id) do update set qty = dk.qty + 10 returning id, qty`,
	`insert into dk (id) values (1) on conflict (id) do update set qty = -1`,
	`update dk set qty = qty * 2 where id <= 3 returning id, qty, price`,
	`update dk set qty = 0 where id = 2`,
	`update dk set status = default, price = default where id = 4 returning status, price`,
	`alter table dk alter column qty set default 42`,
	`insert into dk (id) values (10) returning qty`,
	`alter table dk add constraint dk_qty_small check (qty < 100)`,
	`insert into dk (id, qty) values (11, 150)`,
	`insert into dk (id) values (12) returning qty`,
	`alter table dk drop constraint dk_qty_small`,
	`insert into dk (id, qty) values (13, 150) returning qty`,
	`alter table dk alter column status drop default`,
	`insert into dk (id) values (14) returning status`,
	`alter table dk add column extra int default 7`,
	`alter table dk add constraint dk_extra check (extra <> 8)`,
	`insert into dk (id, extra) values (15, 8)`,
	`insert into dk (id) values (16) returning extra`,
	`alter table dk drop constraint dk_extra`,
	`alter table dk rename column extra to extra2`,
	`insert into dk (id) values (17) returning extra2`,
	`alter table dk drop column extra2`,
	`insert into dk (id) values (18)`,
	`select * from dk order by id`,
}

// TestNP46ChecksDefaultsMatchPerStatement: the workload on two databases,
// one with the per-descriptor cache and one parsing per statement as
// before NP-46: every result and every error is the same.
func TestNP46ChecksDefaultsMatchPerStatement(t *testing.T) {
	run := func(cache bool) []string {
		descDerivedOn = cache
		defer func() { descDerivedOn = true }()
		d := openDB(t)
		var out []string
		for _, q := range np46DML {
			res, err := d.Exec(q)
			if err != nil {
				out = append(out, "ERR "+err.Error())
				continue
			}
			out = append(out, fmt.Sprintf("%v %v %d", res.Cols, res.Rows, res.RowsAffected))
		}
		return out
	}
	cached, perStmt := run(true), run(false)
	nerr := 0
	for i := range cached {
		if cached[i] != perStmt[i] {
			t.Errorf("%s\n cached:   %s\n per stmt: %s", np46DML[i], cached[i], perStmt[i])
		}
		if strings.HasPrefix(cached[i], "ERR ") {
			nerr++
		}
	}
	if nerr != 8 { // the workload's violations, so the checks really ran
		t.Errorf("%d statements failed, want 8:\n%s", nerr, strings.Join(cached, "\n"))
	}
}

// TestNP46ClockDefaultsPerStatement: now() and current_date stay per
// statement (one instant for a multi-row insert, a new one for the next
// statement), gen_random_uuid() per row, and cachedDefaults equals
// columnDefaults for every literal kind.
func TestNP46ClockDefaultsPerStatement(t *testing.T) {
	d := openDB(t)
	exec(t, d, `create table ck2 (id int primary key, at timestamp default now(), d date default current_date,
		u uuid default gen_random_uuid(), n int default 5, s text default 'x')`)
	exec(t, d, `insert into ck2 (id) values (1), (2)`)
	time.Sleep(3 * time.Millisecond)
	exec(t, d, `insert into ck2 (id) values (3)`)
	r := exec(t, d, `select at, u from ck2 order by id`).Rows
	if r[0][0] != r[1][0] {
		t.Errorf("one statement's rows took different now(): %v %v", r[0][0], r[1][0])
	}
	if r[1][0] == r[2][0] {
		t.Errorf("two statements shared one now(): %v", r[2][0])
	}
	if fmt.Sprint(r[0][1]) == fmt.Sprint(r[1][1]) {
		t.Error("two rows drew one uuid")
	}
	desc := d.e.TableShared("ck2")
	got, err := cachedDefaults(desc)
	if err != nil {
		t.Fatal(err)
	}
	want, _ := columnDefaults(desc)
	for i, c := range desc.Columns {
		switch c.Name {
		case "at", "d":
			if got[i] == nil {
				t.Errorf("%s: clock default not filled", c.Name)
			}
		case "u":
			if f, ok := got[i].(*ExFunc); !ok || f.Name != "gen_random_uuid" {
				t.Errorf("u: %#v", got[i])
			}
		default:
			if !reflect.DeepEqual(got[i], want[i]) {
				t.Errorf("%s: cached %#v, per statement %#v", c.Name, got[i], want[i])
			}
		}
	}
	// Only the clock columns are rebuilt; the uuid marker is shared.
	if dd := derivedFor(desc); fmt.Sprint(dd.perStmt) != "[1 2]" {
		t.Errorf("per-statement ordinals %v, want [1 2]", dd.perStmt)
	}
	// Mutable values are never shared.
	for _, v := range []any{[]byte{1}, []string{"a"}, map[string]int{}, struct{}{}} {
		if shareableDefault(v) {
			t.Errorf("%T is shareable", v)
		}
	}
	for _, v := range []any{nil, int64(1), 1.5, true, "s", time.Now(), bytdb.JSONB(`{}`),
		bytdb.CIText("c"), bytdb.Interval{}, &ExFunc{}} {
		if !shareableDefault(v) {
			t.Errorf("%T is not shareable", v)
		}
	}
}

// TestNP46CachedChecksStayPristine: eight writers insert and update rows
// that pass and fail the cached checks at once (run with -race); every
// outcome is right, and the cached trees still equal a fresh parse.
func TestNP46CachedChecksStayPristine(t *testing.T) {
	e, err := bytdb.Open(filepath.Join(t.TempDir(), "t.db"), bytdb.WithConcurrentWrites())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { e.Close() })
	d := New(e)
	exec(t, d, `create table pk3 (id int primary key, a int default 3 check (a > 0 and a < 1000),
		s text default 'ok' check (s like 'o%'), day date default '2024-05-01' check (day > '2001-01-01'))`)
	var wg sync.WaitGroup
	errs := make(chan error, 8)
	for g := range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range 100 {
				id := g*1000 + i
				bad := i%3 == 0
				q := fmt.Sprintf(`insert into pk3 (id) values (%d)`, id)
				if bad {
					q = fmt.Sprintf(`insert into pk3 (id, a) values (%d, -%d)`, id, i+1)
				}
				_, err := d.Exec(q)
				if bad != (err != nil) {
					errs <- fmt.Errorf("%s: %v", q, err)
					return
				}
				if !bad {
					if _, err := d.Exec(fmt.Sprintf(`update pk3 set s = 'x' where id = %d`, id)); err == nil {
						errs <- fmt.Errorf("update to s = 'x' passed the check")
						return
					}
				}
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}
	if n := exec(t, d, `select count(*) from pk3`).Rows[0][0]; n != int64(8*66) {
		t.Fatalf("%v rows, want %d", n, 8*66)
	}
	desc := d.e.TableShared("pk3")
	cached, err := cachedChecks(desc)
	if err != nil {
		t.Fatal(err)
	}
	fresh, err := tableChecks(desc)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(cached, fresh) {
		t.Fatal("evaluation modified the cached check trees")
	}
}

// TestNP46HitsDoNotAllocate: the per-statement lookups cost no
// allocation once cached.
func TestNP46HitsDoNotAllocate(t *testing.T) {
	d := openDB(t)
	exec(t, d, `create table ha (id int primary key, a int default 1 check (a > 0), s text default 'x')`)
	desc := d.e.TableShared("ha")
	q := `select id from ha where a = $1`
	exec(t, d, `select id from ha where a = 1`)
	if _, _, err := d.parses.parse(q); err != nil {
		t.Fatal(err)
	}
	cachedChecks(desc)
	cachedDefaults(desc)
	for name, f := range map[string]func(){
		"checks":      func() { cachedChecks(desc) },
		"defaults":    func() { cachedDefaults(desc) },
		"parse cache": func() { d.parses.parse(q) },
	} {
		if n := testing.AllocsPerRun(200, f); n != 0 {
			t.Errorf("%s hit: %.1f allocations", name, n)
		}
	}
}

// --- 5. view bodies through the parse cache ---

// TestNP46ViewTreesStayPristine: views read every way that parses their
// text (SELECT, EXPLAIN, Describe, the catalog's view shapes, a
// sequence-writing check) come from the parse cache, and their cached
// trees still equal a fresh parse afterwards.
func TestNP46ViewTreesStayPristine(t *testing.T) {
	d := openDB(t)
	for _, q := range []string{
		`create table vb (id int primary key, a int, s text)`,
		`insert into vb values (1, 10, 'x'), (2, 20, 'y'), (3, 30, 'x')`,
		`create view v1 as select id, a * 2 as a2, upper(s) as us from vb where a > 5`,
		`create view v2 as with c as (select s, sum(a) as t from vb group by s) select s, t, rank() over (order by t desc) as r from c`,
		`create view v3 as select v1.id, v1.a2, (select count(*) from vb where vb.a < v1.a2) as n from v1 union all select 0, 0, 0`,
		`create view v4 as select id, case when a in (10, 30) then 'odd' else 'even' end as k from vb where s like 'x%' or id = $$2$$::int`,
	} {
		exec(t, d, q)
	}
	for range 3 {
		for _, q := range []string{
			`select * from v1 order by id`,
			`select * from v2 order by r, s`,
			`select * from v3 order by id`,
			`select * from v4 order by id`,
			`select count(*) from v3 join v1 on v1.id = v3.id`,
			`explain select * from v3`,
			`select column_name from information_schema.columns where table_name in ('v1', 'v2', 'v3', 'v4')`,
		} {
			exec(t, d, q)
		}
		if _, err := d.Prepare(`select a2 from v1 where id = $1`); err != nil {
			t.Fatal(err)
		}
	}
	for _, vd := range d.e.Views() {
		ent, ok := d.parses.get(vd.Query)
		if !ok {
			t.Errorf("view %s's text is not in the parse cache", vd.Name)
			continue
		}
		fresh, err := Parse(vd.Query)
		if err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(ent.st, fresh) {
			t.Errorf("reading view %s modified its cached tree", vd.Name)
		}
	}
}

// TestNP46ViewBodiesParsedOnce: once cached, a view's text is not parsed
// again by any path that reads it (materializeView, viewsWriteSequences,
// staticView for typing, Describe and the catalog).
func TestNP46ViewBodiesParsedOnce(t *testing.T) {
	d := openDB(t)
	for _, q := range []string{
		`create table vp (id int primary key, a int)`,
		`insert into vp values (1, 1), (2, 2)`,
		`create view vp1 as select id, a + 1 as b from vp`,
		`create view vp2 as select id, b * 2 as c from vp1`,
	} {
		exec(t, d, q)
	}
	reads := []string{
		`select * from vp2 order by id`,
		`select count(*) from vp1 join vp2 using (id)`,
		`explain select * from vp2`,
		`select column_name from information_schema.columns where table_name = 'vp2'`,
	}
	for _, q := range reads { // warm the cache
		exec(t, d, q)
	}
	texts := map[string]bool{}
	for _, vd := range d.e.Views() {
		texts[vd.Query] = true
	}
	parsed := 0
	parseHook = func(src string) {
		if texts[src] {
			parsed++
		}
	}
	defer func() { parseHook = nil }()
	for range 3 {
		for _, q := range reads {
			exec(t, d, q)
		}
		if _, err := d.Prepare(`select c from vp2 where id = $1`); err != nil {
			t.Fatal(err)
		}
		s := d.NewSession()
		if _, err := s.Exec(`begin`); err != nil {
			t.Fatal(err)
		}
		if _, err := s.Exec(`select * from vp2`); err != nil {
			t.Fatal(err)
		}
		s.Exec(`commit`)
		s.Close()
	}
	if parsed != 0 {
		t.Fatalf("view texts parsed %d times after the cache was warm", parsed)
	}
}

// TestNP46ParseCacheOneTreePerText: sessions that miss on one text at
// once each parse it, and all of them return the tree stored first.
func TestNP46ParseCacheOneTreePerText(t *testing.T) {
	c := newParseCache()
	const workers = 8
	for round := range 200 {
		q := fmt.Sprintf("select %d, 'round'", round)
		trees := make([]Statement, workers)
		start := make(chan struct{})
		var wg sync.WaitGroup
		for w := range workers {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				trees[w] = cachedParse(c, q)
			}()
		}
		close(start)
		wg.Wait()
		for w := 1; w < workers; w++ {
			if trees[w] != trees[0] {
				t.Fatalf("round %d: concurrent misses returned different trees for one text", round)
			}
		}
	}
}

// TestNP46MutableDefaultsNotShared: a default whose coerced value is a
// []byte is built per statement, so no two statements hold one slice.
// The descriptor is built by hand, in the form CREATE TABLE stores since
// N-140 (before it, such a default was stored as null).
func TestNP46MutableDefaultsNotShared(t *testing.T) {
	desc := &bytdb.TableDesc{Name: "mb", Columns: []bytdb.Column{
		{Name: "id", Type: bytdb.TInt},
		{Name: "b", Type: bytdb.TBytes, Default: `'\x0102'`},
		{Name: "u", Type: bytdb.TUUID, Default: `'00000000-0000-4000-8000-000000000001'`},
		{Name: "n", Type: bytdb.TInt, Default: `5`},
	}}
	want, err := columnDefaults(desc)
	if err != nil {
		t.Fatal(err)
	}
	a, err := cachedDefaults(desc)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := cachedDefaults(desc)
	if !reflect.DeepEqual(a, want) {
		t.Fatalf("cached %#v, per statement %#v", a, want)
	}
	mutable := 0
	for i := range a {
		x, ok1 := a[i].([]byte)
		y, ok2 := b[i].([]byte)
		if ok1 && ok2 {
			mutable++
			if &x[0] == &y[0] {
				t.Errorf("%s: two statements share one []byte", desc.Columns[i].Name)
			}
		}
	}
	if mutable == 0 {
		t.Fatalf("no []byte default to test: %#v", a)
	}
}
