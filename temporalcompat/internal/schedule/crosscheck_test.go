package schedule

import (
	"testing"
	"time"

	"github.com/robfig/cron/v3"
	schedulepb "go.temporal.io/api/schedule/v1"
)

// crossCheckCrons restrict at most one of day of month and day of week:
// with both restricted, cron fires on either and Temporal on both.
var crossCheckCrons = []string{
	"*/15 * * * *", "0 9 * * 1-5", "30 2 1 * *", "0 0 29 2 *", "5 4 * * sun",
	"0 */3 * * *", "0 12 * jan,jul *", "15,45 8-17 * * mon-fri", "0 0 31 * *",
	"59 23 * * 6", "0 0 1 */2 *", "7 1-3 * * *", "0 2,3 * 3,10 0", "*/10 1-3 * * 0",
	"30 1,2 * 4,10,11 *", "45 * * * *", "* 1-2 * * *",
}

// TestNextMatchesRobfigCron compares Next with another implementation of
// five-field cron strings (robfig/cron v3, which a Temporal server uses for
// cron workflows), in UTC, in zones with daylight saving time on both sides
// of UTC, and in zones with offsets of 30 and 45 minutes.
func TestNextMatchesRobfigCron(t *testing.T) {
	for _, tz := range []string{"UTC", "Europe/Berlin", "America/New_York", "Australia/Sydney", "Asia/Tokyo", "Asia/Kolkata", "Australia/Adelaide", "Asia/Kathmandu"} {
		loc, err := time.LoadLocation(tz)
		if err != nil {
			t.Fatal(err)
		}
		for _, expr := range crossCheckCrons {
			ours, err := Compile(&schedulepb.ScheduleSpec{CronString: []string{expr}, TimezoneName: tz})
			if err != nil {
				t.Fatalf("%s: %v", expr, err)
			}
			theirs, err := cron.ParseStandard(expr) // it reads the clock in the zone of the time it is given
			if err != nil {
				t.Fatalf("%s: %v", expr, err)
			}
			after := time.Date(2026, 1, 1, 0, 0, 0, 0, loc)
			for i := range 300 {
				got, _, ok := ours.Next(after, "")
				want := theirs.Next(after.In(loc))
				if !ok && want.IsZero() {
					break // neither has one (no February 29 from 2097 to 2100)
				}
				if !ok || !got.Equal(want) {
					t.Fatalf("%s in %s: next after %s (step %d) = %s, %v; cron says %s", expr, tz, after, i, got, ok, want)
				}
				after = got
			}
		}
	}
}

// TestNextMatchesBruteForceAtTransitions walks every minute around each
// 2026 offset change of a zone and compares the minutes whose wall clock
// matches with the times Next returns in turn: a repeated time fires twice,
// a skipped one never. The zones change on both sides of UTC, by an hour
// and by 30 minutes, or have offsets of 30 and 45 minutes.
func TestNextMatchesBruteForceAtTransitions(t *testing.T) {
	for _, tz := range []string{
		"Europe/Berlin", "America/Los_Angeles", "Australia/Sydney", "Australia/Lord_Howe",
		"America/St_Johns", "Asia/Kolkata", "Asia/Kathmandu",
	} {
		loc, err := time.LoadLocation(tz)
		if err != nil {
			t.Fatal(err)
		}
		windows := transitions(loc, 2026)
		if len(windows) == 0 {
			windows = []time.Time{time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)}
		}
		for _, expr := range crossCheckCrons {
			spec, err := Compile(&schedulepb.ScheduleSpec{CronString: []string{expr}, TimezoneName: tz})
			if err != nil {
				t.Fatalf("%s: %v", expr, err)
			}
			cc := spec.calendars[0]
			for _, at := range windows {
				from, to := at.Add(-50*time.Hour), at.Add(50*time.Hour)
				var want []time.Time
				for m := from.Add(time.Minute); !m.After(to); m = m.Add(time.Minute) {
					if cc.matches(m) {
						want = append(want, m)
					}
				}
				var got []time.Time
				for after := from; ; {
					next, _, ok := spec.Next(after, "")
					if !ok || next.After(to) {
						break
					}
					got = append(got, next)
					after = next
				}
				if len(got) != len(want) {
					t.Fatalf("%s in %s around %s: Next gives %d times, brute force %d\n got %v\nwant %v", expr, tz, at, len(got), len(want), got, want)
				}
				for i := range want {
					if !got[i].Equal(want[i]) {
						t.Fatalf("%s in %s around %s: time %d is %s, brute force %s", expr, tz, at, i, got[i], want[i])
					}
				}
			}
		}
	}
}

// transitions are the instants in year at which loc changes its offset.
func transitions(loc *time.Location, year int) []time.Time {
	var out []time.Time
	t := time.Date(year, 1, 1, 0, 0, 0, 0, time.UTC)
	_, prev := t.In(loc).Zone()
	for end := t.AddDate(1, 0, 0); t.Before(end); t = t.Add(15 * time.Minute) {
		if _, off := t.In(loc).Zone(); off != prev {
			out = append(out, t)
			prev = off
		}
	}
	return out
}
