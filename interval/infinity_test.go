package interval

// infinity_test.go: N-069, Postgres 17's infinite intervals. The golden
// tests (testdata/golden.tsv, captured from Postgres 17) already put
// 'infinity' and '-infinity' through every operation against every
// other operand; these pin what a golden row cannot express — field
// identity, the Go-level predicates, the order of checks inside one
// function, and the finite values that would collide with an infinity.

import (
	"errors"
	"math"
	"testing"
)

func TestInfinityValues(t *testing.T) {
	if Infinity != (Interval{math.MaxInt32, math.MaxInt32, math.MaxInt64}) ||
		NegInfinity != (Interval{math.MinInt32, math.MinInt32, math.MinInt64}) {
		t.Fatalf("infinities have the wrong fields: %#v %#v", Infinity, NegInfinity)
	}
	for _, c := range []struct {
		iv               Interval
		finite, pos, neg bool
		anyInf           bool
	}{
		{Infinity, false, true, false, true},
		{NegInfinity, false, false, true, true},
		{Interval{}, true, false, false, false},
		// One field short of an infinity is an ordinary interval.
		{Interval{math.MaxInt32, math.MaxInt32, math.MaxInt64 - 1}, true, false, false, false},
		{Interval{math.MinInt32, math.MinInt32, 0}, true, false, false, false},
		{Interval{Days: math.MaxInt32}, true, false, false, false},
	} {
		if c.iv.IsFinite() != c.finite || c.iv.IsInf(1) != c.pos || c.iv.IsInf(-1) != c.neg || c.iv.IsInf(0) != c.anyInf {
			t.Errorf("%#v: IsFinite %v IsInf(+1) %v IsInf(-1) %v IsInf(0) %v", c.iv,
				c.iv.IsFinite(), c.iv.IsInf(1), c.iv.IsInf(-1), c.iv.IsInf(0))
		}
	}
	// They are the extreme spans, so Cmp needs no special case, and
	// the key form (FromSpan) rebuilds them field for field.
	if Infinity.Cmp(Interval{math.MaxInt32, math.MaxInt32, math.MaxInt64 - 1}) != 1 ||
		NegInfinity.Cmp(Interval{math.MinInt32, math.MinInt32, math.MinInt64 + 1}) != -1 ||
		Infinity.Cmp(Infinity) != 0 || NegInfinity.Cmp(Infinity) != -1 {
		t.Error("infinities do not order at the extremes")
	}
	for _, inf := range []Interval{Infinity, NegInfinity} {
		hi, lo := inf.Span()
		if !ValidSpan(hi, lo) {
			t.Errorf("%v: span reported invalid", inf)
		}
		if back := FromSpan(hi, lo); back != inf {
			t.Errorf("FromSpan(Span(%v)) = %#v, not the same fields", inf, back)
		}
	}
}

// TestInfinityText: every IntervalStyle prints the infinities alike, and
// every spelling Postgres 17 reads parses back, with or without a type
// modifier and under the sql_standard style's sign rule.
func TestInfinityText(t *testing.T) {
	for _, st := range []Style{StylePostgres, StylePostgresVerbose, StyleSQLStandard, StyleISO8601} {
		if got := Infinity.StyleText(st); got != "infinity" {
			t.Errorf("%v: %q", st, got)
		}
		if got := NegInfinity.StyleText(st); got != "-infinity" {
			t.Errorf("%v: %q", st, got)
		}
	}
	day, _ := Typmod("day", -1)
	for _, c := range []struct {
		in   string
		want Interval
	}{
		{"infinity", Infinity}, {"+infinity", Infinity}, {"+ infinity", Infinity},
		{" Infinity ", Infinity}, {"@ INFINITY", Infinity}, {"-infinity", NegInfinity},
		{"- infinity", NegInfinity}, {"at infinity", Infinity},
		// A field that claims no date or clock unit may precede it.
		{"1 week infinity", Infinity},
	} {
		for _, st := range []Style{StylePostgres, StyleSQLStandard} {
			for _, tm := range []int32{NoTypmod, day} {
				got, err := ParseTypmodStyle(c.in, tm, st)
				if err != nil || got != c.want {
					t.Errorf("ParseTypmodStyle(%q, %d, %v) = %v, %v; want %v", c.in, tm, st, got, err, c.want)
				}
			}
		}
	}
	// "Last" is by position: even a skipped word after it ('infinity
	// on') makes the input bad, as in Postgres 17.
	for _, bad := range []string{"infinity on", "infinity at", "infinity ago", "1 infinity", "1 day infinity", "infinity 1 day", "infinity infinity", "01:00 infinity", "mm infinity", "inf", "infinit", "infinityx"} {
		var in *InputError
		if _, err := Parse(bad); !errors.As(err, &in) || !errors.Is(err, ErrSyntax) {
			t.Errorf("Parse(%q) = %v, want a syntax error", bad, err)
		}
	}
	// The infinities' exact fields read as the infinities (Postgres
	// 17's dump/reload rule); one microsecond less is finite.
	if iv, err := Parse("2147483647 months 2147483647 days 9223372036854775807 us"); err != nil || iv != Infinity {
		t.Errorf("all-max fields: %v %v", iv, err)
	}
	if iv, err := Parse("2147483647 months 2147483647 days 9223372036854775806 us"); err != nil || !iv.IsFinite() {
		t.Errorf("one short of all-max: %v %v", iv, err)
	}
	if iv, err := Adjust(Infinity, day); err != nil || iv != Infinity {
		t.Errorf("Adjust(infinity, day) = %v %v", iv, err)
	}
}

// TestInfinityArithmeticOrder pins the order of checks the goldens'
// operand grid does not reach, and the finite results that would land
// on an infinity's fields.
func TestInfinityArithmeticOrder(t *testing.T) {
	big := Interval{math.MaxInt32, math.MaxInt32, math.MaxInt64 - 1} // largest finite
	negBig := Interval{-math.MaxInt32, -math.MaxInt32, -math.MaxInt64}
	for _, c := range []struct {
		name string
		f    func() (Interval, error)
		want Interval
		err  error
	}{
		// Division by zero is checked before anything about infinity.
		{"inf / 0", func() (Interval, error) { return Infinity.Div(0) }, Interval{}, ErrDivisionByZero},
		{"inf * NaN", func() (Interval, error) { return Infinity.Mul(math.NaN()) }, Interval{}, ErrOutOfRange},
		{"-inf / -Inf", func() (Interval, error) { return NegInfinity.Div(math.Inf(-1)) }, Interval{}, ErrOutOfRange},
		{"-inf * -2", func() (Interval, error) { return NegInfinity.Mul(-2) }, Infinity, nil},
		// A finite interval times ±Inf takes the span's sign, not a field's.
		{"(1 mon -29 days) * Inf", func() (Interval, error) { return Interval{Months: 1, Days: -29}.Mul(math.Inf(1)) }, Infinity, nil},
		{"(-1 mon +29 days) * Inf", func() (Interval, error) { return Interval{Months: -1, Days: 29}.Mul(math.Inf(1)) }, NegInfinity, nil},
		{"(1 mon -30 days) * Inf", func() (Interval, error) { return Interval{Months: 1, Days: -30}.Mul(math.Inf(1)) }, Interval{}, ErrOutOfRange},
		// Finite arithmetic that lands exactly on an infinity's fields.
		{"largest + 1µs", func() (Interval, error) { return big.Add(Interval{Micros: 1}) }, Interval{}, ErrOutOfRange},
		{"-(−largest)", func() (Interval, error) { return negBig.Neg() }, Interval{}, ErrOutOfRange},
		{"largest - (-1µs)", func() (Interval, error) { return big.Sub(Interval{Micros: -1}) }, Interval{}, ErrOutOfRange},
		{"largest + 0", func() (Interval, error) { return big.Add(Interval{}) }, big, nil},
		// The infinities pass through justify and trunc untouched, even
		// for a unit trunc would otherwise refuse.
		{"justify_interval(-inf)", func() (Interval, error) { return NegInfinity.JustifyInterval() }, NegInfinity, nil},
		{"date_trunc('week', inf)", func() (Interval, error) { return Infinity.Trunc("week") }, Infinity, nil},
	} {
		got, err := c.f()
		if !errors.Is(err, c.err) || (c.err == nil && got != c.want) {
			t.Errorf("%s = %#v, %v; want %#v, %v", c.name, got, err, c.want, c.err)
		}
	}
	// timestamp - interval negates checked (Postgres 17), so a finite
	// field at its minimum fails even against an infinite timestamp,
	// while the infinities negate cleanly.
	if _, err := SubFrom(tsInfinity, Interval{Days: math.MinInt32}); !errors.Is(err, ErrOutOfRange) {
		t.Errorf("infinity - '-2147483648 days': %v", err)
	}
	if ts, err := SubFrom(0, NegInfinity); err != nil || ts != tsInfinity {
		t.Errorf("epoch - -infinity = %d, %v", ts, err)
	}
	if _, err := SubFrom(tsNegInfinity, NegInfinity); !errors.Is(err, ErrTimestampOutOfRange) {
		t.Errorf("-infinity - -infinity: %v", err)
	}
}

// TestInfinityParts: extract and date_part of an infinity give ±Inf
// for the growing units and ErrNoPart (NULL) for the cyclic ones, and
// refuse units as Postgres 17's NonFiniteIntervalPart does — which
// differs from the finite path for the reserved words.
func TestInfinityParts(t *testing.T) {
	for _, c := range []struct {
		unit  string
		iv    Interval
		sign  int // ±1 infinite, 0 NULL
		state string
	}{
		{"hour", Infinity, 1, ""}, {"Years", NegInfinity, -1, ""}, {"epoch", NegInfinity, -1, ""},
		{"minute", Infinity, 0, ""}, {"quarter", NegInfinity, 0, ""}, {"mm", Infinity, 0, ""},
		{"week", Infinity, 0, "0A000"}, {"dow", Infinity, 0, "0A000"}, {"now", Infinity, 0, "0A000"},
		{"bogus", Infinity, 0, "22023"}, {"ago", Infinity, 0, "22023"},
	} {
		d, derr := c.iv.Extract(c.unit)
		f, ferr := c.iv.Part(c.unit)
		switch {
		case c.state != "":
			if sqlstate(derr) != c.state || sqlstate(ferr) != c.state {
				t.Errorf("%s of %v: %v / %v, want %s", c.unit, c.iv, derr, ferr, c.state)
			}
		case c.sign == 0:
			if !errors.Is(derr, ErrNoPart) || !errors.Is(ferr, ErrNoPart) {
				t.Errorf("%s of %v: %v / %v, want NULL", c.unit, c.iv, derr, ferr)
			}
		default:
			if derr != nil || ferr != nil || !d.IsInf(c.sign) || !math.IsInf(f, c.sign) {
				t.Errorf("%s of %v: %v %v / %v %v", c.unit, c.iv, d, derr, f, ferr)
			}
		}
	}
	// The finite path still says "not recognized" for a reserved word.
	if _, err := (Interval{Days: 1}).Extract("now"); sqlstate(err) != "22023" {
		t.Errorf("extract(now from '1 day'): %v", err)
	}
}
