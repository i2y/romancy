package schedule

import (
	"time"

	schedulepb "go.temporal.io/api/schedule/v1"
)

type compiledRange struct {
	start int64
	end   int64
	step  int64
}

type compiledCalendar struct {
	tz *time.Location

	// Bitsets are indexed by the value they match. Months and days of the
	// month start at bit one, like their calendar values.
	second     uint64
	minute     uint64
	hour       uint64
	dayOfMonth uint64
	month      uint64
	dayOfWeek  uint64

	// An empty year list means all years. Other years are represented as
	// ranges rather than expanded, since year ranges can be large.
	years []compiledRange

	possible bool
}

func newCompiledCalendar(cal *schedulepb.StructuredCalendarSpec, tz *time.Location) *compiledCalendar {
	cc := &compiledCalendar{
		tz:         tz,
		second:     rangesToBits(cal.GetSecond()),
		minute:     rangesToBits(cal.GetMinute()),
		hour:       rangesToBits(cal.GetHour()),
		dayOfMonth: rangesToBits(cal.GetDayOfMonth()),
		month:      rangesToBits(cal.GetMonth()),
		dayOfWeek:  rangesToBits(cal.GetDayOfWeek()),
		years:      normalizeYearRanges(cal.GetYear()),
	}
	cc.possible = cc.second != 0 && cc.minute != 0 && cc.hour != 0 &&
		cc.dayOfMonth != 0 && cc.month != 0 && cc.dayOfWeek != 0
	return cc
}

func normalizeRange(r *schedulepb.Range) compiledRange {
	start := int64(r.GetStart())
	end := int64(r.GetEnd())
	step := int64(r.GetStep())
	if end < start {
		end = start
	}
	if step == 0 {
		step = 1
	}
	return compiledRange{start: start, end: end, step: step}
}

func normalizeYearRanges(ranges []*schedulepb.Range) []compiledRange {
	out := make([]compiledRange, 0, len(ranges))
	for _, r := range ranges {
		if r == nil {
			continue
		}
		out = append(out, normalizeRange(r))
	}
	return out
}

func rangesToBits(ranges []*schedulepb.Range) uint64 {
	var bits uint64
	for _, r := range ranges {
		if r == nil {
			continue
		}
		nr := normalizeRange(r)
		for value := nr.start; value <= nr.end; value += nr.step {
			bits |= uint64(1) << uint(value)
			if nr.step > nr.end-value {
				break
			}
		}
	}
	return bits
}

func bitMatches(bits uint64, value int) bool {
	return bits&(uint64(1)<<uint(value)) != 0
}

func (cc *compiledCalendar) yearMatches(year int) bool {
	if len(cc.years) == 0 {
		return true
	}
	y := int64(year)
	for _, r := range cc.years {
		if y < r.start || y > r.end {
			continue
		}
		if (y-r.start)%r.step == 0 {
			return true
		}
	}
	return false
}

// nextYearAtOrAfter returns the smallest matching year no smaller than y.
// Years after maxCalendarYear are not considered.
func (cc *compiledCalendar) nextYearAtOrAfter(year int) (int, bool) {
	if year > maxCalendarYear {
		return 0, false
	}
	if len(cc.years) == 0 {
		return year, true
	}

	y := int64(year)
	best := int64(maxCalendarYear + 1)
	for _, r := range cc.years {
		first := r.start
		if first < y {
			remainder := (y - r.start) % r.step
			first = y
			if remainder != 0 {
				first += r.step - remainder
			}
		}
		if first <= r.end && first <= int64(maxCalendarYear) && first < best {
			best = first
		}
	}
	if best > int64(maxCalendarYear) {
		return 0, false
	}
	return int(best), true
}

func (cc *compiledCalendar) matches(ts time.Time) bool {
	if !cc.possible {
		return false
	}
	local := ts.In(cc.tz)
	year, month, day := local.Date()
	hour, minute, second := local.Clock()
	return cc.yearMatches(year) &&
		bitMatches(cc.month, int(month)) &&
		bitMatches(cc.dayOfMonth, day) &&
		bitMatches(cc.dayOfWeek, int(local.Weekday())) &&
		bitMatches(cc.hour, hour) &&
		bitMatches(cc.minute, minute) &&
		bitMatches(cc.second, second)
}

func (cc *compiledCalendar) sameCivilTime(ts time.Time, year int, month time.Month, day, hour, minute, second int) bool {
	local := ts.In(cc.tz)
	y, m, d := local.Date()
	h, mi, s := local.Clock()
	return y == year && m == month && d == day && h == hour && mi == minute && s == second && local.Nanosecond() == 0
}

// firstInstant is the earliest instant whose clock in tz reads the civil
// time. For a time that a backward transition repeats, time.Date returns
// either instant: the later one in zones east of UTC (Europe/Berlin), the
// earlier one west of it (America/Los_Angeles).
func firstInstant(year int, month time.Month, day, hour, minute, second int, tz *time.Location) time.Time {
	t := time.Date(year, month, day, hour, minute, second, 0, tz)
	_, now := t.Zone()
	_, before := t.Add(-24 * time.Hour).Zone()
	if before > now {
		earlier := t.Add(-time.Duration(before-now) * time.Second).In(tz)
		y, m, d := earlier.Date()
		h, mi, s := earlier.Clock()
		if y == year && m == month && d == day && h == hour && mi == minute && s == second {
			return earlier
		}
	}
	return t
}

// repeatedOffset returns the duration by which ts is in a repeated copy of
// its wall-clock time, or zero for the first/only copy.
func (cc *compiledCalendar) repeatedOffset(ts time.Time) time.Duration {
	local := ts.In(cc.tz)
	year, month, day := local.Date()
	hour, minute, second := local.Clock()
	base := firstInstant(year, month, day, hour, minute, second, cc.tz).Add(time.Duration(local.Nanosecond()))
	if base.Before(local) {
		offset := local.Sub(base)
		if offset > 0 && offset <= 6*time.Hour {
			return offset
		}
	}
	return 0
}

// next returns the first instant matching cc strictly after after. It walks
// civil time outside-in (year, month, day, hour, minute, second), so sparse
// calendars do not require second-by-second iteration.
func (cc *compiledCalendar) next(after time.Time) (time.Time, bool) {
	if !cc.possible {
		return time.Time{}, false
	}

	local := after.In(cc.tz)
	year, month, day := local.Date()
	hour, minute, second := local.Clock()
	repeated := cc.repeatedOffset(local)

	// Candidate times have whole-second resolution. Incrementing the truncated
	// local second implements strict ordering even when after has nanoseconds.
	second++

	// The loop normally needs only a few dozen iterations. This generous bound
	// prevents malformed/pathological TZif data from causing an infinite loop.
	for iterations := 0; iterations < 5_000_000; iterations++ {
		// Normalize carries, including the wall-clock hour repetition caused by
		// a backward DST transition. firstInstant returns the first copy of an
		// ambiguous hour; repeated is the extra elapsed time in that hour.
		if second >= 60 {
			minute, second = minute+1, 0
		}
		if minute >= 60 {
			previousHour := firstInstant(year, month, day, hour, 0, 0, cc.tz)
			nextHour := firstInstant(year, month, day, hour+1, 0, 0, cc.tz)
			hour, minute = hour+1, 0
			if repeated == 0 {
				if extra := nextHour.Sub(previousHour) - time.Hour; extra > 0 {
					hour--
					repeated = extra
				}
			} else {
				repeated = 0
			}
		}
		if hour >= 24 {
			day, hour = day+1, 0
			repeated = 0
		}
		if month > time.December {
			year, month = year+1, time.January
		}
		if day > daysInMonth(month, year) {
			month, day = month+1, 1
		}
		if month > time.December {
			year, month = year+1, time.January
		}
		if year > maxCalendarYear {
			return time.Time{}, false
		}

		// Check fields outside-in. Moving to a larger field resets all smaller
		// fields, which is what keeps sparse calendars fast.
		if !cc.yearMatches(year) {
			nextYear, ok := cc.nextYearAtOrAfter(year)
			if !ok {
				return time.Time{}, false
			}
			year, month, day, hour, minute, second = nextYear, time.January, 1, 0, 0, 0
			repeated = 0
			continue
		}
		if !bitMatches(cc.month, int(month)) {
			month, day, hour, minute, second = month+1, 1, 0, 0, 0
			repeated = 0
			continue
		}
		weekday := int(time.Date(year, month, day, 0, 0, 0, 0, time.UTC).Weekday())
		if !bitMatches(cc.dayOfMonth, day) || !bitMatches(cc.dayOfWeek, weekday) {
			day, hour, minute, second = day+1, 0, 0, 0
			repeated = 0
			continue
		}
		if !bitMatches(cc.hour, hour) {
			hour, minute, second = hour+1, 0, 0
			repeated = 0
			continue
		}
		if !bitMatches(cc.minute, minute) {
			minute, second = minute+1, 0
			continue
		}
		if !bitMatches(cc.second, second) {
			second++
			continue
		}

		base := firstInstant(year, month, day, hour, minute, second, cc.tz)
		if !cc.sameCivilTime(base, year, month, day, hour, minute, second) {
			// The civil time does not exist (for example, it was skipped by a
			// spring-forward transition). Try the following civil second.
			second++
			continue
		}
		candidate := base.Add(repeated)
		if !cc.sameCivilTime(candidate, year, month, day, hour, minute, second) || !candidate.After(after) {
			second++
			continue
		}
		return candidate, true
	}
	return time.Time{}, false
}

func daysInMonth(month time.Month, year int) int {
	switch month {
	case time.April, time.June, time.September, time.November:
		return 30
	case time.February:
		if isLeapYear(year) {
			return 29
		}
		return 28
	case time.January, time.March, time.May, time.July, time.August, time.October, time.December:
		return 31
	default:
		return 31
	}
}

func isLeapYear(year int) bool {
	return year%4 == 0 && (year%100 != 0 || year%400 == 0)
}

func fullBitMask(low, high int) uint64 {
	return ((uint64(1) << uint(high-low+1)) - 1) << uint(low)
}

// matchesEveryInstant reports whether cc is the unrestricted calendar. It is
// used only as a fast path for total exclusions.
func (cc *compiledCalendar) matchesEveryInstant() bool {
	return len(cc.years) == 0 &&
		cc.second == fullBitMask(0, 59) &&
		cc.minute == fullBitMask(0, 59) &&
		cc.hour == fullBitMask(0, 23) &&
		cc.dayOfMonth == fullBitMask(1, 31) &&
		cc.month == fullBitMask(1, 12) &&
		cc.dayOfWeek == fullBitMask(0, 6)
}

func bitsetCovers(exclude, positive uint64) bool {
	return positive&^exclude == 0
}

func progressionCovers(exclude, positive compiledRange) bool {
	// This is a conservative exact test for one arithmetic progression to be
	// contained in another. It is sound whenever it returns true; false can
	// mean either not covered or covered only by a union of progressions.
	if positive.start < exclude.start || positive.end > exclude.end {
		return false
	}
	if (positive.start-exclude.start)%exclude.step != 0 {
		return false
	}
	return positive.step%exclude.step == 0
}

func yearRangesCover(exclude, positive []compiledRange) bool {
	if len(exclude) == 0 {
		return true // empty year list: all years
	}
	if len(positive) == 0 {
		// Remaining conservative: do not try to prove that a union of finite
		// progressions covers every representable year.
		return false
	}
	for _, positiveRange := range positive {
		covered := false
		for _, excludeRange := range exclude {
			if progressionCovers(excludeRange, positiveRange) {
				covered = true
				break
			}
		}
		if !covered {
			return false
		}
	}
	return true
}

// calendarCovers reports whether every instant matched by positive is also
// matched by exclude. It is intentionally conservative in the presence of
// unions of year ranges, but exact for the bitset-valued calendar fields.
func calendarCovers(exclude, positive *compiledCalendar) bool {
	if !positive.possible {
		return true
	}
	if !exclude.possible {
		return false
	}
	return bitsetCovers(exclude.second, positive.second) &&
		bitsetCovers(exclude.minute, positive.minute) &&
		bitsetCovers(exclude.hour, positive.hour) &&
		bitsetCovers(exclude.dayOfMonth, positive.dayOfMonth) &&
		bitsetCovers(exclude.month, positive.month) &&
		bitsetCovers(exclude.dayOfWeek, positive.dayOfWeek) &&
		yearRangesCover(exclude.years, positive.years)
}
