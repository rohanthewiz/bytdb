package bytdb

import (
	"encoding/json"
	"fmt"
	"strconv"

	"github.com/rohanthewiz/btypedb"
	"github.com/rohanthewiz/serr"
)

// seqobj.go: SQL sequence objects — the durable form behind CREATE
// SEQUENCE. Unlike the bare named counters in seq.go (8-byte "next
// value" cells with no options), a sequence object carries Postgres'
// full option set (start, increment, min/max, cycle, cache) plus its
// allocation state, persisted together as one JSON record:
//
//	tuple(sysSeqTableID, sqlSeqIndexID, name) -> JSON SeqDesc
//
// One record keeps every NextVal a single read-modify-write inside
// whatever transaction it runs in, and the options can never tear
// from the state. Object IDs come from the same counter as table IDs,
// so a sequence's ID doubles as a unique pg_class oid.
//
// Allocation depends on the engine's write mode. Default (serialized):
// transactional, like identity columns — a NextVal in a rolled-back
// transaction is not consumed (Postgres burns the value instead —
// callers wanting gap behavior for compatibility should not rely on
// either), and Cache is stored and reported but allocation is
// effectively CACHE 1, since a single writer batching values would
// only manufacture gaps. Concurrent-writes mode: non-transactional and
// gap-tolerant with CACHE honored, exactly Postgres' semantics — see
// seqalloc.go.

// fmtInt renders an int64 for error messages.
func fmtInt(v int64) string { return strconv.FormatInt(v, 10) }

// sqlSeqIndexID is the "index" within the system sequences table
// holding sequence objects, keyed by name — separate from named
// counters (1) and identity counters (2).
const sqlSeqIndexID = 3

// SeqDesc describes one sequence object: its options and its current
// state. Last/Called mirror Postgres' last_value/is_called: Called is
// false until the first NextVal, whose result is Start itself.
type SeqDesc struct {
	FormatVersion uint32 `json:"format_version,omitempty"`
	ID            uint64 `json:"id"`
	Name          string `json:"name"`
	// Type is the declared AS type name — "smallint", "integer", or
	// "bigint" ("" reads as bigint, the default). It only bounds the
	// declarable MIN/MAXVALUE and drives catalog reporting; values are
	// int64 throughout.
	Type      string `json:"type,omitempty"`
	Start     int64  `json:"start"`
	Increment int64  `json:"increment"`
	Min       int64  `json:"min"`
	Max       int64  `json:"max"`
	Cycle     bool   `json:"cycle,omitempty"`
	Cache     int64  `json:"cache"`
	Last      int64  `json:"last"`
	Called    bool   `json:"called"`
}

// sqlSeqKey is a sequence object's key in the system sequences table.
//
// It is built in a stack buffer (nameKey, N-121), not through the
// variadic encoder: nextval builds it on every draw, and mustEncode's
// []any, boxed name and grown buffer were 3 of Engine.NextVal's 6
// allocations under concurrent writes.
func sqlSeqKey(name string) string {
	return nameKey(sysSeqTableID, sqlSeqIndexID, name)
}

// sqlSeqPrefix covers every sequence object, for listing.
func sqlSeqPrefix() []byte {
	return mustEncode(int64(sysSeqTableID), int64(sqlSeqIndexID))
}

// checkSeqDesc validates a descriptor's option invariants — the ones
// that must hold however the descriptor was built (CREATE or ALTER).
// The messages carry Postgres' wording.
func checkSeqDesc(d *SeqDesc) error {
	if d.Increment == 0 {
		return serr.New("INCREMENT must not be zero")
	}
	if d.Min > d.Max {
		return serr.New("MINVALUE (" + fmtInt(d.Min) + ") must be less than MAXVALUE (" + fmtInt(d.Max) + ")")
	}
	if d.Start < d.Min {
		return serr.New("START value (" + fmtInt(d.Start) + ") cannot be less than MINVALUE (" + fmtInt(d.Min) + ")")
	}
	if d.Start > d.Max {
		return serr.New("START value (" + fmtInt(d.Start) + ") cannot be greater than MAXVALUE (" + fmtInt(d.Max) + ")")
	}
	if d.Cache < 1 {
		return serr.New("CACHE (" + fmtInt(d.Cache) + ") must be greater than zero")
	}
	if d.Cache > MaxSeqCache {
		return serr.New("CACHE (" + fmtInt(d.Cache) + ") must be at most " + fmtInt(MaxSeqCache))
	}
	return nil
}

// MaxSeqCache caps a sequence's CACHE. Postgres has no such cap, but
// nothing gains from a larger one: a cached batch is burned on every
// restart, and under concurrent writes the batch end is computed per
// reservation (advanceSeq). A cycling sequence with a tiny range still
// walks its batch one cycle at a time, so the cap is also what bounds
// that walk. A million draws per durable write already makes the
// watermark write vanish from any profile.
const MaxSeqCache = 1_000_000

// advanceSeq moves d forward by up to n draws, exactly as n calls to
// stepSeq would, and reports how many draws it made. It stops early
// only at a non-cycling bound, returning stepSeq's "reached maximum"
// error alongside the count of draws that did exist.
//
// Runs between bounds are taken in one arithmetic jump, so the cost is
// O(1) per run rather than O(n) per batch: stepping one draw at a time
// made a CACHE of 2^50 spin for days while holding the sequence's
// allocator mutex (deep-look D-13). A cycling sequence makes one jump
// per cycle plus one wrapping stepSeq call.
//
//	Increment > 0:  Last ──jump── Max | wrap→Min (CYCLE) or stop
//	                 avail = (Max - Last) / Increment draws fit before Max
func advanceSeq(d *SeqDesc, name string, n int64) (int64, error) {
	var k int64
	for k < n {
		if !d.Called {
			// The first draw returns Last itself (START), no step.
			d.Called = true
			k++
			continue
		}
		if avail := seqStepsToBound(d); avail > 0 {
			take := min(uint64(n-k), avail)
			// take*|Increment| <= the distance to the bound, so the true
			// result is in int64 range; uint64 arithmetic computes it
			// without tripping on intermediate sign changes.
			if d.Increment > 0 {
				d.Last = int64(uint64(d.Last) + take*uint64(d.Increment))
			} else {
				d.Last = int64(uint64(d.Last) - take*absInc(d.Increment))
			}
			k += int64(take)
			continue
		}
		// At the bound: one real step either wraps (CYCLE) or errors.
		if _, err := stepSeq(d, name); err != nil {
			return k, err
		}
		k++
	}
	return k, nil
}

// seqStepsToBound is how many further stepSeq calls stay strictly
// inside the bound in the increment's direction (0 at or past it).
// The distance is taken in uint64: Max - Last can exceed MaxInt64 when
// Last is negative.
func seqStepsToBound(d *SeqDesc) uint64 {
	if d.Increment > 0 {
		if d.Last >= d.Max {
			return 0
		}
		return (uint64(d.Max) - uint64(d.Last)) / uint64(d.Increment)
	}
	if d.Last <= d.Min {
		return 0
	}
	return (uint64(d.Last) - uint64(d.Min)) / absInc(d.Increment)
}

// absInc is |inc| for a negative increment, safe for math.MinInt64.
func absInc(inc int64) uint64 { return uint64(-(inc + 1)) + 1 }

// CreateSequence registers a sequence object. The descriptor's option
// fields must be fully resolved (defaults applied by the caller); ID,
// Last, and Called are set here. Sequences share the relation
// namespace with tables, as in Postgres, so the name must collide
// with neither.
func (e *Engine) CreateSequence(desc *SeqDesc) error {
	if err := checkSeqName(desc.Name); err != nil {
		return err
	}
	if err := checkSeqDesc(desc); err != nil {
		return err
	}
	err := e.updateDDL(func(tx *btypedb.Tx[string, []byte]) error {
		if tx.Contains(sqlSeqKey(desc.Name)) || tx.Contains(descKey(desc.Name)) || tx.Contains(viewKey(desc.Name)) {
			return errRelationExists(desc.Name)
		}
		// A relation stored under a longer name before N-063 answers to
		// this one; a new sequence here would shadow it.
		if _, ok := resolveCatalogName(tx, desc.Name, relKeys...); ok {
			return errRelationExists(desc.Name)
		}
		id, err := nextFromCounter(tx, seqKey(), firstUserTableID, "table-id")
		if err != nil {
			return err
		}
		desc.ID = id
		desc.Last, desc.Called = desc.Start, false
		return writeSeqDescIn(tx, desc)
	})
	if err != nil {
		return serr.Wrap(err, "op", "create sequence", "sequence", desc.Name)
	}
	// A leftover allocator from a dropped same-named sequence must not
	// serve the new one's draws.
	e.invalidateSeqObj(sqlSeqKey(desc.Name))
	return nil
}

// DropSequence removes a sequence object, reporting whether it
// existed.
func (e *Engine) DropSequence(name string) (existed bool, err error) {
	if err := checkSeqName(name); err != nil {
		return false, err
	}
	stored := name // the stored spelling; see below
	err = e.updateDDL(func(tx *btypedb.Tx[string, []byte]) error {
		// A legacy sequence under a longer name answers to its
		// truncation (N-063).
		stored = storedRelName(tx, name)
		existed, err = tx.Delete(sqlSeqKey(stored))
		return err
	})
	if err != nil {
		return false, serr.Wrap(err, "op", "drop sequence", "sequence", name)
	}
	// After the delete lands, no cached draws may survive: a nextval
	// racing the drop must re-anchor and report "does not exist".
	e.invalidateSeqObj(sqlSeqKey(stored))
	return existed, nil
}

// AlterSequence rewrites a sequence object's descriptor: mutate edits
// it in place (options and, for RESTART/setval-like changes, state),
// and the result is re-validated and persisted atomically. A missing
// sequence is the Postgres "does not exist" error.
func (e *Engine) AlterSequence(name string, mutate func(*SeqDesc) error) error {
	stored := name // desc.Name: name may be a legacy one's truncation (N-063)
	err := e.updateDDL(func(tx *btypedb.Tx[string, []byte]) error {
		desc, err := seqDescIn(tx, name)
		if err != nil {
			return err
		}
		stored = desc.Name
		if err := mutate(desc); err != nil {
			return err
		}
		if err := checkSeqDesc(desc); err != nil {
			return err
		}
		return writeSeqDescIn(tx, desc)
	})
	if err != nil {
		return serr.Wrap(err, "op", "alter sequence", "sequence", name)
	}
	// Drop cached draws so RESTART and option changes apply from the
	// very next nextval, not after the old cache drains.
	e.invalidateSeqObj(sqlSeqKey(stored))
	return nil
}

// Sequence resolves a sequence object from the committed state, nil
// when absent. Transactions should use Txn.Sequence.
func (e *Engine) Sequence(name string) *SeqDesc {
	var desc *SeqDesc
	e.kv.View(func(tx *btypedb.Tx[string, []byte]) error {
		desc, _ = seqDescIn(tx, name)
		return nil
	})
	return desc
}

// Sequence resolves a sequence object from the transaction's
// snapshot, nil when absent.
func (t *Txn) Sequence(name string) *SeqDesc {
	if t.done { // a closed transaction has no snapshot to read (NP-26)
		return nil
	}
	desc, _ := seqDescIn(t.tx, name)
	return desc
}

// Sequences lists every readable sequence object, in name order (the
// key encoding's order), as of the committed state at the call. A
// descriptor that cannot be read is left out; ListSequences reports it.
func (e *Engine) Sequences() []*SeqDesc {
	out, _ := e.ListSequences()
	return out
}

// parseSeqDesc decodes one stored sequence descriptor and refuses a
// format version newer than this build reads, as parseDesc does for
// tables (NP-36). Sequence descriptors share the table descriptors'
// version numbering (see writeSeqDescIn), and misreading a newer layout
// is worse than failing.
func parseSeqDesc(blob []byte) (*SeqDesc, error) {
	d := &SeqDesc{}
	if err := json.Unmarshal(blob, d); err != nil {
		return nil, err
	}
	if d.FormatVersion > descFormatVersion {
		return nil, fmt.Errorf(
			"sequence descriptor format version %d is newer than this bytdb supports (%d); upgrade bytdb",
			d.FormatVersion, descFormatVersion)
	}
	return d, nil
}

// stepSeq advances d by one draw, returning the value drawn: Start
// itself on the first call (Called false), then steps of Increment,
// cycling to the opposite bound when CYCLE was declared and erroring
// past a bound otherwise, with Postgres' wording. It is the single
// step function for both allocation modes — transactional NextVal and
// the OCC allocator's batched reservations — so the two can never
// drift on bound or cycle behavior.
func stepSeq(d *SeqDesc, name string) (int64, error) {
	if !d.Called {
		d.Called = true
		return d.Last, nil
	}
	next := d.Last + d.Increment
	// The step can leave [Min, Max] arithmetically or by int64
	// wraparound; wraparound shows up as the sum moving against the
	// increment's direction.
	over := d.Increment > 0 && (next > d.Max || next < d.Last)
	under := d.Increment < 0 && (next < d.Min || next > d.Last)
	if over || under {
		if !d.Cycle {
			bound, word := d.Max, "maximum"
			if under {
				bound, word = d.Min, "minimum"
			}
			return 0, serr.New(`nextval: reached ` + word + ` value of sequence "` +
				name + `" (` + fmtInt(bound) + `)`)
		}
		if over {
			next = d.Min
		} else {
			next = d.Max
		}
	}
	d.Last = next
	return next, nil
}

// NextVal allocates the sequence's next value: Start on the first
// call, then steps of Increment with CYCLE/bound handling.
//
// In the default mode the draw is transactional: it commits or rolls
// back with the transaction. In concurrent-writes mode it routes to
// the engine's non-transactional allocator — the value is never rolled
// back and CACHE batches durable writes — matching Postgres nextval.
func (t *Txn) NextVal(name string) (int64, error) {
	// Every sequence method checks for a finished transaction first, as
	// the table methods do: under concurrent writes the draw goes
	// straight to the engine allocator, so a closed Txn could still
	// draw, and in serialized mode a closed one reported a bogus
	// "relation does not exist" (NP-26).
	if err := t.open("nextval"); err != nil {
		return 0, err
	}
	if t.seqTo != nil {
		return t.seqTo.NextVal(name) // a read view draws on its transaction (ReadView)
	}
	if t.e.occ {
		if !t.tx.Writable() {
			return 0, serr.Wrap(btypedb.ErrTxNotWritable, "op", "nextval", "sequence", name)
		}
		return t.e.allocSeqObj(name)
	}
	desc, err := seqDescIn(t.tx, name)
	if err != nil {
		return 0, err
	}
	v, err := stepSeq(desc, name)
	if err != nil {
		return 0, err
	}
	if err := writeSeqDescIn(t.tx, desc); err != nil {
		return 0, err
	}
	return v, nil
}

// SetVal is setval: it repositions the sequence at v. called=true
// means v was "already returned" (the next NextVal steps past it);
// false means the next NextVal returns v itself.
//
// Transactional in the default mode; in concurrent-writes mode it
// takes effect immediately and survives a rollback, as Postgres
// documents for setval.
func (t *Txn) SetVal(name string, v int64, called bool) error {
	if err := t.open("setval"); err != nil { // see NextVal
		return err
	}
	if t.seqTo != nil {
		return t.seqTo.SetVal(name, v, called) // see NextVal
	}
	if t.e.occ {
		if !t.tx.Writable() {
			return serr.Wrap(btypedb.ErrTxNotWritable, "op", "setval", "sequence", name)
		}
		return t.e.setValDirect(name, v, called)
	}
	desc, err := seqDescIn(t.tx, name)
	if err != nil {
		return err
	}
	if v < desc.Min || v > desc.Max {
		return serr.New(`setval: value ` + fmtInt(v) + ` is out of bounds for sequence "` +
			name + `" (` + fmtInt(desc.Min) + `..` + fmtInt(desc.Max) + `)`)
	}
	desc.Last, desc.Called = v, called
	return writeSeqDescIn(t.tx, desc)
}

// seqDescIn resolves a sequence object inside a transaction, with the
// Postgres error shape for absence.
func seqDescIn(tx *btypedb.Tx[string, []byte], name string) (*SeqDesc, error) {
	if err := checkSeqName(name); err != nil {
		return nil, err
	}
	raw, ok := tx.Get(sqlSeqKey(name))
	if !ok {
		// A legacy sequence under a longer name answers to its
		// truncation (N-063). The descriptor carries the stored name,
		// which writeSeqDescIn keys on.
		if s := storedRelName(tx, name); s != name {
			raw, ok = tx.Get(sqlSeqKey(s))
		}
		if !ok {
			return nil, errNoSuchTable(name) // sequences share the relation namespace
		}
	}
	desc, err := parseSeqDesc(raw)
	if err != nil {
		return nil, serr.Wrap(err, "op", "decode sequence descriptor", "sequence", name)
	}
	return desc, nil
}

// writeSeqDescIn stages a sequence descriptor write, stamping its
// format version (the numbering is shared with table descriptors: both
// are JSON records whose layout evolves together). No version past the
// base has changed a sequence's layout, so it stays at descVersionBase
// and older builds keep reading it.
func writeSeqDescIn(tx *btypedb.Tx[string, []byte], desc *SeqDesc) error {
	desc.FormatVersion = descVersionBase
	blob, err := json.Marshal(desc)
	if err != nil {
		return err
	}
	return tx.Set(sqlSeqKey(desc.Name), blob)
}
