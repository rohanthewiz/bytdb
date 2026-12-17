package sql

// N-134: Postgres's regex classes on non-ASCII text, and its \m \M \y
// \Y escapes, through translateARE.

import (
	"fmt"
	"regexp"
	"testing"
)

// n134Tests are the patterns each probe character is matched against;
// the last two run case-insensitively (~*), where [:upper:] and
// [:lower:] read as [:alpha:].
var n134Tests = []string{`\w`, `\d`, `\s`, "[[:alpha:]]", "[[:upper:]]", "[[:lower:]]", "[[:digit:]]",
	"[[:alnum:]]", "[[:space:]]", "[[:punct:]]", "[[:xdigit:]]", "[[:print:]]", "[[:graph:]]",
	"[[:cntrl:]]", "[[:blank:]]", `[\w]`, `\W`, `\S`, "[^[:alpha:]]", "[[:upper:][:digit:]]", `[\s-]`,
	"[[:upper:]]", "[[:lower:]]"}

// n134Probe is Postgres 17.11's answer (en_US.utf8, libc provider) for
// each code point against n134Tests, t or f in order: letters, digits
// and spaces of many scripts, titlecase, marks, symbols, private use,
// unassigned and noncharacter code points.
var n134Probe = []struct {
	cp   rune
	want string
}{
	{0x61, "tfftftftfftttfftftffftt"},
	{0x5a, "tffttfftfffttfftftftftt"},
	{0x35, "ttffffttfftttfftftttfff"},
	{0x5f, "tfffffffftfttfftfttffff"},
	{0x20, "fftffffftfftfftftftftff"},
	{0x9, "fftffffftffffttftftftff"},
	{0xa, "fftffffftfffftfftftftff"},
	{0xb, "fftffffftfffftfftftftff"},
	{0xc, "fftffffftfffftfftftftff"},
	{0xd, "fftffffftfffftfftftftff"},
	{0xe9, "tfftftftfffttfftftffftt"},
	{0xdf, "tfftftftfffttfftftffftt"},
	{0x3a9, "tffttfftfffttfftftftftt"},
	{0x3c9, "tfftftftfffttfftftffftt"},
	{0x1c5, "tfftttftfffttfftftftftt"},
	{0x663, "tfftffftfffttfftftffftt"},
	{0xb2, "ffffffffftfttffftttffff"},
	{0xbd, "ffffffffftfttffftttffff"},
	{0x2167, "tffttfftfffttfftftftftt"},
	{0x4e2d, "tfftffftfffttfftftffftt"},
	{0x640, "tfftffftfffttfftftffftt"},
	{0xa0, "ffffffffftfttffftttffff"},
	{0x2003, "fftffffftfftfffftftftff"},
	{0x3000, "fftffffftfftfffftftftff"},
	{0x2028, "fftffffftffffffftftftff"},
	{0x2029, "fftffffftffffffftftftff"},
	{0x1680, "fftffffftfftfffftftftff"},
	{0x85, "ffffffffffffftfftttffff"},
	{0x20ac, "ffffffffftfttffftttffff"},
	{0xa1, "ffffffffftfttffftttffff"},
	{0xab, "ffffffffftfttffftttffff"},
	{0x301, "ffffffffftfttffftttffff"},
	{0x1f600, "ffffffffftfttffftttffff"},
	{0xad, "ffffffffftfttffftttffff"},
	{0xaa, "tfftftftfffttfftftffftt"},
	{0xb5, "tfftftftfffttfftftffftt"},
	{0xff71, "tfftffftfffttfftftffftt"},
	{0xff21, "tffttfftfffttfftftftftt"},
	{0x661, "tfftffftfffttfftftffftt"},
	{0x2d, "ffffffffftfttffftttftff"},
	{0x24, "ffffffffftfttffftttffff"},
	{0x2b, "ffffffffftfttffftttffff"},
	{0x200b, "ffffffffftfttffftttffff"},
	{0xfeff, "ffffffffftfttffftttffff"},
	{0x7, "ffffffffffffftfftttffff"},
	{0x80, "ffffffffffffftfftttffff"},
	{0x2b0, "tfftftftfffttfftftffftt"},
	{0x1c8, "tfftttftfffttfftftftftt"},
	{0x1f88, "tffttfftfffttfftftftftt"},
	{0xfb01, "tfftftftfffttfftftffftt"},
	{0x24d0, "tfftftftfffttfftftffftt"},
	{0x24b6, "tffttfftfffttfftftftftt"},
	{0x3007, "tfftffftfffttfftftffftt"},
	{0xff10, "tfftffftfffttfftftffftt"},
	{0x2007, "ffffffffftfttffftttffff"},
	{0x202f, "ffffffffftfttffftttffff"},
	{0x345, "tfftftftfffttfftftffftt"},
	{0x903, "tfftffftfffttfftftffftt"},
	{0x1d400, "tffttfftfffttfftftftftt"},
	{0x10400, "tffttfftfffttfftftftftt"},
	{0x10428, "tfftftftfffttfftftffftt"},
	{0x2160, "tffttfftfffttfftftftftt"},
	{0x2170, "tfftftftfffttfftftffftt"},
	{0x3b8, "tfftftftfffttfftftffftt"},
	{0x3d1, "tfftftftfffttfftftffftt"},
	{0x212a, "tffttfftfffttfftftftftt"},
	{0x17f, "tfftftftfffttfftftffftt"},
	{0x130, "tffttfftfffttfftftftftt"},
	{0x131, "tfftftftfffttfftftffftt"},
	{0xe0000, "fffffffffffffffftttffff"},
	{0x1f1e6, "ffffffffftfttffftttffff"},
	{0x2070, "ffffffffftfttffftttffff"},
	{0x2074, "ffffffffftfttffftttffff"},
	{0x2460, "ffffffffftfttffftttffff"},
	{0x1e9e, "tffttfftfffttfftftftftt"},
	{0xa7af, "tfftftftfffttfftftffftt"},
	{0x10ffff, "fffffffffffffffftttffff"},
	{0xe000, "ffffffffftfttffftttffff"},
}

func TestN134ClassesMatchPostgres(t *testing.T) {
	for i, pat := range n134Tests {
		icase := i >= len(n134Tests)-2
		src := "(?s)" + translateARE(pat, icase)
		if icase {
			src = "(?i)" + src
		}
		re, err := regexp.Compile(src)
		if err != nil {
			t.Fatalf("%s: %v", pat, err)
		}
		for _, p := range n134Probe {
			want := p.want[i] == 't'
			if got := re.MatchString(string(p.cp)); got != want {
				t.Errorf("U+%04X ~ %s (icase %v) = %v, Postgres %v", p.cp, pat, icase, got, want)
			}
		}
	}
}

func TestN134EscapesAndText(t *testing.T) {
	d := openDB(t)
	cases := []struct{ q, want string }{
		{`select regexp_match('héllo wörld', '(\w+) (\w+)')`, "{héllo,wörld}"},
		{`select regexp_replace('foo bar baz', '\mba', 'X', 'g')`, "foo Xr Xz"},
		{`select regexp_replace('foo bar baz', 'o\M', '0', 'g')`, "fo0 bar baz"},
		{`select regexp_replace('one two', '\y', '|', 'g')`, "|one| |two|"},
		{`select regexp_replace('one two', '\Y', '.', 'g')`, "o.n.e t.w.o"},
		{`select ('abc' ~ 'c\Z')::text`, "true"},
		{`select regexp_replace('ÀÉ ü', '[[:lower:]]', '_', 'gi')`, "__ _"},
		{`select ('ωΩ' ~ '[[:upper:]]')::text`, "true"},
		{`select array_to_string(regexp_split_to_array('a b' || chr(12288) || 'c', '\s'), ',')`, "a,b,c"},
		// A bracket's ] first is literal, and an escape inside stays.
		{`select regexp_replace('a]b-c', '[]\-]', '+', 'g')`, "a+b+c"},
	}
	for _, c := range cases {
		if got := fmt.Sprint(exec(t, d, c.q).Rows[0][0]); got != c.want {
			t.Errorf("%s = %s, want %s", c.q, got, c.want)
		}
	}
}
