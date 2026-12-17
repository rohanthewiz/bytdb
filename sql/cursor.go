package sql

// cursor.go: a SELECT whose rows are produced as they are fetched
// (N-149), for a wire portal that pages through its result with
// Execute row limits (JDBC's fetch size, psycopg's named cursors,
// asyncpg's cursors).
//
// A row-limited Execute used to run the query to completion, keep every
// row and hand them out a page at a time. That held the whole result in
// memory for the portal's life, and an error part-way through came
// before any row, where Postgres delivers the rows before it first:
//
//	Execute(max 2) on select id, 100 / a from t where id >= 147  (a = 0 at 150)
//	Postgres: DataRow 147, DataRow 148, PortalSuspended | DataRow 149, ErrorResponse
//	before:   ErrorResponse
//
// A cursor runs the query the way a streamed SELECT runs (NP-49, the
// RowSink path), but as a coroutine (iter.Pull2): each Fetch resumes the
// scan for as many rows as it asks for, and the scan stays suspended in
// between, on the connection's goroutine's own schedule. Nothing runs
// concurrently with the session; the handoff orders every access.
//
//	Fetch(2) ──► resume ─► scan ─► Row(147) ─► yield ─► caller encodes ─► resume ...
//	         ◄── 2 rows: stop pulling; the scan waits inside Row(148)'s yield
//	Fetch(2) ──► resume ─► Row(149) ─► ... ─► 100/0 fails ─► error after 149
//
// What the suspended scan reads. Paging clients open their cursor inside
// a transaction block (JDBC uses a fetch size only with autocommit off,
// and psycopg and asyncpg cursors need a transaction), where a SELECT
// reads through the block's own write transaction. The block's next
// statements write through that transaction between the fetches, so
// the scan cannot walk it: its B-tree would change under the paused
// iterator. Postgres gives a cursor the snapshot it opened with,
// including the transaction's writes before it and none of its later
// ones. A cursor gets exactly that: a read view of the block's
// transaction (bytdb.Txn.ReadView) taken when it opens. In autocommit it
// reads a snapshot of its own. Either way the view is released when the
// cursor closes, and it stays valid if the block ends first (a portal
// lives until the protocol's Sync clears it).
//
// Only the shape that streams is a cursor (DB.streamable): one plain
// top-level SELECT without views, CTEs, UNION, aggregates, windows,
// DISTINCT, nextval/setval or FOR UPDATE. Those must see all their
// input before their first row, or write; OpenCursor declines them and
// the caller materializes as before. A streamable SELECT whose ORDER BY
// needs a sort still materializes inside execSelectMode; the cursor then
// hands out the materialized rows, so the caller sees one interface.

import (
	"context"
	"errors"
	"iter"
	"sync/atomic"
	"time"

	"github.com/rohanthewiz/bytdb"
	"github.com/rohanthewiz/serr"
)

// errCursorClosed is how a cursor's own Row callback ends a scan the
// cursor no longer wants (Close before the end): the statement fails
// with it, inside the coroutine, and nobody sees the error.
var errCursorClosed = errors.New("cursor closed")

// Cursor is a SELECT run lazily, its rows produced as Fetch asks for
// them. Not safe for concurrent use; one goroutine (a connection's)
// drives it, like the Session it came from. Close it when done; every
// path that drops one must, or its view and coroutine stay pinned.
type Cursor struct {
	s *Session
	// blockTx is the session block the cursor opened in, nil in
	// autocommit. An error fails that block, if it is still open.
	blockTx *bytdb.Txn
	// view is what the query reads: a read view of blockTx, or a
	// snapshot of its own in autocommit. Released by Close.
	view *bytdb.Txn

	ctx  *cursorCtx
	next func() ([]any, error, bool)
	stop func()

	header func(cols []string, types []bytdb.ColType) error
	cols   []string
	types  []bytdb.ColType
	res    *Result // the statement's Result once the query has returned
	done   bool
}

// OpenCursor prepares stmt to run as a cursor, when it is a SELECT of the
// shape that streams (see the file comment). It returns nil, nil for any
// other statement: the caller then runs it as before (ExecStmtCtx). The
// query does not start until the first Fetch.
//
// header, if non-nil, is called once with the result's columns and
// types before the first row is delivered. A non-nil error from it
// fails the query before any row (the wire server checks the result
// shape against what Describe announced).
func (s *Session) OpenCursor(stmt *Stmt, header func(cols []string, types []bytdb.ColType) error, args ...any) (*Cursor, error) {
	sel, ok := stmt.st.(*Select)
	if !ok || sel.ForUpdate {
		// FOR UPDATE marks the block's reads (see dispatch), through
		// the block's own transaction; a view would not.
		return nil, nil
	}
	if s.aborted {
		return nil, serr.New("current transaction is aborted, " +
			"commands ignored until end of transaction block")
	}
	base := s.db
	if s.tx != nil {
		base = s.sdb
	}
	if !base.streamable(sel) {
		return nil, nil
	}
	var view *bytdb.Txn
	var err error
	if s.tx != nil {
		// The block is about to read data, which closes the SET
		// TRANSACTION window, as for any statement in it.
		s.txStmts = true
		view, err = s.tx.ReadView()
	} else {
		view, err = s.db.e.Begin(false)
	}
	if err != nil {
		return nil, err
	}
	c := &Cursor{s: s, blockTx: s.tx, view: view, header: header, ctx: newCursorCtx()}
	dw := *base
	dw.rtx = view
	dw.ctx = c.ctx
	c.next, c.stop = iter.Pull2(c.produce(&dw, stmt.st, args))
	return c, nil
}

// produce is the coroutine's body: the statement run with a sink whose
// Row hands each row to the puller and waits there to be resumed.
func (c *Cursor) produce(dw *DB, st Statement, args []any) iter.Seq2[[]any, error] {
	return func(yield func([]any, error) bool) {
		stopped := false
		sink := &RowSink{
			Header: func(cols []string, types []bytdb.ColType) error {
				return c.describe(cols, types)
			},
			Row: func(row []any) error {
				// The row is lent; the puller encodes it before it
				// resumes the scan, which is "during the call".
				if !yield(row, nil) {
					stopped = true
					return errCursorClosed
				}
				return nil
			},
		}
		dw.sink = sink
		res, err := dw.run(st, args)
		if stopped {
			return // Close unwound the scan; yield must not run again
		}
		if err != nil {
			yield(nil, err)
			return
		}
		c.res = res
		if sink.started {
			return
		}
		// The statement materialized after all (an ORDER BY needing a
		// sort): deliver its rows from memory, described the same way.
		if err := c.describe(res.Cols, res.Types); err != nil {
			yield(nil, err)
			return
		}
		for _, row := range res.Rows {
			if !yield(row, nil) {
				return
			}
		}
	}
}

// describe records the result's shape and runs the caller's check.
func (c *Cursor) describe(cols []string, types []bytdb.ColType) error {
	c.cols, c.types = cols, types
	if c.header != nil {
		return c.header(cols, types)
	}
	return nil
}

// Fetch delivers up to n rows (every remaining one when n <= 0) to row,
// in result order. The row slice is lent: valid only during the call,
// though its values are the row's own. ctx bounds this fetch: a
// cancellation or the session's statement_timeout, which applies to
// each fetch as Postgres applies it to each Execute, stops the scan
// with ctx's error.
//
// It returns how many rows it delivered and whether the result ended.
// The result has not ended when exactly n rows were delivered, even if
// none follows: like Postgres, the cursor cannot know that until it
// tries to read one. An error (the query's, or row's) comes after the
// rows already delivered, ends the cursor, and fails the session block
// the cursor opened in, if that is still the open one. A finished cursor
// fetches nothing and reports the end.
func (c *Cursor) Fetch(ctx context.Context, n int, row func([]any) error) (int, bool, error) {
	if c.done {
		return 0, true, nil
	}
	if c.s.timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, c.s.timeout)
		defer cancel()
	}
	c.ctx.set(ctx)
	defer c.ctx.set(context.Background()) // suspended: nothing to cancel
	sent := 0
	for n <= 0 || sent < n {
		r, err, ok := c.next()
		if !ok {
			c.Close()
			return sent, true, nil
		}
		if err == nil {
			err = row(r)
		}
		if err != nil {
			c.Close()
			if c.blockTx != nil && c.s.tx == c.blockTx {
				c.s.aborted = true
			}
			return sent, true, err
		}
		sent++
	}
	return sent, false, nil
}

// Cols and Types are the result's shape, known once the first Fetch has
// run the query to its first row (or its end). nil before.
func (c *Cursor) Cols() []string         { return c.cols }
func (c *Cursor) Types() []bytdb.ColType { return c.types }

// Result is the statement's Result, without Rows, once the query has
// run to its end (nil before): its Tag and Notice, if any.
func (c *Cursor) Result() *Result { return c.res }

// Close ends the cursor: the suspended scan is unwound (its Row returns
// errCursorClosed, so the statement ends inside the coroutine) and the
// view released. Safe to call more than once, and on a cursor that
// never fetched.
func (c *Cursor) Close() {
	if c.done {
		return
	}
	c.done = true
	c.stop()
	c.view.Rollback() //nolint:errcheck // releasing a read view or snapshot cannot fail
}

// cursorCtx is the context a cursor's query runs under. The query
// starts in one Fetch and goes on in later ones, each with a context of
// its own (a wire Execute's cancellation scope), so the query's context
// delegates to whichever Fetch is resuming it, and to an uncancellable
// one while suspended, when nothing runs. The query polls Err (and an
// advisory-lock wait selects on Done) as it goes; nothing in it derives
// a context that would capture one Fetch's for good.
//
// The pointer is atomic, though the coroutine handoff already orders
// every access, so a goroutine a future query shape might start reads
// it safely.
type cursorCtx struct {
	cur atomic.Pointer[context.Context]
}

func newCursorCtx() *cursorCtx {
	c := &cursorCtx{}
	c.set(context.Background())
	return c
}

func (c *cursorCtx) set(ctx context.Context) { c.cur.Store(&ctx) }
func (c *cursorCtx) get() context.Context    { return *c.cur.Load() }

func (c *cursorCtx) Deadline() (time.Time, bool) { return c.get().Deadline() }
func (c *cursorCtx) Done() <-chan struct{}       { return c.get().Done() }
func (c *cursorCtx) Err() error                  { return c.get().Err() }
func (c *cursorCtx) Value(key any) any           { return c.get().Value(key) }
