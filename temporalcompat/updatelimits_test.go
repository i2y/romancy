package temporalcompat_test

import (
	"context"
	"errors"
	"testing"
	"time"

	commandpb "go.temporal.io/api/command/v1"
	commonpb "go.temporal.io/api/common/v1"
	enumspb "go.temporal.io/api/enums/v1"
	protocolpb "go.temporal.io/api/protocol/v1"
	"go.temporal.io/api/serviceerror"
	updatepb "go.temporal.io/api/update/v1"
	"go.temporal.io/api/workflowservice/v1"
	"go.temporal.io/sdk/client"
	"go.temporal.io/sdk/worker"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"

	"github.com/i2y/romancy/temporalcompat"
)

// rawService is a client of the frontend without the SDK's interceptors,
// which retry ResourceExhausted until the call's deadline.
func rawService(t *testing.T, e *env) workflowservice.WorkflowServiceClient {
	t.Helper()
	o := e.frontend.ClientOptions(client.Options{})
	conn, err := grpc.NewClient(o.HostPort, append(o.ConnectionOptions.DialOptions, grpc.WithTransportCredentials(insecure.NewCredentials()))...)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	return workflowservice.NewWorkflowServiceClient(conn)
}

// sendRawUpdate sends the update id, with arg as its argument (none when
// nil), and waits for its acceptance for at most d. It returns nil for an
// update the server still holds then (admitted), and otherwise the error.
func sendRawUpdate(ws workflowservice.WorkflowServiceClient, wfID, id string, arg []byte, d time.Duration) error {
	ctx, cancel := context.WithTimeout(context.Background(), d)
	defer cancel()
	input := &updatepb.Input{Name: "u"}
	if arg != nil {
		input.Args = &commonpb.Payloads{Payloads: []*commonpb.Payload{{Metadata: map[string][]byte{"encoding": []byte("binary/plain")}, Data: arg}}}
	}
	_, err := ws.UpdateWorkflowExecution(ctx, &workflowservice.UpdateWorkflowExecutionRequest{
		Namespace: temporalcompat.Namespace, WorkflowExecution: &commonpb.WorkflowExecution{WorkflowId: wfID},
		Request:    &updatepb.Request{Meta: &updatepb.Meta{UpdateId: id, Identity: handIdentity}, Input: input},
		WaitPolicy: &updatepb.WaitPolicy{LifecycleStage: enumspb.UPDATE_WORKFLOW_EXECUTION_LIFECYCLE_STAGE_ACCEPTED},
	})
	if status.Code(err) == codes.DeadlineExceeded {
		return nil
	}
	return asServiceError(err)
}

func requireConcurrentLimit(t *testing.T, what string, err error, msg string) {
	t.Helper()
	var re *serviceerror.ResourceExhausted
	if !errors.As(err, &re) || re.Message != msg || re.Cause != enumspb.RESOURCE_EXHAUSTED_CAUSE_CONCURRENT_LIMIT ||
		re.Scope != enumspb.RESOURCE_EXHAUSTED_SCOPE_NAMESPACE {
		t.Fatalf("%s: %v; want ResourceExhausted CONCURRENT_LIMIT in the namespace, %q", what, err, msg)
	}
}

func requireTotalLimit(t *testing.T, what string, err error) {
	t.Helper()
	const msg = "The limit on the total number of distinct updates in this workflow has been reached (1). " +
		"Make sure any duplicate updates share an Update ID so the server can deduplicate them, and consider rejecting updates that you aren't going to process"
	var fp *serviceerror.FailedPrecondition
	if !errors.As(err, &fp) || fp.Message != msg {
		t.Fatalf("%s: %v; want FailedPrecondition %q", what, err, msg)
	}
}

// rejectAll rejects the updates the next workflow task delivers.
func rejectAll(t *testing.T, h *handWorker, ids ...string) {
	t.Helper()
	wt := h.poll(1)
	if len(wt.GetMessages()) != len(ids) {
		t.Fatalf("the task delivers %v, want the requests of %v", wt.GetMessages(), ids)
	}
	msgs := make([]*protocolpb.Message, 0, len(ids))
	for i, m := range wt.GetMessages() {
		if m.GetProtocolInstanceId() != ids[i] {
			t.Fatalf("the task delivers %v, want the requests of %v", wt.GetMessages(), ids)
		}
		msgs = append(msgs, rejectMessage(t, "reject-"+ids[i], m))
	}
	if _, err := h.respond(wt, &workflowservice.RespondWorkflowTaskCompletedRequest{Messages: msgs}); err != nil {
		t.Fatalf("reject %v: %v", ids, err)
	}
}

// completeUpdate has the hand worker accept and complete the update id.
func completeUpdate(t *testing.T, h *handWorker, wfID, id string) {
	t.Helper()
	ch := h.sendUpdate(wfID, id, nil)
	wt := h.poll(1)
	req := updateRequest(t, wt, id)
	if _, err := h.respond(wt, &workflowservice.RespondWorkflowTaskCompletedRequest{
		Commands: []*commandpb.Command{protocolMessageCommand("accept"), protocolMessageCommand("complete")},
		Messages: []*protocolpb.Message{acceptMessage(t, "accept", req), completeMessage(t, "complete", req)},
	}); err != nil {
		t.Fatalf("complete update %s: %v", id, err)
	}
	requireUpdateDone(t, "update "+id, receiveWithTimeout(t, ch, "update "+id))
}

// TestUpdateLimits checks a run's limits on updates against a Temporal
// server's update registry (checkLimits, Admit and TryResurrect): a new
// update over the count or the payload of the updates in flight is refused
// with ResourceExhausted, and one over the total with FailedPrecondition.
// Rejected updates leave the updates in flight and do not count toward the
// total; an update the run has, in flight or completed, is no new one.
func TestUpdateLimits(t *testing.T) {
	t.Parallel()
	newRun := func(t *testing.T, wfID string, adjust func(*temporalcompat.Options)) (*env, *handWorker, workflowservice.WorkflowServiceClient) {
		e := newEnvWith(t, adjust, worker.Options{}, func(worker.Registry) {})
		h := newHandWorker(t, e)
		run := startUpdateWorkflow(t, e, h, wfID)
		terminateAtEnd(t, e, wfID, run.GetRunID())
		return e, h, rawService(t, e)
	}

	t.Run("in flight", func(t *testing.T) {
		t.Parallel()
		const wfID = "limits-in-flight"
		_, h, ws := newRun(t, wfID, func(o *temporalcompat.Options) { o.MaxInFlightUpdates = 2 })
		for _, id := range []string{"u1", "u2", "u1"} {
			if err := sendRawUpdate(ws, wfID, id, nil, 300*time.Millisecond); err != nil {
				t.Fatalf("update %s: %v; want it admitted", id, err)
			}
		}
		requireConcurrentLimit(t, "a third update", sendRawUpdate(ws, wfID, "u3", nil, 5*time.Second),
			"limit on number of concurrent in-flight updates has been reached (2)")
		rejectAll(t, h, "u1", "u2")
		if err := sendRawUpdate(ws, wfID, "u3", nil, 300*time.Millisecond); err != nil {
			t.Fatalf("the third update after the rejections: %v; want it admitted", err)
		}
	})

	t.Run("payload", func(t *testing.T) {
		t.Parallel()
		const wfID = "limits-payload"
		_, h, ws := newRun(t, wfID, func(o *temporalcompat.Options) { o.MaxInFlightUpdatePayloads = 1000 })
		// About 700 bytes in flight, and 460 more for b: over the limit
		// together, under it alone.
		if err := sendRawUpdate(ws, wfID, "a", make([]byte, 600), 300*time.Millisecond); err != nil {
			t.Fatalf("update a: %v; want it admitted", err)
		}
		requireConcurrentLimit(t, "update b", sendRawUpdate(ws, wfID, "b", make([]byte, 400), 5*time.Second),
			"limit on total payload size of in-flight updates has been reached (1000 bytes)")
		rejectAll(t, h, "a")
		if err := sendRawUpdate(ws, wfID, "b", make([]byte, 400), 300*time.Millisecond); err != nil {
			t.Fatalf("update b after a's rejection: %v; want it admitted", err)
		}
	})

	t.Run("total", func(t *testing.T) {
		t.Parallel()
		const wfID = "limits-total"
		_, h, ws := newRun(t, wfID, func(o *temporalcompat.Options) { o.MaxTotalUpdates = 1 })
		if err := sendRawUpdate(ws, wfID, "rejected", nil, 300*time.Millisecond); err != nil {
			t.Fatalf("update rejected: %v; want it admitted", err)
		}
		rejectAll(t, h, "rejected")
		completeUpdate(t, h, wfID, "u1")
		requireTotalLimit(t, "a second update", sendRawUpdate(ws, wfID, "u2", nil, 5*time.Second))
		ch := h.sendUpdate(wfID, "u1", nil)
		requireUpdateDone(t, "u1 again", receiveWithTimeout(t, ch, "u1 again"))
	})

	t.Run("resurrect", func(t *testing.T) {
		t.Parallel()
		const wfID = "limits-resurrect"
		_, h, _ := newRun(t, wfID, func(o *temporalcompat.Options) { o.MaxTotalUpdates = 1 })
		completeUpdate(t, h, wfID, "u1")
		if err := h.signal(wfID, "s"); err != nil {
			t.Fatal(err)
		}
		wt := h.poll(1)
		// An acceptance with its request would bring back an update the
		// server does not have; at the total, the server says so first.
		_, err := h.respond(wt, &workflowservice.RespondWorkflowTaskCompletedRequest{
			Commands: []*commandpb.Command{protocolMessageCommand("ghost")},
			Messages: []*protocolpb.Message{updateMessage(t, "ghost", "ghost", &updatepb.Acceptance{
				AcceptedRequestMessageId: "x", AcceptedRequestSequencingEventId: wt.GetStartedEventId() - 1,
				AcceptedRequest: &updatepb.Request{Meta: &updatepb.Meta{UpdateId: "ghost"}, Input: &updatepb.Input{Name: "u"}},
			})},
		})
		requireTotalLimit(t, "the acceptance of an unknown update", err)
	})
}
