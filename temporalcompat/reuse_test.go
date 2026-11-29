package temporalcompat_test

import (
	"errors"
	"strings"
	"testing"
	"time"

	commandpb "go.temporal.io/api/command/v1"
	commonpb "go.temporal.io/api/common/v1"
	enumspb "go.temporal.io/api/enums/v1"
	historypb "go.temporal.io/api/history/v1"
	"go.temporal.io/api/serviceerror"
	taskqueuepb "go.temporal.io/api/taskqueue/v1"
	"go.temporal.io/api/workflowservice/v1"
	"go.temporal.io/sdk/client"
	"go.temporal.io/sdk/worker"

	"github.com/i2y/romancy/temporalcompat"
)

func (h *handWorker) startTerminatingExisting(wfID, requestID string) error {
	_, err := h.ws.StartWorkflowExecution(h.ctx, &workflowservice.StartWorkflowExecutionRequest{
		Namespace: temporalcompat.Namespace, WorkflowId: wfID, RequestId: requestID,
		WorkflowType: &commonpb.WorkflowType{Name: "reuse-workflow"}, TaskQueue: &taskqueuepb.TaskQueue{Name: idleTaskQueue},
		WorkflowIdConflictPolicy: enumspb.WORKFLOW_ID_CONFLICT_POLICY_TERMINATE_EXISTING, Identity: handIdentity,
	})
	return err
}

// TestRestartTooSoonIsBusy: as on a Temporal server
// (resolveDuplicateWorkflowStart), with start time validation, a start that
// would terminate a run started within WorkflowIDReuseMinimalInterval fails
// with ResourceExhausted (BUSY_WORKFLOW); once the interval has passed, it
// terminates the run.
func TestRestartTooSoonIsBusy(t *testing.T) {
	t.Parallel()
	e := newEnvWith(t, func(o *temporalcompat.Options) { o.EnableWorkflowIDReuseStartTimeValidation = true }, worker.Options{}, func(worker.Registry) {})
	h := newHandWorker(t, e)
	const wfID = "restart-too-soon"
	first := startWorkflow(t, e, client.StartWorkflowOptions{ID: wfID, TaskQueue: idleTaskQueue}, "reuse-workflow")
	started := time.Now()
	err := h.startTerminatingExisting(wfID, "second")
	var busy *serviceerror.ResourceExhausted
	if !errors.As(err, &busy) || busy.Cause != enumspb.RESOURCE_EXHAUSTED_CAUSE_BUSY_WORKFLOW ||
		busy.Scope != enumspb.RESOURCE_EXHAUSTED_SCOPE_NAMESPACE ||
		!strings.HasPrefix(busy.Message, "Too many restarts for workflow "+wfID+". Time since last start: ") {
		t.Fatalf("a restart at once: %v, want ResourceExhausted BUSY_WORKFLOW", err)
	}
	requireHistory(t, "the run after the refused restart", collectHistory(t, e.client, wfID, first.GetRunID()), evStarted, evWTSched)
	time.Sleep(time.Until(started.Add(1100 * time.Millisecond)))
	if err := h.startTerminatingExisting(wfID, "third"); err != nil {
		t.Fatalf("a restart after the interval: %v", err)
	}
	requireHistory(t, "the terminated run", collectHistory(t, e.client, wfID, first.GetRunID()), evStarted, evWTSched, evTerminated)
}

// TestRestartSoonWithoutValidation: without start time validation, the
// default on a Temporal server, a start may terminate a run that has just
// started.
func TestRestartSoonWithoutValidation(t *testing.T) {
	t.Parallel()
	e := newEnv(t, func(worker.Registry) {})
	h := newHandWorker(t, e)
	const wfID = "restart-soon"
	first := startWorkflow(t, e, client.StartWorkflowOptions{ID: wfID, TaskQueue: idleTaskQueue}, "reuse-workflow")
	if err := h.startTerminatingExisting(wfID, "second"); err != nil {
		t.Fatalf("a restart at once: %v", err)
	}
	requireHistory(t, "the terminated run", collectHistory(t, e.client, wfID, first.GetRunID()), evStarted, evWTSched, evTerminated)
}

// newRunOf is the run that the last event of events, a continue-as-new,
// started, and its history.
func newRunOf(t *testing.T, e *env, wfID string, events []*historypb.HistoryEvent) []*historypb.HistoryEvent {
	t.Helper()
	next := events[len(events)-1].GetWorkflowExecutionContinuedAsNewEventAttributes().GetNewExecutionRunId()
	if next == "" {
		t.Fatalf("the last event is not a continue-as-new: %v", events[len(events)-1])
	}
	return collectHistory(t, e.client, wfID, next)
}

// TestQuickContinueAsNewWaits: as on a Temporal server
// (ContinueAsNewMinBackoff), the run that continues a run as new within
// WorkflowIDReuseMinimalInterval of its execution time waits for the rest
// of the interval before its first task.
func TestQuickContinueAsNewWaits(t *testing.T) {
	t.Parallel()
	e := newEnv(t, func(worker.Registry) {})
	h := newHandWorker(t, e)
	const wfID = "quick-continue-as-new"
	run := startWorkflow(t, e, client.StartWorkflowOptions{ID: wfID, TaskQueue: idleTaskQueue}, "reuse-workflow")
	if err := h.complete(h.poll(1), continueAsNewCommand(&commandpb.ContinueAsNewWorkflowExecutionCommandAttributes{
		WorkflowType: &commonpb.WorkflowType{Name: "reuse-workflow"},
	})); err != nil {
		t.Fatalf("continue as new: %v", err)
	}
	events := newRunOf(t, e, wfID, collectHistory(t, e.client, wfID, run.GetRunID()))
	started := events[0]
	backoff := started.GetWorkflowExecutionStartedEventAttributes().GetFirstWorkflowTaskBackoff().AsDuration()
	if backoff <= 0 || backoff > time.Second {
		t.Fatalf("the new run's first task backoff %s, want the rest of a second", backoff)
	}
	requireHistory(t, "the new run in its backoff", events, evStarted)
	wt := h.poll(1)
	if due := started.GetEventTime().AsTime().Add(backoff); wt.GetScheduledTime().AsTime().Before(due) {
		t.Fatalf("the new run's first task scheduled at %s, before its backoff ended at %s", wt.GetScheduledTime().AsTime(), due)
	}
}

// TestContinueAsNewWithoutReuseInterval: with no
// WorkflowIDReuseMinimalInterval, the new run's first task does not wait.
func TestContinueAsNewWithoutReuseInterval(t *testing.T) {
	t.Parallel()
	e := newEnvWith(t, func(o *temporalcompat.Options) { o.WorkflowIDReuseMinimalInterval = -1 }, worker.Options{}, func(worker.Registry) {})
	h := newHandWorker(t, e)
	const wfID = "continue-as-new-no-interval"
	run := startWorkflow(t, e, client.StartWorkflowOptions{ID: wfID, TaskQueue: idleTaskQueue}, "reuse-workflow")
	if err := h.complete(h.poll(1), continueAsNewCommand(&commandpb.ContinueAsNewWorkflowExecutionCommandAttributes{
		WorkflowType: &commonpb.WorkflowType{Name: "reuse-workflow"},
	})); err != nil {
		t.Fatalf("continue as new: %v", err)
	}
	events := newRunOf(t, e, wfID, collectHistory(t, e.client, wfID, run.GetRunID()))
	if b := events[0].GetWorkflowExecutionStartedEventAttributes().GetFirstWorkflowTaskBackoff(); b != nil {
		t.Fatalf("the new run's first task backoff %s, want none", b.AsDuration())
	}
	requireHistory(t, "the new run", events, evStarted, evWTSched)
}
