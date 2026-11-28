package temporalcompat_test

import (
	"testing"
	"time"

	commandpb "go.temporal.io/api/command/v1"
	enumspb "go.temporal.io/api/enums/v1"
	historypb "go.temporal.io/api/history/v1"
	"go.temporal.io/sdk/client"
	"go.temporal.io/sdk/worker"
)

// TestCancelExternalOfItsOwnWorkflowIDFails: as a Temporal server's
// transfer task (processCancelExecution), a run's cancel request of its own
// workflow ID fails as not found, whatever run it names, and the run is
// not canceled.
func TestCancelExternalOfItsOwnWorkflowIDFails(t *testing.T) {
	t.Parallel()
	e := newEnv(t, func(worker.Registry) {})
	h := newHandWorker(t, e)
	const wfID = "cancel-itself"
	run := startWorkflow(t, e, client.StartWorkflowOptions{ID: wfID, TaskQueue: idleTaskQueue}, "external-workflow")
	terminateAtEnd(t, e, wfID, run.GetRunID())
	cancel := &commandpb.Command{
		CommandType: enumspb.COMMAND_TYPE_REQUEST_CANCEL_EXTERNAL_WORKFLOW_EXECUTION,
		Attributes: &commandpb.Command_RequestCancelExternalWorkflowExecutionCommandAttributes{RequestCancelExternalWorkflowExecutionCommandAttributes: &commandpb.RequestCancelExternalWorkflowExecutionCommandAttributes{
			WorkflowId: wfID,
		}},
	}
	if err := h.complete(h.poll(1), cancel); err != nil {
		t.Fatalf("request the cancel: %v", err)
	}
	var events []*historypb.HistoryEvent
	waitForCondition(t, "the cancel request fails", 5*time.Second, func() (bool, error) {
		events = collectHistory(t, e.client, wfID, run.GetRunID())
		return len(events) >= 7, nil
	})
	requireHistory(t, "after the cancel request", events, evStarted, evWTSched, evWTStarted, evWTDone,
		enumspb.EVENT_TYPE_REQUEST_CANCEL_EXTERNAL_WORKFLOW_EXECUTION_INITIATED,
		enumspb.EVENT_TYPE_REQUEST_CANCEL_EXTERNAL_WORKFLOW_EXECUTION_FAILED, evWTSched)
	if c := events[5].GetRequestCancelExternalWorkflowExecutionFailedEventAttributes().GetCause(); c != enumspb.CANCEL_EXTERNAL_WORKFLOW_EXECUTION_FAILED_CAUSE_EXTERNAL_WORKFLOW_EXECUTION_NOT_FOUND {
		t.Fatalf("the cancel request failed with %v, want EXTERNAL_WORKFLOW_EXECUTION_NOT_FOUND", c)
	}
	time.Sleep(300 * time.Millisecond)
	requireHistory(t, "later", collectHistory(t, e.client, wfID, run.GetRunID()), evStarted, evWTSched, evWTStarted, evWTDone,
		enumspb.EVENT_TYPE_REQUEST_CANCEL_EXTERNAL_WORKFLOW_EXECUTION_INITIATED,
		enumspb.EVENT_TYPE_REQUEST_CANCEL_EXTERNAL_WORKFLOW_EXECUTION_FAILED, evWTSched)
}
