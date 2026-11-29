package temporalcompat_test

import (
	"testing"
	"time"

	commandpb "go.temporal.io/api/command/v1"
	enumspb "go.temporal.io/api/enums/v1"
	historypb "go.temporal.io/api/history/v1"
	taskqueuepb "go.temporal.io/api/taskqueue/v1"
	"go.temporal.io/sdk/client"
	"go.temporal.io/sdk/worker"

	"github.com/i2y/romancy/temporalcompat"
)

// childTaskQueue is a second queue that no worker polls, which
// withChildQueue lets the frontend serve.
const childTaskQueue = "tq-child"

func withChildQueue(o *temporalcompat.Options) { o.TaskQueues = append(o.TaskQueues, childTaskQueue) }

// requireTerminatedStartedTask checks the history of a run terminated with
// a workflow task a worker had: as on a Temporal server
// (TerminateWorkflow), the task fails with FORCE_CLOSE_COMMAND before the
// terminated event.
func requireTerminatedStartedTask(t *testing.T, what string, events []*historypb.HistoryEvent, reason string) {
	t.Helper()
	requireHistory(t, what, events, evStarted, evWTSched, evWTStarted, evWTFailed, evTerminated)
	requireForceClosed(t, events[3], 2, 3)
	if got := events[4].GetWorkflowExecutionTerminatedEventAttributes().GetReason(); got != reason {
		t.Fatalf("%s: terminated with the reason %q, want %q", what, got, reason)
	}
}

// TestParentCloseFailsTheChildsStartedTask: a parent close policy that
// terminates a child fails the task a worker of the child has, as a
// terminate request does.
func TestParentCloseFailsTheChildsStartedTask(t *testing.T) {
	t.Parallel()
	e := newEnvWith(t, withChildQueue, worker.Options{}, func(worker.Registry) {})
	h := newHandWorker(t, e)
	const parentID, childID = "parent-close-held", "parent-close-held-child"
	startWorkflow(t, e, client.StartWorkflowOptions{ID: parentID, TaskQueue: idleTaskQueue}, "parent-workflow")
	if err := h.complete(h.poll(1), childCommand(&commandpb.StartChildWorkflowExecutionCommandAttributes{
		WorkflowId: childID, TaskQueue: &taskqueuepb.TaskQueue{Name: childTaskQueue},
		ParentClosePolicy: enumspb.PARENT_CLOSE_POLICY_TERMINATE,
	})); err != nil {
		t.Fatalf("start the child: %v", err)
	}
	h.pollQueue(childTaskQueue, enumspb.TASK_QUEUE_KIND_NORMAL, 1) // the child's task, which its worker keeps
	if err := h.complete(h.poll(1), completeCommand(nil)); err != nil {
		t.Fatalf("complete the parent: %v", err)
	}
	child := waitForStatus(t, e, childID, enumspb.WORKFLOW_EXECUTION_STATUS_TERMINATED)
	requireTerminatedStartedTask(t, "the child", collectHistory(t, e.client, childID, child.GetWorkflowExecutionInfo().GetExecution().GetRunId()),
		"by parent close policy")
}

// TestChildStartFailsTheStartedTaskOfTheRunItTerminates: a child's start
// whose reuse policy terminates the open run of its workflow ID fails the
// task a worker of that run has, as a start request does.
func TestChildStartFailsTheStartedTaskOfTheRunItTerminates(t *testing.T) {
	t.Parallel()
	e := newEnvWith(t, withChildQueue, worker.Options{}, func(worker.Registry) {})
	h := newHandWorker(t, e)
	const parentID, childID = "child-start-held", "child-start-held-child"
	victim := startWorkflow(t, e, client.StartWorkflowOptions{ID: childID, TaskQueue: childTaskQueue}, "child-workflow")
	h.pollQueue(childTaskQueue, enumspb.TASK_QUEUE_KIND_NORMAL, 1) // its task, which its worker keeps
	startWorkflow(t, e, client.StartWorkflowOptions{ID: parentID, TaskQueue: idleTaskQueue}, "parent-workflow")
	if err := h.complete(h.poll(1), childCommand(&commandpb.StartChildWorkflowExecutionCommandAttributes{
		WorkflowId: childID, TaskQueue: &taskqueuepb.TaskQueue{Name: childTaskQueue},
		WorkflowIdReusePolicy: enumspb.WORKFLOW_ID_REUSE_POLICY_TERMINATE_IF_RUNNING, //nolint:staticcheck // the policy a child's start may still name
		ParentClosePolicy:     enumspb.PARENT_CLOSE_POLICY_ABANDON,
	})); err != nil {
		t.Fatalf("start the child: %v", err)
	}
	waitForCondition(t, "the run is terminated", 10*time.Second, func() (bool, error) {
		return describeWorkflow(t, e.client, childID, victim.GetRunID()).Status == enumspb.WORKFLOW_EXECUTION_STATUS_TERMINATED, nil
	})
	requireTerminatedStartedTask(t, "the terminated run", collectHistory(t, e.client, childID, victim.GetRunID()),
		"TerminateIfRunning WorkflowIdReusePolicy")
}

// TestUpdateWithStartFailsTheStartedTaskOfTheRunItTerminates: an
// update-with-start that terminates the open run fails the task a worker of
// that run has, as a start request does.
func TestUpdateWithStartFailsTheStartedTaskOfTheRunItTerminates(t *testing.T) {
	t.Parallel()
	e := newCounterEnv(t)
	h := newHandWorker(t, e)
	const wfID = "uws-terminate-held"
	first := startWorkflow(t, e, client.StartWorkflowOptions{ID: wfID, TaskQueue: idleTaskQueue}, counterName, false)
	h.poll(1) // the first run's task, which its worker keeps
	resp, err := h.ws.ExecuteMultiOperation(h.ctx, uwsRequest(t, wfID, "uws-second", "upd-1", 5, enumspb.WORKFLOW_ID_CONFLICT_POLICY_TERMINATE_EXISTING))
	if err != nil {
		t.Fatalf("update-with-start: %v", err)
	}
	if start, _, got := uwsResult(t, resp); !start.GetStarted() || got != 5 {
		t.Fatalf("update-with-start: started %v, result %d, want a new run and 5", start.GetStarted(), got)
	}
	requireTerminatedStartedTask(t, "the first run", collectHistory(t, e.client, wfID, first.GetRunID()),
		"TerminateIfRunning WorkflowIdReusePolicy")
}

// TestScheduleTerminateFailsTheStartedTask: a schedule whose overlap
// policy terminates the run it started fails the task a worker of that run
// has, as a terminate request does.
func TestScheduleTerminateFailsTheStartedTask(t *testing.T) {
	t.Parallel()
	e := newEnv(t, func(worker.Registry) {})
	h := newHandWorker(t, e)
	sh := createSchedule(t, e.client, client.ScheduleOptions{
		ID: "terminate-held", Spec: hourlyFromTomorrow(), Overlap: enumspb.SCHEDULE_OVERLAP_POLICY_TERMINATE_OTHER,
		Action: &client.ScheduleWorkflowAction{ID: "terminate-held-wf", Workflow: "sched-held", TaskQueue: idleTaskQueue},
	})
	triggerSchedule(t, sh, enumspb.SCHEDULE_OVERLAP_POLICY_UNSPECIFIED)
	first := waitForActions(t, sh, 1).Info.RunningWorkflows[0]
	h.poll(1) // the first run's task, which its worker keeps
	// A run started in the same second would have the same workflow ID.
	time.Sleep(time.Until(time.Now().Truncate(time.Second).Add(time.Second + 50*time.Millisecond)))
	triggerSchedule(t, sh, enumspb.SCHEDULE_OVERLAP_POLICY_UNSPECIFIED)
	waitForActions(t, sh, 2)
	requireTerminatedStartedTask(t, "the first run", collectHistory(t, e.client, first.WorkflowID, first.FirstExecutionRunID),
		"terminated by schedule overlap policy")
}
