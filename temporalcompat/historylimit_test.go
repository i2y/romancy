package temporalcompat_test

import (
	"errors"
	"strings"
	"testing"
	"time"

	commandpb "go.temporal.io/api/command/v1"
	commonpb "go.temporal.io/api/common/v1"
	enumspb "go.temporal.io/api/enums/v1"
	failurepb "go.temporal.io/api/failure/v1"
	historypb "go.temporal.io/api/history/v1"
	"go.temporal.io/api/serviceerror"
	taskqueuepb "go.temporal.io/api/taskqueue/v1"
	"go.temporal.io/api/workflowservice/v1"
	"go.temporal.io/sdk/client"
	"go.temporal.io/sdk/worker"
	"google.golang.org/protobuf/types/known/durationpb"

	"github.com/i2y/romancy/temporalcompat"
)

const (
	reasonHistoryCount = "Workflow history count exceeds limit."
	reasonHistorySize  = "Workflow history size exceeds limit."
)

// historyCountLimit lets a history have n events.
func historyCountLimit(n int64) func(*temporalcompat.Options) {
	return func(o *temporalcompat.Options) { o.HistoryCountLimitError = n }
}

// requireLimitError fails unless err is the history limit's
// InvalidArgument with reason.
func requireLimitError(t *testing.T, what string, err error, reason string) {
	t.Helper()
	var invalid *serviceerror.InvalidArgument
	if !errors.As(err, &invalid) || invalid.Message != reason {
		t.Fatalf("%s: %v, want InvalidArgument %q", what, err, reason)
	}
}

// requireLimitTerminated fails unless e terminated the run for reason, by
// the history service.
func requireLimitTerminated(t *testing.T, e *historypb.HistoryEvent, reason string) {
	t.Helper()
	a := e.GetWorkflowExecutionTerminatedEventAttributes()
	if a.GetReason() != reason || a.GetIdentity() != "history-service" || a.GetDetails() != nil {
		t.Fatalf("event %d: %v, want a terminate by history-service for %q", e.GetEventId(), a, reason)
	}
}

// startLimited starts a workflow on idleTaskQueue for a hand worker.
func startLimited(t *testing.T, e *env, wfID string) string {
	t.Helper()
	run := startWorkflow(t, e, client.StartWorkflowOptions{ID: wfID, TaskQueue: idleTaskQueue}, "limited-workflow")
	terminateAtEnd(t, e, wfID, run.GetRunID())
	return run.GetRunID()
}

// TestHistoryCountLimitTerminatesOnASignal: as on a Temporal server
// (enforceHistoryCountCheck), a signal to an idle run counts its own event
// and the scheduled event of the task that delivers it; past the limit
// the run is terminated by the history service instead, and the signal
// fails with the reason. A signal while a task is pending waits in the
// mutable state's buffer during the check and counts nothing.
func TestHistoryCountLimitTerminatesOnASignal(t *testing.T) {
	t.Parallel()
	// signalIdle starts a run, signals it while its first task is pending (3
	// events), completes the task (5 events), and signals the idle run.
	signalIdle := func(t *testing.T, limit int64, wfID string) (*env, *handWorker, string, error) {
		e := newEnvWith(t, historyCountLimit(limit), worker.Options{}, func(worker.Registry) {})
		h := newHandWorker(t, e)
		runID := startLimited(t, e, wfID)
		if err := h.signal(wfID, "s"); err != nil {
			t.Fatalf("signal while the task is pending: %v", err)
		}
		if err := h.complete(h.poll(1)); err != nil {
			t.Fatalf("complete: %v", err)
		}
		return e, h, runID, h.signal(wfID, "s")
	}
	t.Run("past the limit", func(t *testing.T) {
		t.Parallel()
		const wfID = "history-count-signal-past"
		e, h, runID, err := signalIdle(t, 6, wfID) // 5 + 2 > 6
		requireLimitError(t, "a signal to the idle run", err, reasonHistoryCount)
		events := collectHistory(t, e.client, wfID, runID)
		requireHistory(t, "after the signal", events, evStarted, evWTSched, evSignaled, evWTStarted, evWTDone, evTerminated)
		requireLimitTerminated(t, events[5], reasonHistoryCount)
		if err := h.signal(wfID, "s"); !isWorkflowCompleted(err) {
			t.Fatalf("a signal after the terminate: %v, want the workflow completed", err)
		}
	})
	t.Run("at the limit", func(t *testing.T) {
		t.Parallel()
		const wfID = "history-count-signal-at"
		e, h, runID, err := signalIdle(t, 7, wfID) // 5 + 2 = 7
		if err != nil {
			t.Fatalf("a signal that takes the idle run to the limit: %v", err)
		}
		if err := h.signal(wfID, "s"); err != nil { // 7 + 0: the task is pending
			t.Fatalf("a signal while the task is pending at the limit: %v", err)
		}
		requireLimitError(t, "a signal past the limit", h.signal(wfID, "s"), reasonHistoryCount) // 8 > 7
		events := collectHistory(t, e.client, wfID, runID)
		requireHistory(t, "after the signals", events, evStarted, evWTSched, evSignaled, evWTStarted, evWTDone,
			evSignaled, evWTSched, evSignaled, evTerminated)
		requireLimitTerminated(t, events[8], reasonHistoryCount)
	})
}

// isWorkflowCompleted reports whether err is a Temporal server's
// ErrWorkflowCompleted.
func isWorkflowCompleted(err error) bool {
	var notFound *serviceerror.NotFound
	return errors.As(err, &notFound) && strings.Contains(notFound.Message, "already completed")
}

// TestHistoryCountLimitTerminatesOnACompletion: a workflow task's
// completion counts its completed event and the events of its commands;
// past the limit the server discards the completion, fails the task with
// FORCE_CLOSE_COMMAND and terminates the run, and the worker hears the
// reason.
func TestHistoryCountLimitTerminatesOnACompletion(t *testing.T) {
	t.Parallel()
	e := newEnvWith(t, historyCountLimit(5), worker.Options{}, func(worker.Registry) {})
	h := newHandWorker(t, e)
	const wfID = "history-count-completion"
	runID := startLimited(t, e, wfID)
	err := h.complete(h.poll(1), scheduleActivityCommand("a1", nil), scheduleActivityCommand("a2", nil))
	requireLimitError(t, "the completion", err, reasonHistoryCount)
	events := collectHistory(t, e.client, wfID, runID)
	requireHistory(t, "after the completion", events, evStarted, evWTSched, evWTStarted, evWTFailed, evTerminated)
	requireForceClosed(t, events[3], 2, 3)
	requireLimitTerminated(t, events[4], reasonHistoryCount)
}

// TestHistoryCountLimitCountsWhatTheCompletionDelivers: the inputs that
// came while the worker had the task are numbered when the completion
// schedules the task that delivers them (AddWorkflowTaskScheduledEvent
// flushes the buffer), and count with it; the terminate writes them after
// the task's failure.
func TestHistoryCountLimitCountsWhatTheCompletionDelivers(t *testing.T) {
	t.Parallel()
	e := newEnvWith(t, historyCountLimit(6), worker.Options{}, func(worker.Registry) {})
	h := newHandWorker(t, e)
	const wfID = "history-count-delivers"
	runID := startLimited(t, e, wfID)
	wt := h.poll(1)
	if err := h.signal(wfID, "s"); err != nil {
		t.Fatalf("signal while the worker has the task: %v", err)
	}
	// 4 completed, 5 scheduled: 5 events, then the signal and a task.
	requireLimitError(t, "the completion", h.complete(wt, scheduleActivityCommand("a1", nil)), reasonHistoryCount)
	events := collectHistory(t, e.client, wfID, runID)
	requireHistory(t, "after the completion", events, evStarted, evWTSched, evWTStarted, evWTFailed, evSignaled, evTerminated)
	requireForceClosed(t, events[3], 2, 3)
	requireLimitTerminated(t, events[5], reasonHistoryCount)
}

// TestHistoryCountLimitTerminatesOnATaskFailure: the failure of a first
// attempt counts its event; past the limit the failure is discarded for
// the server's FORCE_CLOSE_COMMAND failure and the terminate.
func TestHistoryCountLimitTerminatesOnATaskFailure(t *testing.T) {
	t.Parallel()
	e := newEnvWith(t, historyCountLimit(3), worker.Options{}, func(worker.Registry) {})
	h := newHandWorker(t, e)
	const wfID = "history-count-failure"
	runID := startLimited(t, e, wfID)
	_, err := h.ws.RespondWorkflowTaskFailed(h.ctx, &workflowservice.RespondWorkflowTaskFailedRequest{
		Namespace: temporalcompat.Namespace, TaskToken: h.poll(1).GetTaskToken(), Identity: handIdentity,
		Cause: enumspb.WORKFLOW_TASK_FAILED_CAUSE_WORKFLOW_WORKER_UNHANDLED_FAILURE, Failure: &failurepb.Failure{Message: "panic"},
	})
	requireLimitError(t, "the failure", err, reasonHistoryCount)
	events := collectHistory(t, e.client, wfID, runID)
	requireHistory(t, "after the failure", events, evStarted, evWTSched, evWTStarted, evWTFailed, evTerminated)
	requireForceClosed(t, events[3], 2, 3)
	requireLimitTerminated(t, events[4], reasonHistoryCount)
}

// retriedActivityCommand schedules an activity that retries after 10ms.
func retriedActivityCommand(id string) *commandpb.Command {
	c := scheduleActivityCommand(id, nil)
	c.GetScheduleActivityTaskCommandAttributes().RetryPolicy = &commonpb.RetryPolicy{
		InitialInterval: durationpb.New(10 * time.Millisecond), BackoffCoefficient: 1,
	}
	return c
}

// TestHistoryCountLimitTerminatesOnAnActivityOutcome: an attempt that
// ends the activity of an idle run counts its started and closing events
// and the scheduled event of the task that delivers them, and one the
// activity retries counts nothing; past the limit the run is terminated and
// the worker hears the reason.
func TestHistoryCountLimitTerminatesOnAnActivityOutcome(t *testing.T) {
	t.Parallel()
	e := newEnvWith(t, historyCountLimit(7), worker.Options{}, func(worker.Registry) {})
	h := newHandWorker(t, e)
	const wfID = "history-count-activity"
	runID := startLimited(t, e, wfID)
	if err := h.complete(h.poll(1), retriedActivityCommand("a1")); err != nil { // 5 events
		t.Fatalf("complete: %v", err)
	}
	_, err := h.ws.RespondActivityTaskFailed(h.ctx, &workflowservice.RespondActivityTaskFailedRequest{
		Namespace: temporalcompat.Namespace, TaskToken: h.pollActivity(1).GetTaskToken(), Identity: handIdentity,
		Failure: &failurepb.Failure{Message: "retry me", FailureInfo: &failurepb.Failure_ApplicationFailureInfo{
			ApplicationFailureInfo: &failurepb.ApplicationFailureInfo{Type: "retryable"},
		}},
	})
	if err != nil {
		t.Fatalf("a failure the activity retries: %v", err)
	}
	_, err = h.ws.RespondActivityTaskCompleted(h.ctx, &workflowservice.RespondActivityTaskCompletedRequest{
		Namespace: temporalcompat.Namespace, TaskToken: h.pollActivity(2).GetTaskToken(), Identity: handIdentity,
	}) // 5 + 3 > 7
	requireLimitError(t, "the completion of the activity", err, reasonHistoryCount)
	events := collectHistory(t, e.client, wfID, runID)
	requireHistory(t, "after the activity", events, evStarted, evWTSched, evWTStarted, evWTDone, evATSched, evTerminated)
	requireLimitTerminated(t, events[5], reasonHistoryCount)
}

// TestHistorySizeLimitTerminatesOnAHeartbeat: as on a Temporal server
// (enforceHistorySizeCheck), the size is what the server persisted before
// the change: a large signal to the run whose activity runs is written,
// and the activity's next heartbeat terminates the run.
func TestHistorySizeLimitTerminatesOnAHeartbeat(t *testing.T) {
	t.Parallel()
	e := newEnvWith(t, func(o *temporalcompat.Options) { o.HistorySizeLimitError = 2500 }, worker.Options{}, func(worker.Registry) {})
	h := newHandWorker(t, e)
	const wfID = "history-size-heartbeat"
	runID := startLimited(t, e, wfID)
	if err := h.complete(h.poll(1), scheduleActivityCommand("a1", nil)); err != nil {
		t.Fatalf("complete: %v", err)
	}
	at := h.pollActivity(1)
	if err := e.client.SignalWorkflow(h.ctx, wfID, runID, "s", strings.Repeat("x", 3000)); err != nil {
		t.Fatalf("a large signal under the limit: %v", err)
	}
	_, err := h.ws.RecordActivityTaskHeartbeat(h.ctx, &workflowservice.RecordActivityTaskHeartbeatRequest{
		Namespace: temporalcompat.Namespace, TaskToken: at.GetTaskToken(), Identity: handIdentity,
	})
	requireLimitError(t, "the heartbeat", err, reasonHistorySize)
	events := collectHistory(t, e.client, wfID, runID)
	requireHistory(t, "after the heartbeat", events, evStarted, evWTSched, evWTStarted, evWTDone, evATSched, evSignaled, evWTSched, evTerminated)
	requireLimitTerminated(t, events[7], reasonHistorySize)
}

// TestHistorySizeLimitTerminatesOnACompletion: the size a completion is
// checked on has the events the server persisted before it, the task's
// started event among them: the poll of a worker with a long identity
// takes the run past the limit, and the completion terminates the run.
func TestHistorySizeLimitTerminatesOnACompletion(t *testing.T) {
	t.Parallel()
	const limit = 2500
	e := newEnvWith(t, func(o *temporalcompat.Options) { o.HistorySizeLimitError = limit }, worker.Options{}, func(worker.Registry) {})
	h := newHandWorker(t, e)
	const wfID = "history-size-completion"
	run := startWorkflow(t, e, client.StartWorkflowOptions{ID: wfID, TaskQueue: idleTaskQueue}, "limited-workflow", strings.Repeat("x", 1800))
	terminateAtEnd(t, e, wfID, run.GetRunID())
	if size := historyBytes(collectHistory(t, e.client, wfID, run.GetRunID())); size > limit-200 {
		t.Fatalf("the history before the poll has %d bytes, want well under %d", size, limit)
	}
	wt, err := h.ws.PollWorkflowTaskQueue(h.ctx, &workflowservice.PollWorkflowTaskQueueRequest{
		Namespace: temporalcompat.Namespace, TaskQueue: &taskqueuepb.TaskQueue{Name: idleTaskQueue}, Identity: strings.Repeat("w", 900),
	})
	if err != nil || len(wt.GetTaskToken()) == 0 {
		t.Fatalf("poll: %v, %v", wt, err)
	}
	if size := historyBytes(collectHistory(t, e.client, wfID, run.GetRunID())); size <= limit {
		t.Fatalf("the history after the poll has %d bytes, want over %d", size, limit)
	}
	requireLimitError(t, "the completion", h.complete(wt), reasonHistorySize)
	events := collectHistory(t, e.client, wfID, run.GetRunID())
	requireHistory(t, "after the completion", events, evStarted, evWTSched, evWTStarted, evWTFailed, evTerminated)
	requireForceClosed(t, events[3], 2, 3)
	requireLimitTerminated(t, events[4], reasonHistorySize)
}

// TestHistoryCountLimitLeavesOutATransientTask: the events of a retried
// workflow task that no worker has taken are not in the history the
// server checks (it writes them when the task starts), and the inputs
// that come meanwhile are: the signal at the limit is taken, the one past
// it terminates the run, which writes the inputs and no task.
func TestHistoryCountLimitLeavesOutATransientTask(t *testing.T) {
	t.Parallel()
	e := newEnvWith(t, historyCountLimit(4), worker.Options{}, func(worker.Registry) {})
	h := newHandWorker(t, e)
	const wfID = "history-count-transient"
	runID := startLimited(t, e, wfID)
	h.fail(h.poll(1))                           // 4 events, attempt 2 waits
	if err := h.signal(wfID, "s"); err != nil { // 4 + 0
		t.Fatalf("a signal at the limit while the retry waits: %v", err)
	}
	requireLimitError(t, "a signal past the limit", h.signal(wfID, "s"), reasonHistoryCount)
	events := collectHistory(t, e.client, wfID, runID)
	requireHistory(t, "after the signals", events, evStarted, evWTSched, evWTStarted, evWTFailed, evSignaled, evTerminated)
	requireLimitTerminated(t, events[5], reasonHistoryCount)
}

// TestHistoryCountLimitTerminatesOnACancelOrASignalWithStart: a cancel
// request and a signal-with-start of an idle run count their event and the
// scheduled event of the task that delivers it, as a signal does.
func TestHistoryCountLimitTerminatesOnACancelOrASignalWithStart(t *testing.T) {
	t.Parallel()
	e := newEnvWith(t, historyCountLimit(5), worker.Options{}, func(worker.Registry) {})
	h := newHandWorker(t, e)
	idle := func(wfID string) string { // 4 events
		t.Helper()
		runID := startLimited(t, e, wfID)
		if err := h.complete(h.poll(1)); err != nil {
			t.Fatalf("complete: %v", err)
		}
		return runID
	}
	requireTerminated := func(what, wfID, runID string, err error) {
		t.Helper()
		requireLimitError(t, what, err, reasonHistoryCount) // 4 + 2 > 5
		events := collectHistory(t, e.client, wfID, runID)
		requireHistory(t, "after the "+what, events, evStarted, evWTSched, evWTStarted, evWTDone, evTerminated)
		requireLimitTerminated(t, events[4], reasonHistoryCount)
	}

	const cancelID = "history-count-cancel"
	runID := idle(cancelID)
	_, err := h.ws.RequestCancelWorkflowExecution(h.ctx, &workflowservice.RequestCancelWorkflowExecutionRequest{
		Namespace: temporalcompat.Namespace, WorkflowExecution: &commonpb.WorkflowExecution{WorkflowId: cancelID},
		Identity: handIdentity, RequestId: "cancel-request",
	})
	requireTerminated("cancel request", cancelID, runID, err)

	const swsID = "history-count-signal-with-start"
	runID = idle(swsID)
	_, err = h.ws.SignalWithStartWorkflowExecution(h.ctx, &workflowservice.SignalWithStartWorkflowExecutionRequest{
		Namespace: temporalcompat.Namespace, WorkflowId: swsID, WorkflowType: &commonpb.WorkflowType{Name: "limited-workflow"},
		TaskQueue: &taskqueuepb.TaskQueue{Name: idleTaskQueue}, SignalName: "s", Identity: handIdentity, RequestId: "sws-request",
	})
	requireTerminated("signal-with-start", swsID, runID, err)
}

// TestHistoryCountLimitTerminatesOnAnOutcomeByID: an activity's outcome
// sent by its ID counts as one sent with the task token.
func TestHistoryCountLimitTerminatesOnAnOutcomeByID(t *testing.T) {
	t.Parallel()
	e := newEnvWith(t, historyCountLimit(7), worker.Options{}, func(worker.Registry) {})
	h := newHandWorker(t, e)
	const wfID = "history-count-by-id"
	runID := startLimited(t, e, wfID)
	if err := h.complete(h.poll(1), scheduleActivityCommand("a1", nil)); err != nil { // 5 events
		t.Fatalf("complete: %v", err)
	}
	h.pollActivity(1)
	_, err := h.ws.RespondActivityTaskCompletedById(h.ctx, &workflowservice.RespondActivityTaskCompletedByIdRequest{
		Namespace: temporalcompat.Namespace, WorkflowId: wfID, ActivityId: "a1", Identity: handIdentity,
	}) // 5 + 3 > 7
	requireLimitError(t, "the completion by ID", err, reasonHistoryCount)
	events := collectHistory(t, e.client, wfID, runID)
	requireHistory(t, "after the activity", events, evStarted, evWTSched, evWTStarted, evWTDone, evATSched, evTerminated)
	requireLimitTerminated(t, events[5], reasonHistoryCount)
}

// TestHistoryCountLimitCountsWhatARetryFailureFlushes: the failure of a
// transient attempt writes no event, but the inputs that came while the
// worker had it are flushed by the scheduled event of the next task, which
// is then a normal attempt 1: the server counts both, and past the limit
// terminates the run instead, writing the inputs.
func TestHistoryCountLimitCountsWhatARetryFailureFlushes(t *testing.T) {
	t.Parallel()
	e := newEnvWith(t, historyCountLimit(5), worker.Options{}, func(worker.Registry) {})
	h := newHandWorker(t, e)
	const wfID = "history-count-retry-failure"
	runID := startLimited(t, e, wfID)
	h.fail(h.poll(1)) // 4 events
	wt := h.poll(2)
	if err := h.signal(wfID, "s"); err != nil { // buffered: 4 + 0
		t.Fatalf("signal while the worker has the retry: %v", err)
	}
	_, err := h.ws.RespondWorkflowTaskFailed(h.ctx, &workflowservice.RespondWorkflowTaskFailedRequest{
		Namespace: temporalcompat.Namespace, TaskToken: wt.GetTaskToken(), Identity: handIdentity,
		Cause: enumspb.WORKFLOW_TASK_FAILED_CAUSE_WORKFLOW_WORKER_UNHANDLED_FAILURE, Failure: &failurepb.Failure{Message: "panic"},
	}) // 4 + the signal + the next task's scheduled event > 5
	requireLimitError(t, "the failure of the retry", err, reasonHistoryCount)
	events := collectHistory(t, e.client, wfID, runID)
	requireHistory(t, "after the failure", events, evStarted, evWTSched, evWTStarted, evWTFailed, evSignaled, evTerminated)
	requireLimitTerminated(t, events[5], reasonHistoryCount)
}

// TestHistoryCountLimitLeavesOutATransientFailure: the failure of a
// transient attempt with no inputs writes nothing, and the run at the limit
// goes on to the next attempt.
func TestHistoryCountLimitLeavesOutATransientFailure(t *testing.T) {
	t.Parallel()
	e := newEnvWith(t, historyCountLimit(4), worker.Options{}, func(worker.Registry) {})
	h := newHandWorker(t, e)
	const wfID = "history-count-transient-failure"
	runID := startLimited(t, e, wfID)
	h.fail(h.poll(1)) // 4 events
	h.fail(h.poll(2)) // 4 + 0
	h.poll(3)
	requireHistory(t, "after the retries", collectHistory(t, e.client, wfID, runID), evStarted, evWTSched, evWTStarted, evWTFailed)
}

// TestHistoryCountLimitTerminatesOnARefusedCompletion: a completion whose
// command the server refuses fails the task, and that failure past the
// limit terminates the run: the worker hears the limit's reason instead of
// the refusal.
func TestHistoryCountLimitTerminatesOnARefusedCompletion(t *testing.T) {
	t.Parallel()
	e := newEnvWith(t, historyCountLimit(3), worker.Options{}, func(worker.Registry) {})
	h := newHandWorker(t, e)
	const wfID = "history-count-refused"
	runID := startLimited(t, e, wfID)
	bad := scheduleActivityCommand("a1", nil)
	bad.GetScheduleActivityTaskCommandAttributes().ActivityType = nil
	requireLimitError(t, "the refused completion", h.complete(h.poll(1), bad), reasonHistoryCount) // 3 + 1 > 3
	events := collectHistory(t, e.client, wfID, runID)
	requireHistory(t, "after the completion", events, evStarted, evWTSched, evWTStarted, evWTFailed, evTerminated)
	requireForceClosed(t, events[3], 2, 3)
	requireLimitTerminated(t, events[4], reasonHistoryCount)
}
