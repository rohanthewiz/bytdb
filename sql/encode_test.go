package sql

import (
	"bytes"
	"encoding/base64"
	"fmt"
	"math/rand"
	"strings"
	"testing"
)

// TestN126EncodeRoundTrips: every format decodes what it encodes, and
// base64 is the standard encoding wrapped at 76 characters.
func TestN126EncodeRoundTrips(t *testing.T) {
	r := rand.New(rand.NewSource(126))
	for n := range 200 {
		b := make([]byte, n)
		r.Read(b)
		for _, f := range []string{"hex", "base64", "escape", "HEX", "Base64"} {
			s, err := pgEncode(b, f)
			if err != nil {
				t.Fatal(err)
			}
			got, err := pgDecode(s, f)
			if err != nil || !bytes.Equal(got, b) {
				t.Fatalf("%s round trip of %x: %x, %v", f, b, got, err)
			}
		}
		s, _ := pgEncode(b, "base64")
		std := base64.StdEncoding.EncodeToString(b)
		var want strings.Builder
		for i := 0; i < len(std); i += 76 {
			want.WriteString(std[i:min(i+76, len(std))])
			// A full line ends in a newline, written as the 76th
			// character is: a last line filled only by padding has none.
			if i+76 < len(std) || (i+76 == len(std) && n%3 == 0) {
				want.WriteByte('\n')
			}
		}
		if s != want.String() {
			t.Fatalf("base64 of %d bytes: %q, want %q", n, s, want.String())
		}
	}
}

// TestN126Functions: encode, decode and to_hex as Postgres 17 answers,
// errors included.
func TestN126Functions(t *testing.T) {
	d := openDB(t)
	exec(t, d, `create table th (id int primary key, i int, s smallint, b bigint)`)
	exec(t, d, `insert into th values (1, -1, -2, -3)`)
	cases := []struct{ q, want string }{
		{`select to_hex(-1)`, "ffffffff"},
		{`select to_hex(-1::bigint)`, "ffffffffffffffff"},
		{`select to_hex(2147483648)`, "80000000"},
		{`select to_hex(-5::int4)`, "fffffffb"},
		{`select to_hex(255)`, "ff"},
		{`select to_hex(i) || ' ' || to_hex(s) || ' ' || to_hex(b) from th`, "ffffffff fffffffe fffffffffffffffd"},
		{`select encode('\x00ff41'::bytea, 'hex')`, "00ff41"},
		{`select encode('\x68656c6c6f015c7f80ff00'::bytea, 'escape')`, "hello\x01\\\\\x7f\\200\\377\\000"},
		{`select encode(decode('00FF41', 'hex'), 'hex')`, "00ff41"},
		{`select encode(decode('aGVs bG8=', 'base64'), 'escape')`, "hello"},
		{`select encode(decode('aGVsbA==aGVs', 'base64'), 'hex')`, "68656c6c68"},
		{`select encode(decode('a\\b\001c\377', 'escape'), 'hex')`, "615c620163ff"},
		{`select encode(decode(E'00 ff\n41', 'hex'), 'hex')`, "00ff41"},
		{`select encode('\x00'::bytea, 'BASE64')`, "AA=="},
		{`select encode('abc', 'hex')`, "616263"},
	}
	for _, c := range cases {
		if got := fmt.Sprint(exec(t, d, c.q).Rows[0][0]); got != c.want {
			t.Errorf("%s = %q, want %q", c.q, got, c.want)
		}
	}
	for q, want := range map[string]string{
		`select encode('\x00'::bytea, 'foo')`: `unrecognized encoding: "foo"`,
		`select decode('0', 'hex')`:           "odd number of digits",
		`select decode('zz', 'hex')`:          `invalid hexadecimal digit: "z"`,
		`select decode('0 0', 'hex')`:         `invalid hexadecimal digit: " "`,
		`select decode('a', 'base64')`:        "invalid base64 end sequence",
		`select decode('a=bc', 'base64')`:     `unexpected "="`,
		`select decode('aG!s', 'base64')`:     `invalid symbol "!"`,
		`select decode('a\', 'escape')`:       "invalid input syntax for type bytea",
		`select decode('\400', 'escape')`:     "invalid input syntax for type bytea",
		`select to_hex(1.5)`:                  "to_hex(numeric) does not exist",
	} {
		if msg := execErr(t, d, q); !strings.Contains(msg, want) {
			t.Errorf("%s: %q, want %q", q, msg, want)
		}
	}
}
