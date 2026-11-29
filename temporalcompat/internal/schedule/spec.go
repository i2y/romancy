// Package schedule compiles and evaluates Temporal schedule specs.
package schedule

import (
	"fmt"
	"math"
	"time"

	schedulepb "go.temporal.io/api/schedule/v1"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/durationpb"
)

const maxCalendarYear = 2100

// Spec is a compiled ScheduleSpec.
type Spec struct {
	canonical *schedulepb.ScheduleSpec
	tz        *time.Location

	calendars []*compiledCalendar
	excludes  []*compiledCalendar
	intervals []compiledInterval

	hasStart bool
	start    time.Time
	hasEnd   bool
	end      time.Time
	jitter   time.Duration

	// emptyByExclusion is a proved (not merely guessed) total overlap of all
	// positive sources by exclusions. It is computed once because the compiled
	// spec is immutable.
	emptyByExclusion bool
}

func invalidSpecf(format string, args ...any) error {
	return fmt.Errorf("invalid schedule spec: %s", fmt.Sprintf(format, args...))
}

// Canonical returns the canonical form of spec. The input is not modified.
func Canonical(spec *schedulepb.ScheduleSpec) (*schedulepb.ScheduleSpec, error) {
	if spec == nil {
		return nil, invalidSpecf("missing schedule spec")
	}

	out, ok := proto.Clone(spec).(*schedulepb.ScheduleSpec)
	if !ok || out == nil {
		return nil, invalidSpecf("missing schedule spec")
	}

	for _, cal := range out.GetCalendar() {
		structured, err := parseCalendarToStructured(cal)
		if err != nil {
			return nil, err
		}
		out.StructuredCalendar = append(out.StructuredCalendar, structured)
	}
	out.Calendar = nil

	for _, cal := range out.GetExcludeCalendar() { //nolint:staticcheck // the deprecated field is still accepted
		structured, err := parseCalendarToStructured(cal)
		if err != nil {
			return nil, err
		}
		out.ExcludeStructuredCalendar = append(out.ExcludeStructuredCalendar, structured)
	}
	out.ExcludeCalendar = nil //nolint:staticcheck // cleared once compiled

	cronTZ := ""
	for _, cron := range out.GetCronString() {
		structured, interval, tz, err := parseCronString(cron)
		if err != nil {
			return nil, err
		}
		if tz != "" {
			if cronTZ != "" && cronTZ != tz {
				return nil, invalidSpecf("cron strings name conflicting time zones %q and %q", cronTZ, tz)
			}
			cronTZ = tz
		}
		if structured != nil {
			out.StructuredCalendar = append(out.StructuredCalendar, structured)
		}
		if interval != nil {
			out.Interval = append(out.Interval, interval)
		}
	}
	out.CronString = nil

	if cronTZ != "" {
		if out.TimezoneName != "" && out.TimezoneName != cronTZ {
			return nil, invalidSpecf("cron time zone %q conflicts with timezone_name %q", cronTZ, out.TimezoneName)
		}
		out.TimezoneName = cronTZ
	}

	for i, structured := range out.GetStructuredCalendar() {
		if err := validateStructuredCalendar(structured); err != nil {
			return nil, invalidSpecf("structured_calendar[%d]: %v", i, err)
		}
	}
	for i, structured := range out.GetExcludeStructuredCalendar() {
		if err := validateStructuredCalendar(structured); err != nil {
			return nil, invalidSpecf("exclude_structured_calendar[%d]: %v", i, err)
		}
	}
	for i, interval := range out.GetInterval() {
		if err := validateInterval(interval); err != nil {
			return nil, invalidSpecf("interval[%d]: %v", i, err)
		}
	}
	if out.Jitter != nil {
		if err := validateNonnegativeDuration(out.Jitter, "jitter"); err != nil {
			return nil, invalidSpecf("%v", err)
		}
	}

	return out, nil
}

func validateStructuredCalendar(scs *schedulepb.StructuredCalendarSpec) error {
	if scs == nil {
		return fmt.Errorf("calendar is nil")
	}
	check := func(ranges []*schedulepb.Range, field string, minVal, maxVal int32) error {
		for i, r := range ranges {
			if r == nil {
				return fmt.Errorf("%s range[%d] is nil", field, i)
			}
			if r.Start < minVal || r.Start > maxVal {
				return fmt.Errorf("%s range[%d] start %d is outside [%d,%d]", field, i, r.Start, minVal, maxVal)
			}
			// End is optional in the protobuf encoding. Zero means "unset", and
			// therefore also represents a single value at Start. Otherwise both
			// endpoints are checked before end < start is normalized to start.
			if r.End != 0 && (r.End < minVal || r.End > maxVal) {
				return fmt.Errorf("%s range[%d] end %d is outside [%d,%d]", field, i, r.End, minVal, maxVal)
			}
			if r.Step < 0 {
				return fmt.Errorf("%s range[%d] has negative step %d", field, i, r.Step)
			}
		}
		return nil
	}

	checks := []struct {
		ranges   []*schedulepb.Range
		field    string
		min, max int32
	}{
		{scs.Second, "second", 0, 59},
		{scs.Minute, "minute", 0, 59},
		{scs.Hour, "hour", 0, 23},
		{scs.DayOfMonth, "day_of_month", 1, 31},
		{scs.Month, "month", 1, 12},
		{scs.Year, "year", 0, math.MaxInt32},
		{scs.DayOfWeek, "day_of_week", 0, 6},
	}
	for _, c := range checks {
		if err := check(c.ranges, c.field, c.min, c.max); err != nil {
			return err
		}
	}
	return nil
}

func validateInterval(interval *schedulepb.IntervalSpec) error {
	if interval == nil {
		return fmt.Errorf("interval is nil")
	}
	if interval.Interval == nil {
		return fmt.Errorf("interval duration is missing")
	}
	if err := validateNonnegativeDuration(interval.Interval, "interval"); err != nil {
		return err
	}
	if durationSeconds(interval.Interval) < 1 {
		return fmt.Errorf("interval is shorter than one second")
	}
	if interval.Phase != nil {
		if err := validateNonnegativeDuration(interval.Phase, "interval phase"); err != nil {
			return err
		}
	}
	return nil
}

func validateNonnegativeDuration(d *durationpb.Duration, field string) error {
	if err := d.CheckValid(); err != nil {
		return fmt.Errorf("%s is invalid: %v", field, err)
	}
	if d.GetSeconds() < 0 || d.GetNanos() < 0 {
		return fmt.Errorf("%s is negative", field)
	}
	return nil
}

// durationSeconds returns d truncated to whole seconds. Callers validate that
// d is non-negative before using it.
func durationSeconds(d *durationpb.Duration) int64 {
	if d == nil {
		return 0
	}
	return d.GetSeconds()
}

func durationAsTimeDuration(d *durationpb.Duration) time.Duration {
	if d == nil {
		return 0
	}
	seconds := d.GetSeconds()
	nanos := int64(d.GetNanos())
	if seconds > (math.MaxInt64-nanos)/int64(time.Second) {
		return time.Duration(math.MaxInt64)
	}
	return time.Duration(seconds)*time.Second + time.Duration(nanos)
}

// Compile canonicalizes spec and compiles it for evaluation.
func Compile(spec *schedulepb.ScheduleSpec) (*Spec, error) {
	canonical, err := Canonical(spec)
	if err != nil {
		return nil, err
	}

	tz, err := loadTimezone(canonical)
	if err != nil {
		return nil, err
	}

	compiled := &Spec{
		canonical: canonical,
		tz:        tz,
		jitter:    durationAsTimeDuration(canonical.Jitter),
	}
	for _, sc := range canonical.GetStructuredCalendar() {
		compiled.calendars = append(compiled.calendars, newCompiledCalendar(sc, tz))
	}
	for _, sc := range canonical.GetExcludeStructuredCalendar() {
		compiled.excludes = append(compiled.excludes, newCompiledCalendar(sc, tz))
	}
	for _, interval := range canonical.GetInterval() {
		iv := durationSeconds(interval.Interval)
		phase := durationSeconds(interval.Phase)
		compiled.intervals = append(compiled.intervals, compiledInterval{
			interval: iv,
			phase:    phase % iv,
		})
	}
	if canonical.StartTime != nil {
		compiled.hasStart = true
		compiled.start = canonical.StartTime.AsTime()
	}
	if canonical.EndTime != nil {
		compiled.hasEnd = true
		compiled.end = canonical.EndTime.AsTime()
	}
	compiled.emptyByExclusion = compiled.hasTotalExclusion()
	return compiled, nil
}

func loadTimezone(spec *schedulepb.ScheduleSpec) (*time.Location, error) {
	if spec.TimezoneData != nil {
		loc, err := time.LoadLocationFromTZData(spec.TimezoneName, spec.TimezoneData)
		if err != nil {
			return nil, invalidSpecf("timezone_data is not a valid TZif file: %v", err)
		}
		return loc, nil
	}
	if spec.TimezoneName == "" {
		return time.UTC, nil
	}
	loc, err := time.LoadLocation(spec.TimezoneName)
	if err != nil {
		return nil, invalidSpecf("cannot load time zone %q: %v", spec.TimezoneName, err)
	}
	return loc, nil
}

// CleanSpec fills in the range fields that the canonical spec leaves at
// their defaults, as a Temporal server does to the spec of a schedule it
// describes or lists (scheduler.CleanSpec): a range ends no earlier than it
// starts, and steps by at least 1.
func CleanSpec(spec *schedulepb.ScheduleSpec) {
	for _, cals := range [][]*schedulepb.StructuredCalendarSpec{spec.GetStructuredCalendar(), spec.GetExcludeStructuredCalendar()} {
		for _, c := range cals {
			for _, ranges := range [][]*schedulepb.Range{c.Second, c.Minute, c.Hour, c.DayOfMonth, c.Month, c.Year, c.DayOfWeek} {
				for _, r := range ranges {
					r.End = max(r.End, r.Start)
					if r.Step == 0 {
						r.Step = 1
					}
				}
			}
		}
	}
}

// Canonical returns the canonical spec the Spec was compiled from.
func (s *Spec) Canonical() *schedulepb.ScheduleSpec {
	if s == nil || s.canonical == nil {
		return nil
	}
	out, ok := proto.Clone(s.canonical).(*schedulepb.ScheduleSpec)
	if !ok {
		return nil
	}
	return out
}
