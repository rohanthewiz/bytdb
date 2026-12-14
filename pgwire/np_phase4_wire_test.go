package pgwire

// np_phase4_wire_test.go: NP-30 (neon-relia-perf Phase 4) regression
// tests for the connection state machine. They speak raw protocol
// frames over a real TCP socket to a real Server, so every frame passes
// through run()'s dispatch, deadlines and ReadyForQuery bookkeeping as
// a driver's would. No driver we test with sends the frames in
// question: row-limited Executes, malformed bodies, a duplicate named
// portal, a repeated SSLRequest.

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"io"
	"math"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/rohanthewiz/bytdb"
	"github.com/rohanthewiz/bytdb/sql"
)

// backendMsg is one decoded backend frame.
type backendMsg struct {
	typ  byte
	body []byte
}

// field returns an ErrorResponse/NoticeResponse field ('C' SQLSTATE,
// 'M' message, 'S' severity, 'P' position), or "".
func (m backendMsg) field(key byte) string {
	for f := m.body; len(f) > 0 && f[0] != 0; {
		k := f[0]
		f = f[1:]
		z := bytes.IndexByte(f, 0)
		if z < 0 {
			return ""
		}
		if k == key {
			return string(f[:z])
		}
		f = f[z+1:]
	}
	return ""
}

// tag is a CommandComplete's command tag.
func (m backendMsg) tag() string { return strings.TrimRight(string(m.body), "\x00") }

// rawClient is a hand-driven protocol client on one TCP connection.
type rawClient struct {
	t  *testing.T
	nc net.Conn
	br *bufio.Reader
}

// p4Server serves a fresh database on loopback and returns the server,
// its SQL frontend and address. setup statements run first.
func p4Server(t *testing.T, setup ...string) (*Server, *sql.DB, string) {
	t.Helper()
	e, err := bytdb.Open(filepath.Join(t.TempDir(), "p4.db"))
	if err != nil {
		t.Fatal(err)
	}
	db := sql.New(e)
	for _, q := range setup {
		if _, err := db.Exec(q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := NewServer(db)
	go srv.Serve(ln)
	t.Cleanup(func() {
		srv.Close()
		e.Close()
	})
	return srv, db, ln.Addr().String()
}

// dialRaw connects and completes a trust-auth startup, through the
// first ReadyForQuery.
func dialRaw(t *testing.T, addr string) *rawClient {
	t.Helper()
	nc, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { nc.Close() })
	rc := &rawClient{t: t, nc: nc, br: bufio.NewReader(nc)}
	nc.Write(startupFrame(map[string]string{"user": "test"}))
	rc.until(msgReadyForQuery)
	return rc
}

// startupFrame builds an untyped protocol-3.0 startup message.
func startupFrame(params map[string]string) []byte {
	var b wbuf
	b.int32(protoVersion3)
	for k, v := range params {
		b.cstr(k)
		b.cstr(v)
	}
	b.byte(0)
	out := binary.BigEndian.AppendUint32(nil, uint32(len(b)+4))
	return append(out, b...)
}

func (rc *rawClient) send(frames ...[]byte) {
	rc.t.Helper()
	var all []byte
	for _, f := range frames {
		all = append(all, f...)
	}
	if _, err := rc.nc.Write(all); err != nil {
		rc.t.Fatal(err)
	}
}

// next reads one backend frame under a 10s guard.
func (rc *rawClient) next() (backendMsg, error) {
	rc.nc.SetReadDeadline(time.Now().Add(10 * time.Second))
	typ, err := rc.br.ReadByte()
	if err != nil {
		return backendMsg{}, err
	}
	var lb [4]byte
	if _, err := io.ReadFull(rc.br, lb[:]); err != nil {
		return backendMsg{}, err
	}
	body := make([]byte, int(binary.BigEndian.Uint32(lb[:]))-4)
	if _, err := io.ReadFull(rc.br, body); err != nil {
		return backendMsg{}, err
	}
	return backendMsg{typ, body}, nil
}

// until reads frames through the first one of type typ.
func (rc *rawClient) until(typ byte) []backendMsg {
	rc.t.Helper()
	var got []backendMsg
	for {
		m, err := rc.next()
		if err != nil {
			rc.t.Fatalf("reading until %q: %v (got %s)", typ, err, summarize(got))
		}
		got = append(got, m)
		if m.typ == typ {
			return got
		}
	}
}

// summarize renders frames compactly for failure messages: D for a
// DataRow, C(tag), E(sqlstate), and the bare type byte otherwise.
func summarize(ms []backendMsg) string {
	var b strings.Builder
	for _, m := range ms {
		switch m.typ {
		case msgCommandComplete:
			b.WriteString("C(" + m.tag() + ") ")
		case msgErrorResponse:
			b.WriteString("E(" + m.field('C') + ") ")
		default:
			b.WriteString(string(m.typ) + " ")
		}
	}
	return strings.TrimSpace(b.String())
}

// --- frame builders ---

func parseF(name, q string) []byte {
	var b wbuf
	b.cstr(name)
	b.cstr(q)
	b.int16(0)
	return frame(msgParse, b)
}

// bindF binds text-format arguments (nil = NULL) to a statement.
func bindF(portal, stmt string, args ...any) []byte {
	var b wbuf
	b.cstr(portal)
	b.cstr(stmt)
	b.int16(0)
	b.int16(len(args))
	for _, a := range args {
		if a == nil {
			b.int32(-1)
			continue
		}
		s := a.(string)
		b.int32(len(s))
		b.raw([]byte(s))
	}
	b.int16(0)
	return frame(msgBind, b)
}

func execF(portal string, maxRows int) []byte {
	var b wbuf
	b.cstr(portal)
	b.int32(maxRows)
	return frame(msgExecute, b)
}

func syncF() []byte { return frame(msgSync, nil) }

func queryF(q string) []byte {
	var b wbuf
	b.cstr(q)
	return frame(msgQuery, b)
}

// --- NP-30 (2): portal suspension ---

// TestPortalSuspensionPaging: Execute with a row limit pages through a
// result. Each page ends in PortalSuspended. The last page ends in
// CommandComplete, whose count is that page's rows, as Postgres
// reports it. The statement runs once, not once per page.
func TestPortalSuspensionPaging(t *testing.T) {
	_, _, addr := p4Server(t,
		"CREATE TABLE t (id INT PRIMARY KEY)",
		"INSERT INTO t VALUES (1), (2), (3), (4), (5)")
	rc := dialRaw(t, addr)

	rc.send(parseF("", "select id from t order by id"), bindF("", ""),
		execF("", 2), execF("", 2), execF("", 2), syncF())
	got := summarize(rc.until(msgReadyForQuery))
	want := "1 2 D D s D D s D C(SELECT 1) Z"
	if got != want {
		t.Fatalf("paging:\n got %s\nwant %s", got, want)
	}

	// A limit that lands exactly on the last row still suspends: like
	// Postgres, the server cannot know no row follows. The next Execute
	// finds none and completes with SELECT 0, and one more Execute on
	// the finished portal does the same.
	rc.send(parseF("", "select id from t where id <= 4 order by id"), bindF("", ""),
		execF("", 2), execF("", 2), execF("", 2), execF("", 0), syncF())
	got = summarize(rc.until(msgReadyForQuery))
	want = "1 2 D D s D D s C(SELECT 0) C(SELECT 0) Z"
	if got != want {
		t.Fatalf("exact boundary:\n got %s\nwant %s", got, want)
	}

	// No limit, or a limit above the row count, is one ordinary result
	// with the statement's own tag (the pre-suspension behavior).
	rc.send(parseF("", "select id from t"), bindF("", ""), execF("", 0), syncF())
	if got := summarize(rc.until(msgReadyForQuery)); got != "1 2 D D D D D C(SELECT 5) Z" {
		t.Fatalf("unlimited: %s", got)
	}
	rc.send(parseF("", "select id from t"), bindF("", ""), execF("", 100), syncF())
	if got := summarize(rc.until(msgReadyForQuery)); got != "1 2 D D D D D C(SELECT 5) Z" {
		t.Fatalf("limit above count: %s", got)
	}
	// A negative limit is "no limit", as Postgres reads it.
	rc.send(parseF("", "select id from t"), bindF("", ""), execF("", -1), syncF())
	if got := summarize(rc.until(msgReadyForQuery)); got != "1 2 D D D D D C(SELECT 5) Z" {
		t.Fatalf("negative limit: %s", got)
	}
}

// TestPortalNoRerun: a completed portal never runs its statement again.
// Executing it again used to repeat the statement, so a re-Executed
// INSERT portal inserted twice. Postgres refuses with 55000. A
// row-returning portal at its end answers with no rows instead.
func TestPortalNoRerun(t *testing.T) {
	_, db, addr := p4Server(t, "CREATE TABLE t (id INT PRIMARY KEY, n INT)")
	rc := dialRaw(t, addr)

	rc.send(parseF("ins", "insert into t (id, n) select coalesce(max(id), 0) + 1, 0 from t"),
		bindF("", "ins"), execF("", 0), execF("", 0), syncF())
	ms := rc.until(msgReadyForQuery)
	if got := summarize(ms); got != "1 2 C(INSERT 0 1) E(55000) Z" {
		t.Fatalf("re-Execute of INSERT portal: %s", got)
	}
	// The failed second Execute rolled the implicit transaction back,
	// so nothing was inserted; what matters is it was not twice.
	res, err := db.Exec("select count(*) from t")
	if err != nil {
		t.Fatal(err)
	}
	if n := res.Rows[0][0].(int64); n > 1 {
		t.Fatalf("INSERT portal ran %d times", n)
	}

	// INSERT ... RETURNING is row-returning: at its end it answers with
	// no rows, without inserting again.
	rc.send(queryF("begin"))
	rc.until(msgReadyForQuery)
	rc.send(parseF("", "insert into t values (100, 1) returning id"), bindF("", ""),
		execF("", 0), execF("", 0), syncF())
	if got := summarize(rc.until(msgReadyForQuery)); got != "1 2 D C(INSERT 0 1) C(INSERT 0 0) Z" {
		t.Fatalf("re-Execute of RETURNING portal: %s", got)
	}
	rc.send(queryF("commit"))
	rc.until(msgReadyForQuery)
	res, err = db.Exec("select count(*) from t where id = 100")
	if err != nil {
		t.Fatal(err)
	}
	if n := res.Rows[0][0].(int64); n != 1 {
		t.Fatalf("RETURNING portal inserted %d rows, want 1", n)
	}
}

// --- NP-30 (3): portal lifecycle ---

// TestPortalsCloseAtTransactionEnd: portals are transaction-scoped. A
// Sync that ends the implicit transaction closes them, so a named
// portal is gone afterwards (34000). Inside a block a suspended portal
// survives Sync and pages on, until COMMIT ends the block.
func TestPortalsCloseAtTransactionEnd(t *testing.T) {
	_, _, addr := p4Server(t,
		"CREATE TABLE t (id INT PRIMARY KEY)",
		"INSERT INTO t VALUES (1), (2), (3)")
	rc := dialRaw(t, addr)

	rc.send(parseF("s", "select id from t order by id"), bindF("p", "s"), execF("p", 1), syncF())
	if got := summarize(rc.until(msgReadyForQuery)); got != "1 2 D s Z" {
		t.Fatalf("first page: %s", got)
	}
	rc.send(execF("p", 1), syncF())
	ms := rc.until(msgReadyForQuery)
	if got := summarize(ms); got != "E(34000) Z" {
		t.Fatalf("portal after implicit-transaction Sync: %s", got)
	}
	if msg := ms[0].field('M'); msg != `portal "p" does not exist` {
		t.Fatalf("message %q", msg)
	}

	// In a block: the portal pages across Syncs.
	rc.send(queryF("begin"))
	rc.until(msgReadyForQuery)
	rc.send(bindF("p", "s"), execF("p", 1), syncF())
	if got := summarize(rc.until(msgReadyForQuery)); got != "2 D s Z" {
		t.Fatalf("block page 1: %s", got)
	}
	rc.send(execF("p", 1), syncF())
	if got := summarize(rc.until(msgReadyForQuery)); got != "D s Z" {
		t.Fatalf("block page 2: %s", got)
	}
	rc.send(queryF("commit"))
	rc.until(msgReadyForQuery)
	rc.send(execF("p", 1), syncF())
	if got := summarize(rc.until(msgReadyForQuery)); got != "E(34000) Z" {
		t.Fatalf("portal after COMMIT: %s", got)
	}
}

// TestDuplicateNamedPortal: binding a named portal that is still open
// is 42P03, as in Postgres, and leaves the open one alone. The unnamed
// portal may be rebound freely.
func TestDuplicateNamedPortal(t *testing.T) {
	_, _, addr := p4Server(t,
		"CREATE TABLE t (id INT PRIMARY KEY)",
		"INSERT INTO t VALUES (1), (2), (3)")
	rc := dialRaw(t, addr)
	rc.send(queryF("begin"))
	rc.until(msgReadyForQuery)
	rc.send(parseF("s", "select id from t order by id"), bindF("p", "s"), execF("p", 1), syncF())
	rc.until(msgReadyForQuery)
	rc.send(bindF("p", "s"), syncF())
	ms := rc.until(msgReadyForQuery)
	if got := summarize(ms); got != "E(42P03) Z" {
		t.Fatalf("duplicate portal: %s", got)
	}
	if msg := ms[0].field('M'); msg != `portal "p" already exists` {
		t.Fatalf("message %q", msg)
	}
	rc.send(queryF("rollback"))
	rc.until(msgReadyForQuery)

	rc.send(bindF("", "s"), bindF("", "s"), execF("", 0), syncF())
	if got := summarize(rc.until(msgReadyForQuery)); got != "2 2 D D D C(SELECT 3) Z" {
		t.Fatalf("unnamed rebind: %s", got)
	}
}

// TestBindCopiesByteaArgs: bytea and uuid arguments are copies, not
// slices of the Bind message body that a held portal would pin.
func TestBindCopiesByteaArgs(t *testing.T) {
	body := []byte("\x00\x01\x02\x03 a large message body around the value")
	raw := body[:4]
	for _, tc := range []struct {
		oid    uint32
		format int
		raw    []byte
	}{
		{oidBytea, fmtBinary, raw},
		{oidBytea, fmtText, []byte("abcd")},
		{oidUUID, fmtBinary, bytes.Repeat([]byte{7}, 16)},
	} {
		v, err := decodeParam(tc.raw, tc.format, tc.oid)
		if err != nil {
			t.Fatal(err)
		}
		b := v.([]byte)
		if len(b) > 0 && len(tc.raw) > 0 && &b[0] == &tc.raw[0] {
			t.Fatalf("oid %d format %d: decoded value aliases the message body", tc.oid, tc.format)
		}
	}
	// An empty bytea stays a non-nil empty value: nil is SQL NULL.
	v, err := decodeParam(body[:0], fmtBinary, oidBytea)
	if err != nil || v == nil || v.([]byte) == nil {
		t.Fatalf("empty bytea: %#v %v", v, err)
	}
}

// --- NP-30 (2): malformed frames ---

// TestMalformedFramesAre08P01: a Describe, Execute or Close whose body
// is cut short is a protocol violation (08P01), not a lookup of
// whatever the short read left behind. A Query without its terminator
// is refused and answered with ReadyForQuery, as a simple-query error is.
func TestMalformedFramesAre08P01(t *testing.T) {
	_, _, addr := p4Server(t)
	rc := dialRaw(t, addr)
	for _, f := range []struct {
		name string
		f    []byte
	}{
		{"Describe without NUL", frame(msgDescribe, []byte{'S', 'x'})},
		{"Execute without limit", frame(msgExecute, []byte{0, 0, 0})},
		{"Close without NUL", frame(msgClose, []byte{'P', 'x'})},
	} {
		rc.send(f.f, syncF())
		if got := summarize(rc.until(msgReadyForQuery)); got != "E(08P01) Z" {
			t.Fatalf("%s: %s", f.name, got)
		}
	}
	rc.send(frame(msgQuery, []byte("select 1"))) // no NUL
	if got := summarize(rc.until(msgReadyForQuery)); got != "E(08P01) Z" {
		t.Fatalf("Query without NUL: %s", got)
	}
	// The connection is still in step.
	rc.send(queryF("select 1"))
	if got := summarize(rc.until(msgReadyForQuery)); got != "T D C(SELECT 1) Z" {
		t.Fatalf("after malformed frames: %s", got)
	}
}

// --- NP-30 (5): Parse error positions and multiple statements ---

// TestParseErrorPositionAndMultiple: a Parse error's position counts
// from the start of the query as sent, leading whitespace included. It
// was off by the whitespace's length. Several statements in one Parse
// get Postgres's refusal, and an extra empty statement is accepted.
func TestParseErrorPositionAndMultiple(t *testing.T) {
	_, _, addr := p4Server(t)
	rc := dialRaw(t, addr)

	rc.send(parseF("", "  \n  selec 1"), syncF())
	ms := rc.until(msgReadyForQuery)
	if ms[0].typ != msgErrorResponse || ms[0].field('P') != "6" {
		t.Fatalf("position: %s P=%q", summarize(ms), ms[0].field('P'))
	}

	rc.send(parseF("", "select 1; select 2"), syncF())
	ms = rc.until(msgReadyForQuery)
	if got := summarize(ms); got != "E(42601) Z" ||
		ms[0].field('M') != "cannot insert multiple commands into a prepared statement" {
		t.Fatalf("multiple: %s %q", got, ms[0].field('M'))
	}

	for _, q := range []string{"select 1;;", "select 1; -- trailing", "/* c */ select 1 ;"} {
		rc.send(parseF("", q), bindF("", ""), execF("", 0), syncF())
		if got := summarize(rc.until(msgReadyForQuery)); got != "1 2 D C(SELECT 1) Z" {
			t.Fatalf("%q: %s", q, got)
		}
	}
	rc.send(parseF("", " ; -- nothing"), bindF("", ""), execF("", 0), syncF())
	if got := summarize(rc.until(msgReadyForQuery)); got != "1 2 I Z" {
		t.Fatalf("empty: %s", got)
	}
}

// --- NP-30 (4): parameter types change under a prepared statement ---

// TestBindRefusesChangedParamType: DDL that changes what a $n infers
// makes Bind refuse the statement (0A000, which drivers answer by
// re-preparing), rather than decode the client's value by a type it was
// not encoded as.
func TestBindRefusesChangedParamType(t *testing.T) {
	_, db, addr := p4Server(t,
		"CREATE TABLE t (id INT PRIMARY KEY, n INT)",
		"INSERT INTO t VALUES (1, 10)")
	rc := dialRaw(t, addr)
	rc.send(parseF("s", "select id from t where n = $1"), syncF())
	rc.until(msgReadyForQuery)
	if _, err := db.Exec("alter table t alter column n type text"); err != nil {
		t.Fatal(err)
	}
	rc.send(bindF("", "s", "10"), execF("", 0), syncF())
	ms := rc.until(msgReadyForQuery)
	if got := summarize(ms); got != "E(0A000) Z" {
		t.Fatalf("bind after param type change: %s", got)
	}
	// Re-described, the statement binds and runs under the new type.
	rc.send(frame(msgDescribe, append([]byte{'S'}, "s\x00"...)), bindF("", "s", "10"), execF("", 0), syncF())
	if got := summarize(rc.until(msgReadyForQuery)); got != "t T 2 D C(SELECT 1) Z" {
		t.Fatalf("after re-Describe: %s", got)
	}
}

// TestSameResultOIDs: execute's late shape check compares wire OIDs,
// not only the column count.
func TestSameResultOIDs(t *testing.T) {
	if !sameResultOIDs([]bytdb.ColType{bytdb.TInt, bytdb.TString}, []bytdb.ColType{bytdb.TInt, bytdb.TString}) {
		t.Fatal("equal types reported different")
	}
	if sameResultOIDs([]bytdb.ColType{bytdb.TInt}, []bytdb.ColType{bytdb.TString}) {
		t.Fatal("int8 vs text reported the same")
	}
	if sameResultOIDs([]bytdb.ColType{bytdb.TInt}, []bytdb.ColType{bytdb.TInt, bytdb.TInt}) {
		t.Fatal("different counts reported the same")
	}
}

// --- NP-30 (5): a dead socket stops row encoding ---

// failAfter is an io.Writer that accepts n bytes and then fails.
type failAfter struct {
	n     int
	calls int
}

func (w *failAfter) Write(p []byte) (int, error) {
	w.calls++
	if w.n <= 0 {
		return 0, errors.New("broken pipe")
	}
	if len(p) > w.n {
		k := w.n
		w.n = 0
		return k, errors.New("broken pipe")
	}
	w.n -= len(p)
	return len(p), nil
}

// TestDeadSocketRollsBackBatch: a multi-statement Query whose result
// cannot be written fails the batch. Its implicit transaction rolls
// back instead of committing work the client never saw confirmed, and
// sendDataRows stops at the first failed write.
func TestDeadSocketRollsBackBatch(t *testing.T) {
	e, err := bytdb.Open(filepath.Join(t.TempDir(), "p4.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer e.Close()
	db := sql.New(e)
	if _, err := db.Exec("create table t (id int primary key, s text)"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("insert into t select g, repeat('x', 100) from generate_series(1, 5000) g"); err != nil {
		t.Fatal(err)
	}
	fw := &failAfter{n: 1 << 10}
	c := &conn{
		srv:     NewServer(db),
		w:       bufio.NewWriterSize(fw, 512),
		sess:    db.NewSession(),
		stmts:   map[string]*prepared{},
		portals: map[string]*portal{},
	}
	defer c.sess.Close()
	c.simpleQuery("insert into t values (0, 'batch'); select * from t")
	res, err := db.Exec("select count(*) from t where id = 0")
	if err != nil {
		t.Fatal(err)
	}
	if n := res.Rows[0][0].(int64); n != 0 {
		t.Fatal("batch committed although its result could not be delivered")
	}
	// bufio's sticky error stops the underlying writes at the first
	// failure. The row loop stopping is what keeps the encoding work
	// from scaling with the result.
	if fw.calls > 3 {
		t.Fatalf("underlying writer called %d times after failing", fw.calls)
	}

	// sendDataRows reports the failure directly.
	c2 := &conn{srv: c.srv, w: bufio.NewWriterSize(&failAfter{}, 16), sess: db.NewSession()}
	defer c2.sess.Close()
	rows := make([][]any, 1000)
	for i := range rows {
		rows[i] = []any{int64(i)}
	}
	if c2.sendDataRows(rows, nil, []bytdb.ColType{bytdb.TInt}, []string{"id"}) {
		t.Fatal("sendDataRows reported success on a dead socket")
	}
}

// --- NP-30 (1): shutdown and FATAL write deadlines ---

// deadlineConn is a net.Conn that records deadlines and blocks reads
// until its deadline passes.
type deadlineConn struct {
	net.Conn // nil: unused methods panic
	wd, rd   time.Time
	out      bytes.Buffer
}

func (d *deadlineConn) Write(p []byte) (int, error)        { return d.out.Write(p) }
func (d *deadlineConn) SetWriteDeadline(t time.Time) error { d.wd = t; return nil }
func (d *deadlineConn) SetReadDeadline(t time.Time) error  { d.rd = t; return nil }
func (d *deadlineConn) Read(p []byte) (int, error)         { return 0, io.EOF }
func (d *deadlineConn) Close() error                       { return nil }
func (d *deadlineConn) LocalAddr() net.Addr                { return nil }
func (d *deadlineConn) RemoteAddr() net.Addr               { return nil }

// TestFatalFlushKeepsShortDeadline: the FATAL sent at shutdown (and
// for the idle timeouts) flushes under a one-second write deadline.
// stallWriter used to re-arm the session's WriteTimeout (60s) on that
// flush, so a client that stopped reading held Shutdown a minute.
func TestFatalFlushKeepsShortDeadline(t *testing.T) {
	dc := &deadlineConn{}
	c := &conn{srv: &Server{}, nc: dc, inSession: true, writeTx: time.Minute}
	c.w = bufio.NewWriterSize(stallWriter{c}, writeBufSize)
	before := time.Now()
	c.terminateForShutdown()
	if dc.wd.IsZero() || dc.wd.Sub(before) > 2*time.Second {
		t.Fatalf("FATAL flushed under a deadline %v out", dc.wd.Sub(before))
	}
	if !bytes.Contains(dc.out.Bytes(), []byte("57P01")) {
		t.Fatal("no 57P01 FATAL written")
	}
}

// TestStartupSeesShutdown: a connection whose startup arms its 30s
// deadlines after Shutdown expired them ends at once instead of
// waiting out startupTimeout.
func TestStartupSeesShutdown(t *testing.T) {
	srv := &Server{}
	srv.shuttingDown.Store(true)
	dc := &deadlineConn{}
	c := &conn{srv: srv, nc: dc, r: bufio.NewReader(dc)}
	c.w = bufio.NewWriter(dc)
	err := c.startup()
	if err == nil || !strings.Contains(err.Error(), "shutting down") {
		t.Fatalf("startup during shutdown: %v", err)
	}

	// armBodyDeadline likewise shortens its ReadTimeout to the grace.
	c = &conn{srv: srv, nc: dc, readTx: time.Minute}
	before := time.Now()
	c.armBodyDeadline()
	if dc.rd.Sub(before) > 2*shutdownBodyGrace {
		t.Fatalf("body deadline %v out during shutdown", dc.rd.Sub(before))
	}
}

// --- NP-30 (6): PIDs, startup FATAL, negotiation caps, SCRAM ---

// TestAllocPIDPositiveUnique: PIDs stay positive across the int32 wrap
// and skip live backends.
func TestAllocPIDPositiveUnique(t *testing.T) {
	s := &Server{backends: map[int32]*conn{1: {}, 2: {}}}
	s.nextPID.Store(math.MaxInt32 - 1)
	if pid := s.allocPID(); pid != math.MaxInt32 {
		t.Fatalf("pid %d, want MaxInt32", pid)
	}
	if pid := s.allocPID(); pid != 3 {
		t.Fatalf("pid after wrap %d, want 3 (1 and 2 are live)", pid)
	}
}

// TestStartupParamErrorIsFatal: a bad startup parameter ends the
// connection with a FATAL, as Postgres sends it, not an ERROR that
// promises a ReadyForQuery.
func TestStartupParamErrorIsFatal(t *testing.T) {
	_, _, addr := p4Server(t)
	nc, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	defer nc.Close()
	rc := &rawClient{t: t, nc: nc, br: bufio.NewReader(nc)}
	nc.Write(startupFrame(map[string]string{"user": "test", "statement_timeout": "soon"}))
	m, err := rc.next()
	if err != nil {
		t.Fatal(err)
	}
	if m.typ != msgErrorResponse || m.field('S') != "FATAL" || m.field('V') != "FATAL" {
		t.Fatalf("got %q severity %q", m.typ, m.field('S'))
	}
	if _, err := rc.next(); err == nil {
		t.Fatal("connection stayed open after the FATAL")
	}
}

// TestFatalize: only the severity fields change.
func TestFatalize(t *testing.T) {
	b := fatalize(errorBody(errors.New("boom"), "", 0))
	m := backendMsg{msgErrorResponse, b}
	if m.field('S') != "FATAL" || m.field('V') != "FATAL" || m.field('M') != "boom" {
		t.Fatalf("fatalize: S=%q V=%q M=%q", m.field('S'), m.field('V'), m.field('M'))
	}
	odd := wbuf("Mnot an error body\x00")
	if got := fatalize(append(wbuf(nil), odd...)); !bytes.Equal(got, odd) {
		t.Fatal("fatalize changed a body without the ERROR head")
	}
}

// TestRepeatedEncryptionRequests: each of SSLRequest and GSSENCRequest
// may come once before the startup message; a repeat closes the
// connection instead of looping for the whole startupTimeout.
func TestRepeatedEncryptionRequests(t *testing.T) {
	_, _, addr := p4Server(t)
	req := func(code uint32) []byte {
		b := binary.BigEndian.AppendUint32(nil, 8)
		return binary.BigEndian.AppendUint32(b, code)
	}
	for _, code := range []uint32{codeGSSENCRequest, codeSSLRequest} {
		nc, err := net.Dial("tcp", addr)
		if err != nil {
			t.Fatal(err)
		}
		nc.SetDeadline(time.Now().Add(5 * time.Second))
		nc.Write(req(code))
		one := make([]byte, 1)
		if _, err := io.ReadFull(nc, one); err != nil || one[0] != 'N' {
			t.Fatalf("first request %d: %v %q", code, err, one)
		}
		nc.Write(req(code))
		if _, err := nc.Read(one); err == nil {
			t.Fatalf("repeated request %d answered %q", code, one)
		}
		nc.Close()
	}
	// One of each, then a normal startup, still works (libpq's
	// gssencmode=prefer then sslmode=prefer order).
	nc, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	defer nc.Close()
	nc.SetDeadline(time.Now().Add(5 * time.Second))
	one := make([]byte, 1)
	for _, code := range []uint32{codeGSSENCRequest, codeSSLRequest} {
		nc.Write(req(code))
		if _, err := io.ReadFull(nc, one); err != nil || one[0] != 'N' {
			t.Fatalf("request %d: %v %q", code, err, one)
		}
	}
	rc := &rawClient{t: t, nc: nc, br: bufio.NewReader(nc)}
	nc.Write(startupFrame(map[string]string{"user": "test"}))
	rc.until(msgReadyForQuery)
}

// TestSCRAMRefusesAuthzidAndMandatoryExt: an authorization identity and
// a mandatory (m=) extension are refused, as Postgres refuses both.
func TestSCRAMRefusesAuthzidAndMandatoryExt(t *testing.T) {
	cr := NewCredentials()
	cr.SetPassword("u", "pw")
	v, _ := cr.lookup("u")
	for _, tc := range []struct{ msg, want string }{
		{"n,a=admin,n=,r=abcdef", "authorization identity"},
		{"n,,m=ext,n=,r=abcdef", "mandatory SCRAM extension"},
	} {
		sc := &scramConv{verifier: v}
		if _, err := sc.clientFirst(tc.msg); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Fatalf("%q: %v, want %q", tc.msg, err, tc.want)
		}
	}
	// Optional extensions after the nonce are skipped, as in Postgres.
	sc := &scramConv{verifier: v}
	if _, err := sc.clientFirst("n,,n=,r=abcdef,x=ext"); err != nil {
		t.Fatalf("optional extension: %v", err)
	}
}

// TestZeroValueCredentials: a Credentials built as a struct literal
// works. It gets a random mock key rather than an empty one, whose fake
// salts an attacker could compute offline to spot unknown users.
func TestZeroValueCredentials(t *testing.T) {
	cr := &Credentials{}
	cr.SetPassword("u", "pw") // used to panic: nil map
	if _, mocked := cr.lookup("u"); mocked {
		t.Fatal("registered user reported mocked")
	}
	fake, mocked := cr.lookup("ghost")
	if !mocked {
		t.Fatal("unknown user not mocked")
	}
	if len(cr.key()) != 32 {
		t.Fatal("no mock key drawn")
	}
	// The salt under an empty HMAC key, which an attacker can compute.
	predictable := (&Credentials{mockKey: []byte{}, users: map[string]scramVerifier{}})
	predictable.mockOnce.Do(func() {}) // keep the empty key
	if p, _ := predictable.lookup("ghost"); bytes.Equal(p.salt, fake.salt) {
		t.Fatal("zero-value registry used the empty mock key")
	}
}

// TestShutdownEndsDribblingBody: Shutdown ends a connection whose
// client is trickling a message body within the grace, not after the
// whole ReadTimeout.
func TestShutdownEndsDribblingBody(t *testing.T) {
	srv, _, addr := p4Server(t)
	rc := dialRaw(t, addr)
	// A Query frame header promising 100 bytes, then only a few.
	rc.send([]byte{msgQuery, 0, 0, 0, 104, 's', 'e', 'l'})
	time.Sleep(50 * time.Millisecond) // let the server start reading the body
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	start := time.Now()
	if err := srv.Shutdown(ctx); err != nil {
		t.Fatal(err)
	}
	if d := time.Since(start); d > 5*time.Second {
		t.Fatalf("Shutdown took %v with a dribbling client", d)
	}
}

// --- NP-35: ListenUnix ---

// TestListenUnixKeepsUnprovenSocket: only a refused connection proves a
// socket stale. A socket the caller cannot connect to (EACCES here)
// may belong to a live server, so it is reported and left in place.
// It used to be unlinked, taking a running server's address.
func TestListenUnixKeepsUnprovenSocket(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root connects regardless of the socket's mode")
	}
	dir, err := os.MkdirTemp("", "bsk")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)
	path := SocketPath(dir, 7)
	live, err := net.Listen("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	defer live.Close()
	if err := os.Chmod(path, 0); err != nil {
		t.Fatal(err)
	}
	if ln, err := ListenUnix(dir, 7); err == nil {
		ln.Close()
		t.Fatal("ListenUnix took over a socket it could not probe")
	}
	if _, err := os.Lstat(path); err != nil {
		t.Fatalf("live server's socket was removed: %v", err)
	}
	os.Chmod(path, 0o777)
	c, err := net.Dial("unix", path)
	if err != nil {
		t.Fatalf("live server unreachable afterwards: %v", err)
	}
	c.Close()
}
