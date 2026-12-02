package interval

// style.go: interval output in Postgres's other IntervalStyles (N-069).
// format.go writes the default, "postgres"; Postgres's EncodeInterval
// has three more, chosen per session by SET intervalstyle. Its manual's
// table of examples (one year two months, three days 4:05:06, and the
// mixed -1 year -2 mons +3 days -04:05:06) reads:
//
//	style             year-month       day-time                         mixed
//	sql_standard      1-2              3 4:05:06                        -1-2 +3 -4:05:06
//	postgres          1 year 2 mons    3 days 04:05:06                  -1 year -2 mons +3 days -04:05:06
//	postgres_verbose  @ 1 year 2 mons  @ 3 days 4 hours 5 mins 6 secs   @ 1 year 2 mons -3 days 4 hours 5 mins 6 secs ago
//	iso_8601          P1Y2M            P3DT4H5M6S                       P-1Y-2M3DT-4H-5M-6S
//
// Every style starts from the same fields interval2itm gives (years and
// months from the month count, the clock split into hours, minutes,
// seconds and microseconds, each truncated toward zero so it keeps the
// sign), and the functions below follow EncodeInterval's branches line
// for line.

import (
	"strconv"
	"strings"
)

// Style is an IntervalStyle setting.
type Style uint8

const (
	StylePostgres        Style = iota // the default: format.go
	StylePostgresVerbose              // @ 1 year 2 mons ... ago
	StyleSQLStandard                  // 1-2, 3 4:05:06
	StyleISO8601                      // P1Y2M3DT4H5M6S
)

// String is the style's setting name, as SHOW intervalstyle prints it.
func (s Style) String() string {
	switch s {
	case StylePostgresVerbose:
		return "postgres_verbose"
	case StyleSQLStandard:
		return "sql_standard"
	case StyleISO8601:
		return "iso_8601"
	}
	return "postgres"
}

// ParseStyle reads a SET intervalstyle value, case-insensitively and
// ignoring surrounding space, as Postgres's enum GUCs are read.
func ParseStyle(s string) (Style, bool) {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "postgres":
		return StylePostgres, true
	case "postgres_verbose":
		return StylePostgresVerbose, true
	case "sql_standard":
		return StyleSQLStandard, true
	case "iso_8601":
		return StyleISO8601, true
	}
	return StylePostgres, false
}

// StyleNames lists the settings ParseStyle accepts, for the refusal's
// hint (Postgres: "Available values: postgres, postgres_verbose,
// sql_standard, iso_8601.").
const StyleNames = "postgres, postgres_verbose, sql_standard, iso_8601"

// itm is interval2itm's breakdown of an interval.
type itm struct {
	year, mon, mday, hour, min, sec, fsec int64
}

func (iv Interval) itm() itm {
	t := iv.Micros
	hour := t / MicrosPerHour
	t -= hour * MicrosPerHour
	min := t / MicrosPerMinute
	t -= min * MicrosPerMinute
	sec := t / MicrosPerSecond
	return itm{
		year: int64(iv.Months / MonthsPerYear),
		mon:  int64(iv.Months % MonthsPerYear),
		mday: int64(iv.Days),
		hour: hour,
		min:  min,
		sec:  sec,
		fsec: t - sec*MicrosPerSecond,
	}
}

// AppendStyle appends the interval's text in the given IntervalStyle.
// The infinities print as "infinity" and "-infinity" in every style.
func (iv Interval) AppendStyle(buf []byte, s Style) []byte {
	if !iv.IsFinite() {
		return appendSpecial(buf, iv)
	}
	switch s {
	case StylePostgresVerbose:
		return iv.appendVerbose(buf)
	case StyleSQLStandard:
		return iv.appendSQLStandard(buf)
	case StyleISO8601:
		return iv.appendISO8601(buf)
	}
	return iv.AppendText(buf)
}

// StyleText is AppendStyle as a string.
func (iv Interval) StyleText(s Style) string { return string(iv.AppendStyle(nil, s)) }

// appendSeconds is datetime.c's AppendSeconds: |sec|, zero-padded to
// two digits when fill, then .ffffff without trailing zeros if there is
// a fraction. The sign is the caller's to write.
func appendSeconds(buf []byte, sec, fsec int64, fill bool) []byte {
	width := 1
	if fill {
		width = 2
	}
	buf = appendPadded(buf, uabs(sec), width)
	if fsec != 0 {
		buf = appendFraction(buf, uabs(fsec))
	}
	return buf
}

// appendSQLStandard is the sql_standard branch. A value whose fields all
// share one sign, and that is either year-month or day-time, is the SQL
// standard's own form with one leading sign: 1-2, -3 4:05:06, 4:05:06.
// Anything else (mixed signs, or both halves) prints every part with an
// explicit sign so it cannot be misread: +1-2 +3 +4:05:06.
func (iv Interval) appendSQLStandard(buf []byte) []byte {
	f := iv.itm()
	hasNeg := f.year < 0 || f.mon < 0 || f.mday < 0 || f.hour < 0 || f.min < 0 || f.sec < 0 || f.fsec < 0
	hasPos := f.year > 0 || f.mon > 0 || f.mday > 0 || f.hour > 0 || f.min > 0 || f.sec > 0 || f.fsec > 0
	hasYearMonth := f.year != 0 || f.mon != 0
	hasDayTime := f.mday != 0 || f.hour != 0 || f.min != 0 || f.sec != 0 || f.fsec != 0
	standard := !(hasNeg && hasPos) && !(hasYearMonth && hasDayTime)
	if hasNeg && standard {
		buf = append(buf, '-')
		f = itm{-f.year, -f.mon, -f.mday, -f.hour, -f.min, -f.sec, -f.fsec}
	}
	sign := func(neg bool) byte {
		if neg {
			return '-'
		}
		return '+'
	}
	switch {
	case !hasNeg && !hasPos:
		return append(buf, '0')
	case !standard:
		buf = append(buf, sign(f.year < 0 || f.mon < 0))
		buf = strconv.AppendUint(buf, uabs(f.year), 10)
		buf = append(buf, '-')
		buf = strconv.AppendUint(buf, uabs(f.mon), 10)
		buf = append(buf, ' ', sign(f.mday < 0))
		buf = strconv.AppendUint(buf, uabs(f.mday), 10)
		buf = append(buf, ' ', sign(f.hour < 0 || f.min < 0 || f.sec < 0 || f.fsec < 0))
		buf = strconv.AppendUint(buf, uabs(f.hour), 10)
		buf = append(buf, ':')
		buf = appendPadded(buf, uabs(f.min), 2)
		buf = append(buf, ':')
		return appendSeconds(buf, f.sec, f.fsec, true)
	case hasYearMonth:
		buf = strconv.AppendInt(buf, f.year, 10)
		buf = append(buf, '-')
		return strconv.AppendInt(buf, f.mon, 10)
	}
	if f.mday != 0 {
		buf = strconv.AppendInt(buf, f.mday, 10)
		buf = append(buf, ' ')
	}
	buf = strconv.AppendInt(buf, f.hour, 10)
	buf = append(buf, ':')
	buf = appendPadded(buf, uabs(f.min), 2)
	buf = append(buf, ':')
	return appendSeconds(buf, f.sec, f.fsec, true)
}

// appendISO8601 is the iso_8601 branch: ISO 8601's "time-intervals by
// duration only", P[nY][nM][nD][T[nH][nM][nS]], each nonzero field with
// its own sign. Zero is PT0S, so that something prints.
func (iv Interval) appendISO8601(buf []byte) []byte {
	f := iv.itm()
	if f == (itm{}) {
		return append(buf, "PT0S"...)
	}
	part := func(v int64, unit byte) {
		if v != 0 {
			buf = strconv.AppendInt(buf, v, 10)
			buf = append(buf, unit)
		}
	}
	buf = append(buf, 'P')
	part(f.year, 'Y')
	part(f.mon, 'M')
	part(f.mday, 'D')
	if f.hour != 0 || f.min != 0 || f.sec != 0 || f.fsec != 0 {
		buf = append(buf, 'T')
	}
	part(f.hour, 'H')
	part(f.min, 'M')
	if f.sec != 0 || f.fsec != 0 {
		if f.sec < 0 || f.fsec < 0 {
			buf = append(buf, '-')
		}
		buf = appendSeconds(buf, f.sec, f.fsec, false)
		buf = append(buf, 'S')
	}
	return buf
}

// appendVerbose is the postgres_verbose branch: "@", then each nonzero
// field as "n unit(s)", seconds as "n.f secs". The first nonzero field's
// sign decides the direction: a negative one makes the value "ago" and
// prints the fields as their magnitudes, and a later field whose sign
// differs from the first then prints negated (so the minus marks the
// exception). Zero is "@ 0".
func (iv Interval) appendVerbose(buf []byte) []byte {
	f := iv.itm()
	isZero, isBefore := true, false
	buf = append(buf, '@')
	part := func(v int64, unit string) {
		if v == 0 {
			return
		}
		if isZero {
			isBefore = v < 0
			if v < 0 {
				v = -v
			}
		} else if isBefore {
			v = -v
		}
		buf = append(buf, ' ')
		buf = strconv.AppendInt(buf, v, 10)
		buf = append(buf, ' ')
		buf = append(buf, unit...)
		if v != 1 {
			buf = append(buf, 's')
		}
		isZero = false
	}
	part(f.year, "year")
	part(f.mon, "mon")
	part(f.mday, "day")
	part(f.hour, "hour")
	part(f.min, "min")
	if f.sec != 0 || f.fsec != 0 {
		buf = append(buf, ' ')
		if f.sec < 0 || (f.sec == 0 && f.fsec < 0) {
			if isZero {
				isBefore = true
			} else if !isBefore {
				buf = append(buf, '-')
			}
		} else if isBefore {
			buf = append(buf, '-')
		}
		buf = appendSeconds(buf, f.sec, f.fsec, false)
		buf = append(buf, " sec"...)
		if uabs(f.sec) != 1 || f.fsec != 0 {
			buf = append(buf, 's')
		}
		isZero = false
	}
	if isZero {
		buf = append(buf, " 0"...)
	}
	if isBefore {
		buf = append(buf, " ago"...)
	}
	return buf
}
