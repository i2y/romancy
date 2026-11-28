package temporalcompat_test

import (
	"testing"

	commandpb "go.temporal.io/api/command/v1"
	commonpb "go.temporal.io/api/common/v1"
	enumspb "go.temporal.io/api/enums/v1"
	historypb "go.temporal.io/api/history/v1"
	taskqueuepb "go.temporal.io/api/taskqueue/v1"
	"go.temporal.io/api/workflowservice/v1"
	"go.temporal.io/sdk/converter"
	"go.temporal.io/sdk/worker"

	"github.com/i2y/romancy/temporalcompat"
)

// untypedSAPayload encodes a search attribute value as the Go SDK's untyped
// search attributes do: no "type" metadata.
func untypedSAPayload(t *testing.T, value any) *commonpb.Payload {
	t.Helper()
	p, err := converter.GetDefaultDataConverter().ToPayload(value)
	if err != nil {
		t.Fatalf("encode %v: %v", value, err)
	}
	return p
}

// requireSATypes fails unless each named attribute of sa has the type
// metadata want gives it.
func requireSATypes(t *testing.T, what string, sa *commonpb.SearchAttributes, want map[string]string) {
	t.Helper()
	for name, typ := range want {
		p := sa.GetIndexedFields()[name]
		if p == nil {
			t.Fatalf("%s: no %s in %v", what, name, sa)
		}
		if got := string(p.GetMetadata()["type"]); got != typ {
			t.Fatalf("%s: %s has type %q, want %q", what, name, got, typ)
		}
	}
}

// TestSearchAttributesGoOutTyped: as on a Temporal server
// (ProcessOutgoingSearchAttributes, DescribeWorkflowExecution), a search
// attribute payload that was written without "type" metadata has its
// registered or predefined type when it goes out: in the worker's task, a
// history read, a reverse read and a describe.
func TestSearchAttributesGoOutTyped(t *testing.T) {
	t.Parallel()
	e := newEnv(t, func(worker.Registry) {})
	h := newHandWorker(t, e)
	const wfID = "search-attributes-typed"
	start, err := h.ws.StartWorkflowExecution(h.ctx, &workflowservice.StartWorkflowExecutionRequest{
		Namespace: temporalcompat.Namespace, WorkflowId: wfID, WorkflowType: &commonpb.WorkflowType{Name: "sa-workflow"},
		TaskQueue: &taskqueuepb.TaskQueue{Name: idleTaskQueue}, RequestId: wfID,
		SearchAttributes: oneSearchAttribute("CustomKeywordField", untypedSAPayload(t, "k")),
	})
	if err != nil {
		t.Fatalf("start: %v", err)
	}
	runID := start.GetRunId()
	terminateAtEnd(t, e, wfID, "")
	started := func(events []*historypb.HistoryEvent) *commonpb.SearchAttributes {
		return events[0].GetWorkflowExecutionStartedEventAttributes().GetSearchAttributes()
	}
	keyword := map[string]string{"CustomKeywordField": "Keyword"}

	wt := h.poll(1)
	requireSATypes(t, "the worker's task", started(wt.GetHistory().GetEvents()), keyword)
	upsert := &commandpb.Command{
		CommandType: enumspb.COMMAND_TYPE_UPSERT_WORKFLOW_SEARCH_ATTRIBUTES,
		Attributes: &commandpb.Command_UpsertWorkflowSearchAttributesCommandAttributes{UpsertWorkflowSearchAttributesCommandAttributes: &commandpb.UpsertWorkflowSearchAttributesCommandAttributes{
			SearchAttributes: searchAttributesOf(map[string]*commonpb.Payload{
				"CustomIntField":        untypedSAPayload(t, 7),
				"TemporalChangeVersion": untypedSAPayload(t, []string{"change-1"}),
			}),
		}},
	}
	if err := h.signal(wfID, "s"); err != nil { // the completion returns the next task
		t.Fatalf("signal: %v", err)
	}
	next := h.completeReturning(wt, upsert).GetWorkflowTask()
	upserted := map[string]string{"CustomIntField": "Int", "TemporalChangeVersion": "KeywordList"}
	const evUpsert = enumspb.EVENT_TYPE_UPSERT_WORKFLOW_SEARCH_ATTRIBUTES
	requireHistory(t, "the returned task", next.GetHistory().GetEvents(), evWTDone, evUpsert, evSignaled, evWTSched, evWTStarted)
	requireSATypes(t, "the returned task", next.GetHistory().GetEvents()[1].GetUpsertWorkflowSearchAttributesEventAttributes().GetSearchAttributes(), upserted)
	can := continueAsNewCommand(&commandpb.ContinueAsNewWorkflowExecutionCommandAttributes{
		WorkflowType:     &commonpb.WorkflowType{Name: "sa-workflow"},
		SearchAttributes: oneSearchAttribute("CustomKeywordField", untypedSAPayload(t, "k2")),
	})
	if err := h.complete(next, can); err != nil {
		t.Fatalf("continue as new: %v", err)
	}
	const evContinued = enumspb.EVENT_TYPE_WORKFLOW_EXECUTION_CONTINUED_AS_NEW
	continued := func(e *historypb.HistoryEvent) *commonpb.SearchAttributes {
		return e.GetWorkflowExecutionContinuedAsNewEventAttributes().GetSearchAttributes()
	}

	events := collectHistory(t, e.client, wfID, runID)
	requireHistory(t, "after the upsert", events, evStarted, evWTSched, evWTStarted, evWTDone, evUpsert, evSignaled, evWTSched, evWTStarted, evWTDone, evContinued)
	requireSATypes(t, "a history read", started(events), keyword)
	requireSATypes(t, "a history read", events[4].GetUpsertWorkflowSearchAttributesEventAttributes().GetSearchAttributes(), upserted)
	requireSATypes(t, "a history read", continued(events[9]), keyword)
	closing, err := h.readHistory(h.ctx, wfID, historyRead{runID: runID, closeOnly: true})
	if err != nil {
		t.Fatalf("close event read: %v", err)
	}
	requireHistory(t, "a close event read", closing.GetHistory().GetEvents(), evContinued)
	requireSATypes(t, "a close event read", continued(closing.GetHistory().GetEvents()[0]), keyword)

	reverse, err := h.ws.GetWorkflowExecutionHistoryReverse(h.ctx, &workflowservice.GetWorkflowExecutionHistoryReverseRequest{
		Namespace: temporalcompat.Namespace, Execution: &commonpb.WorkflowExecution{WorkflowId: wfID, RunId: runID},
	})
	if err != nil {
		t.Fatalf("reverse read: %v", err)
	}
	back := reverse.GetHistory().GetEvents()
	requireHistory(t, "a reverse read", back, evContinued, evWTDone, evWTStarted, evWTSched, evSignaled, evUpsert, evWTDone, evWTStarted, evWTSched, evStarted)
	requireSATypes(t, "a reverse read", continued(back[0]), keyword)
	requireSATypes(t, "a reverse read", back[5].GetUpsertWorkflowSearchAttributesEventAttributes().GetSearchAttributes(), upserted)
	requireSATypes(t, "a reverse read", back[9].GetWorkflowExecutionStartedEventAttributes().GetSearchAttributes(), keyword)

	described := describeWorkflow(t, e.client, wfID, runID).RawResponse.GetWorkflowExecutionInfo().GetSearchAttributes()
	requireSATypes(t, "a describe", described, keyword)
	requireSATypes(t, "a describe", described, upserted)
}
