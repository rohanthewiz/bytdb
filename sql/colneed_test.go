package sql

// Deep-look D-39: SELECT scans decode only the columns the statement
// names. A column the name walk missed would read as NULL, so every
// query here runs with the masks on and off and must agree.

import (
	"fmt"
	"slices"
	"testing"

	"github.com/rohanthewiz/bytdb"
)

func TestColumnMasksDoNotChangeAnswers(t *testing.T) {
	d := openDB(t)
	for _, q := range []string{
		`create table o (id int primary key, cust int not null, amount float, status text, note text, doc jsonb)`,
		`create index o_cust on o (cust)`,
		`create index o_status on o (status desc, amount)`,
		`create table c (id int primary key, name text, region int)`,
		`create view vo as select id, note, status from o`,
	} {
		exec(t, d, q)
	}
	for i := 1; i <= 40; i++ {
		exec(t, d, fmt.Sprintf(`insert into o values (%d, %d, %d.25, 's%d', 'note %d', '{"k": %d}')`, i, 1+i%5, i, i%3, i, i%4))
	}
	for i := 1; i <= 5; i++ {
		exec(t, d, fmt.Sprintf(`insert into c values (%d, 'c%d', %d)`, i, i, i%2))
	}
	queries := []string{
		`select count(*), sum(amount) from o`,
		`select count(note) from o`,
		`select * from o order by id limit 3`,
		`select o.* from o join c on c.id = o.cust where c.region = 1 order by o.id`,
		`select id from o where status = 's1' order by amount desc`,
		`select id, status from o where cust in (2, 3) order by id`,
		`select id from o order by note limit 4`,
		`select status, count(*), max(amount) from o group by status order by status`,
		`select status, sum(amount) from o group by 1 having count(note) > 2 order by 1`,
		`select id, row_number() over (partition by status order by amount desc) from o order by id`,
		`select id, sum(amount) over (order by note) from o order by id`,
		`select id from o where exists (select 1 from c where c.id = o.cust and c.name = 'c2') order by id`,
		`select id, (select name from c where c.id = o.cust) from o order by id limit 5`,
		`select id from o where amount > (select avg(amount) from o o2 where o2.cust = o.cust) order by id`,
		`select note from vo where id = 7`,
		`select count(*) from vo where status = 's2'`,
		`with x as (select * from o where cust = 1) select id, note from x order by id`,
		`with x as (select id, note from o) select count(*) from x where note like 'note 1%'`,
		`select cust from o where id < 5 union select region from c order by 1`,
		`select doc->>'k', count(*) from o group by 1 order by 1`,
		`select c.name, sum(o.amount) from c join o on o.cust = c.id group by c.name order by c.name`,
		`select c.name, o.note from c left join o on o.cust = c.id and o.id < 3 order by c.name, o.note`,
		`select distinct status from o order by status`,
		`select id from o where note = 'note 9' or status = 's0' order by id`,
		`select id from o order by status desc, amount limit 5`,
		`select max(note), min(doc::text) from o`,
		// NP-38: none of these names the primary key, so the scans skip
		// it (ScanOptions.MaskKey) — through the primary key, both
		// indexes (one descending), joins on non-key columns, grouping,
		// windows, subqueries and set operations.
		`select cust, amount from o where cust = 3 order by amount`,
		`select count(*) from o where cust = 2`,
		`select status, amount from o where status > 's0' order by status desc, amount`,
		`select amount from o where amount between 10 and 20 order by amount`,
		`select note from o order by note limit 3`,
		`select distinct cust from o order by 1`,
		`select cust, max(amount), count(note) from o group by cust order by cust`,
		`select amount, row_number() over (partition by cust order by amount) from o order by amount limit 6`,
		`select o.amount, c.name from o join c on c.region = o.cust order by 1, 2`,
		`select c.name from c left join o on o.cust = c.region and o.amount > 30 order by 1`,
		`select (select max(amount) from o where o.cust = c.region) from c order by 1`,
		`select cust from o where amount > 30 union all select region from c order by 1`,
		`select doc->>'k' from o where cust = 1 order by 1`,
		`select name, region from c order by name`,
		// N-146: the inner side of these is a primary-key get, which
		// now takes the step's mask and decodes into the step's slot.
		`select o.id, c.region from o join c on c.id = o.cust order by o.id`,
		`select sum(c.region), count(*) from o join c on c.id = o.cust where o.amount > 5`,
		`select o.id, c.name from o left join c on c.id = o.cust + 3 order by o.id`,
		`select o.note, x.status from o join o x on x.id = o.id + 1 where o.id < 6 order by o.note`,
		`select id, (select region from c where c.id = o.cust) from o order by id limit 7`,
		`select c.name, o.amount from o join c on c.id = o.cust where c.id in (1, 2) order by 1, 2`,
		`select o.id, c.* from o join c on c.id = o.cust where o.id < 4 order by o.id`,
		// N-117: references resolve by level and qualifier, so these
		// collide on names on purpose. Self-joins and aliases that
		// shadow table names:
		`select count(*) from o join c on c.id = o.cust`,
		`select o.id, x.note from o join o x on x.cust = o.cust where o.id < 3 order by 1, 2`,
		`select c.id, o.name from o c join c o on o.id = c.cust order by 1`,
		`select x.note from o x where x.cust = (select max(o.cust) from o where o.id = x.id) order by 1`,
		// Correlated subqueries reading an outer column, qualified or bare,
		// and an inner level that claims the name first:
		`select id from o where exists (select 1 from c where c.id = o.id) order by 1`,
		`select note from o where exists (select 1 from c o where o.id = 3) order by 1`,
		`select id from o where exists (select 1 from c where c.id = cust and region = 1) order by 1`,
		`select note from o where exists (select 1 from c where id = 2) order by 1`,
		`select note from o where cust in (select id from c where id < 3) order by 1`,
		`select note from o where cust in (select id from (select id from c) d where d.id > 3) order by 1`,
		`select note, (select count(*) from c where c.region = o.id % 2) from o order by 1`,
		// A FROM function's arguments see only the enclosing queries:
		// id here is o.id, though c (the subquery's own) has an id too.
		`select count(*) from o where exists (select 1 from generate_series(1, id) g, c where c.id = g and c.region = 0)`,
		`select o.note, s.n from o, lateral (select c.name n from c where c.id = o.cust) s order by 1, 2`,
		`select o.note, s.n from o, lateral (select name n from c where id = o.cust) s order by 1, 2`,
		// Union arms, windows and grouping by qualified names:
		`select o.cust from o where o.id < 4 union select c.id from c order by 1`,
		`select o.note, rank() over (partition by o.cust order by o.amount) from o join c on c.id = o.cust order by 1`,
		`select o.cust, count(c.name) from o join c on c.id = o.cust group by o.cust order by 1`,
		`select note from o join c using (id) order by 1`,
		`with w as (select id, region from c) select o.note from o join w on w.id = o.cust order by 1`,
		// N-167: a column read only by a derived table inside a
		// subquery, where the scan is not the statement's own body's.
		`select 'x', 1 union all select o.note, (select s from (select o.amount s) e)::int from o order by 1, 2`,
		`with w as (select id, (select s from (select o.note s) e) s from o) select * from w order by 1`,
		`select * from (select id, (select s from (select t from (select o.note t) f) e(s)) s from o) q order by 1`,
		`select id, (select sum((select s from (select o.amount s) e)::int) from o where o.cust = c.id) from c order by 1`,
		`select id, array(select (select s from (select o.note s) e) from o where o.cust = c.id order by o.id) from c order by 1`,
		`select id, 7 in (select (select s from (select o.amount s) e)::int from o) from c order by 1`,
		`select c.id, l.m from c, lateral (select max((select s from (select o.note s) e)) m from o where o.cust = c.id) l order by 1`,
	}
	run := func(masks bool) []string {
		useColumnMasks = masks
		defer func() { useColumnMasks = true }()
		out := make([]string, len(queries))
		for i, q := range queries {
			out[i] = fmt.Sprint(exec(t, d, q).Rows)
		}
		return out
	}
	with, without := run(true), run(false)
	for i, q := range queries {
		if with[i] != without[i] {
			t.Errorf("%s\n with masks    %s\n without masks %s", q, with[i], without[i])
		}
	}
	// And the masks do engage: an aggregate over one column decodes
	// nothing else.
	if got := masksOf(t, d, `select sum(amount) from o`, FromItem{Table: "o"}); got[0] != "[false false true false false false]" {
		t.Fatalf("mask for sum(amount) = %v", got)
	}
	// A statement that names every column but the key still gets a mask
	// (NP-38): skipping only the key is worth it now that the engine
	// honors it. Before, the mask was dropped as skipping nothing.
	if got := masksOf(t, d, `select name, region from c`, FromItem{Table: "c"}); got[0] != "[false true true]" {
		t.Fatalf("mask for name, region = %v", got)
	}

	// N-117: a qualified name marks only its own step, and a bare name a
	// subquery's own table claims marks nothing outside it. o's columns
	// are id, cust, amount, status, note, doc; c's are id, name, region.
	for _, c := range []struct {
		q     string
		items []FromItem
		want  []string // per step
	}{
		{`select count(*) from o join c on c.id = o.cust`,
			[]FromItem{{Table: "o"}, {Table: "c", Join: JoinInner}},
			[]string{"[false true false false false false]", "[true false false]"}},
		{`select count(*) from o where cust in (select id from c where id < 500)`,
			[]FromItem{{Table: "o"}},
			[]string{"[false true false false false false]"}},
		{`select count(*) from o x join o y on y.id = x.cust`,
			[]FromItem{{Table: "o", Alias: "x"}, {Table: "o", Alias: "y", Join: JoinInner}},
			[]string{"[false true false false false false]", "[true false false false false false]"}},
		// generate_series's id is o.id: the function cannot see c.
		{`select count(*) from o where exists (select 1 from generate_series(1, id) g, c where c.id = g)`,
			[]FromItem{{Table: "o"}},
			[]string{"[true false false false false false]"}},
	} {
		got := masksOf(t, d, c.q, c.items...)
		if !slices.Equal(got, c.want) {
			t.Errorf("%s: masks %v, want %v", c.q, got, c.want)
		}
	}
}

// masksOf plans items as a FROM, marks it with q (readColumnsOf, inside
// a read transaction as the executors do) and returns each step's mask.
func masksOf(t *testing.T, d *DB, q string, items ...FromItem) []string {
	t.Helper()
	fp, err := prepareFrom(d.lookup(d.e.TableShared), items, nil)
	if err != nil {
		t.Fatal(err)
	}
	st, err := Parse(q)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	if err := d.read(func(tx *bytdb.Txn) error {
		fp.readColumnsOf(st.(*Select), d, tx)
		for i := range fp.steps {
			out = append(out, fmt.Sprint(fp.steps[i].needCols()))
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	return out
}

// N-167: a derived table inside an expression subquery is a WITH entry of
// the statement, so only the statement's own body led the mask walk to
// what it reads. Any other query scanning a table whose column only such
// a derived table reads (a UNION arm, a WITH entry, a derived table, a
// subquery or LATERAL body) masked the column out and read it as NULL.
// Expectations are Postgres 17's (sql/difftest/corpus/9m).
func TestColumnMasksSeeDeferredDerivedTables(t *testing.T) {
	d := gsDB(t)
	for _, c := range []struct{ q, want string }{
		{`select 0, 2 union all select k, (select s from (select gs.n s) e)::int from gs order by 1`,
			"0 2 | 1 10 | 2 20 | 3 30 | 4 <nil>"},
		{`with c as (select k, (select s from (select gs.n s) e)::int s from gs) select * from c order by 1`,
			"1 10 | 2 20 | 3 30 | 4 <nil>"},
		{`select * from (select k, (select s from (select gs.n s) e)::int s from gs) q order by 1`,
			"1 10 | 2 20 | 3 30 | 4 <nil>"},
		// The subquery's own scan: grouped, a value set, a filter.
		{`select k, (select max((select s from (select gs2.y s) e)::int) from gs2 where gs2.x = gs.x) from gs order by 1`,
			"1 6 | 2 6 | 3 7 | 4 8"},
		{`select k, 7 in (select (select s from (select gs2.y s) e)::int from gs2) from gs order by 1`,
			"1 t | 2 t | 3 t | 4 t"},
		{`select k, (select count(*) from gs2 where (select s from (select gs2.y s) e)::int > 5 and gs2.x = gs.x) from gs order by 1`,
			"1 1 | 2 1 | 3 1 | 4 1"},
		{`select k, l.m from gs, lateral (select max((select s from (select gs2.y s) e)::int) m from gs2 where gs2.x = gs.x) l order by 1`,
			"1 6 | 2 6 | 3 7 | 4 8"},
		// A derived table in a derived table, and one two levels down.
		{`select 0, 2 union all select k, (select s from (select t from (select gs.n t) e1) e2(s))::int from gs order by 1`,
			"0 2 | 1 10 | 2 20 | 3 30 | 4 <nil>"},
		{`select 0, 2 union all select k, (select (select s from (select gs.n s) e))::int from gs order by 1`,
			"0 2 | 1 10 | 2 20 | 3 30 | 4 <nil>"},
	} {
		if got := srfText(exec(t, d, c.q)); got != c.want {
			t.Errorf("%s:\n got %s\nwant %s", c.q, got, c.want)
		}
	}
}
