package sql

// desccache.go: what DML derives from a table's descriptor, kept per
// descriptor (NP-46): its CHECK constraints parsed and typed, and its
// column defaults parsed and coerced.
//
// A descriptor stores both as text: each check's expression source and
// each default's literal. Every INSERT and UPDATE parsed and typed the
// checks again (tableChecks: 1.5 µs and 39 allocations for three
// checks) and every INSERT parsed the defaults again (columnDefaults:
// 0.5 µs and 21 allocations for six), about 12% of a prepared
// single-row insert's time and half its allocations.
//
// The key is the *bytdb.TableDesc itself. A descriptor the engine
// serves (TableShared) is immutable: DDL clones it and publishes a new
// one, so a changed table arrives as a new pointer and misses. The
// pointer cannot be reused for another descriptor while its entry
// exists, because the cache holds it. Only descriptors the engine
// serves may be looked up here: a clone that DDL is still editing
// (ALTER COLUMN TYPE's newDesc) would be cached in its unfinished
// state, so those paths call tableChecks and columnDefaults directly.
//
//	derivedFor(desc) ── boundedCache[*TableDesc] ──► *descDerived
//	                                                  ├ checks   (sync.Once)
//	                                                  └ defaults (sync.Once)
//
// Each part is built on first use, under its own sync.Once, so a
// table read only by INSERTs never builds what UPDATE ... SET col =
// DEFAULT needs, and racing statements build a part once. A build error
// is kept as well: it comes from the stored text, which the same
// descriptor always holds, so every statement reports it.
//
// Sharing is safe because evaluation never writes to an expression
// tree: per-statement state (the column memo, subquery results) lives
// in the statement's exEnv and scope, the property the parse cache and
// concurrent Stmt executions rely on (TestNP46CachedChecksStayPristine).
//
// The cache is process-wide and bounded (boundcache.go): 256
// descriptors per generation, so at most about 512 are held, old
// versions included, until they age out.

import (
	"slices"
	"sync"
	"time"

	"github.com/rohanthewiz/bytdb"
)

// descDerivedOn switches the cache off for tests, which compare the
// cached path with the per-statement one.
var descDerivedOn = true

var descDerivedCache = newBoundedCache[*bytdb.TableDesc](256)

// descDerived is what DML derives from one descriptor.
type descDerived struct {
	checksOnce sync.Once
	checks     []namedCheck
	checksErr  error

	defaultsOnce sync.Once
	defaults     []any // insert-ready values, shared: never written
	perStmt      []int // ordinals whose value each statement builds itself
	defaultsErr  error
}

// derivedFor returns desc's entry, creating an empty one on a miss.
// A pointer key hashes as one word, unlike the struct keys
// boundcache.go warns about.
func derivedFor(desc *bytdb.TableDesc) *descDerived {
	if v, ok := descDerivedCache.load(desc); ok {
		return v.(*descDerived)
	}
	return descDerivedCache.store(desc, &descDerived{}).(*descDerived)
}

// cachedChecks is tableChecks for a descriptor the engine serves. The
// slice and its trees are shared by every statement on the descriptor:
// callers only read them.
func cachedChecks(desc *bytdb.TableDesc) ([]namedCheck, error) {
	if len(desc.Checks) == 0 {
		return nil, nil
	}
	if !descDerivedOn {
		return tableChecks(desc)
	}
	dd := derivedFor(desc)
	dd.checksOnce.Do(func() { dd.checks, dd.checksErr = tableChecks(desc) })
	return dd.checks, dd.checksErr
}

// cachedDefaults is columnDefaults for a descriptor the engine serves.
//
// A literal default is the same value for every statement, so it is
// coerced once and shared. Two kinds are built per statement, exactly
// as columnDefaults builds them:
//   - now() and current_date, which take the statement's clock (one
//     instant shared by the statement's rows, see columnDefaults);
//   - a value whose Go type the engine or a caller could write through
//     (a []byte), which must not be shared. shareableDefault lists
//     the types that are immutable; anything else lands here. Today no
//     literal default produces one, but the rule does not depend on
//     that.
//
// With nothing to build per statement, the shared slice itself is
// returned; its callers (resolveDefaultMarkers, resolveSetDefaults)
// only read it. Otherwise it is copied and the copy filled in.
func cachedDefaults(desc *bytdb.TableDesc) ([]any, error) {
	if !descDerivedOn {
		return columnDefaults(desc)
	}
	dd := derivedFor(desc)
	dd.defaultsOnce.Do(func() { dd.buildDefaults(desc) })
	if dd.defaultsErr != nil {
		return nil, dd.defaultsErr
	}
	if len(dd.perStmt) == 0 {
		return dd.defaults, nil
	}
	out := slices.Clone(dd.defaults)
	now := time.Now().UTC()
	for _, i := range dd.perStmt {
		v, err := columnDefault(&desc.Columns[i], now)
		if err != nil {
			return nil, err
		}
		out[i] = v
	}
	return out, nil
}

// buildDefaults fills the shared defaults and the per-statement list.
func (dd *descDerived) buildDefaults(desc *bytdb.TableDesc) {
	vals := make([]any, len(desc.Columns))
	for i := range desc.Columns {
		c := &desc.Columns[i]
		switch c.Default {
		case "":
			continue
		case string(DefaultNow), string(DefaultCurrentDate):
			dd.perStmt = append(dd.perStmt, i)
			continue
		}
		// The clock argument is unused for every other kind of default.
		v, err := columnDefault(c, time.Time{})
		if err != nil {
			dd.defaultsErr = err
			return
		}
		if !shareableDefault(v) {
			dd.perStmt = append(dd.perStmt, i)
			continue
		}
		vals[i] = v
	}
	dd.defaults = vals
}

// shareableDefault reports whether a coerced default value is immutable,
// so one value may be handed to every statement. The numeric, string
// and interval types are values or immutable (Decimal's wide
// coefficient is never mutated once the value exists), and the
// gen_random_uuid marker is an expression node, which evaluation never
// writes. A []byte (uuid, bytea) or any type not listed is not shared.
func shareableDefault(v any) bool {
	switch v.(type) {
	case nil, int64, float64, bool, string, time.Time,
		bytdb.Decimal, bytdb.JSONB, bytdb.CIText, bytdb.Interval, *ExFunc:
		return true
	}
	return false
}
