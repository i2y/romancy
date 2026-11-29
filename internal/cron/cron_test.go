package cron_test

import (
	"strings"
	"testing"
	"time"
	_ "time/tzdata"

	"github.com/i2y/romancy/internal/cron"
)

func mustParse(t *testing.T, spec string) *cron.Expression {
	t.Helper()
	expr, err := cron.Parse(spec)
	if err != nil {
		t.Fatalf("Parse(%q) returned error: %v", spec, err)
	}
	return expr
}

func requireNext(t *testing.T, spec string, start, want time.Time, loc *time.Location) {
	t.Helper()
	expr := mustParse(t, spec)
	got, ok := expr.Next(start, loc)
	if !ok {
		t.Fatalf("Next(%s, %s) for %q returned ok=false", start.Format(time.RFC3339Nano), loc, spec)
	}
	if !got.Equal(want) {
		t.Fatalf("Next(%s, %s) for %q = %s, want %s",
			start.Format(time.RFC3339Nano), loc, spec,
			got.Format(time.RFC3339Nano), want.Format(time.RFC3339Nano))
	}
}

func utc(year int, month time.Month, day, hour, minute, sec int) time.Time {
	return time.Date(year, month, day, hour, minute, sec, 0, time.UTC)
}

func TestParseErrors(t *testing.T) {
	tests := []struct {
		name  string
		spec  string
		field string
		bad   string
	}{
		{name: "too few fields", spec: "* * * *", field: "fields", bad: "* * * *"},
		{name: "seconds field", spec: "0 * * * * *", field: "fields", bad: "0 * * * * *"},
		{name: "empty item", spec: "0 0,,3 * * *", field: "hour", bad: "0,,3"},
		{name: "value out of range", spec: "60 * * * *", field: "minute", bad: "60"},
		{name: "month out of range", spec: "0 0 1 13 *", field: "month", bad: "13"},
		{name: "unknown month name", spec: "0 0 1 FOO *", field: "month", bad: "FOO"},
		{name: "range backwards", spec: "0 10-2 * * *", field: "hour", bad: "10-2"},
		{name: "zero step", spec: "*/0 * * * *", field: "minute", bad: "*/0"},
		{name: "step not a number", spec: "*/x * * * *", field: "minute", bad: "*/x"},
		{name: "last day syntax", spec: "0 0 L * *", field: "day of month", bad: "L"},
		{name: "weekday syntax", spec: "0 0 15W * *", field: "day of month", bad: "15W"},
		{name: "nth weekday syntax", spec: "0 0 * * 5#3", field: "day of week", bad: "5#3"},
		{name: "question mark", spec: "0 0 ? * *", field: "day of month", bad: "?"},
		{name: "hash syntax", spec: "H 0 * * *", field: "minute", bad: "H"},
		{name: "reboot descriptor", spec: "@reboot", field: "descriptor", bad: "@reboot"},
		{name: "every descriptor", spec: "@every", field: "descriptor", bad: "@every"},
		{name: "unknown descriptor", spec: "@sometimes", field: "descriptor", bad: "@sometimes"},
		{name: "february 30 never occurs", spec: "0 0 30 2 *", field: "day of month", bad: "30"},
		{name: "31st missing in all selected months", spec: "0 0 31 4,6 *", field: "day of month", bad: "31"},
		{name: "newline is not a field separator", spec: "* * *\n* *", field: "fields", bad: "* * *\\n* *"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := cron.Parse(tt.spec)
			if err == nil {
				t.Fatalf("Parse(%q) succeeded, want error", tt.spec)
			}
			msg := err.Error()
			if !strings.Contains(msg, tt.field) || !strings.Contains(msg, tt.bad) {
				t.Fatalf("Parse(%q) error %q does not name %q and %q", tt.spec, msg, tt.field, tt.bad)
			}
		})
	}
}

func TestParseStringAndDescriptors(t *testing.T) {
	fields := "  0,30   */6\t1-15/7 JAN,JUL *  "
	expr := mustParse(t, fields)
	if got, want := expr.String(), strings.TrimSpace(fields); got != want {
		t.Fatalf("String() = %q, want %q", got, want)
	}

	mixed := "@DaIlY"
	expr = mustParse(t, "  "+mixed+"\t")
	if got := expr.String(); got != mixed {
		t.Fatalf("String() = %q, want %q", got, mixed)
	}
}

func TestUTCNext(t *testing.T) {
	tests := []struct {
		name  string
		spec  string
		start time.Time
		want  time.Time
	}{
		{
			name:  "every minute",
			spec:  "* * * * *",
			start: utc(2026, time.January, 15, 10, 30, 45),
			want:  utc(2026, time.January, 15, 10, 31, 0),
		},
		{
			name:  "hourly descriptor",
			spec:  "@hourly",
			start: utc(2026, time.January, 15, 10, 30, 0),
			want:  utc(2026, time.January, 15, 11, 0, 0),
		},
		{
			name:  "daily at three",
			spec:  "0 3 * * *",
			start: utc(2026, time.January, 15, 2, 59, 59),
			want:  utc(2026, time.January, 15, 3, 0, 0),
		},
		{
			name:  "strictly after exact fire time",
			spec:  "0 3 * * *",
			start: utc(2026, time.January, 15, 3, 0, 0),
			want:  utc(2026, time.January, 16, 3, 0, 0),
		},
		{
			name:  "workday steps same day",
			spec:  "*/15 9-17 * * MON-FRI",
			start: utc(2026, time.January, 16, 17, 44, 0),
			want:  utc(2026, time.January, 16, 17, 45, 0),
		},
		{
			name:  "workday steps across weekend",
			spec:  "*/15 9-17 * * MON-FRI",
			start: utc(2026, time.January, 16, 17, 45, 0),
			want:  utc(2026, time.January, 19, 9, 0, 0),
		},
		{
			name:  "lists ranges and steps",
			spec:  "0,30 */6 1-15/7 JAN,JUL *",
			start: utc(2026, time.January, 8, 11, 59, 0),
			want:  utc(2026, time.January, 8, 12, 0, 0),
		},
		{
			name:  "lists ranges and steps across months",
			spec:  "0,30 */6 1-15/7 JAN,JUL *",
			start: utc(2026, time.January, 15, 18, 30, 0),
			want:  utc(2026, time.July, 1, 0, 0, 0),
		},
		{
			name:  "start with step",
			spec:  "5/20 * * * *",
			start: utc(2026, time.January, 15, 10, 5, 0),
			want:  utc(2026, time.January, 15, 10, 25, 0),
		},
		{
			name:  "start with step next hour",
			spec:  "5/20 * * * *",
			start: utc(2026, time.January, 15, 10, 46, 0),
			want:  utc(2026, time.January, 15, 11, 5, 0),
		},
		{
			name:  "seven is sunday",
			spec:  "0 12 * * 7",
			start: utc(2026, time.January, 18, 11, 59, 0),
			want:  utc(2026, time.January, 18, 12, 0, 0),
		},
		{
			name:  "friday through sunday range",
			spec:  "0 9 * * 5-7",
			start: utc(2026, time.January, 15, 10, 0, 0),
			want:  utc(2026, time.January, 16, 9, 0, 0),
		},
		{
			name:  "weekday names are case insensitive",
			spec:  "0 9 * * mon-fri",
			start: utc(2026, time.January, 18, 10, 0, 0),
			want:  utc(2026, time.January, 19, 9, 0, 0),
		},
		{
			name:  "month names in a stepped range",
			spec:  "0 0 1 jan-jul/2 *",
			start: utc(2026, time.January, 1, 0, 0, 0),
			want:  utc(2026, time.March, 1, 0, 0, 0),
		},
		{
			name:  "day of month or day of week uses friday",
			spec:  "0 0 13 * 5",
			start: utc(2026, time.January, 14, 0, 0, 0),
			want:  utc(2026, time.January, 16, 0, 0, 0),
		},
		{
			name:  "day of month or day of week uses thirteenth",
			spec:  "0 0 13 * 5",
			start: utc(2026, time.January, 12, 0, 0, 0),
			want:  utc(2026, time.January, 13, 0, 0, 0),
		},
		{
			name:  "starred day of month requires both",
			spec:  "0 0 */2 * 1",
			start: utc(2026, time.January, 6, 0, 0, 0),
			want:  utc(2026, time.January, 19, 0, 0, 0),
		},
		{
			name:  "year boundary",
			spec:  "0 0 1 1 *",
			start: utc(2026, time.December, 31, 23, 59, 0),
			want:  utc(2027, time.January, 1, 0, 0, 0),
		},
		{
			name:  "next leap day",
			spec:  "0 0 29 2 *",
			start: utc(2027, time.January, 1, 0, 0, 0),
			want:  utc(2028, time.February, 29, 0, 0, 0),
		},
		{
			name:  "leap day across non leap century",
			spec:  "0 0 29 2 *",
			start: utc(2096, time.March, 1, 0, 0, 0),
			want:  utc(2104, time.February, 29, 0, 0, 0),
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			requireNext(t, tt.spec, tt.start, tt.want, time.UTC)
		})
	}
}

func TestDescriptorEquivalents(t *testing.T) {
	tests := []struct {
		spec  string
		start time.Time
		want  time.Time
	}{
		{spec: "@yearly", start: utc(2026, time.March, 5, 12, 0, 0), want: utc(2027, time.January, 1, 0, 0, 0)},
		{spec: "@annually", start: utc(2026, time.March, 5, 12, 0, 0), want: utc(2027, time.January, 1, 0, 0, 0)},
		{spec: "@monthly", start: utc(2026, time.March, 5, 12, 0, 0), want: utc(2026, time.April, 1, 0, 0, 0)},
		{spec: "@weekly", start: utc(2026, time.January, 19, 12, 0, 0), want: utc(2026, time.January, 25, 0, 0, 0)},
		{spec: "@daily", start: utc(2026, time.January, 19, 12, 0, 0), want: utc(2026, time.January, 20, 0, 0, 0)},
		{spec: "@midnight", start: utc(2026, time.January, 19, 12, 0, 0), want: utc(2026, time.January, 20, 0, 0, 0)},
		{spec: "@hourly", start: utc(2026, time.January, 19, 12, 30, 0), want: utc(2026, time.January, 19, 13, 0, 0)},
	}
	for _, tt := range tests {
		t.Run(tt.spec, func(t *testing.T) {
			requireNext(t, tt.spec, tt.start, tt.want, time.UTC)
		})
	}
}

func TestHugeStep(t *testing.T) {
	// The syntax puts no upper bound on a step. Once it is larger than the
	// field, only the range's first value is selected.
	spec := "1/999999999999999999999999999999 * * * *"
	requireNext(t, spec,
		utc(2026, time.January, 15, 10, 0, 0),
		utc(2026, time.January, 15, 10, 1, 0), time.UTC)
}

func TestTenYearLimit(t *testing.T) {
	// February 29 was a Sunday in 2088 and then not again until 2128.
	// The day-of-week field begins with '*', so both day rules must match.
	expr := mustParse(t, "0 0 29 2 */7")
	start := utc(2088, time.February, 29, 0, 0, 0)
	if got, ok := expr.Next(start, time.UTC); ok {
		t.Fatalf("Next(%s) = %s, true; want ok=false because the next fire time is in 2128", start, got)
	}
}
