package pgwire

// cursor_test.go: a row-limited Execute of a plain SELECT runs as a
// cursor (N-149). Its scan stays suspended between Executes instead of
// the whole result being materialized first, so an error part-way
// arrives after the rows before it, as Postgres sends it; and it reads
// the transaction as of its first Execute, whatever the block writes
// after.

import (
	"encoding/binary"
	"strings"
	"testing"
	"time"
)

// rowCells renders each DataRow among ms as its text cells joined by
// ",", and the rows by " ": the values a client decoded.
func rowCells(ms []backendMsg) string {
	var rows []string
	for _, m := range ms {
		if m.typ != msgDataRow {
			continue
		}
		b := m.body
		n := int(binary.BigEndian.Uint16(b))
		b = b[2:]
		cells := make([]string, n)
		for i := range n {
			l := int32(binary.BigEndian.Uint32(b))
			b = b[4:]
			if l < 0 {
				cells[i] = "NULL"
				continue
			}
			cells[i] = string(b[:l])
			b = b[l:]
		}
		rows = append(rows, strings.Join(cells, ","))
	}
	return strings.Join(rows, " ")
}

// TestN149CursorErrorAfterRows is the item's case: with a page of 2,
// Postgres sends rows 147 and 148, PortalSuspended, row 149 and then
// the division by zero at 150. The materialized portal used to answer
// the first Execute with the error alone. Inside a block the error
// fails it; in an autocommit pipeline it ends the implicit transaction.
func TestN149CursorErrorAfterRows(t *testing.T) {
	_, _, addr := p4Server(t,
		"CREATE TABLE t (id INT PRIMARY KEY, a INT)",
		"INSERT INTO t SELECT g, CASE WHEN g = 150 THEN 0 ELSE 1 END FROM generate_series(1, 200) g")
	rc := dialRaw(t, addr)

	const q = "select id, 100 / a from t where id >= 147"
	rc.send(parseF("s", q), bindF("p", "s"), execF("p", 2), execF("p", 2), syncF())
	ms := rc.until(msgReadyForQuery)
	if got := summarize(ms); got != "1 2 D D s D E(22012) Z" {
		t.Fatalf("autocommit pipeline:\n got %s\nwant 1 2 D D s D E(22012) Z", got)
	}
	if got := rowCells(ms); got != "147,100 148,100 149,100" {
		t.Fatalf("rows before the error: %s", got)
	}

	rc.send(queryF("begin"))
	rc.until(msgReadyForQuery)
	rc.send(bindF("p", "s"), execF("p", 2), syncF())
	if got := summarize(rc.until(msgReadyForQuery)); got != "2 D D s Z" {
		t.Fatalf("block page 1: %s", got)
	}
	rc.send(execF("p", 2), syncF())
	ms = rc.until(msgReadyForQuery)
	if got := summarize(ms); got != "D E(22012) Z" {
		t.Fatalf("block page 2: %s; want D E(22012) Z", got)
	}
	if status := ms[len(ms)-1].body[0]; status != 'E' {
		t.Fatalf("transaction status after the error = %q; want 'E' (failed block)", status)
	}
	// The failed portal is finished: another Execute finds no rows
	// to run (the block refuses everything until ROLLBACK anyway).
	rc.send(queryF("rollback"))
	rc.until(msgReadyForQuery)
}

// TestN149CursorReadsItsSnapshot: the cursor reads the block's
// transaction as it was at the first Execute. Rows the block inserted
// before then are in it; rows it inserts or deletes between pages are
// not seen, as in Postgres, where a portal keeps the snapshot it
// started with.
func TestN149CursorReadsItsSnapshot(t *testing.T) {
	_, db, addr := p4Server(t,
		"CREATE TABLE t (id INT PRIMARY KEY, v TEXT)",
		"INSERT INTO t SELECT g, 'old' FROM generate_series(1, 6) g")
	rc := dialRaw(t, addr)

	rc.send(queryF("begin"))
	rc.until(msgReadyForQuery)
	rc.send(queryF("insert into t values (7, 'before')"))
	rc.until(msgReadyForQuery)
	rc.send(parseF("s", "select id, v from t order by id"), bindF("p", "s"), execF("p", 3), syncF())
	ms := rc.until(msgReadyForQuery)
	if got := summarize(ms); got != "1 2 D D D s Z" {
		t.Fatalf("page 1: %s", got)
	}
	got := rowCells(ms)

	// Between pages the block writes rows the scan has yet to reach.
	for _, q := range []string{
		"insert into t values (8, 'after')",
		"delete from t where id = 5",
		"update t set v = 'changed' where id = 6",
	} {
		rc.send(queryF(q))
		if s := summarize(rc.until(msgReadyForQuery)); strings.Contains(s, "E(") {
			t.Fatalf("%s: %s", q, s)
		}
	}
	rc.send(execF("p", 0), syncF())
	ms = rc.until(msgReadyForQuery)
	if s := summarize(ms); s != "D D D D C(SELECT 4) Z" {
		t.Fatalf("rest: %s; want D D D D C(SELECT 4) Z", s)
	}
	got += " " + rowCells(ms)
	want := "1,old 2,old 3,old 4,old 5,old 6,old 7,before"
	if got != want {
		t.Fatalf("cursor rows:\n got %s\nwant %s", got, want)
	}
	rc.send(queryF("commit"))
	rc.until(msgReadyForQuery)
	// The block's later writes committed all the same.
	res, err := db.Exec("select count(*), max(id) from t")
	if err != nil {
		t.Fatal(err)
	}
	if n, m := res.Rows[0][0].(int64), res.Rows[0][1].(int64); n != 7 || m != 8 {
		t.Fatalf("after commit: count %d, max %d; want 7, 8", n, m)
	}
}

// TestN149CursorTimeoutPerExecute: statement_timeout bounds each
// Execute of a cursor, not the time the portal sits suspended, as
// Postgres applies it per protocol message.
func TestN149CursorTimeoutPerExecute(t *testing.T) {
	_, _, addr := p4Server(t,
		"CREATE TABLE t (id INT PRIMARY KEY)",
		"INSERT INTO t SELECT g FROM generate_series(1, 10) g")
	rc := dialRaw(t, addr)
	for _, q := range []string{"set statement_timeout = 50", "begin"} {
		rc.send(queryF(q))
		rc.until(msgReadyForQuery)
	}
	rc.send(parseF("s", "select id from t order by id"), bindF("p", "s"), execF("p", 4), syncF())
	if got := summarize(rc.until(msgReadyForQuery)); got != "1 2 D D D D s Z" {
		t.Fatalf("page 1: %s", got)
	}
	time.Sleep(120 * time.Millisecond) // past the timeout, suspended
	rc.send(execF("p", 0), syncF())
	if got := summarize(rc.until(msgReadyForQuery)); got != "D D D D D D C(SELECT 6) Z" {
		t.Fatalf("page after an idle wait past statement_timeout: %s", got)
	}
	rc.send(queryF("commit"))
	rc.until(msgReadyForQuery)
}

// TestN149CursorClosedMidScan: closing a suspended portal, rebinding the
// unnamed one, or ending the block releases the cursor, and the
// connection stays usable. A leaked cursor would keep its coroutine
// and read view (the race detector and -count runs catch a goroutine
// left touching freed state).
func TestN149CursorClosedMidScan(t *testing.T) {
	_, _, addr := p4Server(t,
		"CREATE TABLE t (id INT PRIMARY KEY)",
		"INSERT INTO t SELECT g FROM generate_series(1, 100) g")
	rc := dialRaw(t, addr)
	rc.send(queryF("begin"))
	rc.until(msgReadyForQuery)
	rc.send(parseF("s", "select id from t"), bindF("p", "s"), execF("p", 2),
		closeF('P', "p"), bindF("", "s"), execF("", 2), bindF("", "s"), execF("", 1), syncF())
	if got := summarize(rc.until(msgReadyForQuery)); got != "1 2 D D s 3 2 D D s 2 D s Z" {
		t.Fatalf("close and rebind: %s", got)
	}
	rc.send(queryF("commit"))
	rc.until(msgReadyForQuery)
	rc.send(queryF("select count(*) from t"))
	if got := summarize(rc.until(msgReadyForQuery)); got != "T D C(SELECT 1) Z" {
		t.Fatalf("after: %s", got)
	}
}

// closeF builds a Close message for a statement ('S') or portal ('P').
func closeF(kind byte, name string) []byte {
	var b wbuf
	b.byte(kind)
	b.cstr(name)
	return frame(msgClose, b)
}
