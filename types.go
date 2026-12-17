package bytdb

// types.go: the date/time and UUID value representations. bytdb keeps
// its storage layer small by giving these types integer and byte
// runtime representations — the same kinds the tuple encoding already
// orders correctly — and defining the text syntax here, once, for the
// SQL layer and wire server to share:
//
//	TTimestamp     int64  microseconds since the Unix epoch, always UTC
//	TTimestampNTZ  int64  the same count for a wall-clock reading taken as UTC
//	TDate          int64  days since the Unix epoch
//	TUUID          []byte 16 bytes, ordered bytewise (RFC 4122 order)
//
// Microseconds match Postgres's own timestamp resolution, and int64
// micros cover the years 290,000 BCE..CE — no range gymnastics needed.

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"strconv"
	"strings"
	"time"

	"github.com/rohanthewiz/bytdb/decimal"
	"github.com/rohanthewiz/bytdb/internal/tz"
	"github.com/rohanthewiz/serr"
)

// tsLayouts are the timestamp text forms accepted, most specific
// first: ISO date-time with optional fraction and zone (space or 'T'
// separated), then a bare date, which reads as its midnight UTC.
var tsLayouts = []string{
	"2006-01-02 15:04:05.999999999Z07:00",
	"2006-01-02 15:04:05.999999999Z0700",
	"2006-01-02 15:04:05.999999999-07",
	"2006-01-02 15:04:05.999999999",
	"2006-01-02T15:04:05.999999999Z07:00",
	"2006-01-02T15:04:05.999999999Z0700",
	"2006-01-02T15:04:05.999999999-07",
	"2006-01-02T15:04:05.999999999",
	// Without seconds, as Postgres also accepts ('2024-02-29 12:00').
	"2006-01-02 15:04Z07:00",
	"2006-01-02 15:04-07",
	"2006-01-02 15:04",
	"2006-01-02T15:04Z07:00",
	"2006-01-02T15:04",
	"2006-01-02",
	// Unpadded month and day ('2024-2-9'), and the compact ISO date.
	"2006-1-2 15:04:05.999999999",
	"2006-1-2",
	"20060102",
}

// Timestamp sentinels for Postgres's special values. 'infinity' and
// '-infinity' are the extreme instants, so they order after and before
// every finite timestamp exactly as Postgres orders them, and render
// back as the words; the wire's binary format uses the same two int64
// values for them.
const (
	TimestampInfinity    = math.MaxInt64
	TimestampNegInfinity = math.MinInt64
)

// specialTime reads Postgres's special date/time input words, relative
// to now. ok is false for anything else.
//
// Text that starts with a digit is never one of the words, and is
// turned away before the case fold: every ordinary date and timestamp
// starts with its year, and strings.ToLower allocated a lowered copy of
// each one holding an uppercase 'T' (NP-41).
func specialTime(s string, now time.Time) (micros int64, ok bool) {
	if s == "" || (s[0] >= '0' && s[0] <= '9') {
		return 0, false
	}
	day := func(offset int) int64 {
		u := now.UTC()
		return time.Date(u.Year(), u.Month(), u.Day()+offset, 0, 0, 0, 0, time.UTC).UnixMicro()
	}
	switch strings.ToLower(s) {
	case "epoch":
		return 0, true
	case "infinity", "+infinity":
		return TimestampInfinity, true
	case "-infinity":
		return TimestampNegInfinity, true
	case "now":
		return now.UnixMicro(), true
	case "today":
		return day(0), true
	case "tomorrow":
		return day(1), true
	case "yesterday":
		return day(-1), true
	}
	return 0, false
}

// splitZoneName splits a trailing zone name off a timestamp: one of
// Postgres's time zone abbreviations (' UTC', ' Z', ' PST', ' CET',
// ' MSK', any case) or a tzdata name (' America/New_York'). zone is nil
// when there is none, or the trailing word is not a zone. tz.ForInput
// resolves the word through a cache, so a bulk load of such text no
// longer reads the zone's file per value (N-129).
func splitZoneName(s string) (rest string, zone *tz.Zone) {
	i := strings.LastIndexByte(s, ' ')
	if i < 0 {
		return s, nil
	}
	if z := tz.ForInput(s[i+1:]); z != nil {
		return strings.TrimSpace(s[:i]), z
	}
	return s, nil
}

// splitEra strips a trailing era word from date/time text (N-115): BC
// or AD, any case, standing on its own after a space, or right after a
// digit ('0050-01-01BC'), as Postgres's tokenizer splits it. bc reports
// BC; ok is false when there is none. Postgres prints BC after
// everything else ('0050-01-01 12:00:00+00 BC'), so that is where it is
// looked for; ParseTimestamp also looks once more after a zone name is
// split off ('... BC America/New_York').
func splitEra(s string) (rest string, bc, ok bool) {
	if len(s) < 3 {
		return s, false, false
	}
	w := s[len(s)-2:]
	switch {
	case strings.EqualFold(w, "bc"):
		bc = true
	case strings.EqualFold(w, "ad"):
	default:
		return s, false, false
	}
	rest = s[:len(s)-2]
	if c := rest[len(rest)-1]; c != ' ' && c != '\t' && (c < '0' || c > '9') {
		return s, false, false // a word that ends in "ad" (Asia/Baghdad)
	}
	return strings.TrimSpace(rest), bc, true
}

// bcCycleDays is the length of the Gregorian calendar's 400-year cycle in
// days, after which every month and day, leap days included, repeat.
const bcCycleDays = 146097

// bcYearText rewrites the year of BC date/time text (the era word already
// split off) to a positive year Go's parser takes, and returns the days
// to subtract from what it parses (N-115). Year Y BC is astronomical
// year 1-Y (1 BC is year 0, a leap year). The text gets the year in
// 1200..1599 congruent to it mod 400, so a leap day is valid exactly
// where it is valid in the BC year ('0005-02-29 BC' is, '0002-02-29 BC'
// is not), and the parsed instant is moved back by whole 400-year
// cycles, which keeps month, day and time. Years before 1600 also
// predate every tzdata transition, so a zone name reads the zone's
// earliest (local mean time) offset there, which is the one Postgres
// uses for a BC time.
//
// Only the four-digit year forms are rewritten: 'YYYY-...' and the
// compact 'YYYYMMDD', the only shapes the layouts read a year in. Any
// other text goes through unchanged and fails to parse as it would
// have. Year 0 is not a year (22008, as in Postgres).
func bcYearText(s string) (string, int64, error) {
	n := 0
	for n < len(s) && s[n] >= '0' && s[n] <= '9' {
		n++
	}
	if !(n == 4 && len(s) > 4 && s[4] == '-') && n != 8 {
		return s, 0, nil
	}
	y, _ := strconv.Atoi(s[:4])
	if y == 0 {
		return "", 0, errFieldRange(s + " BC")
	}
	a := 1 - y                   // astronomical year
	yy := (a%400+400)%400 + 1200 // same leap pattern, before any zone transition
	cycles := (yy - a) / 400
	return strconv.Itoa(yy) + s[4:], int64(cycles) * bcCycleDays, nil
}

// minDateDays is Postgres's earliest date, 4714-11-24 BC (Julian day 0),
// in days since the Unix epoch: date and timestamp input before it is
// out of range there (DATETIME_MIN_JULIAN), and so here (N-115).
const minDateDays = -2440588

// layoutHasZone reports whether a tsLayouts entry reads a numeric zone
// offset (Z07:00, Z0700, -07), in which case the text's own offset fixes
// the instant and a trailing zone name has nothing to place.
func layoutHasZone(layout string) bool { return strings.Contains(layout, "07") }

// inZone reads t's clock fields, parsed as UTC, as a wall time in zone
// (N-135): the zone's offset at that wall time, a DST gap or overlap
// resolved as Postgres resolves it, and a fixed or dynamic abbreviation
// as Postgres defines it. Go's ParseInLocation did this before, and
// picked the other reading in both a gap and an overlap.
func inZone(t time.Time, layout string, zone *tz.Zone) int64 {
	if zone == nil || layoutHasZone(layout) {
		return t.UnixMicro()
	}
	return zone.Instant(t.Unix())*1_000_000 + int64(t.Nanosecond()/1000)
}

// wallClock is t's clock fields read as UTC, whatever offset the text
// gave: a timestamp without time zone's reading of it (N-124). Postgres's
// timestamp_in parses a zone or offset and then drops it, so
// '2024-01-01 12:00+05'::timestamp is 12:00, not 07:00. time.Parse put
// the offset in t's location, so adding it back recovers the written
// clock; a text without one parsed as UTC already.
func wallClock(t time.Time) int64 {
	_, off := t.Zone()
	return t.UnixMicro() + int64(off)*1_000_000
}

// ParseTimestamp reads Postgres-style timestamp text ('2024-01-02
// 03:04:05.123456+00', T-separated ISO 8601, or a bare date) to
// microseconds since the Unix epoch: timestamptz input. Text without a
// zone is read as UTC, the session time zone.
//
// Beyond those (deep-look D-55): the time without seconds, unpadded
// dates, a trailing zone name (a Postgres abbreviation such as UTC, Z,
// PST or CET, or an IANA name such as America/New_York, which places a
// zone-less time in that zone), and the special words epoch, infinity,
// -infinity, now, today, tomorrow and yesterday.
func ParseTimestamp(s string) (int64, error) { return parseTimestamp(s, false) }

// ParseTimestampNTZ reads the same text as ParseTimestamp for a
// timestamp without time zone (TTimestampNTZ, N-124): the clock as
// written, any zone offset or zone name in the text checked for syntax
// and then ignored, as Postgres's timestamp_in ignores it
// ('2024-01-01 12:00 America/New_York'::timestamp is 12:00). The
// special words read as they do for timestamptz under a UTC session:
// now is the current UTC clock, today its midnight.
func ParseTimestampNTZ(s string) (int64, error) { return parseTimestamp(s, true) }

// parseTimestamp is ParseTimestamp (naive false) and ParseTimestampNTZ
// (naive true). The two share every step but the last, which either
// places the parsed clock in its zone (an instant) or keeps the clock.
func parseTimestamp(s string, naive bool) (int64, error) {
	s = strings.TrimSpace(s)
	if v, ok := specialTime(s, time.Now()); ok {
		return v, nil
	}
	orig := s
	s, bc, era := splitEra(s)
	var zone *tz.Zone
	if rest, z := splitZoneName(s); z != nil {
		s, zone = rest, z
		if !era {
			s, bc, _ = splitEra(s) // '... BC America/New_York'
		}
	}
	// A BC year parses as a positive year with the same calendar, and
	// the instant moves back after (bcYearText, N-115).
	var shiftDays int64
	if bc {
		var err error
		if s, shiftDays, err = bcYearText(s); err != nil {
			return 0, err
		}
	}
	if !bc && writtenYearZero(s) {
		// Year 0000 is not a year; 1 BC is written as such (22008, as
		// Postgres refuses it). The written year decides, not the
		// instant: '0001-01-01 00:30:00+01' is a valid time in 1 BC.
		return 0, errFieldRange(orig)
	}
	v, err := parseTimestampText(s, zone, naive)
	if err != nil || !bc {
		return v, err
	}
	v -= shiftDays * 86_400_000_000
	if v < minDateDays*86_400_000_000 {
		return 0, serr.New("timestamp out of range", "value", orig)
	}
	return v, nil
}

// writtenYearZero reports whether date/time text writes year 0000, in
// either of the shapes a year is read in ('0000-...', '0000MMDD').
func writtenYearZero(s string) bool {
	return strings.HasPrefix(s, "0000") && (len(s) == 8 || (len(s) > 4 && s[4] == '-'))
}

// parseTimestampText is ParseTimestamp's layout search over text whose
// special words, era and zone name are already handled. naive keeps the
// written clock (wallClock) instead of placing it in a zone.
func parseTimestampText(s string, zone *tz.Zone, naive bool) (int64, error) {
	// The shape picks the layout for the common forms (tsLayoutFor);
	// only text it cannot place, or that fails the pick, tries every
	// layout in order. The text is parsed as UTC and a zone name applied
	// after (inZone).
	place := func(t time.Time, layout string) int64 {
		if naive {
			return wallClock(t)
		}
		return inZone(t, layout, zone)
	}
	if layout := tsLayoutFor(s); layout != "" {
		if t, err := time.Parse(layout, s); err == nil {
			return place(t, layout), nil
		}
	}
	var rangeErr bool
	for _, layout := range tsLayouts {
		t, err := time.Parse(layout, s)
		if err == nil {
			return place(t, layout), nil
		}
		rangeErr = rangeErr || isFieldRangeErr(err)
	}
	if rangeErr {
		return 0, errFieldRange(s)
	}
	return 0, serr.New("invalid input syntax for type timestamp", "value", s)
}

// tsLayoutFor picks, from the text's shape alone, the tsLayouts entry
// that parses the common ISO forms: 'YYYY-MM-DD', and 'YYYY-MM-DD',
// a space or 'T', then 'hh:mm' with optional ':ss' and fraction, and an
// optional zone (Z, ±hh:mm, ±hhmm, ±hh). It returns "" for any other
// shape.
//
// ParseTimestamp tried the layouts in order, and every miss cost a full
// time.Parse and an allocated *time.ParseError: three for a plain
// '2024-01-02 03:04:05', seven with a 'T', thirteen for a bare date
// (NP-41). The pick is only a first try, so a wrong guess costs one
// parse, never a different result: a failure falls back to the loop,
// which keeps its error reporting. A success must also be the loop's
// result, so the pick is always the first layout in tsLayouts that can
// accept the shape: each layout before it needs a separator, a seconds
// field or a zone form the text lacks. TestNP41TimestampLayoutPick
// checks that against the loop.
func tsLayoutFor(s string) string {
	if len(s) < 10 || s[4] != '-' || s[7] != '-' {
		return ""
	}
	if len(s) == 10 {
		return "2006-01-02"
	}
	if len(s) < 16 || s[13] != ':' {
		return ""
	}
	t := s[10] == 'T'
	if !t && s[10] != ' ' {
		return ""
	}
	rest := s[16:]
	if rest == "" || rest[0] != ':' {
		// No seconds. There is no 'T' form with a ±hh zone.
		switch tsZoneShape(rest) {
		case tsZoneNone:
			return tsPick(t, "2006-01-02T15:04", "2006-01-02 15:04")
		case tsZoneColon:
			return tsPick(t, "2006-01-02T15:04Z07:00", "2006-01-02 15:04Z07:00")
		case tsZoneHH:
			return tsPick(t, "", "2006-01-02 15:04-07")
		}
		return ""
	}
	if len(rest) < 3 {
		return ""
	}
	rest = rest[3:] // ":ss"
	if rest != "" && rest[0] == '.' {
		i := 1
		for i < len(rest) && rest[i] >= '0' && rest[i] <= '9' {
			i++
		}
		rest = rest[i:]
	}
	switch tsZoneShape(rest) {
	case tsZoneNone:
		return tsPick(t, "2006-01-02T15:04:05.999999999", "2006-01-02 15:04:05.999999999")
	case tsZoneColon:
		return tsPick(t, "2006-01-02T15:04:05.999999999Z07:00", "2006-01-02 15:04:05.999999999Z07:00")
	case tsZoneHHMM:
		return tsPick(t, "2006-01-02T15:04:05.999999999Z0700", "2006-01-02 15:04:05.999999999Z0700")
	case tsZoneHH:
		return tsPick(t, "2006-01-02T15:04:05.999999999-07", "2006-01-02 15:04:05.999999999-07")
	}
	return ""
}

// tsPick returns a if c, b otherwise: the T-separated layout or the space-separated one.
func tsPick(c bool, a, b string) string {
	if c {
		return a
	}
	return b
}

// Zone shapes tsLayoutFor tells apart. tsZoneColon covers "Z" as well
// as ±hh:mm, since the Z07:00 layouts, which come first, accept both.
const (
	tsZoneOther = iota
	tsZoneNone
	tsZoneColon
	tsZoneHHMM
	tsZoneHH
)

// tsZoneShape classifies what follows a timestamp's time of day.
func tsZoneShape(z string) int {
	switch {
	case z == "":
		return tsZoneNone
	case z == "Z":
		return tsZoneColon
	case z[0] != '+' && z[0] != '-':
		return tsZoneOther
	case len(z) == 6 && z[3] == ':':
		return tsZoneColon
	case len(z) == 5:
		return tsZoneHHMM
	case len(z) == 3:
		return tsZoneHH
	}
	return tsZoneOther
}

// isFieldRangeErr reports whether a time.Parse failure is a field out
// of its range (month 13, February 30, hour 25) rather than text of
// the wrong shape. Go's parser says "month out of range", "day out of
// range" and so on in the *time.ParseError's Message.
func isFieldRangeErr(err error) bool {
	var pe *time.ParseError
	return errors.As(err, &pe) && strings.HasSuffix(pe.Message, " out of range")
}

// errFieldRange is datetime.c's DTERR_FIELD_OVERFLOW report, for a date
// or timestamp whose text has the right shape but a field outside its
// range: '2024-13-01' or '2024-02-30'. Postgres raises it as 22008
// (datetime_field_overflow), apart from a malformed string's 22007
// (N-066).
func errFieldRange(s string) error {
	return serr.New("date/time field value out of range", "value", s)
}

// ParseBool reads Postgres's boolean input forms, case-insensitively and
// ignoring surrounding space: true/false, yes/no, on/off, 1/0, and any
// unique prefix of true, false, yes or no ('t', 'fa', 'y'), which is
// what Postgres's boolin accepts. strconv.ParseBool, used before,
// refused yes/no/on/off (deep-look D-55).
func ParseBool(s string) (bool, error) {
	t := strings.ToLower(strings.TrimSpace(s))
	switch t {
	case "1", "on":
		return true, nil
	case "0", "off":
		return false, nil
	}
	if t != "" {
		for _, w := range []struct {
			word string
			val  bool
		}{{"true", true}, {"false", false}, {"yes", true}, {"no", false}} {
			if strings.HasPrefix(w.word, t) {
				return w.val, nil
			}
		}
	}
	return false, serr.New("invalid input syntax for type boolean", "value", s)
}

// FormatFloat renders a float64 the way Postgres's float8 output does
// (extra_float_digits = 1, its default since Postgres 12): the shortest
// digits that round-trip, positional for decimal exponents from -4 to
// 14 and scientific outside that ("1e+15", "1e-05"), and NaN / Infinity
// / -Infinity spelled out. Go's %g switches to scientific after six
// digits, so 1000000 printed as "1e+06" where Postgres prints 1000000,
// on the wire and in ::text (deep-look D-24, D-55).
func FormatFloat(f float64) string {
	return string(AppendFloat(nil, f))
}

// AppendFloat appends FormatFloat's rendering of f to dst. The Append
// forms of the formatters let the wire server encode a result row into
// one reused buffer instead of allocating a string per value (deep-look
// D-41); the Format forms wrap them.
func AppendFloat(dst []byte, f float64) []byte {
	switch {
	case math.IsNaN(f):
		return append(dst, "NaN"...)
	case math.IsInf(f, 1):
		return append(dst, "Infinity"...)
	case math.IsInf(f, -1):
		return append(dst, "-Infinity"...)
	}
	start := len(dst)
	dst = strconv.AppendFloat(dst, f, 'e', -1, 64) // shortest digits, e.g. "1.25e+08"
	if f == 0 {
		return bytes.TrimSuffix(dst, []byte("e+00")) // "0" or "-0", as Postgres prints
	}
	// The exponent: everything after the 'e', a sign and two or three
	// digits.
	e, neg := 0, false
	for i := len(dst) - 1; i > start; i-- {
		if dst[i] == 'e' {
			neg = dst[i+1] == '-'
			for _, c := range dst[i+2:] {
				e = e*10 + int(c-'0')
			}
			break
		}
	}
	if neg {
		e = -e
	}
	if e < -4 || e >= 15 {
		return dst // Go pads the exponent to two digits, as Postgres does
	}
	return eToFixed(dst, start, e)
}

// eToFixed rewrites the scientific form AppendFloat just wrote at
// dst[start:] ("-1.2345e+02") as positional ("-123.45"), from the same
// digits. Formatting a second time with 'f' gave the same answer, since
// both forms print the shortest round-tripping digits, but it ran the
// shortest-digit search twice for every float in that range, which is
// nearly every float a table holds (NP-48).
//
//	digits d1 d2 ... dn, exponent e    (value = d1.d2...dn × 10^e)
//	e >= 0, n <= e+1:  d1...dn 0...0                (e+1-n zeros)
//	e >= 0, n >  e+1:  d1...d(e+1) . d(e+2)...dn
//	e <  0:            0 . 0...0 d1...dn            (-e-1 zeros)
func eToFixed(dst []byte, start, e int) []byte {
	// Collect the digits (at most 17 for a float64's shortest form)
	// before overwriting the text they come from.
	var dig [24]byte
	n, neg := 0, false
	for _, c := range dst[start:] {
		if c == 'e' {
			break
		}
		if c == '-' {
			neg = true
		} else if c != '.' {
			dig[n] = c
			n++
		}
	}
	dst = dst[:start]
	if neg {
		dst = append(dst, '-')
	}
	if e < 0 {
		dst = append(dst, '0', '.')
		for range -e - 1 {
			dst = append(dst, '0')
		}
		return append(dst, dig[:n]...)
	}
	if ip := e + 1; n <= ip {
		dst = append(dst, dig[:n]...)
		for range ip - n {
			dst = append(dst, '0')
		}
		return dst
	}
	dst = append(dst, dig[:e+1]...)
	dst = append(dst, '.')
	return append(dst, dig[e+1:n]...)
}

// FormatTimestamp renders micros-since-epoch the way Postgres renders
// a UTC timestamptz — '2024-01-02 03:04:05.123456+00', fraction
// omitted when zero — which is the exact form client libraries parse.
func FormatTimestamp(micros int64) string {
	return string(AppendTimestamp(nil, micros))
}

// AppendTimestamp appends FormatTimestamp's rendering to dst.
func AppendTimestamp(dst []byte, micros int64) []byte {
	return appendTimestamp(dst, micros, true)
}

// FormatTimestampNTZ renders a timestamp without time zone (N-124) the
// way Postgres's timestamp_out does: FormatTimestamp's text without the
// zone, '2024-01-02 03:04:05.123456', a BC year still ending in ' BC'.
func FormatTimestampNTZ(micros int64) string {
	return string(AppendTimestampNTZ(nil, micros))
}

// AppendTimestampNTZ appends FormatTimestampNTZ's rendering to dst.
func AppendTimestampNTZ(dst []byte, micros int64) []byte {
	return appendTimestamp(dst, micros, false)
}

// FormatTimestampKind renders micros as text of timestamp kind t:
// FormatTimestampNTZ for TTimestampNTZ, FormatTimestamp otherwise.
func FormatTimestampKind(micros int64, t ColType) string {
	if t == TTimestampNTZ {
		return FormatTimestampNTZ(micros)
	}
	return FormatTimestamp(micros)
}

// ParseTimestampKind reads text as timestamp kind t: ParseTimestampNTZ
// for TTimestampNTZ, ParseTimestamp otherwise.
func ParseTimestampKind(s string, t ColType) (int64, error) {
	if t == TTimestampNTZ {
		return ParseTimestampNTZ(s)
	}
	return ParseTimestamp(s)
}

// appendTimestamp is AppendTimestamp (zone true, the timestamptz form
// with '+00') and AppendTimestampNTZ (zone false).
func appendTimestamp(dst []byte, micros int64, zone bool) []byte {
	switch micros {
	case TimestampInfinity:
		return append(dst, "infinity"...)
	case TimestampNegInfinity:
		return append(dst, "-infinity"...)
	}
	t := time.UnixMicro(micros).UTC()
	bc := t.Year() <= 0
	if bc {
		dst = appendBCDate(dst, t)
		dst = t.AppendFormat(dst, " 15:04:05")
	} else {
		dst = t.AppendFormat(dst, "2006-01-02 15:04:05")
	}
	if frac := ((micros % 1e6) + 1e6) % 1e6; frac != 0 {
		// ".%06d" with its trailing zeros trimmed: .5 for 500000µs.
		var digits [7]byte
		digits[0] = '.'
		for i := 6; i >= 1; i-- {
			digits[i] = byte('0' + frac%10)
			frac /= 10
		}
		n := 7
		for digits[n-1] == '0' {
			n--
		}
		dst = append(dst, digits[:n]...)
	}
	if zone {
		dst = append(dst, "+00"...)
	}
	if bc {
		dst = append(dst, " BC"...) // after the zone, as Postgres prints it
	}
	return dst
}

// appendBCDate appends the date part of a time whose astronomical year
// is 0 or less the way Postgres prints it (N-115): the year counted
// back from 1 BC, padded to four digits, with month and day as usual;
// the caller adds " BC" at the end. Astronomical year 0 is 1 BC and -49
// is 50 BC, since there is no year 0. Go's own layout would print the
// astronomical year ("-0049-01-01"), which no Postgres client reads.
func appendBCDate(dst []byte, t time.Time) []byte {
	y := 1 - t.Year()
	if y < 1000 {
		dst = append(dst, '0')
		if y < 100 {
			dst = append(dst, '0')
			if y < 10 {
				dst = append(dst, '0')
			}
		}
	}
	dst = strconv.AppendInt(dst, int64(y), 10)
	return t.AppendFormat(dst, "-01-02")
}

// ParseDate reads 'YYYY-MM-DD' to days since the Unix epoch. Any
// timestamp form ParseTimestamp accepts is a date too, as in Postgres
// ('2024-01-02 23:30:00-05'::date is 2024-01-02): the date is the one
// written, and the time and zone are checked for syntax, then dropped —
// never applied, which could move the date across midnight. This is what
// lets the database/sql driver bind a time.Time to a date column: it
// sends every time.Time as '2006-01-02 15:04:05…' text in UTC, which
// lands on the UTC day, the same day the Go API truncates a time.Time to.
func ParseDate(s string) (int64, error) {
	s = strings.TrimSpace(s)
	if v, ok := specialTime(s, time.Now()); ok {
		switch v {
		case TimestampInfinity:
			return DateInfinity, nil
		case TimestampNegInfinity:
			return DateNegInfinity, nil
		}
		return floorDiv(v, 86400e6), nil
	}
	// A trailing zone name (UTC, GMT, Z, an IANA name) is accepted and
	// dropped, as the zone of a numeric offset already is, and as
	// Postgres's date_in does: '2024-01-02 UTC'::date is 2024-01-02
	// (NP-36). ParseTimestamp strips one with splitZoneName, and ParseDate
	// did not, so the same text read as a timestamp and failed as a date.
	orig := s
	s, bc, era := splitEra(s)
	if rest, zone := splitZoneName(s); zone != nil {
		s = rest
		if !era {
			s, bc, _ = splitEra(s)
		}
	}
	// A BC year parses as a positive year with the same calendar, and
	// the day moves back after (bcYearText, N-115).
	var shiftDays int64
	if bc {
		var err error
		if s, shiftDays, err = bcYearText(s); err != nil {
			return 0, err
		}
	}
	// The bare date first: by far the common input, and otherwise it
	// would be tried last, after every timestamp layout had failed.
	t, err := time.Parse("2006-01-02", s)
	if err != nil {
		parsed := false
		rangeErr := isFieldRangeErr(err)
		for _, layout := range tsLayouts {
			if t, err = time.Parse(layout, s); err == nil {
				parsed = true
				break
			}
			rangeErr = rangeErr || isFieldRangeErr(err)
		}
		if !parsed {
			// A layout that matched the shape but not a field's range
			// ('2024-13-01') is Postgres's field overflow, not a syntax
			// error. Only a layout that got as far as the field can say
			// so, so no shape-mismatched layout can claim it.
			if rangeErr {
				return 0, errFieldRange(s)
			}
			return 0, serr.New("invalid input syntax for type date", "value", s)
		}
	}
	// t.Date() reads the fields in t's own (parsed, fixed-offset)
	// location: the date as written, not the UTC date of that instant.
	// Rebuilding midnight UTC from them keeps the division exact, so
	// pre-1970 dates come out right too.
	y, m, d := t.Date()
	if y == 0 && !bc {
		return 0, errFieldRange(orig) // year 0000 is not a year (N-115)
	}
	days := floorDiv(time.Date(y, m, d, 0, 0, 0, 0, time.UTC).Unix(), 86400) - shiftDays
	if days < minDateDays {
		return 0, serr.New("date out of range", "value", orig)
	}
	return days, nil
}

// Date sentinels for 'infinity' and '-infinity', as for timestamps;
// the wire's binary date format uses int32's extremes for them.
const (
	DateInfinity    = math.MaxInt32
	DateNegInfinity = math.MinInt32
)

// DateToTimestamp is a date's midnight UTC as a timestamp, with date
// 'infinity' and '-infinity' becoming the timestamp ones (a plain
// days × micros-per-day turned date 'infinity' into a finite instant in
// the year 36040; found by N-053's corpus). Every other date fits:
// dates are int32-ranged, and 2^31 days of microseconds is far inside
// int64.
func DateToTimestamp(days int64) int64 {
	switch days {
	case DateInfinity:
		return TimestampInfinity
	case DateNegInfinity:
		return TimestampNegInfinity
	}
	return days * 86_400_000_000
}

// TimestampToDate is a timestamp's UTC day (floored, so instants before
// 1970 land on their own day), with the infinities mapped to the date
// ones.
func TimestampToDate(us int64) int64 {
	switch us {
	case TimestampInfinity:
		return DateInfinity
	case TimestampNegInfinity:
		return DateNegInfinity
	}
	return floorDiv(us, 86_400_000_000)
}

// floorDiv is integer division rounding toward negative infinity.
func floorDiv(a, b int64) int64 {
	q := a / b
	if a%b != 0 && (a < 0) != (b < 0) {
		q--
	}
	return q
}

// FormatDate renders days-since-epoch as 'YYYY-MM-DD'.
func FormatDate(days int64) string {
	return string(AppendDate(nil, days))
}

// AppendDate appends FormatDate's rendering to dst.
func AppendDate(dst []byte, days int64) []byte {
	switch days {
	case DateInfinity:
		return append(dst, "infinity"...)
	case DateNegInfinity:
		return append(dst, "-infinity"...)
	}
	t := time.Unix(days*86400, 0).UTC()
	if t.Year() <= 0 {
		return append(appendBCDate(dst, t), " BC"...) // N-115
	}
	return t.AppendFormat(dst, "2006-01-02")
}

// ParseUUID reads the canonical 8-4-4-4-12 form (case-insensitive;
// the undashed 32-hex form is also accepted) to its 16 bytes.
func ParseUUID(s string) ([]byte, error) {
	s = strings.TrimSpace(s)
	// Postgres also accepts the braced form, '{a0eebc99-...}'.
	if len(s) >= 2 && s[0] == '{' && s[len(s)-1] == '}' {
		s = s[1 : len(s)-1]
	}
	bad := func() ([]byte, error) {
		return nil, serr.New("invalid input syntax for type uuid", "value", s)
	}
	if len(s) == 36 {
		if s[8] != '-' || s[13] != '-' || s[18] != '-' || s[23] != '-' {
			return bad()
		}
		s = s[:8] + s[9:13] + s[14:18] + s[19:23] + s[24:]
	}
	if len(s) != 32 {
		return bad()
	}
	b, err := hex.DecodeString(s)
	if err != nil {
		return bad()
	}
	return b, nil
}

// FormatUUID renders 16 bytes in the canonical lowercase dashed form.
// Anything but 16 bytes is a programming error upstream; it renders
// hex-escaped rather than panicking so a corrupt value stays visible.
func FormatUUID(b []byte) string {
	return string(AppendUUID(nil, b))
}

// AppendUUID appends FormatUUID's rendering to dst.
func AppendUUID(dst []byte, b []byte) []byte {
	if len(b) != 16 {
		return hex.AppendEncode(append(dst, `\x`...), b)
	}
	dst = hex.AppendEncode(dst, b[0:4])
	dst = hex.AppendEncode(append(dst, '-'), b[4:6])
	dst = hex.AppendEncode(append(dst, '-'), b[6:8])
	dst = hex.AppendEncode(append(dst, '-'), b[8:10])
	return hex.AppendEncode(append(dst, '-'), b[10:16])
}

// --- text arrays ---
//
// TTextArray rides on a string runtime representation: the canonical
// Postgres one-dimensional array literal ('{a,"b c",NULL}'), which is
// also the exact text lib/pq and pgx exchange for text[]. Storing the
// wire text itself means the pgwire layer round-trips arrays for free,
// and the tuple encoding needs no new element kind. The cost is that
// value equality is text equality — which is why every write path
// canonicalizes through CanonTextArray, so '{a, b}' and '{a,b}' store
// (and therefore compare) identically.
//
// Elements are string or nil (a SQL NULL element). Only one dimension
// exists; '{{a},{b}}' is rejected rather than silently flattened.

// arraySpace is the whitespace alphabet of array literals — the six
// ASCII bytes Postgres's array_isspace accepts, used for every trim and
// skip in this codec AND for the formatter's quoting decision. The two
// sides sharing one definition is a correctness invariant, not a style
// choice: any byte the parser trims but the formatter leaves unquoted
// is silent corruption (canon("{\f0}") would drop the \f on re-parse).
// Deliberately narrower than unicode.IsSpace — a non-breaking space or
// other Unicode space is element content, exactly as in Postgres.
const arraySpace = " \t\n\r\v\f"

func isArraySpace(c byte) bool { return strings.IndexByte(arraySpace, c) >= 0 }

// ParseTextArray reads a Postgres one-dimensional array literal into
// its elements. Quoted elements ("a \"b\"") unescape backslash
// sequences; unquoted elements trim surrounding whitespace, may not be
// empty, and read as NULL when they spell null (any case), exactly the
// rules Postgres's array_in applies.
//
// The grammar lives in EachTextArrayElem; this collects what it yields.
// An element needing no unescaping is a substring of s, so only
// elements with backslash escapes allocate.
func ParseTextArray(s string) ([]any, error) {
	elems := []any{} // an empty literal yields an empty, non-nil slice
	err := EachTextArrayElem(s, func(e TextArrayElem) {
		if e.Null {
			elems = append(elems, nil)
			return
		}
		elems = append(elems, e.String())
	})
	if err != nil {
		return nil, err
	}
	return elems, nil
}

// TextArrayElem is one element of an array literal as
// EachTextArrayElem yields it, before any copy is made.
type TextArrayElem struct {
	// Raw is the element's text within the literal: an unquoted
	// element trimmed of surrounding whitespace, or a quoted element's
	// content between its quotes with its backslash escapes still in
	// place (see Escaped). Empty for NULL.
	Raw string
	// Null: the element is an unquoted null (any case), SQL NULL.
	Null bool
	// Escaped: Raw holds backslash escapes, so the element's value is
	// Raw with each backslash dropped and the byte after it kept. Every
	// backslash in Raw has a byte after it: one before the closing
	// quote would have escaped that quote.
	Escaped bool
}

// String is the element's value: Raw itself when nothing is escaped (no
// allocation), else a fresh unescaped copy.
func (e TextArrayElem) String() string {
	if !e.Escaped {
		return e.Raw
	}
	return string(e.AppendTo(make([]byte, 0, len(e.Raw))))
}

// AppendTo appends the element's value, unescaped, to dst.
func (e TextArrayElem) AppendTo(dst []byte) []byte {
	if !e.Escaped {
		return append(dst, e.Raw...)
	}
	r := e.Raw
	for i := 0; i < len(r); i++ {
		if r[i] == '\\' && i+1 < len(r) {
			i++
		}
		dst = append(dst, r[i])
	}
	return dst
}

// Len is the length of the element's value in bytes (Raw's, less one
// per escape).
func (e TextArrayElem) Len() int {
	if !e.Escaped {
		return len(e.Raw)
	}
	n := 0
	for i := 0; i < len(e.Raw); i++ {
		if e.Raw[i] == '\\' && i+1 < len(e.Raw) {
			i++
		}
		n++
	}
	return n
}

// EachTextArrayElem walks a one-dimensional array literal, calling fn
// for each element in order, and reports a malformed literal as
// ParseTextArray does. Nothing is allocated on the way (fn's element
// points into s), so an encoder can write elements straight into its
// own buffer (pgwire's binary text[] form does, NP-48). On an error, fn
// may already have seen the elements before the fault.
//
// The rules are Postgres's array_in for one dimension: whitespace
// around elements is decoration; a quoted element runs to its closing
// quote, a backslash escaping the next byte (covers \" and \\); an
// unquoted element runs to the next comma, may not be empty or contain
// a brace or quote, and is NULL when it spells null in any case.
func EachTextArrayElem(s string, fn func(TextArrayElem)) error {
	malformed := func() error {
		return serr.New(`malformed array literal: "` + s + `"`)
	}
	t := strings.Trim(s, arraySpace)
	if len(t) < 2 || t[0] != '{' || t[len(t)-1] != '}' {
		return malformed()
	}
	body := t[1 : len(t)-1]
	if strings.Trim(body, arraySpace) == "" {
		return nil
	}
	i := 0
	for {
		// Each loop iteration consumes one element and the comma after
		// it. Whitespace around elements is decoration, not content.
		for i < len(body) && isArraySpace(body[i]) {
			i++
		}
		if i < len(body) && body[i] == '{' {
			return serr.New("multidimensional arrays are not supported", "value", s)
		}
		if i < len(body) && body[i] == '"' {
			// Quoted element: content runs to the closing quote, with
			// backslash escaping the next byte (covers \" and \\).
			i++
			start, escaped, closed := i, false, false
			for i < len(body) {
				c := body[i]
				if c == '\\' && i+1 < len(body) {
					escaped = true
					i += 2
					continue
				}
				if c == '"' {
					closed = true
					break
				}
				i++
			}
			if !closed {
				return malformed()
			}
			fn(TextArrayElem{Raw: body[start:i], Escaped: escaped})
			i++ // the closing quote
		} else {
			// Unquoted element: runs to the next comma. Braces and
			// quotes inside are structural characters gone wrong.
			start := i
			for i < len(body) && body[i] != ',' {
				if body[i] == '{' || body[i] == '}' || body[i] == '"' {
					return malformed()
				}
				i++
			}
			tok := strings.Trim(body[start:i], arraySpace)
			if tok == "" {
				return malformed()
			}
			if strings.EqualFold(tok, "null") {
				fn(TextArrayElem{Null: true})
			} else {
				fn(TextArrayElem{Raw: tok})
			}
		}
		// After an element: optional whitespace, then a comma (another
		// element follows) or the end of the body.
		for i < len(body) && isArraySpace(body[i]) {
			i++
		}
		if i >= len(body) {
			return nil
		}
		if body[i] != ',' {
			return malformed()
		}
		i++
	}
}

// FormatTextArray renders elements (string or nil) as the canonical
// array literal. Quoting matches Postgres's array_out: an element is
// quoted when leaving it bare would be ambiguous — it is empty, spells
// NULL, or contains a structural character ({ } , " \) or whitespace —
// and inside quotes, backslash escapes itself and the double quote.
func FormatTextArray(elems []any) string {
	var b strings.Builder
	b.WriteByte('{')
	for i, e := range elems {
		if i > 0 {
			b.WriteByte(',')
		}
		if e == nil {
			b.WriteString("NULL")
			continue
		}
		s := fmt.Sprint(e) // string in practice; Sprint keeps corrupt values visible
		if !textArrayNeedsQuotes(s) {
			b.WriteString(s)
			continue
		}
		b.WriteByte('"')
		for j := 0; j < len(s); j++ {
			if s[j] == '"' || s[j] == '\\' {
				b.WriteByte('\\')
			}
			b.WriteByte(s[j])
		}
		b.WriteByte('"')
	}
	b.WriteByte('}')
	return b.String()
}

func textArrayNeedsQuotes(s string) bool {
	if s == "" || strings.EqualFold(s, "null") {
		return true
	}
	return strings.ContainsAny(s, `{},"\`+arraySpace)
}

// CanonTextArray parses and re-renders an array literal, producing the
// one spelling every write path stores. Canonical text is what lets
// '=' on text[] columns behave as element-wise equality despite the
// underlying comparison being plain string comparison.
func CanonTextArray(s string) (string, error) {
	elems, err := ParseTextArray(s)
	if err != nil {
		return "", err
	}
	return FormatTextArray(elems), nil
}

// --- jsonb ---
//
// TJSONB started on the TTextArray playbook: the runtime value is the
// canonical rendering of the JSON document, and every write path
// canonicalizes through CanonJSONB — whitespace and object key order
// vanish, the last duplicate key wins. The value is a JSONB (package
// jsonb) rather than a plain string since N-099, because the
// canonical text keeps each number as written and Postgres compares
// jsonb numbers by value: JSONB's comparison, hash and key form
// (JSONB.Key) read the numbers in one spelling per value, so
// '{"a":1.0}' = '{"a":1}' while the stored text keeps 1.0.
//
// Canonical form is Go's encoding/json compact rendering with object
// keys sorted lexically. What matters is that this engine has exactly
// one spelling per document, numbers aside. Postgres prints jsonb
// differently (spaces, keys length-first, numbers as numeric), and
// clients see that form: AppendJSONB renders it at every output
// boundary (jsonb_out.go, N-098) while the stored text stays this one.

// CanonJSONB validates JSON text and re-renders it canonically.
// Numbers pass through as their source text (json.Number), not
// float64 — 20-digit integers and deliberate decimals survive
// untouched, the closest text-representation analog of jsonb's
// arbitrary-precision numerics.
func CanonJSONB(s string) (string, error) {
	dec := json.NewDecoder(strings.NewReader(s))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		return "", serr.New("invalid input syntax for type json", "value", s)
	}
	// One document only: anything after it (beyond whitespace, which
	// Token skips) is malformed, same as Postgres's jsonb_in.
	if _, err := dec.Token(); err != io.EOF {
		return "", serr.New("invalid input syntax for type json", "value", s)
	}
	if err := checkJSONNumbers(v); err != nil {
		return "", err
	}
	var buf strings.Builder
	enc := json.NewEncoder(&buf)
	// Postgres does not HTML-escape <, > and & inside jsonb text, and
	// neither should we — the stored form is data, not markup.
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return "", serr.Wrap(err, "op", "canonicalize jsonb")
	}
	// Encode terminates the stream with a newline; the canonical value
	// must not carry it (it would leak into '=' comparisons).
	return strings.TrimSuffix(buf.String(), "\n"), nil
}

// checkJSONNumbers refuses a document holding a number Postgres's
// numeric cannot represent (N-100): jsonb_in reads every number through
// numeric_in, so '1e131072'::jsonb is "value overflows numeric format"
// (22003) there, and was stored here as written. Only input is checked;
// rows stored before the check keep their text.
func checkJSONNumbers(v any) error {
	switch n := v.(type) {
	case json.Number:
		if jsonNumberOverflows(string(n)) {
			return serr.New("value overflows numeric format", "value", string(n))
		}
	case []any:
		for _, e := range n {
			if err := checkJSONNumbers(e); err != nil {
				return err
			}
		}
	case map[string]any:
		for _, e := range n {
			if err := checkJSONNumbers(e); err != nil {
				return err
			}
		}
	}
	return nil
}

// jsonNumberOverflows reports whether numeric_in would refuse a JSON
// number token with "value overflows numeric format". It reads the
// limits off the text rather than building the value (decimal.Parse
// would materialize 1e131071 as a 131072-digit integer only to drop
// it), applying numeric_in's three checks, probed on postgres:17:
//
//   - the exponent itself: past decimal.MaxExponent either way (even
//     for a zero: 0e1073741824);
//   - the scale as written, digits after the point less the exponent,
//     trailing zeros included: over decimal.MaxScale (1e-16384,
//     1.0e-16383 and 100e-16385 all overflow);
//   - the integer digits, counted from the first nonzero digit and
//     shifted by the exponent: over decimal.MaxIntDigits (1e131072,
//     10e131071). A zero has none, so 0e131073 is 0.
//
// s is a token encoding/json accepted, so it matches JSON's grammar
// -?(0|[1-9]d*)(.d+)?([eE][+-]?d+)?, and the only ParseInt failure
// left is range.
func jsonNumberOverflows(s string) bool {
	mant, expText := s, ""
	if i := strings.IndexAny(s, "eE"); i >= 0 {
		mant, expText = s[:i], s[i+1:]
	}
	mant = strings.TrimPrefix(mant, "-")
	intPart, frac := mant, ""
	if i := strings.IndexByte(mant, '.'); i >= 0 {
		intPart, frac = mant[:i], mant[i+1:]
	}
	exp := int64(0)
	if expText != "" {
		e, err := strconv.ParseInt(expText, 10, 64)
		if err != nil || e > decimal.MaxExponent || e <= -decimal.MaxExponent {
			return true
		}
		exp = e
	}
	if int64(len(frac))-exp > decimal.MaxScale {
		return true
	}
	digits := intPart + frac
	first := strings.IndexFunc(digits, func(r rune) bool { return r != '0' })
	if first < 0 {
		return false // a zero: no integer digits
	}
	return int64(len(intPart)-first)+exp > decimal.MaxIntDigits
}
