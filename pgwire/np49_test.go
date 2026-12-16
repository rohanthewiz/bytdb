package pgwire

// Tests behind NP-49 (streamed wire results), driven through the
// message handlers with the output captured (newDriveConn): the message
// sequence of a streamed SELECT on both protocols, an error part-way
// through one, the described-shape check before the first row, and the
// bytes of a streamed result against the materialized path's.

import (
	"bufio"
	"bytes"
	"encoding/binary"
	"fmt"
	"strings"
	"testing"

	"github.com/rohanthewiz/bytdb"
	"github.com/rohanthewiz/bytdb/sql"
)

// np49Conn is newDriveConn's connection with rows 1..n in table t.
func np49Conn(t *testing.T, n int) (*conn, *bytes.Buffer) {
	t.Helper()
	c, out := newDriveConn(t)
	c.r = bufio.NewReader(bytes.NewReader(nil)) // Execute peeks for a following Sync
	var b strings.Builder
	b.WriteString("insert into t values ")
	for i := 1; i <= n; i++ {
		fmt.Fprintf(&b, "(%d),", i)
	}
	c.simpleQuery(strings.TrimSuffix(b.String(), ","))
	c.w.Flush()
	out.Reset()
	return c, out
}

// frames splits the captured output into its messages' type bytes and
// the CommandComplete tags.
func frames(t *testing.T, c *conn, out *bytes.Buffer) (types string, tags []string) {
	t.Helper()
	c.w.Flush()
	b := out.Bytes()
	for len(b) >= 5 {
		n := int(binary.BigEndian.Uint32(b[1:5])) - 4
		if n < 0 || 5+n > len(b) {
			t.Fatalf("malformed backend frame %q", b[0])
		}
		types += string(b[0])
		if b[0] == msgCommandComplete {
			tags = append(tags, string(bytes.TrimSuffix(b[5:5+n], []byte{0})))
		}
		b = b[5+n:]
	}
	out.Reset()
	return types, tags
}

// np49Extended runs query through Parse, Bind, Execute and Sync.
func np49Extended(c *conn, query string) {
	c.parse(&rbuf{b: parseBody("", query)})
	c.bind(&rbuf{b: bindNoParams("")})
	c.execute(&rbuf{b: []byte{0, 0, 0, 0, 0}})
	c.implicitArmed = false
	c.sess.EndImplicit()
	c.inErr = false
	c.ready()
}

// bindNoParams binds the unnamed portal to stmt, no parameters, text
// results.
func bindNoParams(stmt string) []byte {
	var b wbuf
	b.cstr("")
	b.cstr(stmt)
	b.int16(0)
	b.int16(0)
	b.int16(0)
	return b
}

// TestNP49StreamSequences: a streamed SELECT answers with the messages
// and tags the materialized path sent; one failing part-way sends the
// rows before the failure, then the error, as Postgres does.
func TestNP49StreamSequences(t *testing.T) {
	c, out := np49Conn(t, 5)
	for _, tc := range []struct {
		simple bool
		query  string
		types  string
		tags   []string
	}{
		{true, "select id from t", "TDDDDDCZ", []string{"SELECT 5"}},
		{true, "select id from t limit 2", "TDDCZ", []string{"SELECT 2"}},
		{true, "select id from t where id > 9", "TCZ", []string{"SELECT 0"}},
		{true, "select id from t; select 1", "TDDDDDCTDCZ", []string{"SELECT 5", "SELECT 1"}},
		{true, "select 10 / (id - 3) from t", "TDDEZ", nil},
		// An error before any row: the ErrorResponse alone, no
		// RowDescription (as the materialized path and Postgres send).
		{true, "select 10 / (id - id) from t", "EZ", nil},
		{true, "select 1 / 0", "EZ", nil},
		{true, "select id from t where false", "TCZ", []string{"SELECT 0"}},
		{true, "select count(*) from t", "TDCZ", []string{"SELECT 1"}}, // materialized
		{false, "select id from t", "12DDDDDCZ", []string{"SELECT 5"}},
		{false, "select 10 / (id - 3) from t", "12DDEZ", nil},
	} {
		if tc.simple {
			c.simpleQuery(tc.query)
		} else {
			np49Extended(c, tc.query)
		}
		types, tags := frames(t, c, out)
		if types != tc.types || fmt.Sprint(tags) != fmt.Sprint(tc.tags) {
			t.Errorf("%q (simple %v): sent %q %v, want %q %v", tc.query, tc.simple, types, tags, tc.types, tc.tags)
		}
	}
}

// TestNP49StreamShapeCheck: an extended-protocol stream whose result
// types differ from what Describe announced is refused before its first
// row, with the same error the materialized path gave after running.
func TestNP49StreamShapeCheck(t *testing.T) {
	c, out := np49Conn(t, 3)
	c.strm = wireStream{want: []bytdb.ColType{bytdb.TString}}
	if err := c.streamHeader([]string{"id"}, []bytdb.ColType{bytdb.TInt}); err == nil ||
		!strings.Contains(err.Error(), errResultTypeChanged) {
		t.Fatalf("a changed shape: %v", err)
	}
	c.strm = wireStream{want: []bytdb.ColType{bytdb.TInt}, describe: true}
	if err := c.streamHeader([]string{"id"}, []bytdb.ColType{bytdb.TInt}); err != nil {
		t.Fatal(err)
	}
	// The description is owed, not sent: it goes out with the first row,
	// or with CommandComplete for an empty result.
	if types, _ := frames(t, c, out); types != "" {
		t.Fatalf("header sent %q before any row", types)
	}
	c.sendStreamedComplete("SELECT", &sql.Result{})
	if types, _ := frames(t, c, out); types != "TC" {
		t.Fatalf("an empty result sent %q", types)
	}
}

// TestNP49StreamBytes: the streamed result's bytes, in text and binary,
// equal what sendRowDescription and sendDataRows send for the same rows
// materialized, over every column type a table can hold.
func TestNP49StreamBytes(t *testing.T) {
	c, out := newDriveConn(t)
	c.simpleQuery(`create table w (id int primary key, s text, f float, b bool, d date,
		ts timestamp, u uuid, j jsonb, a text[], n numeric(10,2), iv interval, by bytea, m money)`)
	c.simpleQuery(`insert into w values
		(1, 'x', 1.5, true, '2024-01-02', '2024-01-02 03:04:05', 'a0eebc99-9c0b-4ef8-bb6d-6bb9bd380a11',
		 '{"a":1}', '{p,"q r",NULL}', 12.5, '1 day 02:00', '\x0102', '$3.50'),
		(2, null, null, null, null, null, null, null, null, null, null, null, null),
		(3, 'it''s', -0.0001, false, '1999-12-31', '1970-01-01', 'a0eebc99-9c0b-4ef8-bb6d-6bb9bd380a12',
		 '[1,2]', '{}', -1, '-3 months', '\x', '-$1.00')`)
	frames(t, c, out)
	st, err := c.srv.db.Prepare("select * from w")
	if err != nil {
		t.Fatal(err)
	}
	for _, formats := range [][]int{nil, {fmtBinary}} {
		res, err := c.sess.ExecStmt(st)
		if err != nil {
			t.Fatal(err)
		}
		c.sendRowDescription(res.Cols, res.Types, formats)
		if !c.sendDataRows(res.Rows, formats, res.Types, res.Cols) {
			t.Fatal("materialized send failed")
		}
		c.w.Flush()
		want := append([]byte(nil), out.Bytes()...)
		out.Reset()

		got, err := c.execStreamed(t.Context(), st, nil, formats, true, nil)
		if err != nil || !c.strm.started || got.Rows != nil || c.strm.n != 3 {
			t.Fatalf("streamed: %v, started %v, %d rows", err, c.strm.started, c.strm.n)
		}
		c.w.Flush()
		if !bytes.Equal(out.Bytes(), want) {
			t.Fatalf("formats %v: streamed bytes differ:\n got % x\nwant % x", formats, out.Bytes(), want)
		}
		out.Reset()
	}
	// Not streamable: the Result comes back whole and the sink is idle.
	agg, _ := c.srv.db.Prepare("select count(*) from w")
	res, err := c.execStreamed(t.Context(), agg, nil, nil, true, nil)
	if err != nil || c.strm.started || len(res.Rows) != 1 {
		t.Fatalf("aggregate: %v, started %v, %v", err, c.strm.started, res)
	}
	if out.Len() != 0 {
		t.Fatal("a materialized statement wrote through the sink")
	}
	var _ = sql.Result{}
}
