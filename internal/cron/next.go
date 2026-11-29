package cron

import (
	"slices"
	"sort"
	"time"
)

const (
	// Ten calendar years have at most 3653 days. Allowing for the partial
	// first day and zone-offset differences leaves 3700 comfortably above the
	// largest search window.
	maxSearchDays = 3700
	zonePadding   = 72 * time.Hour
	// Most expressions fire within weeks: the zone table first covers this
	// much of the search, and the whole ten years only if the search goes
	// past it.
	shortSearch = 64 * 24 * time.Hour
)

// Next returns the first fire time strictly after t, evaluating the
// expression against wall-clock time in loc. ok is false if the expression
// has no fire time within ten years after t. A nil loc means UTC.
//
// The ten-year limit is calendar-based in loc: fire times after
// t.In(loc).AddDate(10, 0, 0) are outside the search.
func (e *Expression) Next(t time.Time, loc *time.Location) (next time.Time, ok bool) {
	if loc == nil {
		loc = time.UTC
	}
	limit := t.In(loc).AddDate(10, 0, 0)
	tableEnd := t.Add(shortSearch)
	if tableEnd.After(limit) {
		tableEnd = limit
	}
	zone := newZoneTable(loc, t.Add(-zonePadding), tableEnd.Add(zonePadding))
	extended := !tableEnd.Before(limit)

	local := t.In(loc)
	year, month, day := local.Date()
	// The minute containing t can never fire strictly after t: its fire
	// instant is at or before t even when t is in its second occurrence.
	// Wall-clock fire instants do not decrease as civil time increases, so the
	// search can start at the next civil minute rather than scanning a day of
	// minutes that are already known to be too early.
	startWall := time.Date(year, month, day, local.Hour(), local.Minute(), 0, 0, time.UTC).Add(time.Minute)
	startYear, startMonth, startDay := startWall.Date()
	startDate := time.Date(startYear, startMonth, startDay, 0, 0, 0, 0, time.UTC)
	for dayOffset := 0; dayOffset < maxSearchDays; dayOffset++ {
		date := startDate.AddDate(0, 0, dayOffset)
		// The instants of a civil date lie within a day and the zone's offset
		// (well under zonePadding) of the date read as UTC: past tableEnd,
		// the table must cover the whole search.
		if !extended && date.After(tableEnd) {
			zone = newZoneTable(loc, t.Add(-zonePadding), limit.Add(zonePadding))
			extended = true
		}
		if !e.matchesDate(date) {
			continue
		}
		year, month, day := date.Date()
		// On the first day, start at startWall's hour and minute instead of
		// stepping over the earlier minutes of the day.
		hours := e.hourList
		if dayOffset == 0 {
			hours = hours[sort.SearchInts(hours, startWall.Hour()):]
		}
		for _, hour := range hours {
			minutes := e.minuteList
			if dayOffset == 0 && hour == startWall.Hour() {
				minutes = minutes[sort.SearchInts(minutes, startWall.Minute()):]
			}
			for _, minute := range minutes {
				wall := time.Date(year, month, day, hour, minute, 0, 0, time.UTC)
				instant, resolved := zone.resolve(wall)
				if !resolved || !instant.After(t) {
					continue
				}
				if instant.After(limit) {
					return time.Time{}, false
				}
				return instant, true
			}
		}
	}
	return time.Time{}, false
}

func (e *Expression) matchesDate(date time.Time) bool {
	if e.months&(uint64(1)<<int(date.Month())) == 0 {
		return false
	}
	domMatch := e.dom&(uint64(1)<<date.Day()) != 0
	dowMatch := e.dow&(uint64(1)<<int(date.Weekday())) != 0
	if e.domStar || e.dowStar {
		return domMatch && dowMatch
	}
	return domMatch || dowMatch
}

type zoneTransition struct {
	at     time.Time
	before int
	after  int
}

type zoneTable struct {
	loc         *time.Location
	offsets     []int
	transitions []zoneTransition
}

// newZoneTable records every offset and offset transition that can affect a
// wall-clock minute in the search window. Scanning transitions once keeps the
// per-minute resolution independent of time.Date's unspecified choice for
// ambiguous or missing civil times.
func newZoneTable(loc *time.Location, start, end time.Time) *zoneTable {
	table := &zoneTable{loc: loc}
	seenOffsets := make(map[int]bool)
	addOffset := func(offset int) {
		if !seenOffsets[offset] {
			seenOffsets[offset] = true
			table.offsets = append(table.offsets, offset)
		}
	}

	at := start.In(loc)
	_, offset := at.Zone()
	addOffset(offset)
	// The bound only prevents malformed zone data from looping; real zones
	// have far fewer transitions than this in a ten-year scan.
	for i := 0; i < 1024; i++ {
		_, before := at.Zone()
		_, zoneEnd := at.ZoneBounds()
		if zoneEnd.IsZero() || zoneEnd.After(end) {
			break
		}
		next := zoneEnd.In(loc)
		_, after := next.Zone()
		addOffset(before)
		addOffset(after)
		if before != after {
			table.transitions = append(table.transitions, zoneTransition{at: zoneEnd, before: before, after: after})
		}
		at = next
	}
	slices.Sort(table.offsets)
	return table
}

// resolve returns the fire instant for one wall-clock minute. The wall
// parameter is a civil time encoded as a UTC time; zone arithmetic below
// treats it as a timestamp in the proleptic civil calendar, not as a UTC fire
// time.
func (table *zoneTable) resolve(wall time.Time) (time.Time, bool) {
	var earliest time.Time
	found := false
	for _, offset := range table.offsets {
		candidate := wall.Add(-time.Duration(offset) * time.Second)
		if sameWallMinute(candidate.In(table.loc), wall) && (!found || candidate.Before(earliest)) {
			earliest = candidate
			found = true
		}
	}
	if found {
		return earliest, true
	}

	for _, transition := range table.transitions {
		if transition.after <= transition.before {
			continue
		}
		gapStart := transition.at.Add(time.Duration(transition.before) * time.Second)
		gapEnd := transition.at.Add(time.Duration(transition.after) * time.Second)
		if !wall.Before(gapStart) && wall.Before(gapEnd) {
			return transition.at, true
		}
	}
	// The table's padded scan covers every transition that can affect the
	// search window. Reaching this point means the zone data is inconsistent;
	// skipping the minute is safer than inventing an instant from time.Date.
	return time.Time{}, false
}

func sameWallMinute(got, wall time.Time) bool {
	gotYear, gotMonth, gotDay := got.Date()
	wallYear, wallMonth, wallDay := wall.Date()
	return gotYear == wallYear && gotMonth == wallMonth && gotDay == wallDay &&
		got.Hour() == wall.Hour() && got.Minute() == wall.Minute() &&
		got.Second() == 0 && got.Nanosecond() == 0
}
