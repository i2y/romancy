package temporalcompat_test

import (
	"testing"

	commonpb "go.temporal.io/api/common/v1"
	enumspb "go.temporal.io/api/enums/v1"
	historypb "go.temporal.io/api/history/v1"
	taskqueuepb "go.temporal.io/api/taskqueue/v1"
	workflowpb "go.temporal.io/api/workflow/v1"
	"go.temporal.io/api/workflowservice/v1"
	"go.temporal.io/sdk/worker"
	"google.golang.org/protobuf/proto"

	"github.com/i2y/romancy/temporalcompat"
)

// startAttaching starts wfID on idleTaskQueue with requestID; with
// options, under the conflict policy USE_EXISTING.
func (h *handWorker) startAttaching(wfID, requestID string, options *workflowpb.OnConflictOptions) *workflowservice.StartWorkflowExecutionResponse {
	h.t.Helper()
	req := &workflowservice.StartWorkflowExecutionRequest{
		Namespace: temporalcompat.Namespace, WorkflowId: wfID, RequestId: requestID,
		WorkflowType: &commonpb.WorkflowType{Name: "attach-workflow"}, TaskQueue: &taskqueuepb.TaskQueue{Name: idleTaskQueue},
		Identity: handIdentity, OnConflictOptions: options,
	}
	if options != nil {
		req.WorkflowIdConflictPolicy = enumspb.WORKFLOW_ID_CONFLICT_POLICY_USE_EXISTING
	}
	resp, err := h.ws.StartWorkflowExecution(h.ctx, req)
	if err != nil {
		h.t.Fatalf("start %s with request %s: %v", wfID, requestID, err)
	}
	return resp
}

func (h *handWorker) requestIDInfos(wfID string) map[string]*workflowpb.RequestIdInfo {
	h.t.Helper()
	resp, err := h.ws.DescribeWorkflowExecution(h.ctx, &workflowservice.DescribeWorkflowExecutionRequest{
		Namespace: temporalcompat.Namespace, Execution: &commonpb.WorkflowExecution{WorkflowId: wfID},
	})
	if err != nil {
		h.t.Fatalf("describe %s: %v", wfID, err)
	}
	return resp.GetWorkflowExtendedInfo().GetRequestIdInfos()
}

func requireStart(t *testing.T, what string, resp *workflowservice.StartWorkflowExecutionResponse, runID string, started bool, status enumspb.WorkflowExecutionStatus) {
	t.Helper()
	if resp.GetRunId() != runID || resp.GetStarted() != started || resp.GetStatus() != status {
		t.Fatalf("%s: run %s, started %v, status %v; want run %s, started %v, status %v",
			what, resp.GetRunId(), resp.GetStarted(), resp.GetStatus(), runID, started, status)
	}
	ref := resp.GetLink().GetWorkflowEvent().GetEventRef()
	if ref.GetEventId() != 1 || ref.GetEventType() != enumspb.EVENT_TYPE_WORKFLOW_EXECUTION_STARTED {
		t.Fatalf("%s: link %v, want the started event (request ID links are off)", what, resp.GetLink())
	}
}

func requireRequestIDInfo(t *testing.T, infos map[string]*workflowpb.RequestIdInfo, id string, want *workflowpb.RequestIdInfo) {
	t.Helper()
	if !proto.Equal(infos[id], want) {
		t.Fatalf("request ID %s: %v, want %v (all: %v)", id, infos[id], want, infos)
	}
}

func requireOptionsUpdated(t *testing.T, e *historypb.HistoryEvent, requestID string) {
	t.Helper()
	if e.GetWorkflowExecutionOptionsUpdatedEventAttributes().GetAttachedRequestId() != requestID || !e.GetWorkerMayIgnore() {
		t.Fatalf("event %d = %v, want WorkflowExecutionOptionsUpdated attaching %s that a worker may ignore", e.GetEventId(), e, requestID)
	}
}

// TestAttachRequestIDWhileIdle: as on a Temporal server
// (handleUseExistingWorkflowOnConflictOptions), a start that the conflict
// policy USE_EXISTING gives the open run with OnConflictOptions writes a
// WorkflowExecutionOptionsUpdated event, alone and with no workflow task
// while the run waits for inputs. The request ID it attached deduplicates
// a repeat (handleConflict), as the start's own does, also once the run
// closed.
func TestAttachRequestIDWhileIdle(t *testing.T) {
	t.Parallel()
	e := newEnv(t, func(worker.Registry) {})
	h := newHandWorker(t, e)
	const wfID = "attach-idle"
	first := h.startAttaching(wfID, "attach-idle-start", nil)
	runID := first.GetRunId()
	if err := h.complete(h.poll(1), startTimerCommand("wait")); err != nil {
		t.Fatalf("complete the first task: %v", err)
	}
	attach := &workflowpb.OnConflictOptions{AttachRequestId: true}
	running := enumspb.WORKFLOW_EXECUTION_STATUS_RUNNING
	requireStart(t, "the start that attaches", h.startAttaching(wfID, "attach-idle-1", attach), runID, false, running)
	events := collectHistory(t, e.client, wfID, runID)
	requireHistory(t, "after the attach", events,
		enumspb.EVENT_TYPE_WORKFLOW_EXECUTION_STARTED, enumspb.EVENT_TYPE_WORKFLOW_TASK_SCHEDULED,
		enumspb.EVENT_TYPE_WORKFLOW_TASK_STARTED, enumspb.EVENT_TYPE_WORKFLOW_TASK_COMPLETED,
		enumspb.EVENT_TYPE_TIMER_STARTED, enumspb.EVENT_TYPE_WORKFLOW_EXECUTION_OPTIONS_UPDATED)
	requireOptionsUpdated(t, events[5], "attach-idle-1")
	infos := h.requestIDInfos(wfID)
	requireRequestIDInfo(t, infos, "attach-idle-start", &workflowpb.RequestIdInfo{EventType: enumspb.EVENT_TYPE_WORKFLOW_EXECUTION_STARTED, EventId: 1})
	requireRequestIDInfo(t, infos, "attach-idle-1", &workflowpb.RequestIdInfo{EventType: enumspb.EVENT_TYPE_WORKFLOW_EXECUTION_OPTIONS_UPDATED, EventId: 6})

	// A repeat is deduplicated: no second event.
	requireStart(t, "the repeated attach", h.startAttaching(wfID, "attach-idle-1", attach), runID, false, running)
	// Without AttachRequestId the run gets an event but keeps no request ID.
	requireStart(t, "a start that attaches nothing", h.startAttaching(wfID, "attach-idle-2", &workflowpb.OnConflictOptions{}), runID, false, running)
	if err := h.signal(wfID, "go"); err != nil {
		t.Fatalf("signal: %v", err)
	}
	wt := h.poll(1)
	if got := wt.GetHistory().GetEvents(); len(got) != 10 || got[6].GetEventType() != enumspb.EVENT_TYPE_WORKFLOW_EXECUTION_OPTIONS_UPDATED {
		t.Fatalf("the next task's history: %s", compact(got))
	}
	if err := h.complete(wt, completeCommand(nil)); err != nil {
		t.Fatalf("complete the workflow: %v", err)
	}
	events = collectHistory(t, e.client, wfID, runID)
	requireHistory(t, "after the close", events,
		enumspb.EVENT_TYPE_WORKFLOW_EXECUTION_STARTED, enumspb.EVENT_TYPE_WORKFLOW_TASK_SCHEDULED,
		enumspb.EVENT_TYPE_WORKFLOW_TASK_STARTED, enumspb.EVENT_TYPE_WORKFLOW_TASK_COMPLETED,
		enumspb.EVENT_TYPE_TIMER_STARTED, enumspb.EVENT_TYPE_WORKFLOW_EXECUTION_OPTIONS_UPDATED,
		enumspb.EVENT_TYPE_WORKFLOW_EXECUTION_OPTIONS_UPDATED, enumspb.EVENT_TYPE_WORKFLOW_EXECUTION_SIGNALED,
		enumspb.EVENT_TYPE_WORKFLOW_TASK_SCHEDULED, enumspb.EVENT_TYPE_WORKFLOW_TASK_STARTED,
		enumspb.EVENT_TYPE_WORKFLOW_TASK_COMPLETED, enumspb.EVENT_TYPE_WORKFLOW_EXECUTION_COMPLETED)
	requireOptionsUpdated(t, events[6], "")

	// The closed run is still the current one: both request IDs it took
	// get it, whatever the reuse policy.
	completed := enumspb.WORKFLOW_EXECUTION_STATUS_COMPLETED
	requireStart(t, "the attached request after the close", h.startAttaching(wfID, "attach-idle-1", nil), runID, false, completed)
	requireStart(t, "the start's request after the close", h.startAttaching(wfID, "attach-idle-start", nil), runID, true, completed)
	if next := h.startAttaching(wfID, "attach-idle-2", nil); next.GetRunId() == runID || !next.GetStarted() {
		t.Fatalf("a request the run did not take: %v, want a new run", next)
	}
}

// TestAttachRequestIDWhileTaskRuns: an options update that comes while a
// worker has the workflow task waits for the next one, as a Temporal
// server buffers it (Describe shows its request ID buffered): a completion
// that closes the workflow fails with UNHANDLED_COMMAND, and the next task
// carries the event.
func TestAttachRequestIDWhileTaskRuns(t *testing.T) {
	t.Parallel()
	e := newEnv(t, func(worker.Registry) {})
	h := newHandWorker(t, e)
	const wfID = "attach-busy"
	runID := h.startAttaching(wfID, "attach-busy-start", nil).GetRunId()
	wt := h.poll(1)
	h.startAttaching(wfID, "attach-busy-1", &workflowpb.OnConflictOptions{AttachRequestId: true})
	requireRequestIDInfo(t, h.requestIDInfos(wfID), "attach-busy-1",
		&workflowpb.RequestIdInfo{EventType: enumspb.EVENT_TYPE_WORKFLOW_EXECUTION_OPTIONS_UPDATED, Buffered: true})
	if err := h.complete(wt, completeCommand(nil)); err == nil {
		t.Fatal("the task closed the workflow while an options update waited")
	}
	if cause := lastTaskFailedCause(t, e, wfID, runID); cause != enumspb.WORKFLOW_TASK_FAILED_CAUSE_UNHANDLED_COMMAND {
		t.Fatalf("the task failed with %v, want UNHANDLED_COMMAND", cause)
	}
	next := h.poll(1)
	events := next.GetHistory().GetEvents()
	requireHistory(t, "the next task", events,
		enumspb.EVENT_TYPE_WORKFLOW_EXECUTION_STARTED, enumspb.EVENT_TYPE_WORKFLOW_TASK_SCHEDULED,
		enumspb.EVENT_TYPE_WORKFLOW_TASK_STARTED, enumspb.EVENT_TYPE_WORKFLOW_TASK_FAILED,
		enumspb.EVENT_TYPE_WORKFLOW_EXECUTION_OPTIONS_UPDATED, enumspb.EVENT_TYPE_WORKFLOW_TASK_SCHEDULED,
		enumspb.EVENT_TYPE_WORKFLOW_TASK_STARTED)
	requireOptionsUpdated(t, events[4], "attach-busy-1")
	requireRequestIDInfo(t, h.requestIDInfos(wfID), "attach-busy-1",
		&workflowpb.RequestIdInfo{EventType: enumspb.EVENT_TYPE_WORKFLOW_EXECUTION_OPTIONS_UPDATED, EventId: 5})
	if err := h.complete(next, completeCommand(nil)); err != nil {
		t.Fatalf("complete the workflow: %v", err)
	}
}
