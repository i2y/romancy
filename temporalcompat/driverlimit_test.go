package temporalcompat_test

import (
	"context"
	"strings"
	"testing"
	"time"

	commandpb "go.temporal.io/api/command/v1"
	commonpb "go.temporal.io/api/common/v1"
	enumspb "go.temporal.io/api/enums/v1"
	historypb "go.temporal.io/api/history/v1"
	taskqueuepb "go.temporal.io/api/taskqueue/v1"
	"go.temporal.io/api/workflowservice/v1"
	"go.temporal.io/sdk/client"
	"go.temporal.io/sdk/worker"
	"google.golang.org/protobuf/types/known/durationpb"

	"github.com/i2y/romancy/temporalcompat"
)

// timerCommand starts a timer that fires after d.
func timerCommand(id string, d time.Duration) *commandpb.Command {
	c := startTimerCommand(id)
	c.GetStartTimerCommandAttributes().StartToFireTimeout = durationpb.New(d)
	return c
}

// pollNoActivity polls the activity queue for the shortest while a Temporal
// server takes, and fails if it gets a task.
func (h *handWorker) pollNoActivity() {
	h.t.Helper()
	ctx, cancel := context.WithTimeout(h.ctx, 2100*time.Millisecond)
	defer cancel()
	at, err := h.ws.PollActivityTaskQueue(ctx, &workflowservice.PollActivityTaskQueueRequest{
		Namespace: temporalcompat.Namespace, TaskQueue: &taskqueuepb.TaskQueue{Name: idleTaskQueue}, Identity: handIdentity,
	})
	if err != nil {
		h.t.Fatalf("an activity poll: %v", err)
	}
	if len(at.GetTaskToken()) > 0 {
		h.t.Fatalf("an activity poll got the task of %s", at.GetActivityId())
	}
}

// terminatedHistory waits for the run of wfID to be terminated and is its
// history.
func terminatedHistory(t *testing.T, e *env, wfID, runID string) []*historypb.HistoryEvent {
	t.Helper()
	waitForStatus(t, e, wfID, enumspb.WORKFLOW_EXECUTION_STATUS_TERMINATED)
	return collectHistory(t, e.client, wfID, runID)
}

// TestHistoryCountLimitTerminatesOnATimeoutOfAnIdleRun: as on a Temporal
// server, whose timer queue changes the run through the same check as a
// request (UpdateWorkflowExecutionAsActive), a timer that fires and an
// activity that times out while the run waits with no workflow task count
// their event and the scheduled event of the task that delivers it; past
// the limit the change is discarded and the run is terminated by the
// history service.
func TestHistoryCountLimitTerminatesOnATimeoutOfAnIdleRun(t *testing.T) {
	t.Parallel()
	timedOutActivity := scheduleActivityCommand("a1", nil)
	timedOutActivity.GetScheduleActivityTaskCommandAttributes().ScheduleToStartTimeout = durationpb.New(200 * time.Millisecond)
	for _, tc := range []struct {
		name    string
		command *commandpb.Command
		wrote   enumspb.EventType
	}{
		{"a timer", timerCommand("t1", 100*time.Millisecond), evTimer},
		{"an activity", timedOutActivity, evATSched},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			e := newEnvWith(t, historyCountLimit(6), worker.Options{}, func(worker.Registry) {})
			h := newHandWorker(t, e)
			wfID := "history-count-idle-" + strings.ReplaceAll(tc.name, " ", "-")
			runID := startLimited(t, e, wfID)
			if err := h.complete(h.poll(1), tc.command); err != nil { // 5 events
				t.Fatalf("complete: %v", err)
			}
			events := terminatedHistory(t, e, wfID, runID) // 5 + 2 > 6
			requireHistory(t, "after the timeout", events, evStarted, evWTSched, evWTStarted, evWTDone, tc.wrote, evTerminated)
			requireLimitTerminated(t, events[5], reasonHistoryCount)
		})
	}
}

// TestHistoryCountLimitTerminatesOnAWorkflowTaskStart: the start of a
// workflow task counts its started event (RecordWorkflowTaskStarted); past
// the limit the run is terminated with the task scheduled, and the poll
// goes on without it (matching drops a task whose start fails).
func TestHistoryCountLimitTerminatesOnAWorkflowTaskStart(t *testing.T) {
	t.Parallel()
	e := newEnvWith(t, historyCountLimit(7), worker.Options{}, func(worker.Registry) {})
	h := newHandWorker(t, e)
	const wfID = "history-count-task-start"
	runID := startLimited(t, e, wfID)
	if err := h.complete(h.poll(1), timerCommand("t1", 100*time.Millisecond)); err != nil { // 5 events
		t.Fatalf("complete: %v", err)
	}
	// The timer fires: 5 + 2 = 7. The task's start: 8 > 7.
	h.pollNothing(idleTaskQueue, enumspb.TASK_QUEUE_KIND_NORMAL)
	events := terminatedHistory(t, e, wfID, runID)
	requireHistory(t, "after the poll", events, evStarted, evWTSched, evWTStarted, evWTDone, evTimer, evFired, evWTSched, evTerminated)
	requireLimitTerminated(t, events[7], reasonHistoryCount)
}

// TestHistoryCountLimitTerminatesOnALateTimer: a timer that fires while a
// workflow task waits for a worker is written as it fires, after the
// check, which counts nothing new; it terminates a run that a signal took
// past the limit in the same way.
func TestHistoryCountLimitTerminatesOnALateTimer(t *testing.T) {
	t.Parallel()
	e := newEnvWith(t, historyCountLimit(7), worker.Options{}, func(worker.Registry) {})
	h := newHandWorker(t, e)
	const wfID = "history-count-late-timer"
	runID := startLimited(t, e, wfID)
	wt := h.poll(1)
	if err := h.signal(wfID, "s"); err != nil { // buffered while the worker has the task
		t.Fatalf("signal while the worker has the task: %v", err)
	}
	// 4 completed, 5 the timer, 6 the signal, 7 the next task.
	if err := h.complete(wt, timerCommand("t1", 500*time.Millisecond)); err != nil {
		t.Fatalf("complete: %v", err)
	}
	if err := h.signal(wfID, "s"); err != nil { // 7 + 0, then written: 8
		t.Fatalf("signal while the task waits: %v", err)
	}
	events := terminatedHistory(t, e, wfID, runID) // the timer: 8 > 7
	requireHistory(t, "after the timer", events, evStarted, evWTSched, evWTStarted, evWTDone, evTimer, evSignaled, evWTSched, evSignaled, evTerminated)
	requireLimitTerminated(t, events[8], reasonHistoryCount)
}

// TestHistoryCountLimitCountsTheInlineNextTask: a completion that asks for
// the next task in its response (ReturnNewWorkflowTask) has it started in
// the same write, before the check: the started event counts too.
func TestHistoryCountLimitCountsTheInlineNextTask(t *testing.T) {
	t.Parallel()
	complete := func(t *testing.T, wfID string, inline bool) (*env, string, error) {
		e := newEnvWith(t, historyCountLimit(6), worker.Options{}, func(worker.Registry) {})
		h := newHandWorker(t, e)
		runID := startLimited(t, e, wfID)
		wt := h.poll(1)
		if err := h.signal(wfID, "s"); err != nil {
			t.Fatalf("signal while the worker has the task: %v", err)
		}
		_, err := h.ws.RespondWorkflowTaskCompleted(h.ctx, &workflowservice.RespondWorkflowTaskCompletedRequest{
			Namespace: temporalcompat.Namespace, TaskToken: wt.GetTaskToken(), Identity: handIdentity, ReturnNewWorkflowTask: inline,
		})
		return e, runID, err
	}
	t.Run("inline", func(t *testing.T) {
		t.Parallel()
		const wfID = "history-count-inline"
		e, runID, err := complete(t, wfID, true) // 4 completed, 5 the signal, 6 scheduled, 7 started: 7 > 6
		requireLimitError(t, "the completion", err, reasonHistoryCount)
		events := collectHistory(t, e.client, wfID, runID)
		requireHistory(t, "after the completion", events, evStarted, evWTSched, evWTStarted, evWTFailed, evSignaled, evTerminated)
		requireForceClosed(t, events[3], 2, 3)
		requireLimitTerminated(t, events[5], reasonHistoryCount)
	})
	t.Run("polled", func(t *testing.T) {
		t.Parallel()
		const wfID = "history-count-not-inline"
		e, runID, err := complete(t, wfID, false) // 6 = 6
		if err != nil {
			t.Fatalf("a completion that takes the run to the limit: %v", err)
		}
		requireHistory(t, "after the completion", collectHistory(t, e.client, wfID, runID),
			evStarted, evWTSched, evWTStarted, evWTDone, evSignaled, evWTSched)
	})
}

// TestHistoryCountLimitTerminatesOnATaskTimeout: a first attempt that times
// out counts its timeout, the inputs that came meanwhile and the task that
// delivers them; past the limit the run is terminated, and the started task
// fails with FORCE_CLOSE_COMMAND first.
func TestHistoryCountLimitTerminatesOnATaskTimeout(t *testing.T) {
	t.Parallel()
	e := newEnvWith(t, historyCountLimit(5), worker.Options{}, func(worker.Registry) {})
	h := newHandWorker(t, e)
	const wfID = "history-count-task-timeout"
	run := startWorkflow(t, e, client.StartWorkflowOptions{ID: wfID, TaskQueue: idleTaskQueue, WorkflowTaskTimeout: time.Second}, "limited-workflow")
	terminateAtEnd(t, e, wfID, run.GetRunID())
	h.poll(1) // which the worker keeps
	if err := h.signal(wfID, "s"); err != nil {
		t.Fatalf("signal while the worker has the task: %v", err)
	}
	// 4 the timeout, 5 the signal, 6 the next task: 6 > 5.
	events := terminatedHistory(t, e, wfID, run.GetRunID())
	requireHistory(t, "after the timeout", events, evStarted, evWTSched, evWTStarted, evWTFailed, evSignaled, evTerminated)
	requireForceClosed(t, events[3], 2, 3)
	requireLimitTerminated(t, events[5], reasonHistoryCount)
}

// TestHistorySizeLimitTerminatesOnAnActivityStart: the start of an activity
// task is a change to the run (RecordActivityTaskStarted), checked on what
// the server persisted before it: the completion that scheduled a large
// activity is written, and the activity's start terminates the run; the
// poll goes on without the task.
func TestHistorySizeLimitTerminatesOnAnActivityStart(t *testing.T) {
	t.Parallel()
	e := newEnvWith(t, func(o *temporalcompat.Options) { o.HistorySizeLimitError = 2500 }, worker.Options{}, func(worker.Registry) {})
	h := newHandWorker(t, e)
	const wfID = "history-size-activity-start"
	runID := startLimited(t, e, wfID)
	big := &commonpb.Payloads{Payloads: []*commonpb.Payload{{Data: make([]byte, 3000)}}}
	if err := h.complete(h.poll(1), scheduleActivityCommand("a1", big)); err != nil {
		t.Fatalf("complete: %v", err)
	}
	h.pollNoActivity()
	events := terminatedHistory(t, e, wfID, runID)
	requireHistory(t, "after the activity poll", events, evStarted, evWTSched, evWTStarted, evWTDone, evATSched, evTerminated)
	requireLimitTerminated(t, events[5], reasonHistorySize)
}
