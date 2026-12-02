package sql

// N-063, written identifiers: the lexer truncates any identifier over 63
// bytes, as Postgres's scanner does, with Postgres's NOTICE; and objects
// stored under longer names before that rule stay reachable by the
// truncated names SQL now produces.

import (
	"fmt"
	"strings"
	"testing"

	"github.com/rohanthewiz/bytdb"
)

// long pads prefix with x to n bytes: distinct prefixes keep distinct
// 63-byte truncations.
func long(prefix string, n int) string { return prefix + strings.Repeat("x", n-len(prefix)) }

func truncNotice(full string) string {
	return `identifier "` + full + `" will be truncated to "` + bytdb.TruncateIdent(full) + `"`
}

func TestLexerTruncatesIdentifiers(t *testing.T) {
	a70, a63 := strings.Repeat("a", 70), strings.Repeat("a", 63)
	e40 := strings.Repeat("é", 40) // 80 bytes; byte 63 falls inside the 32nd é
	cases := []struct {
		src, want, notice string
	}{
		{a70, a63, truncNotice(a70)},
		// Folded, then truncated: the notice shows the folded name.
		{strings.ToUpper(a70), a63, truncNotice(a70)},
		// Quoted: case kept, truncated all the same.
		{`"` + strings.Repeat("B", 70) + `"`, strings.Repeat("B", 63), truncNotice(strings.Repeat("B", 70))},
		// A doubled quote counts as the one byte it stands for.
		{`"` + strings.Repeat(`""`, 64) + `"`, strings.Repeat(`"`, 63), truncNotice(strings.Repeat(`"`, 64))},
		// UTF-8: the cut backs up to a character boundary, 62 bytes.
		{`"` + e40 + `"`, strings.Repeat("é", 31), truncNotice(e40)},
		// 63 bytes is the limit, not over it.
		{a63, a63, ""},
	}
	for _, c := range cases {
		toks, notices, err := lexNoticed(c.src)
		if err != nil {
			t.Fatalf("lex %q: %v", c.src, err)
		}
		if toks[0].text != c.want {
			t.Errorf("lex %.20q...: got %q (%d bytes), want %d bytes", c.src, toks[0].text, len(toks[0].text), len(c.want))
		}
		if got := strings.Join(notices, "\n"); got != c.notice {
			t.Errorf("lex %.20q...: notice %q, want %q", c.src, got, c.notice)
		}
	}

	// String constants, dollar-quoted bodies and comments are not
	// identifiers: nothing in them is truncated or noticed.
	s100 := strings.Repeat("s", 100)
	toks, notices, err := lexNoticed(`select '` + s100 + `', $$` + s100 + `$$ -- ` + s100)
	if err != nil {
		t.Fatal(err)
	}
	if toks[1].text != s100 || toks[3].text != s100 || len(notices) != 0 {
		t.Errorf("literals changed: %d, %d bytes, notices %v", len(toks[1].text), len(toks[3].text), notices)
	}

	// Two long identifiers raise two notices, in source order.
	b70 := strings.Repeat("b", 70)
	_, notices, _ = lexNoticed(`select ` + b70 + ` from ` + a70)
	if len(notices) != 2 || notices[0] != truncNotice(b70) || notices[1] != truncNotice(a70) {
		t.Errorf("notices: %q", notices)
	}
}

// A long name written twice is the same name twice, as in Postgres: the
// table is stored under 63 bytes and answers to the long spelling, to
// the 63-byte one, and in qualified column references.
func TestTruncatedNamesThroughSQL(t *testing.T) {
	d := openDB(t)
	tn, cn := long("tbl_", 70), long("col_", 70)
	t63, c63 := bytdb.TruncateIdent(tn), bytdb.TruncateIdent(cn)

	res := exec(t, d, `create table `+tn+` (id int primary key, `+cn+` text)`)
	if want := truncNotice(tn) + "\n" + truncNotice(cn); res.Notice != want {
		t.Errorf("create notice:\n got %q\nwant %q", res.Notice, want)
	}
	desc := d.e.TableShared(t63)
	if desc == nil || desc.Name != t63 || desc.Columns[1].Name != c63 {
		t.Fatalf("stored: %+v", desc)
	}
	exec(t, d, `insert into `+tn+` (id, `+cn+`) values (1, 'x')`)
	for _, q := range []string{
		`select ` + cn + ` from ` + tn,
		`select ` + c63 + ` from ` + t63,
		`select ` + tn + `.` + cn + ` from ` + tn,
		`select ` + t63 + `.` + cn + ` from ` + tn,
		`select "` + cn + `" from "` + tn + `"`,
	} {
		res := exec(t, d, q)
		if len(res.Rows) != 1 || res.Rows[0][0] != "x" {
			t.Errorf("%s: %v", q, res.Rows)
		}
		if res.Cols[0] != c63 {
			t.Errorf("%s: column named %q", q, res.Cols[0])
		}
	}
	// An alias is an identifier too.
	if res := exec(t, d, `select 1 as `+long("alias_", 80)); res.Cols[0] != bytdb.TruncateIdent(long("alias_", 80)) {
		t.Errorf("alias: %q", res.Cols[0])
	}
	// The catalog shows the stored name, as pg_class would.
	res = exec(t, d, `select relname from pg_class where relkind = 'r' and relname like 'tbl_%'`)
	if len(res.Rows) != 1 || res.Rows[0][0] != t63 {
		t.Errorf("pg_class: %v", res.Rows)
	}
	// A string argument naming a relation is truncated the same way.
	res = exec(t, d, `select '`+tn+`'::regclass::oid = '`+t63+`'::regclass::oid`)
	if res.Rows[0][0] != true {
		t.Errorf("regclass: %v", res.Rows)
	}
}

// The notices go with the statement text: DB.Exec and Session.Exec put
// them ahead of the Result's own notice, every time the text runs (the
// parse cache keeps them with the tree); a prepared Stmt reports them
// once, from Notice, and not from each execution.
func TestTruncationNoticePaths(t *testing.T) {
	d := openDB(t)
	tn := long("t_", 64)
	want := truncNotice(tn)
	exec(t, d, `create table t_short (id int primary key)`)

	// IF NOT EXISTS: the truncation notice comes first, then the skip.
	exec(t, d, `create table `+bytdb.TruncateIdent(tn)+` (id int primary key)`)
	res := exec(t, d, `create table if not exists `+tn+` (id int primary key)`)
	if res.Notice != want+"\n"+`relation "`+bytdb.TruncateIdent(tn)+`" already exists, skipping` {
		t.Errorf("if not exists: %q", res.Notice)
	}

	q := `select count(*) from ` + tn // a cacheable statement
	for i := range 2 {
		if res := exec(t, d, q); res.Notice != want {
			t.Errorf("exec %d: notice %q", i, res.Notice)
		}
	}
	s := d.NewSession()
	defer s.Close()
	if res, err := s.Exec(q); err != nil || res.Notice != want {
		t.Errorf("session: %v %q", err, res.Notice)
	}
	st, err := d.Prepare(q)
	if err != nil {
		t.Fatal(err)
	}
	if st.Notice() != want {
		t.Errorf("Stmt.Notice: %q", st.Notice())
	}
	if res, err := st.Exec(); err != nil || res.Notice != "" {
		t.Errorf("Stmt.Exec repeated the notice: %v %q", err, res.Notice)
	}
	if res := exec(t, d, `select count(*) from t_short`); res.Notice != "" {
		t.Errorf("short names noticed: %q", res.Notice)
	}
}

// Objects stored under names over 63 bytes before N-063 stay reachable,
// and behave, when SQL names them by the truncation the lexer now makes:
// reads, writes, CHECK and foreign-key enforcement, views, sequences,
// and the DDL that migrates them to short names.
func TestLegacyLongNamesStayReachable(t *testing.T) {
	d := openDB(t)
	lp, lt, lc := long("lparent_", 70), long("ltable_", 70), long("lcol_", 70)
	lk, lf, li := long("lcheck_", 70), long("lfkey_", 70), long("lindex_", 70)
	lv, ls := long("lview_", 70), long("lseq_", 70)

	// The pre-N-063 schema: every one of these names stored whole.
	testKeepLongIdents.Store(true)
	exec(t, d, `create table `+lp+` (id int primary key)`)
	exec(t, d, `create table `+lt+` (id int primary key, `+lc+` text, pid int,
		constraint `+lk+` check (`+lc+` <> 'bad'),
		constraint `+lf+` foreign key (pid) references `+lp+` (id))`)
	exec(t, d, `create index `+li+` on `+lt+` (`+lc+`)`)
	exec(t, d, `create view `+lv+` as select id, `+lc+` from `+lt)
	exec(t, d, `create sequence `+ls)
	exec(t, d, `insert into `+lp+` values (1), (2)`)
	exec(t, d, `insert into `+lt+` values (1, 'a', 1), (2, 'b', 2)`)
	testKeepLongIdents.Store(false)
	t.Cleanup(func() { testKeepLongIdents.Store(false) })
	if desc := d.e.TableShared(lt); desc == nil || desc.Columns[1].Name != lc {
		t.Fatal("legacy schema not stored whole")
	}

	// From here on SQL truncates. Both spellings reach the objects.
	for _, q := range []string{
		`select ` + lc + ` from ` + lt + ` order by id`,
		`select ` + lt + `.` + lc + ` from ` + lt + ` order by id`,
		`select ` + bytdb.TruncateIdent(lc) + ` from ` + bytdb.TruncateIdent(lt) + ` order by id`,
		`select ` + lc + ` from ` + lv + ` order by id`,
	} {
		res := exec(t, d, q)
		if len(res.Rows) != 2 || res.Rows[0][0] != "a" || res.Rows[1][0] != "b" {
			t.Errorf("%s: %v", q, res.Rows)
		}
	}
	if desc := d.e.Table(bytdb.TruncateIdent(lt)); desc == nil || desc.Name != lt {
		t.Errorf("Engine.Table by truncation: %+v", desc)
	}

	exec(t, d, `insert into `+lt+` (id, `+lc+`, pid) values (3, 'c', 1)`)
	exec(t, d, `update `+lt+` set `+lc+` = 'z' where id = 3`)
	if res := exec(t, d, `select `+lc+` from `+lt+` where `+lc+` = 'z'`); len(res.Rows) != 1 {
		t.Errorf("update/index read: %v", res.Rows)
	}

	// The stored CHECK text names the long column; re-lexed, it is
	// truncated and must still find it.
	if msg := execErr(t, d, `insert into `+lt+` values (4, 'bad', 1)`); !strings.Contains(msg, lk) {
		t.Errorf("check: %s", msg)
	}
	// Foreign keys, both directions: the parent's children are found by
	// its stored name, so a delete that would orphan them is refused.
	if msg := execErr(t, d, `insert into `+lt+` values (5, 'e', 9)`); !strings.Contains(msg, lf) {
		t.Errorf("fk insert: %s", msg)
	}
	if msg := execErr(t, d, `delete from `+lp+` where id = 2`); !strings.Contains(msg, lf) {
		t.Errorf("fk delete: %s", msg)
	}
	// Dropping a parent or a viewed table finds the dependents too.
	if msg := execErr(t, d, `drop table `+lp); !strings.Contains(msg, "depend") {
		t.Errorf("drop parent: %s", msg)
	}
	if msg := execErr(t, d, `drop table `+lt); !strings.Contains(msg, "depend") {
		t.Errorf("drop viewed table: %s", msg)
	}

	// A sequence named by a string, long or truncated.
	for i, q := range []string{`select nextval('` + ls + `')`, `select nextval('` + bytdb.TruncateIdent(ls) + `')`} {
		if res := exec(t, d, q); res.Rows[0][0] != int64(i+1) {
			t.Errorf("%s: %v", q, res.Rows)
		}
	}

	// A new object may not take a name a legacy one answers to: it would
	// shadow the old one for good.
	for _, q := range []string{
		`create table ` + lt + ` (id int primary key)`,
		`create view ` + lt + ` as select 1`,
		`create sequence ` + lv,
		`alter table ` + lt + ` add column ` + lc + ` int`,
		`create index ` + li + ` on ` + lt + ` (id)`,
		`alter table ` + lt + ` add constraint ` + lk + ` check (id > 0)`,
	} {
		if msg := execErr(t, d, q); !strings.Contains(msg, "already exists") {
			t.Errorf("%s: %s", q, msg)
		}
	}

	// Migrating: each object renamed (or dropped) by its truncated name.
	exec(t, d, `drop view `+lv)
	exec(t, d, `alter table `+lt+` drop constraint `+lk)
	exec(t, d, `alter index `+li+` rename to `+li)
	exec(t, d, `alter table `+lt+` rename column `+lc+` to `+lc)
	exec(t, d, `alter table `+lt+` rename to `+lt)
	exec(t, d, `alter table `+lt+` drop constraint `+lf)
	exec(t, d, `drop sequence `+ls)
	exec(t, d, `drop table `+lp)

	desc := d.e.TableShared(bytdb.TruncateIdent(lt))
	if desc == nil || desc.Name != bytdb.TruncateIdent(lt) || desc.Columns[1].Name != bytdb.TruncateIdent(lc) ||
		len(desc.Indexes) != 1 || desc.Indexes[0].Name != bytdb.TruncateIdent(li) || len(desc.Checks)+len(desc.ForeignKeys) != 0 {
		t.Fatalf("after migration: %+v", desc)
	}
	if d.e.TableShared(lp) != nil || d.e.View(lv) != nil || d.e.Sequence(ls) != nil {
		t.Error("dropped legacy objects remain")
	}
	if res := exec(t, d, `select `+lc+` from `+lt+` order by id`); len(res.Rows) != 3 {
		t.Errorf("after migration: %v", res.Rows)
	}
}

// A second long name sharing a legacy name's first 63 bytes is
// refused, even where names are kept whole (the Go API, or SQL before
// N-063): the two could not be told apart by any name the lexer now
// produces, so neither would be reachable. (The engine's tests cover
// how such a pair, built before the guard existed, resolves.)
func TestLegacyLongNamesNoAmbiguity(t *testing.T) {
	d := openDB(t)
	a, b := long("same_", 70)+"a", long("same_", 70)+"b"
	testKeepLongIdents.Store(true)
	t.Cleanup(func() { testKeepLongIdents.Store(false) })
	exec(t, d, `create table `+a+` (id int primary key)`)
	if msg := execErr(t, d, `create table `+b+` (id int primary key)`); !strings.Contains(msg, "already exists") {
		t.Errorf("ambiguous create: %s", msg)
	}
	exec(t, d, `create table b_short (id int primary key)`)
	if msg := execErr(t, d, `alter table b_short rename to `+b); !strings.Contains(msg, "already exists") {
		t.Errorf("ambiguous rename: %s", msg)
	}
}

// Differential: the same statements against a legacy long-named schema
// and a short-named twin must return the same rows. Each shape reaches
// the names a different way (masks, joins, subqueries, CTEs, windows,
// upsert targets, RETURNING, whole-row and star expansion), which is
// how a spot comparing a written name with a stored one by spelling
// shows up: a NULL column, a missed row, an error on one side only.
func TestLegacyLongNamesDifferential(t *testing.T) {
	type schema struct{ T, C, K, P string }
	legacy := schema{long("dt_", 70), long("dc_", 70), long("dk_", 70), long("dp_", 70)}
	short := schema{"dt", "dc", "dk", "dp"}
	d := openDB(t)
	build := func(s schema) {
		exec(t, d, `create table `+s.P+` (id int primary key, label text)`)
		exec(t, d, `create table `+s.T+` (id int primary key, `+s.C+` text, `+s.K+` int references `+s.P+` (id) on delete cascade)`)
		exec(t, d, `create index on `+s.T+` (`+s.C+`)`)
		exec(t, d, `insert into `+s.P+` values (1, 'one'), (2, 'two')`)
		exec(t, d, `insert into `+s.T+` values (1, 'a', 1), (2, 'b', 1), (3, 'b', 2), (4, null, 2)`)
	}
	testKeepLongIdents.Store(true)
	build(legacy)
	testKeepLongIdents.Store(false)
	t.Cleanup(func() { testKeepLongIdents.Store(false) })
	build(short)

	shapes := []string{
		`select {C} from {T} order by id`,
		`select * from {T} order by id`,
		`select {T}.* from {T} order by id`,
		`select x.{C}, p.label from {T} x join {P} p on p.id = x.{K} order by x.id`,
		`select {C}, count(*) from {T} group by {C} order by {C}`,
		`select {C}, count(*) from {T} group by 1 having count(*) > 1`,
		`select distinct {C} from {T} order by 1`,
		`select max({C}), min({T}.{C}) from {T}`,
		`select id from {T} where {C} = 'b' order by id`,
		`select id from {T} where {C} like 'a%'`,
		`select id from {T} where {C} is null`,
		`select id from {T} where id in (select id from {T} where {C} > 'a') order by 1`,
		`select id from {T} t where exists (select 1 from {P} where id = t.{K} and label = 'two') order by 1`,
		`select (select max({C}) from {T})`,
		`with w as (select {C} from {T}) select count({C}) from w`,
		`select {C} from (select {C}, id from {T}) s order by id`,
		`select {C}, row_number() over (partition by {K} order by id) from {T} order by id`,
		`select {C} from {T} order by {C} desc nulls last limit 1`,
		`select coalesce({C}, '-') || {K}::text from {T} order by id`,
		`select count(*) from information_schema.columns where table_name = '{T}'`,
		`insert into {T} values (10, 'q', 1) on conflict (id) do update set {C} = excluded.{C} returning {C}`,
		`insert into {T} values (10, 'r', 1) on conflict (id) do update set {C} = excluded.{C} returning {C}, id`,
		`update {T} set {C} = {C} || '!' where id = 1 returning {C}`,
		`update {T} set {K} = 2 where {C} = 'q' returning id`,
		`delete from {T} where id = 10 returning {C}`,
		`delete from {P} where id = 1`,
		`select id, {C} from {T} order by id`,
	}
	sub := func(q string, s schema) string {
		return strings.NewReplacer("{T}", s.T, "{C}", s.C, "{K}", s.K, "{P}", s.P).Replace(q)
	}
	for _, shape := range shapes {
		lr, lerr := d.Exec(sub(shape, legacy))
		sr, serr := d.Exec(sub(shape, short))
		if (lerr == nil) != (serr == nil) {
			t.Errorf("%s:\n legacy err %v\n  short err %v", shape, lerr, serr)
			continue
		}
		if lerr != nil {
			continue
		}
		if fmt.Sprint(lr.Rows) != fmt.Sprint(sr.Rows) || lr.RowsAffected != sr.RowsAffected {
			t.Errorf("%s:\n legacy %v (%d)\n  short %v (%d)", shape, lr.Rows, lr.RowsAffected, sr.Rows, sr.RowsAffected)
		}
	}
}

// The ALTER TABLE family, indexes, foreign keys and TRUNCATE on a
// legacy long-named table, each naming it (and its columns) by the
// truncation SQL now produces.
func TestLegacyLongNamesDDL(t *testing.T) {
	d := openDB(t)
	lt, lc, ln, ld := long("at_", 70), long("ac_", 70), long("an_", 70), long("ad_", 70)
	li := long("ai_", 70)
	testKeepLongIdents.Store(true)
	exec(t, d, `create table `+lt+` (id int primary key, `+lc+` text, `+ln+` int, `+ld+` int)`)
	exec(t, d, `create index `+li+` on `+lt+` (`+ln+`)`)
	exec(t, d, `insert into `+lt+` values (1, 'a', 1, 1)`)
	testKeepLongIdents.Store(false)
	t.Cleanup(func() { testKeepLongIdents.Store(false) })

	for _, q := range []string{
		`alter table ` + lt + ` alter column ` + lc + ` set default 'dflt'`,
		`insert into ` + lt + ` (id, ` + ln + `) values (2, 2)`,
		`alter table ` + lt + ` alter column ` + ln + ` set not null`,
		`alter table ` + lt + ` alter column ` + ln + ` drop not null`,
		`alter table ` + lt + ` alter column ` + ln + ` type bigint`,
		`alter table ` + lt + ` alter column ` + lc + ` drop default`,
		`alter table ` + lt + ` add column extra int default 7`,
		`alter table ` + lt + ` drop column ` + ld,
		`create index on ` + lt + ` (` + lc + `)`,
		`drop index ` + li,
		`create table child (id int primary key, ref int references ` + lt + `)`,
		`alter table child add constraint child_ref2 foreign key (id) references ` + lt + ` (id)`,
		`insert into child values (1, 1)`,
	} {
		exec(t, d, q)
	}
	res := exec(t, d, `select id, `+lc+`, `+ln+`, extra from `+lt+` order by id`)
	if fmt.Sprint(res.Rows) != "[[1 a 1 7] [2 dflt 2 7]]" {
		t.Errorf("rows: %v", res.Rows)
	}
	desc := d.e.TableShared(lt)
	if desc.ColIndex(ld) >= 0 || desc.Columns[desc.ColIndex(ln)].Type != "int" || desc.Index(li) != nil || len(desc.Indexes) != 1 {
		t.Errorf("descriptor after DDL: %+v", desc)
	}
	// The new foreign keys record the parent's stored name, so the parent
	// side finds them: a delete that would orphan a child is refused.
	if fk := d.e.TableShared("child").ForeignKeys; len(fk) != 2 || fk[0].RefTable != lt || fk[1].RefTable != lt {
		t.Errorf("child fks: %+v", fk)
	}
	if msg := execErr(t, d, `delete from `+lt+` where id = 1`); !strings.Contains(msg, "foreign key") {
		t.Errorf("fk delete: %s", msg)
	}
	if msg := execErr(t, d, `truncate `+lt); !strings.Contains(msg, "foreign key") {
		t.Errorf("truncate referenced: %s", msg)
	}
	exec(t, d, `drop table child`)
	exec(t, d, `truncate `+lt)
	if res := exec(t, d, `select count(*) from `+lt); res.Rows[0][0] != int64(0) {
		t.Errorf("truncate: %v", res.Rows)
	}
	exec(t, d, `drop table `+lt)
	if d.e.TableShared(lt) != nil {
		t.Error("drop table")
	}
}
