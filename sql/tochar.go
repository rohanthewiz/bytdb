package sql

// tochar.go: to_char(timestamp | date | interval, text), ported from
// Postgres's formatting.c (DCH_keywords, DCH_suff, parse_format and
// DCH_to_char) for N-133.
//
// Before N-133 to_char knew about 30 upper-case patterns and copied the
// rest of a template as text, so a lowercase template ('yyyy-mm-dd
// hh24:mi:ss') came back unchanged, FMMonth printed "F03onth", and IW,
// J, CC, Y,YYY, RM, SSSS, FF1..FF6, TZ and OF printed letters. The port
// keeps Postgres's structure:
//
//	template ──parse──► []toCharTok ──render (dchFields)──► text
//	            (cached per template)   ▲
//	                timestamp ──────────┤ calendar fields (UTC)
//	                interval  ──────────┘ interval2itm's fields
//
// Parsing (toCharTokens) walks the template once: an optional FM/TM
// prefix, then the first keyword of toCharPatterns that matches at that
// position (the table is in Postgres's order, longest spelling first
// within each leading letter, and case-sensitive), then an optional
// TH/th/SP suffix. Anything else is literal text: double-quoted text
// (with \ escaping the next character inside the quotes), \" outside
// quotes as a quote, and every other character as itself. A prefix with
// no keyword after it is dropped, as Postgres drops it.
//
// Rendering (dchRender) is DCH_to_char's switch over one set of fields,
// for both argument types: a timestamp's calendar fields, or an
// interval's (years and months from the month count, days as stored,
// hours unbounded), with isInterval switching the few rules that
// differ (no BC adjustment, a century by plain division, and the
// patterns that name a calendar position refused). The day counts
// behind J, IW, IDDD and the ISO years are Postgres's date2j and
// date2iso* functions, ported so an interval's odd fields (a negative
// month) give Postgres's answers too.
//
// Time zones: bytdb's timestamptz values are instants in UTC, and its
// session is always UTC, so TZ prints UTC, OF +00, TZH +00 and TZM 00,
// as Postgres does for a timestamptz under TimeZone UTC. A timestamp
// without time zone (N-124) has no zone name, so TZ prints nothing
// there, while OF, TZH and TZM still print a zero offset: Postgres's
// timestamp_to_char leaves the zone name unset and the offset zero.

import (
	"strconv"
	"strings"
	"time"

	"github.com/rohanthewiz/bytdb"
	"github.com/rohanthewiz/serr"
)

// toCharPatterns are Postgres's DCH_keywords, in its order: within one
// leading letter, the longer spellings come first, so the first match
// is the longest. Matching is case-sensitive. A lowercase spelling of a
// numeric pattern means the same as the upper-case one (toCharCanon);
// the names, AM/PM, AD/BC, RM and TZ print in the case they are written.
var toCharPatterns = []string{
	"A.D.", "A.M.", "AD", "AM",
	"B.C.", "BC",
	"CC",
	"DAY", "DDD", "DD", "DY", "Day", "Dy", "D",
	"FF1", "FF2", "FF3", "FF4", "FF5", "FF6", "FX",
	"HH24", "HH12", "HH",
	"IDDD", "ID", "IW", "IYYY", "IYY", "IY", "I",
	"J",
	"MI", "MM", "MONTH", "MON", "MS", "Month", "Mon",
	"OF",
	"P.M.", "PM",
	"Q",
	"RM",
	"SSSSS", "SSSS", "SS",
	"TZH", "TZM", "TZ",
	"US",
	"WW", "W",
	"Y,YYY", "YYYY", "YYY", "YY", "Y",
	"a.d.", "a.m.", "ad", "am",
	"b.c.", "bc",
	"cc",
	"day", "ddd", "dd", "dy", "d",
	"ff1", "ff2", "ff3", "ff4", "ff5", "ff6", "fx",
	"hh24", "hh12", "hh",
	"iddd", "id", "iw", "iyyy", "iyy", "iy", "i",
	"j",
	"mi", "mm", "month", "mon", "ms",
	"of",
	"p.m.", "pm",
	"q",
	"rm",
	"sssss", "ssss", "ss",
	"tzh", "tzm", "tz",
	"us",
	"ww", "w",
	"y,yyy", "yyyy", "yyy", "yy", "y",
}

// toCharCanon maps a spelling to the pattern it renders as, where the
// two differ: lowercase numeric patterns are their upper-case selves,
// and SSSSS is SSSS (both are seconds past midnight in Postgres). The
// case-carrying patterns (Month, am, a.d., rm, tz, ...) are absent and
// render as written.
var toCharCanon = func() map[string]string {
	m := map[string]string{"SSSSS": "SSSS"}
	for _, p := range []string{"cc", "ddd", "dd", "d", "ff1", "ff2", "ff3", "ff4", "ff5", "ff6", "fx",
		"hh24", "hh12", "hh", "iddd", "id", "iw", "iyyy", "iyy", "iy", "i", "j", "mi", "mm", "ms",
		"of", "q", "ssss", "ss", "tzh", "tzm", "us", "ww", "w", "y,yyy", "yyyy", "yyy", "yy", "y"} {
		m[p] = strings.ToUpper(p)
	}
	m["sssss"] = "SSSS"
	return m
}()

// toCharTok is one piece of a parsed to_char template: literal text
// (pat "") or a pattern, canonicalized (toCharCanon), with its
// modifiers.
type toCharTok struct {
	lit string
	pat string
	src string // the pattern as the template spells it ("dd" for DD)
	fm  bool   // FM prefix: no padding, no leading zeros
	tm  bool   // TM prefix: "translated" (here, English) names, unpadded
	th  byte   // 'T' for a TH suffix, 't' for th, 0 for none
}

// toCharTemplates caches parsed templates by their text. A template is
// a constant in nearly every query; a data-driven one ages out.
var toCharTemplates = newBoundedCache[string](128)

// toCharTokens parses a template as Postgres's parse_format does for
// to_char (see the file comment). Adjacent literal pieces are merged.
func toCharTokens(layout string) []toCharTok {
	if v, ok := toCharTemplates.load(layout); ok {
		return v.([]toCharTok)
	}
	var toks []toCharTok
	lit := func(s string) {
		if n := len(toks); n > 0 && toks[n-1].pat == "" {
			toks[n-1].lit += s
			return
		}
		toks = append(toks, toCharTok{lit: s})
	}
	for i := 0; i < len(layout); {
		var tk toCharTok
		// An FM or TM prefix; one at most, as in Postgres.
		if rest := layout[i:]; strings.HasPrefix(rest, "FM") || strings.HasPrefix(rest, "fm") {
			tk.fm, i = true, i+2
		} else if strings.HasPrefix(rest, "TM") || strings.HasPrefix(rest, "tm") {
			tk.tm, i = true, i+2
		}
		if i >= len(layout) {
			break // a trailing prefix prints nothing
		}
		matched := ""
		for _, p := range toCharPatterns {
			if strings.HasPrefix(layout[i:], p) {
				matched = p
				break
			}
		}
		if matched != "" {
			i += len(matched)
			tk.pat, tk.src = matched, matched
			if c, ok := toCharCanon[matched]; ok {
				tk.pat = c
			}
			// A TH/th/SP suffix. SP (spell mode) is accepted and, as in
			// Postgres's to_char, changes nothing.
			switch rest := layout[i:]; {
			case strings.HasPrefix(rest, "TH"):
				tk.th, i = 'T', i+2
			case strings.HasPrefix(rest, "th"):
				tk.th, i = 't', i+2
			case strings.HasPrefix(rest, "SP"):
				i += 2
			}
			toks = append(toks, tk)
			continue
		}
		// Literal text. A prefix that found no keyword is dropped.
		switch {
		case layout[i] == '"':
			var b strings.Builder
			i++
			for i < len(layout) {
				if layout[i] == '"' {
					i++
					break
				}
				// Backslash quotes the next character, if any.
				if layout[i] == '\\' && i+1 < len(layout) {
					i++
				}
				b.WriteByte(layout[i])
				i++
			}
			lit(b.String())
		case layout[i] == '\\' && i+1 < len(layout) && layout[i+1] == '"':
			// Outside quotes, backslash is special only before a quote.
			lit(`"`)
			i += 2
		default:
			lit(layout[i : i+1])
			i++
		}
	}
	return toCharTemplates.store(layout, toks).([]toCharTok)
}

// dchFields are the values DCH_to_char formats: Postgres's pg_tm and
// fsec, plus whether they came from an interval. year is astronomical
// (0 is 1 BC) for a timestamp and the plain year count for an interval.
type dchFields struct {
	year, mon, mday int64
	hour, min, sec  int64
	fsec            int64 // microseconds
	yday, wday      int64
	isInterval      bool
	gmtoff          int64 // seconds east of UTC; always 0 here
	tzName          string
}

// toChar renders a timestamp with a to_char template. naive marks a
// timestamp without time zone, whose TZ is empty (N-124).
func toChar(micros int64, layout string, naive bool) string {
	t := time.UnixMicro(micros).UTC()
	year, month, day := t.Date()
	hour, minute, sec := t.Clock()
	f := dchFields{
		year: int64(year), mon: int64(month), mday: int64(day),
		hour: int64(hour), min: int64(minute), sec: int64(sec),
		fsec: int64(t.Nanosecond() / 1000),
		yday: int64(t.YearDay()), wday: int64(t.Weekday()),
		tzName: "UTC",
	}
	if naive {
		f.tzName = ""
	}
	s, _ := dchRender(toCharTokens(layout), &f) // a timestamp refuses no pattern
	return s
}

// toCharInterval renders an interval with a to_char template, as
// Postgres's interval_to_char does: interval2itm's fields (years and
// months from the month count, days as stored, the clock as hours,
// minutes, seconds and microseconds, each truncated toward zero), with
// the day of the year approximated with 30-day months.
func toCharInterval(iv bytdb.Interval, layout string) (string, error) {
	months := int64(iv.Months)
	t := iv.Micros
	hour := t / 3_600_000_000
	t -= hour * 3_600_000_000
	minute := t / 60_000_000
	t -= minute * 60_000_000
	sec := t / 1_000_000
	f := dchFields{
		year: months / 12, mon: months % 12, mday: int64(iv.Days),
		hour: hour, min: minute, sec: sec, fsec: t - sec*1_000_000,
		isInterval: true,
	}
	f.yday = (f.year*12+f.mon)*30 + f.mday
	return dchRender(toCharTokens(layout), &f)
}

// errIntervalFormat is Postgres's refusal of a calendar-position
// pattern (a month or day name, D, AD/BC, a zone) for an interval.
func errIntervalFormat() error {
	return serr.New("invalid format specification for an interval value",
		"hint", "Intervals are not tied to specific calendar dates.")
}

// adjustYear is Postgres's ADJUST_YEAR: a timestamp's astronomical year
// as printed (1 BC is year 0, printed 1; 50 BC is -49, printed 50); an
// interval's year count as is.
func adjustYear(y int64, isInterval bool) int64 {
	if isInterval || y > 0 {
		return y
	}
	return -(y - 1)
}

var (
	monthNames = [...]string{"January", "February", "March", "April", "May", "June", "July",
		"August", "September", "October", "November", "December"}
	dayNames = [...]string{"Sunday", "Monday", "Tuesday", "Wednesday", "Thursday", "Friday", "Saturday"}
	// Roman numeral months, December first, as Postgres's
	// rm_months_upper: index 12 - month.
	romanMonths = [...]string{"XII", "XI", "X", "IX", "VIII", "VII", "VI", "V", "IV", "III", "II", "I"}
)

// dchRender is DCH_to_char: each token's text, appended.
func dchRender(toks []toCharTok, f *dchFields) (string, error) {
	var tmp [64]byte
	b := tmp[:0]
	// num appends v zero-padded to width as C's "%0*d" does (a minus
	// sign counts toward the width; FM makes the width 0), then the
	// ordinal suffix TH/th asks for.
	num := func(tk *toCharTok, v int64, width int) {
		if tk.fm {
			width = 0
		}
		start := len(b)
		b = appendZeroPad64(b, v, width)
		if tk.th != 0 {
			b = append(b, ordinalSuffix(b[start:], tk.th == 'T')...)
		}
	}
	// signed is num with Postgres's (x >= 0) ? w : w+1 width, for a
	// field an interval can hold negative.
	signed := func(tk *toCharTok, v, of int64, width int) {
		if of < 0 {
			width++
		}
		num(tk, v, width)
	}
	// name appends a month or day name, space-padded to 9 unless FM or
	// TM asks for none.
	name := func(tk *toCharTok, s string) {
		b = append(b, s...)
		if !tk.fm && !tk.tm {
			for n := len(s); n < 9; n++ {
				b = append(b, ' ')
			}
		}
	}
	pm := f.hour%24 >= 12
	bc := f.year <= 0
	for i := range toks {
		tk := &toks[i]
		switch tk.pat {
		case "":
			b = append(b, tk.lit...)
		case "FX": // fixed-format parsing; nothing for to_char
		case "A.M.", "P.M.":
			b = append(b, pick(pm, "P.M.", "A.M.")...)
		case "AM", "PM":
			b = append(b, pick(pm, "PM", "AM")...)
		case "a.m.", "p.m.":
			b = append(b, pick(pm, "p.m.", "a.m.")...)
		case "am", "pm":
			b = append(b, pick(pm, "pm", "am")...)
		case "A.D.", "B.C.", "AD", "BC", "a.d.", "b.c.", "ad", "bc":
			if f.isInterval {
				return "", errIntervalFormat()
			}
			switch tk.pat {
			case "A.D.", "B.C.":
				b = append(b, pick(bc, "B.C.", "A.D.")...)
			case "AD", "BC":
				b = append(b, pick(bc, "BC", "AD")...)
			case "a.d.", "b.c.":
				b = append(b, pick(bc, "b.c.", "a.d.")...)
			default:
				b = append(b, pick(bc, "bc", "ad")...)
			}
		case "HH", "HH12":
			// A 12-hour clock, even for an interval's hours.
			h := f.hour % 12
			if h == 0 {
				h = 12
			}
			signed(tk, h, f.hour, 2)
		case "HH24":
			signed(tk, f.hour, f.hour, 2)
		case "MI":
			signed(tk, f.min, f.min, 2)
		case "SS":
			signed(tk, f.sec, f.sec, 2)
		// The fractions have fixed widths: FM does not narrow them.
		case "FF1":
			fixed(&b, tk, f.fsec/100000, 1)
		case "FF2":
			fixed(&b, tk, f.fsec/10000, 2)
		case "FF3", "MS":
			fixed(&b, tk, f.fsec/1000, 3)
		case "FF4":
			fixed(&b, tk, f.fsec/100, 4)
		case "FF5":
			fixed(&b, tk, f.fsec/10, 5)
		case "FF6", "US":
			fixed(&b, tk, f.fsec, 6)
		case "SSSS":
			fixed(&b, tk, f.hour*3600+f.min*60+f.sec, 0)
		case "TZ", "tz":
			if f.isInterval {
				return "", errIntervalFormat()
			}
			if tk.pat == "tz" {
				b = append(b, strings.ToLower(f.tzName)...)
			} else {
				b = append(b, f.tzName...)
			}
		case "TZH":
			if f.isInterval {
				return "", errIntervalFormat()
			}
			b = append(b, pick(f.gmtoff >= 0, "+", "-")...)
			b = appendZeroPad64(b, abs64(f.gmtoff)/3600, 2)
		case "TZM":
			if f.isInterval {
				return "", errIntervalFormat()
			}
			b = appendZeroPad64(b, abs64(f.gmtoff)%3600/60, 2)
		case "OF":
			if f.isInterval {
				return "", errIntervalFormat()
			}
			b = append(b, pick(f.gmtoff >= 0, "+", "-")...)
			b = appendZeroPad64(b, abs64(f.gmtoff)/3600, pickInt(tk.fm, 0, 2))
			if m := abs64(f.gmtoff) % 3600 / 60; m != 0 {
				b = append(b, ':')
				b = appendZeroPad64(b, m, 2)
			}
		case "MONTH", "Month", "month", "MON", "Mon", "mon":
			if f.isInterval {
				return "", errIntervalFormat()
			}
			if f.mon == 0 {
				break
			}
			full := monthNames[f.mon-1]
			switch tk.pat {
			case "MONTH":
				name(tk, strings.ToUpper(full))
			case "Month":
				name(tk, full)
			case "month":
				name(tk, strings.ToLower(full))
			case "MON":
				b = append(b, strings.ToUpper(full[:3])...)
			case "Mon":
				b = append(b, full[:3]...)
			default:
				b = append(b, strings.ToLower(full[:3])...)
			}
		case "MM":
			signed(tk, f.mon, f.mon, 2)
		case "DAY", "Day", "day", "DY", "Dy", "dy", "D", "ID":
			if f.isInterval {
				return "", errIntervalFormat()
			}
			full := dayNames[f.wday]
			switch tk.pat {
			case "DAY":
				name(tk, strings.ToUpper(full))
			case "Day":
				name(tk, full)
			case "day":
				name(tk, strings.ToLower(full))
			case "DY":
				b = append(b, strings.ToUpper(full[:3])...)
			case "Dy":
				b = append(b, full[:3]...)
			case "dy":
				b = append(b, strings.ToLower(full[:3])...)
			case "D":
				num(tk, f.wday+1, 0)
			default: // ID: ISO day of the week, Monday 1 to Sunday 7
				num(tk, pickInt64(f.wday == 0, 7, f.wday), 0)
			}
		case "DDD":
			num(tk, f.yday, 3)
		case "IDDD":
			num(tk, date2isoyearday(f.year, f.mon, f.mday), 3)
		case "DD":
			num(tk, f.mday, 2)
		case "WW":
			num(tk, (f.yday-1)/7+1, 2)
		case "IW":
			num(tk, date2isoweek(f.year, f.mon, f.mday), 2)
		case "W":
			num(tk, (f.mday-1)/7+1, 0)
		case "J":
			num(tk, date2j(f.year, f.mon, f.mday), 0)
		case "Q":
			if f.mon != 0 {
				num(tk, (f.mon-1)/3+1, 0)
			}
		case "CC":
			var c int64
			switch {
			case f.isInterval:
				c = f.year / 100
			case f.year > 0:
				c = (f.year-1)/100 + 1 // century 20 is 1901-2000
			default:
				c = f.year/100 - 1 // century 6 BC is 600-501 BC
			}
			if c <= 99 && c >= -99 {
				signed(tk, c, c, 2)
			} else {
				num(tk, c, 0)
			}
		case "Y,YYY":
			y := adjustYear(f.year, f.isInterval)
			th := y / 1000
			start := len(b)
			b = strconv.AppendInt(b, th, 10)
			b = append(b, ',')
			b = appendZeroPad64(b, y-th*1000, 3)
			if tk.th != 0 {
				b = append(b, ordinalSuffix(b[start:], tk.th == 'T')...)
			}
		case "YYYY", "IYYY", "YYY", "IYY", "YY", "IY", "Y", "I":
			y := adjustYear(f.year, f.isInterval)
			v := y
			if tk.pat[0] == 'I' {
				v = adjustYear(date2isoyear(f.year, f.mon, f.mday), f.isInterval)
			}
			// The width is the pattern's length (IYYY and YYYY are 4);
			// the sign test comes from the calendar year, as in Postgres,
			// even for the ISO forms.
			switch len(tk.pat) {
			case 4:
				signed(tk, v, y, 4)
			case 3:
				signed(tk, v%1000, y, 3)
			case 2:
				signed(tk, v%100, y, 2)
			default:
				signed(tk, v%10, y, 1)
			}
		case "RM", "rm":
			if f.mon == 0 && f.year == 0 {
				break
			}
			var idx int64
			switch {
			case f.mon == 0:
				idx = pickInt64(f.year >= 0, 0, 11)
			case f.mon < 0:
				idx = -(f.mon + 1)
			default:
				idx = 12 - f.mon
			}
			s := romanMonths[idx]
			if tk.pat == "rm" {
				s = strings.ToLower(s)
			}
			b = append(b, s...)
			if !tk.fm {
				for n := len(s); n < 4; n++ {
					b = append(b, ' ')
				}
			}
		}
	}
	return string(b), nil
}

// fixed appends a fraction or count with a fixed width ("%03d" and the
// like; 0 for "%d") that FM does not change, then any TH/th suffix.
func fixed(b *[]byte, tk *toCharTok, v int64, width int) {
	start := len(*b)
	*b = appendZeroPad64(*b, v, width)
	if tk.th != 0 {
		*b = append(*b, ordinalSuffix((*b)[start:], tk.th == 'T')...)
	}
}

// ordinalSuffix is Postgres's get_th for a formatted number: th for the
// teens (…11, …12, …13), else st, nd, rd or th by the last digit.
func ordinalSuffix(num []byte, upper bool) string {
	s := "th"
	if n := len(num); n > 0 && !(n > 1 && num[n-2] == '1') {
		switch num[n-1] {
		case '1':
			s = "st"
		case '2':
			s = "nd"
		case '3':
			s = "rd"
		}
	}
	if upper {
		return strings.ToUpper(s)
	}
	return s
}

// appendZeroPad64 is appendZeroPad for an int64.
func appendZeroPad64(b []byte, v int64, width int) []byte {
	var tmp [20]byte
	d := strconv.AppendInt(tmp[:0], v, 10)
	if v < 0 {
		b = append(b, '-')
		d = d[1:]
		width--
	}
	for n := len(d); n < width; n++ {
		b = append(b, '0')
	}
	return append(b, d...)
}

func pick(c bool, a, b string) string {
	if c {
		return a
	}
	return b
}

func pickInt(c bool, a, b int) int {
	if c {
		return a
	}
	return b
}

func pickInt64(c bool, a, b int64) int64 {
	if c {
		return a
	}
	return b
}

func abs64(v int64) int64 {
	if v < 0 {
		return -v
	}
	return v
}

// date2j is Postgres's date2j: the Julian day number of a proleptic
// Gregorian date. It takes any fields, which an interval's can be
// (a negative month), and computes with C's truncating division, as Go
// does.
func date2j(year, month, day int64) int64 {
	if month > 2 {
		month++
		year += 4800
	} else {
		month += 13
		year += 4799
	}
	century := year / 100
	julian := year*365 - 32167
	julian += year/4 - century + century/4
	julian += 7834*month/256 + day
	return julian
}

// j2day is Postgres's j2day: the day of the week of a Julian day,
// Sunday 0.
func j2day(date int64) int64 {
	date = (date + 1) % 7
	if date < 0 {
		date += 7
	}
	return date
}

// date2isoweek is Postgres's date2isoweek: the ISO 8601 week number.
func date2isoweek(year, mon, mday int64) int64 {
	dayn := date2j(year, mon, mday)
	day4 := date2j(year, 1, 4)
	day0 := j2day(day4 - 1)
	if dayn < day4-day0 {
		day4 = date2j(year-1, 1, 4)
		day0 = j2day(day4 - 1)
	}
	result := (dayn-(day4-day0))/7 + 1
	if result >= 52 {
		day4 = date2j(year+1, 1, 4)
		day0 = j2day(day4 - 1)
		if dayn >= day4-day0 {
			result = (dayn-(day4-day0))/7 + 1
		}
	}
	return result
}

// date2isoyear is Postgres's date2isoyear: the ISO 8601 week-numbering
// year.
func date2isoyear(year, mon, mday int64) int64 {
	dayn := date2j(year, mon, mday)
	day4 := date2j(year, 1, 4)
	day0 := j2day(day4 - 1)
	if dayn < day4-day0 {
		day4 = date2j(year-1, 1, 4)
		day0 = j2day(day4 - 1)
		year--
	}
	result := (dayn-(day4-day0))/7 + 1
	if result >= 52 {
		day4 = date2j(year+1, 1, 4)
		day0 = j2day(day4 - 1)
		if dayn >= day4-day0 {
			year++
		}
	}
	return year
}

// date2isoyearday is Postgres's date2isoyearday: the day of the ISO
// week-numbering year.
func date2isoyearday(year, mon, mday int64) int64 {
	return date2j(year, mon, mday) - isoweek2j(date2isoyear(year, mon, mday), 1) + 1
}

// isoweek2j is Postgres's isoweek2j: the Julian day of the Monday of
// an ISO week.
func isoweek2j(year, week int64) int64 {
	day4 := date2j(year, 1, 4)
	day0 := j2day(day4 - 1)
	return (week-1)*7 + (day4 - day0)
}
