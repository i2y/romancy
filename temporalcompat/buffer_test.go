package temporalcompat_test

import (
	"errors"
	"slices"
	"testing"
	"time"

	commandpb "go.temporal.io/api/command/v1"
	enumspb "go.temporal.io/api/enums/v1"
	historypb "go.temporal.io/api/history/v1"
	"go.temporal.io/api/serviceerror"
	taskqueuepb "go.temporal.io/api/taskqueue/v1"
	"go.temporal.io/api/workflowservice/v1"
	"go.temporal.io/sdk/client"
	"go.temporal.io/sdk/worker"
	"google.golang.org/protobuf/types/known/durationpb"

	"github.com/i2y/romancy/temporalcompat"
)

// bufferOf3 lets 3 events wait for the next workflow task.
func bufferOf3(o *temporalcompat.Options) { o.MaximumBufferedEventsBatch = 3 }

// pollQueue polls queue, of kind, for a workflow task of attempt.
func (h *handWorker) pollQueue(queue string, kind enumspb.TaskQueueKind, attempt int32) *workflowservice.PollWorkflowTaskQueueResponse {
	h.t.Helper()
	tq := &taskqueuepb.TaskQueue{Name: queue, Kind: kind}
	if kind == enumspb.TASK_QUEUE_KIND_STICKY {
		tq.NormalName = idleTaskQueue
	}
	wt, err := h.ws.PollWorkflowTaskQueue(h.ctx, &workflowservice.PollWorkflowTaskQueueRequest{
		Namespace: temporalcompat.Namespace, TaskQueue: tq, Identity: handIdentity,
	})
	if err != nil {
		h.t.Fatalf("poll %s: %v", queue, err)
	}
	if wt.GetAttempt() != attempt {
		h.t.Fatalf("polled attempt %d from %s, want %d", wt.GetAttempt(), queue, attempt)
	}
	return wt
}

// signals sends wfID n signals, one after the other.
func (h *handWorker) signals(wfID string, n int) {
	h.t.Helper()
	for i := range n {
		if err := h.signal(wfID, "s"); err != nil {
			h.t.Fatalf("signal %d: %v", i+1, err)
		}
	}
}

// withSignals is want, then n signals, then more.
func withSignals(want []enumspb.EventType, n int, more ...enumspb.EventType) []enumspb.EventType {
	out := slices.Clone(want)
	for range n {
		out = append(out, evSignaled)
	}
	return append(out, more...)
}

func requireTaskGone(t *testing.T, err error) {
	t.Helper()
	var notFound *serviceerror.NotFound
	if !errors.As(err, &notFound) || notFound.Message != "Workflow task not found." {
		t.Fatalf("the force-closed task's response: %v, want NotFound \"Workflow task not found.\"", err)
	}
}

func requireAttempt(t *testing.T, e *historypb.HistoryEvent, attempt int32) {
	t.Helper()
	if got := e.GetWorkflowTaskScheduledEventAttributes().GetAttempt(); got != attempt {
		t.Fatalf("event %d is attempt %d, want %d", e.GetEventId(), got, attempt)
	}
}

// TestBufferedSignalsForceCloseTheTask: as on a Temporal server
// (closeTransactionHandleBufferedEventsLimit), a signal that makes more wait
// for the next workflow task than the server buffers fails the task a
// worker has (FORCE_CLOSE_COMMAND) before the signal returns, and what
// waited is written after the failure; the next task is the transient
// attempt 2, and the worker's response finds nothing.
func TestBufferedSignalsForceCloseTheTask(t *testing.T) {
	t.Parallel()
	e := newEnvWith(t, bufferOf3, worker.Options{}, func(worker.Registry) {})
	h := newHandWorker(t, e)
	const wfID = "buffered-force-close"
	run := startWorkflow(t, e, client.StartWorkflowOptions{ID: wfID, TaskQueue: idleTaskQueue}, "buffered-workflow")
	terminateAtEnd(t, e, wfID, run.GetRunID())
	wt := h.poll(1)
	h.signals(wfID, 3)
	start := []enumspb.EventType{evStarted, evWTSched, evWTStarted}
	requireHistory(t, "3 signals wait", collectHistory(t, e.client, wfID, run.GetRunID()), start...)
	h.signals(wfID, 1)
	failed := append(slices.Clone(start), evWTFailed)
	events := collectHistory(t, e.client, wfID, run.GetRunID())
	requireHistory(t, "after the 4th signal", events, withSignals(failed, 4)...)
	requireForceClosed(t, events[3], 2, 3)
	requireTaskGone(t, h.complete(wt))
	next := h.poll(2)
	evs := next.GetHistory().GetEvents()
	requireHistory(t, "the next task", evs, withSignals(failed, 4, evWTSched, evWTStarted)...)
	if id := evs[8].GetEventId(); id != 9 {
		t.Fatalf("the transient task is scheduled at %d, want 9", id)
	}
	if err := h.complete(next, completeCommand(nil)); err != nil {
		t.Fatalf("complete the workflow: %v", err)
	}
	requireHistory(t, "at the end", collectHistory(t, e.client, wfID, run.GetRunID()),
		withSignals(failed, 4, evWTSched, evWTStarted, evWTDone, evClosed)...)
}

// TestBufferedSignalsForceCloseAStickyTask: as for any failure while the
// run is sticky (failWorkflowTask), the next task is attempt 1 on the
// normal queue, written after the signals.
func TestBufferedSignalsForceCloseAStickyTask(t *testing.T) {
	t.Parallel()
	e := newEnvWith(t, bufferOf3, worker.Options{}, func(worker.Registry) {})
	h := newHandWorker(t, e)
	const wfID, sticky = "buffered-sticky", "hand-sticky-buffered"
	run := startWorkflow(t, e, client.StartWorkflowOptions{ID: wfID, TaskQueue: idleTaskQueue}, "buffered-workflow")
	terminateAtEnd(t, e, wfID, run.GetRunID())
	h.completeSticky(h.poll(1), sticky, 10*time.Second)
	h.pollNothing(sticky, enumspb.TASK_QUEUE_KIND_STICKY) // the sticky worker is there
	h.signals(wfID, 1)
	wt := h.pollQueue(sticky, enumspb.TASK_QUEUE_KIND_STICKY, 1)
	h.signals(wfID, 4)
	events := collectHistory(t, e.client, wfID, run.GetRunID())
	requireHistory(t, "after the 4th signal", events, withSignals(
		[]enumspb.EventType{evStarted, evWTSched, evWTStarted, evWTDone, evSignaled, evWTSched, evWTStarted, evWTFailed}, 4, evWTSched)...)
	requireQueue(t, events[5], sticky, enumspb.TASK_QUEUE_KIND_STICKY)
	requireForceClosed(t, events[7], 6, 7)
	requireQueue(t, events[12], idleTaskQueue, enumspb.TASK_QUEUE_KIND_NORMAL)
	requireAttempt(t, events[12], 1)
	requireTaskGone(t, h.complete(wt))
	h.poll(1)
}

// TestBufferedSignalsForceCloseATransientTask: a transient task's failure
// has no event on a Temporal server (AddWorkflowTaskFailedEvent): only the
// signals are written, and the next attempt is transient too.
func TestBufferedSignalsForceCloseATransientTask(t *testing.T) {
	t.Parallel()
	e := newEnvWith(t, bufferOf3, worker.Options{}, func(worker.Registry) {})
	h := newHandWorker(t, e)
	const wfID = "buffered-transient"
	run := startWorkflow(t, e, client.StartWorkflowOptions{ID: wfID, TaskQueue: idleTaskQueue}, "buffered-workflow")
	terminateAtEnd(t, e, wfID, run.GetRunID())
	h.fail(h.poll(1))
	wt := h.poll(2)
	h.signals(wfID, 4)
	failed := []enumspb.EventType{evStarted, evWTSched, evWTStarted, evWTFailed}
	requireHistory(t, "after the 4th signal", collectHistory(t, e.client, wfID, run.GetRunID()), withSignals(failed, 4)...)
	requireTaskGone(t, h.complete(wt))
	evs := h.poll(3).GetHistory().GetEvents()
	requireHistory(t, "the next attempt", evs, withSignals(failed, 4, evWTSched, evWTStarted)...)
	if id := evs[8].GetEventId(); id != 9 {
		t.Fatalf("the transient task is scheduled at %d, want 9", id)
	}
}

// TestBufferedActivityOutcomesForceCloseTheTask: an activity's outcome
// waits for the next task as two events, its started and its close event,
// which a Temporal server buffers both.
func TestBufferedActivityOutcomesForceCloseTheTask(t *testing.T) {
	t.Parallel()
	e := newEnvWith(t, bufferOf3, worker.Options{}, func(worker.Registry) {})
	h := newHandWorker(t, e)
	const wfID = "buffered-activities"
	run := startWorkflow(t, e, client.StartWorkflowOptions{ID: wfID, TaskQueue: idleTaskQueue}, "buffered-workflow")
	terminateAtEnd(t, e, wfID, run.GetRunID())
	if err := h.complete(h.poll(1), scheduleActivityCommand("a1", nil), scheduleActivityCommand("a2", nil), scheduleActivityCommand("a3", nil)); err != nil {
		t.Fatalf("schedule the activities: %v", err)
	}
	at1, at2, at3 := h.pollActivity(1), h.pollActivity(1), h.pollActivity(1)
	h.completeActivity(at1.GetTaskToken())
	wt := h.poll(1) // the first outcome's task
	h.completeActivity(at2.GetTaskToken())
	before := []enumspb.EventType{evStarted, evWTSched, evWTStarted, evWTDone, evATSched, evATSched, evATSched,
		evATStarted, evATDone, evWTSched, evWTStarted}
	time.Sleep(500 * time.Millisecond) // more than a tick: two events may wait
	requireHistory(t, "one outcome waits", collectHistory(t, e.client, wfID, run.GetRunID()), before...)
	h.completeActivity(at3.GetTaskToken())
	want := append(slices.Clone(before), evWTFailed, evATStarted, evATDone, evATStarted, evATDone)
	waitForCondition(t, "the task fails", 5*time.Second, func() (bool, error) {
		return len(collectHistory(t, e.client, wfID, run.GetRunID())) == len(want), nil
	})
	events := collectHistory(t, e.client, wfID, run.GetRunID())
	requireHistory(t, "after the second outcome", events, want...)
	requireForceClosed(t, events[11], 10, 11)
	requireTaskGone(t, h.complete(wt))
}

// TestBufferedForceCloseOfATransientTaskReplays: the attempt after a
// transient task's force close, which its events do not give, survives a
// restart: the restarted run goes on after the attempt that was out
// (attempt 3), as it does after any transient attempt.
func TestBufferedForceCloseOfATransientTaskReplays(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	e := newEnvIn(t, dir, bufferOf3, worker.Options{}, func(worker.Registry) {})
	h := newHandWorker(t, e)
	const wfID = "buffered-transient-replay"
	run := startWorkflow(t, e, client.StartWorkflowOptions{ID: wfID, TaskQueue: idleTaskQueue}, "buffered-workflow")
	h.fail(h.poll(1))
	h.poll(2)
	h.signals(wfID, 4)
	h.poll(3)
	e.stop()

	e = newEnvIn(t, dir, bufferOf3, worker.Options{}, func(worker.Registry) {})
	terminateAtEnd(t, e, wfID, run.GetRunID())
	h = newHandWorker(t, e)
	evs := h.poll(4).GetHistory().GetEvents()
	requireHistory(t, "after the restart", evs, withSignals([]enumspb.EventType{evStarted, evWTSched, evWTStarted, evWTFailed}, 4, evWTSched, evWTStarted)...)
	requireAttempt(t, evs[8], 4)
}

// TestBufferedTimerFireLetsItsIDStartAgain: a timer that fires while a
// worker has the task is gone at once on a Temporal server, its TimerFired
// buffered (AddTimerFiredEvent): a StartTimer with its ID starts a new
// timer, and the old fire, written after it, ends the old timer only.
func TestBufferedTimerFireLetsItsIDStartAgain(t *testing.T) {
	t.Parallel()
	e := newEnv(t, func(worker.Registry) {})
	h := newHandWorker(t, e)
	const wfID = "buffered-timer-id-again"
	run := startWorkflow(t, e, client.StartWorkflowOptions{ID: wfID, TaskQueue: idleTaskQueue}, "buffered-workflow")
	terminateAtEnd(t, e, wfID, run.GetRunID())
	timer := func(d time.Duration) *commandpb.Command {
		c := startTimerCommand("t1")
		c.GetStartTimerCommandAttributes().StartToFireTimeout = durationpb.New(d)
		return c
	}
	if err := h.complete(h.poll(1), timer(300*time.Millisecond)); err != nil {
		t.Fatalf("start the timer: %v", err)
	}
	h.signals(wfID, 1)
	wt := h.poll(1)
	time.Sleep(time.Second) // the timer fires while the worker has the task
	if err := h.complete(wt, timer(2*time.Second)); err != nil {
		t.Fatalf("start the timer again: %v", err)
	}
	if err := h.complete(h.poll(1)); err != nil {
		t.Fatalf("complete the task with the first fire: %v", err)
	}
	want := []enumspb.EventType{evStarted, evWTSched, evWTStarted, evWTDone, evTimer, evSignaled, evWTSched, evWTStarted, evWTDone,
		evTimer, evFired, evWTSched, evWTStarted, evWTDone, evFired, evWTSched}
	waitForCondition(t, "the second timer fires", 5*time.Second, func() (bool, error) {
		return len(collectHistory(t, e.client, wfID, run.GetRunID())) >= len(want), nil
	})
	events := collectHistory(t, e.client, wfID, run.GetRunID())
	requireHistory(t, "after the second fire", events, want...)
	for i, started := range map[int]int64{10: 5, 14: 10} {
		if got := events[i].GetTimerFiredEventAttributes().GetStartedEventId(); got != started {
			t.Fatalf("TimerFired %d ends the timer started at %d, want %d", events[i].GetEventId(), got, started)
		}
	}
}
