package schedule

import (
	"testing"
	"time"

	schedulepb "go.temporal.io/api/schedule/v1"
	"google.golang.org/protobuf/proto"
)

func mustCompile(t *testing.T, spec *schedulepb.ScheduleSpec) *Spec {
	t.Helper()
	compiled, err := Compile(spec)
	if err != nil {
		t.Fatalf("Compile() error = %v", err)
	}
	return compiled
}

func mustCanonical(t *testing.T, spec *schedulepb.ScheduleSpec) *schedulepb.ScheduleSpec {
	t.Helper()
	canonical, err := Canonical(spec)
	if err != nil {
		t.Fatalf("Canonical() error = %v", err)
	}
	return canonical
}

func mustTime(t *testing.T, text string) time.Time {
	t.Helper()
	parsed, err := time.Parse(time.RFC3339Nano, text)
	if err != nil {
		t.Fatalf("bad test time %q: %v", text, err)
	}
	return parsed
}

func requireRangeList(t *testing.T, got []*schedulepb.Range, want ...*schedulepb.Range) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("range count = %d, want %d; got %v", len(got), len(want), got)
	}
	for i := range want {
		if !proto.Equal(got[i], want[i]) {
			t.Fatalf("range[%d] = %v, want %v (all: %v)", i, got[i], want[i], got)
		}
	}
}

func rng(start, end, step int32) *schedulepb.Range {
	return &schedulepb.Range{Start: start, End: end, Step: step}
}

func singleRange(start int32) *schedulepb.Range {
	return &schedulepb.Range{Start: start}
}

func fullRange(start, end int32) *schedulepb.Range {
	return &schedulepb.Range{Start: start, End: end}
}

func requireNext(t *testing.T, spec *Spec, after time.Time, want string) {
	t.Helper()
	nominal, actual, ok := spec.Next(after, "")
	if !ok {
		t.Fatalf("Next(%s) did not return a time", after.Format(time.RFC3339Nano))
	}
	wantTime := mustTime(t, want)
	if !nominal.Equal(wantTime) {
		t.Fatalf("Next(%s) nominal = %s, want %s", after.Format(time.RFC3339Nano), nominal.Format(time.RFC3339Nano), wantTime.Format(time.RFC3339Nano))
	}
	if !actual.Equal(nominal) {
		t.Fatalf("Next(%s) without jitter actual = %s, want nominal %s", after.Format(time.RFC3339Nano), actual.Format(time.RFC3339Nano), nominal.Format(time.RFC3339Nano))
	}
	if nominal.Nanosecond() != 0 {
		t.Fatalf("Next(%s) nominal has nanoseconds: %s", after.Format(time.RFC3339Nano), nominal.Format(time.RFC3339Nano))
	}
}

func requireNoNext(t *testing.T, spec *Spec, after time.Time) {
	t.Helper()
	nominal, actual, ok := spec.Next(after, "")
	if ok {
		t.Fatalf("Next(%s) = (%s, %s), want no time", after.Format(time.RFC3339Nano), nominal.Format(time.RFC3339Nano), actual.Format(time.RFC3339Nano))
	}
}
