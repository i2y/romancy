package temporalcompat_test

import (
	"errors"
	"testing"
	"time"

	commonpb "go.temporal.io/api/common/v1"
	enumspb "go.temporal.io/api/enums/v1"
	historypb "go.temporal.io/api/history/v1"
	"go.temporal.io/api/serviceerror"
	taskqueuepb "go.temporal.io/api/taskqueue/v1"
	"go.temporal.io/api/workflowservice/v1"
	"go.temporal.io/sdk/client"
	"go.temporal.io/sdk/worker"
	"go.temporal.io/sdk/workflow"

	"github.com/i2y/romancy/temporalcompat"
)

func signalRequest(wfID, runID, requestID string) *workflowservice.SignalWorkflowExecutionRequest {
	return &workflowservice.SignalWorkflowExecutionRequest{
		Namespace: temporalcompat.Namespace, WorkflowExecution: &commonpb.WorkflowExecution{WorkflowId: wfID, RunId: runID},
		SignalName: "sig", RequestId: requestID, Identity: "signal-test",
	}
}

func signalWithStartRequest(wfID, wfType, queue, requestID string) *workflowservice.SignalWithStartWorkflowExecutionRequest {
	return &workflowservice.SignalWithStartWorkflowExecutionRequest{
		Namespace: temporalcompat.Namespace, WorkflowId: wfID, WorkflowType: &commonpb.WorkflowType{Name: wfType},
		TaskQueue: &taskqueuepb.TaskQueue{Name: queue}, SignalName: "sig", RequestId: requestID, Identity: "signal-test",
	}
}

// countSignals counts the "sig" signals it receives until "done".
func countSignals(ctx workflow.Context) (int, error) {
	n := 0
	sig, done := workflow.GetSignalChannel(ctx, "sig"), workflow.GetSignalChannel(ctx, "done")
	for finished := false; !finished; {
		sel := workflow.NewSelector(ctx)
		sel.AddReceive(sig, func(c workflow.ReceiveChannel, _ bool) { c.Receive(ctx, nil); n++ })
		sel.AddReceive(done, func(c workflow.ReceiveChannel, _ bool) { c.Receive(ctx, nil); finished = true })
		sel.Select(ctx)
	}
	for sig.ReceiveAsync(nil) {
		n++
	}
	return n, nil
}

func newSignalEnv(t *testing.T, adjust func(*temporalcompat.Options)) *env {
	t.Helper()
	return newEnvWith(t, adjust, worker.Options{}, func(r worker.Registry) {
		r.RegisterWorkflow(countSignals)
		r.RegisterWorkflow(signalLimitSender)
	})
}

// requireSignalCount ends a countSignals run and checks what it counted.
func requireSignalCount(t *testing.T, e *env, wfID, runID string, want int) {
	t.Helper()
	ctx, cancel := rpcCtx(10 * time.Second)
	defer cancel()
	if err := e.client.SignalWorkflow(ctx, wfID, runID, "done", nil); err != nil {
		t.Fatalf("signal done: %v", err)
	}
	var n int
	if err := e.client.GetWorkflow(ctx, wfID, runID).Get(ctx, &n); err != nil || n != want {
		t.Fatalf("the run counted %d signals (%v), want %d", n, err, want)
	}
}

// TestSignalRequestIDIsIdempotent: as on a Temporal server, a signal
// request whose ID the run already took is a no-op (the SDK retries a
// request with its ID), also once the run closed.
func TestSignalRequestIDIsIdempotent(t *testing.T) {
	e := newSignalEnv(t, nil)
	ws := e.client.WorkflowService()
	ctx, cancel := rpcCtx(10 * time.Second)
	defer cancel()
	run := startWorkflow(t, e, client.StartWorkflowOptions{ID: "signal-request-id"}, countSignals)
	for _, id := range []string{"sig-1", "sig-1", "sig-2"} {
		if _, err := ws.SignalWorkflowExecution(ctx, signalRequest(run.GetID(), "", id)); err != nil {
			t.Fatalf("signal %s: %v", id, err)
		}
	}
	requireSignalCount(t, e, run.GetID(), run.GetRunID(), 2)
	if _, err := ws.SignalWorkflowExecution(ctx, signalRequest(run.GetID(), run.GetRunID(), "sig-1")); err != nil {
		t.Fatalf("repeated signal to the closed run: %v, want success", err)
	}
	_, err := ws.SignalWorkflowExecution(ctx, signalRequest(run.GetID(), run.GetRunID(), "sig-3"))
	var notFound *serviceerror.NotFound
	if !errors.As(asServiceError(err), &notFound) || notFound.Message != "workflow execution already completed" {
		t.Fatalf("new signal to the closed run: %v, want NotFound \"workflow execution already completed\"", err)
	}
}

// TestSignalWithStartRequestIDIsIdempotent: a repeated signal-with-start
// gets the run it started and adds no second signal.
func TestSignalWithStartRequestIDIsIdempotent(t *testing.T) {
	e := newSignalEnv(t, nil)
	ws := e.client.WorkflowService()
	ctx, cancel := rpcCtx(10 * time.Second)
	defer cancel()
	const wfID = "signal-with-start-request-id"
	first, err := ws.SignalWithStartWorkflowExecution(ctx, signalWithStartRequest(wfID, "countSignals", testTaskQueue, "sws-1"))
	if err != nil || !first.GetStarted() {
		t.Fatalf("signal-with-start: %v, %v; want a started run", first, err)
	}
	again, err := ws.SignalWithStartWorkflowExecution(ctx, signalWithStartRequest(wfID, "countSignals", testTaskQueue, "sws-1"))
	if err != nil || again.GetStarted() || again.GetRunId() != first.GetRunId() {
		t.Fatalf("repeated signal-with-start: %v, %v; want run %s, not started", again, err, first.GetRunId())
	}
	if _, err := ws.SignalWithStartWorkflowExecution(ctx, signalWithStartRequest(wfID, "countSignals", testTaskQueue, "sws-2")); err != nil {
		t.Fatalf("second signal-with-start: %v", err)
	}
	requireSignalCount(t, e, wfID, first.GetRunId(), 2)
}

func signalLimitTarget(ctx workflow.Context, runs int) error {
	ch := workflow.GetSignalChannel(ctx, "sig")
	for range 2 {
		ch.Receive(ctx, nil)
	}
	if runs > 1 {
		return workflow.NewContinueAsNewError(ctx, signalLimitTarget, runs-1)
	}
	return nil
}

func signalLimitSender(ctx workflow.Context, target string) error {
	return workflow.SignalExternalWorkflow(ctx, target, "", "sig", nil).Get(ctx, nil)
}

// TestMaximumSignalsPerExecution: a run that took
// MaximumSignalsPerExecution signals takes no more, from a client, a
// signal-with-start or another workflow; its successor takes them again.
func TestMaximumSignalsPerExecution(t *testing.T) {
	e := newEnvWith(t, func(o *temporalcompat.Options) { o.MaximumSignalsPerExecution = 2 }, worker.Options{}, func(r worker.Registry) {
		r.RegisterWorkflow(countSignals)
		r.RegisterWorkflow(signalLimitTarget)
		r.RegisterWorkflow(signalLimitSender)
	})
	ws := e.client.WorkflowService()
	ctx, cancel := rpcCtx(20 * time.Second)
	defer cancel()
	const limitMsg = "exceeded workflow execution limit for signal events"

	full := startWorkflow(t, e, client.StartWorkflowOptions{ID: "signal-limit-full"}, countSignals)
	for i, id := range []string{"a", "b"} {
		if _, err := ws.SignalWorkflowExecution(ctx, signalRequest(full.GetID(), "", id)); err != nil {
			t.Fatalf("signal %d: %v", i+1, err)
		}
	}
	_, err := ws.SignalWorkflowExecution(ctx, signalRequest(full.GetID(), "", "c"))
	requireInvalidArgumentMessage(t, "third signal", err, limitMsg)
	_, err = ws.SignalWithStartWorkflowExecution(ctx, signalWithStartRequest(full.GetID(), "countSignals", testTaskQueue, "d"))
	requireInvalidArgumentMessage(t, "signal-with-start", err, limitMsg)

	sender := startWorkflow(t, e, client.StartWorkflowOptions{ID: "signal-limit-sender"}, signalLimitSender, full.GetID())
	if err := getWorkflowResult(t, sender, nil); err == nil {
		t.Fatal("the external signal succeeded, want its failure")
	}
	var failed *historypb.SignalExternalWorkflowExecutionFailedEventAttributes
	for _, ev := range collectHistory(t, e.client, sender.GetID(), sender.GetRunID()) {
		if a := ev.GetSignalExternalWorkflowExecutionFailedEventAttributes(); a != nil {
			failed = a
		}
	}
	if failed.GetCause() != enumspb.SIGNAL_EXTERNAL_WORKFLOW_EXECUTION_FAILED_CAUSE_SIGNAL_COUNT_LIMIT_EXCEEDED {
		t.Fatalf("external signal failed with %v, want SIGNAL_COUNT_LIMIT_EXCEEDED", failed)
	}
	if err := e.client.TerminateWorkflow(ctx, full.GetID(), "", "done"); err != nil {
		t.Fatalf("terminate: %v", err)
	}

	// A continued-as-new run takes signals again.
	target := startWorkflow(t, e, client.StartWorkflowOptions{ID: "signal-limit-target"}, signalLimitTarget, 2)
	signalTwice := func(what string) {
		for range 2 {
			if err := e.client.SignalWorkflow(ctx, target.GetID(), "", "sig", nil); err != nil {
				t.Fatalf("%s: signal: %v", what, err)
			}
		}
	}
	signalTwice("first run")
	waitForCondition(t, "the continued run", 10*time.Second, func() (bool, error) {
		d, err := e.client.DescribeWorkflow(ctx, target.GetID(), "")
		if err != nil {
			return false, err
		}
		return d.RawResponse.GetWorkflowExecutionInfo().GetExecution().GetRunId() != target.GetRunID(), nil
	})
	signalTwice("continued run")
	if err := e.client.GetWorkflow(ctx, target.GetID(), "").Get(ctx, nil); err != nil {
		t.Fatalf("continued run: %v", err)
	}
}

// TestSignalWithStartToARunningRunAddsNoTask: SignalWithStart to a run that
// waits for no backoff schedules the task its signal needs and no other.
// (A bug left its skip-delay flag set after the task, and every wait for
// input after it ended at once with a task of no input.)
func TestSignalWithStartToARunningRunAddsNoTask(t *testing.T) {
	t.Parallel()
	e := newEnv(t, func(worker.Registry) {})
	h := newHandWorker(t, e)
	const wfID = "sws-running"
	opts := client.StartWorkflowOptions{ID: wfID, TaskQueue: idleTaskQueue}
	run := startWorkflow(t, e, opts, "sws-workflow")
	terminateAtEnd(t, e, wfID, run.GetRunID())
	if err := h.complete(h.poll(1)); err != nil {
		t.Fatalf("complete the first task: %v", err)
	}
	ctx, cancel := rpcCtx(10 * time.Second)
	defer cancel()
	if _, err := e.client.SignalWithStartWorkflow(ctx, wfID, "s", nil, opts, "sws-workflow"); err != nil {
		t.Fatalf("SignalWithStart: %v", err)
	}
	if err := h.complete(h.poll(1)); err != nil {
		t.Fatalf("complete the signal's task: %v", err)
	}
	h.pollNothing(idleTaskQueue, enumspb.TASK_QUEUE_KIND_NORMAL)
	requireHistory(t, "after the signal's task", collectHistory(t, e.client, wfID, run.GetRunID()),
		evStarted, evWTSched, evWTStarted, evWTDone, evSignaled, evWTSched, evWTStarted, evWTDone)
}

// TestNoTaskAfterTerminate: as on a Temporal server, once Terminate returns
// no worker gets the task the run waited with.
func TestNoTaskAfterTerminate(t *testing.T) {
	t.Parallel()
	e := newEnv(t, func(worker.Registry) {})
	h := newHandWorker(t, e)
	const wfID = "terminate-queued"
	run := startWorkflow(t, e, client.StartWorkflowOptions{ID: wfID, TaskQueue: idleTaskQueue}, "terminate-workflow")
	if err := h.complete(h.poll(1)); err != nil {
		t.Fatalf("complete the first task: %v", err)
	}
	if err := h.signal(wfID, "s"); err != nil {
		t.Fatalf("signal: %v", err)
	}
	waitForCondition(t, "the signal's task is queued", 5*time.Second, func() (bool, error) {
		return len(collectHistory(t, e.client, wfID, run.GetRunID())) >= 6, nil
	})
	ctx, cancel := rpcCtx(10 * time.Second)
	defer cancel()
	if err := e.client.TerminateWorkflow(ctx, wfID, run.GetRunID(), "done"); err != nil {
		t.Fatalf("terminate: %v", err)
	}
	h.pollNothing(idleTaskQueue, enumspb.TASK_QUEUE_KIND_NORMAL)
}
