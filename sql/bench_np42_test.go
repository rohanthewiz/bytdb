package sql

// NP-42 benchmarks: the hash-key paths the deep-look set does not reach.
// They share the deep-look dataset (sharedBenchDB): orders 100k rows
// (cust = i % 10000, status = 'st' || i % 5), cust_noidx 10k rows with
// an unindexed text name.

import "testing"

// string_agg without ORDER BY streams into a per-group builder; with it
// (DLStringAgg100k) the items are held and sorted.
func BenchmarkDLStringAggNoOrder100k(b *testing.B) {
	benchQuery(b, `SELECT cust, string_agg(status, ',') FROM orders GROUP BY cust`)
}

// One text key, five groups: the grouper's string map.
func BenchmarkDLGroupByText100k(b *testing.B) {
	benchQuery(b, `SELECT status, count(*) FROM orders GROUP BY status`)
}

// Two keys, 10k groups: the generic hashKey map with its scratch buffer.
func BenchmarkDLGroupByTwoKeys100k(b *testing.B) {
	benchQuery(b, `SELECT cust, status, count(*) FROM orders GROUP BY cust, status`)
}

// count(DISTINCT x): one key per input row into the accumulator's set.
func BenchmarkDLCountDistinct100k(b *testing.B) {
	benchQuery(b, `SELECT count(DISTINCT cust) FROM orders`)
}

// SELECT DISTINCT: dedupRows keys every materialized row.
func BenchmarkDLSelectDistinct100k(b *testing.B) {
	benchQuery(b, `SELECT DISTINCT cust FROM orders`)
}

// A running string_agg over 2,000 rows: the frame grows by one row per
// output row, and value() is read after each. Rebuilt from held items it
// is O(rows²) bytes; streamed, the builder's string is returned as is.
func BenchmarkDLStringAggWindow2k(b *testing.B) {
	benchQuery(b, `SELECT string_agg(status, ',') OVER (ORDER BY id) FROM orders WHERE id < 2000`)
}

// A hash join on an unindexed text column: the generic (non-int) key
// path, 10k build rows and 100k probes that all miss.
func BenchmarkDLHashJoinText(b *testing.B) {
	benchQuery(b, `SELECT count(*) FROM orders o JOIN cust_noidx c ON c.name = o.status`)
}
