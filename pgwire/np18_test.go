package pgwire

// Regression tests for NP-18: allocation before validation in Parse and
// Bind, the quadratic binary-numeric decoder, and the binary-numeric
// encoder's int16 overflow.

import (
	"encoding/binary"
	"strings"
	"testing"
	"time"

	"github.com/rohanthewiz/bytdb"
	"github.com/rohanthewiz/bytdb/decimal"
)

// TestRbufCountChecksRemaining: a declared count must fit in the bytes
// left before callers size a slice from it.
func TestRbufCountChecksRemaining(t *testing.T) {
	r := &rbuf{b: []byte{0xFF, 0xFF, 0, 0}}
	if n := r.count(2); n != 0 || !r.bad {
		t.Fatalf("count 65535 over 2 bytes: n=%d bad=%v, want 0, true", n, r.bad)
	}
	r = &rbuf{b: []byte{0, 2, 0, 1, 0, 0}}
	if n := r.count(2); n != 2 || r.bad {
		t.Fatalf("count 2 over 4 bytes: n=%d bad=%v, want 2, false", n, r.bad)
	}
	r = &rbuf{b: []byte{0, 2, 0, 1, 0}}
	if n := r.count(2); n != 0 || !r.bad {
		t.Fatalf("count 2 over 3 bytes: n=%d bad=%v, want 0, true", n, r.bad)
	}
}

// TestShortBindAllocatesLittle: a 12-byte Bind body declaring the
// maximum counts allocated ~2.6 MiB before the short read latched.
// Reading it now must stay tiny.
func TestShortBindAllocatesLittle(t *testing.T) {
	// portal "", statement "", then 0xFFFF counts with nothing after.
	body := []byte{0, 0, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF}
	allocs := testing.AllocsPerRun(20, func() {
		r := &rbuf{b: body}
		r.cstr()
		r.cstr()
		pformats := make([]int, r.count(2))
		for i := range pformats {
			pformats[i] = r.u16()
		}
		vals := make([][]byte, r.count(4))
		_ = vals
		if !r.bad {
			t.Fatal("short Bind not flagged")
		}
	})
	if allocs > 4 {
		t.Errorf("short Bind parse made %.0f allocations", allocs)
	}
}

// TestDecodeNumericBinaryRangeFirst: a forged header with the maximum
// digit count and an out-of-range weight must be refused at once, not
// after a quadratic big.Int loop over every digit.
func TestDecodeNumericBinaryRangeFirst(t *testing.T) {
	const nd = 32767
	raw := make([]byte, 8+2*nd)
	binary.BigEndian.PutUint16(raw[0:], nd)
	binary.BigEndian.PutUint16(raw[2:], 0x8000) // weight -32768: far below any decimal place
	binary.BigEndian.PutUint16(raw[4:], numericPos)
	for i := range nd {
		binary.BigEndian.PutUint16(raw[8+2*i:], 9999)
	}
	start := time.Now()
	if _, err := decodeNumericBinary(raw); err == nil {
		t.Fatal("out-of-range weight accepted")
	}
	// The largest in-range value: 32767 groups of integer digits
	// (131068 digits, under MaxIntDigits). It must decode, and fast.
	binary.BigEndian.PutUint16(raw[2:], nd-1)
	d, err := decodeNumericBinary(raw)
	if err != nil {
		t.Fatalf("max in-range numeric: %v", err)
	}
	if got := d.IntDigits(); got != 4*nd {
		t.Errorf("IntDigits = %d, want %d", got, 4*nd)
	}
	if el := time.Since(start); el > 2*time.Second {
		t.Errorf("decoding took %v", el)
	}
}

// TestDecodeNumericBinaryRoundTrip: the rewritten decoder agrees with the
// encoder across small and wide values, scales and signs.
func TestDecodeNumericBinaryRoundTrip(t *testing.T) {
	vals := []string{"0", "1", "-1", "9999", "10000", "123456789012345678", "-0.0001",
		"1e20", "1.5e-30", "12345678901234567890.123456789012345", "100000000000000000000000000000000",
		"0." + strings.Repeat("0", 16380) + "123", strings.Repeat("9", 1000) + "." + strings.Repeat("1", 50)}
	for _, s := range vals {
		d := decimal.MustParse(s)
		raw, err := appendNumericBinary(nil, d)
		if err != nil {
			t.Fatalf("encode %s: %v", s, err)
		}
		back, err := decodeNumericBinary(raw)
		if err != nil {
			t.Fatalf("decode %s: %v", s, err)
		}
		if back.String() != d.String() {
			t.Errorf("round trip %s: got %s", s, back)
		}
	}
}

// TestAppendNumericBinaryOverflow: a value with more base-10000 groups
// than int16 holds has no binary form; it must be refused, not sent with
// a wrapped negative group count.
func TestAppendNumericBinaryOverflow(t *testing.T) {
	d := decimal.MustParse("1" + strings.Repeat("0", 131071) + ".0001")
	prefix := []byte("keep")
	out, err := appendNumericBinary(prefix, d)
	if err == nil {
		t.Fatalf("encoded %d groups", int16(binary.BigEndian.Uint16(out[len(prefix):])))
	}
	if string(out) != "keep" {
		t.Errorf("dst not restored on error: %q", out)
	}
	// Through the value encoder, the error surfaces too.
	if _, err := appendValue(nil, d, fmtBinary, bytdb.TNumeric); err == nil {
		t.Error("appendValue encoded an unencodable numeric")
	}
}
