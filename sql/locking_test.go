package sql

// N-162: a locking clause on a query whose rows are not table rows is
// refused, in Postgres 17's words: an aggregate, GROUP BY, HAVING,
// DISTINCT, a set operation, a window function or a set-returning
// select item, on the block itself or on a derived table, LATERAL
// subquery or view the clause reaches. Every expectation below was
// taken from PG 17 (bytdb-pg17) on the same schema; a nil want is a
// query Postgres runs.

import "testing"

func TestN162LockingShapes(t *testing.T) {
	d := openDB(t)
	exec(t, d, `create table t (id int primary key, v int)`)
	exec(t, d, `create index t_v on t (v)`)
	exec(t, d, `insert into t values (1, 10), (2, 20), (3, 10)`)
	exec(t, d, `create view vagg as select count(*) c from t`)
	exec(t, d, `create view vplain as select id, v from t`)
	exec(t, d, `create view vnest as select * from vagg`)

	const (
		agg   = "FOR UPDATE is not allowed with aggregate functions"
		union = "FOR UPDATE is not allowed with UNION/INTERSECT/EXCEPT"
	)
	cases := []struct{ q, want string }{
		// The block's own shape, every strength.
		{`select count(*) from t for update`, agg},
		{`select v from t group by v for share`, "FOR SHARE is not allowed with GROUP BY clause"},
		{`select distinct v from t for no key update`, "FOR NO KEY UPDATE is not allowed with DISTINCT clause"},
		{`select v from t union select v from t for key share`, "FOR KEY SHARE is not allowed with UNION/INTERSECT/EXCEPT"},
		{`select 1 from t having count(*) > 0 for update`, "FOR UPDATE is not allowed with HAVING clause"},
		{`select count(*) over () from t for update`, "FOR UPDATE is not allowed with window functions"},
		{`select generate_series(1, 2) from t for update`, "FOR UPDATE is not allowed with set-returning functions in the target list"},
		{`select count(*), v from t group by v for update`, "FOR UPDATE is not allowed with GROUP BY clause"},
		{`select v from t intersect select v from t for update`, union},
		{`select v from t group by v order by v for update`, "FOR UPDATE is not allowed with GROUP BY clause"},
		// OF does not spare the block itself.
		{`select count(*) from t for update of t`, agg},
		// Reached through FROM: derived tables (nested too), LATERAL,
		// views (nested too).
		{`select * from (select count(*) from t) s for update`, agg},
		{`select * from (select * from (select count(*) from t) a) b for update`, agg},
		{`select * from (select v from t union select v from t) s for update`, union},
		{`select * from t, lateral (select count(*) from t t2 where t2.v = t.v) s for update`, agg},
		{`select * from vagg for update`, agg},
		{`select * from vnest for update`, agg},
		{`select * from t join vagg on true for update of vagg`, agg},
		{`select * from t, (select count(*) from t) s for update of s`, agg},
		// A clause's own subquery or WITH body, and a set operand.
		{`select * from t where id in (select count(*) from t for update)`, agg},
		{`with c as (select count(*) from t for update) select * from c`, agg},
		{`(select v from t) union (select v from t for update)`, union},
		{`(select v from t for update) union select v from t`, union},
		{`select * from (select count(*) from t for update) s`, agg},
		// The first failing clause names its strength.
		{`select * from (select count(*) from t) s for update for share`, agg},
		{`select * from t, (select count(*) from t) s for update of t for share of s`, "FOR SHARE is not allowed with aggregate functions"},
		// VALUES, WITH queries, functions, unknown OF names.
		{`values (1), (2) for share`, "FOR SHARE cannot be applied to VALUES"},
		{`with c as (select count(*) c from t) select * from c for update of c`, "FOR UPDATE cannot be applied to a WITH query"},
		{`select * from t join vagg x on true for update of vagg`, `relation "vagg" in FOR UPDATE clause not found in FROM clause`},
		{`select * from (select count(*) from t) s for update of t`, `relation "t" in FOR UPDATE clause not found in FROM clause`},
		{`select * from generate_series(1, 2) g for update of g`, "FOR UPDATE cannot be applied to a function"},
		// Other statements' subqueries, and a view's body.
		{`delete from t where id in (select count(*) from t for update)`, agg},
		{`explain select count(*) from t for update`, agg},
		{`create view vbad as select count(*) from t for update`, agg},

		// What Postgres runs: OF sparing a derived table, a LATERAL or a
		// view; WITH queries, expression subqueries, VALUES and functions
		// in FROM, which a clause does not reach; plain views.
		{`select * from t, (select count(*) from t) s for update of t`, ""},
		{`select * from t, lateral (select count(*) from t t2 where t2.v = t.v) s for update of t`, ""},
		{`select * from t join vagg on true for update of t`, ""},
		{`with c as (select count(*) c from t) select * from c for update`, ""},
		{`with c as (select count(*) c from t) select * from t, c for update of t`, ""},
		{`select (select count(*) from t), id from t for update`, ""},
		{`select * from t where v in (select count(*) from t) for update`, ""},
		{`select * from (values (1), (2)) v for update`, ""},
		{`select * from (values (1)) v(a), t for update of t`, ""},
		{`select * from generate_series(1, 2) for update`, ""},
		{`select * from t join (select v from t) s using (v) for update`, ""},
		{`select * from (select * from t for update) s`, ""},
		{`select * from vplain for update`, ""},
		{`select * from t for update of t for update of t`, ""},
		{`select 1 for update`, ""},
		// A view whose body locks another view is accepted, and refused
		// when read, with or without a clause of the reader's own.
		{`create view vbad as select * from vagg for update`, ""},
		{`select * from vbad`, agg},
		{`select * from t join vbad on true for update of t`, agg},
		{`select * from (select * from vagg for update) s`, agg},
	}
	for _, c := range cases {
		_, err := d.Exec(c.q)
		switch {
		case c.want == "" && err != nil:
			t.Errorf("%s: %v, want it to run", c.q, err)
		case c.want != "" && err == nil:
			t.Errorf("%s: ran, want %q", c.q, c.want)
		case c.want != "" && err.Error() != c.want:
			t.Errorf("%s:\n got %v\nwant %s", c.q, err, c.want)
		}
	}
}
