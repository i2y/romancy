package temporalcompat_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"go.temporal.io/api/serviceerror"
	taskqueuepb "go.temporal.io/api/taskqueue/v1"
	"go.temporal.io/api/workflowservice/v1"
	"go.temporal.io/sdk/worker"

	"github.com/i2y/romancy/temporalcompat"
)

// TestLongPollDeadline: as on a Temporal server, a long poll needs a
// deadline, at least 2s away (common.ValidateLongPollContextTimeout), and
// answers empty a second before it (the matching service's
// returnEmptyTaskTimeBudget), so that a task never goes to a poller that
// gives up before the answer reaches it, or after a minute
// (matching.longPollExpirationInterval), not the 20 seconds of a history
// long poll.
func TestLongPollDeadline(t *testing.T) {
	t.Parallel()
	e := newEnv(t, func(worker.Registry) {})
	ws := rawService(t, e)
	tq := &taskqueuepb.TaskQueue{Name: idleTaskQueue}
	for name, poll := range map[string]func(context.Context) (bool, error){
		"workflow": func(ctx context.Context) (bool, error) {
			r, err := ws.PollWorkflowTaskQueue(ctx, &workflowservice.PollWorkflowTaskQueueRequest{Namespace: temporalcompat.Namespace, TaskQueue: tq, Identity: "poller"})
			return len(r.GetTaskToken()) > 0, asServiceError(err)
		},
		"activity": func(ctx context.Context) (bool, error) {
			r, err := ws.PollActivityTaskQueue(ctx, &workflowservice.PollActivityTaskQueueRequest{Namespace: temporalcompat.Namespace, TaskQueue: tq, Identity: "poller"})
			return len(r.GetTaskToken()) > 0, asServiceError(err)
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			var invalid *serviceerror.InvalidArgument
			if _, err := poll(context.Background()); !errors.As(err, &invalid) || invalid.Message != "Context timeout is not set." {
				t.Fatalf("a poll with no deadline: %v; want InvalidArgument %q", err, "Context timeout is not set.")
			}
			ctx, cancel := context.WithTimeout(context.Background(), 1500*time.Millisecond)
			_, err := poll(ctx)
			cancel()
			var precondition *serviceerror.FailedPrecondition
			if !errors.As(err, &precondition) || precondition.Message != "Context timeout is too short." {
				t.Fatalf("a poll with 1.5s left: %v; want FailedPrecondition %q", err, "Context timeout is too short.")
			}
			ctx, cancel = context.WithTimeout(context.Background(), 3*time.Second)
			start := time.Now()
			got, err := poll(ctx)
			took := time.Since(start)
			cancel()
			if err != nil || got || took < 1800*time.Millisecond || took > 2700*time.Millisecond {
				t.Fatalf("a poll with 3s left: task %v, %v after %v; want no task and no error after about 2s", got, err, took)
			}
			ctx, cancel = context.WithTimeout(context.Background(), 25*time.Second)
			start = time.Now()
			got, err = poll(ctx)
			took = time.Since(start)
			cancel()
			if err != nil || got || took < 23500*time.Millisecond || took > 24700*time.Millisecond {
				t.Fatalf("a poll with 25s left: task %v, %v after %v; want no task and no error after about 24s", got, err, took)
			}
		})
	}
}
