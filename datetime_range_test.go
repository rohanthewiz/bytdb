package bytdb

// N-066: date and timestamp text tell a malformed string apart from a
// well-formed one whose field is out of range, as Postgres's datetime
// parser does (22007 vs 22008 on the wire).

import (
	"strings"
	"testing"
)

func TestDatetimeFieldRange(t *testing.T) {
	const syntax, rng = "invalid input syntax for type", "date/time field value out of range"
	cases := []struct {
		in       string
		date, ts string // expected error prefix; "" = parses
	}{
		{"2024-02-29", "", ""},
		{"2024-02-29 23:59:59", "", ""},
		{"2024-13-01", rng, rng},
		{"2024-00-10", rng, rng},
		{"2024-02-30", rng, rng},
		{"2023-02-29", rng, rng},
		{"2024-01-01 25:00", rng, rng},
		{"2024-01-01 10:61:00", rng, rng},
		{"nope", syntax, syntax},
		{"2024-01-01x", syntax, syntax},
		{"", syntax, syntax},
	}
	for _, c := range cases {
		_, err := ParseDate(c.in)
		checkPrefix(t, "ParseDate("+c.in+")", err, c.date)
		_, err = ParseTimestamp(c.in)
		checkPrefix(t, "ParseTimestamp("+c.in+")", err, c.ts)
	}
}

func checkPrefix(t *testing.T, what string, err error, want string) {
	t.Helper()
	switch {
	case want == "" && err != nil:
		t.Errorf("%s: %v, want success", what, err)
	case want != "" && (err == nil || !strings.HasPrefix(err.Error(), want)):
		t.Errorf("%s: %v, want %q", what, err, want)
	}
}
