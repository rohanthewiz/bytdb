package sql

// N-158 benchmarks: aggregates whose first scan reads only columns its
// index's entries hold, answered from the entries alone (no row
// fetched). They share N-153's table (n153BenchDB: 100k rows, a = 0 on
// 90%, k a permutation of the ids, indexes on a and on k), whose
// AnyOrderCountDense is covered too. Beside them, AnyOrderSumDense and
// AnyOrderSumScattered read v, which no index holds, and still fetch.
//
//	IndexOnlySumK          sum(k) where k < 50000: 50%, pks scattered
//	IndexOnlyCountSparse   count(*) where k < 1000: 1%
//	IndexOnlyGroupA        a, count(*) where a >= 0 group by a: every row

import "testing"

func BenchmarkDLIndexOnlySumK(b *testing.B) {
	n153Query(b, `SELECT sum(k) FROM ao WHERE k < 50000`)
}

func BenchmarkDLIndexOnlyCountSparse(b *testing.B) {
	n153Query(b, `SELECT count(*) FROM ao WHERE k < 1000`)
}

func BenchmarkDLIndexOnlyGroupA(b *testing.B) {
	n153Query(b, `SELECT a, count(*) FROM ao WHERE a >= 0 GROUP BY a`)
}
