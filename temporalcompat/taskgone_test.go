package temporalcompat_test

import (
	"testing"
	"time"

	commonpb "go.temporal.io/api/common/v1"
	enumspb "go.temporal.io/api/enums/v1"
	failurepb "go.temporal.io/api/failure/v1"
	taskqueuepb "go.temporal.io/api/taskqueue/v1"
	"go.temporal.io/api/workflowservice/v1"
	"go.temporal.io/sdk/client"
	"go.temporal.io/sdk/worker"
	"google.golang.org/protobuf/types/known/durationpb"

	"github.com/i2y/romancy/temporalcompat"
)

func (h *handWorker) pollActivity(attempt int32) *workflowservice.PollActivityTaskQueueResponse {
	h.t.Helper()
	at, err := h.ws.PollActivityTaskQueue(h.ctx, &workflowservice.PollActivityTaskQueueRequest{
		Namespace: temporalcompat.Namespace, TaskQueue: &taskqueuepb.TaskQueue{Name: idleTaskQueue}, Identity: handIdentity,
	})
	if err != nil {
		h.t.Fatalf("poll activity attempt %d: %v", attempt, err)
	}
	if at.GetAttempt() != attempt {
		h.t.Fatalf("polled activity attempt %d, want %d", at.GetAttempt(), attempt)
	}
	return at
}

// TestGoneTaskAnswers: a response whose task is gone gets a Temporal
// server's answer: "Workflow task not found." for a workflow task (for the
// failure of one whose workflow closed, ErrWorkflowCompleted), and for an
// activity task ErrActivityTaskNotFound (ErrWorkflowCompleted once its
// workflow closed). A token that is none of the server's does not
// deserialize.
func TestGoneTaskAnswers(t *testing.T) {
	t.Parallel()
	e := newEnv(t, func(worker.Registry) {})
	h := newHandWorker(t, e)
	run := startWorkflow(t, e, client.StartWorkflowOptions{
		ID: "gone-task-answers", TaskQueue: idleTaskQueue, WorkflowTaskTimeout: time.Second,
	}, "gone-task-workflow")
	first := h.poll(1)
	second := h.poll(2) // after the first timed out
	failTask := func(token []byte) error {
		_, err := h.ws.RespondWorkflowTaskFailed(h.ctx, &workflowservice.RespondWorkflowTaskFailedRequest{
			Namespace: temporalcompat.Namespace, TaskToken: token, Identity: handIdentity,
			Cause:   enumspb.WORKFLOW_TASK_FAILED_CAUSE_WORKFLOW_WORKER_UNHANDLED_FAILURE,
			Failure: &failurepb.Failure{Message: "late"},
		})
		return err
	}
	requireNotFoundMessage(t, "completion of a timed-out workflow task", h.complete(first, completeCommand(nil)), "Workflow task not found.")
	requireNotFoundMessage(t, "failure of a timed-out workflow task", failTask(first.GetTaskToken()), "Workflow task not found.")

	sched := scheduleActivityCommand("a1", nil)
	attrs := sched.GetScheduleActivityTaskCommandAttributes()
	attrs.StartToCloseTimeout = durationpb.New(time.Second)
	attrs.RetryPolicy = &commonpb.RetryPolicy{InitialInterval: durationpb.New(time.Millisecond), MaximumAttempts: 2}
	if err := h.complete(second, sched); err != nil {
		t.Fatalf("schedule the activity: %v", err)
	}
	timedOut := h.pollActivity(1).GetTaskToken()
	h.pollActivity(2) // after the first attempt timed out
	completeAttempt := func(token []byte) error {
		_, err := h.ws.RespondActivityTaskCompleted(h.ctx, &workflowservice.RespondActivityTaskCompletedRequest{
			Namespace: temporalcompat.Namespace, TaskToken: token, Identity: handIdentity,
		})
		return err
	}
	failAttempt := func(token []byte) error {
		_, err := h.ws.RespondActivityTaskFailed(h.ctx, &workflowservice.RespondActivityTaskFailedRequest{
			Namespace: temporalcompat.Namespace, TaskToken: token, Identity: handIdentity, Failure: &failurepb.Failure{Message: "late"},
		})
		return err
	}
	cancelAttempt := func(token []byte) error {
		_, err := h.ws.RespondActivityTaskCanceled(h.ctx, &workflowservice.RespondActivityTaskCanceledRequest{
			Namespace: temporalcompat.Namespace, TaskToken: token, Identity: handIdentity,
		})
		return err
	}
	heartbeat := func(token []byte) error {
		_, err := h.ws.RecordActivityTaskHeartbeat(h.ctx, &workflowservice.RecordActivityTaskHeartbeatRequest{
			Namespace: temporalcompat.Namespace, TaskToken: token, Identity: handIdentity,
		})
		return err
	}
	attemptResponses := []struct {
		name string
		call func([]byte) error
	}{{"completion", completeAttempt}, {"failure", failAttempt}, {"cancellation", cancelAttempt}, {"heartbeat", heartbeat}}
	for _, r := range attemptResponses {
		requireNotFoundMessage(t, r.name+" of a timed-out attempt", r.call(timedOut), activityTaskNotFound)
	}

	if err := e.client.TerminateWorkflow(h.ctx, run.GetID(), run.GetRunID(), "done"); err != nil {
		t.Fatalf("terminate: %v", err)
	}
	requireNotFoundMessage(t, "completion of a workflow task of a closed workflow", h.complete(first, completeCommand(nil)), "Workflow task not found.")
	requireNotFoundMessage(t, "failure of a workflow task of a closed workflow", failTask(first.GetTaskToken()), "workflow execution already completed")
	for _, r := range attemptResponses {
		requireNotFoundMessage(t, r.name+" of an attempt of a closed workflow", r.call(timedOut), "workflow execution already completed")
	}

	garbage := []byte("not-a-task-token")
	_, err := h.ws.RespondWorkflowTaskCompleted(h.ctx, &workflowservice.RespondWorkflowTaskCompletedRequest{
		Namespace: temporalcompat.Namespace, TaskToken: garbage, Identity: handIdentity,
	})
	requireInvalidArgumentMessage(t, "workflow task completion with a foreign token", err, "Error deserializing task token.")
	requireInvalidArgumentMessage(t, "activity completion with a foreign token", completeAttempt(garbage), "Error deserializing task token.")
	_, err = h.ws.RespondQueryTaskCompleted(h.ctx, &workflowservice.RespondQueryTaskCompletedRequest{
		Namespace: temporalcompat.Namespace, TaskToken: garbage, CompletedType: enumspb.QUERY_RESULT_TYPE_ANSWERED,
	})
	requireInvalidArgumentMessage(t, "query answer with a foreign token", err, "Error deserializing task token.")
}
