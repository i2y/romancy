package temporalcompat_test

import (
	"testing"
	"time"

	historypb "go.temporal.io/api/history/v1"
	"go.temporal.io/api/workflowservice/v1"
	"go.temporal.io/sdk/client"
	"go.temporal.io/sdk/worker"
)

// signaledParent starts wfID; a signal comes while a worker has its first
// task, which then completes with a child's start (childStartCommand).
// With returning, the completion asks for the next task, which it returns.
func signaledParent(t *testing.T, wfID string, returning bool) (*env, *handWorker, string, *workflowservice.PollWorkflowTaskQueueResponse) {
	t.Helper()
	e := newEnv(t, func(worker.Registry) {})
	h := newHandWorker(t, e)
	run := startWorkflow(t, e, client.StartWorkflowOptions{ID: wfID, TaskQueue: idleTaskQueue}, "transfer-order-workflow")
	terminateAtEnd(t, e, wfID, "")
	terminateAtEnd(t, e, wfID+"-child", "")
	wt := h.poll(1)
	if err := h.signal(wfID, "s"); err != nil { // buffered: the completion flushes it
		t.Fatalf("signal while the worker has the task: %v", err)
	}
	if !returning {
		if err := h.complete(wt, childStartCommand(wfID)); err != nil {
			t.Fatalf("complete with the child's start: %v", err)
		}
		return e, h, run.GetRunID(), nil
	}
	next := h.completeReturning(wt, childStartCommand(wfID)).GetWorkflowTask()
	if next == nil {
		t.Fatal("no task in the response to a completion that scheduled one")
	}
	return e, h, run.GetRunID(), next
}

// TestTransferAfterTheFlush: as on a Temporal server, whose completion
// flushes what came while the task ran and schedules the next task in one
// write, before its transfer queue starts the child, the child's start
// comes after the signal and the task's scheduled event: before a worker
// takes the task.
func TestTransferAfterTheFlush(t *testing.T) {
	t.Parallel()
	const wfID = "transfer-after-flush"
	e, h, runID, _ := signaledParent(t, wfID, false)
	var events []*historypb.HistoryEvent
	waitForCondition(t, "the child's start", 5*time.Second, func() (bool, error) {
		events = collectHistory(t, e.client, wfID, runID)
		return len(events) >= 8, nil
	})
	requireHistory(t, "before the next poll", events, evStarted, evWTSched, evWTStarted, evWTDone, evChildInitiated, evSignaled, evWTSched, evChildStarted)
	wt := h.poll(1)
	requireHistory(t, "the next task", wt.GetHistory().GetEvents(), evStarted, evWTSched, evWTStarted, evWTDone, evChildInitiated, evSignaled,
		evWTSched, evChildStarted, evWTStarted)
	if wt.GetStartedEventId() != 9 {
		t.Fatalf("the next task's started event: %d, want 9", wt.GetStartedEventId())
	}
}

// TestTransferWhileTheReturnedTaskRuns: the next task started in the
// completion's write (ReturnNewWorkflowTask) has no child's start: it comes
// while the worker has that task, and the task after delivers it.
func TestTransferWhileTheReturnedTaskRuns(t *testing.T) {
	t.Parallel()
	const wfID = "transfer-while-returned"
	e, h, runID, next := signaledParent(t, wfID, true)
	requireHistory(t, "the returned task", next.GetHistory().GetEvents(), evWTDone, evChildInitiated, evSignaled, evWTSched, evWTStarted)
	if err := h.complete(next); err != nil {
		t.Fatalf("complete the returned task: %v", err)
	}
	requireHistory(t, "after its completion", collectHistory(t, e.client, wfID, runID), evStarted, evWTSched, evWTStarted, evWTDone,
		evChildInitiated, evSignaled, evWTSched, evWTStarted, evWTDone, evChildStarted, evWTSched)
}

// TestResetReappliesAChildStart: a reset to the task scheduled between a
// child's initiated and started events takes the child's start after the
// point into the reset run, which does not start the child again, and gets
// the child's close.
func TestResetReappliesAChildStart(t *testing.T) {
	t.Parallel()
	const wfID = "reset-child-start"
	childID := wfID + "-child"
	e, h, runID, _ := signaledParent(t, wfID, false)
	if err := h.complete(h.poll(1)); err != nil { // 9 WTStarted, 10 WTDone
		t.Fatalf("complete the next task: %v", err)
	}
	base := collectHistory(t, e.client, wfID, runID)
	requireHistory(t, "the base run", base, evStarted, evWTSched, evWTStarted, evWTDone, evChildInitiated, evSignaled, evWTSched,
		evChildStarted, evWTStarted, evWTDone)
	childRun := base[7].GetChildWorkflowExecutionStartedEventAttributes().GetWorkflowExecution().GetRunId()
	resetRunID, err := h.reset(wfID, runID, 8, "r") // the task scheduled at 7
	if err != nil {
		t.Fatalf("reset: %v", err)
	}
	events := collectHistory(t, e.client, wfID, resetRunID)
	requireHistory(t, "the reset run", events, evStarted, evWTSched, evWTStarted, evWTDone, evChildInitiated, evSignaled, evWTSched,
		evWTStarted, evWTFailed, evChildStarted, evWTSched)
	if a := events[9].GetChildWorkflowExecutionStartedEventAttributes(); a.GetInitiatedEventId() != 5 || a.GetWorkflowExecution().GetRunId() != childRun {
		t.Fatalf("the reapplied start: %v", a)
	}
	if err := h.terminate(childID, ""); err != nil {
		t.Fatalf("terminate the child: %v", err)
	}
	waitForCondition(t, "the child's close in the reset run", 5*time.Second, func() (bool, error) {
		events = collectHistory(t, e.client, wfID, resetRunID)
		return len(events) >= 12, nil
	})
	requireHistory(t, "the reset run after the child's close", events, evStarted, evWTSched, evWTStarted, evWTDone, evChildInitiated,
		evSignaled, evWTSched, evWTStarted, evWTFailed, evChildStarted, evWTSched, evChildTerminated)
	if a := events[11].GetChildWorkflowExecutionTerminatedEventAttributes(); a.GetStartedEventId() != 10 || a.GetWorkflowExecution().GetRunId() != childRun {
		t.Fatalf("the child's close: %v", a)
	}
	if got := describeRaw(t, e, childID, "").GetWorkflowExecutionInfo().GetExecution().GetRunId(); got != childRun {
		t.Fatalf("the child's run is %s, want %s: the reset run started it again", got, childRun)
	}
}
