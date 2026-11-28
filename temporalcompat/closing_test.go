package temporalcompat_test

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	commonpb "go.temporal.io/api/common/v1"
	enumspb "go.temporal.io/api/enums/v1"
	"go.temporal.io/api/serviceerror"
	taskqueuepb "go.temporal.io/api/taskqueue/v1"
	updatepb "go.temporal.io/api/update/v1"
	"go.temporal.io/api/workflowservice/v1"
	"go.temporal.io/sdk/client"
	"go.temporal.io/sdk/worker"

	"github.com/i2y/romancy/temporalcompat"
)

// requireClosing: a Temporal server's ErrWorkflowClosing.
func requireClosing(t *testing.T, what string, err error) {
	t.Helper()
	var busy *serviceerror.ResourceExhausted
	if !errors.As(asServiceError(err), &busy) || busy.Cause != enumspb.RESOURCE_EXHAUSTED_CAUSE_BUSY_WORKFLOW ||
		busy.Message != "workflow operation can not be applied because workflow is closing" {
		t.Fatalf("%s: %v, want ResourceExhausted BUSY_WORKFLOW (the workflow is closing)", what, err)
	}
}

func (h *handWorker) signal(wfID, name string) error {
	_, err := h.ws.SignalWorkflowExecution(h.ctx, &workflowservice.SignalWorkflowExecutionRequest{
		Namespace: temporalcompat.Namespace, WorkflowExecution: &commonpb.WorkflowExecution{WorkflowId: wfID},
		SignalName: name, Identity: handIdentity,
	})
	return err
}

func (h *handWorker) update(wfID, id string) error {
	ctx, cancel := context.WithTimeout(h.ctx, 5*time.Second)
	defer cancel()
	_, err := h.ws.UpdateWorkflowExecution(ctx, &workflowservice.UpdateWorkflowExecutionRequest{
		Namespace: temporalcompat.Namespace, WorkflowExecution: &commonpb.WorkflowExecution{WorkflowId: wfID},
		Request:    &updatepb.Request{Meta: &updatepb.Meta{UpdateId: id, Identity: handIdentity}, Input: &updatepb.Input{Name: "u"}},
		WaitPolicy: &updatepb.WaitPolicy{LifecycleStage: enumspb.UPDATE_WORKFLOW_EXECUTION_LIFECYCLE_STAGE_ACCEPTED},
	})
	return err
}

// TestSignalsWaitWhileWorkflowCloses: as on a Temporal server, once a task
// that closed the workflow failed with UNHANDLED_COMMAND, signals and
// updates wait (ErrWorkflowClosing) while a worker has the next task, so
// that it can close the workflow.
func TestSignalsWaitWhileWorkflowCloses(t *testing.T) {
	t.Parallel()
	e := newEnv(t, func(worker.Registry) {})
	h := newHandWorker(t, e)
	const wfID = "closing-signals"
	run := startWorkflow(t, e, client.StartWorkflowOptions{ID: wfID, TaskQueue: idleTaskQueue}, "closing-workflow")
	first := h.poll(1)
	if err := h.signal(wfID, "during-first"); err != nil {
		t.Fatalf("signal while the first task runs: %v", err)
	}
	if err := h.complete(first, completeCommand(nil)); err == nil {
		t.Fatal("the first task closed the workflow while a signal waited")
	}
	if cause := lastTaskFailedCause(t, e, run.GetID(), run.GetRunID()); cause != enumspb.WORKFLOW_TASK_FAILED_CAUSE_UNHANDLED_COMMAND {
		t.Fatalf("the first task failed with %v, want UNHANDLED_COMMAND", cause)
	}
	second := h.poll(1)
	requireClosing(t, "signal while the next task runs", h.signal(wfID, "while-closing"))
	_, err := h.ws.SignalWithStartWorkflowExecution(h.ctx, &workflowservice.SignalWithStartWorkflowExecutionRequest{
		Namespace: temporalcompat.Namespace, WorkflowId: wfID, WorkflowType: &commonpb.WorkflowType{Name: "closing-workflow"},
		TaskQueue: &taskqueuepb.TaskQueue{Name: idleTaskQueue}, SignalName: "with-start", Identity: handIdentity, RequestId: "closing-sws",
	})
	requireClosing(t, "signal-with-start while the next task runs", err)
	requireClosing(t, "update while the next task runs", h.update(wfID, "u1"))

	if err := h.complete(second, completeCommand(nil)); err != nil {
		t.Fatalf("the next task closes the workflow: %v", err)
	}
	if err := getWorkflowResult(t, run, nil); err != nil {
		t.Fatalf("workflow result: %v", err)
	}
	requireNotFoundMessage(t, "signal after the close", h.signal(wfID, "after"), "workflow execution already completed")
	signaled := eventsOf(collectHistory(t, e.client, run.GetID(), run.GetRunID()), enumspb.EVENT_TYPE_WORKFLOW_EXECUTION_SIGNALED)
	names := make([]string, 0, len(signaled))
	for _, ev := range signaled {
		names = append(names, ev.GetWorkflowExecutionSignaledEventAttributes().GetSignalName())
	}
	if !slices.Equal(names, []string{"during-first"}) {
		t.Fatalf("signals in the history = %v, want [during-first]", names)
	}
}

// TestSignalsAfterAnOpenTask: the wait ends with the task after the
// UNHANDLED_COMMAND failure; when it does not close the workflow, signals
// and updates come in again.
func TestSignalsAfterAnOpenTask(t *testing.T) {
	t.Parallel()
	e := newEnv(t, func(worker.Registry) {})
	h := newHandWorker(t, e)
	const wfID = "closing-then-open"
	run := startWorkflow(t, e, client.StartWorkflowOptions{ID: wfID, TaskQueue: idleTaskQueue}, "closing-workflow")
	first := h.poll(1)
	if err := h.signal(wfID, "during-first"); err != nil {
		t.Fatalf("signal while the first task runs: %v", err)
	}
	if err := h.complete(first, completeCommand(nil)); err == nil {
		t.Fatal("the first task closed the workflow while a signal waited")
	}
	second := h.poll(1)
	requireClosing(t, "signal while the next task runs", h.signal(wfID, "while-closing"))
	if err := h.complete(second); err != nil { // no command: the workflow stays open
		t.Fatalf("the next task: %v", err)
	}
	if err := h.signal(wfID, "after-open-task"); err != nil {
		t.Fatalf("signal after a task that left the workflow open: %v", err)
	}
	if err := e.client.TerminateWorkflow(h.ctx, run.GetID(), "", "done"); err != nil {
		t.Fatalf("terminate: %v", err)
	}
}

// TestUpdateFailsFastWhileTaskFails: as on a Temporal server, an update to
// a workflow whose task failed twice fails at once (WorkflowNotReady).
func TestUpdateFailsFastWhileTaskFails(t *testing.T) {
	t.Parallel()
	e := newEnv(t, func(worker.Registry) {})
	h := newHandWorker(t, e)
	const wfID = "update-task-failing"
	run := startWorkflow(t, e, client.StartWorkflowOptions{ID: wfID, TaskQueue: idleTaskQueue}, "failing-task-workflow")
	for attempt := int32(1); attempt <= 2; attempt++ {
		wt := h.poll(attempt)
		if _, err := h.ws.RespondWorkflowTaskFailed(h.ctx, &workflowservice.RespondWorkflowTaskFailedRequest{
			Namespace: temporalcompat.Namespace, TaskToken: wt.GetTaskToken(), Identity: handIdentity,
			Cause: enumspb.WORKFLOW_TASK_FAILED_CAUSE_WORKFLOW_WORKER_UNHANDLED_FAILURE,
		}); err != nil {
			t.Fatalf("fail attempt %d: %v", attempt, err)
		}
	}
	third := h.poll(3)
	var notReady *serviceerror.WorkflowNotReady
	if err := h.update(wfID, "u1"); !errors.As(asServiceError(err), &notReady) ||
		notReady.Message != "Unable to perform workflow execution update due to Workflow Task in failed state." {
		t.Fatalf("update while the task keeps failing: %v, want WorkflowNotReady", err)
	}
	if err := h.complete(third, completeCommand(nil)); err != nil {
		t.Fatalf("complete: %v", err)
	}
	if err := getWorkflowResult(t, run, nil); err != nil {
		t.Fatalf("workflow result: %v", err)
	}
}
