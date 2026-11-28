package schedule

import (
	"testing"
	"time"

	schedulepb "go.temporal.io/api/schedule/v1"
	"google.golang.org/protobuf/types/known/durationpb"
	"google.golang.org/protobuf/types/known/timestamppb"
)

func cronOnly(cron ...string) *schedulepb.ScheduleSpec {
	return &schedulepb.ScheduleSpec{CronString: cron}
}

func TestNextCalendarBasics(t *testing.T) {
	tests := []struct {
		name  string
		spec  *schedulepb.ScheduleSpec
		after string
		want  string
	}{
		{
			name:  "hourly cron strictly after exact match",
			spec:  cronOnly("0 * * * *"),
			after: "2026-01-01T00:00:00Z",
			want:  "2026-01-01T01:00:00Z",
		},
		{
			name:  "hourly cron after fractional second",
			spec:  cronOnly("0 * * * *"),
			after: "2025-12-31T23:59:59.5Z",
			want:  "2026-01-01T00:00:00Z",
		},
		{
			name:  "weekday minutes across weekend",
			spec:  cronOnly("*/15 9-17 * * mon-fri"),
			after: "2026-01-02T17:45:00Z", // Friday, at the last matching minute
			want:  "2026-01-05T09:00:00Z", // Monday
		},
		{
			name:  "day 31 skips thirty day months",
			spec:  cronOnly("0 0 31 * *"),
			after: "2026-04-30T00:00:00Z",
			want:  "2026-05-31T00:00:00Z",
		},
		{
			name:  "February 29 skips nonleap years",
			spec:  cronOnly("0 12 29 feb *"),
			after: "2027-02-28T00:00:00Z",
			want:  "2028-02-29T12:00:00Z",
		},
		{
			name:  "February 29 next leap day",
			spec:  cronOnly("0 12 29 feb *"),
			after: "2028-02-29T12:00:00Z",
			want:  "2032-02-29T12:00:00Z",
		},
		{
			name:  "year range first following year",
			spec:  cronOnly("0 0 12 1 jan * 2026-2028"),
			after: "2026-01-01T12:00:00Z",
			want:  "2027-01-01T12:00:00Z",
		},
		{
			name:  "day of month and day of week are conjunctive",
			spec:  cronOnly("0 0 13 * fri"),
			after: "2026-01-01T00:00:00Z",
			want:  "2026-02-13T00:00:00Z",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			compiled := mustCompile(t, tt.spec)
			requireNext(t, compiled, mustTime(t, tt.after), tt.want)
		})
	}
}

func TestNextSteppedYearRange(t *testing.T) {
	compiled := mustCompile(t, cronOnly("0 0 0 1 jan * 2024-2040/4"))
	requireNext(t, compiled, mustTime(t, "2025-01-01T00:00:00Z"), "2028-01-01T00:00:00Z")
	requireNoNext(t, compiled, mustTime(t, "2040-01-01T00:00:00Z"))
}

func TestNextYearRangeEnd(t *testing.T) {
	compiled := mustCompile(t, cronOnly("0 0 12 1 jan * 2026-2028"))
	requireNoNext(t, compiled, mustTime(t, "2028-01-01T12:00:00Z"))
}

func TestNextIntervals(t *testing.T) {
	tests := []struct {
		name  string
		spec  *schedulepb.ScheduleSpec
		after string
		want  string
	}{
		{
			name:  "proto comment example",
			spec:  cronOnly("@every 28d/3d5h23m"),
			after: "2022-02-17T00:00:00Z",
			want:  "2022-02-20T05:23:00Z",
		},
		{
			name: "phase larger than interval is reduced",
			spec: &schedulepb.ScheduleSpec{Interval: []*schedulepb.IntervalSpec{{
				Interval: durationpb.New(time.Hour),
				Phase:    durationpb.New(25 * time.Hour),
			}}},
			after: "2022-02-17T00:00:00Z",
			want:  "2022-02-17T01:00:00Z",
		},
		{
			name: "fractional interval is truncated",
			spec: &schedulepb.ScheduleSpec{Interval: []*schedulepb.IntervalSpec{{
				Interval: durationpb.New(1500 * time.Millisecond),
			}}},
			after: "2022-02-17T00:00:00Z",
			want:  "2022-02-17T00:00:01Z",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			compiled := mustCompile(t, tt.spec)
			requireNext(t, compiled, mustTime(t, tt.after), tt.want)
		})
	}
}

func TestNextIntervalBeforeEpochUsesFloorDivision(t *testing.T) {
	spec := &schedulepb.ScheduleSpec{Interval: []*schedulepb.IntervalSpec{{
		Interval: durationpb.New(10 * time.Second),
		Phase:    durationpb.New(5 * time.Second),
	}}}
	compiled := mustCompile(t, spec)
	requireNext(t, compiled, mustTime(t, "1969-12-31T23:59:50Z"), "1969-12-31T23:59:55Z")
	requireNext(t, compiled, mustTime(t, "1970-01-01T00:00:00Z"), "1970-01-01T00:00:05Z")
}

func TestNextUnionAndDuplicates(t *testing.T) {
	// Both the calendar and the interval match every hour at minute 30.
	spec := &schedulepb.ScheduleSpec{
		CronString: []string{"30 * * * *"},
		Interval: []*schedulepb.IntervalSpec{{
			Interval: durationpb.New(time.Hour),
			Phase:    durationpb.New(30 * time.Minute),
		}},
	}
	compiled := mustCompile(t, spec)
	requireNext(t, compiled, mustTime(t, "2026-01-01T10:00:00Z"), "2026-01-01T10:30:00Z")
	// The duplicate representation of 10:30 in the union must not cause the
	// same second to be returned again after 10:30 itself.
	requireNext(t, compiled, mustTime(t, "2026-01-01T10:30:00Z"), "2026-01-01T11:30:00Z")
}

func TestNextUnionDifferentSources(t *testing.T) {
	spec := &schedulepb.ScheduleSpec{
		CronString: []string{"30 * * * *"},
		Interval:   []*schedulepb.IntervalSpec{{Interval: durationpb.New(time.Hour)}},
	}
	compiled := mustCompile(t, spec)
	requireNext(t, compiled, mustTime(t, "2026-01-01T10:00:00Z"), "2026-01-01T10:30:00Z")
	requireNext(t, compiled, mustTime(t, "2026-01-01T10:30:00Z"), "2026-01-01T11:00:00Z")
}

func TestNextExclusions(t *testing.T) {
	spec := cronOnly("0 * * * *")
	spec.ExcludeCalendar = []*schedulepb.CalendarSpec{{Hour: "12"}} //nolint:staticcheck // the deprecated field is still accepted
	compiled := mustCompile(t, spec)
	requireNext(t, compiled, mustTime(t, "2026-01-01T11:00:00Z"), "2026-01-01T13:00:00Z")
}

func TestNextExclusionAppliesToBothDSTCopies(t *testing.T) {
	spec := cronOnly("30 1 * * *")
	spec.TimezoneName = "America/Los_Angeles"
	spec.ExcludeCalendar = []*schedulepb.CalendarSpec{{Minute: "30", Hour: "1", Second: "0", DayOfMonth: "1", Month: "11", Year: "*", DayOfWeek: "*"}} //nolint:staticcheck // the deprecated field is still accepted
	compiled := mustCompile(t, spec)
	// Both 01:30 PDT and 01:30 PST are excluded, so the next action is the
	// following day's 01:30 PST.
	requireNext(t, compiled, mustTime(t, "2026-10-31T12:00:00Z"), "2026-11-02T09:30:00Z")
}

func TestNextTotalExclusion(t *testing.T) {
	spec := cronOnly("0 * * * *")
	spec.ExcludeCalendar = []*schedulepb.CalendarSpec{{ //nolint:staticcheck // the deprecated field is still accepted
		Second: "*", Minute: "*", Hour: "*", DayOfMonth: "*", Month: "*", Year: "*", DayOfWeek: "*",
	}}
	compiled := mustCompile(t, spec)
	requireNoNext(t, compiled, mustTime(t, "2026-01-01T11:00:00Z"))
}

func TestNextTotalExclusionProofs(t *testing.T) {
	t.Run("covered calendar", func(t *testing.T) {
		spec := cronOnly("0 * * * *")
		spec.ExcludeCalendar = []*schedulepb.CalendarSpec{{Second: "0", Minute: "0", Hour: "*", DayOfMonth: "*", Month: "*", Year: "*", DayOfWeek: "*"}} //nolint:staticcheck // the deprecated field is still accepted
		compiled := mustCompile(t, spec)
		requireNoNext(t, compiled, mustTime(t, "2026-01-01T00:00:00Z"))
	})

	t.Run("covered UTC interval", func(t *testing.T) {
		spec := &schedulepb.ScheduleSpec{
			Interval: []*schedulepb.IntervalSpec{{Interval: durationpb.New(time.Hour)}},
			ExcludeCalendar: []*schedulepb.CalendarSpec{{ //nolint:staticcheck // the deprecated field is still accepted
				Second: "0", Minute: "0", Hour: "*", DayOfMonth: "*", Month: "*", Year: "*", DayOfWeek: "*",
			}},
		}
		compiled := mustCompile(t, spec)
		requireNoNext(t, compiled, mustTime(t, "2026-01-01T00:00:00Z"))
	})
}

func TestNextStartAndEndTime(t *testing.T) {
	start := time.Date(2026, 1, 2, 0, 0, 0, 0, time.UTC)
	end := time.Date(2026, 1, 3, 0, 0, 0, 0, time.UTC)
	spec := cronOnly("0 0 * * *")
	spec.StartTime = timestamppb.New(start)
	spec.EndTime = timestamppb.New(end)
	compiled := mustCompile(t, spec)

	// Both bounds are inclusive.
	requireNext(t, compiled, mustTime(t, "2026-01-01T12:00:00Z"), "2026-01-02T00:00:00Z")
	requireNext(t, compiled, mustTime(t, "2026-01-02T00:00:00Z"), "2026-01-03T00:00:00Z")
	requireNoNext(t, compiled, mustTime(t, "2026-01-03T00:00:00Z"))
}

func TestNextFractionalStartTime(t *testing.T) {
	// As on a server, matching starts one second before start_time, so
	// midnight on January 2 matches although it is half a second before a
	// start time halfway through that second.
	start := time.Date(2026, 1, 2, 0, 0, 0, 500_000_000, time.UTC)
	spec := cronOnly("0 0 * * *")
	spec.StartTime = timestamppb.New(start)
	compiled := mustCompile(t, spec)
	requireNext(t, compiled, mustTime(t, "2026-01-01T12:00:00Z"), "2026-01-02T00:00:00Z")
	// From inside the second, the next match is the following one.
	requireNext(t, compiled, mustTime(t, "2026-01-02T00:00:00.25Z"), "2026-01-03T00:00:00Z")
}

func TestNextStrictlyAfter(t *testing.T) {
	compiled := mustCompile(t, cronOnly("0 * * * *"))
	requireNext(t, compiled, mustTime(t, "2026-01-01T00:00:00Z"), "2026-01-01T01:00:00Z")
	requireNext(t, compiled, mustTime(t, "2026-01-01T00:00:00.000000001Z"), "2026-01-01T01:00:00Z")
	requireNext(t, compiled, mustTime(t, "2026-01-01T00:59:59.999999999Z"), "2026-01-01T01:00:00Z")
}

func TestNextRangeEndBeforeStartMeansSingleValue(t *testing.T) {
	calendar := &schedulepb.StructuredCalendarSpec{
		Second:     []*schedulepb.Range{singleRange(0)},
		Minute:     []*schedulepb.Range{{Start: 30, End: 10}}, // normalized to the single value 30
		Hour:       []*schedulepb.Range{singleRange(12)},
		DayOfMonth: []*schedulepb.Range{fullRange(1, 31)},
		Month:      []*schedulepb.Range{fullRange(1, 12)},
		DayOfWeek:  []*schedulepb.Range{fullRange(0, 6)},
	}
	compiled := mustCompile(t, &schedulepb.ScheduleSpec{StructuredCalendar: []*schedulepb.StructuredCalendarSpec{calendar}})
	requireNext(t, compiled, mustTime(t, "2026-01-01T12:00:00Z"), "2026-01-01T12:30:00Z")
}

func TestNextTextRangeEndBeforeStartMeansSingleValue(t *testing.T) {
	compiled := mustCompile(t, cronOnly("30-10 12 * * *"))
	requireNext(t, compiled, mustTime(t, "2026-01-01T12:00:00Z"), "2026-01-01T12:30:00Z")
}

func TestNextNoTimes(t *testing.T) {
	t.Run("empty spec", func(t *testing.T) {
		compiled := mustCompile(t, &schedulepb.ScheduleSpec{})
		requireNoNext(t, compiled, mustTime(t, "2026-01-01T00:00:00Z"))
	})

	t.Run("calendar with an empty nonyear field", func(t *testing.T) {
		compiled := mustCompile(t, &schedulepb.ScheduleSpec{StructuredCalendar: []*schedulepb.StructuredCalendarSpec{{
			Minute: []*schedulepb.Range{singleRange(0)},
		}}})
		requireNoNext(t, compiled, mustTime(t, "2026-01-01T00:00:00Z"))
	})

	t.Run("years after 2100", func(t *testing.T) {
		compiled := mustCompile(t, cronOnly("0 0 0 1 jan * 2101-2105"))
		requireNoNext(t, compiled, mustTime(t, "2026-01-01T00:00:00Z"))
	})
}

func TestNextStopsAtEndOfYear2100(t *testing.T) {
	compiled := mustCompile(t, &schedulepb.ScheduleSpec{Interval: []*schedulepb.IntervalSpec{{
		Interval: durationpb.New(time.Second),
	}}})
	requireNext(t, compiled, mustTime(t, "2100-12-31T23:59:58Z"), "2100-12-31T23:59:59Z")
	requireNoNext(t, compiled, mustTime(t, "2100-12-31T23:59:59Z"))
}

func TestNextDSTFallBackRepeatedHour(t *testing.T) {
	spec := cronOnly("30 1 * * *")
	spec.TimezoneName = "America/Los_Angeles"
	compiled := mustCompile(t, spec)

	first := "2026-11-01T08:30:00Z"  // 1:30 PDT (UTC-7)
	second := "2026-11-01T09:30:00Z" // 1:30 PST (UTC-8)
	requireNext(t, compiled, mustTime(t, "2026-10-31T12:00:00Z"), first)
	requireNext(t, compiled, mustTime(t, first), second)
	requireNext(t, compiled, mustTime(t, "2026-11-01T08:45:00Z"), second)
	requireNext(t, compiled, mustTime(t, second), "2026-11-02T09:30:00Z")
}

func TestNextDSTSpringForwardMissingHour(t *testing.T) {
	spec := cronOnly("30 2 * * *")
	spec.TimezoneName = "America/Los_Angeles"
	compiled := mustCompile(t, spec)

	// 2026-03-08 has no 2:30 in America/Los_Angeles.
	requireNext(t, compiled, mustTime(t, "2026-03-07T12:00:00Z"), "2026-03-09T09:30:00Z")
	requireNext(t, compiled, mustTime(t, "2026-03-08T09:00:00Z"), "2026-03-09T09:30:00Z")
}

func TestNextDSTFallBackOrdersRepeatedHour(t *testing.T) {
	spec := cronOnly("* 1 * * *") // every minute during the 1am wall-clock hour
	spec.TimezoneName = "America/Los_Angeles"
	compiled := mustCompile(t, spec)

	tests := []struct {
		after string
		want  string
	}{
		{"2026-11-01T08:29:00Z", "2026-11-01T08:30:00Z"}, // first 1:30 PDT
		{"2026-11-01T08:30:00Z", "2026-11-01T08:31:00Z"}, // still first pass
		{"2026-11-01T08:59:00Z", "2026-11-01T09:00:00Z"}, // second 1:00 PST
		{"2026-11-01T09:00:00Z", "2026-11-01T09:01:00Z"}, // second pass
		{"2026-11-01T09:59:00Z", "2026-11-02T09:00:00Z"}, // next day, 1:00 PST
	}
	for _, tt := range tests {
		requireNext(t, compiled, mustTime(t, tt.after), tt.want)
	}
}

func TestNextDSTSpringForwardCompressesHour(t *testing.T) {
	spec := cronOnly("* 1-3 * * *") // every minute in the 1am, 2am, and 3am wall-clock hours
	spec.TimezoneName = "America/Los_Angeles"
	compiled := mustCompile(t, spec)

	// The minute after 1:59 PST is 3:00 PDT; the entire 2am hour is missing.
	requireNext(t, compiled, mustTime(t, "2026-03-08T09:59:00Z"), "2026-03-08T10:00:00Z")
	requireNext(t, compiled, mustTime(t, "2026-03-08T10:00:00Z"), "2026-03-08T10:01:00Z")
}

func TestNextSparseCalendarPerformance(t *testing.T) {
	compiled := mustCompile(t, cronOnly("0 12 29 feb *"))
	after := mustTime(t, "2025-01-01T00:00:00Z")
	started := time.Now()
	nominal, _, ok := compiled.Next(after, "")
	elapsed := time.Since(started)
	if !ok {
		t.Fatal("Next() did not find leap-day match")
	}
	want := mustTime(t, "2028-02-29T12:00:00Z")
	if !nominal.Equal(want) {
		t.Fatalf("nominal = %s, want %s", nominal, want)
	}
	if elapsed >= 10*time.Millisecond {
		t.Fatalf("Next() on once-per-four-years calendar took %s, want well under 10ms", elapsed)
	}
}

func bruteCalendarNext(cc *compiledCalendar, after, horizon time.Time) (time.Time, bool) {
	// after.Unix() is the floor of the seconds representation even for times
	// with fractional seconds, so floor+1 is the first whole second strictly
	// after after.
	candidate := time.Unix(after.Unix()+1, 0).UTC()
	for !candidate.After(horizon) {
		if cc.matches(candidate) {
			return candidate, true
		}
		candidate = candidate.Add(time.Second)
	}
	return time.Time{}, false
}

func TestCalendarNextAgreesWithBruteForceAroundDST(t *testing.T) {
	tests := []struct {
		name  string
		cron  string
		after string
	}{
		{name: "fall single minute", cron: "30 1 * * *", after: "2026-11-01T07:52:13.4Z"},
		{name: "fall every minute", cron: "* 1 * * *", after: "2026-11-01T08:58:59.9Z"},
		{name: "fall after transition", cron: "15,45 1 * * *", after: "2026-11-01T09:14:59.999999999Z"},
		{name: "spring compressed hours", cron: "* 1-3 * * *", after: "2026-03-08T09:58:20.5Z"},
		{name: "spring missing minute", cron: "30 2 * * *", after: "2026-03-08T01:00:00Z"},
		{name: "normal days", cron: "17 4 * * mon-fri", after: "2026-01-02T23:00:00Z"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			spec := cronOnly(tt.cron)
			spec.TimezoneName = "America/Los_Angeles"
			compiled := mustCompile(t, spec)
			if len(compiled.calendars) != 1 {
				t.Fatalf("got %d compiled calendars, want 1", len(compiled.calendars))
			}
			after := mustTime(t, tt.after)
			got, gotOK := compiled.calendars[0].next(after)
			want, wantOK := bruteCalendarNext(compiled.calendars[0], after, after.Add(72*time.Hour))
			if gotOK != wantOK {
				t.Fatalf("next ok = %v, brute force ok = %v (got %s want %s)", gotOK, wantOK, got, want)
			}
			if gotOK && !got.Equal(want) {
				t.Fatalf("next = %s, brute force = %s", got.Format(time.RFC3339Nano), want.Format(time.RFC3339Nano))
			}
		})
	}
}
