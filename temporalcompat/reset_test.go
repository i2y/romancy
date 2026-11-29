package temporalcompat_test

import (
	"context"
	"errors"
	"strconv"
	"strings"
	"testing"
	"time"

	commandpb "go.temporal.io/api/command/v1"
	commonpb "go.temporal.io/api/common/v1"
	enumspb "go.temporal.io/api/enums/v1"
	historypb "go.temporal.io/api/history/v1"
	protocolpb "go.temporal.io/api/protocol/v1"
	"go.temporal.io/api/serviceerror"
	taskqueuepb "go.temporal.io/api/taskqueue/v1"
	updatepb "go.temporal.io/api/update/v1"
	workflowpb "go.temporal.io/api/workflow/v1"
	"go.temporal.io/api/workflowservice/v1"
	"go.temporal.io/sdk/client"
	"go.temporal.io/sdk/worker"
	"go.temporal.io/sdk/workflow"
	"google.golang.org/protobuf/types/known/anypb"

	"github.com/i2y/romancy/internal/storage"
	"github.com/i2y/romancy/temporalcompat"
)

const resetReason = "reset from test"

func (h *handWorker) reset(wfID, runID string, finish int64, requestID string) (string, error) {
	resp, err := h.ws.ResetWorkflowExecution(h.ctx, &workflowservice.ResetWorkflowExecutionRequest{
		Namespace:                 temporalcompat.Namespace,
		WorkflowExecution:         &commonpb.WorkflowExecution{WorkflowId: wfID, RunId: runID},
		Reason:                    resetReason,
		WorkflowTaskFinishEventId: finish,
		RequestId:                 requestID,
	})
	return resp.GetRunId(), err
}

// TestResetRefusals: ResetWorkflowExecution refuses a request as a
// Temporal server v1.28.1 does, in its order: the frontend's checks, the
// reset point's range, a point inside an event batch, a point where no
// workflow task is pending.
func TestResetRefusals(t *testing.T) {
	t.Parallel()
	e := newEnv(t, func(worker.Registry) {})
	h := newHandWorker(t, e)
	const wfID = "reset-refusals"
	run := startWorkflow(t, e, client.StartWorkflowOptions{ID: wfID, TaskQueue: idleTaskQueue}, "reset-workflow")
	terminateAtEnd(t, e, wfID, run.GetRunID())
	if err := h.complete(h.poll(1), startTimerCommand("t1")); err != nil {
		t.Fatalf("complete: %v", err)
	}
	if err := h.signal(wfID, "s"); err != nil {
		t.Fatalf("signal: %v", err)
	}
	// 1 Started, 2 WTScheduled, 3 WTStarted, 4 WTCompleted, 5 TimerStarted,
	// 6 Signaled, 7 WTScheduled.
	requireHistory(t, "base", collectHistory(t, e.client, wfID, run.GetRunID()),
		enumspb.EVENT_TYPE_WORKFLOW_EXECUTION_STARTED, enumspb.EVENT_TYPE_WORKFLOW_TASK_SCHEDULED,
		enumspb.EVENT_TYPE_WORKFLOW_TASK_STARTED, enumspb.EVENT_TYPE_WORKFLOW_TASK_COMPLETED,
		enumspb.EVENT_TYPE_TIMER_STARTED, enumspb.EVENT_TYPE_WORKFLOW_EXECUTION_SIGNALED,
		enumspb.EVENT_TYPE_WORKFLOW_TASK_SCHEDULED)

	reset := func(req *workflowservice.ResetWorkflowExecutionRequest) error {
		if req.Namespace == "" {
			req.Namespace = temporalcompat.Namespace
		}
		_, err := h.ws.ResetWorkflowExecution(h.ctx, req)
		return err
	}
	exec := &commonpb.WorkflowExecution{WorkflowId: wfID}
	requireInvalidArgumentMessage(t, "no request ID", reset(&workflowservice.ResetWorkflowExecutionRequest{
		WorkflowExecution: exec, WorkflowTaskFinishEventId: 3,
	}), "RequestId is not set on request.")
	requireInvalidArgumentMessage(t, "long request ID", reset(&workflowservice.ResetWorkflowExecutionRequest{
		WorkflowExecution: exec, WorkflowTaskFinishEventId: 3, RequestId: strings.Repeat("r", 1001),
	}), "RequestId length exceeds limit.")
	requireInvalidArgumentMessage(t, "no execution", reset(&workflowservice.ResetWorkflowExecutionRequest{
		WorkflowTaskFinishEventId: 3, RequestId: "r",
	}), "Execution is not set on request.")
	var internal *serviceerror.Internal
	if err := reset(&workflowservice.ResetWorkflowExecutionRequest{
		WorkflowExecution: exec, WorkflowTaskFinishEventId: 3, RequestId: "r", ResetReapplyType: 99, //nolint:staticcheck // the frontend checks the deprecated field
	}); !errors.As(asServiceError(err), &internal) || !strings.HasPrefix(internal.Message, "something went wrong, please retry (") {
		t.Fatalf("unknown reapply type: %v, want the masked Internal error", err) // "unknown reset reapply type: 99"
	}
	requireInvalidArgumentMessage(t, "post reset operation", reset(&workflowservice.ResetWorkflowExecutionRequest{
		WorkflowExecution: exec, WorkflowTaskFinishEventId: 3, RequestId: "r",
		PostResetOperations: []*workflowpb.PostResetOperation{{}},
	}), "unsupported post reset operation: <nil>")
	var notFound *serviceerror.NotFound
	if err := reset(&workflowservice.ResetWorkflowExecutionRequest{
		WorkflowExecution: &commonpb.WorkflowExecution{WorkflowId: "no-such-workflow"}, WorkflowTaskFinishEventId: 3, RequestId: "r",
	}); !errors.As(asServiceError(err), &notFound) {
		t.Fatalf("unknown workflow: %v", err)
	}
	for _, finish := range []int64{0, 1, 8} {
		_, err := h.reset(wfID, "", finish, "r")
		requireInvalidArgumentMessage(t, "finish out of range", err, "Workflow task finish ID must be > 1 && <= workflow last event ID.")
	}
	// The start writes the first task's scheduled event with it; a
	// completion writes its commands with it; a signal writes the task it
	// schedules with it.
	for _, finish := range []int64{2, 5, 7} {
		_, err := h.reset(wfID, "", finish, "r")
		requireInvalidArgumentMessage(t, "inside a batch", err,
			"StateRebuilder unable to Rebuild mutable state to event ID: "+strconv.FormatInt(finish-1, 10)+", version: 0, this event must be at the boundary")
	}
	_, err := h.reset(wfID, "", 6, "r") // after the timer: no task pending
	requireInvalidArgumentMessage(t, "no task pending", err, "Can only reset workflow to event ID in range [WorkflowTaskScheduled +1, WorkflowTaskStarted + 1]: 6")
	if got := collectHistory(t, e.client, wfID, ""); len(got) != 7 {
		t.Fatalf("a refused reset changed the history: %s", compact(got))
	}
}

// TestResetEvents: the reset run begins with the base run's events up to
// the reset point, with their TaskIds; a WorkflowTaskStarted for the task
// pending there when no worker started it, and its WorkflowTaskFailed
// RESET_WORKFLOW, both by the history service; the signals that came after
// the point; and a task on the normal queue. The open run is terminated by
// the resetter first, which writes the buffered signal it reapplies.
func TestResetEvents(t *testing.T) {
	t.Parallel()
	e := newEnv(t, func(worker.Registry) {})
	h := newHandWorker(t, e)
	const wfID = "reset-events"
	run := startWorkflow(t, e, client.StartWorkflowOptions{ID: wfID, TaskQueue: idleTaskQueue}, "reset-workflow")
	wt := h.poll(1) // 3 WTStarted
	if err := h.signal(wfID, "late"); err != nil {
		t.Fatalf("signal: %v", err)
	}
	base := collectHistory(t, e.client, wfID, run.GetRunID())
	resetRunID, err := h.reset(wfID, run.GetRunID(), 3, "reset-1")
	if err != nil {
		t.Fatalf("reset: %v", err)
	}
	terminateAtEnd(t, e, wfID, resetRunID)
	if err := h.complete(wt); err == nil {
		t.Fatalf("the base run's task completed after the reset terminated the run")
	}

	closed := collectHistory(t, e.client, wfID, run.GetRunID())
	requireHistory(t, "base", closed,
		enumspb.EVENT_TYPE_WORKFLOW_EXECUTION_STARTED, enumspb.EVENT_TYPE_WORKFLOW_TASK_SCHEDULED,
		enumspb.EVENT_TYPE_WORKFLOW_TASK_STARTED, enumspb.EVENT_TYPE_WORKFLOW_TASK_FAILED,
		enumspb.EVENT_TYPE_WORKFLOW_EXECUTION_SIGNALED, enumspb.EVENT_TYPE_WORKFLOW_EXECUTION_TERMINATED)
	term := closed[5].GetWorkflowExecutionTerminatedEventAttributes()
	if term.GetReason() != resetReason || term.GetIdentity() != "history-resetter" || term.GetDetails() != nil {
		t.Fatalf("terminated: %v", term)
	}

	got := collectHistory(t, e.client, wfID, resetRunID)
	requireHistory(t, "reset run", got,
		enumspb.EVENT_TYPE_WORKFLOW_EXECUTION_STARTED, enumspb.EVENT_TYPE_WORKFLOW_TASK_SCHEDULED,
		enumspb.EVENT_TYPE_WORKFLOW_TASK_STARTED, enumspb.EVENT_TYPE_WORKFLOW_TASK_FAILED,
		enumspb.EVENT_TYPE_WORKFLOW_EXECUTION_SIGNALED, enumspb.EVENT_TYPE_WORKFLOW_TASK_SCHEDULED)
	for i := range 2 {
		if got[i].GetTaskId() != base[i].GetTaskId() || !got[i].GetEventTime().AsTime().Equal(base[i].GetEventTime().AsTime()) {
			t.Fatalf("event %d: TaskId %d at %v, want the base run's %d at %v", i+1,
				got[i].GetTaskId(), got[i].GetEventTime().AsTime(), base[i].GetTaskId(), base[i].GetEventTime().AsTime())
		}
	}
	for i := 2; i < len(got); i++ {
		if got[i].GetTaskId() <= got[i-1].GetTaskId() {
			t.Fatalf("event %d: TaskId %d after %d", i+1, got[i].GetTaskId(), got[i-1].GetTaskId())
		}
	}
	started := got[2].GetWorkflowTaskStartedEventAttributes()
	if started.GetScheduledEventId() != 2 || started.GetIdentity() != "history-service" || started.GetRequestId() != "emptyUuid" {
		t.Fatalf("started: %v", started)
	}
	failed := got[3].GetWorkflowTaskFailedEventAttributes()
	if failed.GetScheduledEventId() != 2 || failed.GetStartedEventId() != 3 ||
		failed.GetCause() != enumspb.WORKFLOW_TASK_FAILED_CAUSE_RESET_WORKFLOW || failed.GetIdentity() != "history-service" ||
		failed.GetBaseRunId() != run.GetRunID() || failed.GetNewRunId() != resetRunID || failed.GetForkEventVersion() != 0 ||
		failed.GetFailure().GetMessage() != resetReason || failed.GetFailure().GetResetWorkflowFailureInfo() == nil ||
		failed.GetFailure().GetSource() != "" {
		t.Fatalf("failed: %v", failed)
	}
	if s := got[4].GetWorkflowExecutionSignaledEventAttributes(); s.GetSignalName() != "late" || s.GetIdentity() != handIdentity {
		t.Fatalf("signaled: %v", s)
	}
	sched := got[5].GetWorkflowTaskScheduledEventAttributes()
	if sched.GetAttempt() != 1 || sched.GetTaskQueue().GetName() != idleTaskQueue || sched.GetTaskQueue().GetKind() != enumspb.TASK_QUEUE_KIND_NORMAL {
		t.Fatalf("scheduled: %v", sched)
	}

	// The reset run's task has the reapplied signal; the worker sees the
	// reset's events since the last task it completed (none).
	next := h.poll(1)
	if next.GetWorkflowExecution().GetRunId() != resetRunID || next.GetPreviousStartedEventId() != 0 || next.GetStartedEventId() != 7 {
		t.Fatalf("polled %v previous %d started %d", next.GetWorkflowExecution(), next.GetPreviousStartedEventId(), next.GetStartedEventId())
	}
	if err := h.complete(next, completeCommand(nil)); err != nil {
		t.Fatalf("complete the reset run: %v", err)
	}
}

// TestResetRepeatsByRequestID: as on a Temporal server, a reset whose
// request ID created the current run is a repeat: it gets that run.
func TestResetRepeatsByRequestID(t *testing.T) {
	t.Parallel()
	e := newEnv(t, func(worker.Registry) {})
	h := newHandWorker(t, e)
	const wfID = "reset-repeat"
	run := startWorkflow(t, e, client.StartWorkflowOptions{ID: wfID, TaskQueue: idleTaskQueue}, "reset-workflow")
	h.poll(1) // a task scheduled and started apart: event 2 ends a batch
	first, err := h.reset(wfID, run.GetRunID(), 3, "reset-once")
	if err != nil {
		t.Fatalf("reset: %v", err)
	}
	terminateAtEnd(t, e, wfID, first)
	again, err := h.reset(wfID, run.GetRunID(), 3, "reset-once")
	if err != nil || again != first {
		t.Fatalf("repeated reset: %q, %v; want %q", again, err, first)
	}
	other, err := h.reset(wfID, run.GetRunID(), 3, "reset-twice")
	if err != nil || other == first {
		t.Fatalf("second reset: %q, %v", other, err)
	}
	terminateAtEnd(t, e, wfID, other)
	if term := collectHistory(t, e.client, wfID, first); term[len(term)-1].GetEventType() != enumspb.EVENT_TYPE_WORKFLOW_EXECUTION_TERMINATED {
		t.Fatalf("the first reset run is open after the second reset: %s", compact(term))
	}
}

// TestResetRefusesPendingChildren: a reset point with a child workflow
// pending is refused, as a Temporal server refuses it when
// AllowResetWithPendingChildren is off.
const (
	evChildInitiated  = enumspb.EVENT_TYPE_START_CHILD_WORKFLOW_EXECUTION_INITIATED
	evChildStarted    = enumspb.EVENT_TYPE_CHILD_WORKFLOW_EXECUTION_STARTED
	evChildTerminated = enumspb.EVENT_TYPE_CHILD_WORKFLOW_EXECUTION_TERMINATED
)

// unservedChildQueue is a task queue that no process of the tests serves:
// a child started there stays open until the test closes it.
const unservedChildQueue = idleTaskQueue + "-children"

// childStartCommand starts the child wfID+"-child" on unservedChildQueue,
// terminated when its parent closes.
func childStartCommand(wfID string) *commandpb.Command {
	return childCommand(&commandpb.StartChildWorkflowExecutionCommandAttributes{
		WorkflowId: wfID + "-child", TaskQueue: &taskqueuepb.TaskQueue{Name: unservedChildQueue},
		ParentClosePolicy: enumspb.PARENT_CLOSE_POLICY_TERMINATE,
	})
}

// parentWithChild starts wfID, whose first task starts a child that stays
// open, and completes the task after the child's start: 1 Started, 2
// WTSched, 3 WTStarted, 4 WTDone, 5 Initiated, 6 ChildStarted, 7 WTSched,
// 8 WTStarted, 9 WTDone. It returns the run's ID.
func parentWithChild(t *testing.T, wfID string) (*env, *handWorker, string) {
	t.Helper()
	e := newEnv(t, func(worker.Registry) {})
	h := newHandWorker(t, e)
	run := startWorkflow(t, e, client.StartWorkflowOptions{ID: wfID, TaskQueue: idleTaskQueue}, "reset-workflow")
	terminateAtEnd(t, e, wfID, "")
	terminateAtEnd(t, e, wfID+"-child", "")
	if err := h.complete(h.poll(1), childStartCommand(wfID)); err != nil {
		t.Fatalf("complete with the child's start: %v", err)
	}
	if err := h.complete(h.poll(1)); err != nil {
		t.Fatalf("complete the task after the child's start: %v", err)
	}
	requireHistory(t, "the parent", collectHistory(t, e.client, wfID, run.GetRunID()),
		evStarted, evWTSched, evWTStarted, evWTDone, evChildInitiated, evChildStarted, evWTSched, evWTStarted, evWTDone)
	return e, h, run.GetRunID()
}

// waitInstanceEnded waits for the romancy instance of runID to end: the
// run's driver has taken its close steps.
func waitInstanceEnded(t *testing.T, e *env, runID string) {
	t.Helper()
	waitForCondition(t, "the instance of run "+runID+" ends", 10*time.Second, func() (bool, error) {
		inst, err := e.app.Storage().GetInstance(context.Background(), runID)
		if err != nil || inst == nil {
			return false, err
		}
		return inst.Status == storage.StatusCompleted || inst.Status == storage.StatusFailed || inst.Status == storage.StatusCancelled, nil
	})
}

// TestResetTakesOverPendingChildren: as on a Temporal server with its
// default AllowResetWithPendingChildren, a reset to a point after a
// child's start leaves the child running (the terminate of the base run
// applies no parent close policy: processCloseExecution), the reset run
// has the child pending, and the child's close reaches the open run
// through every reset in between (RecordChildExecutionCompleted follows
// the closed parent's ResetRunId).
func TestResetTakesOverPendingChildren(t *testing.T) {
	t.Parallel()
	const wfID = "reset-children"
	childID := wfID + "-child"
	e, h, baseRunID := parentWithChild(t, wfID)
	r1, err := h.reset(wfID, baseRunID, 9, "r1")
	if err != nil {
		t.Fatalf("reset after the child's start: %v", err)
	}
	waitInstanceEnded(t, e, baseRunID)
	if s := describeRaw(t, e, childID, "").GetWorkflowExecutionInfo().GetStatus(); s != enumspb.WORKFLOW_EXECUTION_STATUS_RUNNING {
		t.Fatalf("the child is %s after the reset, want it running", s)
	}
	requireHistory(t, "the reset run", collectHistory(t, e.client, wfID, r1),
		evStarted, evWTSched, evWTStarted, evWTDone, evChildInitiated, evChildStarted, evWTSched, evWTStarted, evWTFailed, evWTSched)
	if p := describeRaw(t, e, wfID, r1).GetPendingChildren(); len(p) != 1 || p[0].GetWorkflowId() != childID || p[0].GetInitiatedId() != 5 {
		t.Fatalf("the reset run's pending children: %v", p)
	}
	if err := h.complete(h.poll(1)); err != nil { // 11 WTStarted, 12 WTDone
		t.Fatalf("complete the reset run's task: %v", err)
	}
	r2, err := h.reset(wfID, r1, 12, "r2")
	if err != nil {
		t.Fatalf("reset the reset run: %v", err)
	}
	if err := h.terminate(childID, ""); err != nil {
		t.Fatalf("terminate the child: %v", err)
	}
	wt := h.poll(1)
	events := wt.GetHistory().GetEvents()
	if wt.GetWorkflowExecution().GetRunId() != r2 {
		t.Fatalf("polled the task of run %s, want the second reset's, %s", wt.GetWorkflowExecution().GetRunId(), r2)
	}
	requireHistory(t, "the task after the child's close", events,
		evStarted, evWTSched, evWTStarted, evWTDone, evChildInitiated, evChildStarted, evWTSched, evWTStarted, evWTFailed,
		evWTSched, evWTStarted, evWTFailed, evWTSched, evChildTerminated, evWTStarted)
	if a := events[13].GetChildWorkflowExecutionTerminatedEventAttributes(); a.GetInitiatedEventId() != 5 || a.GetStartedEventId() != 6 ||
		a.GetWorkflowExecution().GetWorkflowId() != childID {
		t.Fatalf("the child's close: %v", a)
	}
}

// TestResetRunAppliesItsParentClosePolicy: the children a reset run took
// over are its own: its close applies their parent close policy.
func TestResetRunAppliesItsParentClosePolicy(t *testing.T) {
	t.Parallel()
	const wfID = "reset-children-close"
	childID := wfID + "-child"
	e, h, baseRunID := parentWithChild(t, wfID)
	if _, err := h.reset(wfID, baseRunID, 9, "r1"); err != nil {
		t.Fatalf("reset after the child's start: %v", err)
	}
	if err := h.terminate(wfID, ""); err != nil {
		t.Fatalf("terminate the reset run: %v", err)
	}
	waitForStatus(t, e, childID, enumspb.WORKFLOW_EXECUTION_STATUS_TERMINATED)
	if a := lastEvent(t, e, childID, "").GetWorkflowExecutionTerminatedEventAttributes(); a.GetReason() != "by parent close policy" || a.GetIdentity() != "history-service" {
		t.Fatalf("the child's terminate: %v", a)
	}
}

// TestResetOfAnOlderRunAppliesTheParentClosePolicy: as on a Temporal
// server, a reset of a run that is not the current one terminates the
// current run without a ResetRunId of its own, so that run applies its
// parent close policy (processCloseExecution); the child's close then
// reaches the new reset run, which has it pending, through the base run's
// ResetRunId.
func TestResetOfAnOlderRunAppliesTheParentClosePolicy(t *testing.T) {
	t.Parallel()
	const wfID = "reset-older-run"
	childID := wfID + "-child"
	e, h, baseRunID := parentWithChild(t, wfID)
	if _, err := h.reset(wfID, baseRunID, 9, "r1"); err != nil {
		t.Fatalf("reset after the child's start: %v", err)
	}
	r2, err := h.reset(wfID, baseRunID, 9, "r2") // the base run again: the first reset's run is terminated
	if err != nil {
		t.Fatalf("reset the base run again: %v", err)
	}
	waitForStatus(t, e, childID, enumspb.WORKFLOW_EXECUTION_STATUS_TERMINATED)
	if a := lastEvent(t, e, childID, "").GetWorkflowExecutionTerminatedEventAttributes(); a.GetReason() != "by parent close policy" {
		t.Fatalf("the child's terminate: %v", a)
	}
	var events []*historypb.HistoryEvent
	waitForCondition(t, "the child's close in the second reset's run", 5*time.Second, func() (bool, error) {
		events = collectHistory(t, e.client, wfID, r2)
		return len(events) >= 11, nil
	})
	requireHistory(t, "the second reset's run", events, evStarted, evWTSched, evWTStarted, evWTDone, evChildInitiated, evChildStarted,
		evWTSched, evWTStarted, evWTFailed, evWTSched, evChildTerminated)
	if a := events[10].GetChildWorkflowExecutionTerminatedEventAttributes(); a.GetInitiatedEventId() != 5 || a.GetStartedEventId() != 6 {
		t.Fatalf("the child's close: %v", a)
	}
}

// TestResetDescribe: the reset run shows the reset as its last, starts and
// counts its timeouts at the reset, and the base run points at it. Its
// activities pending at the reset point are scheduled again at the reset.
func TestResetDescribe(t *testing.T) {
	t.Parallel()
	e := newEnv(t, func(worker.Registry) {})
	h := newHandWorker(t, e)
	const wfID = "reset-describe"
	run := startWorkflow(t, e, client.StartWorkflowOptions{
		ID: wfID, TaskQueue: idleTaskQueue, WorkflowExecutionTimeout: time.Hour, WorkflowRunTimeout: 30 * time.Minute,
	}, "reset-workflow")
	if err := h.complete(h.poll(1), scheduleActivityCommand("a1", nil)); err != nil {
		t.Fatalf("complete: %v", err)
	}
	if err := h.signal(wfID, "s"); err != nil {
		t.Fatalf("signal: %v", err)
	}
	if err := h.complete(h.poll(1)); err != nil {
		t.Fatalf("complete: %v", err)
	}
	events := collectHistory(t, e.client, wfID, run.GetRunID())
	scheduled := events[4]
	if scheduled.GetEventType() != enumspb.EVENT_TYPE_ACTIVITY_TASK_SCHEDULED {
		t.Fatalf("history: %s", compact(events))
	}
	before := time.Now()
	time.Sleep(10 * time.Millisecond)
	resetRunID, err := h.reset(wfID, "", events[len(events)-1].GetEventId(), "r")
	if err != nil {
		t.Fatalf("reset: %v", err)
	}
	terminateAtEnd(t, e, wfID, resetRunID)

	desc := describeRaw(t, e, wfID, resetRunID)
	info, ext := desc.GetWorkflowExecutionInfo(), desc.GetWorkflowExtendedInfo()
	start := info.GetStartTime().AsTime()
	switch {
	case start.Before(before):
		t.Fatalf("start time %v before the reset", start)
	case !ext.GetLastResetTime().AsTime().Equal(start):
		t.Fatalf("last reset time %v, want the start %v", ext.GetLastResetTime().AsTime(), start)
	case ext.GetOriginalStartTime().AsTime().Equal(start) || !ext.GetOriginalStartTime().AsTime().Equal(events[0].GetEventTime().AsTime()):
		t.Fatalf("original start time %v, want the base run's %v", ext.GetOriginalStartTime().AsTime(), events[0].GetEventTime().AsTime())
	case !ext.GetExecutionExpirationTime().AsTime().Equal(start.Add(time.Hour)):
		t.Fatalf("execution expiration %v, want an hour after the reset %v", ext.GetExecutionExpirationTime().AsTime(), start)
	case !ext.GetRunExpirationTime().AsTime().Equal(start.Add(30 * time.Minute)):
		t.Fatalf("run expiration %v, want 30 minutes after the reset %v", ext.GetRunExpirationTime().AsTime(), start)
	case info.GetFirstRunId() != run.GetRunID():
		t.Fatalf("first run %q", info.GetFirstRunId())
	}
	pending := desc.GetPendingActivities()
	if len(pending) != 1 || !pending[0].GetScheduledTime().AsTime().Equal(start) {
		t.Fatalf("pending activities: %v", pending)
	}
	baseDesc := describeRaw(t, e, wfID, run.GetRunID())
	if got := baseDesc.GetWorkflowExtendedInfo().GetResetRunId(); got != resetRunID {
		t.Fatalf("base run's reset run %q, want %q", got, resetRunID)
	}
	if baseDesc.GetWorkflowExtendedInfo().GetLastResetTime() != nil {
		t.Fatalf("the base run shows a reset of its own")
	}
	// The worker gets the reset run's attempt of the activity.
	at := h.pollActivity(1)
	if at.GetWorkflowExecution().GetRunId() != resetRunID || !at.GetScheduledTime().AsTime().Equal(start) {
		t.Fatalf("activity task of %v scheduled %v", at.GetWorkflowExecution(), at.GetScheduledTime().AsTime())
	}
}

// TestResetReappliesFromContinuedRuns: the runs that continued the base
// run as new give their signals to the reset, and the current one is
// terminated by the resetter.
func TestResetReappliesFromContinuedRuns(t *testing.T) {
	t.Parallel()
	e := newEnv(t, func(worker.Registry) {})
	h := newHandWorker(t, e)
	const wfID = "reset-continued"
	run := startWorkflow(t, e, client.StartWorkflowOptions{ID: wfID, TaskQueue: idleTaskQueue}, "reset-workflow")
	if err := h.complete(h.poll(1), &commandpb.Command{
		CommandType: enumspb.COMMAND_TYPE_CONTINUE_AS_NEW_WORKFLOW_EXECUTION,
		Attributes: &commandpb.Command_ContinueAsNewWorkflowExecutionCommandAttributes{ContinueAsNewWorkflowExecutionCommandAttributes: &commandpb.ContinueAsNewWorkflowExecutionCommandAttributes{
			WorkflowType: &commonpb.WorkflowType{Name: "reset-workflow"}, TaskQueue: &taskqueuepb.TaskQueue{Name: idleTaskQueue},
		}},
	}); err != nil {
		t.Fatalf("continue as new: %v", err)
	}
	if err := h.signal(wfID, "to-second-run"); err != nil {
		t.Fatalf("signal: %v", err)
	}
	events := collectHistory(t, e.client, wfID, run.GetRunID())
	second := events[len(events)-1].GetWorkflowExecutionContinuedAsNewEventAttributes().GetNewExecutionRunId()
	resetRunID, err := h.reset(wfID, run.GetRunID(), 4, "r")
	if err != nil {
		t.Fatalf("reset: %v", err)
	}
	terminateAtEnd(t, e, wfID, resetRunID)
	closed := collectHistory(t, e.client, wfID, second)
	if a := closed[len(closed)-1].GetWorkflowExecutionTerminatedEventAttributes(); a.GetIdentity() != "history-resetter" {
		t.Fatalf("second run: %s", compact(closed))
	}
	got := collectHistory(t, e.client, wfID, resetRunID)
	requireHistory(t, "reset run", got,
		enumspb.EVENT_TYPE_WORKFLOW_EXECUTION_STARTED, enumspb.EVENT_TYPE_WORKFLOW_TASK_SCHEDULED,
		enumspb.EVENT_TYPE_WORKFLOW_TASK_STARTED, enumspb.EVENT_TYPE_WORKFLOW_TASK_FAILED,
		enumspb.EVENT_TYPE_WORKFLOW_EXECUTION_SIGNALED, enumspb.EVENT_TYPE_WORKFLOW_TASK_SCHEDULED)
	if got[4].GetWorkflowExecutionSignaledEventAttributes().GetSignalName() != "to-second-run" {
		t.Fatalf("reapplied: %v", got[4])
	}
	if got[0].GetWorkflowExecutionStartedEventAttributes().GetOriginalExecutionRunId() != run.GetRunID() {
		t.Fatalf("event 1 is not the base run's: %v", got[0])
	}
}

// TestResetReappliesAnUpdate: an update the base run accepted after the
// reset point is admitted again in the reset run by an UpdateAdmitted
// event, which is how the worker gets it (no protocol message), and its
// accepted event then carries no request.
func TestResetReappliesAnUpdate(t *testing.T) {
	t.Parallel()
	e := newEnv(t, func(worker.Registry) {})
	h := newHandWorker(t, e)
	const wfID = "reset-update"
	run := startWorkflow(t, e, client.StartWorkflowOptions{ID: wfID, TaskQueue: idleTaskQueue}, "reset-workflow")
	if err := h.complete(h.poll(1)); err != nil {
		t.Fatalf("complete: %v", err)
	}
	accept := func(wt *workflowservice.PollWorkflowTaskQueueResponse, seq int64) error {
		acceptance, _ := anypb.New(&updatepb.Acceptance{AcceptedRequestMessageId: "u1/request", AcceptedRequestSequencingEventId: seq})
		_, err := h.ws.RespondWorkflowTaskCompleted(h.ctx, &workflowservice.RespondWorkflowTaskCompletedRequest{
			Namespace: temporalcompat.Namespace, TaskToken: wt.GetTaskToken(), Identity: handIdentity,
			Messages: []*protocolpb.Message{{Id: "u1/accept", ProtocolInstanceId: "u1", Body: acceptance}},
		})
		return err
	}
	done := make(chan error, 1)
	go func() { done <- h.update(wfID, "u1") }()
	wt := h.poll(1)
	if len(wt.GetMessages()) != 1 {
		t.Fatalf("messages: %v", wt.GetMessages())
	}
	if err := accept(wt, wt.GetStartedEventId()-1); err != nil {
		t.Fatalf("accept: %v", err)
	}
	if err := <-done; err != nil {
		t.Fatalf("update: %v", err)
	}
	resetRunID, err := h.reset(wfID, run.GetRunID(), 4, "r")
	if err != nil {
		t.Fatalf("reset: %v", err)
	}
	terminateAtEnd(t, e, wfID, resetRunID)
	got := collectHistory(t, e.client, wfID, resetRunID)
	requireHistory(t, "reset run", got,
		enumspb.EVENT_TYPE_WORKFLOW_EXECUTION_STARTED, enumspb.EVENT_TYPE_WORKFLOW_TASK_SCHEDULED,
		enumspb.EVENT_TYPE_WORKFLOW_TASK_STARTED, enumspb.EVENT_TYPE_WORKFLOW_TASK_FAILED,
		enumspb.EVENT_TYPE_WORKFLOW_EXECUTION_UPDATE_ADMITTED, enumspb.EVENT_TYPE_WORKFLOW_TASK_SCHEDULED)
	admitted := got[4].GetWorkflowExecutionUpdateAdmittedEventAttributes()
	if admitted.GetRequest().GetMeta().GetUpdateId() != "u1" || admitted.GetOrigin() != enumspb.UPDATE_ADMITTED_EVENT_ORIGIN_REAPPLY {
		t.Fatalf("admitted: %v", admitted)
	}
	wt = h.poll(1)
	if len(wt.GetMessages()) != 0 {
		t.Fatalf("the reset run's task has messages: %v", wt.GetMessages())
	}
	if err := accept(wt, got[4].GetEventId()); err != nil {
		t.Fatalf("accept in the reset run: %v", err)
	}
	got = collectHistory(t, e.client, wfID, resetRunID)
	last := got[len(got)-1].GetWorkflowExecutionUpdateAcceptedEventAttributes()
	if last == nil || last.GetAcceptedRequest() != nil || last.GetAcceptedRequestMessageId() != "u1/request" || last.GetProtocolInstanceId() != "u1" {
		t.Fatalf("accepted in the reset run: %s %v", compact(got), last)
	}
}

// TestResetWithSDKWorker: the Go SDK replays a reset run from its first
// event: it gets the signal the reset reapplied and the one that came
// after, and returns.
func TestResetWithSDKWorker(t *testing.T) {
	t.Parallel()
	e := newEnv(t, func(r worker.Registry) {
		registerWorkflow(r, "reset-signals", func(ctx workflow.Context) (string, error) {
			ch := workflow.GetSignalChannel(ctx, "s")
			var a, b string
			ch.Receive(ctx, &a)
			ch.Receive(ctx, &b)
			return a + "+" + b, nil
		})
	})
	const wfID = "reset-sdk"
	run := startWorkflow(t, e, client.StartWorkflowOptions{ID: wfID}, "reset-signals")
	ctx, cancel := rpcCtx(10 * time.Second)
	defer cancel()
	if err := e.client.SignalWorkflow(ctx, wfID, run.GetRunID(), "s", "a"); err != nil {
		t.Fatalf("signal: %v", err)
	}
	var first int64
	waitForCondition(t, "the signal's task", 5*time.Second, func() (bool, error) {
		events := collectHistory(t, e.client, wfID, run.GetRunID())
		n := 0
		for _, ev := range events {
			if ev.GetEventType() == enumspb.EVENT_TYPE_WORKFLOW_TASK_COMPLETED {
				n++
				if n == 1 {
					first = ev.GetEventId()
				}
			}
		}
		return n >= 2, nil
	})
	resp, err := e.client.ResetWorkflowExecution(ctx, &workflowservice.ResetWorkflowExecutionRequest{
		Namespace: temporalcompat.Namespace, WorkflowExecution: &commonpb.WorkflowExecution{WorkflowId: wfID, RunId: run.GetRunID()},
		Reason: resetReason, WorkflowTaskFinishEventId: first, RequestId: "sdk-reset",
	})
	if err != nil {
		t.Fatalf("reset: %v", err)
	}
	if err := e.client.SignalWorkflow(ctx, wfID, "", "s", "b"); err != nil {
		t.Fatalf("signal the reset run: %v", err)
	}
	var result string
	if err := e.client.GetWorkflow(ctx, wfID, resp.GetRunId()).Get(ctx, &result); err != nil || result != "a+b" {
		t.Fatalf("result %q, %v; want a+b", result, err)
	}
}

// TestResetAtARetry: a reset at the started event of a retry, which its
// completion wrote with its scheduled event, writes no events for the
// task, as a Temporal server writes none for a transient task's failure;
// the reset run's attempts start again.
func TestResetAtARetry(t *testing.T) {
	t.Parallel()
	e := newEnv(t, func(worker.Registry) {})
	h := newHandWorker(t, e)
	const wfID = "reset-retry"
	run := startWorkflow(t, e, client.StartWorkflowOptions{ID: wfID, TaskQueue: idleTaskQueue}, "reset-workflow")
	h.fail(h.poll(1))
	if err := h.complete(h.poll(2), startTimerCommand("t1")); err != nil {
		t.Fatalf("complete the retry: %v", err)
	}
	// 4 WTFailed, 5 WTScheduled attempt 2, 6 WTStarted, 7 WTCompleted.
	resetRunID, err := h.reset(wfID, run.GetRunID(), 7, "r")
	if err != nil {
		t.Fatalf("reset: %v", err)
	}
	terminateAtEnd(t, e, wfID, resetRunID)
	wt := h.poll(1)
	if wt.GetWorkflowExecution().GetRunId() != resetRunID {
		t.Fatalf("polled %v", wt.GetWorkflowExecution())
	}
	got := collectHistory(t, e.client, wfID, resetRunID)
	requireHistory(t, "reset run", got,
		enumspb.EVENT_TYPE_WORKFLOW_EXECUTION_STARTED, enumspb.EVENT_TYPE_WORKFLOW_TASK_SCHEDULED,
		enumspb.EVENT_TYPE_WORKFLOW_TASK_STARTED, enumspb.EVENT_TYPE_WORKFLOW_TASK_FAILED,
		enumspb.EVENT_TYPE_WORKFLOW_TASK_SCHEDULED, enumspb.EVENT_TYPE_WORKFLOW_TASK_STARTED,
		enumspb.EVENT_TYPE_WORKFLOW_TASK_SCHEDULED, enumspb.EVENT_TYPE_WORKFLOW_TASK_STARTED)
	if a := got[6].GetWorkflowTaskScheduledEventAttributes(); a.GetAttempt() != 1 || a.GetTaskQueue().GetKind() != enumspb.TASK_QUEUE_KIND_NORMAL {
		t.Fatalf("the reset run's task: %v", a)
	}
	if err := h.complete(wt, completeCommand(nil)); err != nil {
		t.Fatalf("complete the reset run: %v", err)
	}
}

// TestResetAtAPendingRetry: a reset where a retry is pending after a failed
// task writes the retry as a task of its own (scheduled, started by the
// history service) before it fails it, as a Temporal server converts the
// retry it rebuilt; the signal after the point is reapplied.
func TestResetAtAPendingRetry(t *testing.T) {
	t.Parallel()
	e := newEnv(t, func(worker.Registry) {})
	h := newHandWorker(t, e)
	const wfID = "reset-pending-retry"
	run := startWorkflow(t, e, client.StartWorkflowOptions{
		ID: wfID, TaskQueue: idleTaskQueue, WorkflowTaskTimeout: 7 * time.Second,
	}, "reset-workflow")
	h.fail(h.poll(1))
	if err := h.signal(wfID, "after-failure"); err != nil {
		t.Fatalf("signal: %v", err)
	}
	// 4 WTFailed, 5 Signaled: the retry has no events.
	resetRunID, err := h.reset(wfID, run.GetRunID(), 5, "r")
	if err != nil {
		t.Fatalf("reset: %v", err)
	}
	terminateAtEnd(t, e, wfID, resetRunID)
	got := collectHistory(t, e.client, wfID, resetRunID)
	requireHistory(t, "reset run", got,
		enumspb.EVENT_TYPE_WORKFLOW_EXECUTION_STARTED, enumspb.EVENT_TYPE_WORKFLOW_TASK_SCHEDULED,
		enumspb.EVENT_TYPE_WORKFLOW_TASK_STARTED, enumspb.EVENT_TYPE_WORKFLOW_TASK_FAILED,
		enumspb.EVENT_TYPE_WORKFLOW_TASK_SCHEDULED, enumspb.EVENT_TYPE_WORKFLOW_TASK_STARTED,
		enumspb.EVENT_TYPE_WORKFLOW_TASK_FAILED, enumspb.EVENT_TYPE_WORKFLOW_EXECUTION_SIGNALED,
		enumspb.EVENT_TYPE_WORKFLOW_TASK_SCHEDULED)
	sched := got[4].GetWorkflowTaskScheduledEventAttributes()
	if sched.GetAttempt() != 1 || sched.GetTaskQueue().GetName() != idleTaskQueue ||
		sched.GetTaskQueue().GetKind() != enumspb.TASK_QUEUE_KIND_NORMAL || sched.GetStartToCloseTimeout().AsDuration() != 7*time.Second {
		t.Fatalf("the converted retry: %v", sched)
	}
	if !got[4].GetEventTime().AsTime().Equal(got[5].GetEventTime().AsTime()) {
		t.Fatalf("the converted retry was not started as it was scheduled")
	}
	if s := got[5].GetWorkflowTaskStartedEventAttributes(); s.GetScheduledEventId() != 5 || s.GetIdentity() != "history-service" || s.GetRequestId() != "emptyUuid" {
		t.Fatalf("started: %v", s)
	}
	if f := got[6].GetWorkflowTaskFailedEventAttributes(); f.GetScheduledEventId() != 5 || f.GetStartedEventId() != 6 ||
		f.GetCause() != enumspb.WORKFLOW_TASK_FAILED_CAUSE_RESET_WORKFLOW {
		t.Fatalf("failed: %v", f)
	}
	if err := h.complete(h.poll(1), completeCommand(nil)); err != nil {
		t.Fatalf("complete the reset run: %v", err)
	}
}
