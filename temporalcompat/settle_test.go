package temporalcompat_test

import (
	"testing"

	enumspb "go.temporal.io/api/enums/v1"
	"go.temporal.io/sdk/client"
	"go.temporal.io/sdk/worker"
)

// TestHistoryReadsTheirWrites: as on a Temporal server, a history read
// right after a request returns has what the request wrote: the first
// task's scheduled event after the start, its started event after the
// poll, the signal and the task it schedules after the signal, the
// activity's events after its completion, and the round after the task's
// completion. An input that comes while a worker has the task waits for
// the next one, out of the history.
func TestHistoryReadsTheirWrites(t *testing.T) {
	t.Parallel()
	e := newEnv(t, func(worker.Registry) {})
	h := newHandWorker(t, e)
	const wfID = "read-your-writes"
	run := startWorkflow(t, e, client.StartWorkflowOptions{ID: wfID, TaskQueue: idleTaskQueue}, "settle-workflow")
	now := func(what string, want ...enumspb.EventType) {
		t.Helper()
		requireHistory(t, what, collectHistory(t, e.client, wfID, run.GetRunID()), want...)
	}
	now("after the start", evStarted, evWTSched)
	wt := h.poll(1)
	now("after the poll", evStarted, evWTSched, evWTStarted)
	if err := h.complete(wt, scheduleActivityCommand("a", nil)); err != nil {
		t.Fatalf("complete the first task: %v", err)
	}
	now("after the first task", evStarted, evWTSched, evWTStarted, evWTDone, evATSched)
	at := h.pollActivity(1)
	if err := h.signal(wfID, "s1"); err != nil {
		t.Fatalf("signal: %v", err)
	}
	now("after the first signal", evStarted, evWTSched, evWTStarted, evWTDone, evATSched, evSignaled, evWTSched)
	h.completeActivity(at.GetTaskToken())
	now("after the activity", evStarted, evWTSched, evWTStarted, evWTDone, evATSched, evSignaled, evWTSched, evATStarted, evATDone)
	wt = h.poll(1)
	now("after the second poll", evStarted, evWTSched, evWTStarted, evWTDone, evATSched, evSignaled, evWTSched, evATStarted, evATDone,
		evWTStarted)
	if err := h.signal(wfID, "s2"); err != nil {
		t.Fatalf("signal: %v", err)
	}
	now("after the second signal", evStarted, evWTSched, evWTStarted, evWTDone, evATSched, evSignaled, evWTSched, evATStarted, evATDone,
		evWTStarted)
	if err := h.complete(wt); err != nil {
		t.Fatalf("complete the second task: %v", err)
	}
	now("after the second task", evStarted, evWTSched, evWTStarted, evWTDone, evATSched, evSignaled, evWTSched, evATStarted, evATDone,
		evWTStarted, evWTDone, evSignaled, evWTSched)
	if err := h.complete(h.poll(1), completeCommand(nil)); err != nil {
		t.Fatalf("complete the workflow: %v", err)
	}
	now("after the last task", evStarted, evWTSched, evWTStarted, evWTDone, evATSched, evSignaled, evWTSched, evATStarted, evATDone,
		evWTStarted, evWTDone, evSignaled, evWTSched, evWTStarted, evWTDone, evClosed)
}
