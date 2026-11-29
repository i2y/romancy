package temporalcompat_test

import (
	"errors"
	"testing"
	"time"

	commandpb "go.temporal.io/api/command/v1"
	enumspb "go.temporal.io/api/enums/v1"
	"go.temporal.io/api/serviceerror"
	taskqueuepb "go.temporal.io/api/taskqueue/v1"
	"go.temporal.io/sdk/client"
	"go.temporal.io/sdk/worker"
)

// TestClosingTaskStartsNoChild: as on a Temporal server, which starts no
// child once its parent closed (processStartChildExecution), a child that
// the task closing the run initiated is never started, whatever its parent
// close policy. A workflow keeps a child that outlives it only by waiting
// for the child's start.
func TestClosingTaskStartsNoChild(t *testing.T) {
	t.Parallel()
	e := newEnv(t, func(worker.Registry) {})
	h := newHandWorker(t, e)
	const wfID = "closing-task-children"
	run := startWorkflow(t, e, client.StartWorkflowOptions{ID: wfID, TaskQueue: idleTaskQueue}, "closing-workflow")
	policies := []enumspb.ParentClosePolicy{
		enumspb.PARENT_CLOSE_POLICY_ABANDON, enumspb.PARENT_CLOSE_POLICY_TERMINATE, enumspb.PARENT_CLOSE_POLICY_REQUEST_CANCEL,
	}
	cmds := make([]*commandpb.Command, 0, len(policies)+1)
	for _, p := range policies {
		cmds = append(cmds, childCommand(&commandpb.StartChildWorkflowExecutionCommandAttributes{
			WorkflowId: wfID + "-" + p.String(), TaskQueue: &taskqueuepb.TaskQueue{Name: unservedChildQueue}, ParentClosePolicy: p,
		}))
		terminateAtEnd(t, e, wfID+"-"+p.String(), "")
	}
	if err := h.complete(h.poll(1), append(cmds, completeCommand(nil))...); err != nil {
		t.Fatalf("complete with the children's starts and the close: %v", err)
	}
	waitInstanceEnded(t, e, run.GetRunID()) // the close steps are taken
	requireHistory(t, "the parent", collectHistory(t, e.client, wfID, run.GetRunID()),
		evStarted, evWTSched, evWTStarted, evWTDone, evChildInitiated, evChildInitiated, evChildInitiated, evClosed)
	for _, p := range policies {
		ctx, cancel := rpcCtx(5 * time.Second)
		_, err := e.client.DescribeWorkflow(ctx, wfID+"-"+p.String(), "")
		cancel()
		var notFound *serviceerror.NotFound
		if !errors.As(err, &notFound) {
			t.Errorf("the %s child: %v; want NotFound, as it never started", p, err)
		}
	}
}
