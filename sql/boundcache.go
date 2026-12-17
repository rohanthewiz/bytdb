package sql

// boundcache.go: a concurrent memo with a size bound (NP-45), for
// values that are expensive to build and keyed by user data: compiled
// regexes (patCache, reOpCaches), LIKE matchers (likeCaches),
// Postgres-flavoured regexps (pgreCache), citext needles
// (ciNeedleCache), to_char templates (toCharTemplates), and decoded
// jsonb constants (jsonbDocCache, jsonbPathCache). Time zones moved to
// internal/tz's copy of this design, which timestamp input shares. The
// caches read on every row are keyed by strings: sync.Map hashes a
// struct key about 7x slower (see patCache).
//
// The cache has two generations, current and previous:
//
//	load(k):  current ── hit ──────────────────────────► value
//	             │ miss
//	          previous ── hit ── copy into current ──► value
//	             │ miss
//	          (caller builds the value and stores it in current)
//
//	current full: current becomes previous, a fresh map becomes current,
//	              and the old previous is dropped.
//
// An entry in use is copied forward on its first hit after a rotation,
// so a working set smaller than one generation stays cached however
// many one-off keys pass through. Keys used once age out after two
// rotations. This replaces patCache's old policy, which cleared every
// entry when the count reached its cap: a query with a data-driven
// pattern (WHERE a LIKE b) then forced every other query's constant
// patterns to recompile, repeatedly.
//
// Each generation is a sync.Map, whose reads take no lock (the hit path
// is the hot one), and the generation pointer is an atomic, so a reader
// never waits. A rotation is a compare-and-swap: of racing writers that
// fill a generation, one rotates and the others' entries land in the
// generation they read, now previous, which is still searched. The
// count can overshoot the bound by the number of concurrent writers,
// which is harmless.

import (
	"sync"
	"sync/atomic"
)

// boundedCache maps keys of type K to values with at most about 2*max
// entries. It is generic over the key so that a lookup converts the key
// to an interface only inside sync.Map's non-escaping Load: a key that
// passed through an `any` parameter on its way to the storing path
// (promotion) would escape, and every lookup would allocate a copy of a
// struct or string key. Only add, which stores, converts its own copy.
type boundedCache[K comparable] struct {
	max int64 // entries per generation
	cur atomic.Pointer[cacheGen]
}

// cacheGen is one generation: its entries, their count, and the
// generation it replaced (nil once that one is dropped).
type cacheGen struct {
	m    sync.Map
	n    atomic.Int64
	prev atomic.Pointer[cacheGen]
}

func newBoundedCache[K comparable](max int) *boundedCache[K] {
	c := &boundedCache[K]{max: int64(max)}
	c.cur.Store(&cacheGen{})
	return c
}

// load returns k's value, promoting it from the previous generation.
func (c *boundedCache[K]) load(k K) (any, bool) {
	g := c.cur.Load()
	if v, ok := g.m.Load(k); ok {
		return v, true
	}
	if p := g.prev.Load(); p != nil {
		if v, ok := p.m.Load(k); ok {
			c.add(g, k, v)
			return v, true
		}
	}
	return nil, false
}

// store records k's value in the current generation. When two callers
// race to build the same key, the first stored value is kept and
// returned, so every caller ends up holding the same value.
func (c *boundedCache[K]) store(k K, v any) any {
	return c.add(c.cur.Load(), k, v)
}

func (c *boundedCache[K]) add(g *cacheGen, k K, v any) any {
	if old, loaded := g.m.LoadOrStore(k, v); loaded {
		return old
	}
	if g.n.Add(1) >= c.max {
		ng := &cacheGen{}
		ng.prev.Store(g)
		if c.cur.CompareAndSwap(g, ng) {
			// g is now previous; the generation before it goes.
			g.prev.Store(nil)
		}
	}
	return v
}

// clear empties the cache (tests).
func (c *boundedCache[K]) clear() { c.cur.Store(&cacheGen{}) }

// size counts the entries in both generations (tests).
func (c *boundedCache[K]) size() int {
	g := c.cur.Load()
	n := 0
	count := func(m *sync.Map) {
		m.Range(func(any, any) bool { n++; return true })
	}
	count(&g.m)
	if p := g.prev.Load(); p != nil {
		count(&p.m)
	}
	return n
}
