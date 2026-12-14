package stdlib

// np_phase4_test.go: NP-33 (neon-relia-perf Phase 4) regression tests
// for the database/sql driver: pool reset, BeginTx inside an open block,
// ±infinity and other conversions, time.Time arguments, and DSN
// canonicalization.

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"strings"
	"testing"
	"time"

	"github.com/rohanthewiz/bytdb"
)

// TestResetSessionClearsSessionState: a pooled connection comes back
// without the SET state and session advisory locks a previous borrower
// left. Only an open block used to be undone, so a forgotten
// SET default_transaction_read_only = on failed the next borrower's
// writes, and a forgotten advisory lock stayed held.
func TestResetSessionClearsSessionState(t *testing.T) {
	db := open(t, tempDSN(t, ""))
	db.SetMaxOpenConns(2)
	db.SetMaxIdleConns(2)
	exec(t, db, `create table t (id int primary key)`)
	ctx := context.Background()

	c1, err := db.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{
		`set default_transaction_read_only = on`,
		`set statement_timeout = '5s'`,
		`select pg_advisory_lock(42)`,
	} {
		if _, err := c1.ExecContext(ctx, q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	c1.Close() // back to the pool

	// The idle connection is handed out again; database/sql runs
	// ResetSession as it leaves the pool.
	c2, err := db.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer c2.Close()
	var ro, timeout string
	if err := c2.QueryRowContext(ctx, `show default_transaction_read_only`).Scan(&ro); err != nil {
		t.Fatal(err)
	}
	if err := c2.QueryRowContext(ctx, `show statement_timeout`).Scan(&timeout); err != nil {
		t.Fatal(err)
	}
	if ro != "off" || timeout != "0" {
		t.Fatalf("after reuse: default_transaction_read_only=%s statement_timeout=%s", ro, timeout)
	}
	if _, err := c2.ExecContext(ctx, `insert into t values (1)`); err != nil {
		t.Fatalf("write after reuse: %v", err)
	}
	// A second, fresh connection can take the lock: the reset released
	// it. (Asking c2 would prove nothing: a holder may re-take its own.)
	c3, err := db.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer c3.Close()
	var got bool
	if err := c3.QueryRowContext(ctx, `select pg_try_advisory_lock(42)`).Scan(&got); err != nil || !got {
		t.Fatalf("lock 42 still held after the reset: %v %v", got, err)
	}
}

// TestBeginTxInsideOpenBlock: BeginTx on a connection where a raw BEGIN
// already opened a block is refused. It used to proceed, and the
// isolation level and read-only mode it asked for were ignored.
func TestBeginTxInsideOpenBlock(t *testing.T) {
	db := open(t, tempDSN(t, ""))
	ctx := context.Background()
	c, err := db.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if _, err := c.ExecContext(ctx, `begin`); err != nil {
		t.Fatal(err)
	}
	if _, err := c.BeginTx(ctx, &sql.TxOptions{ReadOnly: true}); err == nil ||
		!strings.Contains(err.Error(), "already a transaction in progress") {
		t.Fatalf("BeginTx in an open block: %v", err)
	}
	if _, err := c.ExecContext(ctx, `rollback`); err != nil {
		t.Fatal(err)
	}
	tx, err := c.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		t.Fatalf("BeginTx after rollback: %v", err)
	}
	tx.Rollback()
}

// TestInfinityScans: ±infinity timestamps and dates arrive as
// Postgres's text. A string destination reads them, and a time.Time
// destination fails rather than receiving the year 294247.
func TestInfinityScans(t *testing.T) {
	db := open(t, tempDSN(t, ""))
	var ts, nts, d, nd string
	err := db.QueryRow(`select 'infinity'::timestamptz, '-infinity'::timestamp, 'infinity'::date, '-infinity'::date`).
		Scan(&ts, &nts, &d, &nd)
	if err != nil {
		t.Fatal(err)
	}
	if ts != "infinity" || nts != "-infinity" || d != "infinity" || nd != "-infinity" {
		t.Fatalf("got %q %q %q %q", ts, nts, d, nd)
	}
	var tm time.Time
	if err := db.QueryRow(`select 'infinity'::timestamptz`).Scan(&tm); err == nil {
		t.Fatalf("infinity scanned into time.Time as %v", tm)
	}
	// Finite values still scan as times.
	if err := db.QueryRow(`select '2024-01-02 03:04:05'::timestamp`).Scan(&tm); err != nil ||
		!tm.Equal(time.Date(2024, 1, 2, 3, 4, 5, 0, time.UTC)) {
		t.Fatalf("finite timestamp: %v %v", tm, err)
	}
}

// TestConvertKinds: a float column's runtime int64 arrives as float64,
// and an untyped jsonb as its Postgres text.
func TestConvertKinds(t *testing.T) {
	if v, err := convert(int64(3), bytdb.TFloat); err != nil || v != float64(3) {
		t.Fatalf("int64 under float: %#v %v", v, err)
	}
	if v, err := convert(bytdb.JSONB(`{"a":1,"bb":2}`), ""); err != nil || v != `{"a": 1, "bb": 2}` {
		t.Fatalf("untyped jsonb: %#v %v", v, err)
	}
}

// TestTimeArgPassesThrough: a time.Time argument binds as itself, the
// way a sql.NullTime's does, and round-trips through a timestamp
// column at microsecond precision whatever its location.
func TestTimeArgPassesThrough(t *testing.T) {
	c := &conn{}
	when := time.Date(2024, 5, 6, 7, 8, 9, 123456000, time.FixedZone("x", 5*3600))
	nv := &driver.NamedValue{Ordinal: 1, Value: when}
	if err := c.CheckNamedValue(nv); err != nil {
		t.Fatal(err)
	}
	if got, ok := nv.Value.(time.Time); !ok || !got.Equal(when) {
		t.Fatalf("CheckNamedValue turned a time into %#v", nv.Value)
	}
	db := open(t, tempDSN(t, ""))
	exec(t, db, `create table ev (id int primary key, at timestamptz, d date)`)
	if _, err := db.Exec(`insert into ev values (1, $1, $2)`, when, sql.NullTime{Time: when, Valid: true}); err != nil {
		t.Fatal(err)
	}
	var at, d time.Time
	if err := db.QueryRow(`select at, d from ev where at = $1`, when).Scan(&at, &d); err != nil {
		t.Fatal(err)
	}
	if !at.Equal(when) {
		t.Fatalf("timestamp round trip: %v, want %v", at, when)
	}
	if want := time.Date(2024, 5, 6, 0, 0, 0, 0, time.UTC); !d.Equal(want) {
		t.Fatalf("date from a time: %v, want %v", d, want)
	}
}

// TestParseDSNCanonical: a repeated option is refused, and DSNs that
// configure the same engine share one signature.
func TestParseDSNCanonical(t *testing.T) {
	if _, err := ParseDSN("app.bytdb?sync=never&sync=never"); err == nil ||
		!strings.Contains(err.Error(), "more than once") {
		t.Fatalf("duplicate option: %v", err)
	}
	same := func(a, b string) {
		t.Helper()
		ca, err := ParseDSN(a)
		if err != nil {
			t.Fatal(err)
		}
		cb, err := ParseDSN(b)
		if err != nil {
			t.Fatal(err)
		}
		if ca.signature != cb.signature {
			t.Errorf("%q and %q: signatures %q and %q differ", a, b, ca.signature, cb.signature)
		}
	}
	same("app.bytdb", "app.bytdb?concurrent_writes=false")
	same("app.bytdb", "app.bytdb?auto_compact=true")
	same("app.bytdb?max_result_rows=10", "app.bytdb?max_result_rows=010")
	same("app.bytdb?compact_growth_pct=100", "app.bytdb?compact_min_bytes=0&compact_growth_pct=100")
	same("app.bytdb?auto_compact=false", "app.bytdb?auto_compact=0&compact_min_bytes=5")
	if a, _ := ParseDSN("app.bytdb?auto_compact=false"); a.signature == "" {
		t.Error("disabled compaction lost from the signature")
	}
}
