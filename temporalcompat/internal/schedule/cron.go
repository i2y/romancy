package schedule

import (
	"fmt"
	"math"
	"strconv"
	"strings"
	"unicode"

	schedulepb "go.temporal.io/api/schedule/v1"
	"google.golang.org/protobuf/types/known/durationpb"
)

type parseMode int

const (
	parseModeInt parseMode = iota
	parseModeYear
	parseModeMonth
	parseModeDayOfWeek
)

func monthNameValue(text string) (int64, bool) {
	switch text {
	case "jan", "january":
		return 1, true
	case "feb", "february":
		return 2, true
	case "mar", "march":
		return 3, true
	case "apr", "april":
		return 4, true
	case "may":
		return 5, true
	case "jun", "june":
		return 6, true
	case "jul", "july":
		return 7, true
	case "aug", "august":
		return 8, true
	case "sep", "september":
		return 9, true
	case "oct", "october":
		return 10, true
	case "nov", "november":
		return 11, true
	case "dec", "december":
		return 12, true
	default:
		return 0, false
	}
}

func dayOfWeekNameValue(text string) (int64, bool) {
	switch text {
	case "sun", "sunday":
		return 0, true
	case "mon", "monday":
		return 1, true
	case "tue", "tuesday":
		return 2, true
	case "wed", "wednesday":
		return 3, true
	case "thu", "thursday":
		return 4, true
	case "fri", "friday":
		return 5, true
	case "sat", "saturday":
		return 6, true
	default:
		return 0, false
	}
}

func parseCalendarToStructured(cal *schedulepb.CalendarSpec) (*schedulepb.StructuredCalendarSpec, error) {
	if cal == nil {
		return nil, invalidSpecf("calendar is nil")
	}

	var firstErr error
	parse := func(expr, field, def string, minVal, maxVal int64, mode parseMode) []*schedulepb.Range {
		if firstErr != nil {
			return nil
		}
		ranges, err := makeRange(expr, field, def, minVal, maxVal, mode)
		if err != nil {
			firstErr = err
			return nil
		}
		return ranges
	}

	structured := &schedulepb.StructuredCalendarSpec{
		Second:     parse(cal.Second, "second", "0", 0, 59, parseModeInt),
		Minute:     parse(cal.Minute, "minute", "0", 0, 59, parseModeInt),
		Hour:       parse(cal.Hour, "hour", "0", 0, 23, parseModeInt),
		DayOfMonth: parse(cal.DayOfMonth, "day_of_month", "*", 1, 31, parseModeInt),
		Month:      parse(cal.Month, "month", "*", 1, 12, parseModeMonth),
		Year:       parse(cal.Year, "year", "*", 0, math.MaxInt32, parseModeYear),
		DayOfWeek:  parse(cal.DayOfWeek, "day_of_week", "*", 0, 7, parseModeDayOfWeek),
		Comment:    cal.Comment,
	}
	if firstErr != nil {
		return nil, firstErr
	}
	return structured, nil
}

// makeRange parses one CalendarSpec field. The returned ranges use the
// compact protobuf representation: end and step are zero when they would have
// their default meanings.
func makeRange(expr, field, def string, minVal, maxVal int64, mode parseMode) ([]*schedulepb.Range, error) {
	if expr == "" {
		expr = def
	}
	if expr == "*" && mode == parseModeYear {
		// An empty year list means every year.
		return nil, nil
	}

	parts := strings.Split(expr, ",")
	ranges := make([]*schedulepb.Range, 0, len(parts))
	for _, part := range parts {
		item := part
		if part == "" {
			return nil, invalidSpecf("%s field %q contains an empty item", field, expr)
		}

		step := int64(1)
		hasStep := false
		if strings.Count(part, "/") > 1 {
			return nil, invalidSpecf("%s item %q has too many slashes", field, part)
		}
		if strings.Count(part, "/") == 1 {
			pieces := strings.SplitN(part, "/", 2)
			part = pieces[0]
			stepText := pieces[1]
			if part == "" {
				return nil, invalidSpecf("%s item %q is missing a range before the slash", field, item)
			}
			if stepText == "" {
				return nil, invalidSpecf("%s item %q is missing a step", field, item)
			}
			parsedStep, err := strconv.ParseInt(stepText, 10, 32)
			if err != nil {
				return nil, invalidSpecf("%s step %q is not a decimal integer", field, stepText)
			}
			if parsedStep <= 0 {
				return nil, invalidSpecf("%s step %d is not positive", field, parsedStep)
			}
			step = parsedStep
			hasStep = true
		}

		start, end := minVal, maxVal
		if part != "*" {
			if strings.Count(part, "-") > 1 {
				return nil, invalidSpecf("%s item %q has too many dashes", field, part)
			}
			if strings.Count(part, "-") == 1 {
				endpoints := strings.SplitN(part, "-", 2)
				var err error
				start, err = parseCalendarValue(endpoints[0], minVal, maxVal, mode)
				if err != nil {
					return nil, invalidSpecf("%s range start %q is invalid", field, endpoints[0])
				}
				end, err = parseCalendarValue(endpoints[1], minVal, maxVal, mode)
				if err != nil {
					return nil, invalidSpecf("%s range end %q is invalid", field, endpoints[1])
				}
			} else {
				var err error
				start, err = parseCalendarValue(part, minVal, maxVal, mode)
				if err != nil {
					return nil, invalidSpecf("%s value %q is invalid or outside [%d,%d]", field, part, minVal, maxVal)
				}
				if hasStep {
					end = maxVal
				} else {
					end = start
				}
			}
		}

		if mode == parseModeDayOfWeek && end == 7 {
			// Seven is Sunday. A stepped range may or may not actually land on
			// seven; when it does, represent that Sunday as a separate zero-valued
			// range unless zero is already covered by the main range.
			sundayIncluded := (7-start)%step == 0
			zeroAlreadyIncluded := start == 0
			end = 6
			if sundayIncluded && !zeroAlreadyIncluded {
				ranges = append(ranges, &schedulepb.Range{Start: 0})
				if start == 7 {
					continue
				}
			}
		}

		if start >= end {
			// In the structured representation end < start is equivalent to
			// a single value. The compact protobuf encoding uses end = 0 for
			// both start = end and start > end.
			end = 0
		}
		if step == 1 {
			step = 0
		}
		ranges = append(ranges, &schedulepb.Range{
			Start: int32(start),
			End:   int32(end),
			Step:  int32(step),
		})
	}
	return ranges, nil
}

func parseCalendarValue(text string, minVal, maxVal int64, mode parseMode) (int64, error) {
	lower := strings.ToLower(text)
	switch mode {
	case parseModeMonth:
		if value, ok := monthNameValue(lower); ok {
			if value < minVal || value > maxVal {
				return 0, fmt.Errorf("outside range")
			}
			return value, nil
		}
	case parseModeDayOfWeek:
		if value, ok := dayOfWeekNameValue(lower); ok {
			if value < minVal || value > maxVal {
				return 0, fmt.Errorf("outside range")
			}
			return value, nil
		}
	}
	value, err := strconv.ParseInt(text, 10, 32)
	if err != nil {
		return 0, err
	}
	if value < minVal || value > maxVal {
		return 0, fmt.Errorf("outside range")
	}
	return value, nil
}

func parseCronString(cron string) (*schedulepb.StructuredCalendarSpec, *schedulepb.IntervalSpec, string, error) {
	original := cron
	cron = strings.TrimSpace(cron)
	tzName := ""

	if strings.HasPrefix(cron, "CRON_TZ=") || strings.HasPrefix(cron, "TZ=") {
		separator := strings.IndexFunc(cron, unicode.IsSpace)
		if separator < 0 {
			return nil, nil, "", invalidSpecf("cron string %q has a time zone but no fields", original)
		}
		prefix, rest := cron[:separator], cron[separator:]
		_, tzName, _ = strings.Cut(prefix, "=")
		if tzName == "" {
			return nil, nil, "", invalidSpecf("cron string %q has an empty time zone", original)
		}
		cron = strings.TrimSpace(rest)
	}

	comment := ""
	if before, after, found := strings.Cut(cron, "#"); found {
		cron = strings.TrimSpace(before)
		comment = strings.TrimSpace(after)
	}

	if isEveryCron(cron) {
		interval, err := parseCronEvery(cron, original)
		return nil, interval, tzName, err
	}

	cron = expandCronShorthand(cron)
	fields := strings.Fields(cron)
	if len(fields) < 5 || len(fields) > 7 {
		return nil, nil, "", invalidSpecf("cron string %q does not have 5 to 7 fields", original)
	}

	cal := &schedulepb.CalendarSpec{Comment: comment}
	switch len(fields) {
	case 5:
		cal.Minute, cal.Hour, cal.DayOfMonth, cal.Month, cal.DayOfWeek = fields[0], fields[1], fields[2], fields[3], fields[4]
	case 6:
		cal.Minute, cal.Hour, cal.DayOfMonth, cal.Month, cal.DayOfWeek, cal.Year = fields[0], fields[1], fields[2], fields[3], fields[4], fields[5]
	case 7:
		cal.Second, cal.Minute, cal.Hour, cal.DayOfMonth, cal.Month, cal.DayOfWeek, cal.Year = fields[0], fields[1], fields[2], fields[3], fields[4], fields[5], fields[6]
	}

	structured, err := parseCalendarToStructured(cal)
	if err != nil {
		return nil, nil, "", err
	}
	return structured, nil, tzName, nil
}

func isEveryCron(cron string) bool {
	if cron == "@every" {
		return true
	}
	return strings.HasPrefix(cron, "@every ") || strings.HasPrefix(cron, "@every\t")
}

func expandCronShorthand(cron string) string {
	switch cron {
	case "@yearly", "@annually":
		return "0 0 1 1 *"
	case "@monthly":
		return "0 0 1 * *"
	case "@weekly":
		return "0 0 * * 0"
	case "@daily", "@midnight":
		return "0 0 * * *"
	case "@hourly":
		return "0 * * * *"
	default:
		return cron
	}
}

func parseCronEvery(cron, original string) (*schedulepb.IntervalSpec, error) {
	fields := strings.Fields(cron)
	if len(fields) != 2 {
		return nil, invalidSpecf("cron string %q does not have an interval after @every", original)
	}
	parts := strings.Split(fields[1], "/")
	if len(parts) > 2 || parts[0] == "" || (len(parts) == 2 && parts[1] == "") {
		return nil, invalidSpecf("cron string %q has a malformed @every interval", original)
	}
	intervalSeconds, err := parseEveryDuration(parts[0])
	if err != nil {
		return nil, invalidSpecf("cron string %q has invalid @every interval %q", original, parts[0])
	}
	interval := &schedulepb.IntervalSpec{
		Interval: &durationpb.Duration{Seconds: intervalSeconds},
	}
	if len(parts) == 2 {
		phaseSeconds, err := parseEveryDuration(parts[1])
		if err != nil {
			return nil, invalidSpecf("cron string %q has invalid @every phase %q", original, parts[1])
		}
		interval.Phase = &durationpb.Duration{Seconds: phaseSeconds}
	}
	return interval, nil
}

// parseEveryDuration parses the restricted duration syntax accepted by
// @every: one or more decimal integer amounts with s, m, h, or d suffixes.
func parseEveryDuration(text string) (int64, error) {
	if text == "" {
		return 0, fmt.Errorf("empty duration")
	}
	var total int64
	for i := 0; i < len(text); {
		start := i
		for i < len(text) && text[i] >= '0' && text[i] <= '9' {
			i++
		}
		if start == i {
			return 0, fmt.Errorf("missing number")
		}
		value, err := strconv.ParseInt(text[start:i], 10, 64)
		if err != nil {
			return 0, err
		}
		if i >= len(text) {
			return 0, fmt.Errorf("missing unit")
		}
		var multiplier int64
		switch text[i] {
		case 's':
			multiplier = 1
		case 'm':
			multiplier = 60
		case 'h':
			multiplier = 60 * 60
		case 'd':
			multiplier = 24 * 60 * 60
		default:
			return 0, fmt.Errorf("unknown unit %q", text[i])
		}
		i++
		if value > (math.MaxInt64-total)/multiplier {
			return 0, fmt.Errorf("duration overflows")
		}
		total += value * multiplier
	}
	return total, nil
}
