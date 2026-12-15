package sql

// NP-43 benchmarks: window execution. They share the deep-look dataset
// (sharedBenchDB): orders 100k rows, id 0..99999, cust = i % 10000,
// amount = (i % 977) + 0.25 (a float), status = 'st' || i % 5.
//
// What each one exercises:
//
//	RowNumber100k        one 100k-row partition sorted on two keys
//	RankPart100k         10k partitions of 10 rows: partition keys, rank's peer test
//	RunningSum100k       the default frame over 5 partitions of 20k: peer groups
//	                     and the anchored (growing) accumulator
//	SlidingSumInt20k     a 201-row ROWS frame, exact int sum: retracted per step
//	SlidingSumFloat20k   the same frame over a float: recomputed per frame, as
//	                     Postgres does (a float sum has no exact inverse)
//	SlidingMax20k        the same frame, max: a monotonic deque
//	SlidingRangeCount20k a RANGE offset frame on an int key
//	ExcludeCurrent2k     EXCLUDE CURRENT ROW over the whole partition
//	ExcludeGroup2k       EXCLUDE GROUP under a GROUPS frame, 2-row peer groups
//	NthValueSliding20k   a value function over a sliding frame

import "testing"

func BenchmarkDLWindowRowNumber100k(b *testing.B) {
	benchQuery(b, `SELECT row_number() OVER (ORDER BY amount, id) FROM orders`)
}

func BenchmarkDLWindowRankPart100k(b *testing.B) {
	benchQuery(b, `SELECT rank() OVER (PARTITION BY cust ORDER BY amount) FROM orders`)
}

func BenchmarkDLWindowRunningSum100k(b *testing.B) {
	benchQuery(b, `SELECT sum(amount) OVER (PARTITION BY status ORDER BY id) FROM orders`)
}

func BenchmarkDLWindowSlidingSumInt20k(b *testing.B) {
	benchQuery(b, `SELECT sum(cust) OVER (ORDER BY id ROWS BETWEEN 100 PRECEDING AND 100 FOLLOWING)
		FROM orders WHERE id < 20000`)
}

func BenchmarkDLWindowSlidingSumFloat20k(b *testing.B) {
	benchQuery(b, `SELECT sum(amount) OVER (ORDER BY id ROWS BETWEEN 100 PRECEDING AND 100 FOLLOWING)
		FROM orders WHERE id < 20000`)
}

func BenchmarkDLWindowSlidingMax20k(b *testing.B) {
	benchQuery(b, `SELECT max(amount) OVER (ORDER BY id ROWS BETWEEN 100 PRECEDING AND 100 FOLLOWING)
		FROM orders WHERE id < 20000`)
}

func BenchmarkDLWindowSlidingRangeCount20k(b *testing.B) {
	benchQuery(b, `SELECT count(*) OVER (ORDER BY cust RANGE BETWEEN 10 PRECEDING AND 10 FOLLOWING)
		FROM orders WHERE id < 20000`)
}

func BenchmarkDLWindowExcludeCurrent2k(b *testing.B) {
	benchQuery(b, `SELECT avg(cust) OVER (ORDER BY id ROWS BETWEEN UNBOUNDED PRECEDING AND UNBOUNDED FOLLOWING
		EXCLUDE CURRENT ROW) FROM orders WHERE id < 2000`)
}

func BenchmarkDLWindowExcludeGroup2k(b *testing.B) {
	benchQuery(b, `SELECT count(cust) OVER (ORDER BY cust / 2 GROUPS BETWEEN 20 PRECEDING AND 20 FOLLOWING
		EXCLUDE GROUP) FROM orders WHERE id < 2000`)
}

func BenchmarkDLWindowNthValueSliding20k(b *testing.B) {
	benchQuery(b, `SELECT nth_value(amount, 3) OVER (ORDER BY id ROWS BETWEEN 10 PRECEDING AND 10 FOLLOWING)
		FROM orders WHERE id < 20000`)
}
