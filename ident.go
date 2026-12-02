package bytdb

import (
	"strings"
	"unicode/utf8"

	"github.com/rohanthewiz/btypedb"
	"github.com/rohanthewiz/bytdb/tuple"
)

// QuoteIdent quotes an identifier the way Postgres's quote_ident does:
// only when it would not survive unquoted. That is anything but
// lowercase letters, digits, underscores and dollar signs (and not
// leading with a digit or dollar sign), or a reserved word.
//
// It lives in the engine, not the SQL layer, because the engine renders
// Postgres-worded messages too. A refused drop names its target and
// dependents the way Postgres's dependency report does ("cannot drop
// table "P 5" because ..."), and the SQL layer's catalog functions
// (pg_get_indexdef, pg_get_serial_sequence) quote with the same rule.
func QuoteIdent(s string) string {
	plain := s != "" && !reservedWords[s]
	for i := 0; plain && i < len(s); i++ {
		c := s[i]
		switch {
		case c >= 'a' && c <= 'z', c == '_':
		case (c >= '0' && c <= '9') || c == '$':
			plain = i > 0
		default:
			plain = false
		}
	}
	if plain {
		return s
	}
	return `"` + strings.ReplaceAll(s, `"`, `""`) + `"`
}

// reservedWords are the keywords quote_ident must quote even when they
// are otherwise plain: every class but the unreserved one. Those are
// the "reserved" and "reserved (can be function or type)" classes, and
// the column-name keywords ("unreserved (cannot be function or type)":
// int, time, position, overlay, values ...), which Postgres's
// quote_identifier quotes as well, so pg_catalog."overlay"(...) and a
// column named time print quoted. The column-name words were added in
// N-093, when pg_get_functiondef's text was checked against Postgres's.
// pg_get_keywords() lists the classes (catcode R, T, C).
var reservedWords = func() map[string]bool {
	m := map[string]bool{}
	for w := range strings.FieldsSeq(`between bigint bit boolean char character
		coalesce dec decimal exists extract float greatest grouping inout int
		integer interval json json_array json_arrayagg json_exists json_object
		json_objectagg json_query json_scalar json_serialize json_table
		json_value least merge_action national nchar none normalize nullif
		numeric out overlay position precision real row setof smallint
		substring time timestamp treat trim values varchar xmlattributes
		xmlconcat xmlelement xmlexists xmlforest xmlnamespaces xmlparse xmlpi
		xmlroot xmlserialize xmltable`) {
		m[w] = true
	}
	for w := range strings.FieldsSeq(`all analyse analyze and any array as asc
		asymmetric authorization binary both case cast check collate collation
		column concurrently constraint create cross current_catalog current_date
		current_role current_schema current_time current_timestamp current_user
		default deferrable desc distinct do else end except false fetch for
		foreign freeze from full grant group having ilike in initially inner
		intersect into is isnull join lateral leading left like limit localtime
		localtimestamp natural not notnull null offset on only or order outer
		overlaps placing primary references returning right select session_user
		similar some symmetric system_user table tablesample then to trailing
		true union unique user using variadic verbose when where window with`) {
		m[w] = true
	}
	return m
}()

// MaxIdentLen is Postgres's NAMEDATALEN - 1: the most bytes an
// identifier keeps. Postgres truncates longer ones, and builds its
// generated names (makeObjectName) to fit in this many bytes.
const MaxIdentLen = 63

// TruncateIdent clips s to MaxIdentLen bytes at a UTF-8 character
// boundary, as Postgres's truncate_identifier does with pg_mbcliplen: a
// multi-byte character that would straddle byte 63 is dropped whole,
// never split.
func TruncateIdent(s string) string {
	return s[:clipUTF8(s, MaxIdentLen)]
}

// clipUTF8 is the byte length of s's longest prefix of whole UTF-8
// characters that is at most n bytes (pg_mbcliplen).
func clipUTF8(s string, n int) int {
	if n >= len(s) {
		return len(s)
	}
	if n <= 0 {
		return 0
	}
	// s[n] is the first byte left out. If it continues a character
	// (10xxxxxx), that character started inside the prefix: back up to
	// its lead byte, so the prefix ends just before it.
	//
	// A character is at most four bytes, so its lead byte is at most
	// three back. Finding none there means s is not valid UTF-8 at the
	// cut (the SQL text is not validated, and since N-063 the lexer
	// clips every identifier it reads): with no character to keep whole,
	// cut at the byte limit rather than back up through the garbage,
	// possibly to an empty name.
	cut := n
	for back := 0; back < utf8.UTFMax-1 && n > 0 && s[n]&0xC0 == 0x80; back++ {
		n--
	}
	if s[n]&0xC0 == 0x80 {
		return cut
	}
	return n
}

// MakeObjectName builds a generated object name the way Postgres's
// makeObjectName does (N-063): name1_name2_label, where name2 is
// optional ("" stands for Postgres's NULL) and the whole fits in
// MaxIdentLen bytes. If it is too long, the longer of name1 and name2
// is shortened a byte at a time until the parts fit (then each is
// clipped back to a character boundary), and the label is always kept
// whole:
//
//	MakeObjectName("orders", "", "pkey")             orders_pkey
//	MakeObjectName("orders", "customer_id", "fkey")  orders_customer_id_fkey
//	MakeObjectName(<60 x "t">, "c", "key")           <57 x "t">_c_key (63 bytes)
//
// Each name is first truncated as Postgres's scanner would have
// truncated it (TruncateIdent), so a name bytdb stored longer than 63
// bytes still yields the name Postgres computes from the same DDL. A
// uniquifying number belongs in the label ("key1"), as Postgres's
// ChooseRelationName puts it, so the parts shrink to make room for it.
func MakeObjectName(name1, name2, label string) string {
	name1 = TruncateIdent(name1)
	name2 = TruncateIdent(name2)
	overhead := 0 // the label and the underscores
	if name2 != "" {
		overhead++
	}
	if label != "" {
		overhead += len(label) + 1
	}
	avail := MaxIdentLen - overhead
	n1, n2 := len(name1), len(name2)
	for n1+n2 > avail && n1+n2 > 0 {
		if n1 > n2 {
			n1--
		} else {
			n2--
		}
	}
	n1 = clipUTF8(name1, n1)
	n2 = clipUTF8(name2, n2)
	var b strings.Builder
	b.Grow(n1 + n2 + overhead)
	b.WriteString(name1[:n1])
	if name2 != "" {
		b.WriteByte('_')
		b.WriteString(name2[:n2])
	}
	if label != "" {
		b.WriteByte('_')
		b.WriteString(label)
	}
	return b.String()
}

// NameAddition joins column names with "_" for a generated name's
// middle part, as Postgres's ChooseIndexNameAddition (and the foreign
// key and constraint versions) do: each name truncated to MaxIdentLen,
// and no more names added once the join reaches NAMEDATALEN (64) bytes,
// since MakeObjectName could not keep them anyway.
func NameAddition(cols []string) string {
	var b strings.Builder
	for _, c := range cols {
		if b.Len() > 0 {
			b.WriteByte('_')
		}
		b.WriteString(TruncateIdent(c))
		if b.Len() >= MaxIdentLen+1 {
			break
		}
	}
	return b.String()
}

// minTruncatedLen is the fewest bytes a truncated identifier can keep:
// TruncateIdent cuts at byte 63 and then backs up to a character
// boundary, which loses at most three bytes (a four-byte UTF-8
// character straddling the cut). A name shorter than this is never the
// truncation of a longer one, so resolveIdent and the catalog lookups
// skip their fallback for it: everyday names pay nothing for N-063.
const minTruncatedLen = MaxIdentLen - 3

// resolveIdent finds which of n stored names an identifier refers to,
// returning its index or -1. nameAt(i) is the i-th stored name.
//
// Since N-063 the SQL lexer truncates identifiers to MaxIdentLen bytes,
// as Postgres's scanner does. bytdb used to store longer names whole,
// and such objects must stay reachable, or not even DROP or RENAME
// could name them. So a name resolves in three steps, each tried only
// when the one before found nothing:
//
//  1. Exact: the stored name equal to the identifier. Every name
//     created through SQL since N-063, and every short name, matches
//     here.
//  2. Truncated: the stored name equal to TruncateIdent(identifier).
//     The identifier is longer than 63 bytes only when it did not come
//     through the lexer (a Go API call, a string argument such as
//     nextval('...')); Postgres would truncate it, and so this does.
//  3. Legacy: the one stored name longer than 63 bytes whose
//     truncation equals the identifier's. This is the name bytdb
//     stored whole before N-063, reached by its 63-byte prefix.
//
// Step 3 must be unambiguous. Two legacy names that share their first
// 63 bytes cannot be told apart by any identifier the lexer produces,
// so neither resolves; the Go API, which passes names verbatim, still
// reaches each by its exact name (step 1), and can rename one apart.
//
//	stored:  orders, <70 x "a">         identifier          resolves to
//	         ─────────────────────────  ──────────────────  ─────────────
//	                                    orders              orders (1)
//	                                    <63 x "a">          <70 x "a"> (3)
//	                                    <80 x "a">          <70 x "a"> (3)
func resolveIdent(name string, n int, nameAt func(int) string) int {
	for i := 0; i < n; i++ {
		if nameAt(i) == name {
			return i
		}
	}
	return resolveTruncated(name, n, nameAt)
}

// resolveTruncated is resolveIdent's steps 2 and 3, for callers that
// have already searched for the exact name themselves (by a map, say).
func resolveTruncated(name string, n int, nameAt func(int) string) int {
	if len(name) < minTruncatedLen {
		return -1
	}
	key := TruncateIdent(name)
	legacy, legacies := -1, 0
	for i := 0; i < n; i++ {
		s := nameAt(i)
		if s == key {
			return i // step 2: the name Postgres would have stored
		}
		if len(s) > MaxIdentLen && TruncateIdent(s) == key {
			legacy = i
			legacies++
		}
	}
	if legacies != 1 {
		return -1 // none, or ambiguous
	}
	return legacy
}

// resolveCatalogName applies resolveIdent's rule over the catalog
// keyspaces in keys (tables, views, sequences: each func maps a name to
// its key). It returns the stored name and true, or "" and false. A name
// too short to be a truncation returns false at once, without a read:
// callers look the exact name up themselves first, so for everyday
// names this is only ever their miss path.
//
// The keyspaces are searched as one because tables, views and
// sequences share one namespace, as in Postgres. So an exact name in
// any of them wins (a view named exactly <63 bytes> is that view, even
// with a legacy table whose name begins with the same 63 bytes), and a
// truncated name that matches a legacy view and a legacy table at once
// is ambiguous, not "the table". A caller wanting one kind checks the
// returned name in its own keyspace.
//
// Step 3 does not scan the catalog. A key is tuple-encoded, and the
// encoding preserves string order, so every stored name that begins
// with the truncated form sorts in one run starting at that form's own
// key:
//
//	key(<63 x "a">)            <- Ascend starts here
//	key(<63 x "a"> + "b...")   legacy candidate
//	key(<63 x "a"> + "c...")   legacy candidate
//	key(<63 x "a"> + "~")      ...
//	key("ab...")               no longer has the prefix: stop
//
// The scan decodes each key's name and re-encodes it, so a key from
// the next keyspace over ends the run as well.
func resolveCatalogName(v kvView, name string, keys ...func(string) string) (string, bool) {
	if len(name) < minTruncatedLen {
		return "", false
	}
	for _, key := range keys {
		if v.Contains(key(name)) {
			return name, true // step 1, in whichever keyspace has it
		}
	}
	t := TruncateIdent(name)
	if t != name {
		for _, key := range keys {
			if v.Contains(key(t)) {
				return t, true // step 2
			}
		}
	}
	found, n := "", 0
	for _, key := range keys {
		for k := range v.Ascend(key(t)) {
			s, ok := catalogKeyName(k)
			if !ok || !strings.HasPrefix(s, t) || key(s) != k {
				break
			}
			if len(s) > MaxIdentLen && TruncateIdent(s) == t {
				found = s
				n++
			}
		}
	}
	if n != 1 {
		return "", false // none, or ambiguous
	}
	return found, true // step 3
}

// catalogKeyName decodes the name from a catalog key, which every
// keyspace resolveCatalogName searches lays out as (table ID, index
// ID, name).
func catalogKeyName(k string) (string, bool) {
	vals, err := tuple.Decode([]byte(k))
	if err != nil || len(vals) != 3 {
		return "", false
	}
	s, ok := vals[2].(string)
	return s, ok
}

// relKeys are the keyspaces of the relation namespace: tables, views
// and sequences.
var relKeys = []func(string) string{descKey, viewKey, sqlSeqKey}

// storedRelNameNow is storedRelName against the committed state, for
// the engine paths that work outside a transaction (the sequence
// allocator). It opens no snapshot for a name too short to be a
// truncation.
func (e *Engine) storedRelNameNow(name string) string {
	if len(name) < minTruncatedLen {
		return name
	}
	out := name
	e.kv.View(func(tx *btypedb.Tx[string, []byte]) error {
		out = storedRelName(tx, name)
		return nil
	})
	return out
}

// storedRelName is the name a relation is stored under: name itself
// when a table, view or sequence has it, else what resolveCatalogName
// finds, else name unchanged (the caller then reports it missing).
// Engine methods that compare the name with stored ones (a foreign
// key's RefTable, a child's name) resolve it with this first, so a
// legacy long-named table answers to its 63-byte prefix everywhere,
// not only where its descriptor is read.
func storedRelName(v kvView, name string) string {
	if s, ok := resolveCatalogName(v, name, relKeys...); ok {
		return s
	}
	return name
}
