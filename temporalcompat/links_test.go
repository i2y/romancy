package temporalcompat_test

import (
	"fmt"
	"strings"
	"testing"

	commonpb "go.temporal.io/api/common/v1"
	enumspb "go.temporal.io/api/enums/v1"
	taskqueuepb "go.temporal.io/api/taskqueue/v1"
	"go.temporal.io/api/workflowservice/v1"
	"go.temporal.io/sdk/worker"
	"google.golang.org/protobuf/proto"

	"github.com/i2y/romancy/temporalcompat"
)

func workflowEventLink(ns, wfID, runID string) *commonpb.Link {
	return &commonpb.Link{Variant: &commonpb.Link_WorkflowEvent_{WorkflowEvent: &commonpb.Link_WorkflowEvent{
		Namespace: ns, WorkflowId: wfID, RunId: runID,
	}}}
}

// TestLinksAreChecked: as a Temporal server's frontend (validateLinks), a
// request takes at most 10 links of at most 4000 bytes each, whose
// workflow event links name a namespace, workflow and run, and the start,
// signal, cancel request and terminate refuse others before they change
// anything.
func TestLinksAreChecked(t *testing.T) {
	t.Parallel()
	e := newEnv(t, func(worker.Registry) {})
	h := newHandWorker(t, e)
	const wfID = "links-checked"
	good := workflowEventLink("ns", "wf", "run")
	many := make([]*commonpb.Link, 11)
	for i := range many {
		many[i] = good
	}
	big := workflowEventLink("ns", strings.Repeat("w", 4000), "run")
	ref := workflowEventLink("ns", "wf", "run")
	ref.GetWorkflowEvent().Reference = &commonpb.Link_WorkflowEvent_EventRef{EventRef: &commonpb.Link_WorkflowEvent_EventReference{EventId: 3}}
	cases := []struct {
		links []*commonpb.Link
		want  string
	}{
		{many, "cannot attach more than 10 links per request, got 11"},
		{[]*commonpb.Link{big}, fmt.Sprintf("link exceeds allowed size of 4000, got %d", proto.Size(big))},
		{[]*commonpb.Link{workflowEventLink("", "wf", "run")}, "workflow event link must not have an empty namespace field"},
		{[]*commonpb.Link{workflowEventLink("ns", "", "run")}, "workflow event link must not have an empty workflow ID field"},
		{[]*commonpb.Link{workflowEventLink("ns", "wf", "")}, "workflow event link must not have an empty run ID field"},
		{[]*commonpb.Link{ref}, "workflow event link ref cannot have an unspecified event type and a non-zero event ID"},
		{[]*commonpb.Link{{Variant: &commonpb.Link_BatchJob_{BatchJob: &commonpb.Link_BatchJob{}}}}, "batch job link must not have an empty job ID"},
		{[]*commonpb.Link{{}}, "unsupported link variant"},
	}
	exec := &commonpb.WorkflowExecution{WorkflowId: wfID}
	for _, tc := range cases {
		_, err := h.ws.StartWorkflowExecution(h.ctx, &workflowservice.StartWorkflowExecutionRequest{
			Namespace: temporalcompat.Namespace, WorkflowId: wfID, RequestId: "links-start",
			WorkflowType: &commonpb.WorkflowType{Name: "links-workflow"}, TaskQueue: &taskqueuepb.TaskQueue{Name: idleTaskQueue},
			Links: tc.links,
		})
		requireInvalidArgumentMessage(t, "start", err, tc.want)
		_, err = h.ws.SignalWithStartWorkflowExecution(h.ctx, &workflowservice.SignalWithStartWorkflowExecutionRequest{
			Namespace: temporalcompat.Namespace, WorkflowId: wfID, RequestId: "links-sws", SignalName: "s",
			WorkflowType: &commonpb.WorkflowType{Name: "links-workflow"}, TaskQueue: &taskqueuepb.TaskQueue{Name: idleTaskQueue},
			Links: tc.links,
		})
		requireInvalidArgumentMessage(t, "signal-with-start", err, tc.want)
		_, err = h.ws.SignalWorkflowExecution(h.ctx, &workflowservice.SignalWorkflowExecutionRequest{
			Namespace: temporalcompat.Namespace, WorkflowExecution: exec, SignalName: "s", Links: tc.links,
		})
		requireInvalidArgumentMessage(t, "signal", err, tc.want)
		_, err = h.ws.RequestCancelWorkflowExecution(h.ctx, &workflowservice.RequestCancelWorkflowExecutionRequest{
			Namespace: temporalcompat.Namespace, WorkflowExecution: exec, Links: tc.links,
		})
		requireInvalidArgumentMessage(t, "cancel request", err, tc.want)
		_, err = h.ws.TerminateWorkflowExecution(h.ctx, &workflowservice.TerminateWorkflowExecutionRequest{
			Namespace: temporalcompat.Namespace, WorkflowExecution: exec, Links: tc.links,
		})
		requireInvalidArgumentMessage(t, "terminate", err, tc.want)
	}

	// A start's links go on event 1.
	resp, err := h.ws.StartWorkflowExecution(h.ctx, &workflowservice.StartWorkflowExecutionRequest{
		Namespace: temporalcompat.Namespace, WorkflowId: wfID, RequestId: "links-start",
		WorkflowType: &commonpb.WorkflowType{Name: "links-workflow"}, TaskQueue: &taskqueuepb.TaskQueue{Name: idleTaskQueue},
		Links: []*commonpb.Link{good},
	})
	if err != nil {
		t.Fatalf("start with a link: %v", err)
	}
	terminateAtEnd(t, e, wfID, resp.GetRunId())
	started := collectHistory(t, e.client, wfID, resp.GetRunId())[0]
	if started.GetEventType() != enumspb.EVENT_TYPE_WORKFLOW_EXECUTION_STARTED || len(started.GetLinks()) != 1 || !proto.Equal(started.GetLinks()[0], good) {
		t.Fatalf("event 1 = %v, want the started event with the start's link", started)
	}
}
