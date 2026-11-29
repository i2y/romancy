package temporalcompat_test

import (
	"fmt"
	"testing"
	"time"

	commonpb "go.temporal.io/api/common/v1"
	enumspb "go.temporal.io/api/enums/v1"
	historypb "go.temporal.io/api/history/v1"
	"go.temporal.io/api/workflowservice/v1"
	"go.temporal.io/sdk/client"
	"go.temporal.io/sdk/worker"
	"go.temporal.io/sdk/workflow"

	"github.com/i2y/romancy/temporalcompat"
)

// readPages reads the rest of a workflow task's history with its token, as
// the SDK does, and fails at a page that does not continue the last one.
func (h *handWorker) readPages(wt *workflowservice.PollWorkflowTaskQueueResponse) []*historypb.HistoryEvent {
	h.t.Helper()
	events := wt.GetHistory().GetEvents()
	for tok := wt.GetNextPageToken(); len(tok) > 0; {
		resp, err := h.ws.GetWorkflowExecutionHistory(h.ctx, &workflowservice.GetWorkflowExecutionHistoryRequest{
			Namespace: temporalcompat.Namespace, Execution: wt.GetWorkflowExecution(), NextPageToken: tok,
		})
		if err != nil {
			h.t.Fatalf("read a page of the task's history: %v", err)
		}
		page := resp.GetHistory().GetEvents()
		if len(page) == 0 || page[0].GetEventId() != events[len(events)-1].GetEventId()+1 {
			h.t.Fatalf("a page of %d events starts at %d after event %d", len(page), page[0].GetEventId(), events[len(events)-1].GetEventId())
		}
		events = append(events, page...)
		tok = resp.GetNextPageToken()
	}
	return events
}

// requirePage checks that a task's history is a first page of 256 events
// from event 1, with a token for the rest, as a Temporal server's
// (limit.historyMaxPageSize).
func requirePage(t *testing.T, wt *workflowservice.PollWorkflowTaskQueueResponse) {
	t.Helper()
	events := wt.GetHistory().GetEvents()
	if len(events) != 256 || events[0].GetEventId() != 1 || events[255].GetEventId() != 256 || len(wt.GetNextPageToken()) == 0 {
		t.Fatalf("the task carries %d events, %d to %d, and a token of %d bytes, want the first 256 and a token",
			len(events), events[0].GetEventId(), events[len(events)-1].GetEventId(), len(wt.GetNextPageToken()))
	}
}

// TestPollPagesALongHistory: as on a Temporal server, a workflow task
// carries the first page of its history and a token that
// GetWorkflowExecutionHistory reads the rest with, up to the task's started
// event. A transient attempt's scheduled and started events, which the
// history does not have, end the last page.
func TestPollPagesALongHistory(t *testing.T) {
	t.Parallel()
	e := newEnv(t, func(worker.Registry) {})
	h := newHandWorker(t, e)
	const wfID = "poll-pages"
	run := startWorkflow(t, e, client.StartWorkflowOptions{ID: wfID, TaskQueue: idleTaskQueue}, "paged-workflow")
	terminateAtEnd(t, e, wfID, run.GetRunID())
	waitForCondition(t, "the first task is scheduled", 5*time.Second, func() (bool, error) {
		return len(collectHistory(t, e.client, wfID, run.GetRunID())) == 2, nil
	})
	const signals = 300
	h.signals(wfID, signals) // the first task carries them: events 3 to 302

	wt := h.poll(1)
	requirePage(t, wt)
	if wt.GetStartedEventId() != 303 {
		t.Fatalf("StartedEventId %d, want 303", wt.GetStartedEventId())
	}
	events := h.readPages(wt)
	requireHistory(t, "the task's pages", events, withSignals([]enumspb.EventType{evStarted, evWTSched}, signals, evWTStarted)...)

	h.fail(wt)
	wt = h.poll(2)
	requirePage(t, wt)
	events = h.readPages(wt)
	requireHistory(t, "the retry's pages", events, withSignals([]enumspb.EventType{evStarted, evWTSched}, signals, evWTStarted, evWTFailed, evWTSched, evWTStarted)...)
	requireAttempt(t, events[len(events)-2], 2)
	if got := events[len(events)-1].GetEventId(); got != wt.GetStartedEventId() || got != 306 {
		t.Fatalf("the last page ends at event %d, want the transient started event %d", got, wt.GetStartedEventId())
	}
	// The transient events are the task's, not the history's.
	requireHistory(t, "the history", collectHistory(t, e.client, wfID, run.GetRunID()),
		withSignals([]enumspb.EventType{evStarted, evWTSched}, signals, evWTStarted, evWTFailed)...)

	// A token names its run.
	_, err := h.ws.GetWorkflowExecutionHistory(h.ctx, &workflowservice.GetWorkflowExecutionHistoryRequest{
		Namespace: temporalcompat.Namespace, NextPageToken: wt.GetNextPageToken(),
		Execution: &commonpb.WorkflowExecution{WorkflowId: wfID, RunId: "11111111-2222-3333-4444-555555555555"},
	})
	requireInvalidArgumentMessage(t, "a token read for another run", err, "RunId in the request does not match the NextPageToken.")
}

// TestWorkerReadsPagedHistories: the SDK reads the pages of every task's
// history, with no sticky execution, and of a query task's for a closed
// run.
func TestWorkerReadsPagedHistories(t *testing.T) {
	t.Parallel()
	const (
		wfName  = "paged-signals"
		signals = 300
	)
	wf := func(ctx workflow.Context) (int, error) {
		n := 0
		if err := workflow.SetQueryHandler(ctx, "count", func() (int, error) { return n, nil }); err != nil {
			return 0, err
		}
		ch := workflow.GetSignalChannel(ctx, "s")
		for n < signals {
			ch.Receive(ctx, nil)
			n++
			// A timer between signals makes many tasks, each with a longer
			// history.
			if n%50 == 0 {
				if err := workflow.Sleep(ctx, time.Millisecond); err != nil {
					return 0, err
				}
			}
		}
		return n, nil
	}
	e := newEnvWith(t, func(o *temporalcompat.Options) { o.NoSticky = true }, worker.Options{}, func(reg worker.Registry) {
		registerWorkflow(reg, wfName, wf)
	})
	run := startWorkflow(t, e, client.StartWorkflowOptions{ID: "paged-signals"}, wfName)
	ctx, cancel := rpcCtx(60 * time.Second)
	defer cancel()
	for i := range signals {
		if err := e.client.SignalWorkflow(ctx, "paged-signals", run.GetRunID(), "s", fmt.Sprint(i)); err != nil {
			t.Fatalf("signal %d: %v", i, err)
		}
	}
	var n int
	if err := getWorkflowResult(t, run, &n); err != nil {
		t.Fatal(err)
	}
	if got := len(collectHistory(t, e.client, "paged-signals", run.GetRunID())); n != signals || got <= 256 {
		t.Fatalf("result %d with %d events, want %d with more than a page", n, got, signals)
	}
	v, err := e.client.QueryWorkflow(ctx, "paged-signals", run.GetRunID(), "count")
	if err != nil {
		t.Fatal(err)
	}
	if err := v.Get(&n); err != nil || n != signals {
		t.Fatalf("query of the closed run: %d, %v, want %d", n, err, signals)
	}
}
