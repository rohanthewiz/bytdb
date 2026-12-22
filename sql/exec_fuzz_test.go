package sql

// FuzzExec is the executor's counterpart to FuzzParse. FuzzParse proves
// Parse never panics on hostile text; this proves the whole pipeline
// beneath it — bind, literal coercion, planning, and evaluation —
// never panics on a query the parser ACCEPTS. A parse failure is a
// clean error to a client; an executor panic on a well-formed query is
// a process-level fault (it escapes the SQL layer entirely), so this is
// the higher-severity surface to fuzz.
//
// Cardinality is deliberately pinned to one row per seed table. A SQL
// string can express an unbounded cross join (FROM t,t,t,...); with a
// one-row table every such product is still one row, so the fuzzer can
// range freely over join/aggregate/window/order/distinct shapes without
// a crafted input exhausting memory. Multi-row executor correctness is
// covered by the deterministic unit tests; the fuzzer's job here is
// crash-resistance across the plan/eval surface, which one-row inputs
// exercise structurally. A short ExecCtx deadline is a second guard
// against any accidental long-running loop.
//
// The engine is shared across executions (fast, matches the pgwire fuzz
// target). It is therefore stateful: an input that mutates schema/rows
// changes what later inputs see. That is acceptable for panic-hunting —
// a reproducer replays against the same seeded schema — and DDL/DML
// simply widens the executor surface the fuzzer reaches.
//
// Run with: go test -fuzz=FuzzExec ./sql

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/rohanthewiz/bytdb"
)

func FuzzExec(f *testing.F) {
	e, err := bytdb.Open(filepath.Join(f.TempDir(), "fuzzexec.db"))
	if err != nil {
		f.Fatal(err)
	}
	f.Cleanup(func() { e.Close() })
	// Set-returning functions (N-077) make a result's size a literal
	// away (generate_series(1, 1e12)): the cap turns such a mutation
	// into a fast 54000 instead of rows held until the timeout.
	e.SetMaxResultRows(100_000)
	db := New(e)

	// One row per table: enough schema to bind names and types across
	// every column kind, bounded enough that cross joins can't explode.
	setup := db.NewSession()
	for _, q := range []string{
		`CREATE TABLE t (id INT PRIMARY KEY, name TEXT, age INT, bal FLOAT,
		                 ok BOOL, born DATE, at TIMESTAMPTZ, tags TEXT[], meta JSONB)`,
		`CREATE TABLE u (id INT PRIMARY KEY, tid INT, label TEXT)`,
		`CREATE INDEX t_age ON t (age)`,
		`INSERT INTO t VALUES (1, 'ada', 36, 1.5, true, '2024-01-02',
		                       '2024-01-02 03:04:05+00', '{a,b}', '{"role":"admin"}')`,
		`INSERT INTO u VALUES (1, 1, 'x')`,
	} {
		if _, err := setup.Exec(q); err != nil {
			f.Fatalf("seed %q: %v", q, err)
		}
	}
	setup.Close()

	// Seeds: queries that reach the executor's sharp edges — division and
	// modulo by zero, aggregates and windows over a possibly-empty frame,
	// NULL propagation, casts, jsonb operators, joins of every accepted
	// shape, plus the DML/DDL/txn verbs. Malformed fragments are included
	// so the fuzzer also starts from the parse-error boundary.
	seeds := []string{
		`SELECT 1/0`,
		`SELECT 1 % 0`,
		`SELECT 1.0 / 0.0`,
		`SELECT NULL + 1, NULL AND true, NULL = NULL`,
		`SELECT max(age), min(age), sum(bal), avg(age), count(*) FROM t WHERE false`,
		`SELECT age, sum(age) OVER (ORDER BY age ROWS BETWEEN 100 PRECEDING AND 100 FOLLOWING) FROM t`,
		`SELECT row_number() OVER (), rank() OVER (ORDER BY age), lag(name, 5) OVER () FROM t`,
		`SELECT CASE WHEN age > 0 THEN 'p' WHEN age < 0 THEN 'n' ELSE 'z' END FROM t`,
		`SELECT age::text, name::int, bal::int, '2024-01-02'::date FROM t`,
		`SELECT meta->>'role', meta->'role', meta @> '{"role":"admin"}', tags[1] FROM t`,
		`SELECT t.name, u.label FROM t JOIN u ON u.tid = t.id`,
		`SELECT t.name FROM t LEFT JOIN u ON u.tid = t.id`,
		`SELECT a.id FROM t a JOIN t b ON a.id = b.id JOIN t c ON b.id = c.id`,
		`SELECT count(*) FROM t GROUP BY city HAVING count(*) > 0`,
		`SELECT DISTINCT name FROM t ORDER BY name DESC NULLS FIRST LIMIT 1 OFFSET 0`,
		`SELECT * FROM t WHERE age BETWEEN 1 AND 100 AND name LIKE 'a%' AND age IN (36, 45)`,
		`SELECT * FROM t WHERE EXISTS (SELECT 1 FROM u WHERE u.tid = t.id)`,
		`SELECT (SELECT max(age) FROM t) + 1`,
		`SELECT name FROM t UNION SELECT label FROM u`,
		`WITH c AS (SELECT id FROM t) SELECT * FROM c`,
		`INSERT INTO t (id) VALUES (2) ON CONFLICT (id) DO UPDATE SET name = 'z'`,
		`UPDATE t SET age = age + 1 WHERE id = 1`,
		`DELETE FROM t WHERE age > 1000`,
		`SELECT abs(-1), length('x'), upper('a'), coalesce(NULL, 1), nullif(1, 1)`,
		`SELECT * FROM t WHERE $1 = age`,
		`EXPLAIN SELECT * FROM t WHERE age = 1`,
		`BEGIN`, `COMMIT`, `ROLLBACK`, `SAVEPOINT s1`,
		`SELECT '' , -0.0, 9223372036854775807 + 1`,
		// semantic-corner shapes, mirroring the tricky_test.go suite:
		// name-resolution precedence, qualified ORDER BY under DISTINCT,
		// set-op dedup, frame-default ties, three-valued shortcuts, and
		// the int64 edges — so mutation starts from the boundaries where
		// wrong-answer bugs have actually lived, not just crash surfaces.
		`SELECT DISTINCT t.age FROM t ORDER BY t.age DESC`,
		`SELECT DISTINCT a.age FROM t a ORDER BY a.age`,
		`SELECT age AS id FROM t ORDER BY id, name`,
		`SELECT e.age FROM t e ORDER BY t.age`,
		`SELECT name, age FROM t ORDER BY 2 DESC, 1 ASC`,
		`SELECT age, sum(age) OVER (ORDER BY name) FROM t`,
		`SELECT rank() OVER (ORDER BY age), dense_rank() OVER (ORDER BY age DESC) FROM t`,
		`SELECT count(*) FROM (SELECT name FROM t UNION ALL SELECT label FROM u) x`,
		`SELECT 1 AS n UNION SELECT 2 ORDER BY n DESC`,
		`SELECT NULL AND false, NULL OR true`,
		`SELECT count(*) FROM t WHERE name = name`,
		`SELECT count(*) FROM t HAVING count(*) > 100`,
		`SELECT coalesce((SELECT age FROM t WHERE false), -1)`,
		`SELECT name FROM t o WHERE age = (SELECT max(age) FROM t i WHERE i.name = o.name)`,
		`SELECT count(*), count(u.label) FROM t LEFT JOIN u ON u.tid = t.id AND u.label = 'z'`,
		`SELECT (-9223372036854775807 - 1) / -1, (-9223372036854775807 - 1) % -1`,
		// set-returning functions (N-077): FROM items with aliases and
		// ordinality, lock-step expansion, correlated arguments, and the
		// placements that must refuse cleanly.
		`SELECT * FROM generate_series(1, 3) WITH ORDINALITY AS g(n, o) WHERE n > 1`,
		`SELECT generate_series(1, 3), unnest(tags), regexp_split_to_table(name, '') FROM t ORDER BY 1 DESC LIMIT 2`,
		`SELECT id, (SELECT count(*) FROM generate_series(1, t.age)) FROM t`,
		`SELECT * FROM unnest(tags, tags) u(a, b) JOIN generate_series(0.5, 2, 0.5) g ON true`,
		`SELECT regexp_matches(name, '(a)(x)?', 'g'), generate_series('2024-01-01'::date, '2024-01-03', '1 day')`,
		`SELECT CASE WHEN true THEN generate_series(1, 2) END FROM t WHERE generate_series(1, 2) > 0`,
		// N-083: aggregate, window, GROUP BY and nested placements.
		`SELECT name, generate_series(1, count(*)::int), unnest(array_agg(name)) FROM t GROUP BY name HAVING count(*) > 0 ORDER BY 2 DESC LIMIT 3`,
		`SELECT generate_series(1, age) g, count(*), rank() OVER (ORDER BY count(*)) FROM t GROUP BY g`,
		`SELECT DISTINCT generate_series(1, generate_series(1, age)), row_number() OVER () FROM t OFFSET 1`,
		// N-101: set functions in a window's PARTITION BY / ORDER BY, read
		// back by matching select items, with and without aggregation.
		`SELECT generate_series(1, age) + 1, count(*) OVER (PARTITION BY generate_series(1, age) ORDER BY unnest(tags)), generate_series(1, 3) FROM t ORDER BY 1 LIMIT 5`,
		`SELECT name, sum(age) OVER (ORDER BY generate_series(1, count(*)::int) RANGE 1 PRECEDING) FROM t GROUP BY name HAVING count(*) > 0`,
		// N-102: group-phase subqueries reading the enclosing query's
		// grouped columns (and refusing ungrouped ones), plain and
		// under windows over groups.
		`SELECT name, (SELECT count(*) FROM u WHERE u.label = t.name), (SELECT t.age) FROM t GROUP BY name HAVING (SELECT t.name) IS NOT NULL ORDER BY (SELECT max(u.id) FROM u WHERE u.tid = t.id)`,
		`SELECT age, count(*), (SELECT t.age + u.tid FROM u LIMIT 1), rank() OVER (ORDER BY (SELECT t.age)) FROM t GROUP BY age`,
		// N-105: correlated aggregate arguments, and an aggregate over
		// outer columns only, which is the enclosing query's: per group,
		// in a subquery's WHERE, FILTER, GROUP BY and own aggregate, two
		// levels down, and refused where the enclosing query may not
		// aggregate (its WHERE, inside its own aggregate).
		`SELECT id, (SELECT sum(u.tid * t.age) FILTER (WHERE u.label <> t.name) FROM u), (SELECT max(t.bal) FROM u) FROM t`,
		`SELECT name, (SELECT count(*) OVER () + t.age FROM u GROUP BY tid HAVING sum(id) > t.id - 5 LIMIT 1) FROM t GROUP BY name, age, id`,
		`SELECT name, (SELECT sum(t.age)), (SELECT count(*) FROM u WHERE u.tid < avg(t.id) AND u.label <> min(t.name)) FROM t GROUP BY name HAVING (SELECT max(t.bal)) IS NOT NULL ORDER BY (SELECT count(t.id))`,
		`SELECT (SELECT sum(u.id + max(t.age)) FILTER (WHERE u.tid > min(t.id)) FROM u GROUP BY sum(t.bal) LIMIT 1), (SELECT (SELECT string_agg(t.name, ',' ORDER BY t.age))), rank() OVER () FROM t`,
		`SELECT id FROM t WHERE (SELECT sum(t.age)) > 0 OR sum((SELECT max(t.id))) > 1`,
		// N-173 to N-175: an outer column alone in a derived table, a column
		// list shorter than the columns, and stars counted by the executor.
		`SELECT id, (SELECT sum(e.x + e.age) FROM (SELECT t.id, t.age FROM u) e(x)), id IN (SELECT * FROM (SELECT u.tid FROM u) f) FROM t WHERE (SELECT u.* FROM u) IS NULL`,
		// N-171, N-172: an enclosing query's t.*, and a set operation over
		// u.* beside an enclosing column, as derived tables.
		`SELECT id, (SELECT max(d.age + d.tid) FROM (SELECT t.*, u.* FROM u) d(a, b, age, c, e, f, g, h, i, j, tid)), (SELECT max(kk) FROM (SELECT u.*, t.age kk FROM u UNION SELECT 1, 2, 'x', 2.5) d) FROM t`,
		// N-169: the same in UPDATE ... FROM, the target out of scope.
		`UPDATE t SET age = g FROM u, generate_series(u.id, (SELECT u.tid + 1)) g WHERE u.id = t.id`,
		// N-166: a FROM function's subquery argument reading the items to
		// its left, and one that reads nothing there.
		`SELECT t.id, g, h FROM t, generate_series(1, (SELECT t.id + count(*) FROM u WHERE u.tid = t.id)) g LEFT JOIN generate_series(1, (SELECT max(u.id) FROM u)) h ON h = g`,
		// N-165: a call moved to a query in between, holding one of a level
		// further out, directly, under a derived table, and three deep.
		`SELECT age, (SELECT (SELECT sum(u.tid + max(t.id))) FROM u) FROM t GROUP BY age`,
		`SELECT (SELECT s FROM (SELECT (SELECT sum(u.id + (SELECT m FROM (SELECT max(t.age) m) e))) s FROM u) d) FROM t`,
		`SELECT (SELECT (SELECT (SELECT sum(g + max(u.id + min(t.age)))) FROM generate_series(1, 2) g) FROM u) FROM t`,
		// N-164: the enclosing query's call in a derived table (nested,
		// star, no row), a FROM function and a LATERAL body inside the
		// subquery; a call whose parts hold a subquery, which counts
		// what that subquery reads toward the call's level.
		`SELECT name, (SELECT s FROM (SELECT s FROM (SELECT sum(t.age) s, count(*) c WHERE true) d1) d2), (SELECT count(*) FROM (SELECT u.*, max(t.id) m FROM u WHERE false) d) FROM t GROUP BY name`,
		`SELECT (SELECT g FROM generate_series(1, count(t.id)::int) g ORDER BY g DESC LIMIT 1), (SELECT l.s FROM u, LATERAL (SELECT sum(t.bal) s) l LIMIT 1) FROM t`,
		`SELECT name, (SELECT sum(t.age + (SELECT t.id)) FILTER (WHERE EXISTS (SELECT 1 FROM u WHERE u.tid = t.id))), (SELECT sum(u.id + (SELECT u.tid)) FROM u) FROM t GROUP BY name`,
		// N-104: ntile/percent_rank/cume_dist and every aggregate as a
		// window, FILTER and a per-row delimiter included.
		`SELECT ntile(age % 5 + 1) OVER (PARTITION BY ok ORDER BY bal), percent_rank() OVER w, cume_dist() OVER w, string_agg(name, label) FILTER (WHERE ok) OVER w, array_agg(born) OVER (ORDER BY at ROWS 1 PRECEDING), bit_xor(age) OVER () FROM t, u WINDOW w AS (ORDER BY name)`,
		`SELECT name, ntile(2) OVER (ORDER BY count(*)), bool_and(ok) OVER (), every(sum(age) > 1) OVER (ORDER BY name RANGE UNBOUNDED PRECEDING) FROM t GROUP BY name, ok`,
		// N-103: derived tables inside subqueries reading the outer row
		// (deferred CTEs), nested, in a UNION arm, typed per run.
		`SELECT id, (SELECT count(*) FROM (SELECT u.label FROM u WHERE u.tid = t.id UNION ALL SELECT t.name) s), EXISTS (SELECT 1 FROM (SELECT * FROM (SELECT u.id FROM u WHERE u.id > t.age - 40) a) b) FROM t`,
		`SELECT name, (SELECT max(s.l) FROM (SELECT length(u.label || t.name) AS l FROM u ORDER BY abs(u.id - t.age) LIMIT 2) s) FROM t GROUP BY name, age`,
		// N-108: a bare * beside other items, plain, grouped, windowed.
		`SELECT *, count(*) OVER () AS total, * FROM t ORDER BY name LIMIT 1`,
		`SELECT 1, *, unnest(tags) FROM t, u WHERE u.tid = t.id`,
		// N-107: stars in an aggregate query, expanded before grouping.
		`SELECT t.*, count(u.id), rank() OVER (ORDER BY count(u.id)) FROM t LEFT JOIN u ON u.tid = t.id GROUP BY 1 ORDER BY 3`,
		`SELECT DISTINCT * FROM u GROUP BY id HAVING count(*) > 0`,
		// N-106: a grouped primary key makes its table's other columns
		// readable (dependent keys), plain and under windows over groups.
		`SELECT t.id, name, tags, meta, count(u.id), (SELECT t.born) FROM t LEFT JOIN u ON u.tid = t.id GROUP BY t.id HAVING ok ORDER BY at`,
		`SELECT u.id, label, t.name, sum(age), row_number() OVER (ORDER BY label, sum(bal)) FROM u JOIN t ON t.id = u.tid GROUP BY u.id, t.id`,
		// array || and the array functions (N-088, N-090): typed element
		// resolution, untyped arguments by position, typed comparison
		// variants, and a NULL start.
		`SELECT tags || name, array_append(tags, NULL), array_cat(NULL, tags), array_prepend(age, ARRAY[1.5])`,
		`SELECT array_remove(ARRAY[at, born], born), array_position(ARRAY[bal, 2], 1.5, age), cardinality(tags || '{}')`,
		`SELECT array_position(tags, name, NULL), array_remove(tags, meta->>'role'), cardinality(NULL)`,
		// neon-relia-perf Phase 2 (NP-11..NP-17): one-node BETWEEN and
		// IS DISTINCT FROM, typmod and bit bounds, string caps, and
		// branch typing.
		`SELECT nextval('s') BETWEEN 1 AND 10, age + 0 NOT BETWEEN SYMMETRIC bal AND 3, name IS NOT DISTINCT FROM label FROM u`,
		`SELECT 1::numeric(1000000000, 1000000000), round(bal, -2147483648), B'1010' << (-9223372036854775808), '1'::bit(10000000000)`,
		`SELECT repeat('ab', 4611686018427387904), lpad('a', 10000000000), replace(name, '', 'x'), format(repeat('%1$s', 9), name)`,
		`SELECT justify_days(coalesce(NULL::interval, 'x'::text)), CASE WHEN ok THEN born ELSE at END, coalesce(age, 2.5)`,
		`SELECT '1e9999999999' @> '1', meta @> '{"n": 1e9999999999}'`,
		// malformed / hostile fragments (parse-error boundary)
		``, `SELECT`, `SELECT * FROM`, `SELECT 1 +`, `SELECT $0`,
	}
	for _, s := range seeds {
		f.Add(s)
	}

	f.Fuzz(func(t *testing.T, src string) {
		if len(src) > 1<<14 {
			t.Skip("cap per-exec work; parse/plan cost is length-driven past this")
		}
		// Fresh session per execution; deferred Close rolls back any
		// transaction the input opened, releasing the single-writer lock
		// so the next execution can proceed.
		sess := db.NewSession()
		defer sess.Close()
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		// One placeholder value so $1 queries reach evaluation rather than
		// failing at bind. Result and error are both irrelevant — only a
		// panic (which the fuzzer reports) is a failure.
		_, _ = sess.ExecCtx(ctx, src, int64(1))
	})
}
