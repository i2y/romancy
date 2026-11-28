package schedule

import (
	"math"
	"time"

	"github.com/dgryski/go-farm"
)

type compiledInterval struct {
	interval int64 // whole seconds
	phase    int64 // whole seconds, reduced modulo interval
}

func endOfMaxCalendarYear() time.Time {
	return time.Date(maxCalendarYear, time.December, 31, 23, 59, 59, 0, time.UTC)
}

func floorDiv(numerator, denominator int64) int64 {
	quotient := numerator / denominator
	remainder := numerator % denominator
	if remainder != 0 && (remainder < 0) != (denominator < 0) {
		quotient--
	}
	return quotient
}

func (iv compiledInterval) nextAfter(unixSeconds int64) (int64, bool) {
	if iv.interval < 1 {
		return 0, false
	}
	// floor division is required for times before the phase; Go's integer
	// division truncates toward zero.
	n := floorDiv(unixSeconds-iv.phase, iv.interval) + 1
	return n*iv.interval + iv.phase, true
}

// rawNext returns the next union member before exclusions and before the
// start/end window. It is also used for jitter capping.
func (s *Spec) rawNext(after time.Time) (time.Time, bool) {
	var best time.Time
	found := false
	consider := func(candidate time.Time) {
		if !found || candidate.Before(best) {
			best = candidate
			found = true
		}
	}

	for _, calendar := range s.calendars {
		if candidate, ok := calendar.next(after); ok {
			consider(candidate)
		}
	}

	unixSeconds := after.Unix()
	for _, interval := range s.intervals {
		if seconds, ok := interval.nextAfter(unixSeconds); ok {
			consider(time.Unix(seconds, 0).UTC())
		}
	}
	if !found {
		return time.Time{}, false
	}
	return best.UTC(), true
}

func (s *Spec) excluded(ts time.Time) bool {
	for _, exclude := range s.excludes {
		if exclude.matches(ts) {
			return true
		}
	}
	return false
}

func gcd64(a, b int64) int64 {
	if a < 0 {
		a = -a
	}
	if b < 0 {
		b = -b
	}
	for b != 0 {
		a, b = b, a%b
	}
	return a
}

func positiveMod(value, modulus int64) int64 {
	remainder := value % modulus
	if remainder < 0 {
		remainder += modulus
	}
	return remainder
}

func (cc *compiledCalendar) dateFieldsUniversal() bool {
	return len(cc.years) == 0 &&
		cc.dayOfMonth == fullBitMask(1, 31) &&
		cc.month == fullBitMask(1, 12) &&
		cc.dayOfWeek == fullBitMask(0, 6)
}

func (cc *compiledCalendar) timeOfDayBits() [1350]uint64 {
	var bits [1350]uint64 // 86,400 seconds per day / 64 = 1,350 words
	for hour := 0; hour < 24; hour++ {
		if !bitMatches(cc.hour, hour) {
			continue
		}
		for minute := 0; minute < 60; minute++ {
			if !bitMatches(cc.minute, minute) {
				continue
			}
			for second := 0; second < 60; second++ {
				if !bitMatches(cc.second, second) {
					continue
				}
				value := hour*3600 + minute*60 + second
				bits[value/64] |= uint64(1) << uint(value%64)
			}
		}
	}
	return bits
}

// intervalCoveredInUTC reports whether an unrestricted-date calendar covers
// every time in an arithmetic interval sequence. This modular calculation is
// exact in UTC. In time zones with changing offsets it would not be sound, so
// callers use it only for UTC.
func intervalCoveredInUTC(exclude *compiledCalendar, interval compiledInterval) bool {
	if !exclude.dateFieldsUniversal() {
		return false
	}
	allowed := exclude.timeOfDayBits()
	const secondsPerDay = int64(24 * 60 * 60)
	step := positiveMod(interval.interval, secondsPerDay)
	residue := positiveMod(interval.phase, secondsPerDay)
	count := secondsPerDay / gcd64(secondsPerDay, interval.interval)
	for i := int64(0); i < count; i++ {
		if allowed[residue/64]&(uint64(1)<<uint(residue%64)) == 0 {
			return false
		}
		residue = (residue + step) % secondsPerDay
	}
	return true
}

func (s *Spec) hasTotalExclusion() bool {
	for _, exclude := range s.excludes {
		if exclude.matchesEveryInstant() {
			return true
		}
	}
	if len(s.excludes) == 0 {
		return false
	}

	// Prove simple total exclusions instead of stepping through decades of
	// excluded candidates one at a time. Coverage of every positive source by
	// at least one exclusion is sufficient for the union to be empty. The
	// calendar test is conservative, so returning false here never means that
	// matches necessarily exist.
	for _, positive := range s.calendars {
		covered := false
		for _, exclude := range s.excludes {
			if calendarCovers(exclude, positive) {
				covered = true
				break
			}
		}
		if !covered {
			return false
		}
	}

	for _, interval := range s.intervals {
		covered := false
		if s.tz == time.UTC {
			for _, exclude := range s.excludes {
				if intervalCoveredInUTC(exclude, interval) {
					covered = true
					break
				}
			}
		}
		if !covered {
			return false
		}
	}
	return len(s.calendars) != 0 || len(s.intervals) != 0
}

func (s *Spec) nextNominal(after time.Time) (time.Time, bool) {
	if len(s.calendars) == 0 && len(s.intervals) == 0 {
		return time.Time{}, false
	}
	if s.emptyByExclusion {
		return time.Time{}, false
	}

	lower := after
	if s.hasStart {
		// As on a server: from one second before start_time, so that a time
		// in start_time's second matches, even one before a fractional
		// start_time.
		if bound := s.start.Add(-time.Second); lower.Before(bound) {
			lower = bound
		}
	}

	for {
		candidate, ok := s.rawNext(lower)
		if !ok {
			return time.Time{}, false
		}
		if candidate.After(endOfMaxCalendarYear()) {
			return time.Time{}, false
		}
		if s.hasEnd && candidate.After(s.end) {
			return time.Time{}, false
		}
		if !s.excluded(candidate) {
			return candidate, true
		}
		lower = candidate
	}
}

// Next is the first action strictly after after: nominal is the matching
// time, actual is nominal plus deterministic jitter. ok is false when there
// is no such action.
func (s *Spec) Next(after time.Time, jitterSeed string) (nominal, actual time.Time, ok bool) {
	if s == nil {
		return time.Time{}, time.Time{}, false
	}
	nominal, ok = s.nextNominal(after)
	if !ok {
		return time.Time{}, time.Time{}, false
	}

	maxJitter := s.jitter
	if following, found := s.rawNext(nominal); found {
		if gap := following.Sub(nominal); gap < maxJitter {
			maxJitter = gap
		}
	}
	actual = nominal.Add(deterministicJitter(jitterSeed, nominal, maxJitter))
	return nominal, actual, true
}

// deterministicJitter is the server's addJitter: the farmhash Fingerprint32
// of the nominal time's binary form followed by the seed, scaled to
// [0, maxJitter) in whole milliseconds.
func deterministicJitter(seed string, nominal time.Time, maxJitter time.Duration) time.Duration {
	if maxJitter <= 0 {
		return 0
	}
	bin, err := nominal.MarshalBinary()
	if err != nil {
		return 0
	}
	bin = append(bin, seed...)
	fp := uint64(farm.Fingerprint32(bin))
	ms := uint64(maxJitter.Milliseconds())
	if ms > math.MaxUint32 {
		ms = math.MaxUint32
	}
	return time.Duration((fp*ms)>>32) * time.Millisecond
}
