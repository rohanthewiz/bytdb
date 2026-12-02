package pgwire_test

// End-to-end jsonb coverage through pgx: the jsonb (3802) OID in
// RowDescription, the version-prefixed binary format both directions
// (pgx's default in the extended protocol), and the text literal path.

import (
	"context"
	"encoding/json"
	"reflect"
	"testing"

	"github.com/jackc/pgx/v5"
)

func TestJSONBWire(t *testing.T) {
	c := connect(t, startServer(t))
	ctx := context.Background()
	mustExec(t, c, `create table docs (
		id int primary key,
		body jsonb
	)`)

	// Extended protocol: pgx marshals a Go map as binary jsonb; the
	// scan back unmarshals the stored document.
	want := map[string]any{"name": "grace", "tags": []any{"a", "b"}, "n": float64(3)}
	mustExec(t, c, `insert into docs values ($1, $2)`, int64(1), want)

	var got map[string]any
	if err := c.QueryRow(ctx, `select body from docs where id = 1`).Scan(&got); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("round-trip = %v, want %v", got, want)
	}

	// The wire carries Postgres's jsonb output text (N-098): spaced,
	// keys by length then bytes ("n" before "name" and "tags"), whatever
	// the spelling the document was written with. Binary format (pgx's
	// default here) and text format (simple protocol) carry the same.
	for _, mode := range []pgx.QueryExecMode{pgx.QueryExecModeCacheStatement, pgx.QueryExecModeSimpleProtocol} {
		var raw json.RawMessage
		err := c.QueryRow(ctx, `select body from docs where id = 1`, mode).Scan(&raw)
		if err != nil {
			t.Fatal(err)
		}
		if string(raw) != `{"n": 3, "name": "grace", "tags": ["a", "b"]}` {
			t.Fatalf("%v: wire text = %s", mode, raw)
		}
	}
	// Key order is jsonb's, not lexical; numbers print as numeric.
	var text string
	err := c.QueryRow(ctx, `select '{"bb": 1, "a": [1e3, -0], "ccc": "x"}'::jsonb::text`).Scan(&text)
	if err != nil {
		t.Fatal(err)
	}
	if text != `{"a": [1000, 0], "bb": 1, "ccc": "x"}` {
		t.Fatalf("jsonb::text = %s", text)
	}

	// Text-literal path: a non-canonical literal canonicalizes on
	// write, and a differently-spelled literal still compares equal.
	mustExec(t, c, `insert into docs values (2, '{ "b": 2, "a": 1 }')`)
	var id int64
	if err := c.QueryRow(ctx,
		`select id from docs where body = '{"a": 1, "b": 2}'`).Scan(&id); err != nil {
		t.Fatal(err)
	}
	if id != 2 {
		t.Fatalf("document equality over the wire: id = %d", id)
	}

	// Malformed JSON in a parameter is a clean SQL error, not a hang.
	if _, err := c.Exec(ctx, `insert into docs values (3, $1)`, json.RawMessage(`{oops`)); err == nil {
		t.Fatal("malformed jsonb parameter accepted")
	}
}
