package sql

// N-163 benchmarks: subqueries that collect a whole value set, IN / ANY
// (runSubColumn) and ARRAY(SELECT ...) (runArraySub), now decode only the
// columns they read, so a first scan its index covers reads the entries
// alone. They share N-153's table (n153BenchDB: 100k rows, k a
// permutation of the ids, indexes on a and on k), so the pks under a k
// range arrive scattered.
//
//	SubInRange           5 IN a 1000-value set, read once
//	SubArrayRange        ARRAY of the same set
//	SubInCorrelatedOne   a one-value IN set per outer row, 1000 outer rows
//	SubArrayCorrelatedOne a one-value ARRAY per outer row, 1000 outer rows

import "testing"

func BenchmarkDLSubInRange(b *testing.B) {
	n153Query(b, `SELECT 5 IN (SELECT k FROM ao WHERE k BETWEEN 1000 AND 1999)`)
}

func BenchmarkDLSubArrayRange(b *testing.B) {
	n153Query(b, `SELECT array(SELECT k FROM ao WHERE k BETWEEN 1000 AND 1999)`)
}

func BenchmarkDLSubInCorrelatedOne(b *testing.B) {
	n153Query(b, `SELECT count(*) FROM ao WHERE id < 1000 AND id IN (SELECT a2.k FROM ao a2 WHERE a2.k = ao.id)`)
}

func BenchmarkDLSubArrayCorrelatedOne(b *testing.B) {
	n153Query(b, `SELECT id, array(SELECT a2.id FROM ao a2 WHERE a2.k = ao.id) FROM ao WHERE id < 1000`)
}
