package temporalcompat_test

import (
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	commonpb "go.temporal.io/api/common/v1"
	enumspb "go.temporal.io/api/enums/v1"
	historypb "go.temporal.io/api/history/v1"
	"go.temporal.io/api/serviceerror"
	updatepb "go.temporal.io/api/update/v1"
	"go.temporal.io/api/workflowservice/v1"
	"go.temporal.io/sdk/client"
	"go.temporal.io/sdk/converter"
	"go.temporal.io/sdk/worker"
	"go.temporal.io/sdk/workflow"

	"github.com/i2y/romancy/temporalcompat"
)

// counterWorkflow keeps a counter that the update "add" adds to and the
// query "count" reads (the queries "runs" and "open" read the handler's
// runs and the gate). The validator refuses negative addends, and with
// gate set addends above 100 until the signal "open". An addend of 1000
// makes the handler wait for the signal "release" first. The signal
// "finish" ends the workflow with the counter.
func counterWorkflow(ctx workflow.Context, gate bool) (int, error) {
	counter, open, released := 0, !gate, false
	handlerRuns := 0
	if err := workflow.SetQueryHandler(ctx, "count", func() (int, error) { return counter, nil }); err != nil {
		return 0, err
	}
	if err := workflow.SetQueryHandler(ctx, "runs", func() (int, error) { return handlerRuns, nil }); err != nil {
		return 0, err
	}
	if err := workflow.SetQueryHandler(ctx, "open", func() (bool, error) { return open, nil }); err != nil {
		return 0, err
	}
	err := workflow.SetUpdateHandlerWithOptions(ctx, "add",
		func(ctx workflow.Context, v int) (int, error) {
			handlerRuns++
			if v == 1000 {
				if err := workflow.Await(ctx, func() bool { return released }); err != nil {
					return 0, err
				}
			}
			counter += v
			return counter, nil
		},
		workflow.UpdateHandlerOptions{Validator: func(v int) error {
			if v < 0 {
				return fmt.Errorf("invalid addend: %d", v)
			}
			if v > 100 && v != 1000 && !open {
				return fmt.Errorf("closed for %d", v)
			}
			return nil
		}})
	if err != nil {
		return 0, err
	}
	sel := workflow.NewSelector(ctx)
	finished := false
	sel.AddReceive(workflow.GetSignalChannel(ctx, "open"), func(c workflow.ReceiveChannel, _ bool) {
		c.Receive(ctx, nil)
		open = true
	})
	sel.AddReceive(workflow.GetSignalChannel(ctx, "release"), func(c workflow.ReceiveChannel, _ bool) {
		c.Receive(ctx, nil)
		released = true
	})
	sel.AddReceive(workflow.GetSignalChannel(ctx, "finish"), func(c workflow.ReceiveChannel, _ bool) {
		c.Receive(ctx, nil)
		finished = true
	})
	for !finished {
		sel.Select(ctx)
	}
	return counter, nil
}

const counterName = "update-counter"

func newCounterEnv(t *testing.T) *env {
	return newEnv(t, func(reg worker.Registry) { registerWorkflow(reg, counterName, counterWorkflow) })
}

// update sends the update "add" and waits for its result.
func update(t *testing.T, e *env, wfID, updateID string, v int) (int, error) {
	t.Helper()
	ctx, cancel := rpcCtx(10 * time.Second)
	defer cancel()
	h, err := e.client.UpdateWorkflow(ctx, client.UpdateWorkflowOptions{
		UpdateID: updateID, WorkflowID: wfID, UpdateName: "add", Args: []any{v},
		WaitForStage: client.WorkflowUpdateStageCompleted,
	})
	if err != nil {
		return 0, err
	}
	var out int
	err = h.Get(ctx, &out)
	return out, err
}

func queryInt(t *testing.T, e *env, wfID, name string) int {
	t.Helper()
	ctx, cancel := rpcCtx(10 * time.Second)
	defer cancel()
	v, err := e.client.QueryWorkflow(ctx, wfID, "", name)
	if err != nil {
		t.Fatalf("query %s: %v", name, err)
	}
	var n int
	if err := v.Get(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// waitForTask waits until the workflow's first task has completed, so that
// later tasks have a task to follow.
func waitForTask(t *testing.T, e *env, wfID string) {
	t.Helper()
	waitForCondition(t, wfID+" first task", 10*time.Second, func() (bool, error) {
		for _, ev := range collectHistory(t, e.client, wfID, "") {
			if ev.GetEventType() == enumspb.EVENT_TYPE_WORKFLOW_TASK_COMPLETED {
				return true, nil
			}
		}
		return false, nil
	})
}

func eventsOf(events []*historypb.HistoryEvent, typ enumspb.EventType) []*historypb.HistoryEvent {
	var out []*historypb.HistoryEvent
	for _, ev := range events {
		if ev.GetEventType() == typ {
			out = append(out, ev)
		}
	}
	return out
}

// TestUpdateEvents checks the events of an update accepted and completed
// in one task: the accepted event names the request as the worker got it,
// sequenced at the task's scheduled event, and the completed event points
// at the accepted one.
func TestUpdateEvents(t *testing.T) {
	t.Parallel()
	e := newCounterEnv(t)
	const id = "update-events"
	startWorkflow(t, e, client.StartWorkflowOptions{ID: id}, counterName, false)
	waitForTask(t, e, id)
	if got, err := update(t, e, id, "add-5", 5); err != nil || got != 5 {
		t.Fatalf("update = %d, %v; want 5", got, err)
	}
	events := collectHistory(t, e.client, id, "")
	acc := eventsOf(events, enumspb.EVENT_TYPE_WORKFLOW_EXECUTION_UPDATE_ACCEPTED)
	comp := eventsOf(events, enumspb.EVENT_TYPE_WORKFLOW_EXECUTION_UPDATE_COMPLETED)
	if len(acc) != 1 || len(comp) != 1 {
		t.Fatalf("history has %d accepted and %d completed update events, want 1 and 1", len(acc), len(comp))
	}
	a := acc[0].GetWorkflowExecutionUpdateAcceptedEventAttributes()
	if a.GetProtocolInstanceId() != "add-5" || a.GetAcceptedRequestMessageId() != "add-5/request" ||
		a.GetAcceptedRequest().GetInput().GetName() != "add" || a.GetAcceptedRequest().GetMeta().GetUpdateId() != "add-5" {
		t.Fatalf("accepted event: %v", a)
	}
	// The accepted event follows the task's completed event, and the request
	// was sequenced at the task's scheduled event (its started event - 1).
	prev := events[acc[0].GetEventId()-2]
	if prev.GetEventType() != enumspb.EVENT_TYPE_WORKFLOW_TASK_COMPLETED {
		t.Fatalf("event before the accepted one is %s", prev.GetEventType())
	}
	if want := prev.GetWorkflowTaskCompletedEventAttributes().GetStartedEventId() - 1; a.GetAcceptedRequestSequencingEventId() != want {
		t.Fatalf("sequencing event = %d, want %d", a.GetAcceptedRequestSequencingEventId(), want)
	}
	c := comp[0].GetWorkflowExecutionUpdateCompletedEventAttributes()
	if c.GetAcceptedEventId() != acc[0].GetEventId() || c.GetMeta().GetUpdateId() != "add-5" || c.GetOutcome().GetSuccess() == nil {
		t.Fatalf("completed event: %v", c)
	}
	if comp[0].GetEventId() != acc[0].GetEventId()+1 {
		t.Fatalf("completed event %d does not follow the accepted one %d", comp[0].GetEventId(), acc[0].GetEventId())
	}
	signalWorkflow(t, e, id, "finish", nil)
}

// TestRejectedUpdateLeavesNoEvents rejects updates in speculative tasks:
// the history does not change, and the worker goes on with the events it
// had (it dropped the task's two events), through further updates.
func TestRejectedUpdateLeavesNoEvents(t *testing.T) {
	t.Parallel()
	e := newCounterEnv(t)
	const id = "update-rejected"
	run := startWorkflow(t, e, client.StartWorkflowOptions{ID: id}, counterName, false)
	waitForTask(t, e, id)
	before := collectHistory(t, e.client, id, "")
	for i := range 2 {
		_, err := update(t, e, id, fmt.Sprintf("neg-%d", i), -1)
		if err == nil || !strings.Contains(err.Error(), "invalid addend: -1") {
			t.Fatalf("rejected update %d: %v", i, err)
		}
	}
	after := collectHistory(t, e.client, id, "")
	if len(after) != len(before) {
		t.Fatalf("history grew from %d to %d events after rejections", len(before), len(after))
	}
	if got, err := update(t, e, id, "add-2", 2); err != nil || got != 2 {
		t.Fatalf("update after rejections = %d, %v; want 2", got, err)
	}
	signalWorkflow(t, e, id, "finish", nil)
	var out int
	if err := getWorkflowResult(t, run, &out); err != nil || out != 2 {
		t.Fatalf("result = %d, %v; want 2", out, err)
	}
	events := collectHistory(t, e.client, id, "")
	for i, ev := range events {
		if ev.GetEventId() != int64(i+1) {
			t.Fatalf("event %d has ID %d", i+1, ev.GetEventId())
		}
	}
	if n := len(eventsOf(events, enumspb.EVENT_TYPE_WORKFLOW_TASK_FAILED)); n != 0 {
		t.Fatalf("%d workflow tasks failed", n)
	}
}

// TestUpdateDedup sends one update ID twice: the handler runs once and both
// calls get its result, also after the workflow closed. A new update to the
// closed workflow is NotFound.
func TestUpdateDedup(t *testing.T) {
	t.Parallel()
	e := newCounterEnv(t)
	const id = "update-dedup"
	run := startWorkflow(t, e, client.StartWorkflowOptions{ID: id}, counterName, false)
	waitForTask(t, e, id)
	for range 2 {
		if got, err := update(t, e, id, "same", 4); err != nil || got != 4 {
			t.Fatalf("update = %d, %v; want 4", got, err)
		}
	}
	if n := queryInt(t, e, id, "runs"); n != 1 {
		t.Fatalf("the handler ran %d times, want 1", n)
	}
	signalWorkflow(t, e, id, "finish", nil)
	if err := getWorkflowResult(t, run, nil); err != nil {
		t.Fatal(err)
	}
	if got, err := update(t, e, id, "same", 4); err != nil || got != 4 {
		t.Fatalf("update after close = %d, %v; want the recorded 4", got, err)
	}
	_, err := update(t, e, id, "new", 1)
	var nf *serviceerror.NotFound
	if !errors.As(err, &nf) || !strings.Contains(err.Error(), "workflow execution already completed") {
		t.Fatalf("new update after close: %v", err)
	}
}

// TestUpdateIDReusedAfterRejection: a rejection leaves nothing behind, so
// the same update ID is admitted again and can then be accepted.
func TestUpdateIDReusedAfterRejection(t *testing.T) {
	t.Parallel()
	e := newCounterEnv(t)
	const id = "update-reuse"
	startWorkflow(t, e, client.StartWorkflowOptions{ID: id}, counterName, true)
	waitForTask(t, e, id)
	if _, err := update(t, e, id, "big", 200); err == nil || !strings.Contains(err.Error(), "closed for 200") {
		t.Fatalf("gated update: %v", err)
	}
	// Polling a rejected update finds nothing, as on a Temporal server.
	ctx, cancel := rpcCtx(5 * time.Second)
	defer cancel()
	_, err := e.client.WorkflowService().PollWorkflowExecutionUpdate(ctx, &workflowservice.PollWorkflowExecutionUpdateRequest{
		Namespace:  temporalcompat.Namespace,
		UpdateRef:  &updatepb.UpdateRef{WorkflowExecution: &commonpb.WorkflowExecution{WorkflowId: id}, UpdateId: "big"},
		WaitPolicy: &updatepb.WaitPolicy{LifecycleStage: enumspb.UPDATE_WORKFLOW_EXECUTION_LIFECYCLE_STAGE_COMPLETED},
	})
	var nf *serviceerror.NotFound
	if !errors.As(err, &nf) {
		t.Fatalf("poll of a rejected update: %v", err)
	}
	signalWorkflow(t, e, id, "open", nil)
	// The SDK runs update handlers, validators included, before the main
	// coroutine: an update in the task that delivers the signal would still
	// find the gate closed.
	waitForCondition(t, "the gate opens", 10*time.Second, func() (bool, error) {
		ctx, cancel := rpcCtx(5 * time.Second)
		defer cancel()
		v, err := e.client.QueryWorkflow(ctx, id, "", "open")
		if err != nil {
			return false, err
		}
		var open bool
		return v.Get(&open) == nil && open, nil
	})
	if got, err := update(t, e, id, "big", 200); err != nil || got != 200 {
		t.Fatalf("update after open = %d, %v; want 200", got, err)
	}
	signalWorkflow(t, e, id, "finish", nil)
}

// TestUpdateWaitForAccepted returns once the update is accepted; its
// handler waits for a signal, and the handle gets the result after it.
func TestUpdateWaitForAccepted(t *testing.T) {
	t.Parallel()
	e := newCounterEnv(t)
	const id = "update-accepted"
	run := startWorkflow(t, e, client.StartWorkflowOptions{ID: id}, counterName, false)
	waitForTask(t, e, id)
	ctx, cancel := rpcCtx(10 * time.Second)
	defer cancel()
	h, err := e.client.UpdateWorkflow(ctx, client.UpdateWorkflowOptions{
		UpdateID: "slow", WorkflowID: id, UpdateName: "add", Args: []any{1000},
		WaitForStage: client.WorkflowUpdateStageAccepted,
	})
	if err != nil {
		t.Fatalf("update: %v", err)
	}
	done := make(chan error, 1)
	var out int
	go func() { done <- h.Get(ctx, &out) }()
	select {
	case err := <-done:
		t.Fatalf("the update completed before the release: %d, %v", out, err)
	case <-time.After(300 * time.Millisecond):
	}
	// Another handle for the same update, made from its ID.
	h2 := e.client.GetWorkflowUpdateHandle(client.GetWorkflowUpdateHandleOptions{WorkflowID: id, UpdateID: "slow"})
	signalWorkflow(t, e, id, "release", nil)
	if err := receiveWithTimeout(t, done, "update result"); err != nil || out != 1000 {
		t.Fatalf("update result = %d, %v; want 1000", out, err)
	}
	var out2 int
	if err := h2.Get(ctx, &out2); err != nil || out2 != 1000 {
		t.Fatalf("second handle = %d, %v", out2, err)
	}
	signalWorkflow(t, e, id, "finish", nil)
	if err := getWorkflowResult(t, run, nil); err != nil {
		t.Fatal(err)
	}
	events := collectHistory(t, e.client, id, "")
	acc := eventsOf(events, enumspb.EVENT_TYPE_WORKFLOW_EXECUTION_UPDATE_ACCEPTED)
	comp := eventsOf(events, enumspb.EVENT_TYPE_WORKFLOW_EXECUTION_UPDATE_COMPLETED)
	if len(acc) != 1 || len(comp) != 1 || comp[0].GetWorkflowExecutionUpdateCompletedEventAttributes().GetAcceptedEventId() != acc[0].GetEventId() {
		t.Fatalf("update events: %d accepted, %d completed", len(acc), len(comp))
	}
	if comp[0].GetEventId() < acc[0].GetEventId()+3 {
		t.Fatalf("the update completed in the task that accepted it")
	}
}

// TestUpdateAbortedByClose: an update accepted and not completed when the
// workflow completes fails with the server's failure.
func TestUpdateAbortedByClose(t *testing.T) {
	t.Parallel()
	e := newCounterEnv(t)
	const id = "update-aborted"
	run := startWorkflow(t, e, client.StartWorkflowOptions{ID: id}, counterName, false)
	waitForTask(t, e, id)
	ctx, cancel := rpcCtx(10 * time.Second)
	defer cancel()
	h, err := e.client.UpdateWorkflow(ctx, client.UpdateWorkflowOptions{
		UpdateID: "never", WorkflowID: id, UpdateName: "add", Args: []any{1000},
		WaitForStage: client.WorkflowUpdateStageAccepted,
	})
	if err != nil {
		t.Fatalf("update: %v", err)
	}
	signalWorkflow(t, e, id, "finish", nil)
	if err := getWorkflowResult(t, run, nil); err != nil {
		t.Fatal(err)
	}
	err = h.Get(ctx, nil)
	if err == nil || !strings.Contains(err.Error(), "Workflow Update failed because the Workflow completed before the Update completed.") {
		t.Fatalf("aborted update: %v", err)
	}
}

// TestUpdateAfterWorkerRestart accepts an update whose handler waits, then
// replaces the worker: the new one replays the history, rebuilding the
// request from the accepted event, and completes the update.
func TestUpdateAfterWorkerRestart(t *testing.T) {
	t.Parallel()
	e := newCounterEnv(t)
	const id = "update-restart"
	run := startWorkflow(t, e, client.StartWorkflowOptions{ID: id}, counterName, false)
	waitForTask(t, e, id)
	if got, err := update(t, e, id, "first", 3); err != nil || got != 3 {
		t.Fatalf("update = %d, %v", got, err)
	}
	ctx, cancel := rpcCtx(20 * time.Second)
	defer cancel()
	h, err := e.client.UpdateWorkflow(ctx, client.UpdateWorkflowOptions{
		UpdateID: "slow", WorkflowID: id, UpdateName: "add", Args: []any{1000},
		WaitForStage: client.WorkflowUpdateStageAccepted,
	})
	if err != nil {
		t.Fatalf("update: %v", err)
	}
	e.worker.Stop()
	w := worker.New(e.client, testTaskQueue, worker.Options{})
	registerWorkflow(w, counterName, counterWorkflow)
	if err := w.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(w.Stop)
	signalWorkflow(t, e, id, "release", nil)
	var out int
	if err := h.Get(ctx, &out); err != nil || out != 1003 {
		t.Fatalf("update after restart = %d, %v; want 1003", out, err)
	}
	signalWorkflow(t, e, id, "finish", nil)
	if err := getWorkflowResult(t, run, &out); err != nil || out != 1003 {
		t.Fatalf("result = %d, %v", out, err)
	}
	if n := len(eventsOf(collectHistory(t, e.client, id, ""), enumspb.EVENT_TYPE_WORKFLOW_TASK_FAILED)); n != 0 {
		t.Fatalf("%d workflow tasks failed after the restart", n)
	}
}

// TestUpdateAtClose admits an update while the task that completes the
// workflow is being recorded: the task fails with UNHANDLED_COMMAND, and the
// next task delivers the update.
func TestUpdateAtClose(t *testing.T) {
	t.Parallel()
	e := newCounterEnv(t)
	const id = "update-at-close"
	var once sync.Once
	var admitErr error
	temporalcompat.SetBeforeCloseRound(e.frontend, func(wfID string) {
		once.Do(func() {
			ctx, cancel := rpcCtx(5 * time.Second)
			defer cancel()
			admitErr = temporalcompat.AdmitUpdate(ctx, e.frontend, &workflowservice.UpdateWorkflowExecutionRequest{
				Namespace:         temporalcompat.Namespace,
				WorkflowExecution: &commonpb.WorkflowExecution{WorkflowId: wfID},
				Request: &updatepb.Request{
					Meta:  &updatepb.Meta{UpdateId: "late"},
					Input: &updatepb.Input{Name: "add", Args: mustPayloads(t, 7)},
				},
			})
		})
	})
	run := startWorkflow(t, e, client.StartWorkflowOptions{ID: id}, counterName, false)
	waitForTask(t, e, id)
	signalWorkflow(t, e, id, "finish", nil)
	if err := getWorkflowResult(t, run, nil); err != nil {
		t.Fatal(err)
	}
	if admitErr != nil {
		t.Fatalf("the late update was refused: %v", admitErr)
	}
	events := collectHistory(t, e.client, id, "")
	var unhandled int
	for _, ev := range eventsOf(events, enumspb.EVENT_TYPE_WORKFLOW_TASK_FAILED) {
		if ev.GetWorkflowTaskFailedEventAttributes().GetCause() == enumspb.WORKFLOW_TASK_FAILED_CAUSE_UNHANDLED_COMMAND {
			unhandled++
		}
	}
	if unhandled != 1 {
		t.Fatalf("%d UNHANDLED_COMMAND failures, want 1", unhandled)
	}
	// The update was delivered: the worker accepted or rejected it, and its
	// outcome is there for the caller.
	ctx, cancel := rpcCtx(5 * time.Second)
	defer cancel()
	resp, err := e.client.WorkflowService().PollWorkflowExecutionUpdate(ctx, &workflowservice.PollWorkflowExecutionUpdateRequest{
		Namespace:  temporalcompat.Namespace,
		UpdateRef:  &updatepb.UpdateRef{WorkflowExecution: &commonpb.WorkflowExecution{WorkflowId: id, RunId: run.GetRunID()}, UpdateId: "late"},
		WaitPolicy: &updatepb.WaitPolicy{LifecycleStage: enumspb.UPDATE_WORKFLOW_EXECUTION_LIFECYCLE_STAGE_COMPLETED},
	})
	if err != nil {
		var nf *serviceerror.NotFound
		if !errors.As(err, &nf) {
			t.Fatalf("poll the late update: %v", err)
		}
		t.Logf("the late update was rejected (no record left): %v", err)
		return
	}
	t.Logf("late update: stage %s, outcome %v; events %d", resp.GetStage(), resp.GetOutcome(), len(events))
	if resp.GetStage() != enumspb.UPDATE_WORKFLOW_EXECUTION_LIFECYCLE_STAGE_COMPLETED {
		t.Fatalf("late update stage %s", resp.GetStage())
	}
}

// TestUpdateErrors checks the RPCs' refusals.
func TestUpdateErrors(t *testing.T) {
	t.Parallel()
	e := newCounterEnv(t)
	const id = "update-errors"
	startWorkflow(t, e, client.StartWorkflowOptions{ID: id}, counterName, false)
	waitForTask(t, e, id)
	svc := e.client.WorkflowService()
	ctx, cancel := rpcCtx(5 * time.Second)
	defer cancel()
	var nf *serviceerror.NotFound
	var bad *serviceerror.InvalidArgument
	_, err := update(t, e, "no-such-workflow", "x", 1)
	if !errors.As(err, &nf) {
		t.Fatalf("update of an unknown workflow: %v", err)
	}
	_, err = svc.UpdateWorkflowExecution(ctx, &workflowservice.UpdateWorkflowExecutionRequest{
		Namespace: temporalcompat.Namespace, WorkflowExecution: &commonpb.WorkflowExecution{WorkflowId: id},
		Request: &updatepb.Request{Meta: &updatepb.Meta{UpdateId: "u"}, Input: &updatepb.Input{}},
	})
	if !errors.As(err, &bad) {
		t.Fatalf("update without a name: %v", err)
	}
	// A Temporal server refuses to wait for ADMITTED, and gives an update
	// without an ID one.
	_, err = svc.UpdateWorkflowExecution(ctx, &workflowservice.UpdateWorkflowExecutionRequest{
		Namespace: temporalcompat.Namespace, WorkflowExecution: &commonpb.WorkflowExecution{WorkflowId: id},
		WaitPolicy: &updatepb.WaitPolicy{LifecycleStage: enumspb.UPDATE_WORKFLOW_EXECUTION_LIFECYCLE_STAGE_ADMITTED},
		Request:    &updatepb.Request{Meta: &updatepb.Meta{UpdateId: "u"}, Input: &updatepb.Input{Name: "add", Args: mustPayloads(t, 1)}},
	})
	var denied *serviceerror.PermissionDenied
	if !errors.As(err, &denied) {
		t.Fatalf("update waiting for ADMITTED: %v", err)
	}
	resp, err := svc.UpdateWorkflowExecution(ctx, &workflowservice.UpdateWorkflowExecutionRequest{
		Namespace: temporalcompat.Namespace, WorkflowExecution: &commonpb.WorkflowExecution{WorkflowId: id},
		WaitPolicy: &updatepb.WaitPolicy{LifecycleStage: enumspb.UPDATE_WORKFLOW_EXECUTION_LIFECYCLE_STAGE_COMPLETED},
		Request:    &updatepb.Request{Meta: &updatepb.Meta{}, Input: &updatepb.Input{Name: "add", Args: mustPayloads(t, 2)}},
	})
	if err != nil || resp.GetUpdateRef().GetUpdateId() == "" || resp.GetOutcome().GetSuccess() == nil {
		t.Fatalf("update without an ID: %v, %v", resp, err)
	}
	_, err = svc.PollWorkflowExecutionUpdate(ctx, &workflowservice.PollWorkflowExecutionUpdateRequest{
		Namespace: temporalcompat.Namespace,
		UpdateRef: &updatepb.UpdateRef{WorkflowExecution: &commonpb.WorkflowExecution{WorkflowId: id}, UpdateId: "never-sent"},
	})
	if !errors.As(err, &nf) {
		t.Fatalf("poll of an unknown update: %v", err)
	}
	signalWorkflow(t, e, id, "finish", nil)
}

func mustPayloads(t *testing.T, v ...any) *commonpb.Payloads {
	t.Helper()
	p, err := converter.GetDefaultDataConverter().ToPayloads(v...)
	if err != nil {
		t.Fatal(err)
	}
	return p
}
