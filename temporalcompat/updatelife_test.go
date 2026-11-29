package temporalcompat_test

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	commandpb "go.temporal.io/api/command/v1"
	commonpb "go.temporal.io/api/common/v1"
	enumspb "go.temporal.io/api/enums/v1"
	failurepb "go.temporal.io/api/failure/v1"
	protocolpb "go.temporal.io/api/protocol/v1"
	"go.temporal.io/api/serviceerror"
	updatepb "go.temporal.io/api/update/v1"
	"go.temporal.io/api/workflowservice/v1"
	"go.temporal.io/sdk/client"
	"go.temporal.io/sdk/worker"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/anypb"

	"github.com/i2y/romancy/temporalcompat"
)

type updateResult struct {
	resp *workflowservice.UpdateWorkflowExecutionResponse
	err  error
}

// sendUpdate sends the update id by hand, with the wait policy wait (nil
// for none), and returns once the server admitted it; the channel gets
// what the call returns.
func (h *handWorker) sendUpdate(wfID, id string, wait *updatepb.WaitPolicy) <-chan updateResult {
	h.t.Helper()
	ch := make(chan updateResult, 1)
	go func() {
		ctx, cancel := context.WithTimeout(h.ctx, 10*time.Second)
		defer cancel()
		resp, err := h.ws.UpdateWorkflowExecution(ctx, &workflowservice.UpdateWorkflowExecutionRequest{
			Namespace: temporalcompat.Namespace, WorkflowExecution: &commonpb.WorkflowExecution{WorkflowId: wfID},
			Request:    &updatepb.Request{Meta: &updatepb.Meta{UpdateId: id, Identity: handIdentity}, Input: &updatepb.Input{Name: "u"}},
			WaitPolicy: wait,
		})
		ch <- updateResult{resp, asServiceError(err)}
	}()
	waitForCondition(h.t, "update "+id+" admitted", 5*time.Second, func() (bool, error) {
		resp, err := h.ws.PollWorkflowExecutionUpdate(h.ctx, &workflowservice.PollWorkflowExecutionUpdateRequest{
			Namespace:  temporalcompat.Namespace,
			UpdateRef:  &updatepb.UpdateRef{WorkflowExecution: &commonpb.WorkflowExecution{WorkflowId: wfID}, UpdateId: id},
			WaitPolicy: &updatepb.WaitPolicy{}, // the stage it has now
		})
		return err == nil && resp.GetStage() >= enumspb.UPDATE_WORKFLOW_EXECUTION_LIFECYCLE_STAGE_ADMITTED, err
	})
	return ch
}

// respond completes a workflow task with req.
func (h *handWorker) respond(wt *workflowservice.PollWorkflowTaskQueueResponse, req *workflowservice.RespondWorkflowTaskCompletedRequest) (*workflowservice.RespondWorkflowTaskCompletedResponse, error) {
	req.Namespace, req.TaskToken, req.Identity = temporalcompat.Namespace, wt.GetTaskToken(), handIdentity
	resp, err := h.ws.RespondWorkflowTaskCompleted(h.ctx, req)
	return resp, asServiceError(err)
}

// updateRequest is the one update request a workflow task delivers.
func updateRequest(t *testing.T, wt *workflowservice.PollWorkflowTaskQueueResponse, id string) *protocolpb.Message {
	t.Helper()
	if len(wt.GetMessages()) != 1 || wt.GetMessages()[0].GetProtocolInstanceId() != id {
		t.Fatalf("the task delivers %v, want the request of update %s", wt.GetMessages(), id)
	}
	return wt.GetMessages()[0]
}

func updateMessage(t *testing.T, msgID, updateID string, body proto.Message) *protocolpb.Message {
	t.Helper()
	a, err := anypb.New(body)
	if err != nil {
		t.Fatal(err)
	}
	return &protocolpb.Message{Id: msgID, ProtocolInstanceId: updateID, Body: a}
}

func requestOf(t *testing.T, m *protocolpb.Message) *updatepb.Request {
	t.Helper()
	req := &updatepb.Request{}
	if err := m.GetBody().UnmarshalTo(req); err != nil {
		t.Fatal(err)
	}
	return req
}

// acceptMessage accepts the update that the request message req delivered.
func acceptMessage(t *testing.T, msgID string, req *protocolpb.Message) *protocolpb.Message {
	return updateMessage(t, msgID, req.GetProtocolInstanceId(), &updatepb.Acceptance{
		AcceptedRequestMessageId: req.GetId(), AcceptedRequestSequencingEventId: req.GetEventId(), AcceptedRequest: requestOf(t, req),
	})
}

func completeMessage(t *testing.T, msgID string, req *protocolpb.Message) *protocolpb.Message {
	return updateMessage(t, msgID, req.GetProtocolInstanceId(), &updatepb.Response{
		Meta: requestOf(t, req).GetMeta(), Outcome: &updatepb.Outcome{Value: &updatepb.Outcome_Success{Success: mustPayloads(t, "done")}},
	})
}

func rejectMessage(t *testing.T, msgID string, req *protocolpb.Message) *protocolpb.Message {
	return updateMessage(t, msgID, req.GetProtocolInstanceId(), &updatepb.Rejection{
		RejectedRequestMessageId: req.GetId(), RejectedRequestSequencingEventId: req.GetEventId(), RejectedRequest: requestOf(t, req),
		Failure: &failurepb.Failure{Message: "rejected"},
	})
}

func protocolMessageCommand(msgID string) *commandpb.Command {
	return &commandpb.Command{
		CommandType: enumspb.COMMAND_TYPE_PROTOCOL_MESSAGE,
		Attributes: &commandpb.Command_ProtocolMessageCommandAttributes{ProtocolMessageCommandAttributes: &commandpb.ProtocolMessageCommandAttributes{
			MessageId: msgID,
		}},
	}
}

// unknownAcceptance accepts an update the server does not have, without
// its request: the server cannot bring it back.
func unknownAcceptance(t *testing.T) *workflowservice.RespondWorkflowTaskCompletedRequest {
	return &workflowservice.RespondWorkflowTaskCompletedRequest{
		Commands: []*commandpb.Command{protocolMessageCommand("bad")},
		Messages: []*protocolpb.Message{updateMessage(t, "bad", "no-such-update", &updatepb.Acceptance{
			AcceptedRequestMessageId: "x", AcceptedRequestSequencingEventId: 4,
		})},
	}
}

const taskFailedUpdateMessage = "Unable to perform workflow execution update due to unexpected workflow task failure."

func requireTaskFailedUpdate(t *testing.T, what string, r updateResult) {
	t.Helper()
	var notReady *serviceerror.WorkflowNotReady
	if !errors.As(r.err, &notReady) || notReady.Message != taskFailedUpdateMessage {
		t.Fatalf("%s: %v, %v; want WorkflowNotReady %q", what, r.resp, r.err, taskFailedUpdateMessage)
	}
}

func requireUpdateDone(t *testing.T, what string, r updateResult) {
	t.Helper()
	if r.err != nil || r.resp.GetStage() != enumspb.UPDATE_WORKFLOW_EXECUTION_LIFECYCLE_STAGE_COMPLETED || r.resp.GetOutcome().GetSuccess() == nil {
		t.Fatalf("%s: %v, %v; want a completed update", what, r.resp, r.err)
	}
}

// startUpdateWorkflow starts a workflow on the hand worker's queue and
// completes its first task.
func startUpdateWorkflow(t *testing.T, e *env, h *handWorker, wfID string) client.WorkflowRun {
	t.Helper()
	run := startWorkflow(t, e, client.StartWorkflowOptions{ID: wfID, TaskQueue: idleTaskQueue}, "update-workflow")
	if err := h.complete(h.poll(1)); err != nil {
		t.Fatalf("first task: %v", err)
	}
	return run
}

// TestUpdateAbortedWhenTheServerFailsTheTask: as on a Temporal server
// (AbortReasonWorkflowTaskFailed), an update the worker got in a workflow
// task that the server then fails is aborted with WorkflowNotReady, and
// its ID can be sent again. A task that the worker fails
// (RespondWorkflowTaskFailed) aborts nothing: the next attempt delivers the
// update again.
func TestUpdateAbortedWhenTheServerFailsTheTask(t *testing.T) {
	t.Parallel()
	e := newEnv(t, func(worker.Registry) {})
	h := newHandWorker(t, e)
	const wfID = "update-task-failed"
	run := startUpdateWorkflow(t, e, h, wfID)
	first := h.sendUpdate(wfID, "u1", nil)
	wt := h.poll(1)
	updateRequest(t, wt, "u1")
	_, err := h.respond(wt, unknownAcceptance(t))
	var invalid *serviceerror.InvalidArgument
	if !errors.As(err, &invalid) || !strings.Contains(err.Error(), "update no-such-update wasn't found on the server") {
		t.Fatalf("completion with an unknown update: %v", err)
	}
	requireTaskFailedUpdate(t, "the update the failed task delivered", receiveWithTimeout(t, first, "first update"))
	requireHistory(t, "after the failed task", collectHistory(t, e.client, wfID, run.GetRunID()),
		evStarted, evWTSched, evWTStarted, evWTDone, evWTSched, evWTStarted, evWTFailed)
	if cause := lastTaskFailedCause(t, e, wfID, run.GetRunID()); cause != enumspb.WORKFLOW_TASK_FAILED_CAUSE_BAD_UPDATE_WORKFLOW_EXECUTION_MESSAGE {
		t.Fatalf("the task failed with %v", cause)
	}

	second := h.sendUpdate(wfID, "u1", nil)
	wt = h.poll(2)
	updateRequest(t, wt, "u1")
	h.fail(wt)
	wt = h.poll(3)
	req := updateRequest(t, wt, "u1")
	if _, err := h.respond(wt, &workflowservice.RespondWorkflowTaskCompletedRequest{
		Messages: []*protocolpb.Message{acceptMessage(t, "a", req), completeMessage(t, "c", req)},
	}); err != nil {
		t.Fatalf("accept and complete: %v", err)
	}
	requireUpdateDone(t, "the update sent again", receiveWithTimeout(t, second, "second update"))
}

// TestUpdateAbortedWhenALaterAttemptIsRefused: a Temporal server aborts the
// update a later attempt delivered before it drops the attempt whose
// completion it refuses, which records nothing.
func TestUpdateAbortedWhenALaterAttemptIsRefused(t *testing.T) {
	t.Parallel()
	e := newEnv(t, func(worker.Registry) {})
	h := newHandWorker(t, e)
	const wfID = "update-later-attempt-refused"
	run := startWorkflow(t, e, client.StartWorkflowOptions{ID: wfID, TaskQueue: idleTaskQueue}, "update-workflow")
	h.fail(h.poll(1))
	res := h.sendUpdate(wfID, "u1", nil)
	wt := h.poll(2)
	updateRequest(t, wt, "u1")
	if _, err := h.respond(wt, unknownAcceptance(t)); err == nil || !strings.Contains(err.Error(), "wasn't found") {
		t.Fatalf("completion with an unknown update: %v", err)
	}
	requireTaskFailedUpdate(t, "the update the refused attempt delivered", receiveWithTimeout(t, res, "update"))
	requireHistory(t, "after the refused attempt", collectHistory(t, e.client, wfID, run.GetRunID()),
		evStarted, evWTSched, evWTStarted, evWTFailed)
}

// TestUpdateAdmittedWhileTheTaskClosesTheRun: as on a Temporal server, whose
// hasBufferedEventsOrMessages counts buffered events only, an update
// admitted while a worker has the task does not keep the task from closing
// the run. The close aborts it (RespondWorkflowTaskCompleted after the
// write): with AbortedByWorkflowClosingErr when the workflow completes, and
// with ErrWorkflowClosing, which the SDK retries on the new run, when it
// continues as new; the new run does not get it.
func TestUpdateAdmittedWhileTheTaskClosesTheRun(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name  string
		close *commandpb.Command
		last  enumspb.EventType
	}{
		{"complete", completeCommand(nil), evClosed},
		{"continue-as-new", continueAsNewCommand(&commandpb.ContinueAsNewWorkflowExecutionCommandAttributes{}), enumspb.EVENT_TYPE_WORKFLOW_EXECUTION_CONTINUED_AS_NEW},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			e := newEnv(t, func(worker.Registry) {})
			h := newHandWorker(t, e)
			wfID := "update-while-closing-" + tc.name
			run := startWorkflow(t, e, client.StartWorkflowOptions{ID: wfID, TaskQueue: idleTaskQueue}, "update-workflow")
			wt := h.poll(1)
			res := h.sendUpdate(wfID, "u1", nil)
			if err := h.complete(wt, tc.close); err != nil {
				t.Fatalf("close: %v", err)
			}
			r := receiveWithTimeout(t, res, "update")
			requireHistory(t, "the closed run", collectHistory(t, e.client, wfID, run.GetRunID()),
				evStarted, evWTSched, evWTStarted, evWTDone, tc.last)
			if tc.last == evClosed {
				requireNotFoundMessage(t, "the update", r.err, "workflow update was aborted by closing workflow")
				return
			}
			requireClosing(t, "the update", r.err)
			next := h.poll(1)
			if next.GetWorkflowExecution().GetRunId() == run.GetRunID() || len(next.GetMessages()) != 0 {
				t.Fatalf("the new run's task: run %s, messages %v", next.GetWorkflowExecution().GetRunId(), next.GetMessages())
			}
		})
	}
}

// TestUpdateRejectedInASpeculativeTaskAfterEvents: as on a Temporal server
// (skipWorkflowTaskCompletedEvent), a speculative workflow task whose
// worker only rejects its update is dropped when no event came after the
// last completed task, or, for a worker with the
// DiscardSpeculativeWorkflowTaskWithEvents capability (the SDK has it), up
// to 10 of them. Otherwise the task's events stay, and the response does
// not reset the worker's history.
func TestUpdateRejectedInASpeculativeTaskAfterEvents(t *testing.T) {
	t.Parallel()
	e := newEnv(t, func(worker.Registry) {})
	h := newHandWorker(t, e)
	const wfID = "update-speculative-events"
	run := startWorkflow(t, e, client.StartWorkflowOptions{ID: wfID, TaskQueue: idleTaskQueue}, "update-workflow")
	if err := h.complete(h.poll(1), scheduleActivityCommand("a1", nil)); err != nil {
		t.Fatalf("first task: %v", err)
	}
	reject := func(id string, capable bool) *workflowservice.RespondWorkflowTaskCompletedResponse {
		t.Helper()
		res := h.sendUpdate(wfID, id, nil)
		wt := h.poll(1)
		resp, err := h.respond(wt, &workflowservice.RespondWorkflowTaskCompletedRequest{
			Messages:     []*protocolpb.Message{rejectMessage(t, id+"/reject", updateRequest(t, wt, id))},
			Capabilities: &workflowservice.RespondWorkflowTaskCompletedRequest_Capabilities{DiscardSpeculativeWorkflowTaskWithEvents: capable},
		})
		if err != nil {
			t.Fatalf("reject %s: %v", id, err)
		}
		if r := receiveWithTimeout(t, res, id); r.err != nil || r.resp.GetOutcome().GetFailure().GetMessage() != "rejected" {
			t.Fatalf("update %s: %v, %v; want the rejection", id, r.resp, r.err)
		}
		return resp
	}
	if got := reject("u1", true).GetResetHistoryEventId(); got != 3 {
		t.Fatalf("dropped task: ResetHistoryEventId %d, want 3", got)
	}
	requireHistory(t, "after the dropped task", collectHistory(t, e.client, wfID, run.GetRunID()),
		evStarted, evWTSched, evWTStarted, evWTDone, evATSched)
	if got := reject("u2", false).GetResetHistoryEventId(); got != 0 {
		t.Fatalf("kept task: ResetHistoryEventId %d, want 0", got)
	}
	requireHistory(t, "after the kept task", collectHistory(t, e.client, wfID, run.GetRunID()),
		evStarted, evWTSched, evWTStarted, evWTDone, evATSched, evWTSched, evWTStarted, evWTDone)
}

// TestHeartbeatLeavesTheUpdate: as on a Temporal server, a completion that
// heartbeats the workflow task (ForceCreateNewWorkflowTask) does not
// reject the update the task delivered (rejectUnprocessedUpdates), and the
// task in its response does not deliver it again (Registry.Send of new
// updates only); the worker accepts it in that task.
func TestHeartbeatLeavesTheUpdate(t *testing.T) {
	t.Parallel()
	e := newEnv(t, func(worker.Registry) {})
	h := newHandWorker(t, e)
	const wfID = "update-heartbeat"
	run := startUpdateWorkflow(t, e, h, wfID)
	res := h.sendUpdate(wfID, "u1", nil)
	wt := h.poll(1)
	req := updateRequest(t, wt, "u1")
	resp, err := h.respond(wt, &workflowservice.RespondWorkflowTaskCompletedRequest{ForceCreateNewWorkflowTask: true, ReturnNewWorkflowTask: true})
	if err != nil {
		t.Fatalf("heartbeat: %v", err)
	}
	next := resp.GetWorkflowTask()
	if resp.GetResetHistoryEventId() != 0 || next == nil || len(next.GetMessages()) != 0 {
		t.Fatalf("heartbeat response: reset %d, task %v", resp.GetResetHistoryEventId(), next)
	}
	if _, err := h.respond(next, &workflowservice.RespondWorkflowTaskCompletedRequest{
		Messages: []*protocolpb.Message{acceptMessage(t, "a", req), completeMessage(t, "c", req)},
	}); err != nil {
		t.Fatalf("accept and complete after the heartbeat: %v", err)
	}
	requireUpdateDone(t, "the update", receiveWithTimeout(t, res, "update"))
	requireHistory(t, "after the update", collectHistory(t, e.client, wfID, run.GetRunID()),
		evStarted, evWTSched, evWTStarted, evWTDone, evWTSched, evWTStarted, evWTDone, evWTSched, evWTStarted, evWTDone,
		enumspb.EVENT_TYPE_WORKFLOW_EXECUTION_UPDATE_ACCEPTED, enumspb.EVENT_TYPE_WORKFLOW_EXECUTION_UPDATE_COMPLETED)
}

// TestUpdateMessageStates checks a completion's update messages against
// the update's state, as a Temporal server's handleMessage and
// Update.OnProtocolMessage do: a message its update's state does not take,
// or whose body the server cannot read, fails the task, which aborts the
// update the task delivered; an
// acceptance that carries the request of an update the server does not
// have brings the update back (Registry.TryResurrect), and the one the
// task delivered is rejected as unprocessed; messages that share an ID
// are each handled (the server's IndexedTakeList).
func TestUpdateMessageStates(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		msgs func(t *testing.T, req *protocolpb.Message) []*protocolpb.Message
		err  string // the completion's refusal; "" when it goes through
		// prefix: err begins the refusal (the protobuf library words the
		// rest, with a prefix it varies between builds).
		prefix bool
	}{
		{
			name: "unknown-body",
			msgs: func(t *testing.T, req *protocolpb.Message) []*protocolpb.Message {
				return []*protocolpb.Message{{Id: "x", ProtocolInstanceId: "u1", Body: &anypb.Any{TypeUrl: "type.googleapis.com/temporal.api.update.v1.Unknown"}}}
			},
			err: "unable to unmarshal request: ", prefix: true,
		},
		{
			name: "complete-before-accept",
			msgs: func(t *testing.T, req *protocolpb.Message) []*protocolpb.Message {
				return []*protocolpb.Message{completeMessage(t, "c", req)}
			},
			err: "invalid state transition attempted for Update u1: received *update.Response message while in state Sent",
		},
		{
			name: "accept-twice",
			msgs: func(t *testing.T, req *protocolpb.Message) []*protocolpb.Message {
				return []*protocolpb.Message{acceptMessage(t, "a1", req), acceptMessage(t, "a2", req)}
			},
			err: "invalid state transition attempted for Update u1: received *update.Acceptance message while in state ProvisionallyAccepted",
		},
		{
			name: "complete-twice",
			msgs: func(t *testing.T, req *protocolpb.Message) []*protocolpb.Message {
				return []*protocolpb.Message{acceptMessage(t, "a", req), completeMessage(t, "c1", req), completeMessage(t, "c2", req)}
			},
			err: "invalid state transition attempted for Update u1: received *update.Response message while in state ProvisionallyCompleted",
		},
		{
			name: "resurrect",
			msgs: func(t *testing.T, req *protocolpb.Message) []*protocolpb.Message {
				m := acceptMessage(t, "a", req)
				m.ProtocolInstanceId = "u0"
				return []*protocolpb.Message{m}
			},
		},
		{
			name: "shared-message-id",
			msgs: func(t *testing.T, req *protocolpb.Message) []*protocolpb.Message {
				return []*protocolpb.Message{acceptMessage(t, "m", req), completeMessage(t, "m", req)}
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			e := newEnv(t, func(worker.Registry) {})
			h := newHandWorker(t, e)
			wfID := "update-messages-" + tc.name
			run := startUpdateWorkflow(t, e, h, wfID)
			res := h.sendUpdate(wfID, "u1", nil)
			wt := h.poll(1)
			_, err := h.respond(wt, &workflowservice.RespondWorkflowTaskCompletedRequest{Messages: tc.msgs(t, updateRequest(t, wt, "u1"))})
			r := receiveWithTimeout(t, res, "update")
			events := collectHistory(t, e.client, wfID, run.GetRunID())
			if tc.err != "" {
				var invalid *serviceerror.InvalidArgument
				want := "BadUpdateWorkflowExecutionMessage: " + tc.err
				if !errors.As(err, &invalid) || (invalid.Message != want && (!tc.prefix || !strings.HasPrefix(invalid.Message, want))) {
					t.Fatalf("completion: %v, want InvalidArgument %q", err, want)
				}
				requireTaskFailedUpdate(t, "the update", r)
				requireHistory(t, "after the failed task", events, evStarted, evWTSched, evWTStarted, evWTDone, evWTSched, evWTStarted, evWTFailed)
				return
			}
			if err != nil {
				t.Fatalf("completion: %v", err)
			}
			accepted := eventsOf(events, enumspb.EVENT_TYPE_WORKFLOW_EXECUTION_UPDATE_ACCEPTED)
			if len(accepted) != 1 {
				t.Fatalf("history: %s, want one accepted update", compact(events))
			}
			if tc.name == "resurrect" {
				if id := accepted[0].GetWorkflowExecutionUpdateAcceptedEventAttributes().GetProtocolInstanceId(); id != "u0" {
					t.Fatalf("accepted update %s, want u0", id)
				}
				if r.err != nil || r.resp.GetOutcome().GetFailure().GetMessage() == "" {
					t.Fatalf("the update the task delivered: %v, %v; want the unprocessed rejection", r.resp, r.err)
				}
				return
			}
			requireUpdateDone(t, "the update", r)
		})
	}
}

// TestUpdateWaitsForCompletionByDefault: as on a Temporal server's
// frontend (prepareUpdateWorkflowRequest), an update request without a
// wait policy waits for the update to complete, not for its acceptance.
func TestUpdateWaitsForCompletionByDefault(t *testing.T) {
	t.Parallel()
	e := newEnv(t, func(worker.Registry) {})
	h := newHandWorker(t, e)
	const wfID = "update-default-wait"
	startUpdateWorkflow(t, e, h, wfID)
	res := h.sendUpdate(wfID, "u1", nil)
	wt := h.poll(1)
	req := updateRequest(t, wt, "u1")
	if _, err := h.respond(wt, &workflowservice.RespondWorkflowTaskCompletedRequest{
		Messages: []*protocolpb.Message{acceptMessage(t, "a", req)},
	}); err != nil {
		t.Fatalf("accept: %v", err)
	}
	select {
	case r := <-res:
		t.Fatalf("the update returned once accepted: %v, %v", r.resp, r.err)
	case <-time.After(300 * time.Millisecond):
	}
	if err := h.signal(wfID, "s"); err != nil {
		t.Fatalf("signal: %v", err)
	}
	wt = h.poll(1)
	if _, err := h.respond(wt, &workflowservice.RespondWorkflowTaskCompletedRequest{
		Messages: []*protocolpb.Message{completeMessage(t, "c", req)},
	}); err != nil {
		t.Fatalf("complete: %v", err)
	}
	requireUpdateDone(t, "the update", receiveWithTimeout(t, res, "update"))
}
