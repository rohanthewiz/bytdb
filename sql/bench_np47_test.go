package sql

// Benchmarks behind NP-47 (executor streaming, foreign-key fast paths,
// the point select's allocations). Those over the shared deep-look
// dataset (orders, 100k rows) measure the streaming changes; the rest
// share np47BenchDB:
//
//	fp     1,000 rows  id int pk, code text unique, v int
//	fc     1,000 rows  id int pk, pid -> fp(id), pcode -> fp(code), both
//	                   indexed; references parents 0..499
//	fcd   10,000 rows  id int pk, pid -> fp(id) on delete cascade, indexed;
//	                   references parents 0..799
//	ut    10,000 rows  id int pk, v int, s text, check (v >= 0)
//
// So parents 700..799 can be deleted (cascading into fcd) and parents
// 900..999 can change keys (nothing references them).
//
// The write benchmarks run inside a transaction block they roll back,
// so every iteration starts from the same rows, and the commit (a WAL
// write) is not what they time. This file uses only what the base tree
// had, so the A/B runs it against both.

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/rohanthewiz/bytdb"
)

var (
	np47Once sync.Once
	np47DB   *DB
	np47Err  error
	np47Dir  string
)

func np47BenchDB(b *testing.B) *DB {
	np47Once.Do(func() {
		dir, err := os.MkdirTemp("", "bytdb-np47bench-")
		if err != nil {
			np47Err = err
			return
		}
		np47Dir = dir
		e, err := bytdb.Open(filepath.Join(dir, "np47.db"), bytdb.WithSyncNever())
		if err != nil {
			np47Err = err
			return
		}
		d := New(e)
		for _, q := range []string{
			`create table fp (id int primary key, code text unique, v int)`,
			`create table fc (id int primary key, pid int references fp(id), pcode text references fp(code))`,
			`create index fc_pid on fc (pid)`,
			`create index fc_pcode on fc (pcode)`,
			`create table fcd (id int primary key, pid int references fp(id) on delete cascade)`,
			`create index fcd_pid on fcd (pid)`,
			`create table ut (id int primary key, v int, s text, check (v >= 0))`,
		} {
			if _, err := d.Exec(q); err != nil {
				np47Err = err
				return
			}
		}
		loads := []struct {
			table string
			n     int
			row   func(int) string
		}{
			{"fp", 1000, func(i int) string { return fmt.Sprintf("(%d, 'c%d', 0)", i, i) }},
			{"fc", 1000, func(i int) string { return fmt.Sprintf("(%d, %d, 'c%d')", i, i%500, i%500) }},
			{"fcd", 10_000, func(i int) string { return fmt.Sprintf("(%d, %d)", i, i%800) }},
			{"ut", 10_000, func(i int) string { return fmt.Sprintf("(%d, %d, 's%d')", i, i, i%7) }},
		}
		for _, l := range loads {
			if np47Err = benchLoad(d, l.table, l.n, l.row); np47Err != nil {
				return
			}
		}
		np47DB = d
	})
	if np47Err != nil {
		b.Fatal(np47Err)
	}
	return np47DB
}

// np47InBlock times q inside BEGIN ... ROLLBACK, so the data never
// changes between iterations.
func np47InBlock(b *testing.B, q string) {
	d := np47BenchDB(b)
	s := d.NewSession()
	defer s.Close()
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		if _, err := s.Exec(`begin`); err != nil {
			b.Fatal(err)
		}
		if _, err := s.Exec(q); err != nil {
			b.Fatal(err)
		}
		if _, err := s.Exec(`rollback`); err != nil {
			b.Fatal(err)
		}
	}
}

// np47Rows renders n rows for an INSERT ... VALUES.
func np47Rows(n int, row func(i int) string) string {
	var sb strings.Builder
	for i := range n {
		if i > 0 {
			sb.WriteByte(',')
		}
		sb.WriteString(row(i))
	}
	return sb.String()
}

// A 1,000-row insert into a child whose foreign key references the
// parent's primary key: one probe per row, a key lookup since NP-47.
func BenchmarkDLInsertFKPK1k(b *testing.B) {
	np47InBlock(b, `insert into fcd values `+np47Rows(1000, func(i int) string {
		return fmt.Sprintf("(%d, %d)", 100_000+i, i)
	}))
}

// The same through a unique (not primary) parent key and the primary
// key together: two probes per row, the unique one an index scan.
func BenchmarkDLInsertFKUnique1k(b *testing.B) {
	np47InBlock(b, `insert into fc values `+np47Rows(1000, func(i int) string {
		return fmt.Sprintf("(%d, %d, 'c%d')", 100_000+i, i%500, i%500)
	}))
}

// An update of every child's foreign-key column re-checks each row.
func BenchmarkDLUpdateFKChild1k(b *testing.B) {
	np47InBlock(b, `update fc set pid = 499 - pid`)
}

// Deleting 100 parents cascades into their 1,250 fcd children (an index
// probe per parent), and fc's two constraints are checked against each
// deleted key (two index probes).
func BenchmarkDLDeleteCascade100(b *testing.B) {
	np47InBlock(b, `delete from fp where id >= 700 and id < 800`)
}

// Moving 100 referenced parent keys: each old key is re-checked in the
// parent and probed in both children.
func BenchmarkDLUpdateParentKeys100(b *testing.B) {
	np47InBlock(b, `update fp set id = id + 100000, code = code || 'x' where id >= 900`)
}

// A 1,000-row range update with a CHECK: the scan's rows go into the
// arena, and the check row is rebuilt in place.
func BenchmarkDLUpdateRange1k(b *testing.B) {
	np47InBlock(b, `update ut set v = v + 1 where id < 1000`)
}

// DISTINCT with a LIMIT and no ORDER BY stops at the third distinct
// value instead of reading all 100k rows.
func BenchmarkDLDistinctLimit(b *testing.B) {
	benchQuery(b, `SELECT DISTINCT status FROM orders LIMIT 3`)
}

// DISTINCT over 100k rows with 10k distinct values holds only those.
func BenchmarkDLDistinct100k(b *testing.B) {
	benchQuery(b, `SELECT DISTINCT cust FROM orders`)
}

// A UNION ALL under a LIMIT reads the first arm's first ten rows.
func BenchmarkDLUnionAllLimit(b *testing.B) {
	benchQuery(b, `SELECT id FROM orders UNION ALL SELECT id FROM orders LIMIT 10`)
}

// The ten largest of 10k groups: a bounded heap instead of a sort.
func BenchmarkDLGroupTopN(b *testing.B) {
	benchQuery(b, `SELECT cust, count(*) FROM orders GROUP BY cust ORDER BY sum(amount) DESC, cust LIMIT 10`)
}

// All 10k groups sorted by an aggregate: one flat slice of sort values.
func BenchmarkDLGroupOrderBy(b *testing.B) {
	benchQuery(b, `SELECT cust, sum(amount) FROM orders GROUP BY cust ORDER BY sum(amount) DESC, cust`)
}

// A top-N whose heap holds exactly 1,024 rows: the row budget polled
// the memory ceiling for every row once the heap was full.
func BenchmarkDLTopN1024(b *testing.B) {
	benchQuery(b, `SELECT id, amount FROM orders ORDER BY amount DESC, id LIMIT 1024`)
}

// LIMIT 0 under ORDER BY scanned and offered every row to an empty heap.
func BenchmarkDLLimitZeroSorted(b *testing.B) {
	benchQuery(b, `SELECT id FROM orders ORDER BY amount LIMIT 0`)
}
