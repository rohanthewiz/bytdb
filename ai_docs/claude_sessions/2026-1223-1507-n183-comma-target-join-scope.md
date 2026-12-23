# Session: a comma and a write's target are outside later joins

- **Session ID:** `944958b1-1172-4190-8322-b66a6126c18c`
- **Date:** 2026-12-23
- **Continues:** `2026-1223-1436-n181-using-ambiguous-name`
- **Asked:** next list item N-183

## What changed

- `JOIN` binds tighter than the comma now, and the target of an UPDATE or DELETE
  is in none of its FROM's joins, as in Postgres. In `from a, c join d using (x)`
  the join is of c and d, whatever a holds.
- `fromClause` (`sql/parser.go`) gives each comma operand its own `joinChain`.
  `targetFrom` (`sql/ast.go`) puts the target beside its FROM as one operand, and
  replaces four copies of the same append. Both mark the operand with
  `FromItem.Span` (N-176).
- A span with nothing to judge at its end (`FromItem.grouped` is false: a comma,
  a CROSS JOIN, a target) is dropped from the plan's steps, so the run and
  EXPLAIN see the plain chain. Only the scopes of the conditions inside keep it.
- An ON that names a table across the comma, or the target, is refused with
  Postgres's words and code: `invalid reference to FROM-clause entry for table
  "a"`, 42P01, with its DETAIL (`scope.outsideJoin`). "No such table in FROM" would
  have been misleading, as the table is there.

## Found on the way

- **The ON conditions of UPDATE ... FROM and DELETE ... USING were never typed.**
  `on e.ts = '2020-01-01'` failed, a uuid in capitals matched nothing with no
  error, and a placeholder was described as untyped. `typeTargetOns` types them as
  a SELECT's are.
- A name in an ON expression was looked up only when a row reached it, so the new
  refusal would have passed on empty tables. `typeOn` checks the names up front,
  except in catalog queries. The same gap remains in WHERE, SET, RETURNING, the
  select list and ORDER BY (N-184): `update a set y = nosuch` succeeds on an empty
  table.

## Worth a line in the next release's notes

An ON that reaches across a comma, or to an UPDATE's or DELETE's target, ran
before and is refused now. The condition belongs in WHERE. A stored view that has
one fails when it is read, and only then, until `CREATE OR REPLACE VIEW` or
`DROP VIEW`. No bytdb app on this machine has such a join.

## Evidence

- 14,100 random statements (SELECT, UPDATE, DELETE, correlated subqueries) through
  the old code, the new code and Postgres 17.11: 981 wrongly refused before agree
  now, 206 that Postgres refuses are refused, and none of the 8,121 that agreed
  changed.
- 52 statements still run that Postgres refuses, all older: 25 are ambiguous names
  in expressions (N-184; the ON ones were fixed after the first 7,500) and 27 are
  bare names in a LATERAL body of an UPDATE or DELETE, which read the FROM's
  table where Postgres finds the target's (N-169).
- EXPLAIN is unchanged for 3,676 of 3,802 statements. The other 126 have an
  explicit `cross join (...)`, now drawn as the chain that runs, with the same
  scans and keys.
- `sql/n183_test.go`; corpus 9zc; root, sql, pgwire, stdlib, replicate, corpus and
  book suites; the race detector on the join tests; vet and staticcheck on `sql`.
- Over the wire with pgx, both protocols: a server built before the change made
  the database and a view that relied on it, and the new server opened it.
- The fuzzer was a throwaway and is not in the repo.

## Next

Closed: N-183. Declined: None. Raised: N-184. Deferred: None. Promoted: None.
Moved: None. Updated: None. Full list: `ai_docs/todo/next-list.md`.
