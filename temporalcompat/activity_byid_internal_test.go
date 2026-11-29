package temporalcompat

import (
	"context"
	"testing"
	"time"

	commonpb "go.temporal.io/api/common/v1"
	historypb "go.temporal.io/api/history/v1"
	"go.temporal.io/api/workflowservice/v1"
)

// TestAwaitATByIDWaitsBetweenAttempts: a request by ID that comes while an
// activity is between two attempts (the ended one left the lookups, the
// next one is not in them yet) finds the next one, as on a Temporal server,
// which has the activity in the run's mutable state all along; once the
// activity's attempts end, or for an activity that is not pending, it finds
// nothing at once.
func TestAwaitATByIDWaitsBetweenAttempts(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	f := &Frontend{ats: map[string]*atItem{}, pendingActs: map[actKey]*actState{}}
	a := &actState{attrs: &historypb.ActivityTaskScheduledEventAttributes{ActivityId: "a1"}}
	next := &atItem{token: "t2", resp: &workflowservice.PollActivityTaskQueueResponse{
		WorkflowExecution: &commonpb.WorkflowExecution{WorkflowId: "w", RunId: "r"}, ActivityId: "a1",
	}}

	start := time.Now()
	if it := f.awaitATByID(ctx, "w", "r", "a1"); it != nil || time.Since(start) > settleWait/2 {
		t.Fatalf("not pending: got %v after %v, want nil at once", it, time.Since(start))
	}

	f.activityPending("w", "r", a)
	go func() {
		time.Sleep(50 * time.Millisecond)
		f.addAT(next)
	}()
	if it := f.awaitATByID(ctx, "w", "r", "a1"); it != next {
		t.Fatalf("between attempts: got %v, want the next attempt", it)
	}

	f.dropAT(next)
	go func() {
		time.Sleep(50 * time.Millisecond)
		f.activityDone("w", "r", a)
	}()
	start = time.Now()
	if it := f.awaitATByID(ctx, "w", "r", "a1"); it != nil || time.Since(start) > settleWait/2 {
		t.Fatalf("attempts ended: got %v after %v, want nil once they ended", it, time.Since(start))
	}

	// Another activity's end leaves this one pending.
	b := &actState{attrs: &historypb.ActivityTaskScheduledEventAttributes{ActivityId: "a1"}}
	f.activityPending("w", "r", b)
	f.activityDone("w", "r", a)
	go func() {
		time.Sleep(50 * time.Millisecond)
		f.addAT(next)
	}()
	if it := f.awaitATByID(ctx, "w", "r", "a1"); it != next {
		t.Fatalf("after an earlier activity with the same ID ended: got %v, want the attempt", it)
	}
}
