package pgwire

// Tests behind NP-48 (pgwire per-frame costs): the reused body buffer
// and what must not alias it, the buffered-frame check that lets the
// session loop skip its read deadlines and the deadlines it must still
// arm, the reused cancellation scope, framing in the reused send
// buffer, and the binary text[] encoder against the one it replaced.

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/rohanthewiz/bytdb"
	"github.com/rohanthewiz/bytdb/sql"
)

// TestNP48ReadBodyInto: small bodies land in the scratch buffer, which
// grows by powers of two and is reused; bodies past readBufRetain get
// their own buffer and leave the scratch alone; bodies past
// readBodyPrealloc take the growing bytes.Buffer path; and the error
// contract is as before (io.EOF only on a clean boundary).
func TestNP48ReadBodyInto(t *testing.T) {
	read := func(body []byte, scratch *[]byte) []byte {
		t.Helper()
		f := frame('X', body)[1:] // readBodyInto reads from the length on
		got, err := readBodyInto(bufio.NewReader(bytes.NewReader(f)), maxMsgLen, scratch)
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(got, body) {
			t.Fatalf("read %d bytes, want %d", len(got), len(body))
		}
		return got
	}
	var scratch []byte
	if got := read(nil, &scratch); got != nil || scratch != nil {
		t.Fatal("an empty body should read as nil without touching the scratch")
	}
	got := read([]byte("abc"), &scratch)
	if cap(scratch) != 256 || &got[0] != &scratch[0] {
		t.Fatalf("a 3-byte body: scratch cap %d, aliased %v", cap(scratch), &got[0] == &scratch[0])
	}
	first := &scratch[0]
	read(bytes.Repeat([]byte{1}, 200), &scratch)
	if &scratch[0] != first {
		t.Fatal("a body within the scratch's capacity reallocated it")
	}
	read(bytes.Repeat([]byte{2}, 1000), &scratch)
	if cap(scratch) != 1024 {
		t.Fatalf("a 1000-byte body grew the scratch to %d, want 1024", cap(scratch))
	}
	big := bytes.Repeat([]byte{3}, readBufRetain+1)
	if got := read(big, &scratch); &got[0] == &scratch[0] || cap(scratch) != 1024 {
		t.Fatal("a body past readBufRetain used or grew the scratch")
	}
	huge := bytes.Repeat([]byte{4}, readBodyPrealloc+1)
	read(huge, &scratch)
	read(huge, nil)
	read([]byte("xyz"), nil)

	// Errors: a clean EOF before the length, a short body, a bad length.
	if _, err := readBodyInto(bufio.NewReader(bytes.NewReader(nil)), maxMsgLen, &scratch); err != io.EOF {
		t.Fatalf("empty stream: %v, want io.EOF", err)
	}
	short := frame('X', []byte("abcdef"))[1:9] // length plus 4 of 6 body bytes
	if _, err := readBodyInto(bufio.NewReader(bytes.NewReader(short)), maxMsgLen, &scratch); err != io.ErrUnexpectedEOF {
		t.Fatalf("short body: %v, want io.ErrUnexpectedEOF", err)
	}
	noBody := frame('X', []byte("abcdef"))[1:5] // the length alone
	if _, err := readBodyInto(bufio.NewReader(bytes.NewReader(noBody)), maxMsgLen, &scratch); err != io.EOF {
		t.Fatalf("missing body: %v, want io.EOF (ReadFull read nothing)", err)
	}
	if _, err := readBodyInto(bufio.NewReader(bytes.NewReader([]byte{0, 0, 0, 2})), maxMsgLen, &scratch); err == nil {
		t.Fatal("a length under 4 should be refused")
	}
}

// TestNP48FrameBuffered: whole frames are reported buffered, partial
// ones (header or body short) are not, and a hostile length cannot wrap
// the comparison.
func TestNP48FrameBuffered(t *testing.T) {
	for _, tc := range []struct {
		name string
		in   []byte
		want bool
	}{
		{"empty", nil, false},
		{"type byte only", []byte{'S'}, false},
		{"header short", []byte{'S', 0, 0, 0}, false},
		{"bodyless frame", frame('S', nil), true},
		{"whole frame", frame('Q', []byte("select 1\x00")), true},
		{"whole frame then more", append(frame('S', nil), 'Q', 0), true},
		{"body short", frame('Q', []byte("select 1\x00"))[:8], false},
		{"length 2^32-1", []byte{'Q', 0xff, 0xff, 0xff, 0xff, 1, 2}, false},
	} {
		c := &conn{r: bufio.NewReader(bytes.NewReader(tc.in))}
		if len(tc.in) > 0 {
			c.r.Peek(1) // fill the buffer, as a previous read would have
		}
		if got := c.frameBuffered(); got != tc.want {
			t.Errorf("%s: frameBuffered = %v, want %v", tc.name, got, tc.want)
		}
	}
}

// bindFrameBody builds a Bind body for the unnamed portal of the
// unnamed statement with one parameter in format f.
func bindFrameBody(f int, raw []byte, null bool) []byte {
	var b wbuf
	b.cstr("")
	b.cstr("")
	b.int16(1)
	b.int16(f)
	b.int16(1)
	if null {
		b.int32(-1)
	} else {
		b.int32(len(raw))
		b.raw(raw)
	}
	b.int16(0)
	return b
}

// TestNP48BodyNotRetained: a bound portal's arguments must not alias the
// message body, which now lives in the connection's reused buffer and is
// overwritten by the next frame. For every parameter type in both
// formats, the Bind is read through readBodyInto exactly as run reads
// it, the arguments are rendered, the buffer is scribbled over, and the
// rendering must not change.
func TestNP48BodyNotRetained(t *testing.T) {
	c, out := newDriveConn(t)
	be8 := func(v uint64) []byte { return binary.BigEndian.AppendUint64(nil, v) }
	be4 := func(v uint32) []byte { return binary.BigEndian.AppendUint32(nil, v) }
	uuid := []byte{0xa0, 0xee, 0xbc, 0x99, 0x9c, 0x0b, 0x4e, 0xf8, 0xbb, 0x6d, 0x6b, 0xb9, 0xbd, 0x38, 0x0a, 0x11}
	arr, err := appendTextArrayBinary(nil, `{a,"b c",NULL}`)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		oid    uint32
		format int
		raw    []byte
	}{
		{oidInt8, fmtText, []byte("42")},
		{oidInt8, fmtBinary, be8(42)},
		{oidInt4, fmtBinary, be4(7)},
		{oidFloat8, fmtText, []byte("1.5")},
		{oidFloat8, fmtBinary, be8(math.Float64bits(1.5))},
		{oidBool, fmtText, []byte("t")},
		{oidBool, fmtBinary, []byte{1}},
		{oidText, fmtText, []byte("hello")},
		{oidText, fmtBinary, []byte("hello")},
		{0, fmtText, []byte("untyped")},
		{oidBytea, fmtText, []byte(`\x0102ff`)},
		{oidBytea, fmtText, []byte("plain")},
		{oidBytea, fmtBinary, []byte{1, 2, 3}},
		{oidUUID, fmtText, []byte("a0eebc99-9c0b-4ef8-bb6d-6bb9bd380a11")},
		{oidUUID, fmtBinary, uuid},
		{oidDate, fmtText, []byte("2024-01-02")},
		{oidDate, fmtBinary, be4(100)},
		{oidTimestamp, fmtText, []byte("2024-01-02 03:04:05")},
		{oidTimestamptz, fmtBinary, be8(1e12)},
		{oidJSON, fmtText, []byte(`{"a": 1}`)},
		{oidJSON, fmtBinary, []byte(`[1,2]`)},
		{oidJSONB, fmtText, []byte(`{"b":2,"a":1}`)},
		{oidJSONB, fmtBinary, append([]byte{1}, `{"a":"x"}`...)},
		{oidNumeric, fmtText, []byte("1.25")},
		{oidInterval, fmtText, []byte("1 day 02:00")},
		{oidInterval, fmtBinary, append(be8(1e6), append(be4(2), be4(3)...)...)},
		{bytdb.CITextOID, fmtText, []byte("MiXeD")},
		{bytdb.CITextOID, fmtBinary, []byte("MiXeD")},
		{oidTextArray, fmtText, []byte(`{x,"y z"}`)},
		{oidTextArray, fmtBinary, arr},
		{oidBit, fmtText, []byte("101")},
		{oidVarBit, fmtBinary, append(be4(3), 0xa0)},
		{oidMoney, fmtText, []byte("$1.25")},
		{oidMoney, fmtBinary, be8(125)},
		{oidText, fmtText, nil}, // NULL
	} {
		name := fmt.Sprintf("oid %d format %d %q", tc.oid, tc.format, tc.raw)
		c.parse(&rbuf{b: parseBody("", "select $1", tc.oid)})
		if code := flushErrState(t, c, out); code != "" {
			t.Fatalf("%s: Parse failed with %s", name, code)
		}
		f := frame(msgBind, bindFrameBody(tc.format, tc.raw, tc.raw == nil))[1:]
		body, err := readBodyInto(bufio.NewReader(bytes.NewReader(f)), maxMsgLen, &c.readBuf)
		if err != nil {
			t.Fatal(err)
		}
		c.bind(&rbuf{b: body})
		if code := flushErrState(t, c, out); code != "" {
			t.Fatalf("%s: Bind failed with %s", name, code)
		}
		before := fmt.Sprintf("%#v", c.portals[""].args)
		scribble := c.readBuf[:cap(c.readBuf)]
		for i := range scribble {
			scribble[i] = 0xEE
		}
		if after := fmt.Sprintf("%#v", c.portals[""].args); after != before {
			t.Fatalf("%s: the bound arguments changed with the body buffer:\n before %s\n after  %s",
				name, before, after)
		}
		for _, v := range c.bindVals[:cap(c.bindVals)] {
			if v != nil {
				t.Fatalf("%s: Bind's scratch still holds a body slice", name)
			}
		}
	}
}

// parseBody builds a Parse body with declared parameter OIDs.
func parseBody(name, query string, oids ...uint32) []byte {
	var b wbuf
	b.cstr(name)
	b.cstr(query)
	b.int16(len(oids))
	for _, o := range oids {
		b.int32(int(o))
	}
	return b
}

// TestNP48BindScratchCap: a Bind with more parameters than
// maxBindScratch is served from fresh slices, leaving the connection's
// scratch at its small size.
func TestNP48BindScratchCap(t *testing.T) {
	c, out := newDriveConn(t)
	n := maxBindScratch + 1
	q := "select " + strings.TrimSuffix(strings.Repeat("$%d + ", n), " + ")
	args := make([]any, n)
	for i := range args {
		args[i] = i + 1
	}
	c.parse(&rbuf{b: parseBody("", fmt.Sprintf(q, args...))})
	var b wbuf
	b.cstr("")
	b.cstr("")
	b.int16(0)
	b.int16(n)
	for range n {
		b.int32(1)
		b.raw([]byte("1"))
	}
	b.int16(0)
	c.bind(&rbuf{b: b})
	if code := flushErrState(t, c, out); code != "" {
		t.Fatalf("Bind of %d parameters failed with %s", n, code)
	}
	if cap(c.bindVals) > maxBindScratch || cap(c.bindNulls) > maxBindScratch {
		t.Fatalf("scratch grew to %d / %d", cap(c.bindVals), cap(c.bindNulls))
	}
}

// TestNP48CancelScope: one scope serves statement after statement; a
// cancel between statements is a no-op; a cancel during one cancels
// that statement's context, and the next statement gets a fresh one.
func TestNP48CancelScope(t *testing.T) {
	c := &conn{}
	ctx1 := c.armCancel()
	c.disarmCancel()
	c.cancelQuery() // between statements: nothing to cancel
	if ctx1.Err() != nil {
		t.Fatal("a cancel between statements canceled the scope")
	}
	ctx2 := c.armCancel()
	if ctx2 != ctx1 {
		t.Fatal("an unused scope was not reused")
	}
	c.cancelQuery()
	if !errors.Is(ctx2.Err(), context.Canceled) {
		t.Fatal("a cancel during a statement did not cancel it")
	}
	c.disarmCancel()
	ctx3 := c.armCancel()
	if ctx3 == ctx2 || ctx3.Err() != nil {
		t.Fatal("the statement after a cancel did not get a fresh scope")
	}
	c.disarmCancel()
	c.releaseCancel()
	if ctx3.Err() == nil {
		t.Fatal("releaseCancel left the scope open")
	}
}

// TestNP48CommandTags: tags appended in place read as fmt rendered them.
func TestNP48CommandTags(t *testing.T) {
	c, out := newDriveConn(t)
	for _, tc := range []struct {
		cmd  string
		res  sql.Result
		want string
	}{
		{"SELECT", sql.Result{Rows: make([][]any, 3)}, "SELECT 3"},
		{"SELECT", sql.Result{}, "SELECT 0"},
		{"INSERT", sql.Result{RowsAffected: 12}, "INSERT 0 12"},
		{"UPDATE", sql.Result{RowsAffected: 1234567}, "UPDATE 1234567"},
		{"DELETE", sql.Result{RowsAffected: 0}, "DELETE 0"},
		{"CREATE TABLE", sql.Result{}, "CREATE TABLE"},
		{"COMMIT", sql.Result{Tag: "ROLLBACK"}, "ROLLBACK"},
		{"SELECT", sql.Result{Tag: "UPDATE", RowsAffected: 5}, "UPDATE 5"},
	} {
		c.sendCommandComplete(tc.cmd, &tc.res)
		c.w.Flush()
		b := out.Bytes()
		want := frame(msgCommandComplete, append([]byte(tc.want), 0))
		if !bytes.Equal(b, want) {
			t.Errorf("%s: sent %q, want %q", tc.cmd, b, want)
		}
		out.Reset()
	}
}

// oldEncodeTextArrayBinary is the encoder before NP-48: parse the
// literal into elements, then encode them into a fresh slice.
func oldEncodeTextArrayBinary(literal string) ([]byte, error) {
	elems, err := bytdb.ParseTextArray(literal)
	if err != nil {
		return nil, err
	}
	i32 := func(buf []byte, n int32) []byte {
		return binary.BigEndian.AppendUint32(buf, uint32(n))
	}
	hasNull := int32(0)
	for _, e := range elems {
		if e == nil {
			hasNull = 1
		}
	}
	if len(elems) == 0 {
		buf := i32(nil, 0)
		buf = i32(buf, 0)
		return i32(buf, oidText), nil
	}
	buf := i32(nil, 1)
	buf = i32(buf, hasNull)
	buf = i32(buf, oidText)
	buf = i32(buf, int32(len(elems)))
	buf = i32(buf, 1)
	for _, e := range elems {
		if e == nil {
			buf = i32(buf, -1)
			continue
		}
		s := e.(string)
		buf = i32(buf, int32(len(s)))
		buf = append(buf, s...)
	}
	return buf, nil
}

var np48Arrays = []string{
	`{}`, ` { } `, `{a}`, `{a,b,c}`, `{ a , b }`, `{"a b",c}`, `{""}`, `{NULL}`,
	`{null,NuLl,"NULL"}`, `{"a\"b"}`, `{"a\\b"}`, `{x,NULL,"y\"z",""}`, `{é,"日本"}`,
	`{"a\"}`, `{a,}`, `{{a}}`, `x`, ``, `{a"b}`,
}

// TestNP48TextArrayBinary: the walking encoder writes exactly the old
// encoder's bytes after any prefix, and on a malformed literal returns
// the prefix untouched with the same error.
func TestNP48TextArrayBinary(t *testing.T) {
	for _, s := range np48Arrays {
		np48CheckArray(t, s)
	}
}

func np48CheckArray(t *testing.T, s string) {
	t.Helper()
	prefix := []byte("prefix")
	got, gerr := appendTextArrayBinary(prefix, s)
	want, werr := oldEncodeTextArrayBinary(s)
	if (gerr == nil) != (werr == nil) || (gerr != nil && gerr.Error() != werr.Error()) {
		t.Fatalf("%q: error %v, want %v", s, gerr, werr)
	}
	if gerr != nil {
		if string(got) != "prefix" {
			t.Fatalf("%q: a refused literal left %q in dst", s, got)
		}
		return
	}
	if !bytes.Equal(got, append([]byte("prefix"), want...)) {
		t.Fatalf("%q: encoded % x, want prefix + % x", s, got, want)
	}
	// And the decoder reads it back as the canonical literal.
	back, err := decodeTextArrayBinary(got[len("prefix"):])
	if err != nil {
		t.Fatalf("%q: decode: %v", s, err)
	}
	canon, _ := bytdb.ParseTextArray(s)
	if back != bytdb.FormatTextArray(canon) {
		t.Fatalf("%q: decodes to %q", s, back)
	}
}

func FuzzNP48TextArrayBinary(f *testing.F) {
	for _, s := range np48Arrays {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, s string) {
		np48CheckArray(t, s)
	})
}

// countingListener counts the SetReadDeadline calls on the connections
// it accepts.
type countingListener struct {
	net.Listener
	n *atomic.Int64
}

func (l countingListener) Accept() (net.Conn, error) {
	nc, err := l.Listener.Accept()
	if err != nil {
		return nil, err
	}
	return countingConn{nc, l.n}, nil
}

type countingConn struct {
	net.Conn
	n *atomic.Int64
}

func (c countingConn) SetReadDeadline(t time.Time) error {
	c.n.Add(1)
	return c.Conn.SetReadDeadline(t)
}

// np48Serve serves a fresh database through a counting listener and
// returns its address and the counter.
func np48Serve(t *testing.T, cfg func(*Server)) (string, *atomic.Int64) {
	t.Helper()
	e, err := bytdb.Open(filepath.Join(t.TempDir(), "w.db"), bytdb.WithSyncNever())
	if err != nil {
		t.Fatal(err)
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	n := &atomic.Int64{}
	srv := NewServer(sql.New(e))
	if cfg != nil {
		cfg(srv)
	}
	go srv.Serve(countingListener{ln, n})
	t.Cleanup(func() {
		srv.Close()
		e.Close()
	})
	return ln.Addr().String(), n
}

// np48Startup dials addr and completes the startup handshake.
func np48Startup(t *testing.T, addr string) (net.Conn, *bufio.Reader) {
	t.Helper()
	nc, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { nc.Close() })
	var b wbuf
	b.int32(0)
	b.int32(protoVersion3)
	b.cstr("user")
	b.cstr("np48")
	b.byte(0)
	binary.BigEndian.PutUint32(b, uint32(len(b)))
	if _, err := nc.Write(b); err != nil {
		t.Fatal(err)
	}
	r := bufio.NewReader(nc)
	np48WaitReady(t, r)
	return nc, r
}

// np48WaitReady reads backend messages through ReadyForQuery and
// returns their types.
func np48WaitReady(t *testing.T, r *bufio.Reader) string {
	t.Helper()
	var types []byte
	for {
		typ, body, err := readMessage(r)
		if err != nil {
			t.Fatalf("after %q: %v", types, err)
		}
		if typ == msgErrorResponse {
			t.Fatalf("server error: %q", body)
		}
		types = append(types, typ)
		if typ == msgReadyForQuery {
			return string(types)
		}
	}
}

// TestNP48PipelinedDeadlines: a pipelined batch whose frames arrive
// together arms the read deadline only for the frames that may wait on
// the socket, not twice per frame. 16 Bind/Execute pairs and a Sync are
// 33 frames, which cost 66 SetReadDeadline calls before NP-48. Now: the
// first frame's two (the buffer was empty), and the idle arm before
// the wait that follows ReadyForQuery. A segment boundary inside the
// batch can add a pair, so the bound leaves room for a few.
func TestNP48PipelinedDeadlines(t *testing.T) {
	addr, n := np48Serve(t, nil)
	nc, r := np48Startup(t, addr)
	var b []byte
	b = append(b, frame(msgParse, parseBody("s", "select $1::int + 1", oidInt8))...)
	b = append(b, frame(msgSync, nil)...)
	nc.Write(b)
	np48WaitReady(t, r)
	time.Sleep(50 * time.Millisecond) // let the server reach its idle wait
	before := n.Load()
	b = b[:0]
	for i := range 16 {
		var bd wbuf
		bd.cstr("")
		bd.cstr("s")
		bd.int16(0)
		bd.int16(1)
		v := fmt.Sprint(i)
		bd.int32(len(v))
		bd.raw([]byte(v))
		bd.int16(0)
		b = append(b, frame(msgBind, bd)...)
		b = append(b, frame(msgExecute, []byte{0, 0, 0, 0, 0})...)
	}
	b = append(b, frame(msgSync, nil)...)
	if _, err := nc.Write(b); err != nil {
		t.Fatal(err)
	}
	got := np48WaitReady(t, r)
	if want := strings.Repeat("2DC", 16) + "Z"; got != want {
		t.Fatalf("replies %q, want %q", got, want)
	}
	time.Sleep(50 * time.Millisecond)
	if d := n.Load() - before; d > 9 {
		t.Fatalf("%d SetReadDeadline calls for a 33-frame pipelined batch", d)
	}
}

// TestNP48PartialFrameAfterBufferedOne: a frame whose body is still in
// flight behind a fully buffered one must still be read under the
// in-flight body deadline. The Sync is served (its frame was whole),
// then the Query's body never completes, and ReadTimeout ends the
// connection.
func TestNP48PartialFrameAfterBufferedOne(t *testing.T) {
	addr, _ := np48Serve(t, func(s *Server) { s.ReadTimeout = 300 * time.Millisecond })
	nc, r := np48Startup(t, addr)
	q := frame(msgQuery, append([]byte("select 1"), 0))
	b := append(frame(msgSync, nil), q[:len(q)-4]...) // the Query's last 4 bytes withheld
	if _, err := nc.Write(b); err != nil {
		t.Fatal(err)
	}
	np48WaitReady(t, r) // the Sync's ReadyForQuery
	done := make(chan error, 1)
	go func() {
		_, err := r.ReadByte() // nothing more comes; the server closes
		done <- err
	}()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("the server sent more instead of closing")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("a stalled body behind a buffered frame was never timed out")
	}
}
