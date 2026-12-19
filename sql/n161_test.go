package sql

// N-161: EXPLAIN says "Index Only Scan" where the run reads its first
// scan's rows from the index entries alone, as Postgres labels a covered
// scan. The label comes from the executors' own predicates
// (fromPlan.firstCovered: coveredFirst for the SELECT executors, the
// any-order path's anyOrderFirst and planCovers for an order-free
// aggregate), over a FROM plan EXPLAIN sets up as execution does, with
// the statement's column analysis. These pin the rendered plans and
// check, statement by statement, that the label agrees with the scan
// the run starts (testScanHook, via scanModes).

import (
	"strings"
	"testing"
)

// TestN161ExplainIndexOnly: the plans, over n158DB's c (indexes c_a,
// c_k, c_sd on s desc, c_u unique, c_ak on (a, k); v in none).
func TestN161ExplainIndexOnly(t *testing.T) {
	d := n158DB(t)

	// The item's shapes: a range, read backward for ORDER BY ... DESC
	// LIMIT, an IN-list's probes, a descending index, a composite one.
	wantPlan(t, d, `explain select k from c where k between 100 and 200`,
		`Index Only Scan using c_k on c`,
		`  Index Cond: ((k >= 100) AND (k <= 200))`)
	// An index serves ORDER BY only over NOT NULL columns (c.k may
	// hold NULL, so its ORDER BY sorts): nn.k is one.
	exec(t, d, `create table nn (id int primary key, k int not null, v int)`)
	exec(t, d, `create index nn_k on nn (k)`)
	exec(t, d, `insert into nn select id, k, v from c where k is not null`)
	wantPlan(t, d, `explain select id, k from nn where k < 50 order by k desc limit 3`,
		`Limit`,
		`  ->  Index Only Scan Backward using nn_k on nn`,
		`        Index Cond: (k < 50)`)
	wantPlan(t, d, `explain select id, k from c where k < 50 order by k desc limit 3`,
		`Limit`,
		`  ->  Sort`,
		`        Sort Key: k DESC`,
		`        ->  Index Only Scan using c_k on c`,
		`              Index Cond: (k < 50)`)
	wantPlan(t, d, `explain select k from c where k in (5, 3, 9)`,
		`Index Only Scan using c_k on c`,
		`  Index Cond: (k = ANY (ARRAY[3, 5, 9]))`)
	wantPlan(t, d, `explain select s from c where s > 's-1000' order by s desc limit 5`,
		`Limit`,
		`  ->  Sort`,
		`        Sort Key: s DESC`,
		`        ->  Index Only Scan using c_sd on c`,
		`              Index Cond: (s > 's-1000')`)
	// A Filter over indexed columns is evaluated on the decoded entry.
	wantPlan(t, d, `explain select a, k from c where a = 1 and k > 500 and k % 2 = 0`,
		`Index Only Scan using c_ak on c`,
		`  Index Cond: ((a = 1) AND (k > 500))`,
		`  Filter: ((k % 2) = 0)`)

	// Not covered: a column outside the index, in the select list or a
	// filter; every column; the primary key (its entries are the rows);
	// an equality on a unique index, one row at most (uniqueLookup).
	wantPlan(t, d, `explain select k, v from c where k < 10`,
		`Index Scan using c_k on c`,
		`  Index Cond: (k < 10)`)
	wantPlan(t, d, `explain select k from c where k < 10 and v > 3`,
		`Index Scan using c_k on c`,
		`  Index Cond: (k < 10)`,
		`  Filter: (v > 3)`)
	wantPlan(t, d, `explain select * from c where k < 10`,
		`Index Scan using c_k on c`,
		`  Index Cond: (k < 10)`)
	wantPlan(t, d, `explain select id from c where id < 10`,
		`Index Scan using c_pkey on c`,
		`  Index Cond: (id < 10)`)
	wantPlan(t, d, `explain select u, id from c where u = 2900`,
		`Index Scan using c_u on c`,
		`  Index Cond: (u = 2900)`)
	// FOR UPDATE locks rows, so it reads them.
	wantPlan(t, d, `explain select k from c where k < 10 for update`,
		`Index Scan using c_k on c`,
		`  Index Cond: (k < 10)`)

	// Aggregates. An order-free one takes the engine's any-order scan,
	// which covers a one-row lookup too; an order-sensitive one runs the
	// SELECT executors' covered scan, which does not.
	wantPlan(t, d, `explain select count(*) from c where k < 5`,
		`Aggregate`,
		`  ->  Index Only Scan using c_k on c`,
		`        Index Cond: (k < 5)`)
	wantPlan(t, d, `explain select count(*) from c where u = 2900`,
		`Aggregate`,
		`  ->  Index Only Scan using c_u on c`,
		`        Index Cond: (u = 2900)`)
	wantPlan(t, d, `explain select string_agg(k::text, ',') from c where u = 2900`,
		`Aggregate`,
		`  ->  Index Scan using c_u on c`,
		`        Index Cond: (u = 2900)`)
	wantPlan(t, d, `explain select string_agg(k::text, ',') from c where k < 5`,
		`Aggregate`,
		`  ->  Index Only Scan using c_k on c`,
		`        Index Cond: (k < 5)`)
	wantPlan(t, d, `explain select a, count(*) from c where a between 1 and 3 group by a`,
		`HashAggregate`,
		`  Group Key: a`,
		`  ->  Index Only Scan using c_a on c`,
		`        Index Cond: ((a >= 1) AND (a <= 3))`)
	wantPlan(t, d, `explain select sum(v) from c where k < 5`,
		`Aggregate`,
		`  ->  Index Scan using c_k on c`,
		`        Index Cond: (k < 5)`)

	// Windows, DISTINCT, UNION arms, INSERT ... SELECT: each runs a
	// SELECT executor over its FROM.
	wantPlan(t, d, `explain select k, row_number() over () from c where k < 5`,
		`WindowAgg`,
		`  Window: row_number() OVER ()`,
		`  ->  Index Only Scan using c_k on c`,
		`        Index Cond: (k < 5)`)
	wantPlan(t, d, `explain select distinct a from c where a >= 0`,
		`Unique`,
		`  ->  Index Only Scan using c_a on c`,
		`        Index Cond: (a >= 0)`)
	wantPlan(t, d, `explain select k from c where k < 5 union all select v from c where k > 1490`,
		`Append`,
		`  ->  Index Only Scan using c_k on c`,
		`        Index Cond: (k < 5)`,
		`  ->  Index Scan using c_k on c`,
		`        Index Cond: (k > 1490)`)
	exec(t, d, `create table ks (k int primary key)`)
	wantPlan(t, d, `explain insert into ks select k from c where k < 5`,
		`Insert on ks`,
		`  ->  Index Only Scan using c_k on c`,
		`        Index Cond: (k < 5)`)

	// A join: its first step only. The inner c2 scan reads only
	// indexed columns too, but a later step fetches per outer row.
	wantPlan(t, d, `explain select c1.k, c2.a from c c1 join c c2 on c2.a = c1.k where c1.k < 20`,
		`Nested Loop`,
		`  ->  Index Only Scan using c_k on c c1`,
		`        Index Cond: (c1.k < 20)`,
		`  ->  Index Scan using c_a on c c2`,
		`        Index Cond: (c2.a = c1.k)`)

	// Writes fetch the rows they change.
	wantPlan(t, d, `explain delete from c where k < 5`,
		`Delete on c`,
		`  ->  Index Scan using c_k on c`,
		`        Index Cond: (k < 5)`)
	wantPlan(t, d, `explain update c set v = 1 from ks where c.k < 5 and ks.k = c.k`,
		`Update on c`,
		`  ->  Nested Loop`,
		`        ->  Index Scan using c_k on c`,
		`              Index Cond: (c.k < 5)`,
		`        ->  Point Get on ks`,
		`              Key: (ks.k = c.k)`)

	// With the SELECT executors' covered path off, a plain SELECT
	// fetches and says so; an order-free aggregate's scan is the
	// engine's choice, and still covered.
	setCoverSelects(t, false)
	wantPlan(t, d, `explain select k from c where k between 100 and 200`,
		`Index Scan using c_k on c`,
		`  Index Cond: ((k >= 100) AND (k <= 200))`)
	wantPlan(t, d, `explain select count(*) from c where k < 5`,
		`Aggregate`,
		`  ->  Index Only Scan using c_k on c`,
		`        Index Cond: (k < 5)`)
}

// TestN161ExplainAgreesWithRun: for each statement, EXPLAIN's first
// index scan says Index Only Scan exactly when the run's first scan
// reads index entries alone. scanModes reports "only" for the SELECT
// executors' covered scan and "ord" for a row-fetching one; an
// order-free aggregate's scan reports "any", whose coverage the engine
// decides per scan, so those rows state it (anyCovered).
func TestN161ExplainAgreesWithRun(t *testing.T) {
	d := n158DB(t)
	exec(t, d, `create table w (id int primary key, k int)`)
	exec(t, d, `create index w_k on w (k)`)
	exec(t, d, `insert into w select id, k from c`)
	exec(t, d, `create table nn (id int primary key, k int not null, v int)`)
	exec(t, d, `create index nn_k on nn (k)`)
	exec(t, d, `insert into nn select id, k, v from c where k is not null`)
	cases := []struct {
		q          string
		anyCovered bool // for an "any" scan: the engine covers it
	}{
		{q: `select k from c where k between 100 and 200`},
		{q: `select id, k from c where k < 50 order by k desc`},
		{q: `select id, k from c where k < 50 order by k desc limit 4`},
		{q: `select id, k from nn where k < 50 order by k desc limit 4`},
		{q: `select id, k from nn order by k limit 4`},
		{q: `select id, v from nn order by k desc limit 4`},
		{q: `select k from c where k in (5, 3, 9)`},
		{q: `select k from c where k in (5, 3, 9) order by k desc limit 2`},
		{q: `select s from c where s > 's-1000' order by s desc limit 5`},
		{q: `select u, id from c where u > 2900`},
		{q: `select u, id from c where u = 2900`},
		{q: `select u from c where u in (2900, 2950)`},
		{q: `select id, u from c where u is null and id < 100`},
		{q: `select a, k from c where a = 1 and k > 500`},
		{q: `select distinct a from c where a >= 0`},
		{q: `select string_agg(k::text, ',') from c where k < 5`},
		{q: `select array_agg(k) from c where u = 2900`},
		{q: `select k, row_number() over () from c where k < 5`},
		{q: `select k, sum(k) over (order by k) from c where k < 5`},
		{q: `select c1.k, c2.v from c c1 join c c2 on c2.id = c1.k where c1.k < 20`},
		{q: `select c1.k, c2.a from c c1 join c c2 on c2.a = c1.k where c1.k < 20`},
		{q: `select k, v from c where k < 10`},
		{q: `select * from c where k < 10`},
		{q: `select * from w where k < 10`},
		{q: `select k from c where k < 10 for update`},
		{q: `select id from c where id < 10`},
		{q: `select count(*) from c where k < 5`, anyCovered: true},
		{q: `select count(*) from c where u = 2900`, anyCovered: true},
		{q: `select count(*), max(id) from c where a = 1`, anyCovered: true},
		{q: `select a, count(*) from c where a between 1 and 3 group by a`, anyCovered: true},
		{q: `select sum(v) from c where k < 5`, anyCovered: false},
		{q: `select count(*), rank() over (order by count(*)) from c where k < 5`, anyCovered: true},
	}
	for _, c := range cases {
		modes := scanModes(t, d, c.q)
		if len(modes) == 0 {
			t.Fatalf("%s: no scan started", c.q)
		}
		mode := modes[0][strings.LastIndex(modes[0], "/")+1:]
		var covered bool
		switch mode {
		case "only":
			covered = true
		case "any":
			covered = c.anyCovered
		}
		var scan string
		for _, l := range explainLines(t, d, "explain "+c.q) {
			if l = strings.TrimLeft(l, " ->"); strings.HasPrefix(l, "Index ") {
				scan = l
				break
			}
		}
		if got := strings.HasPrefix(scan, "Index Only Scan"); got != covered {
			t.Errorf("%s: EXPLAIN %q, run %v", c.q, scan, modes)
		}
	}
}
