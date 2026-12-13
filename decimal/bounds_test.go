package decimal

import (
	"errors"
	"math"
	"math/big"
	"testing"
	"time"
)

// TestRescaleExtremeScales (NP-13): Round/Trunc computed d.scale -
// scale in int32, so a scale of MinInt32 wrapped to a negative digit
// count and panicked indexing the power table; a scale above MaxScale
// produced a value the encoding's uint16 scale field truncated. Each
// call must return promptly with Postgres's answer.
func TestRescaleExtremeScales(t *testing.T) {
	start := time.Now()
	for _, s := range []string{"0", "1", "-1", "123.456", "99999999999999999999999.5", "-0.001"} {
		d := MustParse(s)
		for _, sc := range []int32{math.MinInt32, math.MinInt32 + 1, -MaxIntDigits - 1, -1_000_000} {
			if r := d.Round(sc); !r.IsZero() || r.Scale() != 0 {
				t.Errorf("Round(%s, %d) = %s (scale %d), want 0", s, sc, r, r.Scale())
			}
			if r := d.Trunc(sc); !r.IsZero() || r.Scale() != 0 {
				t.Errorf("Trunc(%s, %d) = %s, want 0", s, sc, r)
			}
		}
		for _, sc := range []int32{MaxScale + 1, 70000, math.MaxInt32} {
			if r := d.Round(sc); r.Scale() != MaxScale || r.Cmp(d) != 0 {
				t.Errorf("Round(%s, %d) scale %d, want value kept at MaxScale", s, sc, r.Scale())
			}
		}
	}
	// Rounding left of the point still works where digits exist.
	if got := MustParse("950").Round(-3).String(); got != "1000" {
		t.Errorf("Round(950, -3) = %s, want 1000", got)
	}
	if got := MustParse("950").Round(-4).String(); got != "0" {
		t.Errorf("Round(950, -4) = %s, want 0", got)
	}
	if got := MustParse("-1250").Round(-2).String(); got != "-1300" {
		t.Errorf("Round(-1250, -2) = %s, want -1300", got)
	}
	if time.Since(start) > 5*time.Second {
		t.Errorf("extreme rescales took %v", time.Since(start))
	}
}

// TestNewNil: New(nil, s) is zero, as mk(nil, s) is; it panicked.
func TestNewNil(t *testing.T) {
	if d := New(nil, 2); !d.IsZero() || d.Scale() != 2 {
		t.Errorf("New(nil, 2) = %s scale %d", d, d.Scale())
	}
}

// TestFromMantissaBoundsFirst (NP-13): the limits must be checked
// before a power of ten is built from untrusted exponents; an exponent
// of a billion was an instant out-of-memory.
func TestFromMantissaBoundsFirst(t *testing.T) {
	start := time.Now()
	cases := []struct {
		name string
		fn   func() (Decimal, error)
	}{
		{"digits huge exp", func() (Decimal, error) { return FromMantissa(false, "1", 1_000_000_000, 0) }},
		{"digits huge scale", func() (Decimal, error) { return FromMantissa(false, "12345678901234567890123", 1, 1_000_000_000) }},
		{"u64 huge exp", func() (Decimal, error) { return FromMantissaU64(false, 1, 1, 1_000_000_000, 0) }},
		{"u64 huge scale", func() (Decimal, error) { return FromMantissaU64(false, 1, 1, 1, 1_000_000_000) }},
	}
	for _, c := range cases {
		if _, err := c.fn(); !errors.Is(err, ErrOverflow) {
			t.Errorf("%s: err = %v, want ErrOverflow", c.name, err)
		}
	}
	if time.Since(start) > 2*time.Second {
		t.Errorf("bounds checks took %v", time.Since(start))
	}
	// In-range values still decode.
	d, err := FromMantissa(true, "15", 2, 3)
	if err != nil || d.String() != "-15.000" {
		t.Errorf("FromMantissa(-0.15e2, 3) = %s, %v", d, err)
	}
	big1 := new(big.Int).Exp(big.NewInt(10), big.NewInt(30), nil)
	if d := New(big1, 0); d.IntDigits() != 31 {
		t.Errorf("IntDigits(1e30) = %d", d.IntDigits())
	}
}
