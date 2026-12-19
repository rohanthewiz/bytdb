package bytdb

import (
	"context"
	"iter"
	"slices"

	"github.com/rohanthewiz/btypedb"
	"github.com/rohanthewiz/bytdb/tuple"
	"github.com/rohanthewiz/serr"
)

// Txn is an engine transaction: one kv snapshot serving data and
// catalog alike. Descriptors resolve lazily from the snapshot itself,
// so the schema a transaction sees is exactly the schema of the data
// it sees — there is no second snapshot to tear. A writable
// transaction sees its own changes and commits them atomically.
//
// Isolation depends on the engine's write mode. Default: writable
// transactions run one at a time, so isolation is serializable. With
// WithConcurrentWrites they overlap under snapshot isolation, and
// Commit can fail with btypedb.ErrTxConflict — a retryable error
// meaning another transaction touching the same keys committed first;
// re-run the transaction from the top. A transaction can individually
// opt up to SERIALIZABLE (WriteTxnSerializable, BeginSerializable):
// its reads are then validated at commit too, closing the write-skew
// and phantom anomalies snapshot isolation admits, at the cost of more
// conflicts. Reads and scans are lock-free over the snapshot in every
// mode.
//
// DDL (CreateTable, CreateIndex, ...) cannot run inside a transaction
// — a schema change is its own transaction.
type Txn struct {
	tx *btypedb.Tx[string, []byte]
	e  *Engine
	// releaseW marks a writable transaction from Begin, so Commit and
	// Rollback clear the engine's reentrancy marker (writerGID).
	releaseW bool
	// holdsSlot marks a writable transaction from Begin that holds the
	// engine's write slot (single-writer mode); Commit and Rollback give
	// it back once the kv transaction has released its lock. One-shot,
	// like releaseW.
	holdsSlot bool
	// descs memoizes descriptor resolutions for the transaction's
	// lifetime (including nil for absent tables — the snapshot cannot
	// change underneath, so a miss is a miss for good).
	//
	// The first resolution goes in a single slot (oneName, oneDesc)
	// instead, and the map is made only for a second table (NP-47).
	// Most transactions are one statement over one table — every
	// autocommit point read is — and the map cost them two allocations
	// (the map and its first group) for one entry.
	descs   map[string]*TableDesc
	oneName string
	oneDesc *TableDesc
	oneSet  bool
	// fkRefs memoizes referencingFKs per referenced table, for the same
	// reason: the catalog a transaction sees cannot change under it
	// (DDL commits as its own transaction), and the scan walks every
	// descriptor — 174 µs and 5,027 allocations at 500 tables, once per
	// UPDATE or DELETE statement (deep-look D-45).
	fkRefs map[string][]FKRef
	// dirtySeqPrefixes are counter-key prefixes this transaction
	// deletes transactionally (today: Truncate's RESTART IDENTITY
	// range). In concurrent-writes mode the engine's in-memory
	// allocators must drop their caches when — and only when — those
	// deletes commit, so the prefixes are collected here and flushed by
	// the commit paths. Invalidation is always safe (a re-anchor just
	// re-reads stored state), so a savepoint rollback that undoes the
	// truncate needs no compensating bookkeeping.
	dirtySeqPrefixes []string
	// writes counts the row inserts and updates staged so far, for the
	// engine's transaction write cap (see SetMaxTxnWrites). A plain
	// int64 is enough: a Txn is single-goroutine, like the kv Tx under
	// it.
	writes int64
	// done is set once the transaction has committed or rolled back
	// (by Commit/Rollback, or when WriteTxn/ReadTxn's closure returns).
	// Every method then returns ErrTxClosed. Without it, reads through a
	// finished transaction looked like misses — btypedb's Get on a done
	// transaction reports "absent" — so Get, Scan, Update and Delete
	// said "no such row" with a nil error for rows that exist
	// (deep-look D-19).
	done bool
	// saveWrites mirrors the kv layer's savepoint stack, pairing each
	// outstanding savepoint with the write count at its mark. RollbackTo
	// restores the count with the state, so writes a rollback discards
	// stop counting against the cap. The kv Savepoint is an alias for
	// btypedb's type, so the count cannot ride on it as a field.
	//
	//	writes:  0 ── 40 ──[SAVEPOINT a]── 90 ──[SAVEPOINT b]── 120
	//	stack:            {a, 40}                 {b, 90}
	//	ROLLBACK TO a  →  writes = 40, stack = [{a, 40}]
	//	RELEASE a      →  writes kept, stack = []
	saveWrites []savepointMark
	// ids caches the identity counters this transaction draws from in
	// serialized mode, written back at commit and at savepoints instead
	// of once per row (deep-look D-45; see idCounters for the rules
	// every counter access in a Txn follows). Unused, and empty, under
	// concurrent writes.
	ids idCounters
	// seqTo is set on a read view (ReadView) of a writable transaction:
	// the transaction the view was taken from, where the view's
	// sequence writes go (see ReadView). nil on every other Txn.
	seqTo *Txn
}

// savepointMark is one saveWrites entry.
type savepointMark struct {
	sp     *Savepoint
	writes int64
}

// CheckWrites returns an ErrTxnTooLarge error when staging n more row
// writes would take the transaction past the engine's write cap, and
// nil otherwise (including when the cap is disabled). Insert and
// Update charge themselves; this is for a caller that knows a batch's
// size before writing any of it, such as the SQL layer's UPDATE, which
// materializes the rows it will change first. Refusing there fails the
// statement before it has staged anything.
func (t *Txn) CheckWrites(n int64) error {
	limit := t.e.maxTxnWrites.Load()
	if limit <= 0 || t.writes+n <= limit {
		return nil
	}
	return txnTooLargeErr(limit)
}

// Writes reports how many row inserts and updates the transaction has
// staged (net of savepoint rollbacks) toward the write cap.
func (t *Txn) Writes() int64 { return t.writes }

// flushSeqInvalidations discards allocators for every counter range
// the just-committed transaction deleted. Called only after a
// successful commit — invalidating for a rolled-back delete would be
// harmless but pointless.
func (t *Txn) flushSeqInvalidations() {
	for _, p := range t.dirtySeqPrefixes {
		t.e.invalidateCounterPrefix(p)
	}
	t.dirtySeqPrefixes = nil
}

// WriteTxn runs fn in a writable transaction: committed if fn returns
// nil, rolled back on error or panic. Do not call the Engine's one-shot
// write methods (Insert, Update, Delete, DDL) inside fn — they would
// block behind this transaction; the engine detects that and returns
// an error instead of deadlocking. Use the Txn methods.
//
// A commit error does not guarantee the writes were discarded: the kv
// store makes a commit visible to new snapshots before its WAL append
// and fsync, so a failure there can leave the writes readable until
// the process restarts (replay then drops them). Treat a commit error
// as "durability unknown," not "definitely not applied."
func (e *Engine) WriteTxn(fn func(tx *Txn) error) error {
	return e.writeTxn(context.Background(), false, fn)
}

// WriteTxnCtx is WriteTxn whose wait for the writer lock ends when ctx
// does: in the default single-writer mode a write queued behind an open
// transaction can be canceled or time out, and then never runs. Once
// fn has started, ctx is fn's to honor.
func (e *Engine) WriteTxnCtx(ctx context.Context, fn func(tx *Txn) error) error {
	return e.writeTxn(ctx, false, fn)
}

// WriteTxnSerializable is WriteTxn at SERIALIZABLE isolation. Only
// meaningful with WithConcurrentWrites, where WriteTxn runs at
// snapshot isolation: here the transaction's reads — point gets, FK
// and uniqueness probes, scan ranges — are validated at commit
// alongside its writes, so it commits only if it could have run alone
// (write skew and phantoms conflict instead of committing). The cost
// is a higher conflict rate, particularly for scan-heavy writers, so
// it is opt-in per transaction, as in Postgres. The guarantee spans
// the transactions that ask for it: a snapshot-isolation transaction
// racing a serializable one can still write-skew (also as in
// Postgres). Conflicts surface as btypedb.ErrTxConflict; re-run the
// transaction from the top.
//
// Two engine-level reads stay outside the read set by design:
// sequence/identity draws are non-transactional under concurrent
// writes (see WithConcurrentWrites), and catalog reads need no
// per-transaction validation because every DDL commit conflicts every
// overlapping transaction wholesale.
//
// Without WithConcurrentWrites this is exactly WriteTxn — writers
// fully serialize anyway.
func (e *Engine) WriteTxnSerializable(fn func(tx *Txn) error) error {
	return e.writeTxn(context.Background(), true, fn)
}

// WriteTxnSerializableCtx is WriteTxnSerializable with WriteTxnCtx's
// interruptible wait.
func (e *Engine) WriteTxnSerializableCtx(ctx context.Context, fn func(tx *Txn) error) error {
	return e.writeTxn(ctx, true, fn)
}

func (e *Engine) writeTxn(ctx context.Context, serializable bool, fn func(tx *Txn) error) error {
	if err := e.checkReentrantWrite("write transaction"); err != nil {
		return err
	}
	if err := e.acquireWrite(ctx); err != nil {
		return err
	}
	defer e.releaseWrite()
	// txn escapes the closure so the commit outcome can flush its
	// pending sequence invalidations (see Txn.dirtySeqPrefixes).
	var txn *Txn
	err := e.kv.Update(func(tx *btypedb.Tx[string, []byte]) error {
		if serializable {
			tx.TrackReads()
		}
		// Default mode: the writer lock is ours from here to commit;
		// mark the owning goroutine so its own re-entrant writes fail
		// fast. In concurrent-writes mode no lock is held across fn and
		// checkReentrantWrite never reads the marker, so it is not
		// stored: finding the goroutine ID parses a stack trace, 1.35 µs
		// per transaction for nothing (deep-look D-45).
		if !e.occ {
			e.writerGID.Store(curGID())
		}
		// A panic in fn must not unwind with the writer lock held, which
		// would wedge every future write process-wide (reads still work,
		// masking it). btypedb's Update recovers, rolls back and re-panics
		// since v0.6.1; this guard predates that and is kept so WriteTxn's
		// "rolled back on error or panic" guarantee does not depend on
		// the dependency's version. Rollback is idempotent, so the two
		// compose: the first to run releases the lock, and the original
		// panic and its stack reach the caller.
		defer func() {
			if r := recover(); r != nil {
				tx.Rollback()
				panic(r)
			}
		}()
		// Registered after the recover defer so it runs FIRST on unwind
		// (defers are LIFO): the marker must be gone before Rollback
		// releases the writer lock, or a next writer that has already
		// acquired the lock and stored its own GID gets it clobbered
		// back to 0 — silently disabling checkReentrantWrite for it.
		// The normal path clears here too, before Update's commit
		// releases the lock, preserving the same ordering.
		defer e.writerGID.Store(0)
		txn = &Txn{tx: tx, e: e}
		if err := fn(txn); err != nil {
			return err
		}
		// The identity counters fn drew from go into the same commit as
		// the rows that hold the values.
		return txn.ids.flush(tx)
	})
	if txn != nil {
		// The kv transaction is finished whatever the outcome; a Txn
		// the closure leaked must not keep answering.
		txn.done = true
		if err == nil {
			txn.flushSeqInvalidations()
		}
	}
	return err
}

// guardPanic wraps a kv transaction closure with the recover→rollback→
// re-panic pattern writeTxn documents. btypedb's Update and
// UpdateExclusive recover on their own since v0.6.1; the guard keeps
// the lock-release guarantee local all the same (see writeTxn). Used by
// updateDDL, whose closures can run caller-supplied callbacks
// (AddCheck's validate, AlterSequence's mutate) that this package
// cannot vouch for.
func guardPanic(fn func(tx *btypedb.Tx[string, []byte]) error) func(tx *btypedb.Tx[string, []byte]) error {
	return func(tx *btypedb.Tx[string, []byte]) error {
		defer func() {
			if r := recover(); r != nil {
				tx.Rollback()
				panic(r)
			}
		}()
		return fn(tx)
	}
}

// ReadTxn runs fn over a read-only snapshot: a point-in-time view of
// every table, unaffected by concurrent writes. Writes through it
// return btypedb.ErrTxNotWritable.
//
// Catalog and data share the one snapshot, so fn can never see, say,
// an index in the catalog whose backfill postdates its data.
func (e *Engine) ReadTxn(fn func(tx *Txn) error) error {
	return e.kv.View(func(tx *btypedb.Tx[string, []byte]) error {
		t := &Txn{tx: tx, e: e}
		defer func() { t.done = true }()
		return fn(t)
	})
}

// Begin starts a transaction the caller must end with Commit or
// Rollback. In the default mode a writable transaction takes the
// engine's single-writer lock at Begin and holds it until it ends:
// other writable transactions, one-shot writes, and DDL block behind
// it (reads and read-only transactions do not). In concurrent-writes
// mode Begin never blocks; contention surfaces at Commit as
// btypedb.ErrTxConflict instead. Prefer WriteTxn and ReadTxn, which
// cannot leak the lock; Begin exists for callers whose transaction
// boundaries arrive from outside, like a SQL session's BEGIN/COMMIT.
func (e *Engine) Begin(writable bool) (*Txn, error) {
	return e.BeginCtx(context.Background(), writable)
}

// BeginCtx is Begin whose wait for the writer lock (default mode, a
// writable transaction) ends when ctx does: a session's BEGIN queued
// behind another open block can be canceled or time out. ctx bounds
// only that wait, not the transaction's life.
func (e *Engine) BeginCtx(ctx context.Context, writable bool) (*Txn, error) {
	if writable {
		if err := e.checkReentrantWrite("begin"); err != nil {
			return nil, err
		}
		if err := e.acquireWrite(ctx); err != nil {
			return nil, err
		}
		tx, err := e.kv.Begin(true)
		if err != nil {
			e.releaseWrite()
			return nil, err
		}
		if !e.occ { // the marker only means something in single-writer mode (see writeTxn)
			e.writerGID.Store(curGID())
		}
		return &Txn{tx: tx, e: e, releaseW: true, holdsSlot: e.writeSlot != nil}, nil
	}
	return e.readSnapshot()
}

// BeginSerializable starts a writable transaction at SERIALIZABLE
// isolation — Begin(true) with the transaction's reads validated at
// commit; see WriteTxnSerializable for the guarantee and its scope.
// It exists for callers whose transaction boundaries arrive from
// outside (a SQL session's BEGIN ISOLATION LEVEL SERIALIZABLE);
// embedded callers should prefer WriteTxnSerializable, which cannot
// leak the transaction.
func (e *Engine) BeginSerializable() (*Txn, error) {
	return e.BeginSerializableCtx(context.Background())
}

// BeginSerializableCtx is BeginSerializable with BeginCtx's
// interruptible wait.
func (e *Engine) BeginSerializableCtx(ctx context.Context) (*Txn, error) {
	t, err := e.BeginCtx(ctx, true)
	if err != nil {
		return nil, err
	}
	t.tx.TrackReads()
	return t, nil
}

// TrackReads upgrades an open writable transaction to SERIALIZABLE:
// from this call on, its reads join commit-time validation exactly as
// under BeginSerializable. It exists for the one caller that learns
// the isolation level after Begin — a SQL session handling SET
// TRANSACTION ISOLATION LEVEL SERIALIZABLE as its block's first
// statement. Reads performed before the call are NOT retroactively
// tracked, so the guarantee only holds when nothing has been read
// yet; the SQL layer enforces "before any query" (as Postgres does)
// rather than this method trying to detect it.
func (t *Txn) TrackReads() { t.tx.TrackReads() }

// readSnapshot opens a read-only transaction. Catalog consistency is
// free: descriptors resolve from the same snapshot as the data.
func (e *Engine) readSnapshot() (*Txn, error) {
	tx, err := e.kv.Begin(false)
	if err != nil {
		return nil, err
	}
	return &Txn{tx: tx, e: e}, nil
}

// Commit publishes the transaction's writes atomically and releases
// it. Only for transactions from Begin; WriteTxn and ReadTxn finish
// theirs themselves.
//
// A commit error does not guarantee the writes were discarded — see
// WriteTxn on why a failed commit can leave them visible until the
// process restarts.
func (t *Txn) Commit() error {
	// Write the cached identity counters back while the transaction can
	// still take writes. If that fails the commit cannot carry them, and
	// committing rows without the counter that drew their keys would
	// make later draws collide, so the transaction rolls back instead.
	if !t.done {
		if err := t.ids.flush(t.tx); err != nil {
			t.Rollback()
			return err
		}
	}
	// Clear the reentrancy marker BEFORE commit releases the writer
	// lock. Cleared after, the store races with the next writer: it can
	// acquire the lock and store its own GID in the gap, and our late
	// Store(0) would erase it — silently disabling checkReentrantWrite
	// for that transaction. Clearing early is safe: the owning goroutine
	// issues no further engine writes once commit begins, and other
	// goroutines were always allowed to block on the lock.
	t.releaseWriter()
	t.done = true
	err := t.tx.Commit()
	t.releaseSlot() // after the kv commit has released its lock
	if err == nil {
		t.flushSeqInvalidations()
	}
	return err
}

// releaseSlot gives the engine's write slot back once a writable Begin
// transaction ends. One-shot, like releaseWriter: a deferred Rollback
// after Commit must not release a slot the next writer now holds.
func (t *Txn) releaseSlot() {
	if t.holdsSlot {
		t.holdsSlot = false
		t.e.releaseWrite()
	}
}

// Rollback discards the transaction's writes and releases it. Rolling
// back a finished transaction is a no-op.
func (t *Txn) Rollback() error {
	t.releaseWriter() // before the lock is released — see Commit
	t.done = true
	err := t.tx.Rollback()
	t.releaseSlot()
	return err
}

// ErrTxClosed is returned by a Txn's methods once the transaction has
// committed or rolled back. It is btypedb's sentinel, re-exported so
// callers can match it with errors.Is without importing btypedb.
var ErrTxClosed = btypedb.ErrTxClosed

// open returns ErrTxClosed for a finished transaction, nil otherwise.
func (t *Txn) open(op string) error {
	if t.done {
		return serr.Wrap(ErrTxClosed, "op", op)
	}
	return nil
}

// releaseWriter clears the engine's reentrancy marker once a writable
// Begin transaction ends, whatever the outcome — the writer lock is
// released either way. A no-op for read transactions and for the
// closure-scoped WriteTxn, which clears its own marker. One-shot:
// releaseW flips off on first use so the common `defer tx.Rollback()`
// after a successful Commit cannot re-clear a marker that by then
// belongs to the next writer.
func (t *Txn) releaseWriter() {
	if t.releaseW {
		t.releaseW = false
		t.e.writerGID.Store(0)
	}
}

// Savepoint marks a point within a transaction that RollbackTo can
// restore: an O(1) copy-on-write snapshot of the transaction's state.
// The catalog needs no mark of its own — DDL cannot run inside a
// transaction, so the schema cannot change between the mark and the
// rollback.
type Savepoint = btypedb.Savepoint[string, []byte]

// Savepoint captures the transaction's current state. Savepoints
// nest; rolling back to or releasing an earlier one destroys the
// later ones, and any still outstanding at Commit or Rollback are
// cleaned up with the transaction.
func (t *Txn) Savepoint() (*Savepoint, error) {
	if err := t.open("savepoint"); err != nil {
		return nil, err
	}
	// The mark must hold the counters as of now, so RollbackTo can
	// restore them by reloading from the kv state (see idCounters).
	if err := t.ids.flush(t.tx); err != nil {
		return nil, err
	}
	sp, err := t.tx.Savepoint()
	if err != nil {
		return nil, err
	}
	t.saveWrites = append(t.saveWrites, savepointMark{sp, t.writes})
	return sp, nil
}

// RollbackTo restores the transaction to the state sp captured,
// discarding every change made after it. sp itself stays valid. The
// write count rolls back with the state (see saveWrites).
func (t *Txn) RollbackTo(sp *Savepoint) error {
	if err := t.open("rollback to savepoint"); err != nil {
		return err
	}
	if err := t.tx.RollbackTo(sp); err != nil {
		return err
	}
	// Cached counters belong to the discarded branch; the next draw
	// reloads from the state sp captured, which Savepoint flushed into.
	t.ids.reset()
	// The kv layer validated sp, so it is on the mirror stack too.
	// Later marks are gone from the kv stack, so they go here as well.
	if i := t.saveMark(sp); i >= 0 {
		t.writes = t.saveWrites[i].writes
		clear(t.saveWrites[i+1:])
		t.saveWrites = t.saveWrites[:i+1]
	}
	return nil
}

// Release discards sp — and every savepoint created after it — while
// keeping all of the transaction's changes (and their write count).
func (t *Txn) Release(sp *Savepoint) error {
	if err := t.open("release savepoint"); err != nil {
		return err
	}
	if err := t.tx.Release(sp); err != nil {
		return err
	}
	if i := t.saveMark(sp); i >= 0 {
		clear(t.saveWrites[i:])
		t.saveWrites = t.saveWrites[:i]
	}
	return nil
}

// ReadView returns a read-only Txn over this transaction's state as it
// stands now: its own writes so far included, any it makes afterward
// excluded. Finish it with Rollback; it stays readable after the
// transaction itself ends.
//
// It gives a statement Postgres's snapshot inside a transaction. A
// statement's subqueries read the database as of the statement's start
// and never see the rows the statement itself writes, even where they
// run after some of those writes: an upsert's DO UPDATE runs once per
// conflict and RETURNING once per affected row (N-127). A view taken
// before the first write serves those reads. A cursor that pages
// through a query across a transaction's later statements reads one too
// (N-149).
//
// The view is btypedb's Tx.ReadView, an O(1) copy-on-write copy of the
// transaction's state. Its cost comes later: until the view is
// released, each of the transaction's writes copies the B-tree nodes on
// its path that the view still shares, as after a savepoint. So take
// one only for a statement that will read through it.
//
// What the view does with what is not a plain read:
//   - Writes to rows fail (btypedb.ErrTxNotWritable), as in any
//     read-only transaction.
//   - Sequence writes (nextval, setval, an identity restart) go to the
//     transaction the view came from. An expression such as
//     ON CONFLICT DO UPDATE SET v = nextval('s') evaluates through the
//     view and still draws, the way it does without one. A draw after
//     that transaction has ended fails with ErrTxClosed.
//   - Under SERIALIZABLE, btypedb records the view's reads on the
//     transaction, whose Commit validates them with its own.
//
// The catalog needs nothing: DDL never runs inside a Txn, so the view's
// schema is the transaction's.
func (t *Txn) ReadView() (*Txn, error) {
	if err := t.open("read view"); err != nil {
		return nil, err
	}
	v, err := t.tx.ReadView()
	if err != nil {
		return nil, err
	}
	view := &Txn{tx: v, e: t.e}
	if t.tx.Writable() {
		view.seqTo = t
	}
	return view, nil
}

// saveMark finds sp on the saveWrites stack, or -1. The search runs
// from the top: the savepoint being rolled back to or released is
// usually the most recent one.
func (t *Txn) saveMark(sp *Savepoint) int {
	for i := len(t.saveWrites) - 1; i >= 0; i-- {
		if t.saveWrites[i].sp == sp {
			return i
		}
	}
	return -1
}

// Table returns the descriptor for a table name in the transaction's
// view, or nil if absent. A corrupt stored descriptor also reads as
// nil here; desc, which every data path uses, surfaces it as an error,
// and so does a finished transaction. The result is the caller's own
// copy: modifying it changes nothing in the engine (deep-look D-19).
func (t *Txn) Table(name string) *TableDesc {
	if t.done {
		return nil
	}
	d, _ := t.table(name)
	return d.Clone()
}

// TableShared is Table without the copy; see Engine.TableShared. The
// result must be treated as read-only.
func (t *Txn) TableShared(name string) *TableDesc {
	if t.done {
		return nil
	}
	d, _ := t.table(name)
	return d
}

// table resolves and memoizes one descriptor from the transaction's
// snapshot; nil means the table does not exist there.
func (t *Txn) table(name string) (*TableDesc, error) {
	if t.oneSet && t.oneName == name {
		return t.oneDesc, nil
	}
	if d, ok := t.descs[name]; ok {
		return d, nil
	}
	d, err := t.e.tableFromView(t.tx, name)
	if err != nil {
		return nil, err
	}
	if !t.oneSet {
		t.oneName, t.oneDesc, t.oneSet = name, d, true
		return d, nil
	}
	if t.descs == nil {
		t.descs = map[string]*TableDesc{}
	}
	t.descs[name] = d
	return d, nil
}

// desc resolves a table every data path needs, failing on a finished
// transaction first — which makes it the one place most Txn methods
// get their ErrTxClosed from.
func (t *Txn) desc(table string) (*TableDesc, error) {
	if err := t.open("resolve table"); err != nil {
		return nil, err
	}
	d, err := t.table(table)
	if err != nil {
		return nil, err
	}
	if d == nil {
		return nil, errNoSuchTable(table)
	}
	return d, nil
}

// Insert stores one row within the transaction (see Engine.Insert).
func (t *Txn) Insert(table string, vals ...any) error {
	_, err := t.InsertReturning(table, vals...)
	return err
}

// InsertReturning is Insert, additionally returning the row as stored:
// values coerced to their column types and identity columns filled.
// This is what INSERT ... RETURNING reports — the engine is the only
// party that knows a drawn identity value, so it must hand the final
// row back rather than have callers reconstruct it.
func (t *Txn) InsertReturning(table string, vals ...any) (Row, error) {
	// The write cap is enforced here, not in insertRow, because the
	// count is per transaction and only Txn carries one. The one-shot
	// Engine.Insert paths that call insertRow directly write a single
	// row, which no cap of 1 or more can refuse.
	if err := t.CheckWrites(1); err != nil {
		return Row{}, serr.Wrap(err, "op", "insert", "table", table)
	}
	desc, err := t.desc(table)
	if err != nil {
		return Row{}, err
	}
	stored, err := insertRow(t.e, t.tx, &t.ids, desc, vals)
	if err != nil {
		return Row{}, serr.Wrap(err, "op", "insert", "table", table)
	}
	// Counted only once staged: a failed insert writes nothing.
	t.writes++
	return Row{Desc: desc, Vals: stored}, nil
}

// Update modifies a row within the transaction (see Engine.Update).
// A failed update stages no writes, so the transaction remains
// committable if the error is handled.
func (t *Txn) Update(table string, pkVals []any, set map[string]any) (bool, error) {
	_, updated, err := t.UpdateReturning(table, pkVals, set)
	return updated, err
}

// UpdateReturning is Update, additionally returning the row as stored
// (a zero Row and false when no row matched). RETURNING reports these
// values instead of re-applying the SET map itself so it can never
// drift from the engine's own coercion.
func (t *Txn) UpdateReturning(table string, pkVals []any, set map[string]any) (Row, bool, error) {
	// Checked here rather than in updateRow, which has no engine handle;
	// Engine.Update makes the same check. See CheckMemory.
	if err := t.e.CheckMemory(); err != nil {
		return Row{}, false, serr.Wrap(err, "op", "update", "table", table)
	}
	// Checked before updateRow looks the row up, so at the cap even an
	// update that would match nothing is refused. Checking after the
	// lookup would need updateRow split in two; the transaction is at
	// its limit either way, and its next real write would fail.
	if err := t.CheckWrites(1); err != nil {
		return Row{}, false, serr.Wrap(err, "op", "update", "table", table)
	}
	desc, err := t.desc(table)
	if err != nil {
		return Row{}, false, err
	}
	newVals, updated, err := updateRow(t.e, t.tx, &t.ids, desc, pkVals, set)
	if err != nil {
		return Row{}, false, serr.Wrap(err, "op", "update", "table", table)
	}
	if !updated {
		return Row{}, false, nil
	}
	t.writes++
	return Row{Desc: desc, Vals: newVals}, true, nil
}

// ReferencingFKs returns every foreign key, on any table in the
// transaction's catalog view, that references the named table —
// including the table's references to itself. The SQL layer's
// DELETE/UPDATE/TRUNCATE enforcement is built on it.
//
// Each FKRef's Child is the caller's own copy of the referencing table's
// descriptor (and FK points into that copy), so a caller cannot reach
// the engine's shared descriptors through it. A caller that only reads
// the references should use ReferencingFKsShared, which skips the
// copies.
func (t *Txn) ReferencingFKs(table string) ([]FKRef, error) {
	shared, err := t.referencingFKsMemo(table)
	if err != nil || len(shared) == 0 {
		return nil, err
	}
	refs := slices.Clone(shared) // the memo keeps the shared descriptors; callers get copies
	// One copy per distinct child table, so two FKs of one child still
	// share its Child pointer, as they did before the copy.
	copies := map[*TableDesc]*TableDesc{}
	for i, r := range refs {
		c, ok := copies[r.Child]
		if !ok {
			c = r.Child.clone()
			copies[r.Child] = c
		}
		refs[i] = FKRef{Child: c, FK: &c.ForeignKeys[fkIndex(r.Child, r.FK)]}
	}
	return refs, nil
}

// ReferencingFKsShared is ReferencingFKs without the copies: each
// FKRef's Child is the engine's shared descriptor, as Row.Desc and
// TableShared are, and FK points into it. Neither may be modified, and
// the slice is the transaction's memo, which the caller must not change
// either.
//
// It exists for callers that only read the references, such as the SQL
// layer's foreign-key enforcement on DELETE, UPDATE and TRUNCATE.
// ReferencingFKs deep-copies every referencing table's descriptor on
// every call (its columns, indexes, checks and FKs), and those statements
// call it at least once each, for nothing but reads (NP-40).
func (t *Txn) ReferencingFKsShared(table string) ([]FKRef, error) {
	return t.referencingFKsMemo(table)
}

// referencingFKsMemo resolves the inbound foreign keys of table once
// per transaction. The descriptors in the memo are shared; the
// exported accessors decide whether a caller gets copies.
func (t *Txn) referencingFKsMemo(table string) ([]FKRef, error) {
	if err := t.open("referencing foreign keys"); err != nil {
		return nil, err
	}
	if shared, ok := t.fkRefs[table]; ok {
		return shared, nil
	}
	shared, err := t.e.referencingFKs(t.tx, table, false)
	if err != nil {
		return nil, err
	}
	if t.fkRefs == nil {
		t.fkRefs = map[string][]FKRef{}
	}
	t.fkRefs[table] = shared
	return shared, nil
}

// fkIndex finds fk's position within d.ForeignKeys by identity.
func fkIndex(d *TableDesc, fk *FKDesc) int {
	for i := range d.ForeignKeys {
		if &d.ForeignKeys[i] == fk {
			return i
		}
	}
	panic("bytdb: foreign key not found in its own table descriptor")
}

// Truncate removes every row of the table — and its entries in every
// secondary index — as one range delete over the table's key space,
// leaving the schema untouched. Unlike a row-at-a-time DELETE, it
// never decodes a row, so it is O(rows) in the kv store's bulk delete
// rather than in decode+per-index maintenance. restartIdentity
// additionally deletes the table's identity counters, so the next
// insert draws from 1 again (TRUNCATE ... RESTART IDENTITY); without
// it counters keep counting, as Postgres defaults (CONTINUE IDENTITY).
func (t *Txn) Truncate(table string, restartIdentity bool) error {
	desc, err := t.desc(table)
	if err != nil {
		return err
	}
	// One prefix covers primary rows and every index: the key space is
	// tuple(tableID, indexID, ...), and this deletes all of tableID.
	prefix := tableSpace(desc.ID)
	if _, err := t.tx.DeleteRange(string(prefix), string(tuple.PrefixEnd(prefix))); err != nil {
		return serr.Wrap(err, "op", "truncate", "table", table)
	}
	if restartIdentity {
		// The records are deleted below; cached entries flushed after it
		// would resurrect the old positions (see idCounters).
		t.ids.forgetTable(desc.ID)
		idPrefix := identitySeqTablePrefix(desc.ID)
		if _, err := t.tx.DeleteRange(string(idPrefix), string(tuple.PrefixEnd(idPrefix))); err != nil {
			return serr.Wrap(err, "op", "truncate", "table", table)
		}
		if t.e.occ {
			// The engine's in-memory allocators must drop this table's
			// counters when the delete commits, or cached draws would
			// keep counting past the restart. Deferred to commit: an
			// aborted truncate must not disturb them. (A concurrent
			// insert that draws between our commit and the flush keeps
			// its stale value — it raced the truncate and lost nothing
			// but gaplessness. If the restarted counter later re-issues
			// that value, the loser's uniqueness probe catches it and
			// insertRow reports btypedb.ErrTxConflict — see drawnRaced —
			// so nothing commits twice and the loser just retries.)
			t.dirtySeqPrefixes = append(t.dirtySeqPrefixes, string(idPrefix))
			// Draws in this transaction after the restart must start
			// from 1, not the allocator's position (NP-26).
			t.ids.markOCCLocal(string(idPrefix))
		}
	}
	return nil
}

// Delete removes a row within the transaction (see Engine.Delete).
func (t *Txn) Delete(table string, pkVals ...any) (bool, error) {
	desc, err := t.desc(table)
	if err != nil {
		return false, err
	}
	existed, err := deleteRow(t.tx, desc, pkVals)
	if err != nil {
		return false, serr.Wrap(err, "op", "delete", "table", table)
	}
	return existed, nil
}

// Get returns the row with the given primary-key values in the
// transaction's view, including its own uncommitted writes.
func (t *Txn) Get(table string, pkVals ...any) (Row, bool, error) {
	return t.GetWith(table, GetOptions{}, pkVals...)
}

// GetOptions selects the columns a Txn.GetWith decodes and whether it
// lends its row. The zero value is Txn.Get: every column, a fresh row.
// The fields mean what ScanOptions' fields of the same names mean, for
// the one row a point get reads.
type GetOptions struct {
	// Cols, when non-nil, lists by ordinal the non-key columns to decode;
	// a column with Cols[ord] false reads as nil, whatever is stored. The
	// row is then partial: never write it back, and never treat a nil
	// from a skipped column as NULL. A mask whose length is not the
	// table's column count (built for another version of the table) is
	// ignored and every column is decoded.
	Cols []bool
	// MaskKey applies Cols to the primary-key columns too, which are
	// otherwise always decoded. Ignored when Cols is nil.
	MaskKey bool
	// ReuseVals decodes the row into *Scratch (when its length is the
	// table's column count; otherwise into a new slice stored there)
	// instead of a fresh slice: the returned Row's Vals is lent, valid
	// until the next read through the same Scratch. The values in it are
	// fresh, as with ScanOptions.ReuseVals. Ignored without a Scratch,
	// since a get with nowhere to keep the slice has nothing to reuse.
	ReuseVals bool
	Scratch   *[]any
}

// GetWith is Get with options: decode only the columns a caller reads,
// and decode into a reused slice (NP-38 and NP-39's scan options, for a
// point get). A point get is the inner side of every primary-key
// nested-loop join and of a correlated subquery on a key, once per
// outer row, and SELECT amount FROM orders WHERE id = $1 used to decode
// every column of the row into a new slice for the one it reads
// (N-146). A miss returns ok false and touches no Scratch.
func (t *Txn) GetWith(table string, o GetOptions, pkVals ...any) (Row, bool, error) {
	desc, err := t.desc(table)
	if err != nil {
		return Row{}, false, err
	}
	key, err := fullPKKey(desc, pkVals)
	if err != nil {
		return Row{}, false, err
	}
	// A pure read either way — marked hit or miss, since the absence of
	// a row is as much information as its contents (serializable mode).
	t.tx.MarkRead(key)
	val, ok := t.tx.Get(key)
	if !ok {
		return Row{}, false, nil
	}
	need := o.Cols
	if need != nil && len(need) != len(desc.Columns) {
		need = nil
	}
	if need != nil && !o.MaskKey {
		need = withKeyCols(desc, need)
	}
	var dst []any
	if o.ReuseVals && o.Scratch != nil {
		dst = scanScratch(o.Scratch, len(desc.Columns))
	}
	row, err := decodeRowInto(desc, key, val, need, dst)
	return row, err == nil, err
}

// Scan iterates every row of the table in the transaction's view, in
// primary-key order.
func (t *Txn) Scan(table string) iter.Seq2[Row, error] {
	return t.ScanRange(table, nil, nil)
}

// ScanRange iterates rows with fromPK <= pk < toPK in the
// transaction's view (see Engine.ScanRange).
func (t *Txn) ScanRange(table string, fromPK, toPK []any) iter.Seq2[Row, error] {
	return func(yield func(Row, error) bool) {
		desc, err := t.desc(table)
		if err != nil {
			yield(Row{}, err)
			return
		}
		scanRows(t.tx, desc, fromPK, toPK, false, nil, nil)(yield)
	}
}

// ScanIndex iterates rows in the named index's order in the
// transaction's view (see Engine.ScanIndex).
func (t *Txn) ScanIndex(table, index string, from, to []any) iter.Seq2[Row, error] {
	return func(yield func(Row, error) bool) {
		desc, err := t.desc(table)
		if err != nil {
			yield(Row{}, err)
			return
		}
		idx := desc.Index(index)
		if idx == nil {
			yield(Row{}, serr.New("no such index", "table", table, "index", index))
			return
		}
		scanIndexRows(t.tx, desc, idx, from, to, false, nil, nil)(yield)
	}
}

// ScanRangeRev iterates rows with fromPK <= pk < toPK in descending
// primary-key order in the transaction's view (see Engine.ScanRangeRev,
// including toIncl's prefix-group upper bound).
func (t *Txn) ScanRangeRev(table string, fromPK, toPK []any, toIncl bool) iter.Seq2[Row, error] {
	return func(yield func(Row, error) bool) {
		desc, err := t.desc(table)
		if err != nil {
			yield(Row{}, err)
			return
		}
		scanRowsRev(t.tx, desc, fromPK, toPK, toIncl, nil, nil)(yield)
	}
}

// ScanOptions selects one of the Txn scans and, optionally, the columns
// to decode. The zero value scans the whole table in primary-key order.
type ScanOptions struct {
	// Index names a secondary index to scan; "" scans the primary key.
	Index string
	// From and To bound the scan as ScanRange/ScanIndex's arguments do
	// (nil is unbounded); with Reverse set they are ScanRangeRev/
	// ScanIndexRev's. ToIncl closes the upper bound over its prefix
	// group, in either direction: rows whose leading key columns equal
	// To are included.
	From, To []any
	ToIncl   bool
	Reverse  bool
	// Cols, when non-nil, lists by ordinal the non-key columns to decode:
	// a column with Cols[ord] false reads as nil, whatever is stored.
	// Primary-key columns are always decoded (unless MaskKey). A scan
	// that reads a few columns of a wide row skips the rest without
	// allocating — decoding was most of an aggregate scan's cost
	// (deep-look D-39). Rows read this way are partial: never write one
	// back (Update, or a row image passed on), and never treat a nil from
	// a skipped column as NULL.
	Cols []bool
	// MaskKey applies Cols to the primary-key columns as well: a key
	// column with Cols[ord] false reads as nil too, instead of always
	// being decoded. It is for scans that never look at the key — an
	// aggregate over other columns — which otherwise pay a decode and,
	// for most key types, an allocation per row for values they discard
	// (NP-38). The row is then identified by nothing it carries: only
	// set it when nothing downstream reads a key column Cols leaves out.
	// Ignored when Cols is nil.
	MaskKey bool
	// ReuseVals lends each row instead of handing it over: the scan
	// decodes every row into one slice, so a yielded Row's Vals is valid
	// only until the loop body for that row returns. The next row
	// overwrites it. It is for consumers that read each row and move on
	// — an aggregate, a filter that keeps few rows, a stream to the
	// wire — which otherwise pay one slice allocation per row, a third
	// of an aggregate scan's allocations once Cols and MaskKey have
	// taken the rest (NP-39).
	//
	// Only the slice is reused. The values in it are fresh per row, as
	// without ReuseVals, so a value read out of a lent row (a string, a
	// []byte, a boxed number) may be kept. To keep the row itself, copy
	// Vals (slices.Clone) before the loop body returns; never keep Vals,
	// a sub-slice of it, or a Row holding it.
	//
	//	for row, err := range tx.ScanWith("t", bytdb.ScanOptions{ReuseVals: true}) {
	//		total += row.Vals[1].(int64)            // reading: fine
	//		keep = append(keep, row.Vals[2])        // a value: fine
	//		rows = append(rows, row.Vals)           // WRONG: overwritten next row
	//		rows = append(rows, slices.Clone(row.Vals)) // a copy: fine
	//	}
	ReuseVals bool
	// Scratch, with ReuseVals, carries the reused slice from one scan to
	// the next. A scan decodes into *Scratch when its length is the
	// table's column count; otherwise it allocates the slice and stores
	// it in *Scratch for the next scan. A caller that runs many short
	// scans of one table — the inner side of a nested-loop join, one
	// probe per IN-list key — then allocates once for all of them
	// instead of once per scan. nil gives each scan its own slice.
	//
	// The slice belongs to whichever scan is running: two scans sharing
	// a Scratch must not be iterated at the same time (one nested in the
	// other's loop body), or each overwrites the other's row. Ignored
	// without ReuseVals.
	Scratch *[]any
}

// scanScratch returns the slice a ReuseVals scan of an n-column table
// decodes into: *slot when it fits, else a new slice, which is stored
// in slot (if any) so the caller's next scan finds it there.
func scanScratch(slot *[]any, n int) []any {
	if slot != nil && len(*slot) == n {
		return *slot
	}
	buf := make([]any, n)
	if slot != nil {
		*slot = buf
	}
	return buf
}

// ScanWith is the general form of the Txn scans: Scan, ScanRange,
// ScanIndex, and their reverse forms are ScanWith with the matching
// options and every column decoded.
func (t *Txn) ScanWith(table string, o ScanOptions) iter.Seq2[Row, error] {
	return func(yield func(Row, error) bool) {
		desc, err := t.desc(table)
		if err != nil {
			yield(Row{}, err)
			return
		}
		need := o.Cols
		if need != nil && len(need) != len(desc.Columns) {
			// A mask built for another version of the table (columns added
			// or dropped since) cannot be trusted; decode everything.
			need = nil
		}
		if need != nil && !o.MaskKey {
			// The scans apply the mask to every column, key columns
			// included (decodeRowCols); Cols promises the key is always
			// decoded, so mark it needed here.
			need = withKeyCols(desc, need)
		}
		// The reused slice is taken here, inside the iterator, so a
		// ScanWith sequence ranged over twice (or by two goroutines,
		// without a Scratch) gives each iteration its own.
		var buf []any
		if o.ReuseVals {
			buf = scanScratch(o.Scratch, len(desc.Columns))
		}
		if o.Index == "" {
			if o.Reverse {
				scanRowsRev(t.tx, desc, o.From, o.To, o.ToIncl, need, buf)(yield)
			} else {
				scanRows(t.tx, desc, o.From, o.To, o.ToIncl, need, buf)(yield)
			}
			return
		}
		idx := desc.Index(o.Index)
		if idx == nil {
			yield(Row{}, serr.New("no such index", "table", table, "index", o.Index))
			return
		}
		if o.Reverse {
			scanIndexRowsRev(t.tx, desc, idx, o.From, o.To, o.ToIncl, need, buf)(yield)
		} else {
			scanIndexRows(t.tx, desc, idx, o.From, o.To, o.ToIncl, need, buf)(yield)
		}
	}
}

// ScanAnyOrder is ScanWith for a consumer that takes the rows in any
// order: a count, an aggregate. A forward secondary-index scan (o.Index
// set, o.Reverse not) then fetches a long range's rows in batches sorted
// by primary key, each read with one walk of the primary tree instead of
// a lookup from its root per entry (N-153, index_anyorder.go): about
// half the time over a range holding most of a table, a fifth off one
// holding a tenth, the same over a short one (under 64 rows: no batch),
// and about 4% more over a selective one, whose batch the walk cannot
// pay back (see index_anyorder.go). The range,
// the rows and the reads recorded (serializable mode) are ScanWith's,
// and each row comes exactly once; only the order differs, and it is
// no particular order: neither the index's nor the primary key's
// throughout. The first rows of a range still come in index order, so
// a short range costs what it did. Every other scan, which reads in key
// order anyway (o.Index empty) or asks for an order (o.Reverse), is
// ScanWith's.
//
// A scan whose columns (o.Cols, with the key unless o.MaskKey) the
// index's entries hold in full is answered from the entries alone, with
// no row fetched (N-158, index_only.go): the rows come in index order,
// and serializable mode records only the index range, since no column
// outside the entries was read. Which columns qualify: the index's and
// the primary key's, of every type but numeric, interval, citext, jsonb
// and float, whose index keys do not read back as the stored value.
//
// It is a method of its own rather than a ScanOptions field because of
// what the compiler can see through. ScanWith's iterator, and the
// ordered index scan inside it, are inlined into a caller's range loop
// and devirtualized, so the caller's loop body never escapes: a scan
// allocates nothing for the loop itself. The any-order scan passes its
// consumer to functions too large to inline, which makes it escape, and
// escape analysis does not care whether a branch runs: inside ScanWith,
// it made every caller's loop escape, ordered scans and point gets
// included (+4 allocations and +15% per outer row of a nested-loop
// join). Kept apart, only an any-order loop pays its few allocations,
// once per scan.
func (t *Txn) ScanAnyOrder(table string, o ScanOptions) iter.Seq2[Row, error] {
	if o.Index == "" || o.Reverse {
		return t.ScanWith(table, o)
	}
	return func(yield func(Row, error) bool) {
		desc, err := t.desc(table)
		if err != nil {
			yield(Row{}, err)
			return
		}
		// The mask and the reused slice, exactly as ScanWith takes them
		// (see there); ScanWith keeps its own copy of these few lines
		// inline, since a call would cost its iterator the inlining
		// above.
		need := scanNeed(desc, o.Cols, o.MaskKey)
		var buf []any
		if o.ReuseVals {
			buf = scanScratch(o.Scratch, len(desc.Columns))
		}
		idx := desc.Index(o.Index)
		if idx == nil {
			yield(Row{}, serr.New("no such index", "table", table, "index", o.Index))
			return
		}
		// A scan the index's entries cover fetches no rows at all
		// (N-158, index_only.go); the rest fetch theirs in pk batches.
		if indexCovers(desc, idx, need) {
			scanIndexOnly(t.tx, desc, idx, o.From, o.To, o.ToIncl, need, buf)(yield)
			return
		}
		scanIndexRowsAnyOrder(t.tx, desc, idx, o.From, o.To, o.ToIncl, need, buf)(yield)
	}
}

// ScanCovered is ScanWith for a scan its index's entries may answer
// alone (TableDesc.CoversScan, N-160): the same rows, in the same order,
// in either direction. When the index's columns and the primary key hold
// every column the scan decodes, each row is decoded from its entry and
// none is fetched (index_only.go), and serializable mode records only
// the index range: an update of a column outside the index changed
// nothing the scan read. Any other scan, of the primary key or one the
// entries do not cover, is ScanWith's.
//
// It is ScanAnyOrder's ordered sibling, kept apart from ScanWith for the
// same reason (see ScanAnyOrder): the index-only scan is too large to
// inline, so a loop over ScanCovered escapes to the heap, a few
// allocations per scan, where ScanWith's stays on the stack. A branch
// inside ScanWith would make every caller's loop escape, the ordered
// scans and point gets of a nested-loop join's inner side included. So
// the caller chooses: CoversScan once at plan time, then ScanCovered
// only for a scan it covers, where fetching no row repays the
// allocations from two rows on (in SQL, a 1000-row range of 100k rows
// ran 2.7x faster, a one-row one about 5% slower; N-160).
//
// Rows from the entries are as partial as ScanWith's under the same
// Cols (MaskKey, ReuseVals and Scratch work as there), and like any
// masked row must never be written back. A caller that must claim the
// whole row in serializable mode (SELECT ... FOR UPDATE, whose promise
// is the row's) should not take it: it records the index range only.
func (t *Txn) ScanCovered(table string, o ScanOptions) iter.Seq2[Row, error] {
	if o.Index == "" {
		return t.ScanWith(table, o)
	}
	return func(yield func(Row, error) bool) {
		desc, err := t.desc(table)
		if err != nil {
			yield(Row{}, err)
			return
		}
		need := scanNeed(desc, o.Cols, o.MaskKey)
		var buf []any
		if o.ReuseVals {
			buf = scanScratch(o.Scratch, len(desc.Columns))
		}
		idx := desc.Index(o.Index)
		if idx == nil {
			yield(Row{}, serr.New("no such index", "table", table, "index", o.Index))
			return
		}
		// The coverage is checked here again, against this transaction's
		// descriptor, so a caller's stale CoversScan (a table altered
		// since it planned) costs it the row fetches, never a row.
		covered := indexCovers(desc, idx, need)
		switch {
		case covered && o.Reverse:
			scanIndexOnlyRev(t.tx, desc, idx, o.From, o.To, o.ToIncl, need, buf)(yield)
		case covered:
			scanIndexOnly(t.tx, desc, idx, o.From, o.To, o.ToIncl, need, buf)(yield)
		case o.Reverse:
			scanIndexRowsRev(t.tx, desc, idx, o.From, o.To, o.ToIncl, need, buf)(yield)
		default:
			scanIndexRows(t.tx, desc, idx, o.From, o.To, o.ToIncl, need, buf)(yield)
		}
	}
}

// withKeyCols returns need with every primary-key column set. The
// caller's slice is never written: if a key column is unset the mask is
// copied first, one small allocation per scan (not per row). The usual
// mask, which names the key or comes with MaskKey, is returned as is.
func withKeyCols(desc *TableDesc, need []bool) []bool {
	for _, ord := range desc.PKCols {
		if !need[ord] {
			out := slices.Clone(need)
			for _, k := range desc.PKCols {
				out[k] = true
			}
			return out
		}
	}
	return need
}

// ScanIndexRev iterates rows in descending order of the named index in
// the transaction's view (see Engine.ScanIndexRev).
func (t *Txn) ScanIndexRev(table, index string, from, to []any, toIncl bool) iter.Seq2[Row, error] {
	return func(yield func(Row, error) bool) {
		desc, err := t.desc(table)
		if err != nil {
			yield(Row{}, err)
			return
		}
		idx := desc.Index(index)
		if idx == nil {
			yield(Row{}, serr.New("no such index", "table", table, "index", index))
			return
		}
		scanIndexRowsRev(t.tx, desc, idx, from, to, toIncl, nil, nil)(yield)
	}
}
