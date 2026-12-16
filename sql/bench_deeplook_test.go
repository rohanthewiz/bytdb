package sql

// Benchmarks behind the deep-look plan's performance items (D-04). They
// are the baseline each Phase 7 change is measured against with
// benchstat; CI only runs them once (-benchtime=1x) to prove they still
// build and run. Numbers in the plan came from an Apple M3 / M1 Pro.
//
// All of them share one dataset, built once per test binary:
//
//	orders      100,000 rows  id int pk, cust int, amount float, status text, note text
//	cust         10,000 rows  id int pk (indexed join target)
//	cust_noidx   10,000 rows  join column not indexed (forces the hash join)
//	ev           10,000 rows  id uuid pk (D-37: uuid point reads)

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
	benchOnce sync.Once
	benchDB   *DB
	benchErr  error
	benchDir  string
)

// TestMain only exists to remove the shared benchmark dataset's
// directory, which must outlive any one benchmark.
func TestMain(m *testing.M) {
	code := m.Run()
	if benchDir != "" {
		os.RemoveAll(benchDir)
	}
	if liDir != "" {
		os.RemoveAll(liDir)
	}
	if np44Dir != "" {
		os.RemoveAll(np44Dir)
	}
	if np45Dir != "" {
		os.RemoveAll(np45Dir)
	}
	if np46Dir != "" {
		os.RemoveAll(np46Dir)
	}
	if np47Dir != "" {
		os.RemoveAll(np47Dir)
	}
	os.Exit(code)
}

// benchLoad inserts n rows in 1,000-row statements.
func benchLoad(d *DB, table string, n int, row func(i int) string) error {
	for i := 0; i < n; i += 1000 {
		var sb strings.Builder
		sb.WriteString("INSERT INTO " + table + " VALUES ")
		for j := i; j < i+1000 && j < n; j++ {
			if j > i {
				sb.WriteByte(',')
			}
			sb.WriteString(row(j))
		}
		if _, err := d.Exec(sb.String()); err != nil {
			return err
		}
	}
	return nil
}

func benchUUID(i int) string {
	return fmt.Sprintf("%08x-0000-4000-8000-%012x", i, i)
}

func sharedBenchDB(b *testing.B) *DB {
	benchOnce.Do(func() {
		dir, err := os.MkdirTemp("", "bytdb-sqlbench-")
		if err != nil {
			benchErr = err
			return
		}
		benchDir = dir
		e, err := bytdb.Open(filepath.Join(dir, "bench.db"), bytdb.WithSyncNever())
		if err != nil {
			benchErr = err
			return
		}
		d := New(e)
		for _, q := range []string{
			`CREATE TABLE orders (id int primary key, cust int NOT NULL, amount float NOT NULL, status text NOT NULL, note text)`,
			`CREATE TABLE cust (id int primary key, name text NOT NULL, region int NOT NULL)`,
			`CREATE TABLE cust_noidx (cid int NOT NULL, name text NOT NULL, region int NOT NULL, pk int primary key)`,
			`CREATE TABLE ev (id uuid primary key, n int)`,
		} {
			if _, err := d.Exec(q); err != nil {
				benchErr = err
				return
			}
		}
		loads := []struct {
			table string
			n     int
			row   func(int) string
		}{
			{"orders", 100_000, func(i int) string {
				return fmt.Sprintf("(%d, %d, %d.25, 'st%d', 'note number %d')", i, i%10000, i%977, i%5, i)
			}},
			{"cust", 10_000, func(i int) string { return fmt.Sprintf("(%d, 'name%d', %d)", i, i, i%20) }},
			{"cust_noidx", 10_000, func(i int) string { return fmt.Sprintf("(%d, 'name%d', %d, %d)", i, i, i%20, i+5000000) }},
			{"ev", 10_000, func(i int) string { return fmt.Sprintf("('%s', %d)", benchUUID(i), i) }},
		}
		for _, l := range loads {
			if benchErr = benchLoad(d, l.table, l.n, l.row); benchErr != nil {
				return
			}
		}
		benchDB = d
	})
	if benchErr != nil {
		b.Fatal(benchErr)
	}
	return benchDB
}

func benchQuery(b *testing.B, q string, args ...any) {
	d := sharedBenchDB(b)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := d.Exec(q, args...); err != nil {
			b.Fatal(err)
		}
	}
}

// D-39: a full scan with two aggregates is dominated by row decoding.
func BenchmarkDLCountSum100k(b *testing.B) { benchQuery(b, `SELECT count(*), sum(amount) FROM orders`) }

// D-53: grouping into many groups copies the accumulator templates per
// group, so accumulator size shows here; string_agg holds its inputs.
func BenchmarkDLGroupBy100k(b *testing.B) {
	benchQuery(b, `SELECT cust, count(*), sum(amount) FROM orders GROUP BY cust`)
}

func BenchmarkDLStringAgg100k(b *testing.B) {
	benchQuery(b, `SELECT cust, string_agg(status, ',' ORDER BY id) FROM orders GROUP BY cust`)
}

// D-40: point reads, unprepared and prepared.
func BenchmarkDLPointSelect(b *testing.B) {
	benchQuery(b, `SELECT amount FROM orders WHERE id = $1`, int64(54321))
}

func BenchmarkDLPointSelectPrepared(b *testing.B) {
	d := sharedBenchDB(b)
	st, err := d.Prepare(`SELECT amount FROM orders WHERE id = $1`)
	if err != nil {
		b.Fatal(err)
	}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := st.Exec(int64(54321)); err != nil {
			b.Fatal(err)
		}
	}
}

// D-38: IN-lists and = ANY on the primary key (full scans today).
func BenchmarkDLInList10PK(b *testing.B) {
	benchQuery(b, `SELECT id FROM orders WHERE id IN (0,7,14,21,28,35,42,49,56,63)`)
}

func BenchmarkDLAnyArrayPK(b *testing.B) {
	benchQuery(b, `SELECT id FROM orders WHERE id = ANY($1)`, "{0,7,14,21,28,35,42,49,56,63}")
}

// D-37: a uuid primary-key lookup (no pushdown today).
func BenchmarkDLUUIDPointSelect(b *testing.B) {
	benchQuery(b, `SELECT n FROM ev WHERE id = '`+benchUUID(4321)+`'`)
}

// D-43: unindexed ORDER BY ... LIMIT sorts every row today.
func BenchmarkDLTopNUnindexed(b *testing.B) {
	benchQuery(b, `SELECT id, amount FROM orders ORDER BY amount DESC, id LIMIT 10`)
}

// The hash join (no index on the join column) and its indexed twin.
func BenchmarkDLHashJoin(b *testing.B) {
	benchQuery(b, `SELECT count(*) FROM orders o JOIN cust_noidx c ON c.cid = o.cust`)
}

func BenchmarkDLIndexNLJoin(b *testing.B) {
	benchQuery(b, `SELECT count(*) FROM orders o JOIN cust c ON c.id = o.cust`)
}

// D-28: x IN (uncorrelated subquery) over 100k outer rows and 500
// subquery values (the plan's shape).
func BenchmarkDLInSubquery(b *testing.B) {
	benchQuery(b, `SELECT count(*) FROM orders WHERE cust IN (SELECT id FROM cust WHERE id < 500)`)
}

// D-47: catalog introspection at ORM startup, one table at a time, in a
// schema of 200 tables. Catalog tables are built from the whole catalog
// per query, so this is linear in schema size per call.
func benchCatalog(b *testing.B, q string) {
	e, err := bytdb.Open(filepath.Join(b.TempDir(), "cat.db"), bytdb.WithSyncNever())
	if err != nil {
		b.Fatal(err)
	}
	defer e.Close()
	d := New(e)
	for i := range 200 {
		if _, err := d.Exec(fmt.Sprintf(`create table t%03d (id int primary key, name text, amount float, created timestamp, note text)`, i)); err != nil {
			b.Fatal(err)
		}
	}
	b.ReportAllocs()
	b.ResetTimer()
	for i := range b.N {
		if _, err := d.Exec(q, fmt.Sprintf("t%03d", i%200)); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkDLCatalogColumns200(b *testing.B) {
	benchCatalog(b, `select column_name, data_type from information_schema.columns where table_name = $1`)
}

func BenchmarkDLCatalogAttributes200(b *testing.B) {
	benchCatalog(b, `select a.attname from pg_attribute a join pg_class c on c.oid = a.attrelid where c.relname = $1 and a.attnum > 0`)
}

// NP-40: an UPDATE of a referenced parent row, in a schema of 200 other
// tables. The statement's first changed row resolves the parent's
// inbound foreign keys (Txn.ReferencingFKsShared), and that walks every
// descriptor in the catalog, once per transaction. Each step used to
// decode the name out of the key and Get the descriptor again, and the
// result was deep-copied per call. The work is linear in schema size per
// statement, so it is measured at the catalog size the D-47 benchmarks
// use.
func BenchmarkDLUpdateFKParent200(b *testing.B) {
	e, err := bytdb.Open(filepath.Join(b.TempDir(), "fk.db"), bytdb.WithSyncNever())
	if err != nil {
		b.Fatal(err)
	}
	defer e.Close()
	d := New(e)
	for i := range 200 {
		if _, err := d.Exec(fmt.Sprintf(`create table t%03d (id int primary key, name text, amount float, created timestamp, note text)`, i)); err != nil {
			b.Fatal(err)
		}
	}
	for _, q := range []string{
		`create table p (id int primary key, v int)`,
		`create table c1 (id int primary key, pid int references p(id))`,
		`create table c2 (id int primary key, pid int references p(id) on delete cascade)`,
	} {
		if _, err := d.Exec(q); err != nil {
			b.Fatal(err)
		}
	}
	if err := benchLoad(d, "p", 100, func(i int) string { return fmt.Sprintf("(%d, 0)", i) }); err != nil {
		b.Fatal(err)
	}
	st, err := d.Prepare(`UPDATE p SET v = v + 1 WHERE id = $1`)
	if err != nil {
		b.Fatal(err)
	}
	b.ReportAllocs()
	b.ResetTimer()
	for i := range b.N {
		if _, err := st.Exec(int64(i % 100)); err != nil {
			b.Fatal(err)
		}
	}
}
