package schedule

import (
	"fmt"
	"testing"
	"time"

	"google.golang.org/protobuf/types/known/durationpb"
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
		if offset < 0 || offset > time.Minute {
			t.Fatalf("seed %q jitter = %s, want within one-minute gap", seed, offset)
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
