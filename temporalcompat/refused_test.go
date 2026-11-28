package temporalcompat_test

import (
	"testing"
	"time"

	commandpb "go.temporal.io/api/command/v1"
	commonpb "go.temporal.io/api/common/v1"
	enumspb "go.temporal.io/api/enums/v1"
	taskqueuepb "go.temporal.io/api/taskqueue/v1"
	"go.temporal.io/api/workflowservice/v1"
	"go.temporal.io/sdk/client"
	"go.temporal.io/sdk/worker"

	"github.com/i2y/romancy/temporalcompat"
)

// TestRefusedCommand completes workflow tasks by hand with a command a
// Temporal server refuses (RespondWorkflowTaskCompleted): the worker hears
// InvalidArgument with the server's message, the first attempt fails with
// a server failure, and a later attempt records nothing and stays started
// until its timeout.
func TestRefusedCommand(t *testing.T) {
	t.Parallel()
	const identity = "refusing-worker"
	e := newEnv(t, func(worker.Registry) {})
	ws := e.client.WorkflowService()
	run := startWorkflow(t, e, client.StartWorkflowOptions{
		ID: "refused-command", TaskQueue: idleTaskQueue, WorkflowTaskTimeout: time.Second,
	}, "refused-command-workflow")
	ctx, cancel := rpcCtx(20 * time.Second)
	defer cancel()

	poll := func(attempt int32) *workflowservice.PollWorkflowTaskQueueResponse {
		t.Helper()
		wt, err := ws.PollWorkflowTaskQueue(ctx, &workflowservice.PollWorkflowTaskQueueRequest{
			Namespace: temporalcompat.Namespace, TaskQueue: &taskqueuepb.TaskQueue{Name: idleTaskQueue}, Identity: identity,
		})
		if err != nil {
			t.Fatalf("poll attempt %d: %v", attempt, err)
		}
		if wt.GetAttempt() != attempt {
			t.Fatalf("polled attempt %d, want %d", wt.GetAttempt(), attempt)
		}
		return wt
	}
	complete := func(wt *workflowservice.PollWorkflowTaskQueueResponse, commands ...*commandpb.Command) error {
		_, err := ws.RespondWorkflowTaskCompleted(ctx, &workflowservice.RespondWorkflowTaskCompletedRequest{
			Namespace: temporalcompat.Namespace, TaskToken: wt.GetTaskToken(), Identity: identity, Commands: commands,
		})
		return err
	}
	badSignal := &commandpb.Command{
		CommandType: enumspb.COMMAND_TYPE_SIGNAL_EXTERNAL_WORKFLOW_EXECUTION,
		Attributes: &commandpb.Command_SignalExternalWorkflowExecutionCommandAttributes{SignalExternalWorkflowExecutionCommandAttributes: &commandpb.SignalExternalWorkflowExecutionCommandAttributes{
			Execution: &commonpb.WorkflowExecution{WorkflowId: "another-workflow"},
		}},
	}
	const want = "BadSignalWorkflowExecutionAttributes: SignalName is not set on SignalExternalWorkflowExecutionCommand. WorkflowId=another-workflow Namespace= RunId="
	failedEvents := func() int {
		n := 0
		for _, ev := range collectHistory(t, e.client, run.GetID(), run.GetRunID()) {
			a := ev.GetWorkflowTaskFailedEventAttributes()
			if a == nil {
				continue
			}
			n++
			f := a.GetFailure()
			if a.GetCause() != enumspb.WORKFLOW_TASK_FAILED_CAUSE_BAD_SIGNAL_WORKFLOW_EXECUTION_ATTRIBUTES || f.GetMessage() != want ||
				f.GetServerFailureInfo() == nil || f.GetServerFailureInfo().GetNonRetryable() || f.GetSource() != "" || a.GetIdentity() != identity {
				t.Fatalf("workflow task failed event = %v, want the server's failure", a)
			}
		}
		return n
	}

	requireInvalidArgumentMessage(t, "attempt 1", complete(poll(1), badSignal), want)
	if n := failedEvents(); n != 1 {
		t.Fatalf("workflow task failed events after attempt 1 = %d, want 1", n)
	}
	second := poll(2)
	polledAt := time.Now()
	requireInvalidArgumentMessage(t, "attempt 2", complete(second, badSignal), want)
	third := poll(3)
	if waited := time.Since(polledAt); waited < 900*time.Millisecond {
		t.Fatalf("attempt 3 went out %v after attempt 2 started, want its timeout (1s)", waited)
	}
	if n := failedEvents(); n != 1 {
		t.Fatalf("workflow task failed events after attempt 2 = %d, want 1 (a later attempt records nothing)", n)
	}
	if err := complete(third, &commandpb.Command{
		CommandType: enumspb.COMMAND_TYPE_COMPLETE_WORKFLOW_EXECUTION,
		Attributes:  &commandpb.Command_CompleteWorkflowExecutionCommandAttributes{CompleteWorkflowExecutionCommandAttributes: &commandpb.CompleteWorkflowExecutionCommandAttributes{}},
	}); err != nil {
		t.Fatalf("complete attempt 3: %v", err)
	}
	if err := getWorkflowResult(t, run, nil); err != nil {
		t.Fatalf("workflow result: %v", err)
	}
}
