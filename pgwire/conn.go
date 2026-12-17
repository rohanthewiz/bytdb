package pgwire

// conn.go: one client session — the startup handshake, then the
// simple ('Q') and extended (Parse/Bind/Describe/Execute/Sync) query
// protocols, both funneling into the sql package's Prepare/Describe/
// Exec.

import (
	"bufio"
	"bytes"
	"context"
	crand "crypto/rand"
	"crypto/tls"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"net"
	"os"
	"runtime/debug"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/rohanthewiz/bytdb"
	"github.com/rohanthewiz/bytdb/interval"
	"github.com/rohanthewiz/bytdb/sql"
	"github.com/rohanthewiz/serr"
)

type conn struct {
	srv      *Server
	nc       net.Conn      // the raw socket (or its TLS wrapper), for read/write deadlines
	idleTx   time.Duration // idle-in-transaction timeout; 0 = disabled
	idleSess time.Duration // idle-between-statements timeout; 0 = disabled
	writeTx  time.Duration // per-statement output write deadline; 0 = disabled
	readTx   time.Duration // in-flight message-body read deadline; 0 = disabled
	r        *bufio.Reader
	w        *bufio.Writer // always wraps a stallWriter over nc
	// rowBuf is the reused DataRow encoding buffer (sendDataRows).
	rowBuf []byte
	// readBuf holds the current frontend message's body (readBodyInto),
	// reused from message to message; a handler copies what it keeps.
	readBuf []byte
	// sendBuf is the reused buffer every other backend message is
	// framed in (msgBegin/msgEnd).
	sendBuf []byte
	// sink streams a plain SELECT's rows to the client (NP-49), built
	// on first use and reused; strm is the current stream's state.
	sink *sql.RowSink
	strm wireStream
	// bindVals, bindNulls and bindFmts are Bind's per-message scratch
	// (the raw parameter values, their NULL flags, their format codes),
	// none of which outlives the message.
	bindVals  [][]byte
	bindNulls []bool
	bindFmts  []int
	// sess is nil until the startup handshake authenticates the client
	// (openSession): an unauthenticated connection, or one refused at
	// MaxConns, never builds one.
	sess *sql.Session

	// inSession is set once the startup handshake completes. From then
	// on the write deadline is the per-write stall bound (stallWriter);
	// before it, the handshake's own startupTimeout governs.
	inSession bool

	// tlsOn: the stream has been upgraded to TLS. Gates RequireTLS and
	// refuses a second SSLRequest.
	tlsOn bool
	// tlsSt is the TLS state the handshake used (its certificate's
	// channel binding is what SCRAM-PLUS signs).
	tlsSt *tlsState

	// overLimit: the server was at MaxConns when this connection
	// arrived. The startup handshake still runs far enough to deliver a
	// proper FATAL 53300 (through TLS if the client asked for it), and
	// CancelRequests still work — see Server.MaxConns.
	overLimit bool

	// pid and secret form the connection's BackendKeyData: a client
	// proves the right to cancel this connection's queries by echoing
	// both in a CancelRequest. The secret is crypto-random — a
	// guessable one would let any peer who can reach the port kill
	// other sessions' statements.
	pid    int32
	secret uint32

	// stmtCtx is the cancellation scope statements run under, and
	// stmtCancel cancels it. armed is set while a statement (or a
	// simple-query batch) runs: a CancelRequest cancels the scope only
	// then. The connection goroutine arms and disarms; a CancelRequest
	// arrives on a different goroutine, hence the mutex. See armCancel
	// for why one scope serves many statements.
	cancelMu   sync.Mutex
	stmtCtx    context.Context
	stmtCancel context.CancelFunc
	armed      bool

	// stat is what pg_stat_activity reports about this connection.
	// Written by the connection goroutine, read by whichever session
	// queries the view — hence its own mutex.
	statMu sync.Mutex
	stat   sql.Activity

	stmts   map[string]*prepared
	portals map[string]*portal

	// inErr: an extended-protocol message failed; per the protocol,
	// discard everything until the client's Sync.
	inErr bool

	// implicitArmed: an Execute in the current extended-protocol Sync
	// segment has armed an implicit transaction (cleared at Sync).
	implicitArmed bool

	// owedDesc is the portal whose Describe 'P' has not been answered
	// yet (N-120), nil when none. The answer waits for the next message:
	//
	//	Bind ─► Describe 'P' ─► Execute (same portal) ─► Sync
	//	            │                 │
	//	            └─ owed ──────────┴─► RowDescription of the shape the
	//	                                  execution produced, then its rows
	//
	//	Describe 'P' ─► anything else ─► describePortal first (the answer
	//	                                 Describe would have given), then
	//	                                 that message
	//
	// The client reads nothing between the two messages: Postgres, and
	// this server, flush only at Sync, at Flush, or when the output
	// buffer fills, and the owed answer has not entered the buffer. Only
	// a statement the client was never told a shape for defers
	// (prepared.told: no Describe 'S', no earlier Describe 'P'). So
	// answering Describe with the shape Execute produced is the reply a
	// Postgres client would get if the DDL had committed before Parse.
	// Without it, a DDL committing between Describe and Execute (an
	// ALTER TABLE ADD COLUMN under SELECT *) left Execute rows the
	// client had been told a different shape for. pgwire refuses those
	// rows with 0A000 (D-16), and pgx's QueryExecModeExec, libpq's
	// PQexecParams and most drivers send exactly this pipeline.
	owedDesc *portal
}

// newCancelSecret draws the BackendKeyData secret. Failure of the
// system randomness source is unrecoverable enough that Go's own
// crypto/rand panics on it; a zero fallback here would silently issue
// forgeable cancel keys instead.
func newCancelSecret() uint32 {
	var b [4]byte
	if _, err := crand.Read(b[:]); err != nil {
		panic("pgwire: reading random cancel secret: " + err.Error())
	}
	return binary.BigEndian.Uint32(b[:])
}

// armCancel opens the cancellation scope for one statement (or one
// simple-query batch) and returns its context. disarmCancel must follow
// when the work ends.
//
// The scope is reused from statement to statement until a cancel uses
// it up (NP-48). A fresh context.WithCancel per statement cost two
// allocations per Execute, and the context does nothing between
// statements: cancelQuery only cancels while armed is set. A canceled
// scope stays canceled, so the next armCancel sees its error and starts
// a fresh one. A cancel that races the end of a statement therefore
// lands on the scope that statement used, never on the next one, as
// before. Nothing outlives a statement holding the context:
// statement_timeout's child context is canceled when its statement
// returns.
func (c *conn) armCancel() context.Context {
	c.cancelMu.Lock()
	if c.stmtCtx == nil || c.stmtCtx.Err() != nil {
		c.stmtCtx, c.stmtCancel = context.WithCancel(context.Background())
	}
	c.armed = true
	ctx := c.stmtCtx
	c.cancelMu.Unlock()
	return ctx
}

// disarmCancel retires the current statement's cancellation scope; a
// CancelRequest arriving from here on is a no-op, as in Postgres (the
// protocol makes cancellation advisory and racy by design).
func (c *conn) disarmCancel() {
	c.cancelMu.Lock()
	c.armed = false
	c.cancelMu.Unlock()
}

// cancelQuery aborts whatever statement the connection is running.
// Called from a CancelRequest connection's goroutine via the server.
func (c *conn) cancelQuery() {
	c.cancelMu.Lock()
	if c.armed {
		c.stmtCancel()
	}
	c.cancelMu.Unlock()
}

// releaseCancel releases the cancellation scope when the connection
// ends.
func (c *conn) releaseCancel() {
	c.cancelMu.Lock()
	if c.stmtCancel != nil {
		c.stmtCancel()
	}
	c.cancelMu.Unlock()
}

// maxPreparedStmts / maxPortals bound how many named statements or
// portals one connection may retain at once. Drivers reuse a small pool
// of names, so real workloads never approach these; the ceilings exist so
// a single authenticated client that keeps issuing Parse/Bind under fresh
// names without Close cannot grow the maps until the process runs out of
// memory. Crossing a ceiling yields Postgres's 54000 (program_limit_
// exceeded) rather than an OOM.
const (
	maxPreparedStmts = 1 << 14 // 16384
	maxPortals       = 1 << 14 // 16384
)

// prepared is one named (or unnamed) statement from Parse. A nil stmt
// is the empty statement, which Describe answers with NoData and
// Execute with EmptyQueryResponse.
type prepared struct {
	stmt      *sql.Stmt
	info      *sql.StmtInfo
	query     string
	paramOIDs []uint32 // client-declared in Parse; 0 = infer
	// declTypes is paramOIDs as bytdb types (typeForOID), nil when the
	// client declared none. Describe types the statement under them, so
	// select $1 declared timestamptz describes a timestamptz column and
	// Execute, binding the same types, agrees (N-078).
	declTypes []bytdb.ColType
	// catVer is the catalog version info was described under (read
	// before the Describe). A different version at Execute means DDL
	// committed since, and info may describe a result the statement no
	// longer produces; see revalidate.
	catVer uint64
	// told: the client has been sent this statement's shape, by a
	// Describe 'S' or by a Describe 'P' of one of its portals. Until
	// then nothing the client holds can go stale. Parse answers only
	// ParseComplete, so Bind adopts a DDL's new shape instead of
	// refusing it (N-120): a pipelined Parse/Bind/Describe/Execute then
	// runs as if the DDL had committed before Parse.
	told bool
}

// describesRows reports whether a Describe of this statement answers
// RowDescription rather than NoData. A query with no columns (SELECT
// FROM t) is still described, with zero fields, as Postgres does; NoData
// is for statements that return no rows (N-150).
func (p *prepared) describesRows() bool {
	return p.info != nil && (len(p.info.Cols) > 0 || p.stmt.ReturnsRows())
}

// errResultTypeChanged is Postgres's refusal to run a prepared statement
// whose result shape a schema change altered (SQLSTATE 0A000). Drivers
// with a statement cache (pgx) re-prepare on it.
const errResultTypeChanged = "cached plan must not change result type"

// revalidate re-describes a prepared statement when DDL has committed
// since it was described, and refuses it when its result columns would
// no longer decode as the client was told: a different column count or
// any column's type. The client decodes DataRows by the RowDescription
// it was sent at Describe time, so running anyway after, say, ALTER
// COLUMN n TYPE text sent text bytes the client read as int8, and after
// ADD COLUMN under SELECT * the extra column indexed past the described
// types and panicked the connection (deep-look D-16). A changed
// description that still decodes the same (a renamed column) is
// adopted silently, and so is a changed result when adoptResult is set:
// a Describe of the statement itself is where the client learns the
// shape, so it gets the new one, and Bind of a statement the client was
// never told a shape for has nothing stale to protect (N-120). Costs one
// atomic load when nothing changed.
//
// The parameters are held to the same rule (NP-30). A client encodes
// its Bind values by the parameter types Describe reported. If DDL
// changed what a $n infers (ALTER COLUMN n TYPE text under
// where n = $1), decoding its binary int8 as the new type would
// misread the bytes. Bind therefore revalidates too, and an inferred
// parameter type change is refused like a result change unless
// adoptParams is set (Describe 'S' only). Parameters the client
// declared at Parse never change, so they are not compared. A client
// that never saw a ParameterDescription is held to this too. Postgres
// fixes a statement's parameter types at Parse, and the client may have
// encoded its values by the schema as it stood then.
func (c *conn) revalidate(p *prepared, adoptResult, adoptParams bool) error {
	if p.stmt == nil || p.info == nil {
		return nil
	}
	v := c.srv.db.CatalogVersion()
	if v == p.catVer {
		return nil
	}
	info, err := p.stmt.DescribeParams(p.declTypes)
	if err != nil {
		return err // what executing would report (a dropped table, say)
	}
	if (!adoptResult && !sameResultShape(p.info, info)) || (!adoptParams && !p.sameParamOIDs(info)) {
		return serr.New(errResultTypeChanged)
	}
	p.info, p.catVer = info, v
	return nil
}

// sameParamOIDs reports whether info infers, for every parameter the
// client left undeclared at Parse, the wire type p.info reported.
func (p *prepared) sameParamOIDs(info *sql.StmtInfo) bool {
	if len(info.Params) != len(p.info.Params) {
		return false
	}
	for i := range info.Params {
		if i < len(p.paramOIDs) && p.paramOIDs[i] != 0 {
			continue // declared: Describe reported the declaration
		}
		if inferredOID(p.info.Params[i]) != inferredOID(info.Params[i]) {
			return false
		}
	}
	return true
}

// inferredOID is the OID Describe reports for an inferred parameter
// type: 0 (unknown) when nothing typed it. See prepared.paramOID.
func inferredOID(t bytdb.ColType) uint32 {
	if t == "" {
		return 0
	}
	return oidForType(t)
}

// sameResultOIDs reports whether a result's column types go out under
// the OIDs a RowDescription announced. The client decodes each DataRow
// cell by that OID, so this is the property execute must hold.
func sameResultOIDs(described, got []bytdb.ColType) bool {
	if len(described) != len(got) {
		return false
	}
	for i := range got {
		if oidForType(described[i]) != oidForType(got[i]) {
			return false
		}
	}
	return true
}

// sameResultShape reports whether two descriptions decode alike.
func sameResultShape(a, b *sql.StmtInfo) bool {
	if len(a.Types) != len(b.Types) {
		return false
	}
	for i := range a.Types {
		if a.Types[i] != b.Types[i] {
			return false
		}
	}
	return true
}

// portal is one named (or unnamed) Bind result: a prepared statement
// with its arguments bound and result formats chosen.
//
// A portal runs its statement once, on its first Execute (NP-30, Q1).
// An Execute with a row limit delivers that many rows and answers
// PortalSuspended, and a later Execute on the same portal continues
// where it stopped. That is how JDBC's setFetchSize, asyncpg and
// psycopg cursors page through a result. It never runs the statement a
// second time.
//
// How the rest waits depends on the statement. A plain SELECT (the
// shape that streams) is a cursor (sql.Cursor, N-149): its scan stays
// suspended between Executes and resumes for each page, reading a view
// of the transaction taken at the first Execute, so it holds no rows,
// and an error part-way arrives after the rows before it, as in
// Postgres. Any other statement (a RETURNING, an aggregate) runs to
// completion at the first Execute; its rows wait in res and are handed
// out from sent.
//
//	Bind ──► [not run] ──Execute(max=0, or rows < max)──► [done]
//	              │                                          ▲
//	              └──Execute(max>0, rows >= max)──► [suspended: res, sent]
//	                                                   │    ▲
//	                                                   └────┘ Execute(max): next max rows
//
// A done portal keeps no rows. Executing it again returns no rows
// (Postgres's "SELECT 0" for a portal at its end) when the statement
// returns rows, and 55000 "cannot be run" when it does not. Postgres
// never re-runs a completed portal, so its writes cannot repeat.
type portal struct {
	name    string
	prep    *prepared
	args    []any
	formats []int // result-column format codes, Bind semantics

	ran  bool        // the statement has run (successfully)
	rows bool        // its result has columns (a SELECT, a RETURNING, SHOW, ...)
	res  *sql.Result // non-nil only while suspended: rows still to deliver
	sent int         // rows of res already delivered
	// cur is the open cursor of a suspended SELECT portal (N-149), in
	// place of res. Every path that drops the portal must close it
	// (closeCursor), or its scan and read view stay pinned.
	cur *sql.Cursor
}

// closeCursor closes the portal's cursor, if it has one.
func (pt *portal) closeCursor() {
	if pt.cur != nil {
		pt.cur.Close()
		pt.cur = nil
	}
}

// dropPortal removes one portal, closing its cursor.
func (c *conn) dropPortal(name string) {
	if pt, ok := c.portals[name]; ok {
		pt.closeCursor()
		delete(c.portals, name)
	}
}

// dropPortals removes every portal, closing their cursors: at the end of
// a transaction (ready) and of the connection.
func (c *conn) dropPortals() {
	for _, pt := range c.portals {
		pt.closeCursor()
	}
	clear(c.portals)
}

// paramOID is parameter i's wire type: the client's declaration when
// it made one, else the OID of the inferred column type.
//
// A parameter the statement gives no type ($1 alone in a select list)
// is described as OID 0, unknown, not as text (deep-look D-25): a driver
// told "text" refuses to encode an integer into it (pgx: "unable to
// encode 7 into text format"), while for unknown it picks the value's
// own text encoding, which the typed bind pass then converts by context.
func (p *prepared) paramOID(i int) uint32 {
	if i < len(p.paramOIDs) && p.paramOIDs[i] != 0 {
		return p.paramOIDs[i]
	}
	if p.info.Params[i] == "" {
		return 0
	}
	return oidForType(p.info.Params[i])
}

// run drives the session; the connection closes when it returns.
//
// A recover() fence turns any panic reachable from parse, plan, or
// execution into the loss of this one connection instead of the whole
// process — without it, one hostile or buggy statement would kill
// every other client's connection and the server itself. The client
// gets a best-effort ErrorResponse (XX000 internal_error), and the
// deferred close in Serve tears down the socket and rolls back any
// open transaction, so the engine's writer lock is never leaked.
func (c *conn) run() (err error) {
	defer func() {
		if r := recover(); r != nil {
			fmt.Fprintf(os.Stderr, "pgwire: panic on connection: %v\n%s", r, debug.Stack())
			c.send(msgErrorResponse, errorBody(
				serr.New("internal error", "panic", fmt.Sprint(r)), "", 0))
			c.w.Flush()
			err = serr.New("panic on connection", "panic", fmt.Sprint(r))
		}
	}()
	if err := c.startup(); err != nil {
		if errors.Is(err, errCancelHandled) {
			return nil
		}
		return err
	}
	for {
		// A frame already whole in the read buffer (pipelined behind the
		// last one) is read without touching the socket, so neither read
		// deadline below can matter to it, and both are skipped (NP-48).
		// Each arm is a SetReadDeadline: a timer update in the runtime
		// poller, two per frame, 33 frames for a 16-query pipelined
		// batch. Whenever a network read may happen, both are armed
		// exactly as before. A skipped arm leaves the previous deadline
		// in force, which is harmless: it only governs a read from the
		// socket, and the next frame that needs one re-arms first.
		buffered := c.frameBuffered()
		if !buffered {
			c.armIdleDeadline()
		}
		// Checked after arming: Shutdown sets the flag before it expires
		// the read deadline, so either this sees the flag or the read
		// below wakes on the expired deadline (armIdleDeadline cannot
		// overwrite it after the flag is seen unset). Messages the client
		// already sent are still served first — the Sync behind a
		// running Execute, say — so a statement that finishes during the
		// shutdown delivers its ReadyForQuery, not the FATAL; only a
		// connection about to wait on the network is ended.
		if c.srv.shuttingDown.Load() && c.r.Buffered() == 0 {
			return c.terminateForShutdown()
		}
		// Read the type byte under the idle deadline — a silent client
		// blocks here. Once a message has begun, armBodyDeadline bounds
		// the rest of the frame so a peer that dribbles a body cannot pin
		// this goroutine (see readBodyPrealloc for the memory side).
		typ, err := c.r.ReadByte()
		if err != nil {
			if c.srv.shuttingDown.Load() {
				return c.terminateForShutdown()
			}
			if c.idleTxExpired(err) {
				// The client sat inside a transaction block past the
				// timeout. Terminate it as Postgres does (FATAL 25P03);
				// the deferred session close in Serve rolls the block
				// back, releasing the engine's writer lock.
				c.sendFatal(fatalBody(
					"terminating connection due to idle-in-transaction timeout",
					"25P03"))
				return serr.New("idle-in-transaction timeout")
			}
			if c.idleSessExpired(err) {
				// Opt-in idle-session timeout (IdleTimeout): the client
				// sat idle between statements too long. Postgres's exact
				// FATAL 57P05.
				c.sendFatal(fatalBody(
					"terminating connection due to idle-session timeout",
					"57P05"))
				return serr.New("idle-session timeout")
			}
			return err
		}
		if !buffered {
			c.armBodyDeadline()
		}
		body, err := readBodyInto(c.r, maxMsgLen, &c.readBuf)
		if err != nil {
			if c.srv.shuttingDown.Load() {
				// armBodyDeadline cut the body short for Shutdown.
				return c.terminateForShutdown()
			}
			return err
		}
		// An owed Describe 'P' (see conn.owedDesc) is answered now unless
		// this message is that portal's Execute, which answers it with the
		// shape it produces. This comes before the inErr check: the answer
		// can be an error (a DDL dropped the table), and then this message
		// is discarded like any other after an error. owedDesc is only set
		// by a Describe that ran while inErr was clear, so it never sends
		// output inside the discard state.
		if c.owedDesc != nil && (typ != msgExecute || !c.executesOwed(body)) {
			c.answerOwed()
		}
		if c.inErr && typ != msgSync && typ != msgTerminate {
			continue
		}
		// No write deadline is armed here: stallWriter arms one before
		// each write that reaches the socket (see its comment), so time
		// spent executing — waiting for the writer lock, say — never
		// counts against it.
		r := &rbuf{b: body}
		switch typ {
		case msgQuery:
			q := r.cstr()
			if r.bad {
				// No NUL terminator. A simple-query error ends at its
				// own ReadyForQuery, so there is no Sync to wait for.
				c.protoError("bad Query message")
				c.inErr = false
				c.ready()
				break
			}
			c.simpleQuery(q)
		case msgParse:
			c.parse(r)
		case msgBind:
			c.bind(r)
		case msgDescribe:
			c.describe(r)
		case msgExecute:
			c.execute(r)
		case msgClose:
			c.closeTarget(r)
		case msgSync:
			// The segment's implicit transaction, if one opened, commits
			// here — or rolls back, if a statement in it failed.
			c.implicitArmed = false
			if err := c.sess.EndImplicit(); err != nil {
				c.send(msgErrorResponse, errorBody(err, "", 0))
			}
			c.inErr = false
			c.ready()
		case msgFlush:
			c.w.Flush()
		case msgTerminate:
			return nil
		default:
			c.send(msgErrorResponse, errorBody(
				serr.New("unsupported frontend message", "type", string(typ)), "", 0))
			c.w.Flush()
			return serr.New("unsupported frontend message")
		}
		if err := c.wErr(); err != nil {
			return err
		}
	}
}

// frameBuffered reports whether the next frontend frame (type byte,
// length, body) is entirely in c.r's buffer, so reading it cannot touch
// the socket. Peek within Buffered never reads either.
func (c *conn) frameBuffered() bool {
	n := c.r.Buffered()
	if n < 5 {
		return false
	}
	hdr, err := c.r.Peek(5)
	if err != nil {
		return false
	}
	// uint64: a hostile length near 2^32 must not wrap the comparison.
	return 1+uint64(binary.BigEndian.Uint32(hdr[1:])) <= uint64(n)
}

// terminateForShutdown ends the connection for Server.Shutdown with
// Postgres's FATAL 57P01; the deferred session close rolls back any
// open block.
func (c *conn) terminateForShutdown() error {
	c.sendFatal(fatalBody("terminating connection due to administrator command", "57P01"))
	return serr.New("server shutting down")
}

// fatalWriteTimeout caps the flush of a FATAL the server sends just
// before it closes the connection. The message is a courtesy. A client
// that is not reading must not hold the goroutine, and with it
// Shutdown's wait, for the full WriteTimeout.
const fatalWriteTimeout = time.Second

// sendFatal sends a connection-ending ErrorResponse and flushes it
// under fatalWriteTimeout (NP-30). stallWriter re-arms the session's
// WriteTimeout (a minute by default) before every socket write, which
// used to overwrite the one-second cap terminateForShutdown set.
// Leaving the session state turns that re-arming off. The connection
// is about to close, so nothing else will write.
func (c *conn) sendFatal(body wbuf) {
	c.inSession = false
	if c.nc != nil {
		c.nc.SetWriteDeadline(time.Now().Add(fatalWriteTimeout))
	}
	c.send(msgErrorResponse, body)
	c.w.Flush()
}

// armIdleDeadline sets the read deadline for the wait before the next
// message's type byte, according to the session's state:
//
//   - Inside a transaction block ('T', or failed 'E' — both hold state,
//     and a writable block holds the engine's global writer lock): the
//     idle-in-transaction timeout, so a silent client cannot pin the lock.
//   - Idle between statements: only the opt-in idle-session timeout, so a
//     legitimately long-lived pooled connection is not reaped by default.
//
// When neither applies it clears any deadline left over from a prior
// state, so a now-idle pooled session is not killed by a stale one.
func (c *conn) armIdleDeadline() {
	if c.nc == nil {
		return
	}
	if c.sess.Status() != sql.TxIdle {
		if c.idleTx > 0 {
			c.nc.SetReadDeadline(time.Now().Add(c.idleTx))
			return
		}
	} else if c.idleSess > 0 {
		c.nc.SetReadDeadline(time.Now().Add(c.idleSess))
		return
	}
	c.nc.SetReadDeadline(time.Time{})
}

// armBodyDeadline bounds the read of one in-flight message body, once its
// first byte has arrived. Disabled (readTx <= 0) it leaves whatever idle
// deadline armIdleDeadline set in force, so an in-transaction body read
// still inherits the idle-in-transaction bound.
//
// Shutdown expires every connection's read deadline once, after it sets
// shuttingDown. Arming readTx here could overwrite that expiry, and a
// client dribbling a body would then hold Shutdown for the full
// ReadTimeout. So the flag is checked after arming. Shutdown sets the
// flag before it touches the deadline, so either this sees the flag or
// Shutdown's expiry lands after ours. A body that is mostly in flight
// still gets shutdownBodyGrace to arrive, because a client's last
// message (the Sync behind an Execute, say) deserves its answer.
func (c *conn) armBodyDeadline() {
	if c.nc == nil {
		return
	}
	if c.readTx > 0 {
		c.nc.SetReadDeadline(time.Now().Add(c.readTx))
	}
	if c.srv.shuttingDown.Load() {
		c.nc.SetReadDeadline(time.Now().Add(shutdownBodyGrace))
	}
}

// shutdownBodyGrace is how long a message body that began before
// Shutdown may take to finish arriving.
const shutdownBodyGrace = time.Second

// stallWriter is the io.Writer beneath the connection's bufio.Writer.
// It arms the write deadline afresh before every write that reaches the
// socket, so WriteTimeout bounds a stall — one write making no progress
// — which is what it exists for: a client that stops draining while its
// transaction holds the writer lock. A deadline expiry latches into the
// buffered writer's sticky error, surfaces at c.wErr(), and ends the
// connection, which rolls back any open block and frees the lock.
//
// The deadline used to be armed once per incoming message, before the
// statement ran (deep-look D-15). Two things went wrong. Time spent
// executing counted against it, so a write that waited 900 ms for the
// writer lock under a 300 ms WriteTimeout committed and then found its
// reply's deadline long expired: the client saw a dropped connection
// for a committed write. And one deadline covered the whole reply, so a
// client reading a large result steadily was cut off once the total
// transfer outran WriteTimeout.
//
// It reads c.nc on every call rather than capturing it, so the TLS
// upgrade (which replaces c.nc) needs no rewiring.
type stallWriter struct{ c *conn }

func (w stallWriter) Write(p []byte) (int, error) {
	c := w.c
	if c.inSession && c.writeTx > 0 {
		c.nc.SetWriteDeadline(time.Now().Add(c.writeTx))
	}
	return c.nc.Write(p)
}

// idleTxExpired reports whether a read error is the armed
// idle-in-transaction deadline firing, as opposed to any other I/O
// failure.
func (c *conn) idleTxExpired(err error) bool {
	var ne net.Error
	return c.idleTx > 0 && c.sess.Status() != sql.TxIdle &&
		errors.As(err, &ne) && ne.Timeout()
}

// idleSessExpired reports whether a read error is the opt-in
// idle-session deadline firing while the session sits idle between
// statements (outside any transaction block).
func (c *conn) idleSessExpired(err error) bool {
	var ne net.Error
	return c.idleSess > 0 && c.sess.Status() == sql.TxIdle &&
		errors.As(err, &ne) && ne.Timeout()
}

// errCancelHandled reports a connection that existed only to deliver a
// CancelRequest; run treats it as a clean exit.
var errCancelHandled = errors.New("cancel request handled")

// startupTimeout bounds the whole pre-session phase — startup message,
// TLS handshake, SCRAM exchange. Postgres enforces the same idea as
// authentication_timeout: an unauthenticated peer must not pin a
// socket and goroutine forever by going silent mid-handshake.
const startupTimeout = 30 * time.Second

// startup performs the handshake: upgrade to TLS when configured
// (decline politely when not), dispatch cancel requests to their
// target connection, then authenticate the startup message — SCRAM
// when the server holds credentials, trust otherwise.
func (c *conn) startup() error {
	// Bound both directions of the whole pre-session phase: an
	// unauthenticated peer must not pin a socket by stalling its reads
	// (going silent) or its writes (never draining our handshake replies).
	c.nc.SetReadDeadline(time.Now().Add(startupTimeout))
	c.nc.SetWriteDeadline(time.Now().Add(startupTimeout))
	// Shutdown sets its flag and then expires every connection's read
	// deadline. If that expiry landed before the line above, this
	// connection would wait out the whole startupTimeout. Checking the
	// flag after arming closes the gap (see armBodyDeadline).
	if c.srv.shuttingDown.Load() {
		return serr.New("server shutting down")
	}
	// Each encryption negotiation may come once, as in Postgres
	// (ProcessStartupPacket's ssl_done / gss_done). Without the cap a
	// peer could loop SSLRequest or GSSENCRequest for the whole
	// startupTimeout, an unauthenticated loop the server answers every
	// time.
	var sslDone, gssDone bool
	for {
		body, err := readStartup(c.r)
		if err != nil {
			return err
		}
		r := &rbuf{b: body}
		code := r.u32()
		// A 3.x request with x > 0 (libpq 18 asks for 3.2) is served as
		// 3.0 after a NegotiateProtocolVersion, as Postgres serves a
		// minor version it does not have; it used to close the
		// connection without a word (deep-look D-51).
		minorAsked := uint32(0)
		if code>>16 == 3 && code&0xffff != 0 {
			minorAsked, code = code&0xffff, protoVersion3
		}
		switch code {
		case codeSSLRequest:
			if sslDone {
				return serr.New("SSLRequest repeated during startup")
			}
			sslDone = true
			if err := c.maybeStartTLS(); err != nil {
				return err
			}
		case codeGSSENCRequest:
			if gssDone {
				return serr.New("GSSENCRequest repeated during startup")
			}
			gssDone = true
			// Declined with a bare byte, not a framed message.
			if err := c.w.WriteByte('N'); err != nil {
				return err
			}
			c.w.Flush()
		case codeCancelRequest:
			// The whole connection exists to carry this one message: PID
			// and secret follow the code, and the protocol's answer is
			// silence — the socket just closes, whether or not anything
			// was canceled. Deliberately reachable without auth: the
			// crypto-random secret is itself the credential, and the
			// issuing session may be blocked inside a query, unable to
			// authenticate a second connection's exchange.
			pid := int32(r.u32())
			secret := r.u32()
			if !r.bad {
				c.srv.cancelBackend(pid, secret)
			}
			return errCancelHandled
		case protoVersion3:
			// Parameters (user, database, ...) follow as key/value
			// cstring pairs. The engine has no databases, so only user
			// matters, and only when authenticating.
			params := startupParams(r)
			if err := c.negotiateProtocol(minorAsked, params); err != nil {
				return err
			}
			if c.overLimit {
				// Postgres's exact message and SQLSTATE (53300
				// too_many_connections); pgx and libpq both surface it
				// verbatim.
				c.send(msgErrorResponse, fatalBody(
					"sorry, too many clients already", "53300"))
				c.w.Flush()
				return serr.New("connection limit reached",
					"max", fmt.Sprint(c.srv.MaxConns))
			}
			if c.srv.RequireTLS && !c.tlsOn && !localSocket(c.nc) {
				// What a hostssl-only pg_hba.conf answers, with its
				// SQLSTATE (28000 invalid_authorization_specification).
				c.send(msgErrorResponse, fatalBody(
					"connection requires TLS (send SSLRequest first)", "28000"))
				c.w.Flush()
				return serr.New("plaintext connection refused: TLS required")
			}
			if c.srv.Auth != nil {
				if err := c.authSCRAM(params["user"]); err != nil {
					return err
				}
			}
			c.openSession()
			// Startup parameters apply as SET would (application_name,
			// DateStyle, statement_timeout, ...), as in Postgres; a bad
			// value fails the connection, as it does there. The error
			// goes out at FATAL severity, as Postgres sends it (NP-30).
			// An ERROR tells the client the session survives, and libpq
			// would wait for a ReadyForQuery that never comes.
			if err := c.sess.ApplyStartupParams(params); err != nil {
				c.send(msgErrorResponse, fatalize(errorBody(err, "", 0)))
				c.w.Flush()
				return err
			}
			var auth wbuf
			auth.int32(authOK) // AuthenticationOk
			c.send(msgAuth, auth)
			for _, kv := range [][2]string{
				{"server_version", sql.ServerVersion},
				{"server_encoding", "UTF8"},
				{"client_encoding", "UTF8"},
				{"DateStyle", "ISO, MDY"},
				// Reported as Postgres reports it; a startup parameter
				// may have set it (N-069).
				{"IntervalStyle", c.sess.IntervalStyle().String()},
				{"integer_datetimes", "on"},
				{"standard_conforming_strings", "on"},
			} {
				var b wbuf
				b.cstr(kv[0])
				b.cstr(kv[1])
				c.send(msgParameterStatus, b)
			}
			var key wbuf
			key.int32(int(c.pid))
			key.int32(int(int32(c.secret)))
			c.send(msgBackendKeyData, key)
			c.statConnected(params)
			c.ready()
			// The session is established; from here the deadlines belong
			// to the per-message helpers (armIdleDeadline / armBodyDeadline
			// for reads, stallWriter for writes), so the startup ones must
			// go. Flush first, so the handshake's last bytes still go out
			// under the startup deadline.
			err := c.w.Flush()
			c.nc.SetReadDeadline(time.Time{})
			c.nc.SetWriteDeadline(time.Time{})
			c.inSession = true
			if err != nil {
				return err
			}
			if err := c.wErr(); err != nil {
				return err
			}
			// The handshake wrote through a startup-sized writer, now
			// empty; results get the full-size one (see startupBufSize).
			c.w = bufio.NewWriterSize(stallWriter{c}, writeBufSize)
			return nil
		default:
			return serr.New("unsupported protocol version", "version", fmt.Sprint(code))
		}
	}
}

// openSession builds the connection's SQL session once the client has
// authenticated: pg_backend_pid() reports the BackendKeyData pid, and
// SQL DEALLOCATE / DISCARD ALL reach the protocol-level statements this
// connection holds (deep-look D-51). Deferred to here from accept
// (NP-48): an unauthenticated connection, or one about to be refused at
// MaxConns, never needed one.
func (c *conn) openSession() {
	c.sess = c.srv.db.NewSession()
	c.sess.SetBackendPID(c.pid)
	c.sess.OnDeallocate(c.deallocate)
}

// maybeStartTLS answers one SSLRequest: 'S' and a TLS upgrade when the
// server has a TLS config, a polite 'N' when it does not (or when the
// stream is already TLS — a client bug Postgres also refuses).
func (c *conn) maybeStartTLS() error {
	st := c.srv.currentTLS()
	if st == nil || st.cfg == nil || c.tlsOn {
		if err := c.w.WriteByte('N'); err != nil {
			return err
		}
		return c.w.Flush()
	}
	// A compliant client sends nothing more until it sees 'S', so any
	// bytes already buffered were pipelined in the clear. Honoring them
	// after the upgrade would let an active attacker splice a plaintext
	// prefix into the "secure" session — drop the connection instead.
	if c.r.Buffered() > 0 {
		return serr.New("protocol data pipelined after SSLRequest")
	}
	if err := c.w.WriteByte('S'); err != nil {
		return err
	}
	if err := c.w.Flush(); err != nil {
		return err
	}
	tc := tls.Server(c.nc, st.cfg)
	// Handshake reads and writes inherit the startup deadlines already
	// armed on the underlying socket.
	if err := tc.Handshake(); err != nil {
		return serr.Wrap(err, "TLS handshake")
	}
	// Everything from here — including the startup message the client
	// now retries — flows through the TLS record layer, so the buffered
	// reader and writer must be rebuilt around it.
	c.nc = tc
	c.r = bufio.NewReader(tc)
	c.w = bufio.NewWriterSize(stallWriter{c}, startupBufSize)
	c.tlsOn, c.tlsSt = true, st
	return nil
}

// negotiateProtocol sends NegotiateProtocolVersion when the client
// asked for a minor version above 3.0 or sent protocol options (startup
// parameters named _pq_.*, reserved for protocol extensions): bytdb
// serves 3.0 and recognizes no options, so the message names 0 as the
// newest minor version and lists every option. The options are removed
// from params; they are not configuration parameters. The client then
// either continues on 3.0 or disconnects.
func (c *conn) negotiateProtocol(minorAsked uint32, params map[string]string) error {
	var opts []string
	for k := range params {
		if strings.HasPrefix(k, "_pq_.") {
			opts = append(opts, k)
		}
	}
	if minorAsked == 0 && len(opts) == 0 {
		return nil
	}
	slices.Sort(opts)
	var b wbuf
	b.int32(0) // newest minor version supported: 3.0
	b.int32(len(opts))
	for _, o := range opts {
		b.cstr(o)
		delete(params, o)
	}
	c.send(msgNegotiateProtocol, b)
	return nil
}

// startupParams collects the startup message's key/value cstring
// pairs; the list ends at its empty-key terminator.
func startupParams(r *rbuf) map[string]string {
	params := map[string]string{}
	for {
		k := r.cstr()
		if k == "" || r.bad {
			return params
		}
		params[k] = r.cstr()
	}
}

// testPanicQuery, when set to a non-empty string, makes the matching
// simple query panic. Only tests set it, to exercise run's recover
// fence — there is no known statement that panics, and there should
// never be one. Atomic because connection goroutines read it.
var testPanicQuery atomic.Value // string

// simpleQuery runs a Query buffer: each ;-separated statement in
// order, stopping at the first error. Results are always text format.
func (c *conn) simpleQuery(q string) {
	if s, _ := testPanicQuery.Load().(string); s != "" && strings.TrimSpace(q) == s {
		panic("test-injected panic: " + q)
	}
	parts := splitStatements(q)
	if len(parts) == 0 {
		c.send(msgEmptyQuery, nil)
		c.ready()
		return
	}
	// One cancellation scope spans the whole query buffer, so a
	// CancelRequest arriving between two of its statements still stops
	// the batch (the next statement fails on the canceled context).
	ctx := c.armCancel()
	defer c.disarmCancel()
	c.statActive(q)
	defer c.statIdle()
	// Several statements in one Query run as one implicit transaction,
	// as in Postgres (deep-look D-32): a failure rolls back the writes
	// before it. A single statement keeps plain autocommit (and with it
	// the optimistic-conflict retry).
	if len(parts) > 1 {
		c.sess.ArmImplicit()
	}
	failed := false
	for _, p := range parts {
		start := time.Now()
		st, err := c.srv.db.Prepare(p.text)
		if err != nil {
			c.logQuery(p.text, start, err)
			c.sendError(err, q, p.off)
			failed = true
			break
		}
		// Parsing's own notices (an identifier over 63 bytes truncated,
		// N-063) go out before the statement runs, as Postgres's scanner
		// raises them. Postgres lexes the whole Query string first, so a
		// later statement's notices would precede an earlier one's
		// results there; here each statement's come just before its own.
		if n := st.Notice(); n != "" {
			c.sendNotice(n)
		}
		// A plain SELECT streams its rows as they are produced (NP-49):
		// RowDescription goes out with the first row (or the end of an
		// empty result), each DataRow as its row is made. Every other statement comes back whole and is
		// sent below as before.
		res, err := c.execStreamed(ctx, st, nil, nil, true, nil)
		c.logQuery(p.text, start, err)
		if err != nil {
			c.sendError(err, q, p.off)
			failed = true
			break
		}
		if res.Notice != "" {
			c.sendNotice(res.Notice)
		}
		if c.strm.started {
			c.sendStreamedComplete(st.Command(), res)
			continue
		}
		// A query is described and its rows sent even with no columns:
		// SELECT FROM t answers with an empty RowDescription and one
		// empty DataRow per row, as Postgres does (N-150).
		if len(res.Cols) > 0 || st.ReturnsRows() {
			c.sendRowDescription(res.Cols, res.Types, nil)
			if !c.sendDataRows(res.Rows, nil, res.Types, res.Cols) {
				// An encoding error (reported) or a dead socket. Either
				// way the batch failed, so EndImplicit below must roll
				// it back, not commit it and then report nothing (NP-30).
				failed = true
				break
			}
		}
		c.sendCommandComplete(st.Command(), res)
	}
	if err := c.sess.EndImplicit(); err != nil && !failed {
		c.sendError(err, q, 0) // the commit itself failed (a conflict, say)
	}
	c.inErr = false // simple-query errors end at their own ReadyForQuery
	c.ready()
}

// loneExecuteBeforeSync reports whether the unread bytes already buffered
// in c.r prove that the current Execute is the sole statement before the
// next Sync: zero or more complete Close messages followed immediately by
// Sync.
//
// This is strictly a safe optimization (letting single-statement extended
// queries run in autocommit mode with OCC conflict retries), never a
// correctness gate: when the buffer is empty (e.g. a TCP/4 KiB split),
// truncated mid-message, or followed by Flush/Parse/Bind/Describe/Execute,
// it returns false and Execute runs inside an implicit transaction that
// Sync commits or rolls back (NP-09).
func (c *conn) loneExecuteBeforeSync() bool {
	n := c.r.Buffered()
	if n == 0 {
		return false
	}
	buf, err := c.r.Peek(n)
	if err != nil {
		return false
	}
	for len(buf) > 0 {
		switch buf[0] {
		case msgSync:
			return true
		case msgClose:
			if len(buf) < 5 {
				return false
			}
			msgLen := binary.BigEndian.Uint32(buf[1:5])
			if msgLen < 4 || uint64(msgLen)+1 > uint64(len(buf)) {
				return false
			}
			buf = buf[1+int(msgLen):]
		default:
			return false
		}
	}
	return false
}

// parse handles Parse: name, query, and optional parameter-type
// declarations. The statement is parsed and described eagerly, so
// unknown tables and columns fail here, as in Postgres.
func (c *conn) parse(r *rbuf) {
	name := r.cstr()
	query := r.cstr()
	n := r.count(4) // an OID is 4 bytes
	oids := make([]uint32, n)
	for i := range oids {
		oids[i] = r.u32()
	}
	if r.bad {
		c.protoError("bad Parse message")
		return
	}
	// Postgres refuses to re-Parse an existing *named* statement (42P05);
	// only the unnamed statement ("") may be silently replaced. Enforcing
	// this both matches drivers' expectations and stops a name from being
	// leaked-then-reused in a way that hides the cap below.
	if name != "" {
		if _, exists := c.stmts[name]; exists {
			c.sendError(serr.New("prepared statement already exists", "name", name), "", 0)
			return
		}
		if len(c.stmts) >= maxPreparedStmts {
			c.sendError(serr.New("too many prepared statements",
				"limit", fmt.Sprint(maxPreparedStmts)), "", 0)
			return
		}
	}
	// The version is read before Describe resolves the catalog: see
	// bytdb.Engine.CatalogVersion for why that order is the safe one.
	p := &prepared{query: query, paramOIDs: oids, declTypes: declaredTypes(oids),
		catVer: c.srv.db.CatalogVersion()}
	// The query goes through the same splitter as a simple Query
	// (NP-30), for three reasons:
	//   - A query of only comments, whitespace and semicolons is an
	//     empty statement (Execute answers EmptyQueryResponse), not a
	//     syntax error.
	//   - The part's offset is the base for an error position. The text
	//     used to be TrimSpace'd before Prepare, so a syntax error after
	//     leading whitespace or newlines pointed that many characters
	//     too early.
	//   - Several statements get Postgres's refusal (42601), and
	//     "select 1;;" (an empty statement after the first) is accepted,
	//     as Postgres accepts it.
	parts := splitStatements(query)
	if len(parts) > 1 {
		c.sendError(serr.New("cannot insert multiple commands into a prepared statement"), query, 0)
		return
	}
	if len(parts) == 1 {
		part := parts[0]
		st, err := c.srv.db.Prepare(part.text)
		if err != nil {
			c.sendError(err, query, part.off)
			return
		}
		// Truncation notices (N-063) belong to Parse, as in Postgres, and
		// precede any analysis error Describe raises. Execute does not
		// repeat them: Stmt.Exec leaves them out of its Result.
		if n := st.Notice(); n != "" {
			c.sendNotice(n)
		}
		info, err := st.DescribeParams(p.declTypes)
		if err != nil {
			c.sendError(err, query, part.off)
			return
		}
		p.stmt, p.info = st, info
	}
	c.stmts[name] = p
	c.send(msgParseComplete, nil)
}

// declaredTypes maps Parse's parameter OIDs to bytdb types for
// DescribeParams; nil when no OID maps (the usual case: pgx and most
// drivers declare nothing and take Describe's inferences).
func declaredTypes(oids []uint32) []bytdb.ColType {
	var out []bytdb.ColType
	for i, oid := range oids {
		if t := typeForOID(oid); t != "" {
			if out == nil {
				out = make([]bytdb.ColType, len(oids))
			}
			out[i] = t
		}
	}
	return out
}

// bind handles Bind: decode the parameter values against the
// statement's parameter types and remember the result formats.
func (c *conn) bind(r *rbuf) {
	pname := r.cstr()
	sname := r.cstr()
	// Every count is checked against the bytes left before its slice is
	// made (rbuf.count): a format code is 2 bytes, a parameter at least
	// its 4-byte length.
	//
	// pformats, vals and nulls live only as long as this message, so they
	// are the connection's scratch, resliced (NP-48). vals alias the
	// message body; every decoder below copies what it keeps. formats
	// stays a fresh slice: the portal keeps it.
	pformats := scratch(&c.bindFmts, r.count(2))
	for i := range pformats {
		pformats[i] = r.u16()
	}
	vals := scratch(&c.bindVals, r.count(4))
	nulls := scratch(&c.bindNulls, len(vals))
	for i := range vals {
		v, ok := r.bytesN()
		vals[i], nulls[i] = v, !ok
	}
	// Drop the aliases into the body once bind returns, so the scratch
	// never holds a previous message's bytes (the body buffer is reused
	// anyway, but a body past readBufRetain is a buffer of its own).
	defer clear(vals)
	formats := make([]int, r.count(2))
	for i := range formats {
		formats[i] = r.u16()
	}
	if r.bad {
		c.protoError("bad Bind message")
		return
	}
	// Only the unnamed portal may be silently replaced. Binding a name
	// that is still open is Postgres's 42P03 (NP-30), as re-Parsing a
	// named statement is 42P05. Replacing it quietly would discard a
	// suspended portal's remaining rows under the client.
	_, exists := c.portals[pname]
	if exists && pname != "" {
		c.sendError(serr.New(`portal "`+pname+`" already exists`), "", 0)
		return
	}
	// Bound retained portals as parse() bounds statements: a new name may
	// not push the map past the ceiling. The unnamed portal "" is a single
	// reused slot, so it never counts as growth.
	if !exists && len(c.portals) >= maxPortals {
		c.sendError(serr.New("too many portals", "limit", fmt.Sprint(maxPortals)), "", 0)
		return
	}
	p, ok := c.stmts[sname]
	if !ok {
		c.sendError(serr.New(`prepared statement "`+sname+`" does not exist`), "", 0)
		return
	}
	// DDL since the statement was described may have changed what its
	// parameters infer. The values below are decoded by those types,
	// so the check comes first (NP-30, see revalidate).
	//
	// A statement whose result shape the client was never sent (Parse,
	// then straight to Bind, as pgx's exec mode and libpq's PQexecParams
	// pipeline it) adopts a new result shape instead (N-120). The client
	// holds no RowDescription for it, so none can be stale; this is the
	// statement Postgres would have parsed had the DDL come first. A
	// changed parameter inference is still refused. Postgres fixes the
	// parameter types at Parse, and the client may have encoded its
	// values by them.
	if err := c.revalidate(p, !p.told, false); err != nil {
		c.sendError(err, p.query, 0)
		return
	}
	want := 0
	if p.stmt != nil {
		want = p.stmt.NumParams()
	}
	if len(vals) != want {
		c.sendError(serr.New("wrong number of parameters",
			"want", fmt.Sprint(want), "got", fmt.Sprint(len(vals))), "", 0)
		return
	}
	// The protocol allows 0 format codes (all text), 1 (applies to
	// every item), or exactly one per item — Postgres's own wording
	// below. Anything else used to index formatFor out of range: a
	// panic any client could trigger at will, where the fuzz target
	// promises malformed frames produce protocol errors, never panics.
	if len(pformats) > 1 && len(pformats) != len(vals) {
		c.protoError(fmt.Sprintf("bind message has %d parameter formats but %d parameters",
			len(pformats), len(vals)))
		return
	}
	// Result formats are consumed later (Describe 'P' and Execute), so
	// reject the mismatch here, at the message that carried it.
	ncols := 0
	if p.info != nil {
		ncols = len(p.info.Cols)
	}
	if len(formats) > 1 && len(formats) != ncols {
		c.protoError(fmt.Sprintf("bind message has %d result formats but query has %d columns",
			len(formats), ncols))
		return
	}
	args := make([]any, len(vals))
	ivStyle := c.sess.IntervalStyle()
	for i := range vals {
		oid := p.paramOID(i)
		var v any // nil = SQL NULL
		if !nulls[i] {
			var err error
			v, err = decodeParamStyle(vals[i], formatFor(pformats, i), oid, ivStyle)
			if err != nil {
				c.sendError(serr.Wrap(err, "param", fmt.Sprintf("$%d", i+1)), "", 0)
				return
			}
		}
		// The value keeps the type it was decoded as (the client's
		// declaration, else what Describe inferred): a timestamp decodes
		// to int64 microseconds and a date to int64 days, which would
		// otherwise bind as bigint, so extract(epoch from $1) failed with
		// 42883 (N-078). A NULL keeps it too, as Postgres's typed
		// parameter does. sql.TypedArg decides which types fix the
		// placeholder's; text-form ones (text, jsonb, money) stay
		// untyped strings that adapt to context, as before.
		if t := typeForOID(oid); t != "" {
			args[i] = sql.TypedArg{Val: v, Type: t}
		} else {
			args[i] = v
		}
	}
	// Replacing the unnamed portal ends the old one, cursor and all.
	c.dropPortal(pname)
	c.portals[pname] = &portal{name: pname, prep: p, args: args, formats: formats}
	c.send(msgBindComplete, nil)
}

// maxBindScratch is the most parameters Bind's scratch slices keep
// capacity for. A statement with more (a bulk multi-row INSERT can
// carry thousands) gets fresh slices for that message, so one huge Bind
// does not pin megabytes for the connection's life (65,535 parameters
// would pin ~1.6 MiB across the three slices).
const maxBindScratch = 256

// scratch returns *p resliced to length n, growing it when its capacity
// is short. Past maxBindScratch the slice is fresh and *p is left
// alone. The contents are not cleared; callers overwrite every element.
func scratch[T any](p *[]T, n int) []T {
	if n > maxBindScratch {
		return make([]T, n)
	}
	if cap(*p) < n {
		*p = make([]T, n, max(n, 8))
	}
	return (*p)[:n]
}

// describe handles Describe for a statement ('S': parameter types
// then row shape) or a portal ('P': row shape in the bound formats).
func (c *conn) describe(r *rbuf) {
	kind := r.byte()
	name := r.cstr()
	if r.bad {
		c.protoError("bad Describe message")
		return
	}
	switch kind {
	case 'S':
		p, ok := c.stmts[name]
		if !ok {
			c.sendError(serr.New(`prepared statement "`+name+`" does not exist`), "", 0)
			return
		}
		if err := c.revalidate(p, true, true); err != nil {
			c.sendError(err, p.query, 0)
			return
		}
		p.told = true
		var b wbuf
		n := 0
		if p.stmt != nil {
			n = p.stmt.NumParams()
		}
		b.int16(n)
		for i := range n {
			b.int32(int(p.paramOID(i)))
		}
		c.send(msgParamDesc, b)
		// A query with no columns (SELECT FROM t) is still described,
		// with zero fields, as Postgres does; NoData is for statements
		// that return no rows (N-150).
		if p.info == nil || (len(p.info.Cols) == 0 && !p.stmt.ReturnsRows()) {
			c.send(msgNoData, nil)
			return
		}
		c.sendRowDescription(p.info.Cols, p.info.Types, nil)
	case 'P':
		pt, ok := c.portals[name]
		if !ok {
			c.sendError(serr.New(`portal "`+name+`" does not exist`), "", 0)
			return
		}
		// A portal that has not run and returns rows has its answer
		// deferred to the next message (see conn.owedDesc): its Execute,
		// if that comes next, describes the shape it actually produces.
		// A statement without rows answers NoData now. No DDL can give it
		// rows, so there is nothing to wait for.
		//
		// Only a statement the client was never told a shape for defers.
		// A client that holds a Describe 'S' reply may decode by it.
		// Postgres never sends a portal description that differs from
		// it, because the locks Bind takes hold until Sync. So for such
		// a statement the DDL keeps its 0A000 (Bind's or Execute's
		// refusal), which is what Postgres answers when the DDL lands
		// between the two round trips.
		if !pt.ran && pt.res == nil && !pt.prep.told && pt.prep.describesRows() {
			c.owedDesc = pt
			return
		}
		c.describePortal(pt)
	default:
		c.protoError("bad Describe kind")
	}
}

// describePortal answers Describe 'P' for pt now: its stored rows' shape
// when it is suspended, else its statement's description, revalidated
// against DDL since it was made.
func (c *conn) describePortal(pt *portal) {
	switch {
	case pt.res != nil:
		// Suspended: its rows are already shaped, and the client holds
		// the description it decodes them by. Describing the statement
		// again could report a shape the stored rows do not have.
		c.sendRowDescription(pt.res.Cols, pt.res.Types, pt.formats)
		return
	case pt.cur != nil:
		// A suspended cursor, likewise (N-149). Its first Fetch ran the
		// query to its first row, so the shape is known. An owed Execute
		// may have described a shape the statement's own description
		// no longer matches (N-120), and the cursor's is what its rows
		// carry.
		c.sendRowDescription(pt.cur.Cols(), pt.cur.Types(), pt.formats)
		return
	}
	if err := c.revalidate(pt.prep, false, false); err != nil {
		c.sendError(err, pt.prep.query, 0)
		return
	}
	if !pt.prep.describesRows() {
		c.send(msgNoData, nil)
		return
	}
	pt.prep.told = true
	c.sendRowDescription(pt.prep.info.Cols, pt.prep.info.Types, pt.formats)
}

// executesOwed reports whether an Execute message's body runs the
// portal whose Describe is owed. Only the name needs comparing: nothing
// ran between that Describe and this message, so the name still maps to
// the same portal. The body must also be whole (the name's terminator
// and the 4-byte row limit), so execute cannot fail to parse a message
// that this check accepted. The name is compared without converting it
// to a string, which would allocate.
func (c *conn) executesOwed(body []byte) bool {
	i := bytes.IndexByte(body, 0)
	return i >= 0 && len(body)-(i+1) >= 4 && string(body[:i]) == c.owedDesc.name
}

// answerOwed answers an owed Describe 'P' as Describe would have, when
// the next message is not that portal's Execute.
func (c *conn) answerOwed() {
	pt := c.owedDesc
	c.owedDesc = nil
	c.describePortal(pt)
}

// payOwedShape answers the owed Describe 'P' with the shape the portal's
// Execute produced: cols and types as the result carries them. It runs
// before the first row, from the stream's or the cursor's header, or
// once a materialized result exists. Bind's result formats were checked
// against the shape known then. One code applies to every column and
// fits any shape, but one code per column only fits the same count. A
// different count is refused (0A000) as before, and sendError then pays
// the description Describe would have given (payOwedFallback).
func (c *conn) payOwedShape(cols []string, types []bytdb.ColType) error {
	pt := c.owedDesc
	if len(pt.formats) > 1 && len(pt.formats) != len(cols) {
		return serr.New(errResultTypeChanged)
	}
	c.owedDesc = nil
	pt.prep.told = true
	c.sendRowDescription(cols, types, pt.formats)
	return nil
}

// payOwedFallback answers an owed Describe 'P' when its Execute fails
// before the result has a shape, or with a shape it cannot describe.
// The answer is the statement's description, as Describe would have sent
// it, and the error follows it, as it follows Postgres's RowDescription.
// That is also this server's reply before N-120. No rows follow an
// error, so the description cannot mislead the client about any. A
// description whose column count no longer fits per-column formats
// (a Describe 'S' adopted a new shape after Bind) is left out. Building
// it would index the formats out of range.
func (c *conn) payOwedFallback() {
	pt := c.owedDesc
	c.owedDesc = nil
	info := pt.prep.info
	if len(pt.formats) > 1 && len(pt.formats) != len(info.Cols) {
		return
	}
	pt.prep.told = true
	c.sendRowDescription(info.Cols, info.Types, pt.formats)
}

// execute runs a bound portal, or continues a suspended one. maxRows is
// the Execute message's row limit: 0 delivers every row, n > 0 at most
// n and then PortalSuspended when the limit was reached (see portal).
func (c *conn) execute(r *rbuf) {
	name := r.cstr()
	// The limit is an int32 on the wire. Postgres reads it signed and
	// treats anything <= 0 as "no limit"; so does this.
	maxRows := int(int32(r.u32()))
	if r.bad {
		c.protoError("bad Execute message")
		return
	}
	pt, ok := c.portals[name]
	if !ok {
		c.sendError(serr.New(`portal "`+name+`" does not exist`), "", 0)
		return
	}
	if pt.prep.stmt == nil {
		c.send(msgEmptyQuery, nil)
		return
	}
	if pt.ran {
		c.fetch(pt, maxRows)
		return
	}
	// owed: this Execute answers its portal's Describe 'P' (see
	// conn.owedDesc). run() answers any other owed Describe before
	// dispatching a message, and lets an Execute through only when
	// executesOwed matched it to the owed portal. The early returns above
	// cannot be taken then: the body is whole, the portal exists, and an
	// owed portal has a statement and has not run.
	//
	// An owed Execute skips revalidate. The client has no shape for this
	// result to hold the rows to (the description goes out with the
	// result, see payOwedShape), and Bind already decoded its
	// parameters. A statement that DDL broke (its table dropped) fails
	// when it runs, as it would after revalidate passed and the DDL
	// landed after that.
	owed := c.owedDesc != nil
	if !owed {
		if err := c.revalidate(pt.prep, false, false); err != nil {
			c.sendError(err, pt.prep.query, 0)
			return
		}
	}
	// Extended-protocol statements before Sync share one implicit
	// transaction (D-32, NP-09) unless the buffered wire bytes prove this
	// Execute is the sole statement before Sync (preserving autocommit
	// OCC retries for single-statement [Parse][Bind][Execute][Close*][Sync]).
	if !c.implicitArmed && !c.loneExecuteBeforeSync() {
		c.sess.ArmImplicit()
		c.implicitArmed = true
	}
	ctx := c.armCancel()
	c.statActive(pt.prep.query)
	start := time.Now()
	// Without a row limit a plain SELECT streams (NP-49), checked
	// against the described shape before its first row (streamHeader).
	// With one, the same SELECT opens a cursor (N-149) that delivers
	// this Execute's rows and stays suspended for the next; anything
	// else materializes, and a suspended portal hands out the held rows
	// (see portal).
	//
	// An owed Execute holds the result to no description (want nil).
	// The stream's header (streamHeader) or the cursor's (payOwedShape)
	// describes whatever shape the statement produced, before its first
	// row.
	var want []bytdb.ColType
	if pt.prep.info != nil && !owed {
		want = pt.prep.info.Types
	}
	var res *sql.Result
	var err error
	streamed := false
	if maxRows <= 0 {
		res, err = c.execStreamed(ctx, pt.prep.stmt, pt.args, pt.formats, false, want)
		streamed = c.strm.started
	} else {
		var cur *sql.Cursor
		header := cursorHeader(want)
		if owed {
			header = c.payOwedShape
		}
		cur, err = c.sess.OpenCursor(pt.prep.stmt, header, pt.args...)
		if cur != nil {
			pt.ran, pt.rows, pt.cur = true, true, cur
			err = c.fetchCursor(ctx, pt, maxRows)
			c.logQuery(pt.prep.query, start, err)
			c.statIdle()
			c.disarmCancel()
			return
		}
		if err == nil {
			res, err = c.sess.ExecStmtCtx(ctx, pt.prep.stmt, pt.args...)
		}
	}
	c.logQuery(pt.prep.query, start, err)
	c.statIdle()
	c.disarmCancel()
	if err != nil {
		c.sendError(err, pt.prep.query, 0)
		return
	}
	// A materialized result answers an owed Describe here, with its own
	// shape. This comes before the notice, so the description precedes
	// everything this Execute sends, as Postgres's Describe reply does.
	// A streamed result's header has answered it already.
	if owed && !streamed {
		if err := c.payOwedShape(res.Cols, res.Types); err != nil {
			c.sendError(err, pt.prep.query, 0)
			return
		}
	}
	if res.Notice != "" {
		c.sendNotice(res.Notice)
	}
	if streamed {
		// Delivered whole: the portal is done, and keeps nothing.
		pt.ran, pt.rows = true, true
		c.sendStreamedComplete(pt.prep.info.Command, res)
		return
	}
	// A DDL can still commit between revalidate and the statement's own
	// snapshot. The rows then carry a shape the client was never
	// described; refuse rather than send bytes it would misread (the
	// statement has run, but the reply is the client's only view of it).
	// The comparison is by wire OID, the thing the client decodes by
	// (NP-30). It used to compare only the column count, so ALTER COLUMN
	// n TYPE text landing in that window sent text bytes under an int8
	// description. An owed Execute described res itself (above), so its
	// rows match by construction.
	if !owed && pt.prep.info != nil && len(res.Cols) > 0 && !sameResultOIDs(pt.prep.info.Types, res.Types) {
		c.sendError(serr.New(errResultTypeChanged), pt.prep.query, 0)
		return
	}
	pt.ran, pt.rows = true, len(res.Cols) > 0 || pt.prep.stmt.ReturnsRows()
	if !pt.rows {
		c.sendCommandComplete(pt.prep.info.Command, res)
		return
	}
	pt.res = res
	c.fetch(pt, maxRows)
}

// fetch delivers up to maxRows (all when maxRows <= 0) of a portal's
// remaining rows. If the limit was reached, it answers PortalSuspended
// and keeps the rest for the next Execute. Otherwise the portal is
// done and gets its CommandComplete. A done portal fetches as Postgres
// does: no rows for a row-returning statement ("SELECT 0"), and 55000
// for one without rows, whose writes must not run twice.
//
// The limit is reached even when it consumes the last row exactly.
// Postgres suspends then too, because it cannot know no row follows
// until it tries to read one. The next Execute gets zero rows and the
// CommandComplete.
func (c *conn) fetch(pt *portal, maxRows int) {
	if pt.cur != nil {
		// A suspended cursor: this Execute resumes its scan, so it is a
		// running statement again, cancellable and visible as active.
		ctx := c.armCancel()
		c.statActive(pt.prep.query)
		c.fetchCursor(ctx, pt, maxRows) //nolint:errcheck // reported to the client already
		c.statIdle()
		c.disarmCancel()
		return
	}
	cmd := pt.prep.info.Command
	if pt.res == nil {
		if !pt.rows {
			c.sendError(serr.New(`portal "`+pt.name+`" cannot be run`), pt.prep.query, 0)
			return
		}
		c.sendCommandComplete(cmd, &sql.Result{})
		return
	}
	res := pt.res
	rest := res.Rows[pt.sent:]
	if maxRows > 0 && len(rest) >= maxRows {
		if !c.sendDataRows(rest[:maxRows], pt.formats, res.Types, res.Cols) {
			c.finishPortal(pt)
			return
		}
		pt.sent += maxRows
		c.send(msgPortalSuspended, nil)
		return
	}
	whole := pt.sent == 0
	c.finishPortal(pt)
	if !c.sendDataRows(rest, pt.formats, res.Types, res.Cols) {
		return
	}
	if whole {
		// Delivered in one Execute: the statement's own tag, exactly as
		// before suspension existed.
		c.sendCommandComplete(cmd, res)
		return
	}
	// The last part of a paged result. Postgres's tag then counts the
	// rows this Execute delivered (PortalRun copies the portal's tag and
	// overwrites its count with nprocessed), not the statement's total.
	part := *res
	part.Rows = rest
	part.RowsAffected = len(rest)
	c.sendCommandComplete(cmd, &part)
}

// finishPortal marks a portal done and drops its stored rows, so a
// finished portal held open until its transaction ends pins nothing.
func (c *conn) finishPortal(pt *portal) {
	pt.res, pt.sent = nil, 0
	pt.closeCursor()
}

// fetchCursor delivers up to maxRows of a cursor portal's rows (N-149),
// each encoded as the scan produces it, then answers PortalSuspended
// when the limit was reached or CommandComplete at the end. As fetch's
// paging does, the end's tag counts the rows this Execute delivered
// (all of them, when one Execute took the whole result). An error comes
// after the rows already sent, as Postgres sends it, and ends the
// portal; the error is returned for the query log, already reported.
func (c *conn) fetchCursor(ctx context.Context, pt *portal, maxRows int) error {
	cur := pt.cur
	ivStyle := c.sess.IntervalStyle()
	n, done, err := cur.Fetch(ctx, maxRows, func(row []any) error {
		return c.sendDataRow(row, pt.formats, cur.Types(), cur.Cols(), ivStyle)
	})
	if err != nil {
		// Fetch closed the cursor and failed the block it ran in.
		pt.cur = nil
		if errors.Is(err, errClientGone) {
			// As in sendDataRows: nothing can reach the client; the
			// connection ends at run's next write check.
			c.sess.Fail()
			return err
		}
		c.sendError(err, pt.prep.query, 0)
		return err
	}
	if !done {
		c.send(msgPortalSuspended, nil)
		return nil
	}
	pt.cur = nil // the cursor closed itself at the end
	res := cur.Result()
	if res == nil {
		res = &sql.Result{}
	}
	if res.Notice != "" {
		c.sendNotice(res.Notice)
	}
	c.sendCommandCompleteN(pt.prep.info.Command, res, n)
	return nil
}

// cursorHeader is a cursor's result-shape check: a DDL can commit
// between revalidate and the cursor's view, and rows of a shape the
// client was never described must not go out (see execute). want nil
// means no description to hold the rows to.
func cursorHeader(want []bytdb.ColType) func([]string, []bytdb.ColType) error {
	if want == nil {
		return nil
	}
	return func(_ []string, types []bytdb.ColType) error {
		if !sameResultOIDs(want, types) {
			return serr.New(errResultTypeChanged)
		}
		return nil
	}
}

// deallocate is the session's DEALLOCATE / DISCARD ALL hook: it drops
// one named protocol-level statement, or all of them for name "". The
// statement namespace is shared with Parse/Close, as in Postgres, so
// a pgx statement cache's names are what DEALLOCATE takes. Portals stay:
// each holds what it needs to run.
func (c *conn) deallocate(name string) error {
	if name == "" {
		clear(c.stmts)
		return nil
	}
	if _, ok := c.stmts[name]; !ok {
		return serr.New(`prepared statement "` + name + `" does not exist`)
	}
	delete(c.stmts, name)
	return nil
}

// localSocket reports whether nc arrived on a Unix-domain socket.
func localSocket(nc net.Conn) bool {
	la := nc.LocalAddr()
	return la != nil && la.Network() == "unix"
}

// statConnected records the startup identity for pg_stat_activity.
func (c *conn) statConnected(params map[string]string) {
	addr := ""
	if ra := c.nc.RemoteAddr(); ra != nil {
		addr = ra.String()
	}
	c.statMu.Lock()
	c.stat.PID = c.pid
	c.stat.User = params["user"]
	c.stat.AppName = params["application_name"]
	c.stat.ClientAddr = addr
	c.stat.State = "idle"
	c.statMu.Unlock()
}

// statActive marks the connection as executing q.
func (c *conn) statActive(q string) {
	c.statMu.Lock()
	c.stat.State = "active"
	c.stat.Query = q
	c.statMu.Unlock()
}

// statIdle records the post-statement state — plain idle, or idle
// inside a (possibly failed) transaction block. The query text stays,
// as Postgres keeps the last statement visible on idle backends.
func (c *conn) statIdle() {
	state := "idle"
	switch c.sess.Status() { // the connection's own goroutine: safe
	case sql.TxActive:
		state = "idle in transaction"
	case sql.TxFailed:
		state = "idle in transaction (aborted)"
	}
	c.statMu.Lock()
	c.stat.State = state
	c.statMu.Unlock()
}

// statSnapshot reads the connection's row for the provider.
func (c *conn) statSnapshot() sql.Activity {
	c.statMu.Lock()
	defer c.statMu.Unlock()
	return c.stat
}

// logQuery reports one executed statement to the server's QueryLog
// hook, if configured. Execution only: Parse-time failures of the
// extended protocol never reach an Execute and are not logged.
func (c *conn) logQuery(query string, start time.Time, err error) {
	if f := c.srv.QueryLog; f != nil {
		f(query, time.Since(start), err)
	}
}

// closeTarget handles Close for a statement or portal; closing an
// unknown name succeeds, per the protocol.
func (c *conn) closeTarget(r *rbuf) {
	kind := r.byte()
	name := r.cstr()
	if r.bad {
		c.protoError("bad Close message")
		return
	}
	switch kind {
	case 'S':
		delete(c.stmts, name)
	case 'P':
		c.dropPortal(name)
	default:
		c.protoError("bad Close kind")
		return
	}
	c.send(msgCloseComplete, nil)
}

// --- backend message helpers ---

// send frames and buffers one backend message.
// writeBufSize is the connection's output buffer. 64 KiB rather than
// bufio's 4 KiB default: a result streams in a sixteenth of the write
// calls, about 5% of a large scan's wire time (deep-look D-41). The
// stall deadline (stallWriter) still covers each flush.
const writeBufSize = 64 << 10

// startupBufSize is the output buffer during the startup handshake,
// whose replies (an 'S'/'N' byte, SCRAM challenges, ParameterStatus
// messages, a FATAL) total well under a kilobyte. A connection gets its
// writeBufSize buffer only once authenticated (NP-48), so a flood of
// connections that never authenticate, or that MaxConns refuses, does
// not cost 64 KiB each.
const startupBufSize = 4 << 10

// maxRetainedRowBuf caps the DataRow buffer a connection keeps between
// results: one huge row (a multi-megabyte bytea) should not pin its
// buffer for the life of the connection.
const maxRetainedRowBuf = 64 << 10

// maxRetainedSendBuf caps the framing buffer a connection keeps: one
// huge notice or RowDescription should not pin its buffer for the life
// of the connection.
const maxRetainedSendBuf = 16 << 10

// send frames and buffers one backend message whose body was built
// elsewhere.
//
// Messages are framed in c.sendBuf and handed to the bufio.Writer in
// one Write (NP-48). The type byte, a 4-byte length array and the body
// used to go as three writes, and the length array escaped to the heap
// on every message: bufio.Writer.Write may hand its argument straight
// to the underlying io.Writer, an interface call escape analysis cannot
// see through.
func (c *conn) send(typ byte, body wbuf) {
	b := c.msgBegin(typ)
	b = append(b, body...)
	c.msgEnd(b)
}

// msgBegin starts a backend message in the connection's reused buffer:
// the type byte and a length placeholder. Append the body to the result
// and pass it to msgEnd. Only one message is under construction at a
// time: nothing between a msgBegin and its msgEnd may send another.
func (c *conn) msgBegin(typ byte) wbuf {
	return append(c.sendBuf[:0], typ, 0, 0, 0, 0)
}

// msgEnd patches the message's length (self-inclusive, so the type
// byte is the only byte not counted), buffers it, and keeps the buffer
// for the next message unless it grew past maxRetainedSendBuf.
func (c *conn) msgEnd(b wbuf) {
	binary.BigEndian.PutUint32(b[1:], uint32(len(b)-1))
	c.w.Write(b)
	if cap(b) <= maxRetainedSendBuf {
		c.sendBuf = b[:0]
	}
}

// ready sends ReadyForQuery with the session's transaction status —
// 'I' idle, 'T' in a transaction block, 'E' in a failed one — and
// flushes.
//
// Outside a transaction block every portal is closed first (NP-30).
// Portals belong to the transaction that created them in Postgres and
// are destroyed when it ends, whether that is a COMMIT, a ROLLBACK, or
// the implicit transaction a Sync ends. Kept past that point, a
// suspended portal's materialized rows and every portal's bound
// arguments stayed pinned until the client happened to Close the
// portal, often never, since drivers rely on the transaction end.
func (c *conn) ready() {
	status := c.sess.Status()
	if status == sql.TxIdle && len(c.portals) > 0 {
		c.dropPortals()
	}
	b := c.msgBegin(msgReadyForQuery)
	b.byte(byte(status))
	c.msgEnd(b)
	c.w.Flush()
}

// sendError sends an ErrorResponse and enters the discard-until-Sync
// state.
// sendError reports err to the client. Any error inside a transaction
// block fails the block, whichever protocol step raised it: errors from
// Execute already fail it in the session, but a Parse, Bind or Describe
// error never reaches the session, and used to leave the block healthy
// — so a typo inside BEGIN ... COMMIT still committed (deep-look D-07).
func (c *conn) sendError(err error, query string, base int) {
	if c.sess != nil {
		c.sess.Fail()
	}
	// An Execute that fails before answering its portal's owed Describe
	// (N-120) answers it first, with the statement's description, so the
	// error follows a RowDescription as it does in Postgres and did here
	// before descriptions were deferred. Nothing is sent after an error,
	// so the description cannot be followed by rows it does not fit.
	if c.owedDesc != nil {
		c.payOwedFallback()
	}
	c.send(msgErrorResponse, errorBody(err, query, base))
	c.inErr = true
}

// sendNotice sends a statement's notice (a redundant BEGIN, a stray
// COMMIT, an IF [NOT] EXISTS skip, VACUUM's report) as NoticeResponses,
// one per line. A statement can raise several: VACUUM joins a skip
// warning per non-table with "\n", then its VERBOSE report. Postgres
// sends each as its own message, and they can differ in severity, so
// each line is classified on its own.
func (c *conn) sendNotice(msg string) {
	for line := range strings.SplitSeq(msg, "\n") {
		c.send(msgNoticeResponse, noticeBody(line))
	}
}

func (c *conn) protoError(msg string) {
	c.sendError(serr.New(msg), "", 0)
}

func (c *conn) sendRowDescription(cols []string, types []bytdb.ColType, formats []int) {
	b := c.msgBegin(msgRowDescription)
	b.int16(len(cols))
	for i, name := range cols {
		b.cstr(name)
		b.int32(0) // originating table OID: none
		b.int16(0) // originating column: none
		b.int32(int(oidForType(types[i])))
		b.int16(typeSize(types[i]))
		b.int32(-1) // type modifier
		b.int16(formatFor(formats, i))
	}
	c.msgEnd(b)
}

// sendDataRows sends one DataRow per result row; false on an encoding
// failure (already reported) or a failed socket write (the connection
// is ending, so nothing is reported). types are the declared column types —
// the date/time and uuid types share runtime representations with the
// integer and byte kinds, so encoding must be driven by declaration,
// not representation.
func (c *conn) sendDataRows(rows [][]any, formats []int, types []bytdb.ColType, cols []string) bool {
	// The session's IntervalStyle (N-069) shapes text-format interval
	// cells; binary ones are interval_send's bytes whatever the style.
	// Read once per result, not per cell.
	ivStyle := c.sess.IntervalStyle()
	for _, row := range rows {
		err := c.sendDataRow(row, formats, types, cols, ivStyle)
		if err == nil {
			continue
		}
		if !errors.Is(err, errClientGone) {
			c.sendError(err, "", 0)
			return false
		}
		// The socket is gone: a write deadline expired or the peer
		// reset. bufio's error is sticky, so every remaining row would
		// be encoded only to be discarded, millions of them for a large
		// scan (NP-30). Stop now. The open block, implicit or explicit,
		// fails as well, so the session's end rolls it back rather than
		// committing work whose result the client never saw (Postgres
		// aborts it once it notices the client is gone). run's wErr
		// check then ends the connection.
		if c.sess != nil {
			c.sess.Fail()
		}
		return false
	}
	return true
}

// errClientGone is sendDataRow's report that the socket write failed:
// the client is gone, and nothing more can reach it.
var errClientGone = errors.New("client connection lost while sending rows")

// sendDataRow encodes one DataRow and buffers it. An encoding failure
// comes back wrapped with its column's name; a failed socket write as
// errClientGone.
//
// One buffer, reused for every row of the connection's life: the
// message header and each value's length are reserved, the values
// appended in place, and the lengths patched in afterwards. Each row
// used to allocate a message body plus a slice per value (deep-look
// D-41: 172 -> 18 ns per row in binary).
func (c *conn) sendDataRow(row []any, formats []int, types []bytdb.ColType, cols []string, ivStyle interval.Style) error {
	buf := append(c.rowBuf[:0], msgDataRow, 0, 0, 0, 0) // length patched below
	defer func() {
		if cap(buf) <= maxRetainedRowBuf {
			c.rowBuf = buf[:0]
		}
	}()
	buf = binary.BigEndian.AppendUint16(buf, uint16(len(row)))
	for i, v := range row {
		if v == nil {
			buf = binary.BigEndian.AppendUint32(buf, math.MaxUint32) // -1: NULL
			continue
		}
		var t bytdb.ColType
		if i < len(types) {
			t = types[i]
		}
		at := len(buf)
		buf = append(buf, 0, 0, 0, 0)
		var err error
		format := formatFor(formats, i)
		if iv, ok := v.(bytdb.Interval); ok && t == bytdb.TInterval &&
			format == fmtText && ivStyle != interval.StylePostgres {
			buf = iv.AppendStyle(buf, ivStyle)
			binary.BigEndian.PutUint32(buf[at:], uint32(len(buf)-at-4))
			continue
		}
		if buf, err = appendValue(buf, v, format, t); err != nil {
			col := fmt.Sprint(i + 1)
			if i < len(cols) {
				col = cols[i]
			}
			return serr.Wrap(err, "column", col)
		}
		binary.BigEndian.PutUint32(buf[at:], uint32(len(buf)-at-4))
	}
	binary.BigEndian.PutUint32(buf[1:], uint32(len(buf)-1))
	if _, err := c.w.Write(buf); err != nil {
		return errClientGone
	}
	return nil
}

// wireStream is the state of one streamed result (NP-49): the
// connection's sql.RowSink calls back into it as the SELECT produces
// rows, and each row is encoded straight into the 64 KiB output buffer,
// which flushes to the socket as it fills. So the scan and the network
// overlap, and the server holds one row of the result, not all of it.
//
//	ExecStmtStream ─► Header ─► RowDescription (simple protocol)
//	                         └► result-shape check (extended: the client
//	                            decodes by what Describe told it)
//	               ─► Row ───► DataRow ─► c.w ─► socket as the buffer fills
//
// The sink and its two callbacks are built once per connection (method
// values bound when the session opens), and the per-statement state is
// reset in place, so streaming costs a statement no allocation.
type wireStream struct {
	formats  []int           // result format codes (Bind's), nil for text
	describe bool            // send RowDescription (simple protocol); see pendingDesc
	want     []bytdb.ColType // extended: the types Describe announced; nil: no check
	cols     []string
	types    []bytdb.ColType
	ivStyle  interval.Style
	// started: Header ran, so the result went out as a stream. n counts
	// rows delivered.
	started bool
	n       int
	// pendingDesc: the RowDescription is owed, and goes out with the
	// first row or with CommandComplete, whichever comes first (see
	// streamHeader).
	pendingDesc bool
}

// streamHeader is the sink's Header.
func (c *conn) streamHeader(cols []string, types []bytdb.ColType) error {
	st := &c.strm
	st.started, st.cols, st.types = true, cols, types
	// Only a query streams, so a result without columns is SELECT FROM
	// t: it is described with zero fields and each of its rows goes out
	// as an empty DataRow, as Postgres sends them (N-150). It used to go
	// out as a bare CommandComplete, which a client reads as no rows.
	//
	// A DDL can still commit between revalidate and the statement's own
	// snapshot. The rows would then carry a shape the client was never
	// described: refused before the first row (see execute).
	if st.want != nil && !sameResultOIDs(st.want, types) {
		return serr.New(errResultTypeChanged)
	}
	// An Execute that answers its portal's owed Describe (N-120, see
	// conn.owedDesc) describes the shape it produces, now rather than
	// with the first row. In the extended protocol the description
	// always precedes Execute's output (it is Describe's reply), and an
	// error before the first row follows it there too.
	if c.owedDesc != nil {
		return c.payOwedShape(cols, types)
	}
	// The RowDescription waits for the first row (or the end of an empty
	// result) instead of going out now. A statement that fails before
	// producing a row (select 1 / 0, a cast that fails on the first row)
	// then answers with the ErrorResponse alone, as the materialized path
	// always did and as Postgres does for errors it raises while
	// planning. Once a row exists, the description precedes it.
	st.pendingDesc = st.describe
	return nil
}

// streamRow is the sink's Row.
func (c *conn) streamRow(row []any) error {
	st := &c.strm
	st.n++
	if st.pendingDesc {
		st.pendingDesc = false
		c.sendRowDescription(st.cols, st.types, st.formats)
	}
	err := c.sendDataRow(row, st.formats, st.types, st.cols, st.ivStyle)
	if errors.Is(err, errClientGone) && c.sess != nil {
		// As in sendDataRows: the statement fails with this error, and
		// the block it ran in must not commit.
		c.sess.Fail()
	}
	return err
}

// execStreamed runs a statement with the connection's row sink: a plain
// SELECT streams through streamHeader/streamRow, anything else returns
// its materialized Result (c.strm.started tells which). describe sends
// RowDescription (with the first row, or at the end); want, when non-nil, is the
// result shape the client was told to decode.
func (c *conn) execStreamed(ctx context.Context, st *sql.Stmt, args []any, formats []int,
	describe bool, want []bytdb.ColType) (*sql.Result, error) {
	if c.sink == nil {
		c.sink = &sql.RowSink{Header: c.streamHeader, Row: c.streamRow}
	}
	c.strm = wireStream{formats: formats, describe: describe, want: want,
		ivStyle: c.sess.IntervalStyle()}
	return c.sess.ExecStmtStream(ctx, st, c.sink, args...)
}

// sendStreamedComplete ends a streamed result: the statement's tag with
// the count of rows streamed.
func (c *conn) sendStreamedComplete(cmd string, res *sql.Result) {
	if c.strm.pendingDesc { // an empty result: still described
		c.strm.pendingDesc = false
		c.sendRowDescription(c.strm.cols, c.strm.types, c.strm.formats)
	}
	c.sendCommandCompleteN(cmd, res, c.strm.n)
}

// sendCommandComplete renders the command tag: rows returned for
// SELECT, rows affected for INSERT/UPDATE/DELETE, the bare command
// for DDL and transaction control. A result may override its
// statement's tag (COMMIT of a failed transaction reports ROLLBACK).
func (c *conn) sendCommandComplete(cmd string, res *sql.Result) {
	c.sendCommandCompleteN(cmd, res, len(res.Rows))
}

// sendCommandCompleteN is sendCommandComplete with the SELECT row count
// given: a streamed result's rows were sent, not kept (NP-49).
func (c *conn) sendCommandCompleteN(cmd string, res *sql.Result, selected int) {
	if res.Tag != "" {
		cmd = res.Tag
	}
	// The tag is appended in place: fmt.Sprintf cost an allocation or
	// two per statement (NP-48).
	b := c.msgBegin(msgCommandComplete)
	switch cmd {
	case "SELECT":
		b = append(b, "SELECT "...)
		b = strconv.AppendInt(b, int64(selected), 10)
	case "INSERT":
		b = append(b, "INSERT 0 "...)
		b = strconv.AppendInt(b, int64(res.RowsAffected), 10)
	case "UPDATE", "DELETE":
		b = append(append(b, cmd...), ' ')
		b = strconv.AppendInt(b, int64(res.RowsAffected), 10)
	default:
		b = append(b, cmd...)
	}
	b.byte(0)
	c.msgEnd(b)
}

// wErr reports the buffered writer's sticky error, so I/O failures
// surface once per message batch instead of on every write.
func (c *conn) wErr() error {
	_, err := c.w.Write(nil)
	return err
}
