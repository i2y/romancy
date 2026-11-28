package schedule

import (
	"fmt"
	"testing"
	"time"

	schedulepb "go.temporal.io/api/schedule/v1"
	"google.golang.org/protobuf/types/known/durationpb"
	"google.golang.org/protobuf/types/known/timestamppb"
)

func TestJitterDeterministicAndSeedDependent(t *testing.T) {
	spec := cronOnly("0 0 * * *")
	spec.Jitter = durationpb.New(time.Hour)
	compiled := mustCompile(t, spec)
	after := mustTime(t, "2026-01-01T00:00:00Z")

	nominal1, actual1, ok1 := compiled.Next(after, "seed-a")
	nominal2, actual2, ok2 := compiled.Next(after, "seed-a")
	if !ok1 || !ok2 {
		t.Fatal("Next() failed")
	}
	if !nominal1.Equal(nominal2) || !actual1.Equal(actual2) {
		t.Fatalf("same seed is not deterministic: (%s,%s) vs (%s,%s)", nominal1, actual1, nominal2, actual2)
	}

	offsets := make(map[time.Duration]string)
	for _, seed := range []string{"seed-a", "seed-b", "seed-c", "seed-d", "seed-e"} {
		nominal, actual, ok := compiled.Next(after, seed)
		if !ok {
			t.Fatal("Next() failed")
		}
		offset := actual.Sub(nominal)
		if offset < 0 || offset > time.Hour {
			t.Fatalf("seed %q jitter = %s, outside [0,1h]", seed, offset)
		}
		offsets[offset] = seed
	}
	if len(offsets) < 2 {
		t.Fatalf("all tested seeds produced the same jitter offset: %v", offsets)
	}
}

func TestJitterIsCappedByFollowingNominal(t *testing.T) {
	spec := cronOnly("* * * * *") // once per minute
	spec.Jitter = durationpb.New(time.Hour)
	compiled := mustCompile(t, spec)

	for i := 0; i < 20; i++ {
		seed := fmt.Sprintf("cap-seed-%02d", i)
		nominal, actual, ok := compiled.Next(mustTime(t, "2026-01-01T00:00:00Z"), seed)
		if !ok {
			t.Fatal("Next() failed")
		}
		offset := actual.Sub(nominal)
		if offset < 0 || offset >= time.Minute {
			t.Fatalf("seed %q jitter = %s, want within [0, 1m), below the following nominal time", seed, offset)
		}
	}
}

func TestJitterWithinRangeForManySeeds(t *testing.T) {
	spec := cronOnly("0 */6 * * *")
	spec.Jitter = durationpb.New(90 * time.Minute)
	compiled := mustCompile(t, spec)
	after := mustTime(t, "2026-05-06T07:08:09Z")

	for i := 0; i < 50; i++ {
		seed := fmt.Sprintf("range-seed-%02d", i)
		nominal, actual, ok := compiled.Next(after, seed)
		if !ok {
			t.Fatal("Next() failed")
		}
		offset := actual.Sub(nominal)
		// The following nominal time is six hours later, so the 90 minute
		// configured jitter is not capped in this spec.
		if offset < 0 || offset > 90*time.Minute {
			t.Fatalf("seed %q jitter = %s, outside [0,90m]", seed, offset)
		}
		if offset%time.Millisecond != 0 {
			t.Fatalf("seed %q jitter %s is not a whole number of milliseconds", seed, offset)
		}
	}
}

func TestZeroJitter(t *testing.T) {
	spec := cronOnly("0 * * * *")
	spec.Jitter = durationpb.New(0)
	compiled := mustCompile(t, spec)
	nominal, actual, ok := compiled.Next(mustTime(t, "2026-01-01T00:00:00Z"), "any seed")
	if !ok {
		t.Fatal("Next() failed")
	}
	if !actual.Equal(nominal) {
		t.Fatalf("actual = %s, want nominal %s with zero jitter", actual, nominal)
	}
}

// requireActualSequence walks Next from after, from each actual time to the
// next, as a server's processTimeRange does, and compares the actual times.
func requireActualSequence(t *testing.T, spec *schedulepb.ScheduleSpec, seed string, after time.Time, want ...time.Time) {
	t.Helper()
	compiled := mustCompile(t, spec)
	for i, w := range want {
		_, actual, ok := compiled.Next(after, seed)
		if w.IsZero() {
			if ok {
				t.Fatalf("Next[%d] = %s, want none", i, actual)
			}
			return
		}
		if !ok {
			t.Fatalf("Next[%d] = none, want %s", i, w)
		}
		if !actual.Equal(w) {
			t.Fatalf("Next[%d] = %s, want %s", i, actual.Format(time.RFC3339Nano), w.Format(time.RFC3339Nano))
		}
		after = actual
	}
}

// The cases and values below are the Temporal server's own (v1.28.1,
// service/worker/scheduler/spec_test.go), so they check the jitter against
// the server's farmhash formula and seed handling.
func TestJitterMatchesServer(t *testing.T) {
	at := func(h, m, s, ms int) time.Time { return time.Date(2022, 3, 23, h, m, s, ms*1_000_000, time.UTC) }
	every90m := func() *schedulepb.ScheduleSpec {
		return &schedulepb.ScheduleSpec{Interval: []*schedulepb.IntervalSpec{{Interval: durationpb.New(90 * time.Minute)}}}
	}

	t.Run("exclude", func(t *testing.T) {
		spec := every90m()
		spec.ExcludeCalendar = []*schedulepb.CalendarSpec{{Hour: "12-14", Minute: "*", Second: "*"}} //nolint:staticcheck // the server's case uses the deprecated field
		spec.Jitter = durationpb.New(time.Second)
		requireActualSequence(t, spec, "", at(8, 0, 0, 0), at(9, 0, 0, 235), at(10, 30, 0, 139), at(15, 0, 0, 89), at(16, 30, 0, 687))
	})
	t.Run("start time", func(t *testing.T) {
		spec := every90m()
		spec.StartTime = timestamppb.New(at(12, 0, 0, 0))
		spec.Jitter = durationpb.New(time.Second)
		requireActualSequence(t, spec, "", at(8, 0, 0, 0), at(12, 0, 0, 162), at(13, 30, 0, 587), at(15, 0, 0, 89))
	})
	t.Run("start time minus one second", func(t *testing.T) {
		spec := &schedulepb.ScheduleSpec{
			Interval:  []*schedulepb.IntervalSpec{{Interval: durationpb.New(time.Hour)}},
			StartTime: timestamppb.New(at(12, 0, 0, 456)),
		}
		requireActualSequence(t, spec, "", at(12, 0, 0, 123), at(13, 0, 0, 0))
	})
	t.Run("end time", func(t *testing.T) {
		spec := every90m()
		spec.EndTime = timestamppb.New(at(14, 0, 0, 0))
		spec.Jitter = durationpb.New(time.Second)
		requireActualSequence(t, spec, "", at(11, 0, 0, 0), at(12, 0, 0, 162), at(13, 30, 0, 587), time.Time{})
	})
	t.Run("bounded jitter", func(t *testing.T) {
		spec := every90m()
		spec.Jitter = durationpb.New(24 * time.Hour)
		requireActualSequence(t, spec, "", at(11, 0, 0, 0), at(12, 14, 36, 524), at(14, 22, 54, 562), at(15, 8, 3, 724))
	})
	t.Run("single run", func(t *testing.T) {
		spec := &schedulepb.ScheduleSpec{
			Calendar: []*schedulepb.CalendarSpec{{Hour: "13", Minute: "55", DayOfMonth: "7", Month: "4", Year: "2022"}},
		}
		requireActualSequence(t, spec, "", at(11, 0, 0, 0), time.Date(2022, 4, 7, 13, 55, 0, 0, time.UTC))
		spec.Jitter = durationpb.New(time.Hour)
		requireActualSequence(t, spec, "", at(11, 0, 0, 0), time.Date(2022, 4, 7, 13, 57, 26, 927_000_000, time.UTC))
	})
	t.Run("seed", func(t *testing.T) {
		spec := &schedulepb.ScheduleSpec{
			Interval: []*schedulepb.IntervalSpec{{Interval: durationpb.New(24 * time.Hour)}},
			Jitter:   durationpb.New(time.Hour),
		}
		next := func(h, m, s, ms int) time.Time { return time.Date(2022, 3, 24, h, m, s, ms*1_000_000, time.UTC) }
		requireActualSequence(t, spec, "", at(11, 0, 0, 0), next(0, 35, 24, 276))
		requireActualSequence(t, spec, "seed-1", at(11, 0, 0, 0), next(0, 6, 12, 519))
		requireActualSequence(t, spec, "seed-2", at(11, 0, 0, 0), next(0, 39, 16, 922))
	})
}
