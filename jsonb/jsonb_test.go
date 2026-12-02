package jsonb

import (
	"encoding/json"
	"math/big"
	"regexp"
	"strings"
	"testing"
)

func TestKey(t *testing.T) {
	cases := []struct{ in, want string }{
		// Already key form: the text comes back as is.
		{`1`, `1`},
		{`0`, `0`},
		{`-7`, `-7`},
		{`1000`, `1000`},
		{`1.5`, `1.5`},
		{`-0.25`, `-0.25`},
		{`0.001`, `0.001`},
		{`{"a":1,"b":[2,3.5]}`, `{"a":1,"b":[2,3.5]}`},
		{`"1.0"`, `"1.0"`}, // a string, not a number
		{`true`, `true`},
		{`null`, `null`},

		// Trailing fraction zeros, the display scale Postgres keeps.
		{`1.0`, `1`},
		{`1.50`, `1.5`},
		{`-2.500`, `-2.5`},
		{`0.0010`, `0.001`},
		// Zero in any spelling is 0.
		{`-0`, `0`},
		{`-0.0`, `0`},
		{`0.000`, `0`},
		{`0e5`, `0`},
		{`-0E-3`, `0`},
		// Exponents expand while the padding is small.
		{`1e3`, `1000`},
		{`1E+3`, `1000`},
		{`1.50e1`, `15`},
		{`2E-3`, `0.002`},
		{`12.5e-1`, `1.25`},
		{`123e-2`, `1.23`},
		{`1e20`, `100000000000000000000`},
		{`1e-20`, `0.00000000000000000001`},
		{`1e-21`, `0.000000000000000000001`},
		// Past keyMaxPad: digits 'e' exponent, from either spelling.
		{`1e21`, `1e21`},
		{`1000000000000000000000`, `1e21`},
		{`15e-40`, `15e-40`},
		{`1.5e-39`, `15e-40`},
		{`-1e100000`, `-1e100000`},
		{`1e-22`, `1e-22`},
		{`1e-23`, `1e-23`},
		// An exponent too long to expand stays as written.
		{`1e1000000000`, `1e1000000000`},
		{`1e0000000000000003`, `1000`}, // leading zeros don't count
		// Numbers inside containers; strings left alone, escapes too.
		{`{"a":1.0,"b":"1.0"}`, `{"a":1,"b":"1.0"}`},
		{`["a\"1.0",1.0,"\\",2.50]`, `["a\"1.0",1,"\\",2.5]`},
		{`[[1e3],{"k":[-0.0]}]`, `[[1000],{"k":[0]}]`},
	}
	for _, c := range cases {
		if got := Doc(c.in).Key(); got != c.want {
			t.Errorf("Key(%s) = %s, want %s", c.in, got, c.want)
		}
		// Idempotent: a key is its own key.
		if got := Doc(c.want).Key(); got != c.want {
			t.Errorf("Key(%s) = %s, want it unchanged", c.want, got)
		}
	}
}

func TestEqualMatchesPostgres(t *testing.T) {
	// Each pair is equal under Postgres 17's jsonb = (bytdb-pg17).
	eq := [][2]string{
		{`1.0`, `1`},
		{`{"a":1e3}`, `{"a":1000}`},
		{`[1.50]`, `[1.5]`},
		{`-0`, `0`},
		{`[0.0010]`, `[1e-3]`},
		{`{"a":[1.0,{"b":2.00}]}`, `{"a":[1,{"b":2}]}`},
	}
	for _, p := range eq {
		a, b := Doc(p[0]), Doc(p[1])
		if !a.Equal(b) || a.Cmp(b) != 0 || b.Cmp(a) != 0 {
			t.Errorf("%s and %s should be equal", p[0], p[1])
		}
	}
	ne := [][2]string{
		{`1`, `"1"`},
		{`"1.0"`, `"1"`},
		{`[1,2]`, `[2,1]`},
		{`1.01`, `1.1`},
		{`{"a":1}`, `{"a":1,"b":1}`},
	}
	for _, p := range ne {
		a, b := Doc(p[0]), Doc(p[1])
		if a.Equal(b) || a.Cmp(b) == 0 {
			t.Errorf("%s and %s should differ", p[0], p[1])
		}
		if a.Cmp(b) != -b.Cmp(a) {
			t.Errorf("Cmp(%s, %s) is not antisymmetric", p[0], p[1])
		}
	}
}

func TestKeyNoAllocInKeyForm(t *testing.T) {
	doc := Doc(`{"id":12345,"name":"ana","price":19.99,"tags":["x","y"],"n":[1,2,3,-4.5]}`)
	if n := testing.AllocsPerRun(100, func() { _ = doc.Key() }); n != 0 {
		t.Errorf("Key of a document already in key form allocated %v times", n)
	}
}

// numberRE is JSON's number grammar, with the exponent kept short so the
// big.Rat reference stays cheap.
var numberRE = regexp.MustCompile(`^-?(0|[1-9][0-9]*)(\.[0-9]+)?([eE][+-]?[0-9]{1,3})?$`)

// FuzzKey checks Key against exact arithmetic: two JSON numbers have
// equal keys exactly when big.Rat says their values are equal, and a
// key is itself a JSON number of the same value.
func FuzzKey(f *testing.F) {
	for _, s := range [][2]string{
		{"1.0", "1"}, {"1e3", "1000"}, {"-0", "0"}, {"0.0010", "1e-3"},
		{"1.5e-39", "15e-40"}, {"1e21", "1000000000000000000000"}, {"12", "1.2e1"},
		{"5", "50e-1"}, {"-3.25", "-325e-2"}, {"7", "8"},
	} {
		f.Add(s[0], s[1])
	}
	f.Fuzz(func(t *testing.T, a, b string) {
		if !numberRE.MatchString(a) || !numberRE.MatchString(b) {
			return
		}
		ra, _ := new(big.Rat).SetString(a)
		rb, _ := new(big.Rat).SetString(b)
		ka, kb := Doc(a).Key(), Doc(b).Key()
		if (ra.Cmp(rb) == 0) != (ka == kb) {
			t.Fatalf("%s (key %s) vs %s (key %s): rat equal %v", a, ka, b, kb, ra.Cmp(rb) == 0)
		}
		for _, k := range []struct{ num, key string }{{a, ka}, {b, kb}} {
			if !json.Valid([]byte(k.key)) {
				t.Fatalf("key %s of %s is not valid JSON", k.key, k.num)
			}
			rk, ok := new(big.Rat).SetString(k.key)
			rn, _ := new(big.Rat).SetString(k.num)
			if !ok || rk.Cmp(rn) != 0 {
				t.Fatalf("key %s does not have the value of %s", k.key, k.num)
			}
			if Doc(k.key).Key() != k.key {
				t.Fatalf("key %s of %s is not idempotent", k.key, k.num)
			}
		}
		// Inside a document, next to a string holding the same text.
		da := Doc(`{"n":[` + a + `],"s":"` + a + `"}`).Key()
		if want := `{"n":[` + ka + `],"s":"` + a + `"}`; da != want {
			t.Fatalf("document key %s, want %s", da, want)
		}
		if strings.Contains(ka, "-") && ra.Sign() == 0 {
			t.Fatalf("zero %s kept a sign: %s", a, ka)
		}
	})
}
