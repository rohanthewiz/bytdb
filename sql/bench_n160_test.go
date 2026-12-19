package sql

// N-160 benchmarks: SELECTs whose first scan reads only columns its
// index's entries hold, answered from the entries in index order
// (runJoinCovered), and scalar subqueries whose lone aggregate now
// decodes only what it reads, so its index scan can be covered too.
// They share N-153's table (n153BenchDB: 100k rows, a = 0 on 90%, k a
// permutation of the ids, indexes on a and on k), so the pks under a
// k range arrive scattered.
//
//	IndexOnlySelectRange     k where k between 1000 and 1999: 1000 rows
//	IndexOnlySelectDesc      k, id where k < 1000 order by k desc: reverse
//	IndexOnlySelectOne       id where k = 500: one row, the per-run cost
//	IndexOnlyScalarSubCount  (count(*) where k < 1000) as a subquery
//	IndexOnlyCorrelatedCount a one-row count per outer row, 1000 rows

import "testing"

func BenchmarkDLIndexOnlySelectRange(b *testing.B) {
	n153Query(b, `SELECT k FROM ao WHERE k BETWEEN 1000 AND 1999`)
}

func BenchmarkDLIndexOnlySelectDesc(b *testing.B) {
	n153Query(b, `SELECT k, id FROM ao WHERE k < 1000 ORDER BY k DESC`)
}

func BenchmarkDLIndexOnlySelectOne(b *testing.B) {
	n153Query(b, `SELECT id FROM ao WHERE k = 500`)
}

func BenchmarkDLIndexOnlyScalarSubCount(b *testing.B) {
	n153Query(b, `SELECT (SELECT count(*) FROM ao WHERE k < 1000)`)
}

func BenchmarkDLIndexOnlyCorrelatedCount(b *testing.B) {
	n153Query(b, `SELECT id, (SELECT count(*) FROM ao a2 WHERE a2.k = ao.id) FROM ao WHERE id < 1000`)
}
