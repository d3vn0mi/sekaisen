package limits

import (
	"strconv"
	"strings"
	"time"

	"github.com/dlclark/regexp2"

	"github.com/d3vn0mi/sekaisen/internal/jstext"
)

// resetPhrase finds the reset in a refusal. The reference writes
// /resets (.+)$/m; `.` there stops at every JavaScript line terminator, and
// a greedy run of such characters always ends where a multiline `$`
// matches, so the class alone says the same.
var resetPhrase = mustCompile(`resets ([^\n\r\u2028\u2029]+)`)

// isoInstant is the shape of an ISO 8601 instant with a zone, the only form
// Date.parse is asked to read.
var isoInstant = mustCompile(`^([0-9]{4})-([0-9]{2})-([0-9]{2})T([0-9]{2}):([0-9]{2})(?::([0-9]{2})(?:\.([0-9]+))?)?(?:Z|([+-])([0-9]{2}):([0-9]{2}))$`)

// space is JavaScript's `\s`.
const space = `[\t\n\v\f\r \u00a0\u1680\u2000-\u200a\u2028\u2029\u202f\u205f\u3000\ufeff]`

// clockTime and zoneSuffix are the parts the two named forms share: a
// 12-hour time, and a zone in parentheses. Letters are ASCII only: under
// the reference's /i without /u no other character folds to one.
const (
	clockTime  = `([0-9]{1,2})(?::([0-9]{2}))?` + space + `*([aApP][mM])`
	zoneSuffix = `(?:` + space + `*\(([^)]+)\))?`
)

var (
	timeOfDay = mustCompile(`^` + clockTime + zoneSuffix + `$`)
	dateTime  = mustCompile(`^([a-zA-Z]{3})[a-zA-Z]*\.?` + space + `+([0-9]{1,2}),?` + space + `+` + clockTime + zoneSuffix + `$`)
)

// offsetZone is a zone written as a UTC offset, which Intl accepts as a
// time zone: a sign (U+2212 too), hours to 23, and minutes, with or
// without a colon.
var offsetZone = mustCompile(`^([+\-\u2212])([01][0-9]|2[0-3])(?::?([0-5][0-9]))?$`)

var months = []string{"jan", "feb", "mar", "apr", "may", "jun", "jul", "aug", "sep", "oct", "nov", "dec"}

const (
	hourMs  = int64(DefaultPause / time.Millisecond)
	graceMs = int64(ResetGrace / time.Millisecond)
)

// ParseReset is the instant a usage limit lifts, read from the `resets …`
// phrase of a refusal: an ISO instant with a zone (2026-11-22T18:00:00Z), a
// time of day (7pm, 7:30pm; its next occurrence), or a date and time
// (Nov 1, 7pm; the nearest such date). A time zone may follow in
// parentheses ((Europe/Berlin)); UTC without one. A reset that passed
// within the last hour, or is now, is about to take effect: now plus
// ResetGrace. Anything unreadable, or a reset further in the past, gives now
// plus DefaultPause. A zone this system's time-zone data lacks is
// unreadable, and zone names are matched with their case as written. The
// result is in UTC, at millisecond resolution.
func ParseReset(err string, now time.Time) time.Time {
	nowMs := now.UnixMilli()
	source, ok := RefusalLine(err)
	if !ok {
		source = err
	}
	at, readable := int64(0), false
	if m := find(resetPhrase, source); m != nil {
		phrase, _ := group(source, m, 1)
		at, readable = readPhrase(phrase, nowMs)
	}
	switch {
	case !readable:
		return time.UnixMilli(nowMs + hourMs).UTC()
	case at > nowMs:
		return time.UnixMilli(at).UTC()
	case nowMs-at <= hourMs:
		return time.UnixMilli(nowMs + graceMs).UTC()
	default:
		return time.UnixMilli(nowMs + hourMs).UTC()
	}
}

func readPhrase(raw string, now int64) (int64, bool) {
	phrase := strings.TrimRight(jstext.Trim(raw), ".,;")
	if find(isoInstant, phrase) != nil {
		at, ok := ParseInstant(phrase)
		return at.UnixMilli(), ok
	}
	if m := find(timeOfDay, phrase); m != nil {
		t, ok := clock(phrase, m, 1)
		if !ok {
			return 0, false
		}
		loc, ok := zoneOf(phrase, m, 4)
		if !ok {
			return 0, false
		}
		return nextTimeOfDay(t, loc, now)
	}
	if m := find(dateTime, phrase); m != nil {
		mon, _ := group(phrase, m, 1)
		month := indexOf(months, strings.ToLower(mon))
		t, timeOK := clock(phrase, m, 3)
		dayText, _ := group(phrase, m, 2)
		day, _ := strconv.Atoi(dayText)
		if month < 0 || !timeOK || day < 1 {
			return 0, false
		}
		loc, ok := zoneOf(phrase, m, 6)
		if !ok {
			return 0, false
		}
		return nearestDate(month, day, t, loc, now)
	}
	return 0, false
}

func indexOf(list []string, s string) int {
	for i, v := range list {
		if v == s {
			return i
		}
	}
	return -1
}

// ParseInstant reads s as JavaScript's Date.parse reads an ISO 8601 date
// and time with a zone: four-digit year, month, day, hours and minutes,
// optional seconds with an optional fraction, then Z or an offset. ok is
// false for any other shape, and wherever Date.parse gives NaN: month 13,
// day 32, minute or second 60, an offset of 24 hours. It reads what V8
// reads otherwise: a day past the month's end rolls into the next month
// (February 30 is March 2), 24:00 with nothing after is the next midnight,
// and a fraction gives milliseconds from its first nine significant digits.
func ParseInstant(s string) (time.Time, bool) {
	m := find(isoInstant, s)
	if m == nil {
		return time.Time{}, false
	}
	num := func(n int) int {
		text, _ := group(s, m, n)
		v, _ := strconv.Atoi(text)
		return v
	}
	year, month, day := num(1), num(2), num(3)
	hour, minute, second := num(4), num(5), num(6)
	// V8 takes 24:00 only with every later part zero.
	h24 := hour == 24
	if hour > 24 || minute > 59 || second > 59 || (h24 && (minute > 0 || second > 0)) {
		return time.Time{}, false
	}
	ms := 0
	if frac, ok := group(s, m, 7); ok {
		value := numeral(frac)
		if h24 && value > 0 {
			return time.Time{}, false
		}
		ms = milliseconds(value, len(frac))
	}
	offset := 0
	if sign, ok := group(s, m, 8); ok {
		oh, om := num(9), num(10)
		if oh > 23 || om > 59 {
			return time.Time{}, false
		}
		offset = oh*60 + om
		if sign == "-" {
			offset = -offset
		}
	}
	if month < 1 || month > 12 || day < 1 || day > 31 {
		return time.Time{}, false
	}
	t := time.Date(year, time.Month(month), day, hour, minute, second, ms*int(time.Millisecond), time.UTC)
	return t.Add(-time.Duration(offset) * time.Minute), true
}

// maxSignificantDigits is how many digits of a number V8's date parser
// keeps.
const maxSignificantDigits = 9

// numeral is the value V8's date parser gives a run of digits: leading
// zeros skipped, then at most nine significant digits.
func numeral(digits string) int {
	digits = strings.TrimLeft(digits, "0")
	n := 0
	for i := 0; i < len(digits) && i < maxSignificantDigits; i++ {
		n = n*10 + int(digits[i]-'0')
	}
	return n
}

// milliseconds is V8's reading of a fraction whose numeral is value and
// which had length digits, leading zeros included: scaled up to three
// digits, or cut down to three from at most nine. A fraction with leading
// zeros and more than nine digits reads larger than it is, as in V8.
func milliseconds(value, length int) int {
	switch {
	case length == 1:
		return value * 100
	case length == 2:
		return value * 10
	case length > 3:
		length = min(length, maxSignificantDigits)
		for ; length > 3; length-- {
			value /= 10
		}
	}
	return value
}

type wallTime struct{ hour, minute int }

// clock reads the 12-hour time whose hour is group first of m (minutes and
// am or pm follow) as a 24-hour one; ok is false when it is out of range.
func clock(s string, m *regexp2.Match, first int) (wallTime, bool) {
	hText, _ := group(s, m, first)
	mText, hasMinute := group(s, m, first+1)
	ampm, _ := group(s, m, first+2)
	hour12, _ := strconv.Atoi(hText)
	minute := 0
	if hasMinute {
		minute, _ = strconv.Atoi(mText)
	}
	if hour12 < 1 || hour12 > 12 || minute > 59 {
		return wallTime{}, false
	}
	hour := hour12 % 12
	if strings.ToLower(ampm) == "pm" {
		hour += 12
	}
	return wallTime{hour: hour, minute: minute}, true
}

// zoneOf is the zone group n of m names, UTC when it names none; ok is
// false for a zone that cannot be found.
func zoneOf(s string, m *regexp2.Match, n int) (*time.Location, bool) {
	name, ok := group(s, m, n)
	if !ok {
		return time.UTC, true
	}
	return location(name)
}

// location finds a time zone as Intl.DateTimeFormat would take it, except
// that names keep their case. "Local", which Go reads as this machine's
// zone, is no zone to Intl.
func location(name string) (*time.Location, bool) {
	if m := find(offsetZone, name); m != nil {
		sign, _ := group(name, m, 1)
		hText, _ := group(name, m, 2)
		mText, _ := group(name, m, 3)
		h, _ := strconv.Atoi(hText)
		mins, _ := strconv.Atoi(mText)
		seconds := (h*60 + mins) * 60
		if sign != "+" {
			seconds = -seconds
		}
		return time.FixedZone(name, seconds), true
	}
	if name == "Local" {
		return nil, false
	}
	loc, err := time.LoadLocation(name)
	if err != nil {
		return nil, false
	}
	return loc, true
}

// civil is what a wall clock reads; month is 0-based, as in JavaScript.
type civil struct{ year, month, day, hour, minute, second int }

// wallClock is what a wall clock in loc reads at instant (milliseconds),
// to the second.
func wallClock(instant int64, loc *time.Location) civil {
	t := time.UnixMilli(instant).In(loc)
	return civil{t.Year(), int(t.Month()) - 1, t.Day(), t.Hour(), t.Minute(), t.Second()}
}

// dateUTC is JavaScript's Date.UTC for the years a reset can name: parts
// out of range roll over into the next larger one.
func dateUTC(year, month, day, hour, minute, second int) int64 {
	return time.Date(year, time.Month(month+1), day, hour, minute, second, 0, time.UTC).UnixMilli()
}

// offsetAt is how far loc's wall clock is ahead of UTC at instant, in
// milliseconds.
func offsetAt(instant int64, loc *time.Location) int64 {
	w := wallClock(instant, loc)
	return dateUTC(w.year, w.month, w.day, w.hour, w.minute, w.second) - floorDiv(instant, 1000)*1000
}

func floorDiv(a, b int64) int64 {
	q := a / b
	if a%b != 0 && (a < 0) != (b < 0) {
		q--
	}
	return q
}

// fromWallClock is the instant at which the wall clock in loc reads the
// given date and time, computed as the reference does: two passes, so a
// date across a daylight-saving change from now still lands on its own
// offset. A time inside a spring-forward gap lands an hour early, as there.
// Day overflow rolls into the next month.
func fromWallClock(year, month, day int, t wallTime, loc *time.Location) int64 {
	local := dateUTC(year, month, day, t.hour, t.minute, 0)
	first := local - offsetAt(local, loc)
	return local - offsetAt(first, loc)
}

// nextTimeOfDay is when the wall clock in loc reads t: its last occurrence
// when that was within the hour (the reset is just taking effect), else its
// next.
func nextTimeOfDay(t wallTime, loc *time.Location, now int64) (int64, bool) {
	today := wallClock(now, loc)
	last, hasLast := int64(0), false
	for days := -1; days <= 2; days++ {
		at := fromWallClock(today.year, today.month, today.day+days, t, loc)
		if at <= now {
			last, hasLast = at, true
			continue
		}
		if hasLast && now-last <= hourMs {
			return last, true
		}
		return at, true
	}
	return 0, false
}

// nearestDate is the instant of month and day at t in loc, in the year
// (last, this or next) that puts it nearest now. A day the month does not
// have (February 30) is no date at all.
func nearestDate(month, day int, t wallTime, loc *time.Location, now int64) (int64, bool) {
	year := wallClock(now, loc).year
	best, found := int64(0), false
	for _, y := range []int{year - 1, year, year + 1} {
		if time.Date(y, time.Month(month+1), day, 0, 0, 0, 0, time.UTC).Month() != time.Month(month+1) {
			continue
		}
		at := fromWallClock(y, month, day, t, loc)
		if !found || abs(at-now) < abs(best-now) {
			best, found = at, true
		}
	}
	return best, found
}

func abs(x int64) int64 {
	if x < 0 {
		return -x
	}
	return x
}
