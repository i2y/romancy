package temporalcompat_test

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"testing"
	"time"

	commandpb "go.temporal.io/api/command/v1"
	commonpb "go.temporal.io/api/common/v1"
	enumspb "go.temporal.io/api/enums/v1"
	failurepb "go.temporal.io/api/failure/v1"
	historypb "go.temporal.io/api/history/v1"
	"go.temporal.io/api/serviceerror"
	"go.temporal.io/api/workflowservice/v1"
	"go.temporal.io/sdk/client"
	"go.temporal.io/sdk/temporal"
	"go.temporal.io/sdk/worker"
	"google.golang.org/grpc/metadata"

	"github.com/i2y/romancy/temporalcompat"
)

// historyRead is a GetWorkflowExecutionHistory request.
type historyRead struct {
	runID     string
	size      int32
	token     []byte
	longPoll  bool
	closeOnly bool
}

func (h *handWorker) readHistory(ctx context.Context, wfID string, r historyRead) (*workflowservice.GetWorkflowExecutionHistoryResponse, error) {
	filter := enumspb.HISTORY_EVENT_FILTER_TYPE_ALL_EVENT
	if r.closeOnly {
		filter = enumspb.HISTORY_EVENT_FILTER_TYPE_CLOSE_EVENT
	}
	return h.ws.GetWorkflowExecutionHistory(ctx, &workflowservice.GetWorkflowExecutionHistoryRequest{
		Namespace: temporalcompat.Namespace, Execution: &commonpb.WorkflowExecution{WorkflowId: wfID, RunId: r.runID},
		MaximumPageSize: r.size, NextPageToken: r.token, WaitNewEvent: r.longPoll, HistoryEventFilterType: filter,
	})
}

func markerCommand(name string) *commandpb.Command {
	return &commandpb.Command{
		CommandType: enumspb.COMMAND_TYPE_RECORD_MARKER,
		Attributes: &commandpb.Command_RecordMarkerCommandAttributes{RecordMarkerCommandAttributes: &commandpb.RecordMarkerCommandAttributes{
			MarkerName: name,
		}},
	}
}

// TestHistoryPages: as on a Temporal server, a history read hands out at
// most MaximumPageSize events (256 at most, and by default) with a token
// for the rest, and the last page has none.
func TestHistoryPages(t *testing.T) {
	t.Parallel()
	e := newEnv(t, func(worker.Registry) {})
	h := newHandWorker(t, e)
	const wfID = "history-pages"
	run := startWorkflow(t, e, client.StartWorkflowOptions{ID: wfID, TaskQueue: idleTaskQueue}, "history-workflow")
	terminateAtEnd(t, e, wfID, run.GetRunID())
	markers := make([]*commandpb.Command, 300)
	for i := range markers {
		markers[i] = markerCommand(fmt.Sprintf("m%d", i))
	}
	if err := h.complete(h.poll(1), markers...); err != nil {
		t.Fatalf("record the markers: %v", err)
	}
	full := collectHistory(t, e.client, wfID, run.GetRunID())
	if len(full) != 304 {
		t.Fatalf("the history has %d events, want 304", len(full))
	}
	for _, c := range []struct {
		size  int32
		pages []int
	}{
		{size: 0, pages: []int{256, 48}},
		{size: 1000, pages: []int{256, 48}},
		{size: 100, pages: []int{100, 100, 100, 4}},
	} {
		var got []*historypb.HistoryEvent
		var sizes []int
		var token []byte
		for {
			resp, err := h.readHistory(h.ctx, wfID, historyRead{size: c.size, token: token})
			if err != nil {
				t.Fatalf("read page %d of size %d: %v", len(sizes)+1, c.size, err)
			}
			got = append(got, resp.GetHistory().GetEvents()...)
			sizes = append(sizes, len(resp.GetHistory().GetEvents()))
			if token = resp.GetNextPageToken(); token == nil {
				break
			}
		}
		if !slices.Equal(sizes, c.pages) {
			t.Fatalf("pages of size %d hold %v events, want %v", c.size, sizes, c.pages)
		}
		for i, ev := range full {
			if got[i].GetEventId() != ev.GetEventId() || got[i].GetEventType() != ev.GetEventType() {
				t.Fatalf("pages of size %d: event %d is %d %v, want %d %v", c.size, i, got[i].GetEventId(), got[i].GetEventType(), ev.GetEventId(), ev.GetEventType())
			}
		}
	}
}

// TestHistoryLongPoll: as on a Temporal server, the last page of a long
// poll of an open run has a token (a read that is not a long poll has
// none), a long poll with it waits for the next event, and the page with
// the close has none.
func TestHistoryLongPoll(t *testing.T) {
	t.Parallel()
	e := newEnv(t, func(worker.Registry) {})
	h := newHandWorker(t, e)
	const wfID = "history-long-poll"
	run := startWorkflow(t, e, client.StartWorkflowOptions{ID: wfID, TaskQueue: idleTaskQueue}, "history-workflow")
	terminateAtEnd(t, e, wfID, run.GetRunID())
	first, err := h.readHistory(h.ctx, wfID, historyRead{longPoll: true})
	if err != nil {
		t.Fatalf("first long poll: %v", err)
	}
	requireHistory(t, "the first page", first.GetHistory().GetEvents(), evStarted, evWTSched)
	if first.GetNextPageToken() == nil {
		t.Fatal("the long poll of an open run has no token")
	}
	if plain, err := h.readHistory(h.ctx, wfID, historyRead{}); err != nil || plain.GetNextPageToken() != nil {
		t.Fatalf("a read that is not a long poll: token %q, err %v; want no token", plain.GetNextPageToken(), err)
	}

	signaled := make(chan error, 1)
	go func() {
		time.Sleep(300 * time.Millisecond)
		signaled <- e.client.SignalWorkflow(h.ctx, wfID, "", "s", nil)
	}()
	start := time.Now()
	next, err := h.readHistory(h.ctx, wfID, historyRead{token: first.GetNextPageToken(), longPoll: true})
	if err != nil {
		t.Fatalf("second long poll: %v", err)
	}
	if err := <-signaled; err != nil {
		t.Fatalf("signal: %v", err)
	}
	if waited := time.Since(start); waited < 250*time.Millisecond {
		t.Fatalf("the long poll returned after %v, before the signal", waited)
	}
	requireHistory(t, "the next page", next.GetHistory().GetEvents(), evSignaled)
	if id := next.GetHistory().GetEvents()[0].GetEventId(); id != 3 {
		t.Fatalf("the signal is event %d, want 3", id)
	}
	if next.GetNextPageToken() == nil {
		t.Fatal("the second long poll has no token")
	}

	if err := e.client.TerminateWorkflow(h.ctx, wfID, run.GetRunID(), "over"); err != nil {
		t.Fatalf("terminate: %v", err)
	}
	last, err := h.readHistory(h.ctx, wfID, historyRead{token: next.GetNextPageToken(), longPoll: true})
	if err != nil {
		t.Fatalf("last long poll: %v", err)
	}
	requireHistory(t, "the last page", last.GetHistory().GetEvents(), enumspb.EVENT_TYPE_WORKFLOW_EXECUTION_TERMINATED)
	if last.GetNextPageToken() != nil {
		t.Fatal("the page with the close has a token")
	}
}

// TestHistoryPageTokenErrors: the server's answers to a token it cannot read
// and to one of another run; a request that names no run reads the
// token's.
func TestHistoryPageTokenErrors(t *testing.T) {
	t.Parallel()
	e := newEnv(t, func(worker.Registry) {})
	h := newHandWorker(t, e)
	const wfID = "history-page-token"
	run := startWorkflow(t, e, client.StartWorkflowOptions{ID: wfID, TaskQueue: idleTaskQueue}, "history-workflow")
	terminateAtEnd(t, e, wfID, run.GetRunID())
	_, err := h.readHistory(h.ctx, wfID, historyRead{token: []byte("not a token")})
	requireInvalidArgumentMessage(t, "an unreadable token", err, "Invalid NextPageToken.")
	first, err := h.readHistory(h.ctx, wfID, historyRead{size: 1})
	if err != nil || first.GetNextPageToken() == nil {
		t.Fatalf("first page: token %q, err %v; want a token", first.GetNextPageToken(), err)
	}
	_, err = h.readHistory(h.ctx, wfID, historyRead{runID: "3a0b6e4c-1f2d-4c5b-9e8f-7a6b5c4d3e2f", token: first.GetNextPageToken()})
	requireInvalidArgumentMessage(t, "another run's token", err, "RunId in the request does not match the NextPageToken.")
	rest, err := h.readHistory(h.ctx, wfID, historyRead{token: first.GetNextPageToken()})
	if err != nil {
		t.Fatalf("the rest: %v", err)
	}
	requireHistory(t, "the rest", rest.GetHistory().GetEvents(), evWTSched)
}

// TestHistoryCloseEventWaitsForTheClose: as on a Temporal server, which
// asks for an event past the last there can be (EndEventID), a read of the
// close event of an open run waits for the close, a long poll or not: a
// request whose deadline comes first runs out.
func TestHistoryCloseEventWaitsForTheClose(t *testing.T) {
	t.Parallel()
	e := newEnv(t, func(worker.Registry) {})
	h := newHandWorker(t, e)
	const wfID = "history-close-event"
	run := startWorkflow(t, e, client.StartWorkflowOptions{ID: wfID, TaskQueue: idleTaskQueue}, "history-workflow")
	terminateAtEnd(t, e, wfID, run.GetRunID())
	ctx, cancel := context.WithTimeout(h.ctx, 500*time.Millisecond)
	defer cancel()
	start := time.Now()
	_, err := h.readHistory(ctx, wfID, historyRead{closeOnly: true})
	var deadline *serviceerror.DeadlineExceeded
	if !errors.As(err, &deadline) && !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("read of an open run's close event: %v, want DeadlineExceeded", err)
	}
	if waited := time.Since(start); waited < 400*time.Millisecond {
		t.Fatalf("the read returned after %v", waited)
	}

	terminated := make(chan error, 1)
	go func() {
		time.Sleep(300 * time.Millisecond)
		terminated <- e.client.TerminateWorkflow(h.ctx, wfID, run.GetRunID(), "over")
	}()
	resp, err := h.readHistory(h.ctx, wfID, historyRead{closeOnly: true})
	if err != nil {
		t.Fatalf("read the close event: %v", err)
	}
	if err := <-terminated; err != nil {
		t.Fatalf("terminate: %v", err)
	}
	requireHistory(t, "the close event", resp.GetHistory().GetEvents(), enumspb.EVENT_TYPE_WORKFLOW_EXECUTION_TERMINATED)
	if resp.GetNextPageToken() != nil {
		t.Fatal("the close event has a token")
	}
}

// TestHistoryTaskIDsIncrease: as on a Temporal server, whose events take
// TaskIds from its shard's sequence as they are written, a run's events
// have increasing TaskIds: those of its rounds, and those a terminate
// writes, the task in flight's and the terminated event.
func TestHistoryTaskIDsIncrease(t *testing.T) {
	t.Parallel()
	e := newEnv(t, func(worker.Registry) {})
	h := newHandWorker(t, e)
	const wfID = "history-task-ids"
	run := startWorkflow(t, e, client.StartWorkflowOptions{ID: wfID, TaskQueue: idleTaskQueue}, "history-workflow")
	if err := h.complete(h.poll(1)); err != nil {
		t.Fatalf("complete the first task: %v", err)
	}
	h.signals(wfID, 1)
	wt := h.poll(1) // in flight when the run is terminated
	requireTaskIDsIncrease(t, "the task's history", wt.GetHistory().GetEvents())
	inflight := collectHistory(t, e.client, wfID, run.GetRunID())
	requireHistory(t, "with the task in flight", inflight, evStarted, evWTSched, evWTStarted, evWTDone, evSignaled, evWTSched, evWTStarted)
	requireTaskIDsIncrease(t, "with the task in flight", inflight)
	if err := e.client.TerminateWorkflow(h.ctx, wfID, run.GetRunID(), "over"); err != nil {
		t.Fatalf("terminate: %v", err)
	}
	events := collectHistory(t, e.client, wfID, run.GetRunID())
	requireHistory(t, "at the end", events, evStarted, evWTSched, evWTStarted, evWTDone, evSignaled, evWTSched, evWTStarted, evWTFailed,
		enumspb.EVENT_TYPE_WORKFLOW_EXECUTION_TERMINATED)
	requireTaskIDsIncrease(t, "at the end", events)
	for i, ev := range inflight {
		if events[i].GetTaskId() != ev.GetTaskId() {
			t.Fatalf("event %d had TaskId %d in flight, %d at the end", ev.GetEventId(), ev.GetTaskId(), events[i].GetTaskId())
		}
	}
}

// TestHistoryTaskIDsOfATransientTask: as on a Temporal server, which writes
// a later attempt's scheduled and started events only when the attempt
// completes, the worker gets them without TaskIds, and they take theirs,
// after the events before them, when they are written.
func TestHistoryTaskIDsOfATransientTask(t *testing.T) {
	t.Parallel()
	e := newEnv(t, func(worker.Registry) {})
	h := newHandWorker(t, e)
	const wfID = "history-task-ids-transient"
	run := startWorkflow(t, e, client.StartWorkflowOptions{ID: wfID, TaskQueue: idleTaskQueue}, "history-workflow")
	h.fail(h.poll(1))
	wt := h.poll(2)
	got := wt.GetHistory().GetEvents()
	requireHistory(t, "the second attempt", got, evStarted, evWTSched, evWTStarted, evWTFailed, evWTSched, evWTStarted)
	requireTaskIDsIncrease(t, "the second attempt's history", got[:4])
	for _, ev := range got[4:] {
		if ev.GetTaskId() != 0 {
			t.Fatalf("the transient event %d has TaskId %d", ev.GetEventId(), ev.GetTaskId())
		}
	}
	if err := h.complete(wt); err != nil {
		t.Fatalf("complete the second attempt: %v", err)
	}
	events := collectHistory(t, e.client, wfID, run.GetRunID())
	requireHistory(t, "after the second attempt", events, evStarted, evWTSched, evWTStarted, evWTFailed, evWTSched, evWTStarted, evWTDone)
	requireTaskIDsIncrease(t, "after the second attempt", events)
	if err := e.client.TerminateWorkflow(h.ctx, wfID, run.GetRunID(), "over"); err != nil {
		t.Fatalf("terminate: %v", err)
	}
}

// requireTaskIDsIncrease fails unless each event has a TaskId, larger than
// the one before.
func requireTaskIDsIncrease(t *testing.T, what string, events []*historypb.HistoryEvent) {
	t.Helper()
	var last int64
	for _, ev := range events {
		if ev.GetTaskId() <= last {
			t.Fatalf("%s: event %d has TaskId %d, after %d", what, ev.GetEventId(), ev.GetTaskId(), last)
		}
		last = ev.GetTaskId()
	}
}

// TestHistoryTaskIDsOfLateInputsStay: as on a Temporal server, which writes
// an input that comes before a worker takes the task as it comes, the
// input's TaskId does not change when another one comes, nor when the task
// is recorded.
func TestHistoryTaskIDsOfLateInputsStay(t *testing.T) {
	t.Parallel()
	e := newEnv(t, func(worker.Registry) {})
	h := newHandWorker(t, e)
	const wfID = "history-task-ids-late"
	run := startWorkflow(t, e, client.StartWorkflowOptions{ID: wfID, TaskQueue: idleTaskQueue}, "history-workflow")
	terminateAtEnd(t, e, wfID, run.GetRunID())
	waitForCondition(t, "the first task is scheduled", 5*time.Second, func() (bool, error) {
		return len(collectHistory(t, e.client, wfID, run.GetRunID())) == 2, nil
	})
	var reads [][]*historypb.HistoryEvent
	for n := 3; n <= 4; n++ {
		if err := h.signal(wfID, "s"); err != nil {
			t.Fatalf("signal: %v", err)
		}
		var events []*historypb.HistoryEvent
		waitForCondition(t, "the signal shows", 5*time.Second, func() (bool, error) {
			events = collectHistory(t, e.client, wfID, run.GetRunID())
			return len(events) == n, nil
		})
		requireTaskIDsIncrease(t, "before the task starts", events)
		reads = append(reads, events)
	}
	if err := h.complete(h.poll(1)); err != nil {
		t.Fatalf("complete the task: %v", err)
	}
	final := collectHistory(t, e.client, wfID, run.GetRunID())
	requireHistory(t, "after the task", final, evStarted, evWTSched, evSignaled, evSignaled, evWTStarted, evWTDone)
	requireTaskIDsIncrease(t, "after the task", final)
	for _, read := range reads {
		for i, ev := range read {
			if final[i].GetTaskId() != ev.GetTaskId() {
				t.Fatalf("event %d had TaskId %d before the task started, %d after it", ev.GetEventId(), ev.GetTaskId(), final[i].GetTaskId())
			}
		}
	}
}

// TestHistoryCloseEventForAnOldClient: as on a Temporal server
// (FixFollowEvents), a read of the close event only by a client whose
// "supported-features" header does not name follows-next-run-id, as the Go
// SDK's does not, gets a close that names the next run as a continued-as-new
// event naming it, with the close's failure; a client that names the
// feature, and a read of all events, get the close as it is.
func TestHistoryCloseEventForAnOldClient(t *testing.T) {
	t.Parallel()
	e := newEnv(t, func(worker.Registry) {})
	h := newHandWorker(t, e)
	const wfID = "history-close-old-client"
	run := startWorkflow(t, e, client.StartWorkflowOptions{ID: wfID, TaskQueue: idleTaskQueue,
		RetryPolicy: &temporal.RetryPolicy{MaximumAttempts: 2, InitialInterval: time.Hour}}, "history-workflow")
	terminateAtEnd(t, e, wfID, "")
	fail := &commandpb.Command{
		CommandType: enumspb.COMMAND_TYPE_FAIL_WORKFLOW_EXECUTION,
		Attributes: &commandpb.Command_FailWorkflowExecutionCommandAttributes{FailWorkflowExecutionCommandAttributes: &commandpb.FailWorkflowExecutionCommandAttributes{
			Failure: &failurepb.Failure{Message: "boom", FailureInfo: &failurepb.Failure_ApplicationFailureInfo{ApplicationFailureInfo: &failurepb.ApplicationFailureInfo{Type: "boom"}}},
		}},
	}
	if err := h.complete(h.poll(1), fail); err != nil {
		t.Fatalf("fail the run: %v", err)
	}
	all := collectHistory(t, e.client, wfID, run.GetRunID())
	closed := all[len(all)-1]
	next := closed.GetWorkflowExecutionFailedEventAttributes().GetNewExecutionRunId()
	if closed.GetEventType() != enumspb.EVENT_TYPE_WORKFLOW_EXECUTION_FAILED || next == "" {
		t.Fatalf("the run closed with %v, next run %q: want a failure with a retry", closed.GetEventType(), next)
	}

	old, err := h.readHistory(h.ctx, wfID, historyRead{runID: run.GetRunID(), closeOnly: true})
	if err != nil {
		t.Fatalf("close event read: %v", err)
	}
	requireHistory(t, "the close event for an old client", old.GetHistory().GetEvents(), enumspb.EVENT_TYPE_WORKFLOW_EXECUTION_CONTINUED_AS_NEW)
	fake := old.GetHistory().GetEvents()[0]
	a := fake.GetWorkflowExecutionContinuedAsNewEventAttributes()
	failure := a.GetFailure() //nolint:staticcheck // the server's fake event carries it
	if fake.GetEventId() != closed.GetEventId() || fake.GetTaskId() != closed.GetTaskId() || a.GetNewExecutionRunId() != next || failure.GetMessage() != "boom" {
		t.Fatalf("the continued-as-new event: %v", fake)
	}

	ctx := metadata.AppendToOutgoingContext(h.ctx, "supported-features", "follows-next-run-id")
	follows, err := h.readHistory(ctx, wfID, historyRead{runID: run.GetRunID(), closeOnly: true})
	if err != nil {
		t.Fatalf("close event read: %v", err)
	}
	requireHistory(t, "the close event for a client that follows the next run", follows.GetHistory().GetEvents(), enumspb.EVENT_TYPE_WORKFLOW_EXECUTION_FAILED)
}
