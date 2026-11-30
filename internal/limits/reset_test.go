package limits

import (
	"encoding/json"
	"os"
	"testing"
	"time"
	// The named-zone rows need time-zone data; the test binary carries its
	// own so they pass on a system without any. The package itself reads
	// only the system's.
	_ "time/tzdata"
)

type resetRow struct {
	Case    string `json:"case"`
	Error   string `json:"error"`
	Now     string `json:"now"`
	Reset   string `json:"reset"`
	AfterMs int64  `json:"afterMs"`
}

func mustTime(t *testing.T, s string) time.Time {
	t.Helper()
	at, err := time.Parse(time.RFC3339Nano, s)
	if err != nil {
		t.Fatalf("bad time %q: %v", s, err)
	}
	return at
}

// caseFoldedZones are the golden rows whose zone is written in another case
// than its name. Intl folds case; this package looks zones up as written,
// so on a case-sensitive file system they read as unknown zones.
var caseFoldedZones = map[string]string{
	"a lower-case zone": "europe/berlin",
	"UTC in lower case": "utc",
}

// TestParseReset reproduces every row of the reference's reset table.
func TestParseReset(t *testing.T) {
	b, err := os.ReadFile("../../testdata/ts-golden/resets.json")
	if err != nil {
		t.Fatal(err)
	}
	var rows []resetRow
	if err := json.Unmarshal(b, &rows); err != nil {
		t.Fatal(err)
	}
	if len(rows) == 0 {
		t.Fatal("no rows")
	}
	seen := map[string]bool{}
	for _, r := range rows {
		t.Run(r.Case, func(t *testing.T) {
			now := mustTime(t, r.Now)
			want := mustTime(t, r.Reset)
			got := ParseReset(r.Error, now)
			if zone, folded := caseFoldedZones[r.Case]; folded {
				seen[r.Case] = true
				if _, found := location(zone); !found {
					// The one accepted difference: an unknown zone.
					want = now.Add(DefaultPause)
				}
			} else if got.Sub(now).Milliseconds() != r.AfterMs {
				t.Errorf("after = %d ms, want %d", got.Sub(now).Milliseconds(), r.AfterMs)
			}
			if !got.Equal(want) || got.Location() != time.UTC {
				t.Errorf("ParseReset(%q, %s) = %s, want %s", r.Error, r.Now, got.Format(time.RFC3339Nano), want.Format(time.RFC3339Nano))
			}
		})
	}
	for name := range caseFoldedZones {
		if !seen[name] {
			t.Errorf("the golden has no row %q", name)
		}
	}
}

// TestParseResetReference ports the reset cases of the reference's usage
// tests.
func TestParseResetReference(t *testing.T) {
	now := time.Date(2026, 11, 22, 12, 0, 0, 0, time.UTC)
	at := func(s string) time.Time { return mustTime(t, s) }
	five := now.Add(ResetGrace)
	hour := now.Add(DefaultPause)
	cases := []struct {
		err  string
		now  time.Time
		want time.Time
	}{
		{"You've hit your limit \u00b7 resets 2026-11-22T18:00:00Z", now, at("2026-11-22T18:00:00Z")},
		{"resets 2026-11-23T01:30:00+02:00", now, at("2026-11-22T23:30:00Z")},
		{"You've hit your limit \u00b7 resets 7pm", now, at("2026-11-22T19:00:00Z")},
		{"You've hit your limit \u00b7 resets 10am", now, at("2026-11-23T10:00:00Z")},
		{"resets 12:30pm", now, at("2026-11-22T12:30:00Z")},
		{"resets 12am", now, at("2026-11-23T00:00:00Z")},
		{"resets 7:30pm (Europe/Berlin)", now, at("2026-11-22T18:30:00Z")},
		{"resets 11am (Europe/Berlin)", now, at("2026-11-23T10:00:00Z")},
		{"resets 9am (America/New_York)", at("2026-10-31T20:00:00Z"), at("2026-11-01T14:00:00Z")},
		{"Error: You've hit your weekly limit \u00b7 resets Nov 1, 7pm (Europe/Berlin)", at("2026-10-30T09:00:00Z"), at("2026-11-01T18:00:00Z")},
		{"resets Jan 2, 9:15am (UTC)", at("2026-12-30T10:00:00Z"), at("2027-01-02T09:15:00Z")},
		{"resets Jul 4, 6am (Europe/Berlin)", at("2027-06-30T12:00:00Z"), at("2027-07-04T04:00:00Z")},
		{"resets 12pm", now, five},
		{"resets 12pm", now.Add(4 * time.Second), now.Add(4*time.Second + ResetGrace)},
		{"resets 1pm (Europe/Berlin)", now, five},
		{"resets 11am", now, five},
		{"resets 11am", now.Add(time.Millisecond), at("2026-11-23T11:00:00Z")},
		{"resets 11:59pm", at("2026-11-23T00:20:00Z"), at("2026-11-23T00:25:00Z")},
		{"resets 2026-11-22T11:59:56Z", now, five},
		{"resets Nov 22, 12pm (UTC)", now.Add(4 * time.Second), now.Add(4*time.Second + ResetGrace)},
		{"turn failed\nYou've hit your usage limit \u00b7 resets 9pm\nretrying never resets anything", now, at("2026-11-22T21:00:00Z")},
		{"", now, hour},
		{"You've hit your limit", now, hour},
		{"You've hit your limit \u00b7 resets soon", now, hour},
		{"resets 7pm (Mars/Olympus)", now, hour},
		{"resets 13pm", now, hour},
		{"resets Foo 3, 7pm", now, hour},
		{"resets Feb 30, 7pm", now, hour},
		{"resets 2026-11-22T18:00:00", now, hour},
		{"resets Nov 1, 7pm (Europe/Berlin)", now, hour},
		{"resets 2026-11-22T10:00:00Z", now, hour},
	}
	for _, c := range cases {
		if got := ParseReset(c.err, c.now); !got.Equal(c.want) {
			t.Errorf("ParseReset(%q, %s) = %s, want %s", c.err, c.now.Format(time.RFC3339Nano), got.Format(time.RFC3339Nano), c.want.Format(time.RFC3339Nano))
		}
	}
}

// TestParseResetEdges holds rows past the golden table. Each expected value
// is what the reference's parseReset gives, run in Node.js.
func TestParseResetEdges(t *testing.T) {
	cases := []struct{ name, err, now, want string }{
		{"an offset zone with a colon", "resets 7pm (+02:00)", "2026-11-22T12:00:00.000Z", "2026-11-22T17:00:00.000Z"},
		{"an offset zone without a colon", "resets 7pm (+0530)", "2026-11-22T12:00:00.000Z", "2026-11-22T13:30:00.000Z"},
		{"an offset zone of hours only", "resets 7pm (+02)", "2026-11-22T12:00:00.000Z", "2026-11-22T17:00:00.000Z"},
		{"an offset zone with a minus sign", "resets 7pm (\u221205:00)", "2026-11-22T12:00:00.000Z", "2026-11-23T00:00:00.000Z"},
		{"an offset zone of 24 hours", "resets 7pm (+24:00)", "2026-11-22T12:00:00.000Z", "2026-11-22T13:00:00.000Z"},
		{"an offset zone with one hour digit", "resets 7pm (+2:00)", "2026-11-22T12:00:00.000Z", "2026-11-22T13:00:00.000Z"},
		{"the zone Local", "resets 7pm (Local)", "2026-11-22T12:00:00.000Z", "2026-11-22T13:00:00.000Z"},
		{"a zone with a space inside the parentheses", "resets 7pm ( Europe/Berlin)", "2026-11-22T12:00:00.000Z", "2026-11-22T13:00:00.000Z"},
		{"a zone alias", "resets 7pm (US/Eastern)", "2026-11-22T12:00:00.000Z", "2026-11-23T00:00:00.000Z"},
		{"an old zone name", "resets 7pm (Asia/Calcutta)", "2026-11-22T12:00:00.000Z", "2026-11-22T13:30:00.000Z"},
		{"a half-hour daylight-saving gap", "resets 2:15am (Australia/Lord_Howe)", "2026-10-03T12:00:00.000Z", "2026-10-03T15:45:00.000Z"},
		{"a space before trailing punctuation", "resets 7pm ;", "2026-11-22T12:00:00.000Z", "2026-11-22T13:00:00.000Z"},
		{"a long s in the month name", "resets Septemb\u017fr 1, 7pm", "2026-08-30T12:00:00.000Z", "2026-08-30T13:00:00.000Z"},
		{"a Kelvin sign in the month name", "resets \u212aov 1, 7pm", "2026-10-30T12:00:00.000Z", "2026-10-30T13:00:00.000Z"},
		{"a no-break space before pm", "resets 7\u00a0pm", "2026-11-22T12:00:00.000Z", "2026-11-22T19:00:00.000Z"},
		{"an ideographic space in a date", "resets Nov\u30001,\u30007pm", "2026-10-30T12:00:00.000Z", "2026-11-01T19:00:00.000Z"},
		{"a byte-order mark after the time", "resets 7pm\ufeff", "2026-11-22T12:00:00.000Z", "2026-11-22T19:00:00.000Z"},
		{"upper-case PM with minutes", "resets 07:05PM", "2026-11-22T12:00:00.000Z", "2026-11-22T19:05:00.000Z"},
		{"a time of day with no space before the zone", "resets 7pm(Europe/Berlin)", "2026-11-22T12:00:00.000Z", "2026-11-22T18:00:00.000Z"},
		{"a lone surrogate in the refusal line", "You've hit your limit \xed\xa0\x80 \u00b7 resets 7pm", "2026-11-22T12:00:00.000Z", "2026-11-22T19:00:00.000Z"},
		{"a lone surrogate in the phrase", "resets 7pm \xed\xa0\x80", "2026-11-22T12:00:00.000Z", "2026-11-22T13:00:00.000Z"},
		{"an astral character in the zone", "resets 7pm (\U0001f600)", "2026-11-22T12:00:00.000Z", "2026-11-22T13:00:00.000Z"},
		{"Arabic-Indic digits", "resets \u0667pm", "2026-11-22T12:00:00.000Z", "2026-11-22T13:00:00.000Z"},
		{"fraction with leading zeros past nine digits", "resets 2026-11-22T18:00:00.0001234567890Z", "2026-11-22T12:00:00.000Z", "2026-11-22T18:00:00.123Z"},
		{"fraction of five digits with leading zeros", "resets 2026-11-22T18:00:00.00012Z", "2026-11-22T12:00:00.000Z", "2026-11-22T18:00:00.000Z"},
		{"hour 24 with a non-zero fraction that reads as zero", "resets 2026-11-22T24:00:00.0001Z", "2026-11-22T12:00:00.000Z", "2026-11-22T13:00:00.000Z"},
		{"hour 24 with nine zero fraction digits", "resets 2026-11-22T24:00:00.000000000Z", "2026-11-22T12:00:00.000Z", "2026-11-23T00:00:00.000Z"},
		{"hour 24 with seconds", "resets 2026-11-22T24:00:01Z", "2026-11-22T12:00:00.000Z", "2026-11-22T13:00:00.000Z"},
		{"hour 24 with minutes", "resets 2026-11-22T24:01Z", "2026-11-22T12:00:00.000Z", "2026-11-22T13:00:00.000Z"},
		{"hour 25", "resets 2026-11-22T25:00Z", "2026-11-22T12:00:00.000Z", "2026-11-22T13:00:00.000Z"},
		{"second 60", "resets 2026-11-22T18:00:60Z", "2026-11-22T12:00:00.000Z", "2026-11-22T13:00:00.000Z"},
		{"offset +23:59", "resets 2026-11-23T18:00:00+23:59", "2026-11-22T12:00:00.000Z", "2026-11-22T18:01:00.000Z"},
		{"offset +24:00", "resets 2026-11-22T18:00:00+24:00", "2026-11-22T12:00:00.000Z", "2026-11-22T13:00:00.000Z"},
		{"offset minute 60", "resets 2026-11-22T18:00:00+00:60", "2026-11-22T12:00:00.000Z", "2026-11-22T13:00:00.000Z"},
		{"offset -00:00", "resets 2026-11-22T18:00:00-00:00", "2026-11-22T12:00:00.000Z", "2026-11-22T18:00:00.000Z"},
		{"April 31", "resets 2026-04-31T10:00Z", "2026-04-30T12:00:00.000Z", "2026-05-01T10:00:00.000Z"},
		{"day 32", "resets 2026-01-32T10:00Z", "2026-01-30T12:00:00.000Z", "2026-01-30T13:00:00.000Z"},
		{"day 00", "resets 2026-01-00T10:00Z", "2026-01-01T12:00:00.000Z", "2026-01-01T13:00:00.000Z"},
		{"month 00", "resets 2026-00-10T10:00Z", "2026-01-01T12:00:00.000Z", "2026-01-01T13:00:00.000Z"},
		{"February 29 at 24:00 in a common year", "resets 2027-02-29T24:00Z", "2027-02-28T12:00:00.000Z", "2027-03-02T00:00:00.000Z"},
		{"an ISO instant then words", "resets 2026-11-22T18:00:00Z please", "2026-11-22T12:00:00.000Z", "2026-11-22T13:00:00.000Z"},
		{"an ISO instant with a full stop", "resets 2026-11-22T18:00:00Z.", "2026-11-22T12:00:00.000Z", "2026-11-22T18:00:00.000Z"},
		{"the earliest resets phrase that has text", "resets \nresets 7pm", "2026-11-22T12:00:00.000Z", "2026-11-22T19:00:00.000Z"},
		{"a reset after U+2028 in the refusal line", "You've hit your weekly limit\u2028resets 7pm", "2026-11-22T12:00:00.000Z", "2026-11-22T19:00:00.000Z"},
		{"date and time, nearest is last year", "resets Dec 31, 7pm", "2027-01-01T12:00:00.000Z", "2027-01-01T13:00:00.000Z"},
		{"date and time half a year away", "resets Jul 2, 12am", "2027-01-01T00:00:00.000Z", "2027-07-02T00:00:00.000Z"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := ParseReset(c.err, mustTime(t, c.now))
			if want := mustTime(t, c.want); !got.Equal(want) {
				t.Errorf("ParseReset(%q, %s) = %s, want %s", c.err, c.now, got.Format(time.RFC3339Nano), c.want)
			}
		})
	}
}

// TestParseResetSubMillisecond reads now at millisecond resolution, as the
// engine stores it.
func TestParseResetSubMillisecond(t *testing.T) {
	now := time.Date(2026, 11, 22, 12, 0, 0, 750_400_000, time.UTC)
	got := ParseReset("resets 12pm", now)
	if want := time.Date(2026, 11, 22, 12, 5, 0, 750_000_000, time.UTC); !got.Equal(want) {
		t.Errorf("got %s, want %s", got.Format(time.RFC3339Nano), want.Format(time.RFC3339Nano))
	}
}

// TestParseInstant reads instants as Date.parse does, for a reset and for a
// wait's until. The expected values are Node.js's.
func TestParseInstant(t *testing.T) {
	cases := []struct{ in, want string }{
		{"2026-11-22T18:00:00Z", "2026-11-22T18:00:00.000Z"},
		{"2026-11-22T18:00Z", "2026-11-22T18:00:00.000Z"},
		{"2026-11-22T12:30:00-05:30", "2026-11-22T18:00:00.000Z"},
		{"2026-11-22T18:00:00.5Z", "2026-11-22T18:00:00.500Z"},
		{"2026-11-22T18:00:00.05Z", "2026-11-22T18:00:00.050Z"},
		{"2026-11-22T18:00:00.0001234567890Z", "2026-11-22T18:00:00.123Z"},
		{"2026-11-22T18:00:00.000000000000001Z", "2026-11-22T18:00:00.000Z"},
		{"2026-11-22T18:00:00.1234567891234Z", "2026-11-22T18:00:00.123Z"},
		{"2026-11-22T18:00:59.9999999999Z", "2026-11-22T18:00:59.999Z"},
		{"2026-11-22T24:00:00.000Z", "2026-11-23T00:00:00.000Z"},
		{"2026-11-22T24:00Z", "2026-11-23T00:00:00.000Z"},
		{"2026-02-31T10:00Z", "2026-03-03T10:00:00.000Z"},
		{"2024-02-29T24:00+05:00", "2024-02-29T19:00:00.000Z"},
		{"0000-01-01T00:00Z", "0000-01-01T00:00:00.000Z"},
		{"2026-11-22T24:00:00.5Z", ""},
		{"2026-11-22T24:00:01Z", ""},
		{"2026-11-22T18:00:00+00:60", ""},
		{"2026-13-01T00:00:00Z", ""},
		{"2026-11-22T18:60:00Z", ""},
		{"2026-11-22T18:00:00", ""},
		{"2026-11-22T18:00:00z", ""},
		{"2026-11-22 18:00:00Z", ""},
		{"2026-11-22T18:00:00.Z", ""},
		{"+002026-11-22T18:00:00Z", ""},
		{"2026-11-22T18:00:00+0200", ""},
		{" 2026-11-22T18:00:00Z", ""},
		{"2026-11-22T18:00:00Z\n", ""},
		{"\u0662026-11-22T18:00:00Z", ""},
	}
	for _, c := range cases {
		got, ok := ParseInstant(c.in)
		switch {
		case c.want == "" && ok:
			t.Errorf("ParseInstant(%q) = %s, want no instant", c.in, got.Format(time.RFC3339Nano))
		case c.want != "" && !ok:
			t.Errorf("ParseInstant(%q) gave no instant, want %s", c.in, c.want)
		case c.want != "" && !got.Equal(mustTime(t, c.want)):
			t.Errorf("ParseInstant(%q) = %s, want %s", c.in, got.Format(time.RFC3339Nano), c.want)
		}
	}
	if late, ok := ParseInstant("9999-12-31T23:59:59.999-23:59"); !ok || late.Year() != 10000 {
		t.Errorf("a late instant: %v %v", late, ok)
	}
}

func TestMilliseconds(t *testing.T) {
	cases := []struct {
		digits string
		want   int
	}{
		{"5", 500}, {"05", 50}, {"005", 5}, {"123", 123}, {"0005", 0},
		{"1234", 123}, {"123456789", 123}, {"1234567891234", 123}, {"0001234567890", 123},
	}
	for _, c := range cases {
		if got := milliseconds(numeral(c.digits), len(c.digits)); got != c.want {
			t.Errorf("milliseconds(%q) = %d, want %d", c.digits, got, c.want)
		}
	}
}

func TestFloorDiv(t *testing.T) {
	for _, c := range [][3]int64{{7, 2, 3}, {-7, 2, -4}, {-8, 2, -4}, {7, -2, -4}, {0, 5, 0}} {
		if got := floorDiv(c[0], c[1]); got != c[2] {
			t.Errorf("floorDiv(%d, %d) = %d, want %d", c[0], c[1], got, c[2])
		}
	}
}
