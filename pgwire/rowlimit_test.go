package pgwire

// Row-limited Execute suspends the portal (NP-30, plan decision Q1):
// an Execute with max rows = n delivers n rows and answers
// PortalSuspended ('s') rather than CommandComplete. Until NP-30 the
// limit was ignored and every result went out whole; this test pinned
// that, and now pins suspension instead. No driver we test with sends a
// row limit, so it drives raw frames through the handlers the fuzz
// harness drives. Paging across Executes, the exact-boundary case and
// the portal lifecycle are covered end to end in
// np_phase4_wire_test.go.

import (
	"bufio"
	"bytes"
	"encoding/binary"
	"path/filepath"
	"testing"

	"github.com/rohanthewiz/bytdb"
	"github.com/rohanthewiz/bytdb/sql"
)

func TestExecuteRowLimitSuspends(t *testing.T) {
	e, err := bytdb.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer e.Close()
	db := sql.New(e)
	sess := db.NewSession()
	defer sess.Close()
	for _, q := range []string{
		"CREATE TABLE t (id INT PRIMARY KEY)",
		"INSERT INTO t VALUES (1), (2), (3), (4), (5)",
	} {
		st, err := db.Prepare(q)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := sess.ExecStmt(st); err != nil {
			t.Fatal(err)
		}
	}

	// Parse/Bind/Execute(max rows = 2)/Sync as raw frames.
	var parse, bind, exec wbuf
	parse.cstr("")
	parse.cstr("select id from t order by id")
	parse.int16(0)
	bind.cstr("")
	bind.cstr("")
	bind.int16(0)
	bind.int16(0)
	bind.int16(0)
	exec.cstr("")
	exec.int32(2) // the row limit

	stream := frame(msgParse, parse)
	stream = append(stream, frame(msgBind, bind)...)
	stream = append(stream, frame(msgExecute, exec)...)
	stream = append(stream, frame(msgSync, nil)...)
	stream = append(stream, frame(msgTerminate, nil)...)

	var out bytes.Buffer
	c := &conn{
		srv:     NewServer(db),
		r:       bufio.NewReader(bytes.NewReader(stream)),
		w:       bufio.NewWriter(&out),
		sess:    db.NewSession(),
		stmts:   map[string]*prepared{},
		portals: map[string]*portal{},
	}
	defer c.sess.Close()
	for {
		typ, body, err := readMessage(c.r)
		if err != nil || typ == msgTerminate {
			break
		}
		r := &rbuf{b: body}
		switch typ {
		case msgParse:
			c.parse(r)
		case msgBind:
			c.bind(r)
		case msgExecute:
			c.execute(r)
		case msgSync:
			c.ready()
		}
	}
	c.w.Flush()

	// Walk the backend frames: max rows = 2 delivers 2 of the 5 rows,
	// then PortalSuspended, and no CommandComplete (the portal has rows
	// left).
	var dataRows int
	var sawComplete, sawSuspended bool
	b := out.Bytes()
	for len(b) >= 5 {
		typ := b[0]
		n := int(binary.BigEndian.Uint32(b[1:5])) - 4
		if n < 0 || 5+n > len(b) {
			t.Fatalf("malformed backend frame %q at tail %d", typ, len(b))
		}
		switch typ {
		case msgDataRow:
			dataRows++
		case msgCommandComplete:
			sawComplete = true
		case 's': // PortalSuspended
			sawSuspended = true
		}
		b = b[5+n:]
	}
	if dataRows != 2 || sawComplete || !sawSuspended {
		t.Fatalf("rows=%d complete=%v suspended=%v; want 2/false/true", dataRows, sawComplete, sawSuspended)
	}
}
