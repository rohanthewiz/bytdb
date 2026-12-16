package pgwire_test

// Benchmarks behind NP-48: what the server spends per protocol frame,
// apart from the statement itself. They drive the wire with a raw
// client (pre-built frames, one reused read buffer, no driver), so the
// allocations reported are nearly all the server's: pgx would add its
// own per-query objects and hide a few-allocation change.
//
//	ExtendedRaw    Bind + Execute + Sync per op: a cached prepared
//	               point read, what pgx sends per QueryRow
//	PipelinedRaw   16 x (Bind + Execute) + one Sync per op: the frames
//	               arrive together, so the per-frame read cost and the
//	               deadline re-arming dominate
//	SimpleRaw      one 'Q' select 1 per op
//	ConnectRaw     dial, startup, ReadyForQuery, Terminate per op: the
//	               accept path
//	ScanFloatText  2,000 float8 rows in text format per op: text float
//	               encoding
//	ScanTextArray  2,000 text[] rows in binary format per op
//
// This file uses only what the base tree had, so the A/B runs it
// against both.

import (
	"bufio"
	"encoding/binary"
	"io"
	"net"
	"path/filepath"
	"testing"

	"github.com/rohanthewiz/bytdb"
	"github.com/rohanthewiz/bytdb/pgwire"
	bsql "github.com/rohanthewiz/bytdb/sql"
)

// np48Rows is the table size for the point reads and the scans.
const np48Rows = 2_000

// np48Server serves a fresh database over TCP loopback and returns its
// address. Tables:
//
//	kv   id int pk, name text, f float, tags text[]   (np48Rows rows)
func np48Server(b *testing.B) string {
	b.Helper()
	e, err := bytdb.Open(filepath.Join(b.TempDir(), "w.db"), bytdb.WithSyncNever())
	if err != nil {
		b.Fatal(err)
	}
	if _, err := e.CreateTable("kv", []bytdb.Column{
		{Name: "id", Type: bytdb.TInt}, {Name: "name", Type: bytdb.TString},
		{Name: "f", Type: bytdb.TFloat}, {Name: "tags", Type: bytdb.TTextArray},
	}, "id"); err != nil {
		b.Fatal(err)
	}
	if err := e.WriteTxn(func(tx *bytdb.Txn) error {
		for i := range np48Rows {
			// A mix of float shapes: integral, fractional, small and
			// large magnitudes (the exponent forms), so the text encoder
			// sees each branch.
			f := float64(i) * 1.37
			switch i % 4 {
			case 1:
				f = float64(i) * 1e-7
			case 2:
				f = float64(i) * 1e17
			case 3:
				f = float64(i)
			}
			if err := tx.Insert("kv", i, "name-of-row", f, `{alpha,"b c",NULL,delta}`); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		b.Fatal(err)
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		b.Fatal(err)
	}
	srv := pgwire.NewServer(bsql.New(e))
	go srv.Serve(ln)
	b.Cleanup(func() {
		srv.Close()
		e.Close()
	})
	return ln.Addr().String()
}

// rawClient is a minimal protocol-3.0 client: frames are appended to
// out and written in one call; replies are read and discarded until
// ReadyForQuery.
type rawClient struct {
	nc  net.Conn
	r   *bufio.Reader
	out []byte
	in  []byte // reused message body buffer
}

func dialRaw(b *testing.B, addr string) *rawClient {
	b.Helper()
	nc, err := net.Dial("tcp", addr)
	if err != nil {
		b.Fatal(err)
	}
	c := &rawClient{nc: nc, r: bufio.NewReaderSize(nc, 64<<10)}
	c.startup(b)
	return c
}

// startup sends the startup packet and waits for ReadyForQuery.
func (c *rawClient) startup(b *testing.B) {
	c.out = c.out[:0]
	c.out = append(c.out, 0, 0, 0, 0)
	c.out = binary.BigEndian.AppendUint32(c.out, 196608) // 3.0
	c.out = append(c.out, "user\x00bench\x00database\x00bench\x00\x00"...)
	binary.BigEndian.PutUint32(c.out, uint32(len(c.out)))
	c.flush(b)
	c.waitReady(b)
}

// msg appends one typed frame whose body is body.
func (c *rawClient) msg(typ byte, body []byte) {
	c.out = append(c.out, typ)
	c.out = binary.BigEndian.AppendUint32(c.out, uint32(len(body)+4))
	c.out = append(c.out, body...)
}

func (c *rawClient) flush(b *testing.B) {
	if _, err := c.nc.Write(c.out); err != nil {
		b.Fatal(err)
	}
	c.out = c.out[:0]
}

// waitReady reads replies until ReadyForQuery, failing on an
// ErrorResponse. It returns the number of DataRows seen.
func (c *rawClient) waitReady(b *testing.B) int {
	rows := 0
	var hdr [5]byte
	for {
		if _, err := io.ReadFull(c.r, hdr[:]); err != nil {
			b.Fatal(err)
		}
		n := int(binary.BigEndian.Uint32(hdr[1:])) - 4
		if cap(c.in) < n {
			c.in = make([]byte, n)
		}
		body := c.in[:n]
		if _, err := io.ReadFull(c.r, body); err != nil {
			b.Fatal(err)
		}
		switch hdr[0] {
		case 'E':
			b.Fatalf("server error: %q", body)
		case 'D':
			rows++
		case 'Z':
			return rows
		}
	}
}

func (c *rawClient) close() {
	c.out = c.out[:0]
	c.msg('X', nil)
	c.nc.Write(c.out)
	c.nc.Close()
}

// parseBody builds a Parse body: statement name, query, parameter OIDs.
func parseBody(name, query string, oids ...uint32) []byte {
	b := append([]byte(name), 0)
	b = append(append(b, query...), 0)
	b = binary.BigEndian.AppendUint16(b, uint16(len(oids)))
	for _, o := range oids {
		b = binary.BigEndian.AppendUint32(b, o)
	}
	return b
}

// bindInt8Body builds a Bind of the unnamed portal to stmt with one
// binary int8 parameter, every result column in format resFmt.
func bindInt8Body(stmt string, v int64, resFmt uint16) []byte {
	b := append([]byte{0}, stmt...) // portal "" then the statement name
	b = append(b, 0)
	b = binary.BigEndian.AppendUint16(b, 1) // one parameter format
	b = binary.BigEndian.AppendUint16(b, 1) // binary
	b = binary.BigEndian.AppendUint16(b, 1) // one parameter
	b = binary.BigEndian.AppendUint32(b, 8)
	b = binary.BigEndian.AppendUint64(b, uint64(v))
	b = binary.BigEndian.AppendUint16(b, 1) // one result format
	return binary.BigEndian.AppendUint16(b, resFmt)
}

// bindNoParamsBody binds the unnamed portal to stmt, no parameters, all
// results in format resFmt.
func bindNoParamsBody(stmt string, resFmt uint16) []byte {
	b := append([]byte{0}, stmt...)
	b = append(b, 0)
	b = binary.BigEndian.AppendUint16(b, 0)
	b = binary.BigEndian.AppendUint16(b, 0)
	b = binary.BigEndian.AppendUint16(b, 1)
	return binary.BigEndian.AppendUint16(b, resFmt)
}

// executeBody is Execute of the unnamed portal, no row limit.
var executeBody = []byte{0, 0, 0, 0, 0}

// prepareRaw parses a named statement and waits for its Sync.
func (c *rawClient) prepareRaw(b *testing.B, name, query string, oids ...uint32) {
	c.msg('P', parseBody(name, query, oids...))
	c.msg('S', nil)
	c.flush(b)
	c.waitReady(b)
}

// BenchmarkNP48ExtendedRaw: one prepared point read per op, as a
// driver's statement cache sends it.
func BenchmarkNP48ExtendedRaw(b *testing.B) {
	c := dialRaw(b, np48Server(b))
	defer c.close()
	c.prepareRaw(b, "s1", "select name from kv where id = $1", 20)
	binds := make([][]byte, 64)
	for i := range binds {
		binds[i] = bindInt8Body("s1", int64(i), 1)
	}
	b.ReportAllocs()
	b.ResetTimer()
	for i := range b.N {
		c.msg('B', binds[i%len(binds)])
		c.msg('E', executeBody)
		c.msg('S', nil)
		c.flush(b)
		if n := c.waitReady(b); n != 1 {
			b.Fatalf("got %d rows", n)
		}
	}
}

// np48Pipeline is how many Bind/Execute pairs one PipelinedRaw op sends
// ahead of its Sync.
const np48Pipeline = 16

// BenchmarkNP48PipelinedRaw: 16 point reads in one Sync segment per op.
func BenchmarkNP48PipelinedRaw(b *testing.B) {
	c := dialRaw(b, np48Server(b))
	defer c.close()
	c.prepareRaw(b, "s1", "select name from kv where id = $1", 20)
	binds := make([][]byte, np48Pipeline)
	for i := range binds {
		binds[i] = bindInt8Body("s1", int64(i*7), 1)
	}
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		for _, bd := range binds {
			c.msg('B', bd)
			c.msg('E', executeBody)
		}
		c.msg('S', nil)
		c.flush(b)
		if n := c.waitReady(b); n != np48Pipeline {
			b.Fatalf("got %d rows", n)
		}
	}
}

// BenchmarkNP48SimpleRaw: one simple-protocol select 1 per op.
func BenchmarkNP48SimpleRaw(b *testing.B) {
	c := dialRaw(b, np48Server(b))
	defer c.close()
	q := append([]byte("select 1"), 0)
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		c.msg('Q', q)
		c.flush(b)
		if n := c.waitReady(b); n != 1 {
			b.Fatalf("got %d rows", n)
		}
	}
}

// BenchmarkNP48ConnectRaw: a whole connection per op, startup through
// Terminate. The server's goroutine may still be tearing the previous
// connection down while the next one starts; that is part of the
// steady state being measured.
func BenchmarkNP48ConnectRaw(b *testing.B) {
	addr := np48Server(b)
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		c := dialRaw(b, addr)
		c.close()
	}
}

// benchScanRaw drains query's rows per op in result format resFmt.
func benchScanRaw(b *testing.B, query string, resFmt uint16) {
	c := dialRaw(b, np48Server(b))
	defer c.close()
	c.prepareRaw(b, "q", query)
	bind := bindNoParamsBody("q", resFmt)
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		c.msg('B', bind)
		c.msg('E', executeBody)
		c.msg('S', nil)
		c.flush(b)
		if n := c.waitReady(b); n != np48Rows {
			b.Fatalf("got %d rows", n)
		}
	}
}

// BenchmarkNP48ScanFloatText: text float8 encoding, 2,000 rows.
func BenchmarkNP48ScanFloatText(b *testing.B) {
	benchScanRaw(b, "select f from kv", 0)
}

// BenchmarkNP48ScanTextArrayBinary: binary text[] encoding, 2,000 rows.
func BenchmarkNP48ScanTextArrayBinary(b *testing.B) {
	benchScanRaw(b, "select tags from kv", 1)
}
