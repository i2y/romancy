package schedule

import (
	"strings"
	"testing"
	"time"

	schedulepb "go.temporal.io/api/schedule/v1"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/durationpb"
	"google.golang.org/protobuf/types/known/timestamppb"
)

func canonicalFiveFieldCalendar() *schedulepb.StructuredCalendarSpec {
	return &schedulepb.StructuredCalendarSpec{
		Second:     []*schedulepb.Range{singleRange(0)},
		Minute:     []*schedulepb.Range{singleRange(15)},
		Hour:       []*schedulepb.Range{singleRange(3)},
		DayOfMonth: []*schedulepb.Range{fullRange(1, 31)},
		Month:      []*schedulepb.Range{fullRange(1, 12)},
		DayOfWeek:  []*schedulepb.Range{fullRange(0, 6)},
	}
}

func TestCanonicalCronFields(t *testing.T) {
	tests := []struct {
		name  string
		cron  string
		check func(t *testing.T, cal *schedulepb.StructuredCalendarSpec)
	}{
		{
			name: "five fields",
			cron: "15 3 * * *",
			check: func(t *testing.T, cal *schedulepb.StructuredCalendarSpec) {
				if !proto.Equal(cal, canonicalFiveFieldCalendar()) {
					t.Fatalf("structured calendar = %v, want %v", cal, canonicalFiveFieldCalendar())
				}
			},
		},
		{
			name: "six fields with year",
			cron: "15 3 * * * 2027",
			check: func(t *testing.T, cal *schedulepb.StructuredCalendarSpec) {
				requireRangeList(t, cal.Year, singleRange(2027))
			},
		},
		{
			name: "seven fields with names",
			cron: "5 15 3 * January Monday 2026",
			check: func(t *testing.T, cal *schedulepb.StructuredCalendarSpec) {
				requireRangeList(t, cal.Second, singleRange(5))
				requireRangeList(t, cal.Month, singleRange(1))
				requireRangeList(t, cal.DayOfWeek, singleRange(1))
				requireRangeList(t, cal.Year, singleRange(2026))
			},
		},
		{
			name: "weekday range ending at seven",
			cron: "0 9 * * 5-7",
			check: func(t *testing.T, cal *schedulepb.StructuredCalendarSpec) {
				requireRangeList(t, cal.DayOfWeek, singleRange(0), fullRange(5, 6))
			},
		},
		{
			name: "stepped star",
			cron: "*/15 * * * *",
			check: func(t *testing.T, cal *schedulepb.StructuredCalendarSpec) {
				requireRangeList(t, cal.Minute, rng(0, 59, 15))
			},
		},
		{
			name: "stepped single value",
			cron: "10/20 * * * *",
			check: func(t *testing.T, cal *schedulepb.StructuredCalendarSpec) {
				requireRangeList(t, cal.Minute, rng(10, 59, 20))
			},
		},
		{
			name: "month and weekday lists with mixed case names",
			cron: "0 0 * mar,September mon,FRI",
			check: func(t *testing.T, cal *schedulepb.StructuredCalendarSpec) {
				requireRangeList(t, cal.Month, singleRange(3), singleRange(9))
				requireRangeList(t, cal.DayOfWeek, singleRange(1), singleRange(5))
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			input := &schedulepb.ScheduleSpec{CronString: []string{tt.cron}}
			before := proto.Clone(input).(*schedulepb.ScheduleSpec)
			canonical, err := Canonical(input)
			if err != nil {
				t.Fatalf("Canonical() error = %v", err)
			}
			if len(canonical.CronString) != 0 || len(canonical.Calendar) != 0 || len(canonical.ExcludeCalendar) != 0 { //nolint:staticcheck // the deprecated field is still accepted
				t.Fatalf("canonical spec still has uncompiled fields: %v", canonical)
			}
			if len(canonical.StructuredCalendar) != 1 {
				t.Fatalf("got %d structured calendars, want 1", len(canonical.StructuredCalendar))
			}
			tt.check(t, canonical.StructuredCalendar[0])
			if !proto.Equal(input, before) {
				t.Fatalf("Canonical modified its input: before %v, after %v", before, input)
			}
		})
	}
}

func TestCanonicalShorthands(t *testing.T) {
	tests := []struct {
		name       string
		cron       string
		minute     []*schedulepb.Range
		hour       []*schedulepb.Range
		dayOfMonth []*schedulepb.Range
		month      []*schedulepb.Range
		dayOfWeek  []*schedulepb.Range
	}{
		{"yearly", "@yearly", []*schedulepb.Range{singleRange(0)}, []*schedulepb.Range{singleRange(0)}, []*schedulepb.Range{singleRange(1)}, []*schedulepb.Range{singleRange(1)}, []*schedulepb.Range{fullRange(0, 6)}},
		{"annually", "@annually", []*schedulepb.Range{singleRange(0)}, []*schedulepb.Range{singleRange(0)}, []*schedulepb.Range{singleRange(1)}, []*schedulepb.Range{singleRange(1)}, []*schedulepb.Range{fullRange(0, 6)}},
		{"monthly", "@monthly", []*schedulepb.Range{singleRange(0)}, []*schedulepb.Range{singleRange(0)}, []*schedulepb.Range{singleRange(1)}, []*schedulepb.Range{fullRange(1, 12)}, []*schedulepb.Range{fullRange(0, 6)}},
		{"weekly", "@weekly", []*schedulepb.Range{singleRange(0)}, []*schedulepb.Range{singleRange(0)}, []*schedulepb.Range{fullRange(1, 31)}, []*schedulepb.Range{fullRange(1, 12)}, []*schedulepb.Range{singleRange(0)}},
		{"daily", "@daily", []*schedulepb.Range{singleRange(0)}, []*schedulepb.Range{singleRange(0)}, []*schedulepb.Range{fullRange(1, 31)}, []*schedulepb.Range{fullRange(1, 12)}, []*schedulepb.Range{fullRange(0, 6)}},
		{"midnight", "@midnight", []*schedulepb.Range{singleRange(0)}, []*schedulepb.Range{singleRange(0)}, []*schedulepb.Range{fullRange(1, 31)}, []*schedulepb.Range{fullRange(1, 12)}, []*schedulepb.Range{fullRange(0, 6)}},
		{"hourly", "@hourly", []*schedulepb.Range{singleRange(0)}, []*schedulepb.Range{fullRange(0, 23)}, []*schedulepb.Range{fullRange(1, 31)}, []*schedulepb.Range{fullRange(1, 12)}, []*schedulepb.Range{fullRange(0, 6)}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			canonical := mustCanonical(t, &schedulepb.ScheduleSpec{CronString: []string{tt.cron}})
			if len(canonical.StructuredCalendar) != 1 {
				t.Fatalf("got %d structured calendars, want 1", len(canonical.StructuredCalendar))
			}
			cal := canonical.StructuredCalendar[0]
			requireRangeList(t, cal.Second, singleRange(0))
			requireRangeList(t, cal.Minute, tt.minute...)
			requireRangeList(t, cal.Hour, tt.hour...)
			requireRangeList(t, cal.DayOfMonth, tt.dayOfMonth...)
			requireRangeList(t, cal.Month, tt.month...)
			requireRangeList(t, cal.DayOfWeek, tt.dayOfWeek...)
			if len(cal.Year) != 0 {
				t.Fatalf("year = %v, want empty (all years)", cal.Year)
			}
		})
	}
}

func TestCanonicalEvery(t *testing.T) {
	tests := []struct {
		name            string
		cron            string
		intervalSecs    int64
		phaseSecs       int64
		wantPhase       bool
		wantTimeZone    string
		wantNoCalendars bool
	}{
		{name: "ninety minutes", cron: "@every 90m", intervalSecs: 5400, wantNoCalendars: true},
		{name: "day with phase", cron: "@every 1d/2h", intervalSecs: 86400, phaseSecs: 7200, wantPhase: true, wantNoCalendars: true},
		{name: "compound duration", cron: "@every 1h30m", intervalSecs: 5400, wantNoCalendars: true},
		{name: "compound phase", cron: "@every 28d/3d5h23m", intervalSecs: 28 * 86400, phaseSecs: 3*86400 + 5*3600 + 23*60, wantPhase: true, wantNoCalendars: true},
		{name: "time zone prefix", cron: "CRON_TZ=UTC @every 2h", intervalSecs: 7200, wantTimeZone: "UTC", wantNoCalendars: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			canonical := mustCanonical(t, &schedulepb.ScheduleSpec{CronString: []string{tt.cron}})
			if len(canonical.Interval) != 1 {
				t.Fatalf("got %d intervals, want 1", len(canonical.Interval))
			}
			interval := canonical.Interval[0]
			if interval.Interval.GetSeconds() != tt.intervalSecs {
				t.Fatalf("interval seconds = %d, want %d", interval.Interval.GetSeconds(), tt.intervalSecs)
			}
			if tt.wantPhase {
				if interval.Phase.GetSeconds() != tt.phaseSecs {
					t.Fatalf("phase seconds = %d, want %d", interval.Phase.GetSeconds(), tt.phaseSecs)
				}
			} else if interval.Phase != nil {
				t.Fatalf("phase = %v, want nil", interval.Phase)
			}
			if tt.wantNoCalendars && len(canonical.StructuredCalendar) != 0 {
				t.Fatalf("@every produced calendars: %v", canonical.StructuredCalendar)
			}
			if canonical.TimezoneName != tt.wantTimeZone {
				t.Fatalf("timezone_name = %q, want %q", canonical.TimezoneName, tt.wantTimeZone)
			}
		})
	}
}

func TestCanonicalCalendarSpecDefaultsAndExclude(t *testing.T) {
	input := &schedulepb.ScheduleSpec{
		Calendar: []*schedulepb.CalendarSpec{{Hour: "12", Comment: "calendar comment"}},
		ExcludeCalendar: []*schedulepb.CalendarSpec{{ //nolint:staticcheck // the deprecated field is still accepted
			Minute: "30", DayOfWeek: "sat", Comment: "exclude comment",
		}},
	}
	canonical := mustCanonical(t, input)
	if len(canonical.Calendar) != 0 || len(canonical.ExcludeCalendar) != 0 { //nolint:staticcheck // the deprecated field is still accepted
		t.Fatalf("calendar fields were not cleared: %v", canonical)
	}
	if len(canonical.StructuredCalendar) != 1 || len(canonical.ExcludeStructuredCalendar) != 1 {
		t.Fatalf("got %d calendars and %d exclusions, want 1 each", len(canonical.StructuredCalendar), len(canonical.ExcludeStructuredCalendar))
	}
	cal := canonical.StructuredCalendar[0]
	requireRangeList(t, cal.Second, singleRange(0))
	requireRangeList(t, cal.Minute, singleRange(0))
	requireRangeList(t, cal.Hour, singleRange(12))
	requireRangeList(t, cal.DayOfMonth, fullRange(1, 31))
	requireRangeList(t, cal.Month, fullRange(1, 12))
	requireRangeList(t, cal.DayOfWeek, fullRange(0, 6))
	if len(cal.Year) != 0 {
		t.Fatalf("year = %v, want empty", cal.Year)
	}
	if cal.Comment != "calendar comment" {
		t.Fatalf("comment = %q", cal.Comment)
	}

	excluded := canonical.ExcludeStructuredCalendar[0]
	requireRangeList(t, excluded.Minute, singleRange(30))
	requireRangeList(t, excluded.DayOfWeek, singleRange(6))
	if excluded.Comment != "exclude comment" {
		t.Fatalf("exclude comment = %q", excluded.Comment)
	}
}

func TestCanonicalCronTimezoneAndComment(t *testing.T) {
	tests := []struct {
		name     string
		spec     *schedulepb.ScheduleSpec
		wantZone string
	}{
		{
			name: "CRON_TZ",
			spec: &schedulepb.ScheduleSpec{CronString: []string{"CRON_TZ=America/Los_Angeles 0 9 * * mon-fri # weekday mornings"}},
		},
		{
			name: "TZ",
			spec: &schedulepb.ScheduleSpec{CronString: []string{"TZ=America/Los_Angeles 0 9 * * mon-fri # weekday mornings"}},
		},
		{
			name: "same as timezone_name",
			spec: &schedulepb.ScheduleSpec{
				TimezoneName: "America/Los_Angeles",
				CronString:   []string{"CRON_TZ=America/Los_Angeles 0 9 * * mon-fri # weekday mornings"},
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			canonical := mustCanonical(t, tt.spec)
			if canonical.TimezoneName != "America/Los_Angeles" {
				t.Fatalf("timezone_name = %q", canonical.TimezoneName)
			}
			if len(canonical.StructuredCalendar) != 1 {
				t.Fatalf("got %d calendars, want 1", len(canonical.StructuredCalendar))
			}
			cal := canonical.StructuredCalendar[0]
			if cal.Comment != "weekday mornings" {
				t.Fatalf("comment = %q", cal.Comment)
			}
			requireRangeList(t, cal.DayOfWeek, fullRange(1, 5))
		})
	}
}

func TestCanonicalCronTimezonesMayBePartiallySpecified(t *testing.T) {
	canonical := mustCanonical(t, &schedulepb.ScheduleSpec{CronString: []string{
		"0 0 * * *",
		"CRON_TZ=UTC 0 0 * * *",
		"TZ=UTC 0 0 * * *",
	}})
	if canonical.TimezoneName != "UTC" {
		t.Fatalf("timezone_name = %q, want UTC", canonical.TimezoneName)
	}
	if len(canonical.StructuredCalendar) != 3 {
		t.Fatalf("got %d calendars, want 3", len(canonical.StructuredCalendar))
	}
}

func TestCanonicalKeepsOtherFields(t *testing.T) {
	start := timestamppb.New(time.Date(2026, 2, 3, 4, 5, 6, 0, time.UTC))
	end := timestamppb.New(time.Date(2027, 2, 3, 4, 5, 6, 0, time.UTC))
	existing := &schedulepb.StructuredCalendarSpec{
		Second:     []*schedulepb.Range{singleRange(1)},
		Minute:     []*schedulepb.Range{singleRange(2)},
		Hour:       []*schedulepb.Range{singleRange(3)},
		DayOfMonth: []*schedulepb.Range{fullRange(1, 31)},
		Month:      []*schedulepb.Range{fullRange(1, 12)},
		DayOfWeek:  []*schedulepb.Range{fullRange(0, 6)},
	}
	input := &schedulepb.ScheduleSpec{
		StructuredCalendar: []*schedulepb.StructuredCalendarSpec{existing},
		CronString:         []string{"0 0 * * *"},
		Interval:           []*schedulepb.IntervalSpec{{Interval: durationpb.New(time.Hour)}},
		StartTime:          start,
		EndTime:            end,
		Jitter:             durationpb.New(time.Minute),
		TimezoneName:       "UTC",
	}
	before := proto.Clone(input).(*schedulepb.ScheduleSpec)
	canonical := mustCanonical(t, input)
	if len(canonical.StructuredCalendar) != 2 {
		t.Fatalf("got %d structured calendars, want existing plus compiled cron", len(canonical.StructuredCalendar))
	}
	if !proto.Equal(canonical.StructuredCalendar[0], existing) {
		t.Fatalf("existing structured calendar was not preserved first")
	}
	if len(canonical.Interval) != 1 || canonical.Interval[0].Interval.GetSeconds() != 3600 {
		t.Fatalf("existing interval was not preserved: %v", canonical.Interval)
	}
	if !proto.Equal(canonical.StartTime, start) || !proto.Equal(canonical.EndTime, end) {
		t.Fatalf("start/end were not preserved")
	}
	if canonical.Jitter.AsDuration() != time.Minute || canonical.TimezoneName != "UTC" {
		t.Fatalf("jitter/timezone were not preserved")
	}
	if !proto.Equal(input, before) {
		t.Fatalf("Canonical modified its input")
	}
}

func TestCanonicalErrors(t *testing.T) {
	tests := []struct {
		name string
		spec *schedulepb.ScheduleSpec
		want string
	}{
		{name: "four cron fields", spec: &schedulepb.ScheduleSpec{CronString: []string{"* * * *"}}, want: "does not have 5 to 7 fields"},
		{name: "eight cron fields", spec: &schedulepb.ScheduleSpec{CronString: []string{"* * * * * * * *"}}, want: "does not have 5 to 7 fields"},
		{name: "bad month name", spec: &schedulepb.ScheduleSpec{CronString: []string{"0 0 * foo *"}}, want: "month"},
		{name: "minute sixty", spec: &schedulepb.ScheduleSpec{CronString: []string{"60 * * * *"}}, want: "minute"},
		{name: "month zero", spec: &schedulepb.ScheduleSpec{CronString: []string{"0 0 * 0 *"}}, want: "month"},
		{name: "day of week eight", spec: &schedulepb.ScheduleSpec{CronString: []string{"0 0 * * 8"}}, want: "day_of_week"},
		{name: "negative step", spec: &schedulepb.ScheduleSpec{CronString: []string{"*/-1 * * * *"}}, want: "step"},
		{name: "zero interval", spec: &schedulepb.ScheduleSpec{Interval: []*schedulepb.IntervalSpec{{Interval: durationpb.New(0)}}}, want: "interval"},
		{name: "subsecond interval", spec: &schedulepb.ScheduleSpec{Interval: []*schedulepb.IntervalSpec{{Interval: durationpb.New(500 * time.Millisecond)}}}, want: "shorter than one second"},
		{name: "zero interval from cron", spec: &schedulepb.ScheduleSpec{CronString: []string{"@every 0s"}}, want: "interval"},
		{name: "conflicting cron zones", spec: &schedulepb.ScheduleSpec{CronString: []string{"CRON_TZ=UTC 0 0 * * *", "TZ=America/Los_Angeles 0 0 * * *"}}, want: "conflicting time zones"},
		{name: "conflicting spec zone", spec: &schedulepb.ScheduleSpec{TimezoneName: "UTC", CronString: []string{"CRON_TZ=America/Los_Angeles 0 0 * * *"}}, want: "conflicts"},
		{name: "empty every", spec: &schedulepb.ScheduleSpec{CronString: []string{"@every"}}, want: "@every"},
		{name: "negative phase", spec: &schedulepb.ScheduleSpec{Interval: []*schedulepb.IntervalSpec{{Interval: durationpb.New(time.Hour), Phase: durationpb.New(-time.Second)}}}, want: "phase"},
		{name: "structured range out of bounds", spec: &schedulepb.ScheduleSpec{StructuredCalendar: []*schedulepb.StructuredCalendarSpec{{Minute: []*schedulepb.Range{rng(60, 60, 0)}}}}, want: "outside"},
		{name: "structured negative step", spec: &schedulepb.ScheduleSpec{StructuredCalendar: []*schedulepb.StructuredCalendarSpec{{Minute: []*schedulepb.Range{rng(0, 59, -1)}}}}, want: "negative step"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := Canonical(tt.spec)
			if err == nil {
				t.Fatalf("Canonical() succeeded, want error containing %q", tt.want)
			}
			if !strings.HasPrefix(err.Error(), "invalid schedule spec: ") {
				t.Fatalf("error %q does not have required prefix", err)
			}
			if !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("error %q does not contain %q", err, tt.want)
			}
			if strings.Contains(err.Error(), "\n") {
				t.Fatalf("error %q contains a newline", err)
			}
			if strings.Count(err.Error(), "invalid schedule spec: ") != 1 {
				t.Fatalf("error %q has a duplicated prefix", err)
			}
		})
	}
}

func TestCanonicalCronFieldCountErrorExample(t *testing.T) {
	_, err := Canonical(&schedulepb.ScheduleSpec{CronString: []string{"* *"}})
	if err == nil {
		t.Fatal("Canonical() succeeded, want error")
	}
	want := `invalid schedule spec: cron string "* *" does not have 5 to 7 fields`
	if err.Error() != want {
		t.Fatalf("error = %q, want %q", err, want)
	}
}

func TestCompileUnknownTimezone(t *testing.T) {
	_, err := Compile(&schedulepb.ScheduleSpec{TimezoneName: "not-a-real-zone"})
	if err == nil {
		t.Fatal("Compile() succeeded, want error")
	}
	if !strings.HasPrefix(err.Error(), "invalid schedule spec: ") || !strings.Contains(err.Error(), "not-a-real-zone") {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestCompileInvalidTimezoneData(t *testing.T) {
	_, err := Compile(&schedulepb.ScheduleSpec{TimezoneData: []byte("not tzif")})
	if err == nil {
		t.Fatal("Compile() succeeded, want error")
	}
	if !strings.Contains(err.Error(), "timezone_data") {
		t.Fatalf("unexpected error: %v", err)
	}
}
