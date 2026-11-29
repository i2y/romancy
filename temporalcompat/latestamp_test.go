package temporalcompat_test

import (
	"testing"
	"time"

	commandpb "go.temporal.io/api/command/v1"
	commonpb "go.temporal.io/api/common/v1"
	enumspb "go.temporal.io/api/enums/v1"
	failurepb "go.temporal.io/api/failure/v1"
	historypb "go.temporal.io/api/history/v1"
	protocolpb "go.temporal.io/api/protocol/v1"
	taskqueuepb "go.temporal.io/api/taskqueue/v1"
	"go.temporal.io/api/workflowservice/v1"
	"go.temporal.io/sdk/client"
	"go.temporal.io/sdk/worker"

	"github.com/i2y/romancy/temporalcompat"
)

const (
	pollIdentity     = "poller"
	completeIdentity = "completer"
)

// pollAs polls the hand worker's queue as identity, with build ID buildID.
func (h *handWorker) pollAs(identity, buildID string, attempt int32) *workflowservice.PollWorkflowTaskQueueResponse {
	h.t.Helper()
	wt, err := h.ws.PollWorkflowTaskQueue(h.ctx, &workflowservice.PollWorkflowTaskQueueRequest{
		Namespace: temporalcompat.Namespace, TaskQueue: &taskqueuepb.TaskQueue{Name: idleTaskQueue}, Identity: identity,
		WorkerVersionCapabilities: &commonpb.WorkerVersionCapabilities{BuildId: buildID}, //nolint:staticcheck // as the SDK sends it
	})
	if err != nil {
		h.t.Fatalf("poll attempt %d: %v", attempt, err)
	}
	if wt.GetAttempt() != attempt {
		h.t.Fatalf("polled attempt %d, want %d", wt.GetAttempt(), attempt)
	}
	return wt
}

// completeAs completes a workflow task as completeIdentity, with build ID
// b-complete.
func (h *handWorker) completeAs(wt *workflowservice.PollWorkflowTaskQueueResponse, msgs []*protocolpb.Message, commands ...*commandpb.Command) {
	h.t.Helper()
	if _, err := h.ws.RespondWorkflowTaskCompleted(h.ctx, &workflowservice.RespondWorkflowTaskCompletedRequest{
		Namespace: temporalcompat.Namespace, TaskToken: wt.GetTaskToken(), Identity: completeIdentity,
		WorkerVersionStamp: &commonpb.WorkerVersionStamp{BuildId: "b-complete"}, //nolint:staticcheck // as the SDK sends it
		Messages:           msgs, Commands: commands,
	}); err != nil {
		h.t.Fatalf("complete: %v", err)
	}
}

// requireStartedBy checks the identity and build ID a started event names.
func requireStartedBy(t *testing.T, e *historypb.HistoryEvent, identity, buildID string) {
	t.Helper()
	a := e.GetWorkflowTaskStartedEventAttributes()
	if a.GetIdentity() != identity || a.GetWorkerVersion().GetBuildId() != buildID { //nolint:staticcheck // as the server writes it
		t.Fatalf("event %d %s: identity %q, build ID %q; want %q, %q", e.GetEventId(), e.GetEventType(),
			a.GetIdentity(), a.GetWorkerVersion().GetBuildId(), identity, buildID) //nolint:staticcheck // as the server writes it
	}
}

// TestLaterAttemptStartedByItsCompletion: as on a Temporal server
// (AddWorkflowTaskCompletedEvent), a later attempt's scheduled and started
// events are written when the attempt completes, the started event with
// the completion's identity and worker version stamp, not the poll's.
func TestLaterAttemptStartedByItsCompletion(t *testing.T) {
	t.Parallel()
	e := newEnv(t, func(worker.Registry) {})
	h := newHandWorker(t, e)
	const wfID = "late-stamp-attempt"
	run := startWorkflow(t, e, client.StartWorkflowOptions{ID: wfID, TaskQueue: idleTaskQueue}, "stamp-workflow")
	terminateAtEnd(t, e, wfID, run.GetRunID())
	h.fail(h.pollAs(pollIdentity, "b-poll", 1))
	h.completeAs(h.pollAs(pollIdentity, "b-poll", 2), nil)
	events := collectHistory(t, e.client, wfID, run.GetRunID())
	requireHistory(t, "after the attempts", events, evStarted, evWTSched, evWTStarted, evWTFailed, evWTSched, evWTStarted, evWTDone)
	requireStartedBy(t, events[2], pollIdentity, "b-poll")
	requireStartedBy(t, events[5], completeIdentity, "b-complete")
}

// speculativeTaken starts a run, completes its first task and sends it an
// update, whose speculative task pollIdentity takes.
func speculativeTaken(t *testing.T, wfID string, opts client.StartWorkflowOptions) (*env, *handWorker, string, *workflowservice.PollWorkflowTaskQueueResponse, <-chan updateResult) {
	t.Helper()
	e := newEnv(t, func(worker.Registry) {})
	h := newHandWorker(t, e)
	opts.ID, opts.TaskQueue = wfID, idleTaskQueue
	run := startWorkflow(t, e, opts, "stamp-workflow")
	terminateAtEnd(t, e, wfID, run.GetRunID())
	if err := h.complete(h.poll(1)); err != nil {
		t.Fatalf("complete the first task: %v", err)
	}
	upd := h.sendUpdate(wfID, "u1", nil)
	return e, h, run.GetRunID(), h.pollAs(pollIdentity, "b-poll", 1), upd
}

// acceptAndComplete accepts and completes the update that wt delivers.
func acceptAndComplete(t *testing.T, wt *workflowservice.PollWorkflowTaskQueueResponse) ([]*protocolpb.Message, []*commandpb.Command) {
	t.Helper()
	req := updateRequest(t, wt, "u1")
	return []*protocolpb.Message{acceptMessage(t, "a", req), completeMessage(t, "c", req)},
		[]*commandpb.Command{protocolMessageCommand("a"), protocolMessageCommand("c")}
}

// TestSpeculativeTaskStartedByWhatEndsIt: a speculative task's scheduled
// and started events are written when it ends: its started event names the
// completion, the failure, nobody for a timeout and the history service for
// a terminate (FailWorkflowTask), and nobody either when an event that
// comes while a worker has it converts it to a normal task
// (convertSpeculativeWorkflowTaskToNormal).
func TestSpeculativeTaskStartedByWhatEndsIt(t *testing.T) {
	t.Parallel()
	t.Run("completion", func(t *testing.T) {
		t.Parallel()
		const wfID = "late-stamp-speculative-completion"
		e, h, runID, wt, upd := speculativeTaken(t, wfID, client.StartWorkflowOptions{})
		msgs, cmds := acceptAndComplete(t, wt)
		h.completeAs(wt, msgs, cmds...)
		<-upd
		events := collectHistory(t, e.client, wfID, runID)
		requireHistory(t, "after the completion", events, evStarted, evWTSched, evWTStarted, evWTDone,
			evWTSched, evWTStarted, evWTDone, enumspb.EVENT_TYPE_WORKFLOW_EXECUTION_UPDATE_ACCEPTED, enumspb.EVENT_TYPE_WORKFLOW_EXECUTION_UPDATE_COMPLETED)
		requireStartedBy(t, events[5], completeIdentity, "b-complete")
	})
	t.Run("failure", func(t *testing.T) {
		t.Parallel()
		const wfID = "late-stamp-speculative-failure"
		e, h, runID, wt, _ := speculativeTaken(t, wfID, client.StartWorkflowOptions{})
		if _, err := h.ws.RespondWorkflowTaskFailed(h.ctx, &workflowservice.RespondWorkflowTaskFailedRequest{
			Namespace: temporalcompat.Namespace, TaskToken: wt.GetTaskToken(), Identity: "failer",
			WorkerVersion: &commonpb.WorkerVersionStamp{BuildId: "b-fail"}, //nolint:staticcheck // as the SDK sends it
			Cause:         enumspb.WORKFLOW_TASK_FAILED_CAUSE_WORKFLOW_WORKER_UNHANDLED_FAILURE, Failure: &failurepb.Failure{Message: "panic"},
		}); err != nil {
			t.Fatalf("fail the task: %v", err)
		}
		events := collectHistory(t, e.client, wfID, runID)
		requireHistory(t, "after the failure", events, evStarted, evWTSched, evWTStarted, evWTDone, evWTSched, evWTStarted, evWTFailed)
		requireStartedBy(t, events[5], "failer", "b-fail")
	})
	t.Run("timeout", func(t *testing.T) {
		t.Parallel()
		const wfID = "late-stamp-speculative-timeout"
		e, _, runID, _, _ := speculativeTaken(t, wfID, client.StartWorkflowOptions{WorkflowTaskTimeout: time.Second})
		var events []*historypb.HistoryEvent
		waitForCondition(t, "the task times out", 10*time.Second, func() (bool, error) {
			events = collectHistory(t, e.client, wfID, runID)
			return len(events) >= 7, nil
		})
		requireHistory(t, "after the timeout", events[:7], evStarted, evWTSched, evWTStarted, evWTDone, evWTSched, evWTStarted, evWTTimeout)
		requireStartedBy(t, events[5], "", "")
	})
	t.Run("terminate", func(t *testing.T) {
		t.Parallel()
		const wfID = "late-stamp-speculative-terminate"
		e, h, runID, _, _ := speculativeTaken(t, wfID, client.StartWorkflowOptions{})
		if err := h.terminate(wfID, ""); err != nil {
			t.Fatalf("terminate: %v", err)
		}
		events := collectHistory(t, e.client, wfID, runID)
		requireHistory(t, "after the terminate", events, evStarted, evWTSched, evWTStarted, evWTDone, evWTSched, evWTStarted, evWTFailed, evTerminated)
		requireForceClosed(t, events[6], 5, 6)
		requireStartedBy(t, events[5], "history-service", "")
	})
	t.Run("converted", func(t *testing.T) {
		t.Parallel()
		const wfID = "late-stamp-speculative-converted"
		e, h, runID, wt, upd := speculativeTaken(t, wfID, client.StartWorkflowOptions{})
		if err := h.signal(wfID, "s"); err != nil {
			t.Fatalf("signal while the worker has the task: %v", err)
		}
		var events []*historypb.HistoryEvent
		waitForCondition(t, "the task's events are written", 5*time.Second, func() (bool, error) {
			events = collectHistory(t, e.client, wfID, runID)
			return len(events) == 6, nil
		})
		requireStartedBy(t, events[5], "", "")
		msgs, cmds := acceptAndComplete(t, wt)
		h.completeAs(wt, msgs, cmds...)
		<-upd
		events = collectHistory(t, e.client, wfID, runID)
		requireHistory(t, "after the completion", events, evStarted, evWTSched, evWTStarted, evWTDone,
			evWTSched, evWTStarted, evWTDone, enumspb.EVENT_TYPE_WORKFLOW_EXECUTION_UPDATE_ACCEPTED, enumspb.EVENT_TYPE_WORKFLOW_EXECUTION_UPDATE_COMPLETED,
			evSignaled, evWTSched)
		requireStartedBy(t, events[5], "", "")
	})
}
