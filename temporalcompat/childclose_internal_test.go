package temporalcompat

import (
	"testing"
	"time"

	commonpb "go.temporal.io/api/common/v1"
	enumspb "go.temporal.io/api/enums/v1"
	historypb "go.temporal.io/api/history/v1"
)

// pendingChild is a run with the child "c" initiated at event 5 and
// nothing else: runID is the run its start created ("" when none is
// known).
func pendingChild(runID string) *run {
	attrs := &historypb.StartChildWorkflowExecutionInitiatedEventAttributes{
		Namespace: "default", NamespaceId: "ns-id", WorkflowId: "c",
		WorkflowType: &commonpb.WorkflowType{Name: "child-type"},
		Header:       &commonpb.Header{Fields: map[string]*commonpb.Payload{"h": {Data: []byte("v")}}},
	}
	return &run{children: map[int64]*childState{5: {attrs: attrs, runID: runID, transferred: runID != ""}}}
}

// childClose is the "child" message of the close of a run of c whose
// chain began with first.
func childClose(runID, first string) InboxMessage {
	return InboxMessage{
		Kind: "child", Initiated: 5, Child: &execRef{WorkflowID: "c", RunID: runID, FirstRunID: first},
		Event: pj(newEvent(time.Now(), &historypb.WorkflowExecutionCompletedEventAttributes{})),
	}
}

// TestAChildCloseBeforeItsStartRecordsTheStart: as a Temporal server's
// RecordChildExecutionCompleted (recordStartedEventIfMissing), a child's
// close that comes before the run recorded the child's start, as a reset
// run's can, records the start first, with the first run of the child's
// chain and the initiated event's type and header; the run then starts no
// child (transfers).
func TestAChildCloseBeforeItsStartRecordsTheStart(t *testing.T) {
	r := pendingChild("")
	events := r.childEvent(childClose("run-2", "run-1"))
	if len(events) != 2 {
		t.Fatalf("the close's events: %v, want a start and a close", events)
	}
	s := events[0].GetChildWorkflowExecutionStartedEventAttributes()
	if s.GetInitiatedEventId() != 5 || s.GetWorkflowExecution().GetWorkflowId() != "c" || s.GetWorkflowExecution().GetRunId() != "run-1" ||
		s.GetWorkflowType().GetName() != "child-type" || string(s.GetHeader().GetFields()["h"].GetData()) != "v" ||
		s.GetNamespace() != "default" || s.GetNamespaceId() != "ns-id" {
		t.Fatalf("the start: %v", s)
	}
	if events[1].GetEventType() != enumspb.EVENT_TYPE_CHILD_WORKFLOW_EXECUTION_COMPLETED {
		t.Fatalf("the close: %v", events[1])
	}
	numberedEvents := r.numbered(events, 10)
	if got := numberedEvents[1].GetChildWorkflowExecutionCompletedEventAttributes().GetStartedEventId(); got != 10 {
		t.Fatalf("the close's started event: %d, want 10", got)
	}
	if c := r.children[5]; !c.transferred || c.runID != "run-1" || !c.closing {
		t.Fatalf("the child after its close: %+v", c)
	}
}

// TestAChildCloseFromAnotherChainIsNotTheChilds: a close whose chain began
// with another run than the child's start (ChildFirstExecutionRunId) is
// not the child's, as on a Temporal server; one of the child's chain is.
func TestAChildCloseFromAnotherChainIsNotTheChilds(t *testing.T) {
	r := pendingChild("run-1")
	if events := r.childEvent(childClose("run-9", "run-8")); events != nil {
		t.Fatalf("a close of another chain: %v", events)
	}
	events := r.childEvent(childClose("run-3", "run-1"))
	if len(events) != 1 || events[0].GetEventType() != enumspb.EVENT_TYPE_CHILD_WORKFLOW_EXECUTION_COMPLETED {
		t.Fatalf("the close of the child's chain: %v", events)
	}
}
