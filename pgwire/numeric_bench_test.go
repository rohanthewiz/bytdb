package pgwire_test

// A numeric fetch through pgx (N-059). pgx's default extended protocol
// asks for binary results, so every numeric goes through
// appendNumericBinary; the simple protocol returns AppendText's form.
// The table is TPC-H lineitem's four numeric(15,2) columns (the shape
// sql/numeric_workload_bench_test.go uses), 10,000 rows, beside the
// same values as float8 for scale.
//
// Measured 2026-11-28 (Apple M4, -count 6, means), before and after
// N-059 moved appendNumericBinary onto AppendText and a stack buffer:
//
//	                         before     after    allocs/row before → after
//	binary (pgx default)     7.03 ms   3.60 ms   22.6 → 7.0
//	text (simple protocol)   3.12 ms   3.16 ms    7.0 → 7.0
//	float8, binary           1.80 ms   1.83 ms    6.8 → 6.8
//
// Binary had been the slowest way to fetch a numeric, at 2.25× text; it
// now costs about what text does. Per value (BenchmarkAppendNumericBinary,
// in numeric_internal_test.go) the encoder went from 111 ns and 3
// allocations to 36 ns and none for a small-form value.

import (
	"context"
	"fmt"
	"net"
	"path/filepath"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"

	"github.com/rohanthewiz/bytdb"
	"github.com/rohanthewiz/bytdb/pgwire"
	bsql "github.com/rohanthewiz/bytdb/sql"
)

const numericWireRows = 10_000

// numericWireServer serves tables li (numeric) and lif (float8) holding
// the same numericWireRows rows and returns a pgx connection to it.
func numericWireServer(b *testing.B) *pgx.Conn {
	b.Helper()
	e, err := bytdb.Open(filepath.Join(b.TempDir(), "n.db"), bytdb.WithSyncNever())
	if err != nil {
		b.Fatal(err)
	}
	d := bsql.New(e)
	for _, q := range []string{
		`CREATE TABLE li (id int primary key, quantity numeric(15,2), price numeric(15,2), discount numeric(15,2), tax numeric(15,2))`,
		`CREATE TABLE lif (id int primary key, quantity float8, price float8, discount float8, tax float8)`,
	} {
		if _, err := d.Exec(q); err != nil {
			b.Fatal(err)
		}
	}
	for _, t := range []string{"li", "lif"} {
		for start := 0; start < numericWireRows; start += 1000 {
			var sb strings.Builder
			sb.WriteString("INSERT INTO " + t + " VALUES ")
			for i := start; i < start+1000; i++ {
				if i > start {
					sb.WriteByte(',')
				}
				price := 90000 + (i*7919)%10400000 // cents, TPC-H's range
				fmt.Fprintf(&sb, "(%d, %d.00, %d.%02d, 0.%02d, 0.%02d)", i, 1+i%50, price/100, price%100, i%11, i%9)
			}
			if _, err := d.Exec(sb.String()); err != nil {
				b.Fatal(err)
			}
		}
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		b.Fatal(err)
	}
	srv := pgwire.NewServer(d)
	go srv.Serve(ln)
	b.Cleanup(func() {
		srv.Close()
		e.Close()
	})
	c, err := pgx.Connect(context.Background(), fmt.Sprintf("postgres://bench@%s/bench", ln.Addr()))
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(func() { c.Close(context.Background()) })
	return c
}

// benchNumericFetch drains table t's four value columns per iteration.
// Rows are not scanned into Go values: what is measured is the server's
// encoding and the transfer, not pgx's decoding.
func benchNumericFetch(b *testing.B, t string, mode pgx.QueryExecMode) {
	c := numericWireServer(b)
	ctx := context.Background()
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		rows, err := c.Query(ctx, `select quantity, price, discount, tax from `+t, mode)
		if err != nil {
			b.Fatal(err)
		}
		n := 0
		for rows.Next() {
			n++
		}
		if err := rows.Err(); err != nil || n != numericWireRows {
			b.Fatalf("fetched %d rows: %v", n, err)
		}
	}
}

func BenchmarkNumericWireFetchBinary(b *testing.B) {
	benchNumericFetch(b, "li", pgx.QueryExecModeCacheStatement)
}

func BenchmarkNumericWireFetchBinaryFloat(b *testing.B) {
	benchNumericFetch(b, "lif", pgx.QueryExecModeCacheStatement)
}

func BenchmarkNumericWireFetchText(b *testing.B) {
	benchNumericFetch(b, "li", pgx.QueryExecModeSimpleProtocol)
}
