package pgwire

// Tests behind N-120: an extended-protocol Describe 'P' of a statement
// the client was never told a shape for is answered by the portal's own
// Execute, with the shape the execution produced. A DDL committing
// between Describe and Execute (ALTER TABLE ADD COLUMN under SELECT *)
// no longer refuses the statement with 0A000, and the rows still match
// the description they go out under.
//
// Most tests drive the message handlers directly (np49Conn), so the DDL
// lands deterministically between Describe and Execute, which no
// network test can arrange. TestN120OwedAnsweredBeforeOtherMessages goes
// over a socket, because the rule it checks (any message but the
// portal's Execute gets the answer first) lives in run().

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"testing"
)

// n120Msgs splits the driven connection's captured output into frames.
func n120Msgs(t *testing.T, c *conn, out *bytes.Buffer) []backendMsg {
	t.Helper()
	c.w.Flush()
	b := out.Bytes()
	var ms []backendMsg
	for len(b) >= 5 {
		n := int(binary.BigEndian.Uint32(b[1:5])) - 4
		if n < 0 || 5+n > len(b) {
			t.Fatalf("malformed backend frame %q", b[0])
		}
		ms = append(ms, backendMsg{b[0], append([]byte(nil), b[5:5+n]...)})
		b = b[5+n:]
	}
	out.Reset()
	return ms
}

// rowDescNames returns the field names of the first RowDescription in
// ms, or nil when there is none.
func rowDescNames(ms []backendMsg) []string {
	for _, m := range ms {
		if m.typ != msgRowDescription {
			continue
		}
		r := &rbuf{b: m.body}
		n := r.u16()
		names := make([]string, n)
		for i := range names {
			names[i] = r.cstr()
			r.u32() // table OID
			r.u16() // column number
			r.u32() // type OID
			r.u16() // type size
			r.u32() // type modifier
			r.u16() // format
		}
		return names
	}
	return nil
}

// dataRowWidths returns each DataRow's column count.
func dataRowWidths(ms []backendMsg) []int {
	var w []int
	for _, m := range ms {
		if m.typ == msgDataRow {
			w = append(w, (&rbuf{b: m.body}).u16())
		}
	}
	return w
}

// n120Bind builds a Bind body for the unnamed portal with text
// parameters and the given result format codes.
func n120Bind(stmt string, resultFormats []int, args ...string) []byte {
	var b wbuf
	b.cstr("")
	b.cstr(stmt)
	b.int16(0) // parameter formats: all text
	b.int16(len(args))
	for _, a := range args {
		b.int32(len(a))
		b.raw([]byte(a))
	}
	b.int16(len(resultFormats))
	for _, f := range resultFormats {
		b.int16(f)
	}
	return b
}

// describePBody and execBody are the unnamed portal's Describe 'P' and
// Execute bodies.
var describePBody = []byte{'P', 0}

func execBody(maxRows int) []byte {
	var b wbuf
	b.cstr("")
	b.int32(maxRows)
	return b
}

// n120Sync ends the segment as run() does at Sync.
func n120Sync(c *conn) {
	c.implicitArmed = false
	c.sess.EndImplicit()
	c.inErr = false
	c.ready()
}

// TestN120OwedDescribeAdoptsDDL: a DDL between Describe 'P' and Execute
// no longer refuses the statement. Execute describes the shape it
// produced, on each of its three paths: a stream (no row limit), a
// cursor (a row limit), and a materialized result (DML with RETURNING).
// The old code answered each with RowDescription (one column) then
// 0A000.
func TestN120OwedDescribeAdoptsDDL(t *testing.T) {
	for i, tc := range []struct {
		name    string
		query   string
		args    []string
		maxRows int
		want    string
	}{
		{"stream", "select * from t where id = $1", []string{"1"}, 0, "T D C(SELECT 1) Z"},
		{"cursor", "select * from t where id > $1", []string{"0"}, 1, "T D s Z"},
		{"materialized", "insert into t (id) values ($1) returning *", []string{"100"}, 0, "T D C(INSERT 0 1) Z"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, out := np49Conn(t, 3)
			c.parse(&rbuf{b: parseBody("", tc.query)})
			c.bind(&rbuf{b: n120Bind("", nil, tc.args...)})
			c.describe(&rbuf{b: describePBody})
			// Deferred: nothing answers Describe until the next message.
			if got := summarize(n120Msgs(t, c, out)); got != "1 2" {
				t.Fatalf("before Execute: sent %q, want ParseComplete and BindComplete only", got)
			}
			if c.owedDesc == nil {
				t.Fatal("Describe 'P' of an untold statement is not owed")
			}
			if _, err := c.srv.db.Exec(fmt.Sprintf("alter table t add column v%d int", i)); err != nil {
				t.Fatal(err)
			}
			c.execute(&rbuf{b: execBody(tc.maxRows)})
			n120Sync(c)
			ms := n120Msgs(t, c, out)
			if got := summarize(ms); got != tc.want {
				t.Fatalf("after ADD COLUMN: sent %q, want %q", got, tc.want)
			}
			// The description is the new shape, and the rows fit it.
			names := rowDescNames(ms)
			if fmt.Sprint(names) != fmt.Sprintf("[id v%d]", i) {
				t.Fatalf("described %v, want [id v%d]", names, i)
			}
			for _, w := range dataRowWidths(ms) {
				if w != len(names) {
					t.Fatalf("a DataRow of %d columns under a %d-column description", w, len(names))
				}
			}
		})
	}
}

// TestN120OwedErrorKeepsDescription: an owed Execute that fails still
// answers Describe before its error, as before N-120 and as Postgres
// does. One that fails after its header describes the shape it reached.
// One that fails before it gets the statement's description.
func TestN120OwedErrorKeepsDescription(t *testing.T) {
	c, out := np49Conn(t, 3)
	for _, tc := range []struct {
		query string
		args  []string
		want  string
	}{
		// Fails on its first row: the stream's header has run.
		{"select 10 / (id - id) from t where id > $1", []string{"0"}, "1 2 T E(22012) Z"},
		// Fails before any shape exists: a duplicate key on INSERT.
		{"insert into t (id) values ($1) returning id", []string{"1"}, "1 2 T E(23505) Z"},
	} {
		c.parse(&rbuf{b: parseBody("", tc.query)})
		c.bind(&rbuf{b: n120Bind("", nil, tc.args...)})
		c.describe(&rbuf{b: describePBody})
		c.execute(&rbuf{b: execBody(0)})
		n120Sync(c)
		if got := summarize(n120Msgs(t, c, out)); got != tc.want {
			t.Errorf("%q: sent %q, want %q", tc.query, got, tc.want)
		}
		if c.owedDesc != nil {
			t.Errorf("%q: the Describe is still owed after the error", tc.query)
		}
	}
}

// TestN120OwedFormatsMustFit: one result format code per column fits
// only the column count Bind saw. A DDL that changes the count is
// refused (0A000) after the statement's own description, so the client
// still gets the reply Describe would have given.
func TestN120OwedFormatsMustFit(t *testing.T) {
	c, out := np49Conn(t, 3)
	c.simpleQuery("create table two (id int primary key, a int)")
	c.simpleQuery("insert into two values (1, 10)")
	n120Msgs(t, c, out)
	c.parse(&rbuf{b: parseBody("", "select * from two where id = $1")})
	c.bind(&rbuf{b: n120Bind("", []int{fmtText, fmtBinary}, "1")})
	c.describe(&rbuf{b: describePBody})
	if _, err := c.srv.db.Exec("alter table two add column b int"); err != nil {
		t.Fatal(err)
	}
	c.execute(&rbuf{b: execBody(0)})
	n120Sync(c)
	ms := n120Msgs(t, c, out)
	if got := summarize(ms); got != "1 2 T E(0A000) Z" {
		t.Fatalf("sent %q, want the old description then 0A000", got)
	}
	if names := rowDescNames(ms); fmt.Sprint(names) != "[id a]" {
		t.Fatalf("described %v, want the statement's [id a]", names)
	}
}

// TestN120ToldStatementKeepsRefusal: a statement the client holds a
// Describe 'S' reply for is not deferred. The client may decode by
// that reply, and Postgres never sends a portal description that
// differs from it. A DDL between Describe 'P' and Execute keeps its
// 0A000, and a DDL before Bind is refused at Bind as before.
func TestN120ToldStatementKeepsRefusal(t *testing.T) {
	c, out := np49Conn(t, 3)
	c.parse(&rbuf{b: parseBody("s", "select * from t where id = $1")})
	c.describe(&rbuf{b: []byte{'S', 's', 0}})
	n120Sync(c)
	n120Msgs(t, c, out)

	c.bind(&rbuf{b: n120Bind("s", nil, "1")})
	c.describe(&rbuf{b: describePBody})
	if c.owedDesc != nil {
		t.Fatal("Describe 'P' of a told statement was deferred")
	}
	if _, err := c.srv.db.Exec("alter table t add column v int"); err != nil {
		t.Fatal(err)
	}
	c.execute(&rbuf{b: execBody(0)})
	n120Sync(c)
	if got := summarize(n120Msgs(t, c, out)); got != "2 T E(0A000) Z" {
		t.Fatalf("DDL between Describe and Execute: sent %q", got)
	}

	if _, err := c.srv.db.Exec("alter table t add column w int"); err != nil {
		t.Fatal(err)
	}
	c.bind(&rbuf{b: n120Bind("s", nil, "1")})
	n120Sync(c)
	if got := summarize(n120Msgs(t, c, out)); got != "E(0A000) Z" {
		t.Fatalf("DDL before Bind of a told statement: sent %q", got)
	}
}

// TestN120UntoldBindAdoptsShape: Bind of a statement the client was
// never told a shape for (Parse, then Bind) adopts a DDL's new result
// shape instead of refusing it. The old code answered 0A000.
// A changed parameter inference is still refused
// (TestBindRefusesChangedParamType).
func TestN120UntoldBindAdoptsShape(t *testing.T) {
	c, out := np49Conn(t, 3)
	c.parse(&rbuf{b: parseBody("", "select * from t where id = $1")})
	if _, err := c.srv.db.Exec("alter table t add column v int"); err != nil {
		t.Fatal(err)
	}
	c.bind(&rbuf{b: n120Bind("", nil, "2")})
	c.describe(&rbuf{b: describePBody})
	c.execute(&rbuf{b: execBody(0)})
	n120Sync(c)
	ms := n120Msgs(t, c, out)
	if got := summarize(ms); got != "1 2 T D C(SELECT 1) Z" {
		t.Fatalf("sent %q", got)
	}
	if names := rowDescNames(ms); fmt.Sprint(names) != "[id v]" {
		t.Fatalf("described %v, want [id v]", names)
	}
}

// TestN120OwedAnsweredBeforeOtherMessages: over a socket, an owed
// Describe 'P' is answered before any message that is not the portal's
// Execute. That covers Flush (a client waiting for the description must
// get it), Sync, and Close. A second statement's Execute counts as
// another message too.
func TestN120OwedAnsweredBeforeOtherMessages(t *testing.T) {
	_, _, addr := p4Server(t,
		"CREATE TABLE t (id INT PRIMARY KEY, n INT)",
		"INSERT INTO t VALUES (1, 10)")
	rc := dialRaw(t, addr)
	descP := frame(msgDescribe, describePBody)

	// Flush: the description arrives without an Execute.
	rc.send(parseF("", "select * from t"), bindF("", ""), descP, frame(msgFlush, nil))
	var got []backendMsg
	for len(got) < 3 {
		m, err := rc.next()
		if err != nil {
			t.Fatalf("after Flush: %v (got %s)", err, summarize(got))
		}
		got = append(got, m)
	}
	if s := summarize(got); s != "1 2 T" {
		t.Fatalf("after Flush: %s", s)
	}
	rc.send(execF("", 0), syncF())
	if s := summarize(rc.until(msgReadyForQuery)); s != "D C(SELECT 1) Z" {
		t.Fatalf("Execute after Flush: %s", s)
	}

	// Sync, and Close, each get the answer first.
	rc.send(parseF("", "select * from t"), bindF("", ""), descP, syncF())
	if s := summarize(rc.until(msgReadyForQuery)); s != "1 2 T Z" {
		t.Fatalf("Describe then Sync: %s", s)
	}
	rc.send(parseF("", "select * from t"), bindF("", ""), descP,
		frame(msgClose, []byte{'P', 0}), syncF())
	if s := summarize(rc.until(msgReadyForQuery)); s != "1 2 T 3 Z" {
		t.Fatalf("Describe then Close: %s", s)
	}

	// Execute of a different portal: the owed one is answered first.
	rc.send(parseF("a", "select id from t"), bindF("pa", "a"),
		parseF("b", "select n from t"), bindF("pb", "b"),
		frame(msgDescribe, []byte{'P', 'p', 'a', 0}), execF("pb", 0), syncF())
	ms := rc.until(msgReadyForQuery)
	if s := summarize(ms); s != "1 2 1 2 T D C(SELECT 1) Z" {
		t.Fatalf("Describe pa then Execute pb: %s", s)
	}
	if names := rowDescNames(ms); fmt.Sprint(names) != "[id]" {
		t.Fatalf("described %v, want pa's [id]", names)
	}

	// The pipeline drivers send: answered by its Execute, in order.
	rc.send(parseF("", "select * from t"), bindF("", ""), descP, execF("", 0), syncF())
	if s := summarize(rc.until(msgReadyForQuery)); s != "1 2 T D C(SELECT 1) Z" {
		t.Fatalf("Parse/Bind/Describe/Execute: %s", s)
	}
}
