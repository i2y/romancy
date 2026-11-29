package temporalcompat_test

import (
	"errors"
	"fmt"
	"testing"
	"time"

	enumspb "go.temporal.io/api/enums/v1"
	historypb "go.temporal.io/api/history/v1"
	"go.temporal.io/api/workflowservice/v1"
	"go.temporal.io/sdk/client"
	"go.temporal.io/sdk/temporal"
	"go.temporal.io/sdk/worker"
	"go.temporal.io/sdk/workflow"
)

const identityHistoryService = "history-service"

// blockUntilStop waits for a "stop" signal, or returns the cancellation.
func blockUntilStop(ctx workflow.Context) (string, error) {
	out := ""
	s := workflow.NewSelector(ctx)
	s.AddReceive(ctx.Done(), func(workflow.ReceiveChannel, bool) {})
	s.AddReceive(workflow.GetSignalChannel(ctx, "stop"), func(c workflow.ReceiveChannel, _ bool) {
		c.Receive(ctx, nil)
		out = "stopped"
	})
	s.Select(ctx)
	if out == "" {
		return "", ctx.Err()
	}
	return out, nil
}

func describeRaw(t *testing.T, e *env, wfID, runID string) *workflowservice.DescribeWorkflowExecutionResponse {
	t.Helper()
	ctx, cancel := rpcCtx(5 * time.Second)
	defer cancel()
	desc, err := e.client.DescribeWorkflow(ctx, wfID, runID)
	if err != nil {
		t.Fatalf("describe %q: %v", wfID, err)
	}
	return desc.RawResponse
}

func waitForStatus(t *testing.T, e *env, wfID string, want enumspb.WorkflowExecutionStatus) *workflowservice.DescribeWorkflowExecutionResponse {
	t.Helper()
	var d *workflowservice.DescribeWorkflowExecutionResponse
	waitForCondition(t, wfID+" "+want.String(), 15*time.Second, func() (bool, error) {
		ctx, cancel := rpcCtx(5 * time.Second)
		defer cancel()
		desc, err := e.client.DescribeWorkflow(ctx, wfID, "")
		if err != nil {
			return false, err
		}
		d = desc.RawResponse
		return d.GetWorkflowExecutionInfo().GetStatus() == want, nil
	})
	return d
}

func lastEvent(t *testing.T, e *env, wfID, runID string) *historypb.HistoryEvent {
	t.Helper()
	events := collectHistory(t, e.client, wfID, runID)
	return events[len(events)-1]
}

func signalWorkflow(t *testing.T, e *env, wfID, name string, arg any) {
	t.Helper()
	ctx, cancel := rpcCtx(5 * time.Second)
	defer cancel()
	if err := e.client.SignalWorkflow(ctx, wfID, "", name, arg); err != nil {
		t.Fatalf("signal %q: %v", wfID, err)
	}
}

// TestChildWorkflowEvents checks the events of a child that completes: in
// the parent, the initiated event with the server's defaults, and started
// and completed events that point at it; in the child, its parent.
func TestChildWorkflowEvents(t *testing.T) {
	t.Parallel()
	child := func(ctx workflow.Context, v string) (string, error) { return "child:" + v, nil }
	parent := func(ctx workflow.Context) (string, error) {
		ctx = workflow.WithChildOptions(ctx, workflow.ChildWorkflowOptions{WorkflowID: "events-child"})
		var out string
		err := workflow.ExecuteChildWorkflow(ctx, "events-child-wf", "x").Get(ctx, &out)
		return out, err
	}
	e := newEnv(t, func(reg worker.Registry) {
		registerWorkflow(reg, "events-parent-wf", parent)
		registerWorkflow(reg, "events-child-wf", child)
	})
	run := startWorkflow(t, e, client.StartWorkflowOptions{ID: "events-parent"}, "events-parent-wf")
	var out string
	if err := getWorkflowResult(t, run, &out); err != nil || out != "child:x" {
		t.Fatalf("parent result = %q, %v", out, err)
	}

	var initiated *historypb.HistoryEvent
	var startedID int64
	var childRun string
	completed := false
	for _, ev := range collectHistory(t, e.client, "events-parent", run.GetRunID()) {
		switch {
		case ev.GetStartChildWorkflowExecutionInitiatedEventAttributes() != nil:
			initiated = ev
			a := ev.GetStartChildWorkflowExecutionInitiatedEventAttributes()
			if a.GetNamespace() != "default" || a.GetNamespaceId() == "" || a.GetWorkflowId() != "events-child" ||
				a.GetWorkflowType().GetName() != "events-child-wf" || a.GetTaskQueue().GetName() != testTaskQueue ||
				a.GetParentClosePolicy() != enumspb.PARENT_CLOSE_POLICY_TERMINATE ||
				a.GetWorkflowIdReusePolicy() != enumspb.WORKFLOW_ID_REUSE_POLICY_ALLOW_DUPLICATE ||
				a.GetWorkflowTaskCompletedEventId() == 0 || a.GetWorkflowTaskTimeout().AsDuration() != 10*time.Second {
				t.Fatalf("initiated event: %v", a)
			}
		case ev.GetChildWorkflowExecutionStartedEventAttributes() != nil:
			a := ev.GetChildWorkflowExecutionStartedEventAttributes()
			if initiated == nil || a.GetInitiatedEventId() != initiated.GetEventId() || a.GetWorkflowExecution().GetWorkflowId() != "events-child" ||
				a.GetWorkflowType().GetName() != "events-child-wf" || a.GetNamespace() != "default" {
				t.Fatalf("started event: %v", a)
			}
			startedID, childRun = ev.GetEventId(), a.GetWorkflowExecution().GetRunId()
		case ev.GetChildWorkflowExecutionCompletedEventAttributes() != nil:
			a := ev.GetChildWorkflowExecutionCompletedEventAttributes()
			if a.GetInitiatedEventId() != initiated.GetEventId() || a.GetStartedEventId() != startedID ||
				a.GetWorkflowExecution().GetRunId() != childRun || a.GetNamespaceId() == "" {
				t.Fatalf("completed event: %v (initiated %d, started %d)", a, initiated.GetEventId(), startedID)
			}
			completed = true
		}
	}
	if !completed {
		t.Fatal("no ChildWorkflowExecutionCompleted event")
	}

	first := collectHistory(t, e.client, "events-child", childRun)[0].GetWorkflowExecutionStartedEventAttributes()
	if first.GetParentWorkflowExecution().GetWorkflowId() != "events-parent" || first.GetParentWorkflowExecution().GetRunId() != run.GetRunID() ||
		first.GetParentInitiatedEventId() != initiated.GetEventId() || first.GetParentWorkflowNamespace() != "default" ||
		first.GetRootWorkflowExecution().GetRunId() != run.GetRunID() {
		t.Fatalf("child's started event: %v", first)
	}
}

// TestChildWorkflowFailure returns the child's failure to the parent.
func TestChildWorkflowFailure(t *testing.T) {
	t.Parallel()
	child := func(ctx workflow.Context) error {
		return temporal.NewNonRetryableApplicationError("child broke", "ChildBroke", nil)
	}
	parent := func(ctx workflow.Context) (string, error) {
		ctx = workflow.WithChildOptions(ctx, workflow.ChildWorkflowOptions{WorkflowID: "failing-child"})
		err := workflow.ExecuteChildWorkflow(ctx, "failing-child-wf").Get(ctx, nil)
		var childErr *temporal.ChildWorkflowExecutionError
		var appErr *temporal.ApplicationError
		if !errors.As(err, &childErr) || !errors.As(err, &appErr) {
			return "", fmt.Errorf("child error %T: %w", err, err)
		}
		return appErr.Type() + ":" + appErr.Message(), nil
	}
	e := newEnv(t, func(reg worker.Registry) {
		registerWorkflow(reg, "failing-parent-wf", parent)
		registerWorkflow(reg, "failing-child-wf", child)
	})
	run := startWorkflow(t, e, client.StartWorkflowOptions{ID: "failing-parent"}, "failing-parent-wf")
	var out string
	if err := getWorkflowResult(t, run, &out); err != nil || out != "ChildBroke:child broke" {
		t.Fatalf("parent result = %q, %v", out, err)
	}
}

// TestChildWorkflowAlreadyStarted refuses a child whose workflow ID has an
// open run.
func TestChildWorkflowAlreadyStarted(t *testing.T) {
	t.Parallel()
	parent := func(ctx workflow.Context) (string, error) {
		ctx = workflow.WithChildOptions(ctx, workflow.ChildWorkflowOptions{WorkflowID: "taken-id"})
		err := workflow.ExecuteChildWorkflow(ctx, "taken-wf").GetChildWorkflowExecution().Get(ctx, nil)
		var started *temporal.ChildWorkflowExecutionAlreadyStartedError
		if !errors.As(err, &started) {
			return "", fmt.Errorf("start error %T: %w", err, err)
		}
		return "already started", nil
	}
	e := newEnv(t, func(reg worker.Registry) {
		registerWorkflow(reg, "taken-parent-wf", parent)
		registerWorkflow(reg, "taken-wf", blockUntilStop)
	})
	startWorkflow(t, e, client.StartWorkflowOptions{ID: "taken-id"}, "taken-wf")
	run := startWorkflow(t, e, client.StartWorkflowOptions{ID: "taken-parent"}, "taken-parent-wf")
	var out string
	if err := getWorkflowResult(t, run, &out); err != nil || out != "already started" {
		t.Fatalf("parent result = %q, %v", out, err)
	}
	for _, ev := range collectHistory(t, e.client, "taken-parent", run.GetRunID()) {
		if a := ev.GetStartChildWorkflowExecutionFailedEventAttributes(); a != nil {
			// As the server's AddStartChildWorkflowExecutionFailedEvent, with
			// no WorkflowTaskCompletedEventId.
			if a.GetCause() != enumspb.START_CHILD_WORKFLOW_EXECUTION_FAILED_CAUSE_WORKFLOW_ALREADY_EXISTS || a.GetInitiatedEventId() == 0 ||
				a.GetWorkflowTaskCompletedEventId() != 0 {
				t.Fatalf("failed event: %v", a)
			}
			return
		}
	}
	t.Fatal("no StartChildWorkflowExecutionFailed event")
}

// TestParentClosePolicies closes a parent with three running children:
// TERMINATE terminates one, REQUEST_CANCEL cancels one, ABANDON leaves one
// running.
func TestParentClosePolicies(t *testing.T) {
	t.Parallel()
	parent := func(ctx workflow.Context) error {
		for _, c := range []struct {
			id     string
			policy enumspb.ParentClosePolicy
		}{
			{"pc-terminate", enumspb.PARENT_CLOSE_POLICY_TERMINATE},
			{"pc-cancel", enumspb.PARENT_CLOSE_POLICY_REQUEST_CANCEL},
			{"pc-abandon", enumspb.PARENT_CLOSE_POLICY_ABANDON},
		} {
			cctx := workflow.WithChildOptions(ctx, workflow.ChildWorkflowOptions{WorkflowID: c.id, ParentClosePolicy: c.policy})
			if err := workflow.ExecuteChildWorkflow(cctx, "pc-child-wf").GetChildWorkflowExecution().Get(ctx, nil); err != nil {
				return err
			}
		}
		return nil
	}
	e := newEnv(t, func(reg worker.Registry) {
		registerWorkflow(reg, "pc-parent-wf", parent)
		registerWorkflow(reg, "pc-child-wf", blockUntilStop)
	})
	run := startWorkflow(t, e, client.StartWorkflowOptions{ID: "pc-parent"}, "pc-parent-wf")
	if err := getWorkflowResult(t, run, nil); err != nil {
		t.Fatalf("parent result: %v", err)
	}

	waitForStatus(t, e, "pc-terminate", enumspb.WORKFLOW_EXECUTION_STATUS_TERMINATED)
	a := lastEvent(t, e, "pc-terminate", "").GetWorkflowExecutionTerminatedEventAttributes()
	if a.GetReason() != "by parent close policy" || a.GetIdentity() != identityHistoryService {
		t.Fatalf("terminated event: %v", a)
	}

	waitForStatus(t, e, "pc-cancel", enumspb.WORKFLOW_EXECUTION_STATUS_CANCELED)
	found := false
	for _, ev := range collectHistory(t, e.client, "pc-cancel", "") {
		if a := ev.GetWorkflowExecutionCancelRequestedEventAttributes(); a != nil {
			if a.GetExternalWorkflowExecution().GetRunId() != run.GetRunID() || a.GetIdentity() != identityHistoryService {
				t.Fatalf("cancel requested event: %v", a)
			}
			found = true
		}
	}
	if !found {
		t.Fatal("no WorkflowExecutionCancelRequested event in the REQUEST_CANCEL child")
	}

	if s := describeRaw(t, e, "pc-abandon", "").GetWorkflowExecutionInfo().GetStatus(); s != enumspb.WORKFLOW_EXECUTION_STATUS_RUNNING {
		t.Fatalf("abandoned child: %s", s)
	}
	signalWorkflow(t, e, "pc-abandon", "stop", nil)
	var out string
	if err := getWorkflowResult(t, e.client.GetWorkflow(t.Context(), "pc-abandon", ""), &out); err != nil || out != "stopped" {
		t.Fatalf("abandoned child result = %q, %v", out, err)
	}
}

// TestSignalChildWorkflow signals a child from its parent.
func TestSignalChildWorkflow(t *testing.T) {
	t.Parallel()
	child := func(ctx workflow.Context) (string, error) {
		var v string
		workflow.GetSignalChannel(ctx, "greet").Receive(ctx, &v)
		return "got " + v, nil
	}
	parent := func(ctx workflow.Context) (string, error) {
		cctx := workflow.WithChildOptions(ctx, workflow.ChildWorkflowOptions{WorkflowID: "signaled-child"})
		f := workflow.ExecuteChildWorkflow(cctx, "signaled-child-wf")
		if err := f.GetChildWorkflowExecution().Get(ctx, nil); err != nil {
			return "", err
		}
		if err := f.SignalChildWorkflow(ctx, "greet", "hello").Get(ctx, nil); err != nil {
			return "", err
		}
		var out string
		err := f.Get(ctx, &out)
		return out, err
	}
	e := newEnv(t, func(reg worker.Registry) {
		registerWorkflow(reg, "signaling-parent-wf", parent)
		registerWorkflow(reg, "signaled-child-wf", child)
	})
	run := startWorkflow(t, e, client.StartWorkflowOptions{ID: "signaling-parent"}, "signaling-parent-wf")
	var out string
	if err := getWorkflowResult(t, run, &out); err != nil || out != "got hello" {
		t.Fatalf("parent result = %q, %v", out, err)
	}
	for _, ev := range collectHistory(t, e.client, "signaled-child", "") {
		if a := ev.GetWorkflowExecutionSignaledEventAttributes(); a != nil {
			if a.GetExternalWorkflowExecution().GetRunId() != run.GetRunID() || a.GetIdentity() != identityHistoryService {
				t.Fatalf("signaled event: %v", a)
			}
			return
		}
	}
	t.Fatal("no WorkflowExecutionSignaled event in the child")
}

// TestParentCancelPropagatesToChild cancels a parent: the SDK asks to
// cancel the child, and the parent waits for it.
func TestParentCancelPropagatesToChild(t *testing.T) {
	t.Parallel()
	parent := func(ctx workflow.Context) error {
		cctx := workflow.WithChildOptions(ctx, workflow.ChildWorkflowOptions{WorkflowID: "cancelled-child", WaitForCancellation: true})
		f := workflow.ExecuteChildWorkflow(cctx, "cancelled-child-wf")
		if err := f.GetChildWorkflowExecution().Get(ctx, nil); err != nil {
			return err
		}
		return f.Get(ctx, nil)
	}
	e := newEnv(t, func(reg worker.Registry) {
		registerWorkflow(reg, "cancelling-parent-wf", parent)
		registerWorkflow(reg, "cancelled-child-wf", blockUntilStop)
	})
	run := startWorkflow(t, e, client.StartWorkflowOptions{ID: "cancelling-parent"}, "cancelling-parent-wf")
	waitForStatus(t, e, "cancelled-child", enumspb.WORKFLOW_EXECUTION_STATUS_RUNNING)
	ctx, cancel := rpcCtx(5 * time.Second)
	defer cancel()
	if err := e.client.CancelWorkflow(ctx, "cancelling-parent", ""); err != nil {
		t.Fatal(err)
	}
	var canceled *temporal.CanceledError
	if err := getWorkflowResult(t, run, nil); !errors.As(err, &canceled) {
		t.Fatalf("parent result: %v, want a CanceledError", err)
	}
	waitForStatus(t, e, "cancelled-child", enumspb.WORKFLOW_EXECUTION_STATUS_CANCELED)
	for _, ev := range collectHistory(t, e.client, "cancelled-child", "") {
		if a := ev.GetWorkflowExecutionCancelRequestedEventAttributes(); a != nil {
			if a.GetExternalWorkflowExecution().GetRunId() != run.GetRunID() || a.GetExternalInitiatedEventId() == 0 {
				t.Fatalf("cancel requested event: %v", a)
			}
			return
		}
	}
	t.Fatal("no WorkflowExecutionCancelRequested event in the child")
}

// TestTerminateChildWorkflow terminates a child: the parent gets a
// TerminatedError.
func TestTerminateChildWorkflow(t *testing.T) {
	t.Parallel()
	parent := func(ctx workflow.Context) (string, error) {
		cctx := workflow.WithChildOptions(ctx, workflow.ChildWorkflowOptions{WorkflowID: "terminated-child"})
		err := workflow.ExecuteChildWorkflow(cctx, "terminated-child-wf").Get(ctx, nil)
		var childErr *temporal.ChildWorkflowExecutionError
		var termErr *temporal.TerminatedError
		if !errors.As(err, &childErr) || !errors.As(err, &termErr) {
			return "", fmt.Errorf("child error %T: %w", err, err)
		}
		return "terminated", nil
	}
	e := newEnv(t, func(reg worker.Registry) {
		registerWorkflow(reg, "terminating-parent-wf", parent)
		registerWorkflow(reg, "terminated-child-wf", blockUntilStop)
	})
	run := startWorkflow(t, e, client.StartWorkflowOptions{ID: "terminating-parent"}, "terminating-parent-wf")
	waitForStatus(t, e, "terminated-child", enumspb.WORKFLOW_EXECUTION_STATUS_RUNNING)
	ctx, cancel := rpcCtx(5 * time.Second)
	defer cancel()
	if err := e.client.TerminateWorkflow(ctx, "terminated-child", "", "test"); err != nil {
		t.Fatal(err)
	}
	var out string
	if err := getWorkflowResult(t, run, &out); err != nil || out != "terminated" {
		t.Fatalf("parent result = %q, %v", out, err)
	}
}

// TestTerminateParentTerminatesChild terminates a parent: the parent close
// policy (TERMINATE by default) terminates its child.
func TestTerminateParentTerminatesChild(t *testing.T) {
	t.Parallel()
	parent := func(ctx workflow.Context) (string, error) {
		cctx := workflow.WithChildOptions(ctx, workflow.ChildWorkflowOptions{WorkflowID: "orphan-child"})
		if err := workflow.ExecuteChildWorkflow(cctx, "orphan-child-wf").GetChildWorkflowExecution().Get(ctx, nil); err != nil {
			return "", err
		}
		return blockUntilStop(ctx)
	}
	e := newEnv(t, func(reg worker.Registry) {
		registerWorkflow(reg, "terminated-parent-wf", parent)
		registerWorkflow(reg, "orphan-child-wf", blockUntilStop)
	})
	run := startWorkflow(t, e, client.StartWorkflowOptions{ID: "terminated-parent"}, "terminated-parent-wf")
	waitForStatus(t, e, "orphan-child", enumspb.WORKFLOW_EXECUTION_STATUS_RUNNING)
	ctx, cancel := rpcCtx(5 * time.Second)
	defer cancel()
	if err := e.client.TerminateWorkflow(ctx, "terminated-parent", run.GetRunID(), "test"); err != nil {
		t.Fatal(err)
	}
	var termErr *temporal.TerminatedError
	if err := getWorkflowResult(t, run, nil); !errors.As(err, &termErr) {
		t.Fatalf("parent result: %v, want a TerminatedError", err)
	}
	waitForStatus(t, e, "orphan-child", enumspb.WORKFLOW_EXECUTION_STATUS_TERMINATED)
	if a := lastEvent(t, e, "orphan-child", "").GetWorkflowExecutionTerminatedEventAttributes(); a.GetReason() != "by parent close policy" {
		t.Fatalf("child's terminated event: %v", a)
	}
}

// TestChildContinueAsNew reports a child that continued as new when its
// last run completes.
func TestChildContinueAsNew(t *testing.T) {
	t.Parallel()
	child := func(ctx workflow.Context, n int) (int, error) {
		if n < 2 {
			return 0, workflow.NewContinueAsNewError(ctx, "can-child-wf", n+1)
		}
		return n * 10, nil
	}
	parent := func(ctx workflow.Context) (int, error) {
		cctx := workflow.WithChildOptions(ctx, workflow.ChildWorkflowOptions{WorkflowID: "can-child"})
		var out int
		err := workflow.ExecuteChildWorkflow(cctx, "can-child-wf", 0).Get(ctx, &out)
		return out, err
	}
	e := newEnv(t, func(reg worker.Registry) {
		registerWorkflow(reg, "can-parent-wf", parent)
		registerWorkflow(reg, "can-child-wf", child)
	})
	run := startWorkflow(t, e, client.StartWorkflowOptions{ID: "can-parent"}, "can-parent-wf")
	var out int
	if err := getWorkflowResult(t, run, &out); err != nil || out != 20 {
		t.Fatalf("parent result = %d, %v", out, err)
	}
	var firstRun, lastRun string
	for _, ev := range collectHistory(t, e.client, "can-parent", run.GetRunID()) {
		if a := ev.GetChildWorkflowExecutionStartedEventAttributes(); a != nil {
			firstRun = a.GetWorkflowExecution().GetRunId()
		}
		if a := ev.GetChildWorkflowExecutionCompletedEventAttributes(); a != nil {
			lastRun = a.GetWorkflowExecution().GetRunId()
		}
	}
	current := describeRaw(t, e, "can-child", "").GetWorkflowExecutionInfo()
	if firstRun == "" || lastRun != current.GetExecution().GetRunId() || lastRun == firstRun || current.GetFirstRunId() != firstRun {
		t.Fatalf("child runs: started %s, completed %s, current %s (first %s)", firstRun, lastRun, current.GetExecution().GetRunId(), current.GetFirstRunId())
	}
	if p := current.GetParentExecution(); p.GetRunId() != run.GetRunID() {
		t.Fatalf("last child run's parent: %v", p)
	}
}

// TestSignalOrCancelMissingWorkflow signals and cancels a workflow ID
// with no run.
func TestSignalOrCancelMissingWorkflow(t *testing.T) {
	t.Parallel()
	wf := func(ctx workflow.Context) (string, error) {
		errSignal := workflow.SignalExternalWorkflow(ctx, "nobody-here", "", "s", nil).Get(ctx, nil)
		errCancel := workflow.RequestCancelExternalWorkflow(ctx, "nobody-here", "").Get(ctx, nil)
		var u1, u2 *temporal.UnknownExternalWorkflowExecutionError
		if !errors.As(errSignal, &u1) || !errors.As(errCancel, &u2) {
			return "", fmt.Errorf("signal: %v; cancel: %v", errSignal, errCancel)
		}
		return "unknown", nil
	}
	e := newEnv(t, func(reg worker.Registry) { registerWorkflow(reg, "missing-target-wf", wf) })
	run := startWorkflow(t, e, client.StartWorkflowOptions{ID: "missing-target"}, "missing-target-wf")
	var out string
	if err := getWorkflowResult(t, run, &out); err != nil || out != "unknown" {
		t.Fatalf("result = %q, %v", out, err)
	}
}

// TestExternalSignalAndCancelEvents checks the events on both sides of a
// signal and a cancel request from another workflow.
func TestExternalSignalAndCancelEvents(t *testing.T) {
	t.Parallel()
	target := func(ctx workflow.Context) error {
		workflow.GetSignalChannel(ctx, "input").Receive(ctx, nil)
		ctx.Done().Receive(ctx, nil)
		return ctx.Err()
	}
	source := func(ctx workflow.Context) error {
		if err := workflow.SignalExternalWorkflow(ctx, "ext-target", "", "input", "go").Get(ctx, nil); err != nil {
			return err
		}
		return workflow.RequestCancelExternalWorkflow(ctx, "ext-target", "").Get(ctx, nil)
	}
	e := newEnv(t, func(reg worker.Registry) {
		registerWorkflow(reg, "ext-source-wf", source)
		registerWorkflow(reg, "ext-target-wf", target)
	})
	targetRun := startWorkflow(t, e, client.StartWorkflowOptions{ID: "ext-target"}, "ext-target-wf")
	sourceRun := startWorkflow(t, e, client.StartWorkflowOptions{ID: "ext-source"}, "ext-source-wf")
	if err := getWorkflowResult(t, sourceRun, nil); err != nil {
		t.Fatalf("source result: %v", err)
	}
	var canceled *temporal.CanceledError
	if err := getWorkflowResult(t, targetRun, nil); !errors.As(err, &canceled) {
		t.Fatalf("target result: %v", err)
	}

	var signalInit, cancelInit int64
	var signaled, cancelRequested bool
	for _, ev := range collectHistory(t, e.client, "ext-source", sourceRun.GetRunID()) {
		switch {
		case ev.GetSignalExternalWorkflowExecutionInitiatedEventAttributes() != nil:
			signalInit = ev.GetEventId()
		case ev.GetRequestCancelExternalWorkflowExecutionInitiatedEventAttributes() != nil:
			cancelInit = ev.GetEventId()
		case ev.GetExternalWorkflowExecutionSignaledEventAttributes() != nil:
			a := ev.GetExternalWorkflowExecutionSignaledEventAttributes()
			signaled = a.GetInitiatedEventId() == signalInit && a.GetWorkflowExecution().GetWorkflowId() == "ext-target"
		case ev.GetExternalWorkflowExecutionCancelRequestedEventAttributes() != nil:
			a := ev.GetExternalWorkflowExecutionCancelRequestedEventAttributes()
			cancelRequested = a.GetInitiatedEventId() == cancelInit && a.GetWorkflowExecution().GetWorkflowId() == "ext-target"
		}
	}
	if !signaled || !cancelRequested {
		t.Fatalf("source history: signaled %v, cancel requested %v", signaled, cancelRequested)
	}

	signaled, cancelRequested = false, false
	for _, ev := range collectHistory(t, e.client, "ext-target", targetRun.GetRunID()) {
		if a := ev.GetWorkflowExecutionSignaledEventAttributes(); a != nil {
			signaled = a.GetExternalWorkflowExecution().GetRunId() == sourceRun.GetRunID() && a.GetIdentity() == identityHistoryService
		}
		if a := ev.GetWorkflowExecutionCancelRequestedEventAttributes(); a != nil {
			cancelRequested = a.GetExternalWorkflowExecution().GetRunId() == sourceRun.GetRunID() && a.GetExternalInitiatedEventId() == cancelInit
		}
	}
	if !signaled || !cancelRequested {
		t.Fatalf("target history: signaled %v, cancel requested %v", signaled, cancelRequested)
	}
}

// TestDescribeParentRootAndPendingChildren describes a parent, child and
// grandchild while all three run.
func TestDescribeParentRootAndPendingChildren(t *testing.T) {
	t.Parallel()
	middle := func(ctx workflow.Context) (string, error) {
		cctx := workflow.WithChildOptions(ctx, workflow.ChildWorkflowOptions{WorkflowID: "desc-grandchild"})
		var out string
		err := workflow.ExecuteChildWorkflow(cctx, "desc-leaf-wf").Get(ctx, &out)
		return out, err
	}
	top := func(ctx workflow.Context) (string, error) {
		cctx := workflow.WithChildOptions(ctx, workflow.ChildWorkflowOptions{WorkflowID: "desc-child", ParentClosePolicy: enumspb.PARENT_CLOSE_POLICY_ABANDON})
		var out string
		err := workflow.ExecuteChildWorkflow(cctx, "desc-middle-wf").Get(ctx, &out)
		return out, err
	}
	e := newEnv(t, func(reg worker.Registry) {
		registerWorkflow(reg, "desc-top-wf", top)
		registerWorkflow(reg, "desc-middle-wf", middle)
		registerWorkflow(reg, "desc-leaf-wf", blockUntilStop)
	})
	run := startWorkflow(t, e, client.StartWorkflowOptions{ID: "desc-top"}, "desc-top-wf")
	waitForStatus(t, e, "desc-grandchild", enumspb.WORKFLOW_EXECUTION_STATUS_RUNNING)
	// A parent records its child's start after the child is created, on a
	// Temporal server too (the transfer task's RecordChildExecutionStarted):
	// the grandchild can run before then.
	waitForCondition(t, "the top's record of the child's start", 10*time.Second, func() (bool, error) {
		p := describeRaw(t, e, "desc-top", "").GetPendingChildren()
		return len(p) == 1 && p[0].GetRunId() != "", nil
	})

	ctx, cancel := rpcCtx(5 * time.Second)
	defer cancel()
	ns, err := e.client.WorkflowService().DescribeNamespace(ctx, &workflowservice.DescribeNamespaceRequest{Namespace: "default"})
	if err != nil {
		t.Fatal(err)
	}
	nsID := ns.GetNamespaceInfo().GetId()

	topD := describeRaw(t, e, "desc-top", "")
	childD := describeRaw(t, e, "desc-child", "")
	leafD := describeRaw(t, e, "desc-grandchild", "")
	childRun := childD.GetWorkflowExecutionInfo().GetExecution().GetRunId()
	if i := topD.GetWorkflowExecutionInfo(); i.GetParentExecution() != nil || i.GetRootExecution().GetRunId() != run.GetRunID() {
		t.Fatalf("top: parent %v, root %v", i.GetParentExecution(), i.GetRootExecution())
	}
	if i := childD.GetWorkflowExecutionInfo(); i.GetParentExecution().GetRunId() != run.GetRunID() || i.GetParentNamespaceId() != nsID ||
		i.GetRootExecution().GetRunId() != run.GetRunID() {
		t.Fatalf("child: parent %v (namespace %q, want %q), root %v", i.GetParentExecution(), i.GetParentNamespaceId(), nsID, i.GetRootExecution())
	}
	if i := leafD.GetWorkflowExecutionInfo(); i.GetParentExecution().GetRunId() != childRun || i.GetRootExecution().GetRunId() != run.GetRunID() {
		t.Fatalf("grandchild: parent %v, root %v", i.GetParentExecution(), i.GetRootExecution())
	}
	pending := topD.GetPendingChildren()
	if len(pending) != 1 || pending[0].GetWorkflowId() != "desc-child" || pending[0].GetRunId() != childRun ||
		pending[0].GetWorkflowTypeName() != "desc-middle-wf" || pending[0].GetInitiatedId() == 0 ||
		pending[0].GetParentClosePolicy() != enumspb.PARENT_CLOSE_POLICY_ABANDON {
		t.Fatalf("top's pending children: %v", pending)
	}
	if p := childD.GetPendingChildren(); len(p) != 1 || p[0].GetWorkflowId() != "desc-grandchild" {
		t.Fatalf("child's pending children: %v", p)
	}

	signalWorkflow(t, e, "desc-grandchild", "stop", nil)
	var out string
	if err := getWorkflowResult(t, run, &out); err != nil || out != "stopped" {
		t.Fatalf("top result = %q, %v", out, err)
	}
	if p := describeRaw(t, e, "desc-top", "").GetPendingChildren(); len(p) != 0 {
		t.Fatalf("pending children after close: %v", p)
	}
}
