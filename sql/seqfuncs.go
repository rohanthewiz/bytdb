package sql

// seqfuncs.go: lastval() and currval(), the session-scoped sequence
// readbacks some drivers probe after an insert. bytdb has no
// user-visible sequences; identity columns are what draw values, so
// each draw records under the column's implied sequence name —
// table_column_seq, the same name information_schema.columns reports
// in column_default. As in Postgres, the readbacks survive a rolled-
// back block: nextval state is session-local, not transactional.

import (
	"strings"
	"sync"

	"github.com/rohanthewiz/bytdb"
	"github.com/rohanthewiz/serr"
)

// seqSession is one session's sequence-function state. Each Session
// owns one; a bare DB acts as a single session. The mutex covers the
// bare-DB case, where Exec may run from many goroutines.
type seqSession struct {
	mu   sync.Mutex
	last int64
	ok   bool
	curr map[string]int64
}

// reset forgets every draw, as DISCARD SEQUENCES (and DISCARD ALL)
// do: lastval() and currval() then error until the next nextval().
func (s *seqSession) reset() {
	if s == nil {
		return
	}
	s.mu.Lock()
	s.last, s.ok, s.curr = 0, false, nil
	s.mu.Unlock()
}

// used reports whether the session has drawn a value since its last
// reset, so a pool's Session.Reset can skip the reset when it has not.
func (s *seqSession) used() bool {
	if s == nil {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.ok || len(s.curr) > 0
}

// record notes one identity draw under its implied sequence name.
func (s *seqSession) record(name string, v int64) {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.last, s.ok = v, true
	if s.curr == nil {
		s.curr = map[string]int64{}
	}
	s.curr[name] = v
}

// lastval is the most recent identity value drawn in this session,
// with Postgres's wording (SQLSTATE 55000 over the wire) before the
// first draw.
func (s *seqSession) lastval() (any, error) {
	if s == nil {
		return nil, serr.New("lastval is not yet defined in this session")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.ok {
		return nil, serr.New("lastval is not yet defined in this session")
	}
	return s.last, nil
}

// currval is the most recent value this session drew for the named
// sequence. A name nothing has drawn from reports "not yet defined"
// whether or not the sequence exists — sequences are implied by
// identity columns here, not cataloged objects to look up.
func (s *seqSession) currval(name string) (any, error) {
	if s != nil {
		s.mu.Lock()
		defer s.mu.Unlock()
		if v, ok := s.curr[name]; ok {
			return v, nil
		}
	}
	return nil, serr.New(`currval of sequence "` + name + `" is not yet defined in this session`)
}

// identitySeqName is the implied sequence name of an identity column,
// matching the nextval('...') default information_schema reports.
func identitySeqName(table, column string) string {
	// Postgres's ChooseRelationName(table, column, "seq"), shortened to
	// 63 bytes by makeObjectName's rule (N-063).
	return bytdb.MakeObjectName(table, column, "seq")
}

// identityBySeqName resolves an implied identity sequence name (with an
// optional public. qualifier) to its table and column. A real sequence
// of that name wins, so ok is false when one exists. The scan walks the
// catalog, which only setval and pg_get_serial_sequence-style lookups
// pay for.
func identityBySeqName(e *bytdb.Engine, name string) (table, column string, ok bool) {
	// A name given as a string is truncated as the lexer truncates an
	// identifier (N-063), the way Postgres reads one in nextval('...');
	// the implied names it is compared with already fit in 63 bytes.
	name = bytdb.TruncateIdent(strings.TrimPrefix(name, "public."))
	if !strings.HasSuffix(name, "_seq") || e.Sequence(name) != nil {
		return "", "", false
	}
	for _, tn := range e.Tables() {
		// A cheap filter: a generated name starts with its table's name,
		// or (N-063) with a prefix of it when makeObjectName shortened a
		// long one, so the first byte must match.
		if tn == "" || name[0] != tn[0] {
			continue
		}
		desc := e.TableShared(tn)
		if desc == nil {
			continue
		}
		for _, c := range desc.Columns {
			if c.Identity && identitySeqName(tn, c.Name) == name {
				return tn, c.Name, true
			}
		}
	}
	return "", "", false
}
