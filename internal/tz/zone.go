// Package tz resolves time zone names the way Postgres does: the zone
// AT TIME ZONE and timezone() take, and the zone word that ends
// timestamp text ('2024-01-02 03:04 PST'). bytdb's root package
// (timestamp input) and its sql package (AT TIME ZONE) both use it; it
// is internal because neither can reach the other's unexported helpers.
//
// Postgres resolves a name in this order (datetime.c DecodeTimezoneName,
// then pg_tzset):
//
//  1. its abbreviation table (the timezone_abbreviations setting, whose
//     Default set is abbrevs.go), case-insensitively. 'PST' is a fixed
//     -08 and 'CET' a fixed +01 all year, summer included. A dynamic
//     abbreviation ('MSK') takes its offset from a tzdata zone's
//     history at the time in question.
//  2. the tzdata database ('America/New_York').
//  3. a POSIX TZ string ('UTC+3', '<+0330>-03:30',
//     'EST5EDT,M3.2.0,M11.1.0'), whose offsets count hours WEST of UTC.
//     A bare offset ('+05', '-08:00') is one with an empty name, so
//     '+05' is five hours west there.
//
// A Zone is the result, used in two directions:
//
//	OffsetAt(instant)  the offset in effect at an instant: AT TIME ZONE
//	                   on a timestamptz.
//	Instant(wall)      the instant a wall-clock time in the zone names:
//	                   timestamp text ending in a zone. A wall time that
//	                   a DST change skipped or repeated resolves as
//	                   Postgres resolves it (resolveWall).
//
// Postgres looks tzdata names up case-insensitively; Go's
// time.LoadLocation is case-sensitive wherever the file system is, so a
// miss falls back to a case-insensitive search of Go's tzdata sources
// (fold.go): 'america/new_york' loads on Linux as on macOS.
package tz

import (
	"encoding/binary"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/rohanthewiz/serr"
)

// Zone is a resolved time zone name. It is immutable once built and
// shared by every caller that names it.
type Zone struct {
	loc *time.Location // tzdata or POSIX rules; nil for a fixed offset
	off int            // the fixed offset, seconds east of UTC, when loc is nil
	// abbr is a dynamic abbreviation (upper case, as tzdata spells its
	// abbreviations), read in loc's history; uses are the transitions in
	// loc to a period named abbr, in time order.
	abbr string
	uses []abbrUse
	// named marks a zone loaded from tzdata, the only kind besides an
	// abbreviation that timestamp text may end in (ForInput).
	named bool
}

// abbrUse is a transition to a period named by a dynamic abbreviation:
// its instant (Unix seconds) and offset (seconds east of UTC).
type abbrUse struct {
	at  int64
	off int
}

// abbrev is one entry of the abbreviation table: a fixed offset
// (seconds east of UTC) or a dynamic abbreviation's tzdata zone.
type abbrev struct {
	off  int
	zone string
}

// errNotRecognized is Postgres's error for a name no step resolves
// (22023 on the wire, pgwire/errors.go).
func errNotRecognized(name string) error {
	return serr.New(`time zone "` + name + `" not recognized`)
}

// Lookup resolves an AT TIME ZONE name, through the cache.
//
// The cache matters per row (NP-45): time.LoadLocation reads and parses
// the zone's file on every call (Go caches only UTC and Local), about
// 12 µs, so AT TIME ZONE 'America/New_York' paid a file read per row. An
// offset such as '+05:30' was worse: LoadLocation first searches every
// zoneinfo source for a file of that name, the last being Go's embedded
// zoneinfo.zip, whose directory it reads and fails in, ~41 KB allocated
// per row. Timestamp text ending in a zone name paid the same per value
// (N-129). Only names that resolve are cached, so a bad name still
// errors through Load.
func Lookup(name string) (*Zone, error) {
	if z, ok := cache.load(name); ok {
		return z, nil
	}
	z, err := Load(name)
	if err != nil {
		return nil, err
	}
	return cache.store(name, z), nil
}

// Load is Lookup without the cache.
func Load(name string) (*Zone, error) {
	if z := abbrevZone(name); z != nil {
		return z, nil
	}
	// TZ_STRLEN_MAX: pg_tzset refuses a longer name outright.
	if len(name) > 255 {
		return nil, errNotRecognized(name)
	}
	// A leading ':' names a tzdata file and never a POSIX string, as in
	// tzcode's tzload ("':UTC'" is UTC there).
	file, posixOK := name, true
	if strings.HasPrefix(file, ":") {
		file, posixOK = file[1:], false
	}
	// "" and "Local" are Go's spellings of UTC and the process's zone;
	// Postgres knows neither, and neither does bytdb (every instant is
	// stored and shown in UTC).
	if file != "" && file != "Local" {
		if loc, err := time.LoadLocation(file); err == nil {
			return &Zone{loc: loc, named: true}, nil
		}
		// Postgres finds a tzdata name in any case ('america/new_york');
		// Go only where the file system ignores case (fold.go, N-151).
		if canon, data, ok := foldZone(file); ok {
			if loc, err := time.LoadLocationFromTZData(canon, data); err == nil {
				return &Zone{loc: loc, named: true}, nil
			}
		}
	}
	if posixOK {
		if z, ok := parsePOSIX(name); ok {
			return z, nil
		}
	}
	return nil, errNotRecognized(name)
}

// ForInput resolves the zone word that ends timestamp text: an
// abbreviation, or a tzdata name containing '/'. It returns nil for
// anything else. A POSIX string or bare offset is not tried, because in
// timestamp text '+05' is the ISO offset five hours EAST, which the
// timestamp layouts read themselves.
func ForInput(word string) *Zone {
	if z := abbrevZone(word); z != nil {
		return z
	}
	if strings.IndexByte(word, '/') < 0 {
		return nil
	}
	if z, err := Lookup(word); err == nil && z.named {
		return z
	}
	return nil
}

// OffsetAt returns the offset, in seconds east of UTC, in effect at the
// instant sec (Unix seconds).
func (z *Zone) OffsetAt(sec int64) int {
	if z.loc == nil {
		return z.off
	}
	if z.abbr != "" {
		if off, ok := z.abbrOffset(sec); ok {
			return off
		}
		// An abbreviation the zone never used: Postgres takes the
		// instant's local time in the zone and resolves it back
		// (DetermineTimeZoneAbbrevOffsetTS), which is the zone's offset
		// except in a repeated hour, where the later reading wins.
		_, off := z.resolveWall(sec + int64(z.zoneOffset(sec)))
		return off
	}
	return z.zoneOffset(sec)
}

// Instant returns the instant (Unix seconds) that the wall-clock time
// wall names in this zone, wall being the clock's fields read as if UTC
// (time.Date(..., time.UTC).Unix()).
func (z *Zone) Instant(wall int64) int64 {
	if z.loc == nil {
		return wall - int64(z.off)
	}
	t, _ := z.resolveWall(wall)
	if z.abbr != "" {
		// DetermineTimeZoneAbbrevOffset: the zone's reading of the wall
		// time is only the probe; the abbreviation's own meaning then
		// gives the offset.
		if off, ok := z.abbrOffset(t); ok {
			return wall - int64(off)
		}
	}
	return t
}

// zoneOffset is loc's offset at the instant sec.
func (z *Zone) zoneOffset(sec int64) int {
	_, off := time.Unix(sec, 0).In(z.loc).Zone()
	return off
}

// resolveWall ports Postgres's DetermineTimeZoneOffsetInternal: the
// instant for wall-clock time wall in loc, and the offset used.
//
// Go's time.Date leaves the choice unspecified when the wall time falls
// in a DST gap or overlap (it gave 05:30Z for New York's repeated
// 01:30, and 06:30Z for its skipped 02:30). Postgres finds the first
// transition after wall minus a day and forms both readings:
//
//	beforetime = wall - offset before the transition
//	aftertime  = wall - offset after it
//
// If both fall on the same side of the transition, that side's reading
// is the only valid one. Otherwise the wall time was skipped (spring
// forward: neither reading is valid) or repeated (fall back: both are),
// and the later instant wins: the offset from before the transition in
// a gap ('2024-03-10 02:30 America/New_York' is 07:30Z, shown as 03:30
// EDT), from after it in an overlap (01:30 on 2024-11-03 is 06:30Z,
// EST). Postgres states the rule that way rather than as "prefer
// standard time", because some transitions change standard time itself
// (Europe/Moscow, October 2014).
func (z *Zone) resolveWall(wall int64) (int64, int) {
	prev := time.Unix(wall-86400, 0).In(z.loc)
	_, before := prev.Zone()
	var boundary int64
	after := before
	// The next transition. Past its last stored transition Go computes
	// zone bounds from the zone's rule string, and there it reports the
	// start of the next year as a bound where nothing changes. Postgres
	// sees only real transitions, so a bound that keeps the offset is
	// skipped while it lies before wall plus a day (the window Postgres
	// relies on: no two transitions within 48 hours).
	for {
		end, ok := nextBound(prev)
		if !ok {
			return wall - int64(before), before // no later transition
		}
		boundary = end.Unix()
		_, after = end.In(z.loc).Zone()
		if after != before || boundary > wall+86400 {
			break
		}
		prev = end.In(z.loc)
	}
	bt, at := wall-int64(before), wall-int64(after)
	switch {
	case bt < boundary && at < boundary:
		return bt, before
	case bt >= boundary && at >= boundary:
		return at, after
	case bt > at:
		return bt, before
	}
	return at, after
}

// nextBound returns the end of the zone period t is in (t.ZoneBounds),
// or false when the period never ends. Past a zone's stored transitions
// Go derives bounds from its rule string, and after the year's last
// transition it reports the year's start plus 365 days: in a leap year
// that is December 31, which can be t itself, and a walk from there
// would never advance. Such a bound changes nothing (the walks skip it),
// so a day past t stands in for it.
func nextBound(t time.Time) (time.Time, bool) {
	_, end := t.ZoneBounds()
	if end.IsZero() {
		return end, false
	}
	if !end.After(t) {
		end = t.Add(24 * time.Hour)
	}
	return end, true
}

// abbrOffset ports pg_interpret_timezone_abbrev: the abbreviation's
// offset in its zone at the instant sec. That is the latest period
// named abbr that began at or before sec; failing that, the first one
// after it. ok is false when the zone never used the name, as with
// abbreviations tzdata has since replaced with numeric ones ('IRKT',
// now '+08').
func (z *Zone) abbrOffset(sec int64) (int, bool) {
	i := sort.Search(len(z.uses), func(i int) bool { return z.uses[i].at > sec })
	switch {
	case i > 0:
		return z.uses[i-1].off, true
	case len(z.uses) > 0:
		return z.uses[0].off, true
	}
	return 0, false
}

// usesHorizon bounds the walk over a zone's transitions for a dynamic
// abbreviation (2100-01-01). Postgres's own list ends where its compiled
// tzdata does; a later instant reads the latest use before the bound.
const usesHorizon = 4102444800

// abbrUses lists the transitions in loc to a period named abbr. The
// zone in effect before the first transition is not one: Postgres
// searches only the transition list.
func abbrUses(loc *time.Location, abbr string) []abbrUse {
	var uses []abbrUse
	t := time.Unix(-1<<40, 0).In(loc) // before every zone's first transition
	name, off := t.Zone()
	for {
		end, ok := nextBound(t)
		if !ok || end.Unix() >= usesHorizon {
			return uses
		}
		t = end.In(loc)
		n, o := t.Zone()
		// A bound where nothing changes (see resolveWall) is no
		// transition.
		if n != name || o != off {
			if n == abbr {
				uses = append(uses, abbrUse{at: end.Unix(), off: o})
			}
			name, off = n, o
		}
	}
}

// abbrevSlot holds one abbreviation's Zone, built on first use: a
// dynamic one loads its tzdata zone and walks its history, which no
// program should pay for abbreviations it never names.
type abbrevSlot struct {
	def  abbrev
	abbr string // upper case
	once sync.Once
	z    *Zone // nil when a dynamic abbreviation's zone is missing
}

// abbrevSlots indexes the slots by lower-case abbreviation.
var abbrevSlots = func() map[string]*abbrevSlot {
	m := make(map[string]*abbrevSlot, len(pgAbbrevs))
	for k, v := range pgAbbrevs {
		m[k] = &abbrevSlot{def: v, abbr: strings.ToUpper(k)}
	}
	return m
}()

// abbrevZone returns name's Zone when it is an abbreviation, matched
// case-insensitively as Postgres downcases it. It lowers the name into
// a stack buffer so the per-value lookup allocates nothing.
func abbrevZone(name string) *Zone {
	var buf [8]byte // the longest abbreviation has 6 letters
	if len(name) > len(buf) || name == "" {
		return nil
	}
	for i := 0; i < len(name); i++ {
		c := name[i]
		if 'A' <= c && c <= 'Z' {
			c += 'a' - 'A'
		}
		buf[i] = c
	}
	s := abbrevSlots[string(buf[:len(name)])]
	if s == nil {
		return nil
	}
	s.once.Do(func() {
		if s.def.zone == "" {
			s.z = &Zone{off: s.def.off}
			return
		}
		// A dynamic abbreviation whose zone this system lacks resolves
		// as no abbreviation; Postgres refuses to load such a set.
		if loc, err := time.LoadLocation(s.def.zone); err == nil {
			s.z = &Zone{loc: loc, abbr: s.abbr, uses: abbrUses(loc, s.abbr)}
		}
	})
	return s.z
}

// --- POSIX TZ strings ---

// parsePOSIX reads a POSIX TZ string with the grammar and limits of
// Postgres's tzparse (src/timezone/localtime.c):
//
//	std offset [dst [offset] [,rule,rule]]
//
//	name    <anything but '>'>, or a run of characters other than
//	        digits, ',', '+' and '-'. std may be empty ('+05', '<>5');
//	        dst may not.
//	offset  [+-]hh[:mm[:ss]], hh 0-167, mm 0-59, ss 0-60; positive WEST.
//	        dst's defaults to an hour east of std's.
//	rule    Jn (1-365), n (0-365) or Mm.w.d (1-12, 1-5, 0-6), then an
//	        optional /offset (default 02:00). Without rules a dst zone
//	        follows the US rules, ",M3.2.0,M11.1.0" (TZDEFRULESTRING).
//
// A string without dst is a fixed offset. One with dst becomes a
// time.Location whose rule string Go evaluates (posixLocation), written
// back from the parsed numbers so Go reads exactly what was validated:
// Go's own parser wants names of three letters or more and seconds up
// to 59, where Postgres takes 'A+3' and ':60'.
func parsePOSIX(s string) (*Zone, bool) {
	p := posixParser{s: s}
	if _, ok := p.name(); !ok || p.done() {
		return nil, false // no offset ('XYZ')
	}
	std, ok := p.offset()
	if !ok {
		return nil, false
	}
	if p.done() {
		return &Zone{off: -std}, true
	}
	if n, ok := p.name(); !ok || n == 0 {
		return nil, false
	}
	dst := std - 3600
	if !p.done() && p.peek() != ',' {
		if dst, ok = p.offset(); !ok {
			return nil, false
		}
	}
	rules := ",M3.2.0,M11.1.0"
	if !p.done() {
		var b strings.Builder
		for range 2 {
			if p.peek() != ',' {
				return nil, false
			}
			p.i++
			r, ok := p.rule()
			if !ok {
				return nil, false
			}
			b.WriteByte(',')
			b.WriteString(r)
		}
		if !p.done() {
			return nil, false
		}
		rules = b.String()
	}
	loc, err := posixLocation(s, -std, "<S>"+posixOffset(std)+"<D>"+posixOffset(dst)+rules)
	if err != nil {
		return nil, false
	}
	return &Zone{loc: loc}, true
}

// posixParser walks a POSIX TZ string.
type posixParser struct {
	s string
	i int
}

func (p *posixParser) done() bool { return p.i >= len(p.s) }

func (p *posixParser) peek() byte {
	if p.done() {
		return 0
	}
	return p.s[p.i]
}

// name consumes a zone name (getqzname or getzname) and returns its
// length; ok is false for an unterminated <...>.
func (p *posixParser) name() (int, bool) {
	if p.peek() == '<' {
		end := strings.IndexByte(p.s[p.i+1:], '>')
		if end < 0 {
			return 0, false
		}
		p.i += end + 2
		return end, true
	}
	start := p.i
	for !p.done() {
		c := p.s[p.i]
		if ('0' <= c && c <= '9') || c == ',' || c == '+' || c == '-' {
			break
		}
		p.i++
	}
	return p.i - start, true
}

// num reads a decimal number in [lo, hi] (getnum: at least one digit).
func (p *posixParser) num(lo, hi int) (int, bool) {
	start, n := p.i, 0
	for !p.done() && '0' <= p.s[p.i] && p.s[p.i] <= '9' {
		n = n*10 + int(p.s[p.i]-'0')
		if n > hi {
			return 0, false
		}
		p.i++
	}
	return n, p.i > start && n >= lo
}

// offset reads [+-]hh[:mm[:ss]] (getoffset and getsecs) in seconds.
func (p *posixParser) offset() (int, bool) {
	neg := false
	switch p.peek() {
	case '-':
		neg = true
		p.i++
	case '+':
		p.i++
	}
	h, ok := p.num(0, 24*7-1)
	if !ok {
		return 0, false
	}
	secs := h * 3600
	if p.peek() == ':' {
		p.i++
		m, ok := p.num(0, 59)
		if !ok {
			return 0, false
		}
		secs += m * 60
		if p.peek() == ':' {
			p.i++
			s, ok := p.num(0, 60) // 60 allows a leap second
			if !ok {
				return 0, false
			}
			secs += s
		}
	}
	if neg {
		secs = -secs
	}
	return secs, true
}

// rule reads one transition rule (getrule) and returns it re-spelled
// for Go's parser, its time always explicit.
func (p *posixParser) rule() (string, bool) {
	var date string
	switch c := p.peek(); {
	case c == 'J':
		p.i++
		n, ok := p.num(1, 365)
		if !ok {
			return "", false
		}
		date = "J" + strconv.Itoa(n)
	case c == 'M':
		p.i++
		m, ok := p.num(1, 12)
		if !ok || p.peek() != '.' {
			return "", false
		}
		p.i++
		w, ok := p.num(1, 5)
		if !ok || p.peek() != '.' {
			return "", false
		}
		p.i++
		d, ok := p.num(0, 6)
		if !ok {
			return "", false
		}
		date = "M" + strconv.Itoa(m) + "." + strconv.Itoa(w) + "." + strconv.Itoa(d)
	case '0' <= c && c <= '9':
		n, ok := p.num(0, 365)
		if !ok {
			return "", false
		}
		date = strconv.Itoa(n)
	default:
		return "", false
	}
	at := 2 * 3600
	if p.peek() == '/' {
		p.i++
		var ok bool
		if at, ok = p.offset(); !ok {
			return "", false
		}
	}
	return date + "/" + posixOffset(at), true
}

// posixOffset spells seconds as [-]h:mm:ss, normalizing a ':60' second
// into the minute (at most 168 hours, which Go's parser accepts).
func posixOffset(secs int) string {
	sign := ""
	if secs < 0 {
		sign, secs = "-", -secs
	}
	h, m, s := secs/3600, secs/60%60, secs%60
	return sign + strconv.Itoa(h) + ":" + pad2(m) + ":" + pad2(s)
}

func pad2(n int) string {
	if n < 10 {
		return "0" + strconv.Itoa(n)
	}
	return strconv.Itoa(n)
}

// posixLocation builds a time.Location that follows a POSIX rule string.
// Go evaluates such a string only as a TZif file's footer (the rule for
// times past the file's last transition) and offers no constructor for
// one, so this writes a minimal TZif file (RFC 8536): version 2, no
// transitions, one local time type (the standard offset, east), and the
// footer. Go gives a file without transitions a transition at the
// beginning of time, and from it every instant is past the last
// transition, so the footer decides every offset.
//
//	"TZif" '2' [15]0  counts: isut 0, isstd 0, leap 0, time 0, type 1, char 2
//	type: utoff int32, isdst 0, desigidx 0   designation: "S\0"
//	(the same again: the 64-bit block, which Go reads after skipping the
//	32-bit one)
//	"\n" rule "\n"
func posixLocation(name string, stdEast int, rule string) (*time.Location, error) {
	var b []byte
	for range 2 {
		b = append(b, "TZif2"...)
		b = append(b, make([]byte, 15)...)
		for _, n := range []uint32{0, 0, 0, 0, 1, 2} {
			b = binary.BigEndian.AppendUint32(b, n)
		}
		b = binary.BigEndian.AppendUint32(b, uint32(int32(stdEast)))
		b = append(b, 0, 0, 'S', 0)
	}
	b = append(b, '\n')
	b = append(b, rule...)
	b = append(b, '\n')
	return time.LoadLocationFromTZData(name, b)
}

// --- cache ---

// cache memoizes Lookup by the name as written. It has the design of
// the sql package's boundedCache (sql/boundcache.go), cut down to
// string keys: two generations of sync.Map (lock-free reads, the hot
// path), an entry promoted to the current generation on its first hit
// after a rotation, and a rotation when the current one fills. The bound
// (two generations of 256: about 600 IANA names exist, offsets and case
// variants add more) keeps a data-driven zone column from pinning every
// distinct text it holds.
var cache = newZoneCache(256)

type zoneCache struct {
	max int64
	cur atomic.Pointer[zoneGen]
}

type zoneGen struct {
	m    sync.Map
	n    atomic.Int64
	prev atomic.Pointer[zoneGen]
}

func newZoneCache(max int) *zoneCache {
	c := &zoneCache{max: int64(max)}
	c.cur.Store(&zoneGen{})
	return c
}

func (c *zoneCache) load(k string) (*Zone, bool) {
	g := c.cur.Load()
	if v, ok := g.m.Load(k); ok {
		return v.(*Zone), true
	}
	if p := g.prev.Load(); p != nil {
		if v, ok := p.m.Load(k); ok {
			return c.add(g, k, v.(*Zone)), true
		}
	}
	return nil, false
}

// store records k's zone; of two callers racing to build the same key,
// both end up holding the first one stored.
func (c *zoneCache) store(k string, z *Zone) *Zone { return c.add(c.cur.Load(), k, z) }

func (c *zoneCache) add(g *zoneGen, k string, z *Zone) *Zone {
	if old, loaded := g.m.LoadOrStore(k, z); loaded {
		return old.(*Zone)
	}
	if g.n.Add(1) >= c.max {
		ng := &zoneGen{}
		ng.prev.Store(g)
		if c.cur.CompareAndSwap(g, ng) {
			g.prev.Store(nil) // g is now previous; the one before it goes
		}
	}
	return z
}
