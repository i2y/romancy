package temporalcompat_test

import (
	"testing"
	"time"

	commandpb "go.temporal.io/api/command/v1"
	commonpb "go.temporal.io/api/common/v1"
	enumspb "go.temporal.io/api/enums/v1"
	failurepb "go.temporal.io/api/failure/v1"
	historypb "go.temporal.io/api/history/v1"
	taskqueuepb "go.temporal.io/api/taskqueue/v1"
	"go.temporal.io/api/workflowservice/v1"
	"go.temporal.io/sdk/converter"
	"go.temporal.io/sdk/worker"
	"google.golang.org/protobuf/types/known/durationpb"

	"github.com/i2y/romancy/temporalcompat"
)

// startForSuccessor starts wfID with an identity, a search attribute and a
// memo field both "start", and a retry policy; its first task upserts the
// attribute and modifies the memo field to "changed", and a signal then
// schedules the task it returns.
func startForSuccessor(t *testing.T, e *env, h *handWorker, wfID string) (string, *workflowservice.PollWorkflowTaskQueueResponse) {
	t.Helper()
	start, err := h.ws.StartWorkflowExecution(h.ctx, &workflowservice.StartWorkflowExecutionRequest{
		Namespace: temporalcompat.Namespace, WorkflowId: wfID, WorkflowType: &commonpb.WorkflowType{Name: "successor-workflow"},
		TaskQueue: &taskqueuepb.TaskQueue{Name: idleTaskQueue}, RequestId: wfID, Identity: "starter",
		SearchAttributes: oneSearchAttribute("CustomKeywordField", typedSAPayload(t, "start", enumspb.INDEXED_VALUE_TYPE_KEYWORD)),
		Memo:             &commonpb.Memo{Fields: map[string]*commonpb.Payload{"m": untypedSAPayload(t, "start")}},
		RetryPolicy:      &commonpb.RetryPolicy{InitialInterval: durationpb.New(time.Hour), MaximumAttempts: 2},
	})
	if err != nil {
		t.Fatalf("start: %v", err)
	}
	terminateAtEnd(t, e, wfID, "")
	changes := []*commandpb.Command{
		upsertCommand(oneSearchAttribute("CustomKeywordField", typedSAPayload(t, "changed", enumspb.INDEXED_VALUE_TYPE_KEYWORD))),
		{
			CommandType: enumspb.COMMAND_TYPE_MODIFY_WORKFLOW_PROPERTIES,
			Attributes: &commandpb.Command_ModifyWorkflowPropertiesCommandAttributes{ModifyWorkflowPropertiesCommandAttributes: &commandpb.ModifyWorkflowPropertiesCommandAttributes{
				UpsertedMemo: &commonpb.Memo{Fields: map[string]*commonpb.Payload{"m": untypedSAPayload(t, "changed")}},
			}},
		},
	}
	if err := h.complete(h.poll(1), changes...); err != nil {
		t.Fatalf("complete the first task: %v", err)
	}
	if err := h.signal(wfID, "s"); err != nil {
		t.Fatalf("signal: %v", err)
	}
	return start.GetRunId(), h.poll(1)
}

// successorStart is the started event attributes of the run that the close
// of wfID's run runID started.
func successorStart(t *testing.T, e *env, wfID, runID string) *historypb.WorkflowExecutionStartedEventAttributes {
	t.Helper()
	events := collectHistory(t, e.client, wfID, runID)
	closed := events[len(events)-1]
	next := closed.GetWorkflowExecutionFailedEventAttributes().GetNewExecutionRunId()
	if a := closed.GetWorkflowExecutionContinuedAsNewEventAttributes(); a != nil {
		next = a.GetNewExecutionRunId()
	}
	if next == "" {
		t.Fatalf("the run's close started no run: %v", closed)
	}
	return collectHistory(t, e.client, wfID, next)[0].GetWorkflowExecutionStartedEventAttributes()
}

// decodedString is the string a payload holds.
func decodedString(t *testing.T, p *commonpb.Payload) string {
	t.Helper()
	var s string
	if err := converter.GetDefaultDataConverter().FromPayload(p, &s); err != nil {
		t.Fatalf("decode %v: %v", p, err)
	}
	return s
}

// TestRetryStartsWithWhatTheRunStartedWith: as a Temporal server's retry
// (SetupNewWorkflowForRetryOrCron), the run that retries a failed one
// starts with the search attributes and memo the failed run started with,
// not what it upserted or modified, and with no identity.
func TestRetryStartsWithWhatTheRunStartedWith(t *testing.T) {
	t.Parallel()
	e := newEnv(t, func(worker.Registry) {})
	h := newHandWorker(t, e)
	const wfID = "successor-retry"
	runID, wt := startForSuccessor(t, e, h, wfID)
	fail := &commandpb.Command{
		CommandType: enumspb.COMMAND_TYPE_FAIL_WORKFLOW_EXECUTION,
		Attributes: &commandpb.Command_FailWorkflowExecutionCommandAttributes{FailWorkflowExecutionCommandAttributes: &commandpb.FailWorkflowExecutionCommandAttributes{
			Failure: &failurepb.Failure{Message: "boom", FailureInfo: &failurepb.Failure_ApplicationFailureInfo{ApplicationFailureInfo: &failurepb.ApplicationFailureInfo{Type: "boom"}}},
		}},
	}
	if err := h.complete(wt, fail); err != nil {
		t.Fatalf("fail the run: %v", err)
	}
	a := successorStart(t, e, wfID, runID)
	if a.GetInitiator() != enumspb.CONTINUE_AS_NEW_INITIATOR_RETRY {
		t.Fatalf("the successor's initiator: %v", a.GetInitiator())
	}
	if got := decodedString(t, a.GetSearchAttributes().GetIndexedFields()["CustomKeywordField"]); got != "start" {
		t.Fatalf("the retry's search attribute: %q, want the start's", got)
	}
	if got := decodedString(t, a.GetMemo().GetFields()["m"]); got != "start" {
		t.Fatalf("the retry's memo: %q, want the start's", got)
	}
	if a.GetIdentity() != "" {
		t.Fatalf("the retry's identity: %q, want none", a.GetIdentity())
	}
}

// TestContinueAsNewStartsWithTheCommandsAttributes: as on a Temporal server
// (addWorkflowExecutionStartedEventForContinueAsNew), the run a
// continue-as-new starts has the command's retry policy, search attributes
// and memo, none when the command has none, and no identity.
func TestContinueAsNewStartsWithTheCommandsAttributes(t *testing.T) {
	t.Parallel()
	e := newEnv(t, func(worker.Registry) {})
	h := newHandWorker(t, e)
	const wfID = "successor-continue-as-new"
	runID, wt := startForSuccessor(t, e, h, wfID)
	can := continueAsNewCommand(&commandpb.ContinueAsNewWorkflowExecutionCommandAttributes{WorkflowType: &commonpb.WorkflowType{Name: "successor-workflow"}})
	if err := h.complete(wt, can); err != nil {
		t.Fatalf("continue as new: %v", err)
	}
	a := successorStart(t, e, wfID, runID)
	if a.GetRetryPolicy() != nil || a.GetSearchAttributes() != nil || a.GetMemo() != nil || a.GetIdentity() != "" {
		t.Fatalf("the new run's start: retry policy %v, search attributes %v, memo %v, identity %q; want none",
			a.GetRetryPolicy(), a.GetSearchAttributes(), a.GetMemo(), a.GetIdentity())
	}
}
