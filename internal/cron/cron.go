package cron

import (
	"fmt"
	"strconv"
	"strings"
)

// Expression is a parsed cron expression.
type Expression struct {
	original string

	dom    uint64
	months uint64
	dow    uint64

	minuteList []int
	hourList   []int

	domStar bool
	dowStar bool
}

var descriptors = map[string]string{
	"@yearly":   "0 0 1 1 *",
	"@annually": "0 0 1 1 *",
	"@monthly":  "0 0 1 * *",
	"@weekly":   "0 0 * * 0",
	"@daily":    "0 0 * * *",
	"@midnight": "0 0 * * *",
	"@hourly":   "0 * * * *",
}

var monthNames = map[string]int{
	"JAN": 1, "FEB": 2, "MAR": 3, "APR": 4, "MAY": 5, "JUN": 6,
	"JUL": 7, "AUG": 8, "SEP": 9, "OCT": 10, "NOV": 11, "DEC": 12,
}

var dowNames = map[string]int{
	"SUN": 0, "MON": 1, "TUE": 2, "WED": 3, "THU": 4, "FRI": 5, "SAT": 6,
}

// Parse parses a five-field cron expression or a descriptor.
func Parse(spec string) (*Expression, error) {
	trimmed := strings.TrimSpace(spec)
	fields := splitFields(trimmed)
	if len(fields) == 1 && strings.HasPrefix(fields[0], "@") {
		replacement, ok := descriptors[strings.ToLower(fields[0])]
		if !ok {
			return nil, fmt.Errorf("unknown cron descriptor %q", fields[0])
		}
		return parseFields(trimmed, splitFields(replacement))
	}
	if len(fields) != 5 {
		return nil, fmt.Errorf("invalid cron expression %q: got %d fields, want 5 fields", trimmed, len(fields))
	}
	return parseFields(trimmed, fields)
}

// String returns the expression as it was parsed (the descriptor or the five
// fields as given, trimmed).
func (e *Expression) String() string {
	return e.original
}

// splitFields splits on runs of spaces and tabs, the only separators cron
// syntax allows inside an expression.
func splitFields(text string) []string {
	var fields []string
	start := -1
	for i := 0; i < len(text); i++ {
		if text[i] == ' ' || text[i] == '\t' {
			if start >= 0 {
				fields = append(fields, text[start:i])
				start = -1
			}
			continue
		}
		if start < 0 {
			start = i
		}
	}
	if start >= 0 {
		fields = append(fields, text[start:])
	}
	return fields
}

// parseSaturatedDecimal parses a decimal non-negative integer, saturating at
// limit. Saturating instead of using strconv keeps arbitrarily large decimal
// steps valid without depending on the width of int.
func parseSaturatedDecimal(text string, limit int) (value int) {
	for _, r := range text {
		digit := int(r - '0')
		if value > limit/10 || (value == limit/10 && digit > limit%10) {
			return limit
		}
		value = value*10 + digit
	}
	return value
}

func parseFields(original string, fields []string) (*Expression, error) {
	minutes, err := parseField("minute", fields[0], 0, 59, nil, false)
	if err != nil {
		return nil, err
	}
	hours, err := parseField("hour", fields[1], 0, 23, nil, false)
	if err != nil {
		return nil, err
	}
	dom, err := parseField("day of month", fields[2], 1, 31, nil, false)
	if err != nil {
		return nil, err
	}
	months, err := parseField("month", fields[3], 1, 12, monthNames, false)
	if err != nil {
		return nil, err
	}
	dow, err := parseField("day of week", fields[4], 0, 7, dowNames, true)
	if err != nil {
		return nil, err
	}

	domStar := strings.HasPrefix(fields[2], "*")
	dowStar := strings.HasPrefix(fields[4], "*")
	if dowStar && !daysCanOccur(dom, months) {
		return nil, fmt.Errorf("invalid day of month field %q: no selected day of month occurs in the selected months", fields[2])
	}

	return &Expression{
		original:   original,
		dom:        dom,
		months:     months,
		dow:        dow,
		minuteList: bitList(minutes, 0, 59),
		hourList:   bitList(hours, 0, 23),
		domStar:    domStar,
		dowStar:    dowStar,
	}, nil
}

func parseField(name, text string, minValue, maxValue int, names map[string]int, foldSunday bool) (uint64, error) {
	var bits uint64
	for _, item := range strings.Split(text, ",") {
		if item == "" {
			return 0, fmt.Errorf("invalid %s field %q: empty item", name, text)
		}
		itemBits, err := parseItem(name, text, item, minValue, maxValue, names, foldSunday)
		if err != nil {
			return 0, err
		}
		bits |= itemBits
	}
	return bits, nil
}

func parseItem(fieldName, fieldText, item string, minValue, maxValue int, names map[string]int, foldSunday bool) (uint64, error) {
	base := item
	step := 1
	if strings.Contains(item, "/") {
		parts := strings.Split(item, "/")
		if len(parts) != 2 {
			return 0, itemError(fieldName, fieldText, item, "invalid step syntax")
		}
		base = parts[0]
		if !digits(parts[1]) {
			return 0, itemError(fieldName, fieldText, item, "step %q is not a number", parts[1])
		}
		// A step larger than the field selects only the range's first value,
		// so saturating at the field width keeps arbitrarily large decimal
		// steps valid without depending on the width of int.
		parsed := parseSaturatedDecimal(parts[1], maxValue-minValue+1)
		if parsed == 0 {
			return 0, itemError(fieldName, fieldText, item, "step must be at least 1")
		}
		step = parsed
	}
	if base == "" {
		return 0, itemError(fieldName, fieldText, item, "missing range")
	}

	var lo, hi int
	switch {
	case base == "*":
		lo, hi = minValue, maxValue
	case strings.Contains(base, "-"):
		parts := strings.Split(base, "-")
		if len(parts) != 2 {
			return 0, itemError(fieldName, fieldText, item, "invalid range syntax")
		}
		var err error
		lo, err = parseEndpoint(fieldName, fieldText, item, parts[0], minValue, maxValue, names)
		if err != nil {
			return 0, err
		}
		hi, err = parseEndpoint(fieldName, fieldText, item, parts[1], minValue, maxValue, names)
		if err != nil {
			return 0, err
		}
		if lo > hi {
			return 0, itemError(fieldName, fieldText, item, "range start %d is greater than range end %d", lo, hi)
		}
	default:
		var err error
		lo, err = parseEndpoint(fieldName, fieldText, item, base, minValue, maxValue, names)
		if err != nil {
			return 0, err
		}
		hi = lo
		if strings.Contains(item, "/") {
			hi = maxValue
		}
	}

	var bits uint64
	for value := lo; ; {
		bit := value
		if foldSunday && bit == 7 {
			bit = 0
		}
		bits |= uint64(1) << bit
		if step > hi-value {
			break
		}
		value += step
	}
	return bits, nil
}

func parseEndpoint(fieldName, fieldText, item, text string, minValue, maxValue int, names map[string]int) (int, error) {
	if text == "" {
		return 0, itemError(fieldName, fieldText, item, "empty range endpoint")
	}
	if names != nil {
		if value, ok := names[strings.ToUpper(text)]; ok {
			return value, nil
		}
	}
	if !digits(text) {
		if letters(text) && names != nil {
			return 0, itemError(fieldName, fieldText, item, "unknown name %q", text)
		}
		return 0, itemError(fieldName, fieldText, item, "invalid value %q", text)
	}
	value, err := strconv.Atoi(text)
	if err != nil {
		return 0, itemError(fieldName, fieldText, item, "invalid value %q", text)
	}
	if value < minValue || value > maxValue {
		return 0, itemError(fieldName, fieldText, item, "value %d is outside %d-%d", value, minValue, maxValue)
	}
	return value, nil
}

func itemError(fieldName, fieldText, item, format string, args ...any) error {
	return fmt.Errorf("invalid %s field %q: item %q: %s", fieldName, fieldText, item, fmt.Sprintf(format, args...))
}

func digits(text string) bool {
	if text == "" {
		return false
	}
	for _, r := range text {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}

func letters(text string) bool {
	if text == "" {
		return false
	}
	for _, r := range text {
		if (r < 'a' || r > 'z') && (r < 'A' || r > 'Z') {
			return false
		}
	}
	return true
}

func bitList(bits uint64, minValue, maxValue int) []int {
	var values []int
	for value := minValue; value <= maxValue; value++ {
		if bits&(uint64(1)<<value) != 0 {
			values = append(values, value)
		}
	}
	return values
}

func daysCanOccur(dom, months uint64) bool {
	for month := 1; month <= 12; month++ {
		if months&(uint64(1)<<month) == 0 {
			continue
		}
		maxDay := 31
		switch month {
		case 2:
			maxDay = 29
		case 4, 6, 9, 11:
			maxDay = 30
		}
		for day := 1; day <= maxDay; day++ {
			if dom&(uint64(1)<<day) != 0 {
				return true
			}
		}
	}
	return false
}
