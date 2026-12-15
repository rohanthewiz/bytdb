package sql

// parsecache.go: a bounded cache of parsed statements keyed by SQL
// text (deep-look D-40 step 4; lock-free since NP-46).
//
// Every unprepared statement — DB.Exec, a Session's statement, each
// statement of a wire simple-protocol query, each wire Parse message
// (unnamed statements are re-parsed per execution by most drivers) —
// lexed and parsed its text from scratch, about 29% of an unprepared
// point read. Applications send the same few texts over and over, so
// the parsed tree is kept and shared.
//
// Sharing is sound because execution never writes to a parsed tree:
// parameters bind into a copy (bindParams), typing rebuilds only the
// nodes it changes (typeStatement), and every per-execution cache lives
// in the execution's own memo — the same property a prepared Stmt,
// executed concurrently, already relies on. TestParseCacheTreesStayPristine
// checks it for the statement kinds cached here; DDL, transaction
// control and the rest are cheap to parse, rarely repeated in a hot
// loop, and not cached.
//
// Concurrency (NP-46): a hit takes no lock and writes no shared
// memory. The cache used to be an LRU list behind a sync.Mutex, so
// every hit locked it and moved its entry to the front: every
// statement of every session serialized on one lock, and the lock's
// word and the list's head bounced between cores. With 8 goroutines
// reading one hot text, a hit cost 95 ns. It is now a boundedCache
// (boundcache.go), whose hits are a sync.Map read: an atomic load and
// a map lookup. The plan proposed an RWMutex with a clock bit, but
// RLock is itself an atomic add on one shared word, the cost NP-40
// removed from the engine's descriptor cache.
//
// Eviction changes with it, from least recently used to two
// generations: a full generation of parseCacheSize entries becomes the
// previous one, and an entry hit there is copied forward. A working
// set of up to parseCacheSize texts stays cached however many one-off
// texts pass through, as with the LRU, and a text unused for two
// generations is dropped. At most about twice parseCacheSize trees
// are held, against parseCacheSize before.

import "strings"

// parseCacheSize bounds the number of cached statements per generation
// (see above) for each DB, shared by its sessions. maxCachedQueryLen
// keeps one giant generated query (a 10,000-row INSERT) from pinning
// megabytes of tree for nothing: a text that long is rarely sent twice.
const (
	parseCacheSize    = 512
	maxCachedQueryLen = 8 << 10
)

type parseCache struct {
	c *boundedCache[string] // query text -> *parseEntry
}

type parseEntry struct {
	st      Statement
	notices []string // the lexer's, raised again on every hit (see parse)
}

func newParseCache() *parseCache {
	return &parseCache{c: newBoundedCache[string](parseCacheSize)}
}

// parse returns query's parsed statement and the lexer's notices (an
// identifier truncated, N-063), from the cache when it holds them. A
// nil cache parses every time. Parse errors are not cached.
//
// A hit returns the notices the first parse raised. Postgres lexes
// every statement it receives, so it raises a truncation NOTICE each
// time the text is sent; returning them from the cache does the same
// without lexing again. The slice is shared and must not be modified.
//
// Two sessions that miss on one text together both parse it, and the
// first to store wins: both return that entry, so a cached text always
// yields one shared tree.
func (c *parseCache) parse(query string) (Statement, []string, error) {
	if c == nil || len(query) > maxCachedQueryLen {
		return parseNoticed(query)
	}
	if v, ok := c.c.load(query); ok {
		ent := v.(*parseEntry)
		return ent.st, ent.notices, nil
	}
	st, notices, err := parseNoticed(query)
	if err != nil || !cacheableStatement(st) {
		return st, notices, err
	}
	ent := c.c.store(query, &parseEntry{st: st, notices: notices}).(*parseEntry)
	return ent.st, ent.notices, nil
}

// get returns query's cached entry without parsing (tests).
func (c *parseCache) get(query string) (*parseEntry, bool) {
	v, ok := c.c.load(query)
	if !ok {
		return nil, false
	}
	return v.(*parseEntry), true
}

// cacheableStatement reports whether a statement kind may be shared
// across executions from the cache: the DML and query kinds, whose
// trees execution is checked never to modify.
func cacheableStatement(st Statement) bool {
	switch st.(type) {
	case *Select, *Insert, *Update, *Delete:
		return true
	}
	return false
}

// parse parses query through the DB's statement cache, returning the
// lexer's notices with the tree.
func (d *DB) parse(query string) (Statement, []string, error) {
	return d.parses.parse(query)
}

// withNotices puts a statement's parse-time notices (identifiers the
// lexer truncated) ahead of the notice its execution raised, as
// Postgres sends them: the scanner's NOTICEs come before anything the
// statement itself reports. Result.Notice holds lines joined by "\n",
// which wire servers send as one NoticeResponse each.
func withNotices(res *Result, notices []string) *Result {
	if res == nil || len(notices) == 0 {
		return res
	}
	lines := strings.Join(notices, "\n")
	if res.Notice != "" {
		lines += "\n" + res.Notice
	}
	res.Notice = lines
	return res
}
