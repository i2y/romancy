package temporalcompat_test

import (
	"testing"

	commandpb "go.temporal.io/api/command/v1"
	enumspb "go.temporal.io/api/enums/v1"
	historypb "go.temporal.io/api/history/v1"
	"go.temporal.io/api/workflowservice/v1"
	"go.temporal.io/sdk/client"
	"go.temporal.io/sdk/worker"

	"github.com/i2y/romancy/temporalcompat"
)

// completeReturning completes a workflow task asking for the next one in the
// response, as the SDK does.
func (h *handWorker) completeReturning(wt *workflowservice.PollWorkflowTaskQueueResponse, commands ...*commandpb.Command) *workflowservice.RespondWorkflowTaskCompletedResponse {
	h.t.Helper()
	resp, err := h.ws.RespondWorkflowTaskCompleted(h.ctx, &workflowservice.RespondWorkflowTaskCompletedRequest{
		Namespace: temporalcompat.Namespace, TaskToken: wt.GetTaskToken(), Identity: handIdentity, Commands: commands,
		ReturnNewWorkflowTask: true,
	})
	if err != nil {
		h.t.Fatalf("complete: %v", err)
	}
	return resp
}

// TestCompletionReturnsTheNextTask: as on a Temporal server, a completion
// that asks for the next workflow task gets it in the response when the
// completion schedules one (a signal came while the task ran), started for
// the worker in the same write, with the events since the task it
// completed; one that schedules none gets no task.
func TestCompletionReturnsTheNextTask(t *testing.T) {
	t.Parallel()
	e := newEnv(t, func(worker.Registry) {})
	h := newHandWorker(t, e)
	const wfID = "inline-next-task"
	run := startWorkflow(t, e, client.StartWorkflowOptions{ID: wfID, TaskQueue: idleTaskQueue}, "inline-workflow")
	wt := h.poll(1)
	if err := h.signal(wfID, "s"); err != nil {
		t.Fatalf("signal: %v", err)
	}
	next := h.completeReturning(wt).GetWorkflowTask()
	if next == nil {
		t.Fatal("no task in the response to a completion that scheduled one")
	}
	requireHistory(t, "the returned task's history", next.GetHistory().GetEvents(), evWTDone, evSignaled, evWTSched, evWTStarted)
	if next.GetPreviousStartedEventId() != 3 || next.GetStartedEventId() != 7 || next.GetAttempt() != 1 {
		t.Fatalf("previous started %d, started %d, attempt %d: want 3, 7, 1",
			next.GetPreviousStartedEventId(), next.GetStartedEventId(), next.GetAttempt())
	}
	events := collectHistory(t, e.client, wfID, run.GetRunID())
	requireHistory(t, "after the completion", events, evStarted, evWTSched, evWTStarted, evWTDone, evSignaled, evWTSched, evWTStarted)
	a := events[6].GetWorkflowTaskStartedEventAttributes()
	if a.GetRequestId() != "request-from-RespondWorkflowTaskCompleted" || a.GetIdentity() != handIdentity {
		t.Fatalf("started event: request ID %q, identity %q", a.GetRequestId(), a.GetIdentity())
	}
	last := h.completeReturning(next)
	if last.GetWorkflowTask() != nil {
		t.Fatalf("a task in the response to a completion that scheduled none: %v", last.GetWorkflowTask())
	}
	requireHistory(t, "after the second completion", collectHistory(t, e.client, wfID, run.GetRunID()),
		evStarted, evWTSched, evWTStarted, evWTDone, evSignaled, evWTSched, evWTStarted, evWTDone)
	if err := h.signal(wfID, "s2"); err != nil {
		t.Fatalf("signal: %v", err)
	}
	if err := h.complete(h.poll(1), completeCommand(nil)); err != nil {
		t.Fatalf("complete the workflow: %v", err)
	}
	var started []*historypb.HistoryEvent
	for _, e := range collectHistory(t, e.client, wfID, run.GetRunID()) {
		if e.GetEventType() == evWTStarted {
			started = append(started, e)
		}
	}
	if len(started) != 3 || started[2].GetWorkflowTaskStartedEventAttributes().GetRequestId() == "request-from-RespondWorkflowTaskCompleted" {
		t.Fatalf("started events %v: the polled task has its poll's request ID", started)
	}
}

// TestCancelingAnUnstartedActivitySchedulesATask: as on a Temporal server
// (activityNotStartedCancelled), a cancel request that cancels an activity
// no worker started schedules the next task at once, which the completion
// returns when asked.
func TestCancelingAnUnstartedActivitySchedulesATask(t *testing.T) {
	t.Parallel()
	e := newEnv(t, func(worker.Registry) {})
	h := newHandWorker(t, e)
	const wfID = "cancel-unstarted-activity"
	run := startWorkflow(t, e, client.StartWorkflowOptions{ID: wfID, TaskQueue: idleTaskQueue}, "inline-workflow")
	if err := h.complete(h.poll(1), scheduleActivityCommand("a", nil)); err != nil {
		t.Fatalf("schedule the activity: %v", err)
	}
	if err := h.signal(wfID, "s"); err != nil {
		t.Fatalf("signal: %v", err)
	}
	cancel := &commandpb.Command{
		CommandType: enumspb.COMMAND_TYPE_REQUEST_CANCEL_ACTIVITY_TASK,
		Attributes: &commandpb.Command_RequestCancelActivityTaskCommandAttributes{
			RequestCancelActivityTaskCommandAttributes: &commandpb.RequestCancelActivityTaskCommandAttributes{ScheduledEventId: 5},
		},
	}
	next := h.completeReturning(h.poll(1), cancel).GetWorkflowTask()
	if next == nil {
		t.Fatal("no task in the response to a completion that canceled an activity no worker started")
	}
	requireHistory(t, "after the cancel", collectHistory(t, e.client, wfID, run.GetRunID()),
		evStarted, evWTSched, evWTStarted, evWTDone, evATSched, evSignaled, evWTSched, evWTStarted, evWTDone,
		enumspb.EVENT_TYPE_ACTIVITY_TASK_CANCEL_REQUESTED, enumspb.EVENT_TYPE_ACTIVITY_TASK_CANCELED, evWTSched, evWTStarted)
}
