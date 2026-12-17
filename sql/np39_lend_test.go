package sql

// Regression tests for NP-39 (neon-relia-perf Phase 5): scans lend their
// rows — every row decoded into one reused slice — to consumers that
// only read them. A lending bug does not fail loudly: a consumer that
// keeps a lent slice sees it overwritten by a later row, so the answer
// silently changes. The tests therefore run the same statements with
// lending on and off and require identical answers, over every shape
// that keeps or reads rows: plain and top-N SELECTs, set-returning
// select lists, aggregates, every join form, subqueries, windows,
// virtual tables and DML.

import (
	"fmt"
	"strings"
	"testing"
)

// np39Setup builds the dataset the lending tests share. The extra
// column is added after half the rows exist and then set on every third
// row, so a scan meets columns that are absent from the stored value
// (NULL), stored NULL and stored non-NULL, in every order: a reused
// slice that kept a slot from the row before would show a value where
// the answer has NULL.
func np39Setup(t *testing.T, d *DB) {
	t.Helper()
	for _, q := range []string{
		`create table o (id int primary key, cust int not null, amount float, status text, note text)`,
		`create index o_cust on o (cust)`,
		`create index o_status on o (status desc, amount)`,
		`create table c (id int primary key, name text, region int)`,
	} {
		exec(t, d, q)
	}
	for i := 1; i <= 30; i++ {
		exec(t, d, fmt.Sprintf(`insert into o values (%d, %d, %d.25, 's%d', 'note %d')`, i, 1+i%5, (i*37)%61, i%3, i))
	}
	exec(t, d, `alter table o add column extra text`)
	for i := 31; i <= 60; i++ {
		exec(t, d, fmt.Sprintf(`insert into o values (%d, %d, %d.25, 's%d', 'note %d', null)`, i, 1+i%5, (i*37)%61, i%3, i))
	}
	exec(t, d, `update o set extra = 'x' || id where id % 3 = 0`)
	for i := 1; i <= 5; i++ {
		exec(t, d, fmt.Sprintf(`insert into c values (%d, 'c%d', %d)`, i, i, i%2))
	}
}

// np39Queries are read-only statements, one per row-keeping or
// row-reading shape the executor has.
var np39Queries = []string{
	// Single-step SELECTs keep their rows: lent scan rows are copied as
	// the WHERE passes them.
	`select * from o order by id`,
	`select id, extra from o where extra is null or id % 2 = 0 order by id`,
	`select id, note, extra from o where cust in (1, 3) order by id`, // IN-list probes share one slice
	`select id, extra from o where id in (3, 9, 27, 31, 81) order by id`,
	`select * from o where status = 's1' order by amount desc, id`,
	`select id, status, extra from o where status > 's0' order by status desc, amount`,
	`select id, extra from o where id > 25 and id < 40`,
	// Top-N copies only what it keeps, with and without expressions.
	`select id, amount from o order by amount desc, id limit 5`,
	`select id, extra from o order by extra nulls first, id limit 7`,
	`select id, extra from o order by extra desc nulls last, id limit 9`,
	`select id, amount * 2, upper(note), extra from o order by 2 desc, id limit 4`,
	`select id from o order by note limit 3 offset 5`,
	`select o.id, c.name, o.extra from o join c on c.id = o.cust order by o.amount desc, o.id limit 5`,
	`select id, extra from o where cust = 2 order by amount, id limit 3`,
	// Set-returning select lists copy every row they expand.
	`select id, generate_series(1, 2) from o order by id limit 6`,
	`select id, extra, unnest(array[1, 2]) from o where id < 4 or id > 57 order by id, 3`,
	// Aggregates read their rows and keep values.
	`select count(*), sum(amount), count(extra), string_agg(extra, ',' order by id) from o`,
	`select cust, string_agg(note, '|' order by amount desc, id), array_agg(extra order by id) from o group by cust order by cust`,
	`select status, min(note), max(extra), count(distinct cust) from o group by status order by status`,
	`select cust, count(*) from o where extra is not null group by cust having count(*) > 1 order by 1`,
	`select extra, count(*) from o group by extra order by extra nulls first`,
	`select cust, count(*), sum(count(*)) over () from o group by cust order by cust`,
	// Joins: the first step passes through, later steps are copied into
	// fresh combined rows, a hash step copies what it holds, and an
	// inner step reuses its slice across outer rows.
	`select o.id, c.name from o join c on c.id = o.cust where o.amount > 20 order by o.id`,
	`select o.id, c.name from o join c on c.region = o.cust order by 1, 2`,
	`select c.name, o.id, o.extra from c left join o on o.cust = c.id and o.extra is not null order by 1, 2`,
	`select a.id, b.id, b.extra from o a join o b on b.cust = a.cust and b.id < a.id where a.id < 12 order by 1, 2`,
	`select count(*), count(b.extra) from o a join o b on b.cust = a.cust`,
	`select a.id, b.note from o a, o b where a.id = b.id + 1 and a.id < 6 order by 1`,
	`select c.name, count(o.id) from c left join o on o.cust = c.id group by c.name order by 1`,
	`select a.extra, b.extra from o a join o b on b.status = a.status and b.id = a.id + 3 where a.id < 20 order by a.id`,
	// Subqueries, correlated and not.
	`select id, (select name from c where c.id = o.cust) from o order by id limit 8`,
	`select id from o where exists (select 1 from o o2 where o2.cust = o.cust and o2.id > o.id and o2.extra is not null) order by id`,
	`select id, (select count(*) from o o2 where o2.cust = o.cust and o2.amount < o.amount) from o order by id`,
	`select id from o where cust = any (select region from c) order by id`,
	`select array(select note from o o2 where o2.cust = 2 order by 1)`,
	`select id from o where amount > (select avg(amount) from o) order by id`,
	`select (select distinct status from o o2 where o2.id = o.id) from o order by 1 limit 3`,
	`select id, (select max(o2.extra) from o o2 where o2.cust = o.cust) from o order by id`,
	`select id from o where extra in (select extra from o o2 where o2.id < 30) order by id`,
	// Windows copy the rows they keep.
	`select id, row_number() over (partition by cust order by amount desc, id), lag(extra) over (order by id) from o order by id`,
	`select id, first_value(extra) over (partition by status order by id) from o order by id`,
	// Virtual tables (shared rows), CTEs, derived tables, set operations.
	`select relname from pg_class where relname in ('o', 'c', 'o_cust') order by 1`,
	`select count(*) from pg_attribute a join pg_class c on c.oid = a.attrelid where c.relname = 'o'`,
	`with x as (select * from o where cust = 1) select id, extra from x order by id`,
	`select count(*), max(note), max(extra) from (select * from o where extra is null) s`,
	`select distinct cust, extra from o where id > 40 order by 1, 2`,
	`select extra from o where id < 10 union select name from c order by 1`,
	`select extra from o where id < 13 union all select extra from o where id > 50 order by 1 nulls first`,
	// N-123: combinations past the first step are lent too (each step's
	// reused combined-row slice), to readers and to keepers, through
	// nested loops, hash joins, three steps, a WHERE that rejects most
	// combinations, LEFT JOIN NULL extension, a lateral subquery, and a
	// correlated subquery whose own join runs once per outer row.
	`select o.id, c.name from o join c on c.id = o.cust order by o.id`,
	`select o.id, c.name, x.note from o join c on c.id = o.cust join o x on x.id = o.id + 1 where x.extra is null order by 1`,
	`select count(*), sum(c.region), max(o.note) from o join c on c.name = 'c' || o.cust`,
	`select c.name, o.id from c left join o on o.cust = c.id and o.id < 4 order by 1, 2`,
	`select o.id, s.n from o, lateral (select count(*) n from c where c.id <= o.cust) s where o.id < 8 order by 1`,
	`select c.id, (select count(*) from o join c c2 on c2.id = o.cust where o.cust = c.id and c2.region = c.region) from c order by 1`,
	`select o.status, count(*), max(c.name) from o join c on c.region = o.cust % 2 group by o.status order by 1`,
	`select o.id, c.name from o join c on c.id = o.cust order by c.name, o.id limit 5`,
}

// np39DML are statements that change the data, run in order after the
// queries; their RETURNING output and the final table contents are part
// of the answer.
var np39DML = []string{
	`update o set note = note || '!' where extra is not null`,
	`update o set amount = c.region from c where c.id = o.cust and o.id < 10`,
	`update o set extra = (select max(o2.note) from o o2 where o2.cust = o.cust) where id % 7 = 0`,
	`delete from o using c where c.id = o.cust and c.name = 'c3' returning o.id, o.extra`,
	`insert into o (id, cust, amount, status, note) select id + 1000, cust, amount, status, note from o where id < 6`,
	`delete from o where id > 1000 and id % 2 = 0 returning *`,
	`create unique index c_region on c (region, id)`,
	`create table ch (id int primary key, ono int references o (id))`,
	`insert into ch values (1, 1), (2, 4), (3, 59)`,
	`delete from o where id = 4 or id = 5`, // ch's row 2 references 4: the FK probe refuses
	`select * from o order by id`,
	`select * from c order by id`,
	`select * from ch order by id`,
}

// TestNP39LendingDoesNotChangeAnswers runs every statement on two fresh
// databases, one with lending on and one with it off, and compares.
func TestNP39LendingDoesNotChangeAnswers(t *testing.T) {
	run := func(lend bool) []string {
		lendRows = lend
		defer func() { lendRows = true }()
		d := openDB(t)
		np39Setup(t, d)
		var out []string
		for _, q := range np39Queries {
			out = append(out, fmt.Sprint(exec(t, d, q).Rows))
		}
		for _, q := range np39DML {
			res, err := d.Exec(q)
			if err != nil {
				// An error is an answer too (the FK refusal above).
				out = append(out, "error: "+err.Error())
				continue
			}
			out = append(out, fmt.Sprint(res.RowsAffected, res.Rows))
		}
		return out
	}
	on, off := run(true), run(false)
	stmts := append(append([]string{}, np39Queries...), np39DML...)
	for i, q := range stmts {
		if on[i] != off[i] {
			t.Errorf("%s\n lending on  %s\n lending off %s", q, on[i], off[i])
		}
	}
	// The FK statements really ran: the comparison above would pass
	// just as well if both sides had failed the insert, or silently
	// deleted the referenced row.
	for i, q := range stmts {
		got := on[i]
		switch q {
		case `insert into ch values (1, 1), (2, 4), (3, 59)`:
			if strings.HasPrefix(got, "error:") {
				t.Fatalf("%s: %s", q, got)
			}
		case `delete from o where id = 4 or id = 5`:
			if !strings.HasPrefix(got, "error:") {
				t.Fatalf("delete of a referenced row: %s", got)
			}
		}
	}
}

// TestNP39LentScanAllocs pins the allocation the lending removes: one
// slice per scanned row that nothing keeps. Every row's other values
// are small ints (Go boxes ints below 256 without allocating) or masked
// away, so the slice is the only per-row allocation, and lending off
// is exactly the old behavior (lendRows). Per statement, lending adds
// two allocations back: the reused slice and the run's slot for it.
//
//	aggregate / lent join:   saves a slice per scanned row
//	filtered SELECT:         per rejected row (kept rows are copied)
//	top-N:                   per row that never makes the heap, and the
//	                         ones that make it late reuse a loser's slice
func TestNP39LentScanAllocs(t *testing.T) {
	d := openDB(t)
	exec(t, d, `create table a (id int primary key, n int, s text)`)
	const n = 2000
	for i := 0; i < n; i += 500 {
		q := "insert into a values "
		for j := i; j < i+500; j++ {
			if j > i {
				q += ","
			}
			q += fmt.Sprintf("(%d, %d, 's%d')", j, j%200, j)
		}
		exec(t, d, q)
	}
	allocs := func(q string, lend bool) float64 {
		lendRows = lend
		defer func() { lendRows = true }()
		exec(t, d, q) // warm caches (parse, catalog)
		return testing.AllocsPerRun(5, func() {
			if _, err := d.Exec(q); err != nil {
				t.Fatal(err)
			}
		})
	}
	for _, c := range []struct {
		q     string
		saved float64 // at least this many fewer allocations with lending
	}{
		{`select count(*), sum(n) from a`, n - 2},
		{`select max(n) from a where n > 100`, n - 2},
		// n = j % 200, so n = 7 matches 10 rows, each copied as it is
		// kept; the other 1,990 are rejected without a slice.
		{`select id, n from a where n = 7`, n - 10 - 2},
		// Five copies fill the heap; every later winner reuses the slice
		// of the row it displaces.
		{`select id, n from a order by n desc, id limit 5`, n - 5 - 2},
		// The inner side is a point get per outer row: a fresh row,
		// neither lent nor copied, so only the outer scan saves.
		{`select count(*) from a x join a y on y.id = x.id + 1 where x.n = 3`, n - 2},
	} {
		// A few allocations of slack: whole statements run here, and
		// under -race the detector's instrumentation allocates on its own
		// schedule (one extra was seen). The claim is one per row of
		// 2,000, which 8 cannot fake.
		const slack = 8
		on, off := allocs(c.q, true), allocs(c.q, false)
		if off-on < c.saved-slack {
			t.Errorf("%s: %v allocs lent, %v not: saved %v, want at least %v", c.q, on, off, off-on, c.saved)
		}
	}
}
