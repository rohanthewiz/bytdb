package sql

// stream.go: streamed SELECT results (NP-49). A wire server that would
// otherwise receive a SELECT's whole result as [][]any, and only then
// encode its first DataRow, can instead take each output row as the
// scan produces it:
//
//	materialized:  scan ─► collect [][]any (all rows) ─► Result ─► encode ─► socket
//	streamed:      scan ─► project one row ─► sink.Row ─► encode ─► socket
//	                                     (row slice reused; nothing kept)
//
// Over a 100k-row table the materialized path held ~38 MB of rows
// before the first byte left, and the scan and the socket took turns
// instead of overlapping. Streaming holds one row.
//
// Only the plain shape streams: one top-level SELECT whose rows come out
// of the join in result order and are never revisited. Everything that
// must see every row before emitting one, or that runs in a writable
// transaction, materializes exactly as before and the sink is never
// called: ORDER BY that the scan cannot satisfy, aggregates, windows,
// DISTINCT, UNION/INTERSECT/EXCEPT, CTEs and derived tables, views,
// set-returning select lists, and nextval/setval (whose write
// transaction must not wait on a client while it holds the writer
// lock). The caller tells the two outcomes apart by whether Header ran.
//
// What changes for a streamed statement, deliberately:
//   - Rows are not a materialization, so the result row cap
//     (MaxResultRows) and the memory-ceiling polls that police
//     materializations do not charge them. The cap exists to stop a
//     row set from exhausting memory (see DefaultMaxResultRows); a
//     stream holds none. statement_timeout and cancellation still stop
//     a runaway scan.
//   - An error part-way (a division by zero in row 500, a dead socket)
//     arrives after the rows already delivered, as Postgres delivers it.
//   - The read snapshot stays open while rows are written to the
//     client. Snapshots never block writers or compaction (btypedb's
//     copy-on-write), and the wire server's write timeout bounds a
//     client that stops reading.

import (
	"context"

	"github.com/rohanthewiz/bytdb"
)

// RowSink receives a streamed SELECT's result.
type RowSink struct {
	// Header is called once, before any row, with the result's column
	// names and types (what Result.Cols and Result.Types would hold).
	// A non-nil error aborts the statement with that error.
	Header func(cols []string, types []bytdb.ColType) error
	// Row is called for each output row, in result order. The slice is
	// lent: it is valid only during the call, but the values in it are
	// the row's own and may be kept. A non-nil error aborts the
	// statement with that error.
	Row func(row []any) error

	// started is set once Header has been called: from then on the
	// statement's output belongs to the sink, and an optimistic-conflict
	// retry, which would deliver the rows a second time, is refused.
	started bool
}

// streaming reports whether a sink has taken over the statement's
// output. A nil sink has not.
func (k *RowSink) streaming() bool { return k != nil && k.started }

// header records that streaming began and calls Header.
func (k *RowSink) header(cols []string, types []bytdb.ColType) error {
	k.started = true
	if k.Header == nil {
		return nil
	}
	return k.Header(cols, types)
}

// ExecStmtStream is ExecStmtCtx with a row sink: a plain SELECT (see
// above) delivers its rows to sink as they are produced and returns a
// Result with Cols and Types but no Rows; any other statement returns
// its Result exactly as ExecStmtCtx would, with sink untouched. sink's
// Header having run is how the caller tells the two apart.
//
// A sink may be reused from statement to statement (not concurrently):
// each call starts it afresh. A wire connection keeps one, so a point
// read pays nothing per statement for its callbacks.
func (s *Session) ExecStmtStream(ctx context.Context, stmt *Stmt, sink *RowSink, args ...any) (*Result, error) {
	if sink != nil {
		sink.started = false
	}
	return s.runCtxSink(ctx, stmt.st, args, sink)
}

// streamable reports whether s may stream its rows to a sink: a single
// top-level SELECT whose execution is execSelectMode's plain path (no
// DISTINCT, aggregate or window, which gather every row first), that
// reads no view or CTE and has no UNION (each materializes its inputs
// and needs every arm's types before the first row), and that writes no
// sequence (a writable transaction must not wait on the client).
// execSelectMode still materializes when an ORDER BY needs a sort or the
// select list returns sets; the sink then simply never hears of it.
func (d *DB) streamable(s *Select) bool {
	return len(s.With) == 0 && len(s.Union) == 0 && !s.Distinct &&
		!s.isAggregate() && !hasWindow(s) && !selectWritesSequences(s) && !d.usesViews(s)
}
