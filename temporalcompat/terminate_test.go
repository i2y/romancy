package temporalcompat_test

import (
	"errors"
	"testing"
	"time"

	commonpb "go.temporal.io/api/common/v1"
	enumspb "go.temporal.io/api/enums/v1"
	"go.temporal.io/api/serviceerror"
	taskqueuepb "go.temporal.io/api/taskqueue/v1"
	"go.temporal.io/api/workflowservice/v1"
	"go.temporal.io/sdk/client"
	"go.temporal.io/sdk/worker"

	"github.com/i2y/romancy/temporalcompat"
)

const evTerminated = enumspb.EVENT_TYPE_WORKFLOW_EXECUTION_TERMINATED

func (h *handWorker) terminate(wfID, firstRunID string) error {
	_, err := h.ws.TerminateWorkflowExecution(h.ctx, &workflowservice.TerminateWorkflowExecutionRequest{
		Namespace: temporalcompat.Namespace, WorkflowExecution: &commonpb.WorkflowExecution{WorkflowId: wfID},
		Reason: "test", Identity: handIdentity, FirstExecutionRunId: firstRunID,
	})
	return err
}

// TestTerminateFailsAStartedTask: as on a Temporal server
// (TerminateWorkflow), a terminate fails the workflow task a worker has
// (FORCE_CLOSE_COMMAND) and writes the inputs buffered for the next one
// before the terminated event; the worker's response then finds the run
// closed.
func TestTerminateFailsAStartedTask(t *testing.T) {
	t.Parallel()
	e := newEnv(t, func(worker.Registry) {})
	h := newHandWorker(t, e)
	const wfID = "terminate-started"
	run := startWorkflow(t, e, client.StartWorkflowOptions{ID: wfID, TaskQueue: idleTaskQueue}, "terminate-workflow")
	wt := h.poll(1)
	if err := h.signal(wfID, "s"); err != nil {
		t.Fatalf("signal: %v", err)
	}
	if err := h.terminate(wfID, ""); err != nil {
		t.Fatalf("terminate: %v", err)
	}
	events := collectHistory(t, e.client, wfID, run.GetRunID())
	requireHistory(t, "after the terminate", events, evStarted, evWTSched, evWTStarted, evWTFailed, evSignaled, evTerminated)
	requireForceClosed(t, events[3], 2, 3)
	var notFound *serviceerror.NotFound
	if err := h.complete(wt); !errors.As(err, &notFound) {
		t.Fatalf("the task's response: %v, want NotFound", err)
	}
	d, err := h.ws.DescribeWorkflowExecution(h.ctx, &workflowservice.DescribeWorkflowExecutionRequest{
		Namespace: temporalcompat.Namespace, Execution: &commonpb.WorkflowExecution{WorkflowId: wfID, RunId: run.GetRunID()},
	})
	if err != nil {
		t.Fatalf("describe: %v", err)
	}
	if n := d.GetWorkflowExecutionInfo().GetHistoryLength(); n != 6 {
		t.Fatalf("history length %d, want 6", n)
	}
	if d.GetPendingWorkflowTask() != nil {
		t.Fatalf("a pending workflow task after the terminate: %v", d.GetPendingWorkflowTask())
	}
}

// TestTerminateKeepsTheInputsOfAnUntakenRetry: a transient retry that no
// worker took is not written, the inputs that came while it waited are.
func TestTerminateKeepsTheInputsOfAnUntakenRetry(t *testing.T) {
	t.Parallel()
	e := newEnv(t, func(worker.Registry) {})
	h := newHandWorker(t, e)
	const wfID = "terminate-untaken-retry"
	run := startWorkflow(t, e, client.StartWorkflowOptions{ID: wfID, TaskQueue: idleTaskQueue}, "terminate-workflow")
	h.fail(h.poll(1))
	if err := h.signal(wfID, "s"); err != nil {
		t.Fatalf("signal: %v", err)
	}
	if err := h.terminate(wfID, ""); err != nil {
		t.Fatalf("terminate: %v", err)
	}
	requireHistory(t, "after the terminate", collectHistory(t, e.client, wfID, run.GetRunID()),
		evStarted, evWTSched, evWTStarted, evWTFailed, evSignaled, evTerminated)
}

// TestTerminateDuringTheBackoffKeepsTheSignal: SignalWithStart's signal,
// which a Temporal server writes at the start, is in the history of a run
// terminated while its first task waits for the start delay; no task is
// scheduled before the delay ends.
func TestTerminateDuringTheBackoffKeepsTheSignal(t *testing.T) {
	t.Parallel()
	e := newEnv(t, func(worker.Registry) {})
	h := newHandWorker(t, e)
	const wfID = "terminate-backoff"
	ctx, cancel := rpcCtx(5 * time.Second)
	defer cancel()
	run, err := e.client.SignalWithStartWorkflow(ctx, wfID, "s", nil,
		client.StartWorkflowOptions{ID: wfID, TaskQueue: idleTaskQueue, StartDelay: 3 * time.Second}, "terminate-workflow")
	if err != nil {
		t.Fatalf("signal with start: %v", err)
	}
	if err := h.terminate(wfID, ""); err != nil {
		t.Fatalf("terminate: %v", err)
	}
	requireHistory(t, "after the terminate", collectHistory(t, e.client, wfID, run.GetRunID()), evStarted, evSignaled, evTerminated)
}

// TestTerminateThatFailsLeavesTheRunGoing: a terminate refused after it
// held the run's driver still (another chain's first run) leaves the run
// as it was: the input the driver took meanwhile reaches the next task.
func TestTerminateThatFailsLeavesTheRunGoing(t *testing.T) {
	t.Parallel()
	e := newEnv(t, func(worker.Registry) {})
	h := newHandWorker(t, e)
	const wfID = "terminate-refused"
	run := startWorkflow(t, e, client.StartWorkflowOptions{ID: wfID, TaskQueue: idleTaskQueue}, "terminate-workflow")
	wt := h.poll(1)
	if err := h.signal(wfID, "s"); err != nil {
		t.Fatalf("signal: %v", err)
	}
	var notFound *serviceerror.NotFound
	if err := h.terminate(wfID, "another-chain"); !errors.As(err, &notFound) {
		t.Fatalf("terminate another chain: %v, want NotFound", err)
	}
	if err := h.complete(wt); err != nil {
		t.Fatalf("complete the task: %v", err)
	}
	requireHistory(t, "after the task", collectHistory(t, e.client, wfID, run.GetRunID()),
		evStarted, evWTSched, evWTStarted, evWTDone, evSignaled, evWTSched)
	if err := h.complete(h.poll(1), completeCommand(nil)); err != nil {
		t.Fatalf("complete the workflow: %v", err)
	}
	requireHistory(t, "after the last task", collectHistory(t, e.client, wfID, run.GetRunID()),
		evStarted, evWTSched, evWTStarted, evWTDone, evSignaled, evWTSched, evWTStarted, evWTDone, evClosed)
}

// TestStartTerminatesTheExistingRunsTask: a start with TERMINATE_EXISTING
// fails the workflow task a worker has in the run it terminates.
func TestStartTerminatesTheExistingRunsTask(t *testing.T) {
	t.Parallel()
	// No interval: the run to terminate has just started.
	e := newEnvWith(t, func(o *temporalcompat.Options) { o.WorkflowIDReuseMinimalInterval = -1 }, worker.Options{}, func(worker.Registry) {})
	h := newHandWorker(t, e)
	const wfID = "terminate-by-start"
	first := startWorkflow(t, e, client.StartWorkflowOptions{ID: wfID, TaskQueue: idleTaskQueue}, "terminate-workflow")
	h.poll(1)
	resp, err := h.ws.StartWorkflowExecution(h.ctx, &workflowservice.StartWorkflowExecutionRequest{
		Namespace: temporalcompat.Namespace, WorkflowId: wfID, RequestId: "second-start",
		WorkflowType: &commonpb.WorkflowType{Name: "terminate-workflow"}, TaskQueue: &taskqueuepb.TaskQueue{Name: idleTaskQueue},
		WorkflowIdConflictPolicy: enumspb.WORKFLOW_ID_CONFLICT_POLICY_TERMINATE_EXISTING, Identity: handIdentity,
	})
	if err != nil {
		t.Fatalf("start again: %v", err)
	}
	events := collectHistory(t, e.client, wfID, first.GetRunID())
	requireHistory(t, "the terminated run", events, evStarted, evWTSched, evWTStarted, evWTFailed, evTerminated)
	requireForceClosed(t, events[3], 2, 3)
	requireHistory(t, "the new run", collectHistory(t, e.client, wfID, resp.GetRunId()), evStarted, evWTSched)
}
