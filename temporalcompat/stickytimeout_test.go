package temporalcompat_test

import (
	"context"
	"testing"
	"time"

	enumspb "go.temporal.io/api/enums/v1"
	historypb "go.temporal.io/api/history/v1"
	taskqueuepb "go.temporal.io/api/taskqueue/v1"
	"go.temporal.io/api/workflowservice/v1"
	"go.temporal.io/sdk/client"
	"go.temporal.io/sdk/worker"
	"google.golang.org/protobuf/types/known/durationpb"

	"github.com/i2y/romancy/temporalcompat"
)

// completeSticky completes a workflow task asking for a sticky queue with
// the given schedule-to-start timeout.
func (h *handWorker) completeSticky(wt *workflowservice.PollWorkflowTaskQueueResponse, sticky string, timeout time.Duration) {
	h.t.Helper()
	if _, err := h.ws.RespondWorkflowTaskCompleted(h.ctx, &workflowservice.RespondWorkflowTaskCompletedRequest{
		Namespace: temporalcompat.Namespace, TaskToken: wt.GetTaskToken(), Identity: handIdentity,
		StickyAttributes: &taskqueuepb.StickyExecutionAttributes{
			WorkerTaskQueue:        &taskqueuepb.TaskQueue{Name: sticky, Kind: enumspb.TASK_QUEUE_KIND_STICKY, NormalName: idleTaskQueue},
			ScheduleToStartTimeout: durationpb.New(timeout),
		},
	}); err != nil {
		h.t.Fatalf("complete the task with a sticky queue: %v", err)
	}
}

// pollNothing polls a queue for the shortest while a Temporal server takes
// (MinLongPollTimeout, and it answers a second before the deadline) and
// fails if it gets a task.
func (h *handWorker) pollNothing(queue string, kind enumspb.TaskQueueKind) {
	h.t.Helper()
	ctx, cancel := context.WithTimeout(h.ctx, 2100*time.Millisecond)
	defer cancel()
	wt, err := h.ws.PollWorkflowTaskQueue(ctx, &workflowservice.PollWorkflowTaskQueueRequest{
		Namespace: temporalcompat.Namespace, TaskQueue: &taskqueuepb.TaskQueue{Name: queue, Kind: kind}, Identity: handIdentity,
	})
	if err != nil {
		h.t.Fatalf("a poll of %s: %v", queue, err)
	}
	if len(wt.GetTaskToken()) > 0 {
		h.t.Fatalf("a poll of %s got a task: %s", queue, compact(wt.GetHistory().GetEvents()))
	}
}

func requireScheduleToStartTimeout(t *testing.T, e *historypb.HistoryEvent, sched int64) {
	t.Helper()
	a := e.GetWorkflowTaskTimedOutEventAttributes()
	if a.GetTimeoutType() != enumspb.TIMEOUT_TYPE_SCHEDULE_TO_START || a.GetScheduledEventId() != sched || a.GetStartedEventId() != 0 {
		t.Fatalf("timeout %v for scheduled %d started %d, want SCHEDULE_TO_START for %d, not started",
			a.GetTimeoutType(), a.GetScheduledEventId(), a.GetStartedEventId(), sched)
	}
}

func requireQueue(t *testing.T, e *historypb.HistoryEvent, name string, kind enumspb.TaskQueueKind) {
	t.Helper()
	if tq := e.GetWorkflowTaskScheduledEventAttributes().GetTaskQueue(); tq.GetName() != name || tq.GetKind() != kind {
		t.Fatalf("event %d is scheduled on %v, want %s (%v)", e.GetEventId(), tq, name, kind)
	}
}

// TestStickyTaskTimesOutWhenNotStarted is the Temporal server's
// TestStickyTimeout_NonTransientWorkflowTask: a task for a sticky queue
// that nobody polls goes to the normal queue at once, and when no worker
// starts it in the sticky schedule-to-start timeout it times out
// (SCHEDULE_TO_START, not an attempt); a new task goes to the normal queue.
func TestStickyTaskTimesOutWhenNotStarted(t *testing.T) {
	t.Parallel()
	e := newEnv(t, func(worker.Registry) {})
	h := newHandWorker(t, e)
	const wfID, sticky = "sticky-s2s", "hand-sticky-s2s"
	run := startWorkflow(t, e, client.StartWorkflowOptions{ID: wfID, TaskQueue: idleTaskQueue}, "sticky-workflow")
	terminateAtEnd(t, e, wfID, run.GetRunID())
	h.completeSticky(h.poll(1), sticky, time.Second)
	if err := h.signal(wfID, "s"); err != nil {
		t.Fatalf("signal: %v", err)
	}
	waitForCondition(t, "the task times out", 5*time.Second, func() (bool, error) {
		return len(collectHistory(t, e.client, wfID, run.GetRunID())) == 8, nil
	})
	events := collectHistory(t, e.client, wfID, run.GetRunID())
	requireHistory(t, "after the timeout", events, evStarted, evWTSched, evWTStarted, evWTDone, evSignaled, evWTSched, evWTTimeout, evWTSched)
	requireQueue(t, events[5], sticky, enumspb.TASK_QUEUE_KIND_STICKY)
	requireScheduleToStartTimeout(t, events[6], 6)
	requireQueue(t, events[7], idleTaskQueue, enumspb.TASK_QUEUE_KIND_NORMAL)
	if got := events[6].GetEventTime().AsTime().Sub(events[5].GetEventTime().AsTime()); got < time.Second {
		t.Fatalf("timed out %v after it was scheduled, want the sticky timeout of 1s", got)
	}
	wt := h.poll(1)
	requireHistory(t, "the next task", wt.GetHistory().GetEvents(),
		evStarted, evWTSched, evWTStarted, evWTDone, evSignaled, evWTSched, evWTTimeout, evWTSched, evWTStarted)
}

// TestStickyTaskWaitsForItsWorker: a task for a sticky queue whose worker
// polled it in the last 10s waits there, as on a Temporal server: a poll of
// the normal queue does not get it, and it times out when the worker does
// not come back.
func TestStickyTaskWaitsForItsWorker(t *testing.T) {
	t.Parallel()
	e := newEnv(t, func(worker.Registry) {})
	h := newHandWorker(t, e)
	const wfID, sticky = "sticky-waits", "hand-sticky-waits"
	run := startWorkflow(t, e, client.StartWorkflowOptions{ID: wfID, TaskQueue: idleTaskQueue}, "sticky-workflow")
	terminateAtEnd(t, e, wfID, run.GetRunID())
	h.completeSticky(h.poll(1), sticky, 2*time.Second)
	h.pollNothing(sticky, enumspb.TASK_QUEUE_KIND_STICKY) // the sticky worker is there
	if err := h.signal(wfID, "s"); err != nil {
		t.Fatalf("signal: %v", err)
	}
	h.pollNothing(idleTaskQueue, enumspb.TASK_QUEUE_KIND_NORMAL)
	waitForCondition(t, "the task times out", 5*time.Second, func() (bool, error) {
		return len(collectHistory(t, e.client, wfID, run.GetRunID())) == 8, nil
	})
	events := collectHistory(t, e.client, wfID, run.GetRunID())
	requireScheduleToStartTimeout(t, events[6], 6)
	requireQueue(t, events[7], idleTaskQueue, enumspb.TASK_QUEUE_KIND_NORMAL)
	h.poll(1)
}

// TestSpeculativeTaskTimesOutWhenNotStarted: as on a Temporal server, a
// speculative task that no worker starts in 5s times out: its scheduled
// event is written, then the timeout, and a normal task delivers the
// update.
func TestSpeculativeTaskTimesOutWhenNotStarted(t *testing.T) {
	t.Parallel()
	e := newEnv(t, func(worker.Registry) {})
	h := newHandWorker(t, e)
	const wfID = "speculative-s2s"
	runID := speculativeTask(t, e, h, wfID)
	waitForCondition(t, "the task times out", 8*time.Second, func() (bool, error) {
		return len(collectHistory(t, e.client, wfID, runID)) == 7, nil
	})
	events := collectHistory(t, e.client, wfID, runID)
	requireHistory(t, "after the timeout", events, evStarted, evWTSched, evWTStarted, evWTDone, evWTSched, evWTTimeout, evWTSched)
	requireScheduleToStartTimeout(t, events[5], 5)
	wt := h.poll(1)
	if len(wt.GetMessages()) != 1 {
		t.Fatalf("the next task delivers %d messages, want the update", len(wt.GetMessages()))
	}
}
