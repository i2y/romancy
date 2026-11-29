package temporalcompat_test

import (
	"testing"
	"time"

	commandpb "go.temporal.io/api/command/v1"
	commonpb "go.temporal.io/api/common/v1"
	enumspb "go.temporal.io/api/enums/v1"
	historypb "go.temporal.io/api/history/v1"
	"go.temporal.io/sdk/worker"

	"github.com/i2y/romancy/temporalcompat"
)

const evSignalInitiated = enumspb.EVENT_TYPE_SIGNAL_EXTERNAL_WORKFLOW_EXECUTION_INITIATED

// signalExternalCommand signals the current run of wfID.
func signalExternalCommand(wfID, name string) *commandpb.Command {
	return &commandpb.Command{
		CommandType: enumspb.COMMAND_TYPE_SIGNAL_EXTERNAL_WORKFLOW_EXECUTION,
		Attributes: &commandpb.Command_SignalExternalWorkflowExecutionCommandAttributes{SignalExternalWorkflowExecutionCommandAttributes: &commandpb.SignalExternalWorkflowExecutionCommandAttributes{
			SignalName: name, Execution: &commonpb.WorkflowExecution{WorkflowId: wfID},
		}},
	}
}

// requireChildTerminatedByPolicy waits for the child childID to be
// terminated by its parent close policy.
func requireChildTerminatedByPolicy(t *testing.T, e *env, childID string) {
	t.Helper()
	waitForStatus(t, e, childID, enumspb.WORKFLOW_EXECUTION_STATUS_TERMINATED)
	if a := lastEvent(t, e, childID, "").GetWorkflowExecutionTerminatedEventAttributes(); a.GetReason() != "by parent close policy" {
		t.Fatalf("the child's terminate: %v, want one by its parent close policy", a)
	}
}

// bigActivityCommand schedules an activity whose input takes a history
// past a size limit of 2500 bytes.
func bigActivityCommand() *commandpb.Command {
	return scheduleActivityCommand("a1", &commonpb.Payloads{Payloads: []*commonpb.Payload{{Data: make([]byte, 3000)}}})
}

// TestHistorySizeLimitTerminatesOnAChildStart: as on a Temporal server,
// whose transfer queue starts a child and then records its start through
// the same check as a request (UpdateWorkflowExecutionAsActive), the
// record is checked on what the server persisted before it: the completion
// that took the history past the size limit is written, the child is
// started, and the record of its start terminates the parent instead. The
// parent close policy still reaches the child, which the parent names by
// its workflow ID from the initiated event on (StartedWorkflowId).
func TestHistorySizeLimitTerminatesOnAChildStart(t *testing.T) {
	t.Parallel()
	e := newEnvWith(t, func(o *temporalcompat.Options) { o.HistorySizeLimitError = 2500 }, worker.Options{}, func(worker.Registry) {})
	h := newHandWorker(t, e)
	const wfID = "history-size-child-start"
	runID := startLimited(t, e, wfID)
	terminateAtEnd(t, e, wfID+"-child", "")
	if err := h.complete(h.poll(1), bigActivityCommand(), childStartCommand(wfID)); err != nil {
		t.Fatalf("complete: %v", err)
	}
	events := terminatedHistory(t, e, wfID, runID)
	requireHistory(t, "the parent", events, evStarted, evWTSched, evWTStarted, evWTDone, evATSched, evChildInitiated, evTerminated)
	requireLimitTerminated(t, events[6], reasonHistorySize)
	requireChildTerminatedByPolicy(t, e, wfID+"-child")
}

// TestHistorySizeLimitTerminatesOnAChildStartBeforeTheNextTask: a child's
// start recorded while the next task waits for a worker is checked the
// same way: the task's scheduled event stays, and no worker gets the task.
func TestHistorySizeLimitTerminatesOnAChildStartBeforeTheNextTask(t *testing.T) {
	t.Parallel()
	e := newEnvWith(t, func(o *temporalcompat.Options) { o.HistorySizeLimitError = 2500 }, worker.Options{}, func(worker.Registry) {})
	h := newHandWorker(t, e)
	const wfID = "history-size-child-start-late"
	runID := startLimited(t, e, wfID)
	terminateAtEnd(t, e, wfID+"-child", "")
	wt := h.poll(1)
	if err := h.signal(wfID, "s"); err != nil { // the completion flushes it and schedules the next task
		t.Fatalf("signal: %v", err)
	}
	if err := h.complete(wt, bigActivityCommand(), childStartCommand(wfID)); err != nil {
		t.Fatalf("complete: %v", err)
	}
	events := terminatedHistory(t, e, wfID, runID)
	requireHistory(t, "the parent", events, evStarted, evWTSched, evWTStarted, evWTDone, evATSched, evChildInitiated, evSignaled,
		evWTSched, evTerminated)
	requireLimitTerminated(t, events[8], reasonHistorySize)
	requireChildTerminatedByPolicy(t, e, wfID+"-child")
}

// TestHistoryCountLimitTerminatesOnAnExternalSignal: the record of a signal
// the run sent, after the signal reached its target, counts its event and
// the scheduled event of the task that delivers it: past the count limit,
// the run is terminated instead, and the target keeps the signal.
func TestHistoryCountLimitTerminatesOnAnExternalSignal(t *testing.T) {
	t.Parallel()
	e := newEnvWith(t, historyCountLimit(6), worker.Options{}, func(worker.Registry) {})
	h := newHandWorker(t, e)
	const wfID = "history-count-external-signal"
	target := wfID + "-target"
	runID := startLimited(t, e, wfID)
	wt := h.poll(1)
	// The target's first task waits for a worker; the run has 5 events
	// after the completion.
	targetRun := startLimited(t, e, target)
	if err := h.complete(wt, signalExternalCommand(target, "sig")); err != nil {
		t.Fatalf("complete: %v", err)
	}
	events := terminatedHistory(t, e, wfID, runID) // 5 + 2 > 6
	requireHistory(t, "the run", events, evStarted, evWTSched, evWTStarted, evWTDone, evSignalInitiated, evTerminated)
	requireLimitTerminated(t, events[5], reasonHistoryCount)
	var got []*historypb.HistoryEvent
	waitForCondition(t, "the target's signal", 5*time.Second, func() (bool, error) {
		got = collectHistory(t, e.client, target, targetRun)
		return len(got) >= 3, nil
	})
	requireHistory(t, "the target", got, evStarted, evWTSched, evSignaled)
}
