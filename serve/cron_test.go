package serve

import (
	"testing"
	"time"
	_ "time/tzdata" // the time zone tests do not depend on the machine's zone files
)

func mustCron(t *testing.T, expr string) cronExpr {
	t.Helper()
	c, err := parseCron(expr)
	if err != nil {
		t.Fatalf("parseCron(%q): %v", expr, err)
	}
	return c
}

func utc(s string) time.Time {
	t, err := time.Parse("2006-01-02 15:04:05", s)
	if err != nil {
		panic(err)
	}
	return t.UTC()
}

func TestCronNext(t *testing.T) {
	for _, c := range []struct{ expr, after, want string }{
		{"* * * * *", "2026-12-23 10:00:00", "2026-12-23 10:01:00"},
		{"* * * * *", "2026-12-23 10:00:59", "2026-12-23 10:01:00"},
		{"0 3 * * *", "2026-12-23 02:59:30", "2026-12-23 03:00:00"},
		{"0 3 * * *", "2026-12-23 03:00:10", "2026-12-24 03:00:00"},
		{"*/15 * * * *", "2026-12-23 10:14:00", "2026-12-23 10:15:00"},
		{"*/15 * * * *", "2026-12-23 10:45:00", "2026-12-23 11:00:00"},
		{"5-10/2 * * * *", "2026-12-23 10:06:00", "2026-12-23 10:07:00"},
		{"5-10/2 * * * *", "2026-12-23 10:09:00", "2026-12-23 11:05:00"},
		{"0,30 9,17 * * *", "2026-12-23 09:31:00", "2026-12-23 17:00:00"},
		// Month ends and the year end.
		{"0 0 31 * *", "2026-11-01 00:00:00", "2026-12-31 00:00:00"},
		{"0 0 1 * *", "2026-12-31 23:59:00", "2027-01-01 00:00:00"},
		{"59 23 31 12 *", "2026-12-31 23:59:00", "2027-12-31 23:59:00"},
		// A leap day.
		{"0 12 29 2 *", "2026-03-01 00:00:00", "2028-02-29 12:00:00"},
		// Day of the week: 2026-12-23 is a Wednesday; 0 and 7 are Sunday.
		{"0 9 * * 1-5", "2026-12-25 09:00:00", "2026-12-28 09:00:00"},
		{"0 9 * * 0", "2026-12-23 00:00:00", "2026-12-27 09:00:00"},
		{"0 9 * * 7", "2026-12-23 00:00:00", "2026-12-27 09:00:00"},
		// Both day fields restricted: either matches.
		{"0 0 1 * 5", "2026-12-23 00:00:00", "2026-12-25 00:00:00"},
		{"0 0 26 * 5", "2026-12-25 00:00:00", "2026-12-26 00:00:00"},
		// A day field that starts with '*', stepped or not, leaves the other
		// field alone to choose: here Fridays only.
		{"0 0 */1 * 5", "2026-12-23 00:00:00", "2026-12-25 00:00:00"},
		{"0 0 * 1 *", "2026-12-23 00:00:00", "2027-01-01 00:00:00"},
	} {
		got, ok := mustCron(t, c.expr).next(utc(c.after), time.UTC)
		if !ok || !got.Equal(utc(c.want)) {
			t.Errorf("%q after %s = %s, %v; want %s", c.expr, c.after, got, ok, c.want)
		}
	}
}

func TestCronNextInATimeZone(t *testing.T) {
	athens, err := time.LoadLocation("Europe/Athens")
	if err != nil {
		t.Fatal(err)
	}
	at := func(s string) time.Time {
		v, err := time.ParseInLocation("2006-01-02 15:04", s, athens)
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
	// 03:00 local is 01:00 UTC in winter.
	if got, _ := mustCron(t, "0 3 * * *").next(at("2026-12-23 02:00"), athens); !got.Equal(utc("2026-12-23 01:00:00")) {
		t.Errorf("winter: %s", got.UTC())
	}
	// 2027-03-28 03:00 local does not happen (03:00 -> 04:00): skipped that day.
	if got, _ := mustCron(t, "30 3 * * *").next(at("2027-03-28 01:00"), athens); !got.Equal(at("2027-03-29 03:30")) {
		t.Errorf("spring: %s", got)
	}
	// 2027-10-31 03:30 local happens twice (04:00 -> 03:00): fires once.
	first, _ := mustCron(t, "30 3 * * *").next(at("2027-10-31 01:00"), athens)
	if first.Day() != 31 || first.In(athens).Hour() != 3 {
		t.Fatalf("autumn: %s", first)
	}
	if again, _ := mustCron(t, "30 3 * * *").next(first, athens); !again.Equal(at("2027-11-01 03:30")) {
		t.Errorf("autumn fired again at %s", again)
	}
	// Every hour on the repeated hour fires once per wall time.
	n := 0
	for t0 := at("2027-10-31 02:00"); t0.Before(at("2027-10-31 05:00")); n++ {
		t0, _ = mustCron(t, "0 * * * *").next(t0, athens)
		if n > 10 {
			t.Fatal("runaway")
		}
	}
	if n != 3 { // 03:00, 04:00, 05:00 wall time; 03:00 not twice
		t.Errorf("fired %d times across the repeated hour", n)
	}
}

// Expressions whose matches are years apart keep firing: the search covers
// the whole 400-year cycle of the calendar.
func TestCronNextYearsAway(t *testing.T) {
	got, ok := mustCron(t, "0 0 29 2 */7").next(utc("2032-03-01 00:00:00"), time.UTC)
	if !ok || got.Weekday() != time.Sunday || got.Month() != time.February || got.Day() != 29 || got.Year() <= 2032 {
		t.Errorf("29 February on a Sunday after 2032: %s, %v", got, ok)
	}
	if got.Year()-2032 < 9 {
		t.Errorf("the test wants a match more than nine years away, got %s", got)
	}
}

// West of UTC, a repeated wall time's first occurrence comes first: a
// restart in the repeated hour after the fire does not fire again.
func TestCronNextAfterARepeatedTimeWestOfUTC(t *testing.T) {
	ny, err := time.LoadLocation("America/New_York")
	if err != nil {
		t.Fatal(err)
	}
	// 2027-11-07 01:00-02:00 happens twice; 01:10 EST is 06:10 UTC, after
	// 01:45 EDT (05:45 UTC) has fired.
	after := utc("2027-11-07 06:10:00")
	got, ok := mustCron(t, "45 1 * * *").next(after, ny)
	if !ok || !got.Equal(utc("2027-11-08 06:45:00")) {
		t.Errorf("next = %s, %v; want 2027-11-08 01:45 EST", got.UTC(), ok)
	}
	// Before the change, the first 01:45 fires.
	if got, _ := mustCron(t, "45 1 * * *").next(utc("2027-11-07 05:00:00"), ny); !got.Equal(utc("2027-11-07 05:45:00")) {
		t.Errorf("first = %s", got.UTC())
	}
}

func TestCronRefuses(t *testing.T) {
	for _, expr := range []string{
		"", "* * * *", "* * * * * *", "@daily", "0 0 * jan *", "0 0 * * mon",
		"60 * * * *", "* 24 * * *", "* * 0 * *", "* * 32 * *", "* * * 0 *", "* * * 13 *", "* * * * 8",
		"10-5 * * * *", "*/0 * * * *", "1-2/0 * * * *", "1,,2 * * * *", "-1 * * * *", "1- * * * *",
		"*/ * * * *", "5/2 * * * *", "** * * * *", "0 0 31 2 *", "0 0 30 2 *", "0 0 31 4,6,9,11 *",
	} {
		if _, err := parseCron(expr); err == nil {
			t.Errorf("parseCron(%q) accepted", expr)
		}
	}
}
