package serve

import (
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"
)

// cronSearchDays bounds the search for a schedule's next time. parseCron
// refuses an expression no date can match, so every one matches within a
// leap cycle; nine years covers the eight between 2096 and 2104.
const cronSearchDays = 9 * 366

// cronExpr is a five-field cron expression: one bit per value that matches,
// for the minute, the hour, the day of the month, the month and the day of
// the week (Sunday 0).
type cronExpr struct {
	minute, hour, dom, month, dow uint64
	// domStar and dowStar are the day fields that start with '*'. When
	// neither does, a day matches when either field matches.
	domStar, dowStar bool
}

// cronField is one field's name and bounds.
type cronField struct {
	name     string
	min, max int
}

var cronFields = [5]cronField{
	{"minute", 0, 59},
	{"hour", 0, 23},
	{"day of the month", 1, 31},
	{"month", 1, 12},
	{"day of the week", 0, 7},
}

// daysIn is the most days each month can have, February's in a leap year.
var daysIn = [13]int{0, 31, 29, 31, 30, 31, 30, 31, 31, 30, 31, 30, 31}

// parseCron reads minute, hour, day of the month, month and day of the
// week, separated by spaces. A field is '*' or a comma-separated list of
// numbers, ranges a-b and steps */n or a-b/n; a day of the week of 7 is
// Sunday, as 0 is. An expression no day can match is refused.
func parseCron(expr string) (cronExpr, error) {
	fields := strings.Fields(expr)
	if len(fields) != len(cronFields) {
		return cronExpr{}, fmt.Errorf("a cron expression has 5 fields (minute hour day-of-month month day-of-week), not %d", len(fields))
	}
	var bits [5]uint64
	for i, f := range fields {
		b, err := parseCronField(f, cronFields[i])
		if err != nil {
			return cronExpr{}, err
		}
		bits[i] = b
	}
	c := cronExpr{
		minute: bits[0], hour: bits[1], dom: bits[2], month: bits[3], dow: bits[4],
		domStar: strings.HasPrefix(fields[2], "*"),
		dowStar: strings.HasPrefix(fields[4], "*"),
	}
	if c.dow&(1<<7) != 0 {
		c.dow = c.dow&^(1<<7) | 1
	}
	if !c.domStar && c.dowStar && !c.someMonthHasADay() {
		return cronExpr{}, errors.New("the cron expression matches no day: no month it names has that day of the month")
	}
	return c, nil
}

// someMonthHasADay reports whether a day of the month the expression names
// falls in a month it names.
func (c cronExpr) someMonthHasADay() bool {
	for m := 1; m <= 12; m++ {
		if c.month&(1<<m) == 0 {
			continue
		}
		for d := 1; d <= daysIn[m]; d++ {
			if c.dom&(1<<d) != 0 {
				return true
			}
		}
	}
	return false
}

func parseCronField(s string, f cronField) (uint64, error) {
	var bits uint64
	for item := range strings.SplitSeq(s, ",") {
		lo, hi, step, err := parseCronItem(item, f)
		if err != nil {
			return 0, fmt.Errorf("cron %s %q: %w", f.name, s, err)
		}
		for v := lo; v <= hi; v += step {
			bits |= 1 << v
		}
	}
	return bits, nil
}

// parseCronItem reads '*', '*/n', 'a', 'a-b' or 'a-b/n'.
func parseCronItem(item string, f cronField) (lo, hi, step int, err error) {
	rng, stepText, stepped := strings.Cut(item, "/")
	step = 1
	if stepped {
		if step, err = cronNumber(stepText, 1, f.max); err != nil {
			return 0, 0, 0, fmt.Errorf("the step: %w", err)
		}
	}
	if rng == "*" {
		return f.min, f.max, step, nil
	}
	a, b, isRange := strings.Cut(rng, "-")
	if stepped && !isRange {
		return 0, 0, 0, errors.New("a step follows '*' or a range")
	}
	if lo, err = cronNumber(a, f.min, f.max); err != nil {
		return 0, 0, 0, err
	}
	hi = lo
	if isRange {
		if hi, err = cronNumber(b, f.min, f.max); err != nil {
			return 0, 0, 0, err
		}
		if hi < lo {
			return 0, 0, 0, fmt.Errorf("the range %d-%d runs backwards", lo, hi)
		}
	}
	return lo, hi, step, nil
}

// cronNumber reads a decimal number from min to max.
func cronNumber(s string, lo, hi int) (int, error) {
	if s == "" || strings.Trim(s, "0123456789") != "" {
		return 0, fmt.Errorf("%q is not a number from %d to %d", s, lo, hi)
	}
	n, err := strconv.Atoi(s)
	if err != nil || n < lo || n > hi {
		return 0, fmt.Errorf("%q is not a number from %d to %d", s, lo, hi)
	}
	return n, nil
}

// dayMatches reports whether the date (its year, month and day; the clock
// is ignored) matches the day fields and the month.
func (c cronExpr) dayMatches(d time.Time) bool {
	if c.month&(1<<int(d.Month())) == 0 {
		return false
	}
	dom := c.dom&(1<<d.Day()) != 0
	dow := c.dow&(1<<int(d.Weekday())) != 0
	if !c.domStar && !c.dowStar {
		return dom || dow
	}
	return dom && dow
}

// next is the first time after the given one, by the minute, whose wall
// clock in loc the expression matches. A wall time loc skips (a
// daylight-saving change forward) does not match that day; one loc repeats
// matches once, as next never goes back to a wall time at or before
// after's. false only when nothing matches within cronSearchDays.
func (c cronExpr) next(after time.Time, loc *time.Location) (time.Time, bool) {
	w := after.In(loc)
	// Wall clocks are compared as UTC times, which have no gaps.
	from := time.Date(w.Year(), w.Month(), w.Day(), w.Hour(), w.Minute(), 0, 0, time.UTC).Add(time.Minute)
	day := time.Date(from.Year(), from.Month(), from.Day(), 0, 0, 0, 0, time.UTC)
	for i := range cronSearchDays {
		d := day.AddDate(0, 0, i)
		if !c.dayMatches(d) {
			continue
		}
		for h := range 24 {
			if c.hour&(1<<h) == 0 {
				continue
			}
			for m := range 60 {
				if c.minute&(1<<m) == 0 {
					continue
				}
				if time.Date(d.Year(), d.Month(), d.Day(), h, m, 0, 0, time.UTC).Before(from) {
					continue
				}
				t := time.Date(d.Year(), d.Month(), d.Day(), h, m, 0, 0, loc)
				if t.Day() != d.Day() || t.Hour() != h || t.Minute() != m {
					continue // a wall time loc skips
				}
				if !t.After(after) {
					continue // the first of a repeated wall time, already past
				}
				return t, true
			}
		}
	}
	return time.Time{}, false
}
