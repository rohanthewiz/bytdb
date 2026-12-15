package sql

// NP-46 benchmarks: caches, catalog builds and multicore scaling. They
// read np46BenchDB, built once (below), except PointSelectParallel,
// which reads the deep-look dataset (sharedBenchDB).
//
//	CatalogColumnsInBlock200     information_schema.columns for one table,
//	                             inside BEGIN READ ONLY (200 tables)
//	CatalogAttributesInBlock200  pg_attribute joined to pg_class, likewise
//	PgIndexesBuild200            pg_indexes' row builder alone: what the
//	                             first query after each DDL pays (200
//	                             tables, 3 indexes each with the key)
//	PgSettings                   SELECT name, setting FROM pg_settings in a
//	                             session with two SET values
//	PgProcByName                 pg_proc by proname (psql's \df shape)
//	PgTypeByOID                  pg_type by oid (driver type lookups)
//	PgDescriptionCount           count(*) over pg_description
//	InsertChecksDefaults         a prepared INSERT naming only the key into
//	                             a table with 3 CHECKs and 6 defaults
//	UpdateChecks                 a prepared UPDATE by key of that table
//	ViewPointSelect              one row by key from a view over 10 rows:
//	                             the view's text is parsed per statement
//	PointSelectParallel          the unprepared point select from
//	                             GOMAXPROCS goroutines (parse cache hits)
//	ParseCacheHitParallel        the parse cache alone, one hot text, from
//	                             GOMAXPROCS goroutines

import (
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/rohanthewiz/bytdb"
)

var (
	np46Once sync.Once
	np46DB   *DB
	np46Err  error
	np46Dir  string
	// np46NextID numbers the insert benchmark's rows. The dataset is
	// shared by every run in the binary, so the keys must never repeat.
	np46NextID atomic.Int64
)

// np46BenchDB builds the dataset:
//
//	t000..t199  200 tables (id int pk, name text, amount float,
//	            created timestamp, note text), each with an index on
//	            name, a unique index on (note, id) and a descending
//	            index on amount
//	ck          1,000 rows; 3 CHECKs; defaults on qty, price, status,
//	            created (now()), day and note
//	vt          10 rows behind the view vv
func np46BenchDB(b *testing.B) *DB {
	np46Once.Do(func() {
		dir, err := os.MkdirTemp("", "bytdb-np46bench-")
		if err != nil {
			np46Err = err
			return
		}
		np46Dir = dir
		e, err := bytdb.Open(filepath.Join(dir, "np46.db"), bytdb.WithSyncNever())
		if err != nil {
			np46Err = err
			return
		}
		d := New(e)
		var qs []string
		for i := range 200 {
			qs = append(qs,
				fmt.Sprintf(`create table t%03d (id int primary key, name text, amount float, created timestamp, note text)`, i),
				fmt.Sprintf(`create index t%03d_name on t%03d (name)`, i, i),
				fmt.Sprintf(`create unique index t%03d_note on t%03d (note, id)`, i, i),
				fmt.Sprintf(`create index t%03d_amount on t%03d (amount desc)`, i, i))
		}
		qs = append(qs,
			`CREATE TABLE ck (id int primary key,
				qty int NOT NULL DEFAULT 1 CHECK (qty > 0),
				price numeric(10,2) DEFAULT 9.99 CHECK (price >= 0),
				status text DEFAULT 'new' CHECK (status in ('new', 'paid', 'void')),
				created timestamp DEFAULT now(),
				day date DEFAULT '2024-01-01',
				note text DEFAULT 'n/a')`,
			`CREATE TABLE vt (id int primary key, a int, b text)`,
			`CREATE VIEW vv AS SELECT id, a * 2 AS a2, upper(b) AS ub,
				CASE WHEN a > 5 THEN 'hi' ELSE 'lo' END AS lvl FROM vt WHERE a >= 0`)
		for _, q := range qs {
			if _, err := d.Exec(q); err != nil {
				np46Err = err
				return
			}
		}
		// ck's preloaded rows take negative keys; the insert benchmark
		// counts up from 1.
		if np46Err = benchLoad(d, "ck", 1000, func(i int) string {
			return fmt.Sprintf("(%d, %d, %d.50, 'paid', '2024-01-01 00:00:00', '2024-01-02', 'x')", -1-i, i+1, i)
		}); np46Err != nil {
			return
		}
		if np46Err = benchLoad(d, "vt", 10, func(i int) string {
			return fmt.Sprintf("(%d, %d, 'b%d')", i, i, i)
		}); np46Err != nil {
			return
		}
		np46DB = d
	})
	if np46Err != nil {
		b.Fatal(np46Err)
	}
	return np46DB
}

// np46InBlock runs q (cycling $1 over the 200 table names) inside one
// BEGIN READ ONLY block of a session.
func np46InBlock(b *testing.B, q string) {
	d := np46BenchDB(b)
	s := d.NewSession()
	defer s.Close()
	if _, err := s.Exec(`BEGIN READ ONLY`); err != nil {
		b.Fatal(err)
	}
	b.ReportAllocs()
	b.ResetTimer()
	for i := range b.N {
		if _, err := s.Exec(q, fmt.Sprintf("t%03d", i%200)); err != nil {
			b.Fatal(err)
		}
	}
	b.StopTimer()
	if _, err := s.Exec(`COMMIT`); err != nil {
		b.Fatal(err)
	}
}

func BenchmarkDLCatalogColumnsInBlock200(b *testing.B) {
	np46InBlock(b, `select column_name, data_type from information_schema.columns where table_name = $1`)
}

func BenchmarkDLCatalogAttributesInBlock200(b *testing.B) {
	np46InBlock(b, `select a.attname from pg_attribute a join pg_class c on c.oid = a.attrelid where c.relname = $1 and a.attnum > 0`)
}

func BenchmarkDLPgIndexesBuild200(b *testing.B) {
	d := np46BenchDB(b)
	st := sysLookup("pg_catalog.pg_indexes")
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		if rows := st.rows(d); len(rows) != 802 {
			b.Fatalf("%d pg_indexes rows, want 802", len(rows))
		}
	}
}

func BenchmarkDLPgSettings(b *testing.B) {
	d := np46BenchDB(b)
	s := d.NewSession()
	defer s.Close()
	for _, q := range []string{`SET application_name = 'bench'`, `SET statement_timeout = '5s'`} {
		if _, err := s.Exec(q); err != nil {
			b.Fatal(err)
		}
	}
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		if _, err := s.Exec(`SELECT name, setting FROM pg_settings`); err != nil {
			b.Fatal(err)
		}
	}
}

func np46Query(b *testing.B, q string, args ...any) {
	d := np46BenchDB(b)
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		if _, err := d.Exec(q, args...); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkDLPgProcByName(b *testing.B) {
	np46Query(b, `SELECT oid, pronargs FROM pg_proc WHERE proname = $1`, "lower")
}

func BenchmarkDLPgTypeByOID(b *testing.B) {
	np46Query(b, `SELECT typname, typlen FROM pg_type WHERE oid = $1`, 1700)
}

func BenchmarkDLPgDescriptionCount(b *testing.B) {
	np46Query(b, `SELECT count(*) FROM pg_description`)
}

func BenchmarkDLInsertChecksDefaults(b *testing.B) {
	d := np46BenchDB(b)
	st, err := d.Prepare(`INSERT INTO ck (id) VALUES ($1)`)
	if err != nil {
		b.Fatal(err)
	}
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		if _, err := st.Exec(np46NextID.Add(1)); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkDLUpdateChecks(b *testing.B) {
	d := np46BenchDB(b)
	st, err := d.Prepare(`UPDATE ck SET qty = qty + 1 WHERE id = $1`)
	if err != nil {
		b.Fatal(err)
	}
	b.ReportAllocs()
	b.ResetTimer()
	for i := range b.N {
		if _, err := st.Exec(int64(-1 - i%1000)); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkDLViewPointSelect(b *testing.B) {
	np46Query(b, `SELECT a2, ub FROM vv WHERE id = $1`, 7)
}

func BenchmarkDLPointSelectParallel(b *testing.B) {
	d := sharedBenchDB(b)
	b.ReportAllocs()
	b.ResetTimer()
	var seq atomic.Int64
	b.RunParallel(func(pb *testing.PB) {
		i := seq.Add(1_000_003)
		for pb.Next() {
			i++
			if _, err := d.Exec(`SELECT id, cust, amount FROM orders WHERE id = $1`, i%100_000); err != nil {
				b.Fatal(err)
			}
		}
	})
}

func BenchmarkDLParseCacheHitParallel(b *testing.B) {
	d := np46BenchDB(b)
	const q = `SELECT id, qty, price, status FROM ck WHERE id = $1 AND status <> 'void'`
	if _, _, err := d.parses.parse(q); err != nil {
		b.Fatal(err)
	}
	b.ReportAllocs()
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			if _, _, err := d.parses.parse(q); err != nil {
				b.Fatal(err)
			}
		}
	})
}
