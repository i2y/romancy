package temporalcompat

import (
	"log/slog"
	"testing"
	"time"

	historypb "go.temporal.io/api/history/v1"
	"google.golang.org/protobuf/types/known/durationpb"
)

// TestCronCountsFromTheExecutionTime: as on a Temporal server
// (GetCronBackoffDuration), the next run of a cron schedule is counted from
// the run's execution time, its start and the wait before its first task.
func TestCronCountsFromTheExecutionTime(t *testing.T) {
	t.Parallel()
	start := time.Date(2026, 1, 1, 10, 0, 0, 900_000_000, time.UTC)
	r := &run{
		f:  &Frontend{},
		in: StartInput{StartTime: start},
		attrs: &historypb.WorkflowExecutionStartedEventAttributes{
			CronSchedule: "@every 3s", FirstWorkflowTaskBackoff: durationpb.New(2 * time.Second),
		},
		log: slog.Default(),
	}
	// Executed at 10:00:02.9 and closed at 10:00:03.2: the schedule's next
	// time is 10:00:05, where counted from the start (10:00:00.9) it would
	// be 10:00:06.
	next, _ := r.successor(closeCompleted, nil, nil, start.Add(2300*time.Millisecond))
	if next == nil {
		t.Fatal("no next run")
	}
	attrs := &historypb.WorkflowExecutionStartedEventAttributes{}
	if err := decodeInto(next.Attrs, attrs); err != nil {
		t.Fatalf("the next run's attributes: %v", err)
	}
	if got := attrs.GetFirstWorkflowTaskBackoff().AsDuration(); got != 2*time.Second {
		t.Fatalf("the next run's backoff %s, want 2s", got)
	}
}

// TestCronBackoffBeforeTheScheduledTime: as on a Temporal server
// (GetBackoffForNextSchedule), a run that closes before the time counted
// from is scheduled at that time.
func TestCronBackoffBeforeTheScheduledTime(t *testing.T) {
	t.Parallel()
	scheduled := time.Date(2026, 1, 1, 10, 0, 2, 900_000_000, time.UTC)
	got, err := cronBackoff("@every 3s", scheduled, scheduled.Add(-1900*time.Millisecond))
	if err != nil {
		t.Fatalf("cron backoff: %v", err)
	}
	if got != 2*time.Second {
		t.Fatalf("backoff %s, want 2s (1.9s rounded up)", got)
	}
}
