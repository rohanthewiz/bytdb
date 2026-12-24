package bytdb

// openguard.go: the memory limit while a database is being opened.
//
// Open loads the whole log into memory before there is an Engine to ask
// for anything, so none of memguard.go's controls apply to it. A
// database too big for its process used to load regardless: past
// GOMEMLIMIT, with the collector running flat out, until the operating
// system killed it. Under a supervisor that is a restart loop with
// nothing in the logs to explain it. The guard here turns it into an
// error from Open.
//
//	live heap   0 ──────────────── 90% ───────── 100% of GOMEMLIMIT
//	Open        loads              loads        │ fails: ErrOutOfMemory
//	writes      allowed            refused      │
//	DELETE      allowed            allowed      │
//
// The limit is GOMEMLIMIT itself, not the memory ceiling that writes
// are held to (90% of it by default). The band between them is
// deliberate: a database that has filled up to its ceiling has to open
// again after a restart, or its operator could never delete anything.
// It is also why an explicit SetMemoryCeiling plays no part: that says
// when to stop growing, not what the process can hold. Without a
// GOMEMLIMIT there is nothing to compare with, and Open loads whatever
// it is given.

import (
	"bytes"
	"fmt"
	"os"
	"runtime"
	"runtime/metrics"

	"github.com/rohanthewiz/btypedb"
)

const (
	// The guard reads the heap after this many log records or this many
	// bytes of them, whichever comes first: the first bounds small rows,
	// whose bookkeeping outweighs their data, and the second large ones.
	// A reading costs about a microsecond, so either is far below 1% of
	// the loading it covers. It also means a database smaller than both
	// always opens, however full the process already is.
	openCheckRecords = 1024
	openCheckBytes   = 1 << 20

	// openRecordOverhead is what a log record takes beyond its key and
	// value (btypedb's header and checksum). Only the progress figure in
	// the error uses it.
	openRecordOverhead = 13
)

// openGuard watches the heap during one Open. btypedb decodes every key
// and value it loads through the codecs it is given, and does so on the
// goroutine that called Open, so codecs that count what passes through
// them see all of the loading, with no locking. An error from a codec
// makes btypedb.Open fail before it repairs or truncates anything,
// which is what leaves the file untouched.
//
// The codecs see a transaction's records only once btypedb has checked
// that all of them are there. It keeps at most 1 MiB of them in memory
// for that and reads a larger transaction a second time, so what the
// codecs have not counted yet stays small however large the transaction.
// (That takes btypedb v0.12.1. Before it, one transaction bigger than
// memory was read whole before the guard could refuse it.)
//
// Make one with newOpenGuard.
type openGuard struct {
	sample  sampleFunc        // nil: the runtime; tests substitute a fake
	samples [2]metrics.Sample // runtimeMemSample's buffer

	loaded  int64 // log bytes decoded so far
	records int   // records since the last reading; deletes, which add nothing, do not count
	checkAt int64 // loaded value that triggers the next reading

	// confirmAt is the loaded value before which an over-limit reading is
	// not worth confirming (see admit).
	confirmAt int64

	limit uint64 // GOMEMLIMIT when Open was refused; 0 while it has not been
}

func newOpenGuard() *openGuard { return &openGuard{checkAt: openCheckBytes} }

// The codecs are the built-in ones with Decode replaced, for two reasons.
// The copy carries btypedb's private mark that decoding does not keep its
// input, without which every record would be read into a buffer of its
// own. And Decode does the built-in's one-line work itself rather than
// call it: loading makes these calls for every key and value, and a
// second call in each made opening a million small keys 6% slower.
//
//	btypedb.StringCodec.Decode   string(b)
//	btypedb.BytesCodec.Decode    bytes.Clone(b)
//
// Both are fixed by the file format (keys and values are stored as they
// are), so they cannot drift apart from btypedb's.
func (g *openGuard) keyCodec() btypedb.Codec[string] {
	c := btypedb.StringCodec
	c.Decode = func(b []byte) (string, error) {
		g.loaded += int64(len(b)) + openRecordOverhead
		return string(b), nil
	}
	return c
}

func (g *openGuard) valueCodec() btypedb.Codec[[]byte] {
	c := btypedb.BytesCodec
	c.Decode = func(b []byte) ([]byte, error) {
		g.loaded += int64(len(b))
		g.records++
		if g.records >= openCheckRecords || g.loaded >= g.checkAt {
			if err := g.admit(); err != nil {
				return nil, err
			}
		}
		return bytes.Clone(b), nil
	}
	return c
}

// admit reads the heap, once per openCheckRecords or openCheckBytes of
// loading, and fails once it is over the limit.
//
// A reading over the limit is confirmed by running a collection and
// reading again. The collector counts everything allocated while it runs
// as live, and loading allocates constantly, so the running figure can
// sit a few percent above what is really held; a database that fits must
// not be refused over that. After a confirmation that comes out under
// the limit, the next one waits until another 1% of the limit has been
// loaded, so that a database hovering just below it does not run a full
// collection at every reading.
func (g *openGuard) admit() error {
	g.records = 0
	g.checkAt = g.loaded + openCheckBytes

	live, limit := g.read()
	if !memLimitSet(limit) || live <= limit || g.loaded < g.confirmAt {
		return nil
	}
	runtime.GC()
	if live, limit = g.read(); live <= limit {
		g.confirmAt = g.loaded + int64(limit/100)
		return nil
	}
	g.limit = limit
	return ErrOutOfMemory
}

func (g *openGuard) read() (live, limit uint64) {
	if g.sample != nil {
		return g.sample()
	}
	return runtimeMemSample(&g.samples)
}

// refusal is the error Open returns once admit has failed. Everything an
// operator needs goes in the message itself, as with loadCatalog's
// errors: it is likely to be read in the log of a process that did not
// start. It replaces btypedb's error, whose context (the record and
// offset being decoded) would suggest a damaged file.
func (g *openGuard) refusal(path string) error {
	const mib = 1 << 20
	size := ""
	if fi, err := os.Stat(path); err == nil {
		size = fmt.Sprintf(" of its %.1f MiB", float64(fi.Size())/mib)
	}
	return KindErr(1, fmt.Sprintf("out of memory opening %s: the process reached its memory limit "+
		"(GOMEMLIMIT, %.1f MiB) with %.1f MiB%s loaded. The file is unchanged. "+
		"Raise GOMEMLIMIT to open it; if much of it is deleted or overwritten data, "+
		"VACUUM (or Engine.Compact) once it is open lowers what the next open needs",
		path, float64(g.limit)/mib, float64(g.loaded)/mib, size), []error{ErrOutOfMemory})
}
