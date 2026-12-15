package sql

// NP-44 benchmarks: planner and join-strategy upgrades. The first three
// share the deep-look dataset (sharedBenchDB): orders 100k rows (id pk,
// cust = i % 10000 unindexed), cust 10k (id pk), cust_noidx 10k (cid
// unindexed). The rest read np44BenchDB, built once (below).
//
//	CastPointSelect       id = 5::int4: a point get (a full scan before)
//	HashJoinBuildLeft     cust_noidx (10k) JOIN orders (100k), unindexed:
//	                      builds the 10k side (it built the 100k side)
//	CorrSubHashJoin       a scalar subquery per cust row (200) whose join
//	                      hashes cust_noidx: built once (once per row before)
//	IsNullIndex           c IS NULL AND k >= 50000 over an index on (c, k):
//	                      500 entries read (50k through the k index before)
//	TightBounds           k > 10 AND k > 99000: scans from 99000 (from 10)
//	ByteaPointSelect      a bytea primary key: a point get (a full scan)
//	HashJoinNumericKey    numeric = indexed int, 1k x 1k: hashed (a full
//	                      inner scan per outer row before)
//	HashJoinSkippedKey    int key plus uuid = bytea, 1k x 1k: hashed on the
//	                      int key (the extra key forced the nested loop)

import (
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/rohanthewiz/bytdb"
)

var (
	np44Once sync.Once
	np44DB   *DB
	np44Err  error
	np44Dir  string
)

// np44BenchDB builds the dataset for the pushdown and join benchmarks:
//
//	nl    100,000 rows  id int pk, c int (1% NULL), k int; indexes (c, k) and (k)
//	bk     10,000 rows  k bytea pk, v int
//	jn      1,000 rows  id int pk, n numeric, k int, u uuid
//	jm      1,000 rows  id int pk, i int (indexed), k int, b bytea
func np44BenchDB(b *testing.B) *DB {
	np44Once.Do(func() {
		dir, err := os.MkdirTemp("", "bytdb-np44bench-")
		if err != nil {
			np44Err = err
			return
		}
		np44Dir = dir
		e, err := bytdb.Open(filepath.Join(dir, "np44.db"), bytdb.WithSyncNever())
		if err != nil {
			np44Err = err
			return
		}
		d := New(e)
		for _, q := range []string{
			`CREATE TABLE nl (id int primary key, c int, k int NOT NULL)`,
			`CREATE INDEX nl_ck ON nl (c, k)`,
			`CREATE INDEX nl_k ON nl (k)`,
			`CREATE TABLE bk (k bytea primary key, v int)`,
			`CREATE TABLE jn (id int primary key, n numeric, k int, u uuid)`,
			`CREATE TABLE jm (id int primary key, i int, k int, b bytea)`,
			`CREATE INDEX jm_i ON jm (i)`,
		} {
			if _, err := d.Exec(q); err != nil {
				np44Err = err
				return
			}
		}
		loads := []struct {
			table string
			n     int
			row   func(int) string
		}{
			{"nl", 100_000, func(i int) string {
				c := fmt.Sprint(i % 5000)
				if i%100 == 0 {
					c = "null"
				}
				return fmt.Sprintf("(%d, %s, %d)", i, c, i)
			}},
			{"bk", 10_000, func(i int) string { return fmt.Sprintf(`('\x%06x', %d)`, i*7, i) }},
			{"jn", 1_000, func(i int) string {
				return fmt.Sprintf("(%d, %d.0, %d, '%s')", i, i, i%500, benchUUID(i%250))
			}},
			{"jm", 1_000, func(i int) string {
				return fmt.Sprintf(`(%d, %d, %d, '\x%s')`, i, (i*7)%1000, i%500, fmt.Sprintf("%08x00004000800000000000%04x", i%250, i%250))
			}},
		}
		for _, l := range loads {
			if np44Err = benchLoad(d, l.table, l.n, l.row); np44Err != nil {
				return
			}
		}
		np44DB = d
	})
	if np44Err != nil {
		b.Fatal(np44Err)
	}
	return np44DB
}

func np44Query(b *testing.B, q string, args ...any) {
	d := np44BenchDB(b)
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		if _, err := d.Exec(q, args...); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkDLCastPointSelect(b *testing.B) {
	benchQuery(b, `SELECT amount FROM orders WHERE id = 5::int4`)
}

func BenchmarkDLHashJoinBuildLeft(b *testing.B) {
	benchQuery(b, `SELECT count(*) FROM cust_noidx c JOIN orders o ON c.cid = o.cust`)
}

func BenchmarkDLCorrSubHashJoin(b *testing.B) {
	benchQuery(b, `SELECT c.id, (SELECT count(*) FROM orders o JOIN cust_noidx n ON n.cid = o.cust WHERE o.id = c.id)
		FROM cust c WHERE c.id < 200`)
}

func BenchmarkDLIsNullIndex(b *testing.B) {
	np44Query(b, `SELECT count(*) FROM nl WHERE c IS NULL AND k >= 50000`)
}

func BenchmarkDLTightBounds(b *testing.B) {
	np44Query(b, `SELECT count(*) FROM nl WHERE k > 10 AND k > 99000`)
}

func BenchmarkDLByteaPointSelect(b *testing.B) {
	np44Query(b, `SELECT v FROM bk WHERE k = $1`, []byte{0x00, 0x1b, 0x58}) // row 1000: 7000 = 0x1b58
}

func BenchmarkDLHashJoinNumericKey(b *testing.B) {
	np44Query(b, `SELECT count(*) FROM jn a JOIN jm b ON a.n = b.i`)
}

func BenchmarkDLHashJoinSkippedKey(b *testing.B) {
	np44Query(b, `SELECT count(*) FROM jn a JOIN jm b ON a.k = b.k AND a.u = b.b`)
}
