package cron_test

import (
	"fmt"
	"math/rand"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/i2y/romancy/internal/cron"
)

type testZoneTransition struct {
	at     time.Time
	before int
	after  int
}

func mustLocation(t *testing.T, name string) *time.Location {
	t.Helper()
	loc, err := time.LoadLocation(name)
	if err != nil {
		t.Fatalf("LoadLocation(%q): %v", name, err)
	}
	return loc
}

func zoneTransitions2026(t *testing.T, loc *time.Location) []testZoneTransition {
	t.Helper()
	start := time.Date(2026, time.January, 1, 0, 0, 0, 0, time.UTC)
	end := time.Date(2027, time.January, 1, 0, 0, 0, 0, time.UTC)
	at := start.In(loc)
	var transitions []testZoneTransition
	for len(transitions) < 20 {
		_, before := at.Zone()
		_, zoneEnd := at.ZoneBounds()
		if zoneEnd.IsZero() || !zoneEnd.Before(end) {
			break
		}
		next := zoneEnd.In(loc)
		_, after := next.Zone()
		transitions = append(transitions, testZoneTransition{at: zoneEnd, before: before, after: after})
		at = next
	}
	return transitions
}

func findTransition(t *testing.T, transitions []testZoneTransition, forward bool) testZoneTransition {
	t.Helper()
	for _, tr := range transitions {
		if forward && tr.after > tr.before {
			return tr
		}
		if !forward && tr.after < tr.before {
			return tr
		}
	}
	kind := "backward"
	if forward {
		kind = "forward"
	}
	t.Fatalf("no %s transition found in %#v", kind, transitions)
	return testZoneTransition{}
}

func requireExpressionNext(t *testing.T, expr *cron.Expression, start, want time.Time, loc *time.Location) {
	t.Helper()
	got, ok := expr.Next(start, loc)
	if !ok {
		t.Fatalf("Next(%s, %s) for %q returned ok=false", start.Format(time.RFC3339Nano), loc, expr)
	}
	if !got.Equal(want) {
		t.Fatalf("Next(%s, %s) for %q = %s, want %s",
			start.Format(time.RFC3339Nano), loc, expr,
			got.Format(time.RFC3339Nano), want.Format(time.RFC3339Nano))
	}
}

func sameClockNextDay(t *testing.T, first time.Time, loc *time.Location, hour, minute int) time.Time {
	t.Helper()
	local := first.In(loc)
	year, month, day := local.Date()
	return time.Date(year, month, day+1, hour, minute, 0, 0, loc)
}

func TestNewYorkDST(t *testing.T) {
	loc := mustLocation(t, "America/New_York")
	transitions := zoneTransitions2026(t, loc)
	spring := findTransition(t, transitions, true)
	fall := findTransition(t, transitions, false)

	halfPastTwo := mustParse(t, "30 2 * * *")
	requireExpressionNext(t, halfPastTwo, spring.at.Add(-2*time.Hour), spring.at, loc)
	requireExpressionNext(t, halfPastTwo, spring.at, sameClockNextDay(t, spring.at, loc, 2, 30), loc)

	// Only the instant matters; the location attached to t does not.
	tokyo := mustLocation(t, "Asia/Tokyo")
	requireExpressionNext(t, halfPastTwo, spring.at.Add(-time.Minute).In(tokyo), spring.at, loc)

	hourly := mustParse(t, "0 * * * *")
	requireExpressionNext(t, hourly, spring.at.Add(-time.Minute), spring.at, loc)
	requireExpressionNext(t, hourly, spring.at, spring.at.Add(time.Hour), loc)

	halfPastOne := mustParse(t, "30 1 * * *")
	firstHalfPastOne := fall.at.Add(-30 * time.Minute)
	requireExpressionNext(t, halfPastOne, fall.at.Add(-2*time.Hour), firstHalfPastOne, loc)
	nextDayHalfPastOne := sameClockNextDay(t, firstHalfPastOne, loc, 1, 30)
	requireExpressionNext(t, halfPastOne, firstHalfPastOne, nextDayHalfPastOne, loc)
	// Starting between the two occurrences must not use the second one.
	requireExpressionNext(t, halfPastOne, firstHalfPastOne.Add(time.Minute), nextDayHalfPastOne, loc)

	firstOne := fall.at.Add(-time.Hour)
	requireExpressionNext(t, hourly, fall.at.Add(-90*time.Minute), firstOne, loc)
	requireExpressionNext(t, hourly, firstOne, fall.at.Add(time.Hour), loc)
}

func TestLondonDST(t *testing.T) {
	loc := mustLocation(t, "Europe/London")
	transitions := zoneTransitions2026(t, loc)
	spring := findTransition(t, transitions, true)
	fall := findTransition(t, transitions, false)

	halfPastOne := mustParse(t, "30 1 * * *")
	requireExpressionNext(t, halfPastOne, spring.at.Add(-90*time.Minute), spring.at, loc)
	requireExpressionNext(t, halfPastOne, spring.at, sameClockNextDay(t, spring.at, loc, 1, 30), loc)

	hourly := mustParse(t, "0 * * * *")
	requireExpressionNext(t, hourly, spring.at.Add(-time.Minute), spring.at, loc)
	requireExpressionNext(t, hourly, spring.at, spring.at.Add(time.Hour), loc)

	firstHalfPastOne := fall.at.Add(-30 * time.Minute)
	requireExpressionNext(t, halfPastOne, fall.at.Add(-90*time.Minute), firstHalfPastOne, loc)
	requireExpressionNext(t, halfPastOne, firstHalfPastOne, sameClockNextDay(t, firstHalfPastOne, loc, 1, 30), loc)

	firstOne := fall.at.Add(-time.Hour)
	requireExpressionNext(t, hourly, fall.at.Add(-90*time.Minute), firstOne, loc)
	requireExpressionNext(t, hourly, firstOne, fall.at.Add(time.Hour), loc)

	noon := mustParse(t, "0 12 * * *")
	summerStart := spring.at.Add(2 * time.Hour)
	springDay := spring.at.In(loc)
	year, month, day := springDay.Date()
	wantNoon := time.Date(year, month, day, 12, 0, 0, 0, loc)
	requireExpressionNext(t, noon, summerStart, wantNoon, loc)
}

func TestLordHoweDST(t *testing.T) {
	loc := mustLocation(t, "Australia/Lord_Howe")
	transitions := zoneTransitions2026(t, loc)
	spring := findTransition(t, transitions, true)
	fall := findTransition(t, transitions, false)

	// Lord Howe springs forward by only half an hour; 02:15 is inside the gap.
	quarterPastTwo := mustParse(t, "15 2 * * *")
	requireExpressionNext(t, quarterPastTwo, spring.at.Add(-90*time.Minute), spring.at, loc)
	requireExpressionNext(t, quarterPastTwo, spring.at, sameClockNextDay(t, spring.at, loc, 2, 15), loc)

	// 02:30 is the first wall-clock minute after that gap and occurs at the jump.
	halfPastTwo := mustParse(t, "30 2 * * *")
	requireExpressionNext(t, halfPastTwo, spring.at.Add(-time.Minute), spring.at, loc)
	requireExpressionNext(t, halfPastTwo, spring.at, spring.at.Add(24*time.Hour), loc)

	// The fall-back jump repeats only 01:30 through 01:59.
	quarterToTwo := mustParse(t, "45 1 * * *")
	firstQuarterToTwo := fall.at.Add(-15 * time.Minute)
	requireExpressionNext(t, quarterToTwo, fall.at.Add(-time.Hour), firstQuarterToTwo, loc)
	requireExpressionNext(t, quarterToTwo, firstQuarterToTwo, sameClockNextDay(t, firstQuarterToTwo, loc, 1, 45), loc)

	halfPastTwo = mustParse(t, "30 2 * * *")
	requireExpressionNext(t, halfPastTwo, fall.at.Add(-time.Hour), fall.at.Add(time.Hour), loc)
}

func TestTokyoAndUTC(t *testing.T) {
	tokyo := mustLocation(t, "Asia/Tokyo")
	requireNext(t, "0 9 * * *", utc(2026, time.January, 14, 23, 30, 0), utc(2026, time.January, 15, 0, 0, 0), tokyo)
	requireNext(t, "30 23 * * *", utc(2026, time.January, 15, 14, 0, 0), utc(2026, time.January, 15, 14, 30, 0), tokyo)
	requireNext(t, "*/20 1-5 * * *", utc(2026, time.January, 15, 19, 50, 0), utc(2026, time.January, 15, 20, 0, 0), tokyo)

	requireNext(t, "15 4 * * *", utc(2026, time.January, 15, 4, 0, 0), utc(2026, time.January, 15, 4, 15, 0), time.UTC)
	requireNext(t, "0 0 1 * *", utc(2026, time.January, 15, 4, 0, 0), utc(2026, time.February, 1, 0, 0, 0), time.UTC)
}

type cronTestField struct {
	text   string
	values map[int]bool
	star   bool
}

type generatedExpression struct {
	spec   string
	minute cronTestField
	hour   cronTestField
	dom    cronTestField
	month  cronTestField
	dow    cronTestField
}

func makeField(text string, values map[int]bool) cronTestField {
	return cronTestField{text: text, values: values, star: strings.HasPrefix(text, "*")}
}

func allValues(min, max int) map[int]bool {
	values := make(map[int]bool, max-min+1)
	for value := min; value <= max; value++ {
		values[value] = true
	}
	return values
}

func steppedValues(start, end, step int) map[int]bool {
	values := make(map[int]bool)
	for value := start; value <= end; value += step {
		values[value] = true
	}
	return values
}

func joinInts(values []int) string {
	parts := make([]string, len(values))
	for i, value := range values {
		parts[i] = strconv.Itoa(value)
	}
	return strings.Join(parts, ",")
}

func listField(values []int) cronTestField {
	valueSet := make(map[int]bool, len(values))
	for _, value := range values {
		valueSet[value] = true
	}
	return makeField(joinInts(values), valueSet)
}

func randomMinuteField(rng *rand.Rand) cronTestField {
	switch rng.Intn(6) {
	case 0:
		return makeField("*", allValues(0, 59))
	case 1:
		steps := []int{2, 3, 5, 10, 15, 20}
		step := steps[rng.Intn(len(steps))]
		return makeField(fmt.Sprintf("*/%d", step), steppedValues(0, 59, step))
	case 2:
		count := 1 + rng.Intn(5)
		values := make([]int, 0, count)
		seen := make(map[int]bool)
		for len(values) < count {
			value := rng.Intn(60)
			if !seen[value] {
				seen[value] = true
				values = append(values, value)
			}
		}
		return listField(values)
	case 3:
		lo := rng.Intn(45)
		hi := lo + 5 + rng.Intn(14)
		if hi > 59 {
			hi = 59
		}
		return makeField(fmt.Sprintf("%d-%d", lo, hi), steppedValues(lo, hi, 1))
	case 4:
		lo := rng.Intn(30)
		hi := 35 + rng.Intn(25)
		step := 2 + rng.Intn(8)
		return makeField(fmt.Sprintf("%d-%d/%d", lo, hi, step), steppedValues(lo, hi, step))
	default:
		start := rng.Intn(20)
		step := 5 + rng.Intn(20)
		return makeField(fmt.Sprintf("%d/%d", start, step), steppedValues(start, 59, step))
	}
}

func randomHourField(rng *rand.Rand) cronTestField {
	switch rng.Intn(6) {
	case 0, 1:
		return makeField("*", allValues(0, 23))
	case 2:
		steps := []int{2, 3, 4, 6, 8}
		step := steps[rng.Intn(len(steps))]
		return makeField(fmt.Sprintf("*/%d", step), steppedValues(0, 23, step))
	case 3:
		count := 2 + rng.Intn(5)
		values := make([]int, 0, count)
		seen := make(map[int]bool)
		for len(values) < count {
			value := rng.Intn(24)
			if !seen[value] {
				seen[value] = true
				values = append(values, value)
			}
		}
		return listField(values)
	case 4:
		lo := rng.Intn(15)
		hi := lo + 4 + rng.Intn(8)
		if hi > 23 {
			hi = 23
		}
		return makeField(fmt.Sprintf("%d-%d", lo, hi), steppedValues(lo, hi, 1))
	default:
		lo := rng.Intn(8)
		hi := 12 + rng.Intn(12)
		step := 2 + rng.Intn(5)
		return makeField(fmt.Sprintf("%d-%d/%d", lo, hi, step), steppedValues(lo, hi, step))
	}
}

func randomMonthField(rng *rand.Rand, month int) cronTestField {
	if rng.Intn(10) < 7 {
		return makeField("*", allValues(1, 12))
	}
	if rng.Intn(2) == 0 {
		return makeField(strconv.Itoa(month), map[int]bool{month: true})
	}
	next := month%12 + 1
	return listField([]int{month, next})
}

func randomDayFields(rng *rand.Rand, start time.Time, loc *time.Location) (cronTestField, cronTestField) {
	local := start.In(loc)
	year, month, day := local.Date()
	days := make([]int, 0, 3)
	weekdays := make([]int, 0, 3)
	seenDay := make(map[int]bool)
	seenWeekday := make(map[int]bool)
	for i := 0; i < 3; i++ {
		date := time.Date(year, month, day+i, 0, 0, 0, 0, time.UTC)
		if !seenDay[date.Day()] {
			seenDay[date.Day()] = true
			days = append(days, date.Day())
		}
		weekday := int(date.Weekday())
		if !seenWeekday[weekday] {
			seenWeekday[weekday] = true
			weekdays = append(weekdays, weekday)
		}
	}

	allDOM := makeField("*", allValues(1, 31))
	allDOW := makeField("*", allValues(0, 6))
	domList := listField(days)
	dowList := listField(weekdays)

	switch rng.Intn(7) {
	case 0, 1, 2:
		return allDOM, allDOW
	case 3:
		return domList, allDOW
	case 4:
		if rng.Intn(2) == 0 {
			return allDOM, makeField("*/2", steppedValues(0, 6, 2))
		}
		return allDOM, dowList
	case 5:
		// Both fields are restrictive, and the starred day-of-week field
		// makes the day rule an intersection rather than a union.
		return domList, makeField("*/2", steppedValues(0, 6, 2))
	default:
		return domList, dowList
	}
}

func generateExpression(rng *rand.Rand, start time.Time, loc *time.Location) generatedExpression {
	minute := randomMinuteField(rng)
	hour := randomHourField(rng)
	month := randomMonthField(rng, int(start.In(loc).Month()))
	dom, dow := randomDayFields(rng, start, loc)
	spec := strings.Join([]string{minute.text, hour.text, dom.text, month.text, dow.text}, " ")
	return generatedExpression{spec: spec, minute: minute, hour: hour, dom: dom, month: month, dow: dow}
}

func (expr generatedExpression) matches(wall time.Time) bool {
	if !expr.minute.values[wall.Minute()] || !expr.hour.values[wall.Hour()] || !expr.month.values[int(wall.Month())] {
		return false
	}
	domMatch := expr.dom.values[wall.Day()]
	dowMatch := expr.dow.values[int(wall.Weekday())]
	if expr.dom.star || expr.dow.star {
		return domMatch && dowMatch
	}
	return domMatch || dowMatch
}

func wallMinuteKey(local time.Time) time.Time {
	year, month, day := local.Date()
	return time.Date(year, month, day, local.Hour(), local.Minute(), 0, 0, time.UTC)
}

// bruteForceNext is deliberately independent of the implementation: it walks
// real one-minute instants, remembers the first instant at which each civil
// minute appears, and assigns every civil minute skipped by a forward jump to
// the first instant after that jump. The lookbehind is only there so a repeated
// civil minute is never mistaken for its first occurrence.
func bruteForceNext(expr generatedExpression, start time.Time, loc *time.Location, horizon time.Duration) (time.Time, bool) {
	scan := start.Add(-49 * time.Hour).Truncate(time.Minute)
	end := start.Add(horizon)
	firstSeen := make(map[time.Time]time.Time)
	var previous time.Time
	for at := scan; !at.After(end); at = at.Add(time.Minute) {
		key := wallMinuteKey(at.In(loc))
		if !previous.IsZero() {
			diff := int(key.Sub(previous) / time.Minute)
			if diff > 1 {
				for skipped := 1; skipped < diff; skipped++ {
					missing := previous.Add(time.Duration(skipped) * time.Minute)
					if expr.matches(missing) && at.After(start) {
						return at, true
					}
				}
			}
		}
		if _, seen := firstSeen[key]; !seen {
			firstSeen[key] = at
			if expr.matches(key) && at.After(start) {
				return at, true
			}
		}
		previous = key
	}
	return time.Time{}, false
}

func oracleCenters(t *testing.T, loc *time.Location) []time.Time {
	t.Helper()
	transitions := zoneTransitions2026(t, loc)
	if len(transitions) == 0 {
		return []time.Time{time.Date(2026, time.March, 8, 7, 0, 0, 0, time.UTC)}
	}
	centers := make([]time.Time, 0, len(transitions))
	for _, tr := range transitions {
		centers = append(centers, tr.at)
	}
	return centers
}

func TestNextMatchesMinuteWalkOracle(t *testing.T) {
	rng := rand.New(rand.NewSource(20260206))
	zones := []string{"America/New_York", "Europe/London", "Australia/Lord_Howe", "Asia/Tokyo", "UTC"}
	for _, zone := range zones {
		t.Run(zone, func(t *testing.T) {
			loc := mustLocation(t, zone)
			for _, center := range oracleCenters(t, loc) {
				starts := []time.Time{
					center.Add(-36 * time.Hour),
					center.Add(-2 * time.Hour),
					center.Add(-time.Minute),
					center.Add(time.Minute),
					center.Add(90 * time.Minute),
				}
				for _, start := range starts {
					for i := 0; i < 4; i++ {
						generated := generateExpression(rng, start, loc)
						expr, err := cron.Parse(generated.spec)
						if err != nil {
							t.Fatalf("Parse(%q): %v", generated.spec, err)
						}
						want, wantOK := bruteForceNext(generated, start, loc, 14*24*time.Hour)
						if !wantOK {
							t.Fatalf("oracle found no fire time within two weeks for %q from %s", generated.spec, start)
						}
						got, gotOK := expr.Next(start, loc)
						if !gotOK {
							t.Fatalf("Next(%s, %s) for %q returned ok=false; oracle wants %s", start, loc, generated.spec, want)
						}
						if !got.Equal(want) {
							t.Fatalf("Next(%s, %s) for %q = %s, oracle wants %s",
								start.Format(time.RFC3339Nano), loc, generated.spec,
								got.Format(time.RFC3339Nano), want.Format(time.RFC3339Nano))
						}
					}
				}
			}
		})
	}
}

func TestWallClockFireInstantsAreMonotonic(t *testing.T) {
	zones := []string{"America/New_York", "Europe/London", "Australia/Lord_Howe", "Asia/Tokyo", "UTC"}
	for _, zone := range zones {
		t.Run(zone, func(t *testing.T) {
			loc := mustLocation(t, zone)
			for _, center := range oracleCenters(t, loc) {
				assertMonotonicWallInstants(t, loc, center)
			}
		})
	}
}

func assertMonotonicWallInstants(t *testing.T, loc *time.Location, center time.Time) {
	t.Helper()
	scanStart := center.Add(-6 * time.Hour).Truncate(time.Minute)
	scanEnd := center.Add(6 * time.Hour)
	firstSeen := make(map[time.Time]time.Time)
	missing := make(map[time.Time]time.Time)
	var previous time.Time
	for at := scanStart; !at.After(scanEnd); at = at.Add(time.Minute) {
		key := wallMinuteKey(at.In(loc))
		if !previous.IsZero() {
			diff := int(key.Sub(previous) / time.Minute)
			if diff > 1 {
				for skipped := 1; skipped < diff; skipped++ {
					missing[previous.Add(time.Duration(skipped)*time.Minute)] = at
				}
			}
		}
		if _, seen := firstSeen[key]; !seen {
			firstSeen[key] = at
		}
		previous = key
	}

	startKey := wallMinuteKey(scanStart.In(loc))
	endKey := wallMinuteKey(scanEnd.In(loc))
	var last time.Time
	for wall := startKey; !wall.After(endKey); wall = wall.Add(time.Minute) {
		instant, ok := firstSeen[wall]
		if !ok {
			instant, ok = missing[wall]
		}
		if !ok {
			t.Fatalf("%s: no instant observed or inferred for wall minute %s", loc, wall)
		}
		if !last.IsZero() && instant.Before(last) {
			t.Fatalf("%s: wall minute %s maps to %s, before previous instant %s", loc, wall, instant, last)
		}
		last = instant
	}
}
