package temporalcompat_test

import (
	"testing"
	"time"

	enumspb "go.temporal.io/api/enums/v1"
	historypb "go.temporal.io/api/history/v1"
	"go.temporal.io/sdk/client"
	"go.temporal.io/sdk/worker"
)

const evTimedOut = enumspb.EVENT_TYPE_WORKFLOW_EXECUTION_TIMED_OUT

// waitClosed waits for a run's history to end with a close event and
// returns it.
func waitClosed(t *testing.T, e *env, wfID, runID string) []*historypb.HistoryEvent {
	t.Helper()
	var events []*historypb.HistoryEvent
	waitForCondition(t, "the run closes", 10*time.Second, func() (bool, error) {
		events = collectHistory(t, e.client, wfID, runID)
		last := events[len(events)-1].GetEventType()
		return last == evTimedOut || last == enumspb.EVENT_TYPE_WORKFLOW_EXECUTION_TERMINATED, nil
	})
	return events
}

func requireForceClosed(t *testing.T, e *historypb.HistoryEvent, sched, started int64) {
	t.Helper()
	a := e.GetWorkflowTaskFailedEventAttributes()
	if a.GetCause() != enumspb.WORKFLOW_TASK_FAILED_CAUSE_FORCE_CLOSE_COMMAND || a.GetIdentity() != "history-service" ||
		a.GetScheduledEventId() != sched || a.GetStartedEventId() != started || a.GetFailure() != nil {
		t.Fatalf("event %d: %v, want a FORCE_CLOSE_COMMAND failure by history-service of task %d/%d", e.GetEventId(), a, sched, started)
	}
}

// TestRunTimeoutKeepsAnUntakenTask: as on a Temporal server, a run that
// times out while its task waits for a worker keeps the task's scheduled
// event and writes no started event.
func TestRunTimeoutKeepsAnUntakenTask(t *testing.T) {
	t.Parallel()
	e := newEnv(t, func(worker.Registry) {})
	const wfID = "timeout-untaken"
	run := startWorkflow(t, e, client.StartWorkflowOptions{ID: wfID, TaskQueue: idleTaskQueue, WorkflowRunTimeout: time.Second}, "timeout-workflow")
	requireHistory(t, "after the timeout", waitClosed(t, e, wfID, run.GetRunID()), evStarted, evWTSched, evTimedOut)
}

// TestRunTimeoutFailsAStartedTask: as on a Temporal server
// (TimeoutWorkflow), a run that times out while a worker has its task
// fails the task (FORCE_CLOSE_COMMAND) and writes the inputs that waited
// for it before the timeout.
func TestRunTimeoutFailsAStartedTask(t *testing.T) {
	t.Parallel()
	e := newEnv(t, func(worker.Registry) {})
	h := newHandWorker(t, e)
	const wfID = "timeout-started"
	run := startWorkflow(t, e, client.StartWorkflowOptions{
		ID: wfID, TaskQueue: idleTaskQueue, WorkflowRunTimeout: 1500 * time.Millisecond, WorkflowTaskTimeout: 10 * time.Second,
	}, "timeout-workflow")
	h.poll(1)
	if err := h.signal(wfID, "s"); err != nil {
		t.Fatalf("signal: %v", err)
	}
	events := waitClosed(t, e, wfID, run.GetRunID())
	requireHistory(t, "after the timeout", events, evStarted, evWTSched, evWTStarted, evWTFailed, evSignaled, evTimedOut)
	requireForceClosed(t, events[3], 2, 3)
}

// TestRunTimeoutKeepsTheInputsOfAnUntakenRetry: the inputs that came while a
// transient retry waited for a worker are written; the retry is not.
func TestRunTimeoutKeepsTheInputsOfAnUntakenRetry(t *testing.T) {
	t.Parallel()
	e := newEnv(t, func(worker.Registry) {})
	h := newHandWorker(t, e)
	const wfID = "timeout-untaken-retry"
	run := startWorkflow(t, e, client.StartWorkflowOptions{
		ID: wfID, TaskQueue: idleTaskQueue, WorkflowRunTimeout: 1500 * time.Millisecond, WorkflowTaskTimeout: 10 * time.Second,
	}, "timeout-workflow")
	h.fail(h.poll(1))
	if err := h.signal(wfID, "s"); err != nil {
		t.Fatalf("signal: %v", err)
	}
	requireHistory(t, "after the timeout", waitClosed(t, e, wfID, run.GetRunID()),
		evStarted, evWTSched, evWTStarted, evWTFailed, evSignaled, evTimedOut)
}

// TestRunTimeoutDropsATransientTask: a transient retry that a worker has
// when the run times out leaves no events, as on a Temporal server.
func TestRunTimeoutDropsATransientTask(t *testing.T) {
	t.Parallel()
	e := newEnv(t, func(worker.Registry) {})
	h := newHandWorker(t, e)
	const wfID = "timeout-transient"
	run := startWorkflow(t, e, client.StartWorkflowOptions{
		ID: wfID, TaskQueue: idleTaskQueue, WorkflowRunTimeout: 1500 * time.Millisecond, WorkflowTaskTimeout: 10 * time.Second,
	}, "timeout-workflow")
	h.fail(h.poll(1))
	h.poll(2)
	events := waitClosed(t, e, wfID, run.GetRunID())
	requireHistory(t, "after the timeout", events, evStarted, evWTSched, evWTStarted, evWTFailed, evTimedOut)
	if c := events[3].GetWorkflowTaskFailedEventAttributes().GetCause(); c != enumspb.WORKFLOW_TASK_FAILED_CAUSE_WORKFLOW_WORKER_UNHANDLED_FAILURE {
		t.Fatalf("the failure is %v, want the worker's", c)
	}
}
