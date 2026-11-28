package temporalcompat_test

import (
	"testing"
	"time"

	enumspb "go.temporal.io/api/enums/v1"
	failurepb "go.temporal.io/api/failure/v1"
	historypb "go.temporal.io/api/history/v1"
	taskqueuepb "go.temporal.io/api/taskqueue/v1"
	"go.temporal.io/api/workflowservice/v1"
	"go.temporal.io/sdk/client"
	"go.temporal.io/sdk/temporal"
	"go.temporal.io/sdk/worker"
	"go.temporal.io/sdk/workflow"
	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/durationpb"

	"github.com/i2y/romancy/temporalcompat"
)

// historyBytes is a Temporal server's measure of a history's size.
func historyBytes(events []*historypb.HistoryEvent) int64 {
	var n int64
	for _, ev := range events {
		n += int64(protowire.SizeTag(1) + protowire.SizeBytes(proto.Size(ev)))
	}
	return n
}

// TestDescribePendingWorkflowTask: as on a Temporal server, Describe shows
// the workflow task in flight, and its history length and size count the
// task's events that the server keeps: a first attempt's scheduled and
// started events, not a later attempt's (transient, which a history read
// leaves out too). A cancel request shows at once, while its event waits
// for the task to end.
func TestDescribePendingWorkflowTask(t *testing.T) {
	t.Parallel()
	e := newEnv(t, func(worker.Registry) {})
	h := newHandWorker(t, e)
	run := startWorkflow(t, e, client.StartWorkflowOptions{ID: "describe-pending-task", TaskQueue: idleTaskQueue}, "pending-task-workflow")
	describe := func() *workflowservice.DescribeWorkflowExecutionResponse {
		return describeWorkflow(t, e.client, run.GetID(), run.GetRunID()).RawResponse
	}
	check := func(what string, state enumspb.PendingWorkflowTaskState, attempt int32, length int64) *workflowservice.DescribeWorkflowExecutionResponse {
		t.Helper()
		d := describe()
		wt := d.GetPendingWorkflowTask()
		if wt.GetState() != state || wt.GetAttempt() != attempt {
			t.Fatalf("%s: pending task %v attempt %d, want %v attempt %d", what, wt.GetState(), wt.GetAttempt(), state, attempt)
		}
		if wt.GetScheduledTime() == nil || !wt.GetOriginalScheduledTime().AsTime().Equal(wt.GetScheduledTime().AsTime()) {
			t.Fatalf("%s: scheduled %v, original %v", what, wt.GetScheduledTime(), wt.GetOriginalScheduledTime())
		}
		if (state == enumspb.PENDING_WORKFLOW_TASK_STATE_STARTED) != (wt.GetStartedTime() != nil) {
			t.Fatalf("%s: started time %v in state %v", what, wt.GetStartedTime(), state)
		}
		events := collectHistory(t, e.client, run.GetID(), run.GetRunID())
		info := d.GetWorkflowExecutionInfo()
		if info.GetHistoryLength() != length || int64(len(events)) != length {
			t.Fatalf("%s: history length %d, history read %d events, want %d", what, info.GetHistoryLength(), len(events), length)
		}
		if got, want := info.GetHistorySizeBytes(), historyBytes(events); got != want {
			t.Fatalf("%s: history size %d, want %d", what, got, want)
		}
		return d
	}
	waitForCondition(t, "the first task scheduled", 5*time.Second, func() (bool, error) {
		return describe().GetPendingWorkflowTask() != nil, nil
	})
	check("the first task scheduled", enumspb.PENDING_WORKFLOW_TASK_STATE_SCHEDULED, 1, 2)
	first := h.poll(1)
	check("the first task started", enumspb.PENDING_WORKFLOW_TASK_STATE_STARTED, 1, 3)
	if _, err := h.ws.RespondWorkflowTaskFailed(h.ctx, &workflowservice.RespondWorkflowTaskFailedRequest{
		Namespace: temporalcompat.Namespace, TaskToken: first.GetTaskToken(), Identity: handIdentity,
		Cause: enumspb.WORKFLOW_TASK_FAILED_CAUSE_WORKFLOW_WORKER_UNHANDLED_FAILURE,
	}); err != nil {
		t.Fatalf("fail the first task: %v", err)
	}
	waitForCondition(t, "the second attempt scheduled", 5*time.Second, func() (bool, error) {
		return describe().GetPendingWorkflowTask().GetAttempt() == 2, nil
	})
	check("the second attempt scheduled", enumspb.PENDING_WORKFLOW_TASK_STATE_SCHEDULED, 2, 4)
	h.poll(2)
	d := check("the second attempt started", enumspb.PENDING_WORKFLOW_TASK_STATE_STARTED, 2, 4)
	if d.GetWorkflowExtendedInfo().GetCancelRequested() {
		t.Fatal("cancel requested before any request")
	}
	if err := e.client.CancelWorkflow(h.ctx, run.GetID(), run.GetRunID()); err != nil {
		t.Fatalf("cancel: %v", err)
	}
	d = check("a cancel request waits for the task", enumspb.PENDING_WORKFLOW_TASK_STATE_STARTED, 2, 4)
	if !d.GetWorkflowExtendedInfo().GetCancelRequested() {
		t.Fatal("the cancel request does not show while the task runs")
	}
	if err := e.client.TerminateWorkflow(h.ctx, run.GetID(), run.GetRunID(), "done"); err != nil {
		t.Fatalf("terminate: %v", err)
	}
	if wt := describe().GetPendingWorkflowTask(); wt != nil {
		t.Fatalf("pending task %v after the close", wt)
	}
}

// TestDescribeStartDetails: event 1 and Describe carry what the start asked
// for (StaticSummary and StaticDetails, priority, the request ID), and a
// child's start carries those of its command, as on a Temporal server.
func TestDescribeStartDetails(t *testing.T) {
	t.Parallel()
	const parentName, childName, childID = "details-parent", "details-child", "details-child-1"
	childWf := func(ctx workflow.Context) error {
		workflow.GetSignalChannel(ctx, "done").Receive(ctx, nil)
		return nil
	}
	parentWf := func(ctx workflow.Context) error {
		ctx = workflow.WithChildOptions(ctx, workflow.ChildWorkflowOptions{
			WorkflowID: childID, StaticSummary: "child summary", StaticDetails: "child details",
		})
		return workflow.ExecuteChildWorkflow(ctx, childName).Get(ctx, nil)
	}
	e := newEnv(t, func(reg worker.Registry) {
		registerWorkflow(reg, parentName, parentWf)
		registerWorkflow(reg, childName, childWf)
	})
	run := startWorkflow(t, e, client.StartWorkflowOptions{
		ID: "details", StaticSummary: "parent summary", StaticDetails: "parent details",
		Priority: temporal.Priority{PriorityKey: 2},
	}, parentName)
	requireDetails := func(wfID, summary, details string) *workflowservice.DescribeWorkflowExecutionResponse {
		t.Helper()
		d := describeWorkflow(t, e.client, wfID, "")
		if got, err := d.GetStaticSummary(); err != nil || got != summary {
			t.Fatalf("%s: static summary %q (%v), want %q", wfID, got, err, summary)
		}
		if got, err := d.GetStaticDetails(); err != nil || got != details {
			t.Fatalf("%s: static details %q (%v), want %q", wfID, got, err, details)
		}
		raw := d.RawResponse
		start := collectHistory(t, e.client, wfID, raw.GetWorkflowExecutionInfo().GetExecution().GetRunId())[0]
		if start.GetUserMetadata().GetSummary() == nil || start.GetUserMetadata().GetDetails() == nil {
			t.Fatalf("%s: event 1 has user metadata %v", wfID, start.GetUserMetadata())
		}
		ext := raw.GetWorkflowExtendedInfo()
		if !ext.GetOriginalStartTime().AsTime().Equal(start.GetEventTime().AsTime()) {
			t.Fatalf("%s: original start time %v, event 1 at %v", wfID, ext.GetOriginalStartTime(), start.GetEventTime())
		}
		if len(ext.GetRequestIdInfos()) != 1 {
			t.Fatalf("%s: request IDs %v, want the start's", wfID, ext.GetRequestIdInfos())
		}
		for id, info := range ext.GetRequestIdInfos() {
			if id == "" || info.GetEventType() != enumspb.EVENT_TYPE_WORKFLOW_EXECUTION_STARTED || info.GetEventId() != 1 || info.GetBuffered() {
				t.Fatalf("%s: request ID %q: %v", wfID, id, info)
			}
		}
		if tq := raw.GetExecutionConfig().GetTaskQueue(); tq.GetName() != testTaskQueue || tq.GetKind() != enumspb.TASK_QUEUE_KIND_NORMAL {
			t.Fatalf("%s: task queue %v", wfID, tq)
		}
		return raw
	}
	parent := requireDetails(run.GetID(), "parent summary", "parent details")
	if got := parent.GetWorkflowExecutionInfo().GetPriority().GetPriorityKey(); got != 2 {
		t.Fatalf("priority key %d, want 2", got)
	}
	waitForCondition(t, "the child started", 5*time.Second, func() (bool, error) {
		ctx, cancel := rpcCtx(5 * time.Second)
		defer cancel()
		_, err := e.client.DescribeWorkflow(ctx, childID, "")
		return err == nil, nil
	})
	requireDetails(childID, "child summary", "child details")
	ctx, cancel := rpcCtx(5 * time.Second)
	defer cancel()
	if err := e.client.SignalWorkflow(ctx, childID, "", "done", nil); err != nil {
		t.Fatalf("signal the child: %v", err)
	}
	if err := getWorkflowResult(t, run, nil); err != nil {
		t.Fatalf("parent result: %v", err)
	}
}

// TestStickyFailureIsNotAnAttempt: as on a Temporal server
// (failWorkflowTask), a workflow task that fails while the run is sticky is
// not an attempt: the next one is attempt 1 on the normal queue, with its
// own events, and only a failure there makes the attempts after it
// transient. The SDK reports a failure only on attempt 1.
func TestStickyFailureIsNotAnAttempt(t *testing.T) {
	t.Parallel()
	const wfName = "sticky-panic-workflow"
	wf := func(ctx workflow.Context) error {
		workflow.GetSignalChannel(ctx, "boom").Receive(ctx, nil)
		panic("boom")
	}
	e := newEnv(t, func(reg worker.Registry) { registerWorkflow(reg, wfName, wf) })
	run := startWorkflow(t, e, client.StartWorkflowOptions{ID: "sticky-panic", WorkflowTaskTimeout: time.Second}, wfName)
	waitForCondition(t, "the first workflow task completed", 5*time.Second, func() (bool, error) {
		return len(eventsOf(collectHistory(t, e.client, run.GetID(), run.GetRunID()), enumspb.EVENT_TYPE_WORKFLOW_TASK_COMPLETED)) == 1, nil
	})
	ctx, cancel := rpcCtx(5 * time.Second)
	defer cancel()
	if err := e.client.SignalWorkflow(ctx, run.GetID(), run.GetRunID(), "boom", nil); err != nil {
		t.Fatalf("signal: %v", err)
	}
	waitForCondition(t, "the third attempt", 15*time.Second, func() (bool, error) {
		return describeWorkflow(t, e.client, run.GetID(), run.GetRunID()).RawResponse.GetPendingWorkflowTask().GetAttempt() >= 3, nil
	})
	events := collectHistory(t, e.client, run.GetID(), run.GetRunID())
	scheduled := eventsOf(events, enumspb.EVENT_TYPE_WORKFLOW_TASK_SCHEDULED)
	failed := eventsOf(events, enumspb.EVENT_TYPE_WORKFLOW_TASK_FAILED)
	if len(scheduled) != 3 || len(failed) != 2 {
		t.Fatalf("%d scheduled and %d failed workflow tasks, want 3 and 2", len(scheduled), len(failed))
	}
	if a := scheduled[1].GetWorkflowTaskScheduledEventAttributes(); a.GetTaskQueue().GetKind() != enumspb.TASK_QUEUE_KIND_STICKY || a.GetAttempt() != 1 {
		t.Fatalf("the task after the signal: %v attempt %d, want sticky attempt 1", a.GetTaskQueue(), a.GetAttempt())
	}
	if a := scheduled[2].GetWorkflowTaskScheduledEventAttributes(); a.GetTaskQueue().GetKind() != enumspb.TASK_QUEUE_KIND_NORMAL || a.GetAttempt() != 1 {
		t.Fatalf("the task after the sticky failure: %v attempt %d, want normal attempt 1", a.GetTaskQueue(), a.GetAttempt())
	}
	if err := e.client.TerminateWorkflow(ctx, run.GetID(), run.GetRunID(), "stop panic loop"); err != nil {
		t.Fatalf("terminate: %v", err)
	}
}

// TestUnstuckFailureIsAnAttempt: a task that names the sticky queue of a
// worker that shut down goes to the normal queue, and a worker that takes
// it there makes the run not sticky, as on a Temporal server
// (RecordWorkflowTaskStarted): its failure is an attempt, and the next
// attempt is transient.
func TestUnstuckFailureIsAnAttempt(t *testing.T) {
	t.Parallel()
	e := newEnv(t, func(worker.Registry) {})
	h := newHandWorker(t, e)
	const wfID, sticky = "unstuck-failure", "hand-sticky"
	run := startWorkflow(t, e, client.StartWorkflowOptions{ID: wfID, TaskQueue: idleTaskQueue}, "unstuck-workflow")
	wt := h.poll(1)
	if _, err := h.ws.RespondWorkflowTaskCompleted(h.ctx, &workflowservice.RespondWorkflowTaskCompletedRequest{
		Namespace: temporalcompat.Namespace, TaskToken: wt.GetTaskToken(), Identity: handIdentity,
		StickyAttributes: &taskqueuepb.StickyExecutionAttributes{
			WorkerTaskQueue:        &taskqueuepb.TaskQueue{Name: sticky, Kind: enumspb.TASK_QUEUE_KIND_STICKY, NormalName: idleTaskQueue},
			ScheduleToStartTimeout: durationpb.New(5 * time.Second),
		},
	}); err != nil {
		t.Fatalf("complete the first task: %v", err)
	}
	if _, err := h.ws.ShutdownWorker(h.ctx, &workflowservice.ShutdownWorkerRequest{
		Namespace: temporalcompat.Namespace, StickyTaskQueue: sticky, Identity: handIdentity,
	}); err != nil {
		t.Fatalf("shut the sticky worker down: %v", err)
	}
	if err := h.signal(wfID, "s"); err != nil {
		t.Fatalf("signal: %v", err)
	}
	wt = h.poll(1)
	scheduled := eventsOf(wt.GetHistory().GetEvents(), enumspb.EVENT_TYPE_WORKFLOW_TASK_SCHEDULED)
	if tq := scheduled[len(scheduled)-1].GetWorkflowTaskScheduledEventAttributes().GetTaskQueue(); tq.GetName() != sticky || tq.GetKind() != enumspb.TASK_QUEUE_KIND_STICKY {
		t.Fatalf("the task after the signal names %v, want the sticky queue %s", tq, sticky)
	}
	if _, err := h.ws.RespondWorkflowTaskFailed(h.ctx, &workflowservice.RespondWorkflowTaskFailedRequest{
		Namespace: temporalcompat.Namespace, TaskToken: wt.GetTaskToken(), Identity: handIdentity,
		Cause:   enumspb.WORKFLOW_TASK_FAILED_CAUSE_WORKFLOW_WORKER_UNHANDLED_FAILURE,
		Failure: &failurepb.Failure{Message: "boom"},
	}); err != nil {
		t.Fatalf("fail the task: %v", err)
	}
	h.poll(2)
	if failed := eventsOf(collectHistory(t, e.client, wfID, run.GetRunID()), enumspb.EVENT_TYPE_WORKFLOW_TASK_FAILED); len(failed) != 1 {
		t.Fatalf("%d WorkflowTaskFailed events, want 1 (the second attempt is transient)", len(failed))
	}
	ctx, cancel := rpcCtx(5 * time.Second)
	defer cancel()
	if err := e.client.TerminateWorkflow(ctx, wfID, run.GetRunID(), "done"); err != nil {
		t.Fatalf("terminate: %v", err)
	}
}
