package bytdb

import "strings"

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

// reservedWords are Postgres's reserved keywords (the "reserved" and
// "reserved (can be function or type)" classes): the words quote_ident
// must quote even when they are otherwise plain.
var reservedWords = func() map[string]bool {
	m := map[string]bool{}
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
	for n > 0 && s[n]&0xC0 == 0x80 {
		n--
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
