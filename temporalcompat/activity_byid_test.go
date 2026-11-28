package temporalcompat_test

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	enumspb "go.temporal.io/api/enums/v1"
	"go.temporal.io/api/serviceerror"
	taskqueuepb "go.temporal.io/api/taskqueue/v1"
	"go.temporal.io/api/workflowservice/v1"
	"go.temporal.io/sdk/activity"
	"go.temporal.io/sdk/client"
	"go.temporal.io/sdk/converter"
	"go.temporal.io/sdk/temporal"
	"go.temporal.io/sdk/worker"
	"go.temporal.io/sdk/workflow"

	"github.com/i2y/romancy/temporalcompat"
)

// registerPendingActivityWorkflow registers a workflow whose activity starts
// and then waits for an asynchronous completion.
func registerPendingActivityWorkflow(reg worker.Registry, wfName, actName, activityID, activityTaskQueue string, started chan<- struct{}) {
	pending := func(_ context.Context) (string, error) {
		select {
		case started <- struct{}{}:
		default:
		}
		return "", activity.ErrResultPending
	}
	wf := func(ctx workflow.Context) (string, error) {
		opts := workflow.ActivityOptions{
			ActivityID:          activityID,
			StartToCloseTimeout: 5 * time.Second,
			RetryPolicy:         &temporal.RetryPolicy{MaximumAttempts: 1},
		}
		if activityTaskQueue != "" {
			opts.TaskQueue = activityTaskQueue
		}
		ctx = workflow.WithActivityOptions(ctx, opts)
		var out string
		if err := workflow.ExecuteActivity(ctx, actName).Get(ctx, &out); err != nil {
			return "", err
		}
		return out, nil
	}
	registerWorkflow(reg, wfName, wf)
	registerActivity(reg, actName, pending)
}

func requireNotFoundMessage(t *testing.T, what string, err error, want string) {
	t.Helper()
	var nf *serviceerror.NotFound
	if !errors.As(asServiceError(err), &nf) {
		t.Fatalf("%s: %v, want NotFound", what, err)
	}
	if want != "" && nf.Message != want {
		t.Fatalf("%s: NotFound message = %q, want %q", what, nf.Message, want)
	}
}

func requireInvalidArgumentMessage(t *testing.T, what string, err error, want string) {
	t.Helper()
	var invalid *serviceerror.InvalidArgument
	if !errors.As(asServiceError(err), &invalid) {
		t.Fatalf("%s: %v, want InvalidArgument", what, err)
	}
	if invalid.Message != want {
		t.Fatalf("%s: InvalidArgument message = %q, want %q", what, invalid.Message, want)
	}
}

func TestCompleteActivityByIDEmptyRunID(t *testing.T) {
	t.Parallel()
	const wfName = "byid-empty-run-workflow"
	const actName = "byid-empty-run-activity"
	const activityID = "byid-empty-run-activity-id"

	started := make(chan struct{}, 1)
	e := newEnv(t, func(reg worker.Registry) {
		registerPendingActivityWorkflow(reg, wfName, actName, activityID, "", started)
	})
	run := startWorkflow(t, e, client.StartWorkflowOptions{ID: "byid-empty-run"}, wfName)
	receiveWithTimeout(t, started, "activity start")

	ctx, cancel := rpcCtx(5 * time.Second)
	err := e.client.CompleteActivityByID(ctx, temporalcompat.Namespace, run.GetID(), "", activityID, "completed-by-id", nil)
	cancel()
	if err != nil {
		t.Fatalf("complete activity by ID with an empty run ID: %v", err)
	}
	var out string
	if err := getWorkflowResult(t, run, &out); err != nil {
		t.Fatalf("workflow result: %v", err)
	}
	if out != "completed-by-id" {
		t.Fatalf("result = %q, want completed-by-id", out)
	}
}

func TestFailActivityByID(t *testing.T) {
	t.Parallel()
	const wfName = "byid-fail-workflow"
	const actName = "byid-fail-activity"
	const activityID = "byid-fail-activity-id"

	started := make(chan struct{}, 1)
	e := newEnv(t, func(reg worker.Registry) {
		registerPendingActivityWorkflow(reg, wfName, actName, activityID, "", started)
	})
	run := startWorkflow(t, e, client.StartWorkflowOptions{ID: "byid-fail"}, wfName)
	receiveWithTimeout(t, started, "activity start")

	ctx, cancel := rpcCtx(5 * time.Second)
	err := e.client.CompleteActivityByID(ctx, temporalcompat.Namespace, run.GetID(), run.GetRunID(), activityID, nil, errors.New("boom"))
	cancel()
	if err != nil {
		t.Fatalf("fail activity by ID: %v", err)
	}
	err = getWorkflowResult(t, run, nil)
	if err == nil {
		t.Fatal("workflow unexpectedly succeeded")
	}
	var activityErr *temporal.ActivityError
	if !errors.As(err, &activityErr) {
		t.Fatalf("error %T (%v) does not contain ActivityError", err, err)
	}
	var applicationErr *temporal.ApplicationError
	if !errors.As(err, &applicationErr) {
		t.Fatalf("error %T (%v) does not contain ApplicationError", err, err)
	}
	if applicationErr.Message() != "boom" {
		t.Fatalf("application error message = %q, want boom", applicationErr.Message())
	}
}

func TestCancelActivityByID(t *testing.T) {
	t.Parallel()
	const wfName = "byid-cancel-workflow"
	const actName = "byid-cancel-activity"
	const activityID = "byid-cancel-activity-id"

	started := make(chan struct{}, 1)
	pending := func(_ context.Context) (string, error) {
		select {
		case started <- struct{}{}:
		default:
		}
		return "", activity.ErrResultPending
	}
	wf := func(ctx workflow.Context) (string, error) {
		activityCtx, cancelActivity := workflow.WithCancel(ctx)
		activityCtx = workflow.WithActivityOptions(activityCtx, workflow.ActivityOptions{
			ActivityID:          activityID,
			StartToCloseTimeout: 5 * time.Second,
			WaitForCancellation: true,
			RetryPolicy:         &temporal.RetryPolicy{MaximumAttempts: 1},
		})
		future := workflow.ExecuteActivity(activityCtx, actName)
		workflow.GetSignalChannel(ctx, "cancel-now").Receive(ctx, nil)
		cancelActivity()
		var out string
		if err := future.Get(ctx, &out); err != nil {
			return "", err
		}
		return out, nil
	}
	e := newEnv(t, func(reg worker.Registry) {
		registerWorkflow(reg, wfName, wf)
		registerActivity(reg, actName, pending)
	})
	run := startWorkflow(t, e, client.StartWorkflowOptions{ID: "byid-cancel"}, wfName)
	receiveWithTimeout(t, started, "activity start")

	ctx, cancel := rpcCtx(5 * time.Second)
	err := e.client.SignalWorkflow(ctx, run.GetID(), run.GetRunID(), "cancel-now", nil)
	cancel()
	if err != nil {
		t.Fatalf("signal cancellation: %v", err)
	}
	waitForCondition(t, "activity cancel request", 5*time.Second, func() (bool, error) {
		ctx, cancel := rpcCtx(2 * time.Second)
		defer cancel()
		desc, err := e.client.DescribeWorkflow(ctx, run.GetID(), run.GetRunID())
		if err != nil {
			return false, err
		}
		for _, pendingActivity := range desc.RawResponse.GetPendingActivities() {
			if pendingActivity.GetActivityId() == activityID {
				return pendingActivity.GetState() == enumspb.PENDING_ACTIVITY_STATE_CANCEL_REQUESTED, nil
			}
		}
		return false, nil
	})

	ctx, cancel = rpcCtx(5 * time.Second)
	err = e.client.CompleteActivityByID(ctx, temporalcompat.Namespace, run.GetID(), run.GetRunID(), activityID, nil, temporal.NewCanceledError("why"))
	cancel()
	if err != nil {
		t.Fatalf("cancel activity by ID: %v", err)
	}
	err = getWorkflowResult(t, run, nil)
	if err == nil {
		t.Fatal("workflow unexpectedly succeeded")
	}
	var canceledErr *temporal.CanceledError
	if !errors.As(err, &canceledErr) {
		t.Fatalf("error %T (%v) does not contain CanceledError", err, err)
	}
}

func TestHeartbeatActivityByID(t *testing.T) {
	t.Parallel()
	const wfName = "byid-heartbeat-workflow"
	const actName = "byid-heartbeat-activity"
	const activityID = "byid-heartbeat-activity-id"

	started := make(chan struct{}, 1)
	e := newEnv(t, func(reg worker.Registry) {
		registerPendingActivityWorkflow(reg, wfName, actName, activityID, "", started)
	})
	run := startWorkflow(t, e, client.StartWorkflowOptions{ID: "byid-heartbeat"}, wfName)
	receiveWithTimeout(t, started, "activity start")

	ctx, cancel := rpcCtx(5 * time.Second)
	err := e.client.RecordActivityHeartbeatByID(ctx, temporalcompat.Namespace, run.GetID(), run.GetRunID(), activityID, "progress-1")
	cancel()
	if err != nil {
		t.Fatalf("record activity heartbeat by ID: %v", err)
	}
	// DescribeWorkflowExecution shows the heartbeat, as on a Temporal
	// server, and the attempt stays completable by ID.
	desc := describeWorkflow(t, e.client, run.GetID(), run.GetRunID())
	pending := desc.RawResponse.GetPendingActivities()
	if len(pending) != 1 {
		t.Fatalf("pending activities = %d, want 1", len(pending))
	}
	var details string
	if p := pending[0]; p.GetState() != enumspb.PENDING_ACTIVITY_STATE_STARTED || p.GetLastHeartbeatTime() == nil ||
		converter.GetDefaultDataConverter().FromPayloads(p.GetHeartbeatDetails(), &details) != nil || details != "progress-1" {
		t.Fatalf("pending activity = %v, want started with the heartbeat details progress-1", p)
	}

	ctx, cancel = rpcCtx(5 * time.Second)
	err = e.client.CompleteActivityByID(ctx, temporalcompat.Namespace, run.GetID(), run.GetRunID(), activityID, "after-heartbeat", nil)
	cancel()
	if err != nil {
		t.Fatalf("complete activity by ID after heartbeat: %v", err)
	}
	var out string
	if err := getWorkflowResult(t, run, &out); err != nil {
		t.Fatalf("workflow result: %v", err)
	}
	if out != "after-heartbeat" {
		t.Fatalf("result = %q, want after-heartbeat", out)
	}
}

func TestActivityByIDErrors(t *testing.T) {
	t.Parallel()
	const wfName = "byid-errors-workflow"
	const actName = "byid-errors-activity"
	const activityID = "byid-errors-activity-id"

	started := make(chan struct{}, 1)
	e := newEnv(t, func(reg worker.Registry) {
		registerPendingActivityWorkflow(reg, wfName, actName, activityID, "", started)
	})
	run := startWorkflow(t, e, client.StartWorkflowOptions{ID: "byid-errors"}, wfName)
	receiveWithTimeout(t, started, "activity start")
	ws := e.client.WorkflowService()
	completeRaw := func(workflowID, runID, activityID string) error {
		ctx, cancel := rpcCtx(5 * time.Second)
		defer cancel()
		_, err := ws.RespondActivityTaskCompletedById(ctx, &workflowservice.RespondActivityTaskCompletedByIdRequest{
			Namespace: temporalcompat.Namespace, WorkflowId: workflowID, RunId: runID, ActivityId: activityID,
		})
		return err
	}

	requireInvalidArgumentMessage(t, "empty workflow ID", completeRaw("", "", activityID), "WorkflowId is not set on request.")
	requireInvalidArgumentMessage(t, "empty activity ID", completeRaw(run.GetID(), run.GetRunID(), ""), "ActivityId is not set on request.")
	requireNotFoundMessage(t, "unknown workflow ID", completeRaw("missing-workflow", "", activityID), "workflow execution already completed")
	requireNotFoundMessage(t, "wrong run ID", completeRaw(run.GetID(), "not-the-run", activityID), "workflow execution already completed")
	requireNotFoundMessage(t, "unknown activity ID", completeRaw(run.GetID(), run.GetRunID(), "missing-activity"),
		"cannot find pending activity with ActivityID missing-activity, check workflow execution history for more details")

	ctx, cancel := rpcCtx(5 * time.Second)
	err := e.client.CompleteActivityByID(ctx, temporalcompat.Namespace, run.GetID(), run.GetRunID(), activityID, "done", nil)
	cancel()
	if err != nil {
		t.Fatalf("first completion: %v", err)
	}
	ctx, cancel = rpcCtx(5 * time.Second)
	err = e.client.CompleteActivityByID(ctx, temporalcompat.Namespace, run.GetID(), run.GetRunID(), activityID, "again", nil)
	cancel()
	requireNotFoundMessage(t, "second completion", err, "")

	var out string
	if err := getWorkflowResult(t, run, &out); err != nil {
		t.Fatalf("workflow result: %v", err)
	}
	if out != "done" {
		t.Fatalf("result = %q, want done", out)
	}
	requireNotFoundMessage(t, "completed workflow", completeRaw(run.GetID(), run.GetRunID(), activityID), "workflow execution already completed")
}

func TestActivityByIDNotTaken(t *testing.T) {
	t.Parallel()
	const wfName = "byid-not-taken-workflow"
	const actName = "byid-not-taken-activity"
	const activityID = "byid-not-taken-activity-id"
	const unpolledQueue = "byid-unpolled-activity-queue"

	started := make(chan struct{}, 1)
	e := newEnv(t, func(reg worker.Registry) {
		registerPendingActivityWorkflow(reg, wfName, actName, activityID, unpolledQueue, started)
	})
	run := startWorkflow(t, e, client.StartWorkflowOptions{ID: "byid-not-taken"}, wfName)
	ws := e.client.WorkflowService()
	var completeErr error
	complete := func() error {
		ctx, cancel := rpcCtx(5 * time.Second)
		defer cancel()
		_, err := ws.RespondActivityTaskCompletedById(ctx, &workflowservice.RespondActivityTaskCompletedByIdRequest{
			Namespace: temporalcompat.Namespace, WorkflowId: run.GetID(), RunId: run.GetRunID(), ActivityId: activityID,
		})
		return err
	}
	waitForCondition(t, "scheduled but untaken activity", 5*time.Second, func() (bool, error) {
		completeErr = complete()
		if completeErr == nil {
			return true, nil
		}
		var nf *serviceerror.NotFound
		if !errors.As(asServiceError(completeErr), &nf) {
			return false, fmt.Errorf("unexpected completion error: %w", completeErr)
		}
		if nf.Message == "activity task not found" {
			return true, nil
		}
		if strings.HasPrefix(nf.Message, "cannot find pending activity with ActivityID ") {
			return false, nil // the round is visible before its activity goroutine queued the attempt
		}
		return false, fmt.Errorf("unexpected NotFound: %s", nf.Message)
	})
	if completeErr == nil {
		t.Fatal("completion of an activity no worker polled unexpectedly succeeded")
	}
	requireNotFoundMessage(t, "untaken activity", completeErr, "activity task not found")
}

func TestListTaskQueuePartitions(t *testing.T) {
	t.Parallel()
	e := newEnv(t, nil)
	ws := e.client.WorkflowService()

	ctx, cancel := rpcCtx(5 * time.Second)
	res, err := ws.ListTaskQueuePartitions(ctx, &workflowservice.ListTaskQueuePartitionsRequest{
		Namespace: temporalcompat.Namespace, TaskQueue: &taskqueuepb.TaskQueue{Name: testTaskQueue},
	})
	cancel()
	if err != nil {
		t.Fatalf("list task queue partitions: %v", err)
	}
	wantOwner, hostErr := os.Hostname()
	if hostErr != nil {
		wantOwner = "localhost"
	}
	for kind, partitions := range map[string][]*taskqueuepb.TaskQueuePartitionMetadata{
		"activity": res.GetActivityTaskQueuePartitions(),
		"workflow": res.GetWorkflowTaskQueuePartitions(),
	} {
		if len(partitions) != 1 {
			t.Fatalf("%s partitions = %d, want 1", kind, len(partitions))
		}
		if partitions[0].GetKey() != testTaskQueue {
			t.Fatalf("%s partition key = %q, want %q", kind, partitions[0].GetKey(), testTaskQueue)
		}
		if partitions[0].GetOwnerHostName() != wantOwner {
			t.Fatalf("%s partition owner = %q, want %q", kind, partitions[0].GetOwnerHostName(), wantOwner)
		}
	}

	ctx, cancel = rpcCtx(5 * time.Second)
	defer cancel()
	_, err = ws.ListTaskQueuePartitions(ctx, &workflowservice.ListTaskQueuePartitionsRequest{
		Namespace: temporalcompat.Namespace, TaskQueue: &taskqueuepb.TaskQueue{},
	})
	requireInvalidArgumentMessage(t, "empty task queue name", err, "missing task queue name")
	_, err = ws.ListTaskQueuePartitions(ctx, &workflowservice.ListTaskQueuePartitionsRequest{Namespace: temporalcompat.Namespace})
	requireInvalidArgumentMessage(t, "no task queue", err, "taskQueue is not set")
}
