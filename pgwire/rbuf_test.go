package pgwire

import (
	"bufio"
	"bytes"
	"encoding/binary"
	"io"
	"path/filepath"
	"testing"

	"github.com/rohanthewiz/bytdb"
	"github.com/rohanthewiz/bytdb/sql"
)

// TestRbufByte covers rbuf.byte's short-read latch: the first read
// past the end sets bad and returns 0, and once latched every later
// read — even with bytes available — stays bad, so a caller can parse
// a whole message and check the flag once at the end.
func TestRbufByte(t *testing.T) {
	r := &rbuf{b: []byte{0xAB}}
	if v := r.byte(); v != 0xAB || r.bad {
		t.Fatalf("first byte: got 0x%02x bad=%v", v, r.bad)
	}
	// Buffer exhausted: the read fails and latches bad.
	if v := r.byte(); v != 0 || !r.bad {
		t.Fatalf("short read: got 0x%02x bad=%v; want 0, true", v, r.bad)
	}
	// Latched: bytes appearing later must not un-stick the flag.
	r.b = []byte{0xCD}
	if v := r.byte(); v != 0 || !r.bad {
		t.Fatalf("latched read: got 0x%02x bad=%v; want 0, true", v, r.bad)
	}
}

func makeWireFrame(typ byte, body []byte) []byte {
	out := make([]byte, 1+4+len(body))
	out[0] = typ
	binary.BigEndian.PutUint32(out[1:5], uint32(4+len(body)))
	copy(out[5:], body)
	return out
}

// TestLoneExecuteBeforeSync (NP-09): loneExecuteBeforeSync must return true
// ONLY when unread buffered bytes prove zero or more complete Close messages
// followed immediately by Sync, and false on empty, Flush, Parse/Execute,
// truncated, or malformed buffers.
func TestLoneExecuteBeforeSync(t *testing.T) {
	syncFrame := makeWireFrame(msgSync, nil)
	flushFrame := makeWireFrame(msgFlush, nil)
	closePortal := makeWireFrame(msgClose, []byte{'P', 0})
	closeStmt := makeWireFrame(msgClose, append([]byte{'S'}, append([]byte("s1"), 0)...))
	parseFrame := makeWireFrame(msgParse, []byte{0, 'S', 'E', 'L', 'E', 'C', 'T', ' ', '1', 0, 0, 0})

	badHugeClose := []byte{msgClose, 0xFF, 0xFF, 0xFF, 0xFF, 'P', 0}
	badTinyClose := []byte{msgClose, 0, 0, 0, 2, msgSync, 0, 0, 0, 4}

	cases := []struct {
		name string
		buf  []byte
		want bool
	}{
		{"empty_buffer", nil, false},
		{"sync_only", syncFrame, true},
		{"close_portal_then_sync", append(append([]byte(nil), closePortal...), syncFrame...), true},
		{"close_portal_and_stmt_then_sync", append(append(append([]byte(nil), closePortal...), closeStmt...), syncFrame...), true},
		{"flush_only", flushFrame, false},
		{"close_then_flush", append(append([]byte(nil), closePortal...), flushFrame...), false},
		{"parse_then_sync", append(append([]byte(nil), parseFrame...), syncFrame...), false},
		{"close_without_sync", closePortal, false},
		{"truncated_close_header", closePortal[:3], false},
		{"truncated_close_body", closeStmt[:len(closeStmt)-1], false},
		{"malformed_huge_close_len", badHugeClose, false},
		{"malformed_tiny_close_len", badTinyClose, false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			br := bufio.NewReader(bytes.NewReader(tc.buf))
			if len(tc.buf) > 0 {
				// Fill bufio.Reader's internal buffer as happens after ReadByte.
				if _, err := br.Peek(1); err != nil {
					t.Fatalf("Peek: %v", err)
				}
			}
			c := &conn{r: br}
			if got := c.loneExecuteBeforeSync(); got != tc.want {
				t.Fatalf("loneExecuteBeforeSync(%s) = %v, want %v", tc.name, got, tc.want)
			}
		})
	}
}

// TestExecuteImplicitModeNP09 (NP-09): verify directly on conn.execute that
// [Execute][Close][Sync] stays in autocommit (TxIdle, preserving OCC retries)
// while [Execute][Flush] and an empty trailing buffer (TCP/4 KiB split) arm
// an implicit transaction (TxInBlock until Sync).
func TestExecuteImplicitModeNP09(t *testing.T) {
	e, err := bytdb.Open(filepath.Join(t.TempDir(), "np09.db"), bytdb.WithConcurrentWrites())
	if err != nil {
		t.Fatal(err)
	}
	defer e.Close()
	db := sql.New(e)
	if _, err := db.Exec(`create table t (id int primary key)`); err != nil {
		t.Fatal(err)
	}
	srv := NewServer(db)

	parseBody := func(q string) []byte {
		b := append([]byte{0}, q...)
		return append(b, 0, 0, 0)
	}
	bindBody := []byte{0, 0, 0, 0, 0, 0, 0, 0}
	execBody := []byte{0, 0, 0, 0, 0}

	runExec := func(q string, trailing []byte) (armed bool, status sql.TxStatus) {
		br := bufio.NewReader(bytes.NewReader(trailing))
		if len(trailing) > 0 {
			_, _ = br.Peek(1)
		}
		c := &conn{
			srv:     srv,
			r:       br,
			w:       bufio.NewWriter(io.Discard),
			sess:    db.NewSession(),
			stmts:   map[string]*prepared{},
			portals: map[string]*portal{},
		}
		defer c.sess.Close()
		c.parse(&rbuf{b: parseBody(q)})
		c.bind(&rbuf{b: bindBody})
		c.execute(&rbuf{b: execBody})
		return c.implicitArmed, c.sess.Status()
	}

	syncFrame := makeWireFrame(msgSync, nil)
	closePortal := makeWireFrame(msgClose, []byte{'P', 0})
	flushFrame := makeWireFrame(msgFlush, nil)

	// 1. [Execute][Close][Sync] -> autocommit (TxIdle, not armed).
	armed, st := runExec(`insert into t values (1)`, append(append([]byte(nil), closePortal...), syncFrame...))
	if armed || st != sql.TxIdle {
		t.Fatalf("[Execute][Close][Sync]: armed=%v status=%v, want false TxIdle", armed, st)
	}

	// 2. [Execute][Flush] -> implicit transaction open (TxActive, armed).
	armed, st = runExec(`insert into t values (2)`, flushFrame)
	if !armed || st != sql.TxActive {
		t.Fatalf("[Execute][Flush]: armed=%v status=%v, want true TxActive", armed, st)
	}

	// 3. [Execute] with empty buffer (TCP / 4 KiB split) -> implicit transaction open.
	armed, st = runExec(`insert into t values (3)`, nil)
	if !armed || st != sql.TxActive {
		t.Fatalf("[Execute] empty buffer: armed=%v status=%v, want true TxActive", armed, st)
	}
}
