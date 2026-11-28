package temporalcompat_test

import (
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	commandpb "go.temporal.io/api/command/v1"
	enumspb "go.temporal.io/api/enums/v1"
	failurepb "go.temporal.io/api/failure/v1"
	historypb "go.temporal.io/api/history/v1"
	taskqueuepb "go.temporal.io/api/taskqueue/v1"
	"go.temporal.io/api/workflowservice/v1"
	"go.temporal.io/sdk/client"
	"go.temporal.io/sdk/worker"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/durationpb"

	"github.com/i2y/romancy/temporalcompat"
)

// compact is a history as "1 WorkflowExecutionStarted, 2 ...".
func compact(events []*historypb.HistoryEvent) string {
	parts := make([]string, 0, len(events))
	for _, e := range events {
		parts = append(parts, fmt.Sprintf("%d %s", e.GetEventId(), strings.TrimPrefix(e.GetEventType().String(), "EVENT_TYPE_")))
	}
	return strings.Join(parts, ", ")
}

func requireHistory(t *testing.T, what string, events []*historypb.HistoryEvent, want ...enumspb.EventType) {
	t.Helper()
	got := make([]enumspb.EventType, 0, len(events))
	for i, e := range events {
		got = append(got, e.GetEventType())
		if e.GetEventId() != int64(i+1) && events[0].GetEventId() == 1 {
			t.Fatalf("%s: event %d has ID %d: %s", what, i+1, e.GetEventId(), compact(events))
		}
	}
	if !slices.Equal(got, want) {
		t.Fatalf("%s: %s, want %v", what, compact(events), want)
	}
}

func (h *handWorker) fail(wt *workflowservice.PollWorkflowTaskQueueResponse) {
	h.t.Helper()
	if _, err := h.ws.RespondWorkflowTaskFailed(h.ctx, &workflowservice.RespondWorkflowTaskFailedRequest{
		Namespace: temporalcompat.Namespace, TaskToken: wt.GetTaskToken(), Identity: handIdentity,
		Cause:   enumspb.WORKFLOW_TASK_FAILED_CAUSE_WORKFLOW_WORKER_UNHANDLED_FAILURE,
		Failure: &failurepb.Failure{Message: "workflow panic"},
	}); err != nil {
		h.t.Fatalf("fail the workflow task: %v", err)
	}
}

func (h *handWorker) completeActivity(token []byte) {
	h.t.Helper()
	if _, err := h.ws.RespondActivityTaskCompleted(h.ctx, &workflowservice.RespondActivityTaskCompletedRequest{
		Namespace: temporalcompat.Namespace, TaskToken: token, Identity: handIdentity,
	}); err != nil {
		h.t.Fatalf("complete the activity: %v", err)
	}
}

func requireHistorySize(t *testing.T, started *historypb.HistoryEvent, before []*historypb.HistoryEvent) {
	t.Helper()
	if got, want := started.GetWorkflowTaskStartedEventAttributes().GetHistorySizeBytes(), historyBytes(before); got != want {
		t.Fatalf("started event %d: HistorySizeBytes %d, want %d (events %d to %d)",
			started.GetEventId(), got, want, before[0].GetEventId(), before[len(before)-1].GetEventId())
	}
}

func terminateAtEnd(t *testing.T, e *env, wfID, runID string) {
	t.Cleanup(func() {
		ctx, cancel := rpcCtx(5 * time.Second)
		defer cancel()
		_ = e.client.TerminateWorkflow(ctx, wfID, runID, "test over")
	})
}

const (
	evStarted   = enumspb.EVENT_TYPE_WORKFLOW_EXECUTION_STARTED
	evSignaled  = enumspb.EVENT_TYPE_WORKFLOW_EXECUTION_SIGNALED
	evWTSched   = enumspb.EVENT_TYPE_WORKFLOW_TASK_SCHEDULED
	evWTStarted = enumspb.EVENT_TYPE_WORKFLOW_TASK_STARTED
	evWTDone    = enumspb.EVENT_TYPE_WORKFLOW_TASK_COMPLETED
	evWTFailed  = enumspb.EVENT_TYPE_WORKFLOW_TASK_FAILED
	evWTTimeout = enumspb.EVENT_TYPE_WORKFLOW_TASK_TIMED_OUT
	evATSched   = enumspb.EVENT_TYPE_ACTIVITY_TASK_SCHEDULED
	evATStarted = enumspb.EVENT_TYPE_ACTIVITY_TASK_STARTED
	evATDone    = enumspb.EVENT_TYPE_ACTIVITY_TASK_COMPLETED
	evTimer     = enumspb.EVENT_TYPE_TIMER_STARTED
	evFired     = enumspb.EVENT_TYPE_TIMER_FIRED
	evClosed    = enumspb.EVENT_TYPE_WORKFLOW_EXECUTION_COMPLETED
)

// TestLateSignalGoesIntoQueuedTask: as on a Temporal server, which
// schedules the first workflow task when the run starts, a signal sent
// before a worker takes the task is written between its scheduled and
// started events, and the worker gets it with the task.
func TestLateSignalGoesIntoQueuedTask(t *testing.T) {
	t.Parallel()
	e := newEnv(t, func(worker.Registry) {})
	h := newHandWorker(t, e)
	const wfID = "late-signal"
	run := startWorkflow(t, e, client.StartWorkflowOptions{ID: wfID, TaskQueue: idleTaskQueue}, "late-workflow")
	terminateAtEnd(t, e, wfID, run.GetRunID())
	if err := h.signal(wfID, "s"); err != nil {
		t.Fatalf("signal: %v", err)
	}
	wt := h.poll(1)
	events := wt.GetHistory().GetEvents()
	requireHistory(t, "the task", events, evStarted, evWTSched, evSignaled, evWTStarted)
	if wt.GetStartedEventId() != 4 {
		t.Fatalf("StartedEventId %d, want 4", wt.GetStartedEventId())
	}
	requireHistorySize(t, events[3], events[:3])
	if err := h.complete(wt); err != nil {
		t.Fatalf("complete: %v", err)
	}
	requireHistory(t, "the history", collectHistory(t, e.client, wfID, run.GetRunID()),
		evStarted, evWTSched, evSignaled, evWTStarted, evWTDone)
}

// TestLateSignalShowsBeforeTheTaskStarts: the signal is in the history as
// soon as it comes, before any worker takes the task, as on a Temporal
// server.
func TestLateSignalShowsBeforeTheTaskStarts(t *testing.T) {
	t.Parallel()
	e := newEnv(t, func(worker.Registry) {})
	h := newHandWorker(t, e)
	const wfID = "late-signal-shows"
	run := startWorkflow(t, e, client.StartWorkflowOptions{ID: wfID, TaskQueue: idleTaskQueue}, "late-workflow")
	terminateAtEnd(t, e, wfID, run.GetRunID())
	waitForCondition(t, "the first task is scheduled", 5*time.Second, func() (bool, error) {
		return len(collectHistory(t, e.client, wfID, run.GetRunID())) == 2, nil
	})
	if err := h.signal(wfID, "s"); err != nil {
		t.Fatalf("signal: %v", err)
	}
	waitForCondition(t, "the signal shows", 5*time.Second, func() (bool, error) {
		return len(collectHistory(t, e.client, wfID, run.GetRunID())) == 3, nil
	})
	requireHistory(t, "before the task starts", collectHistory(t, e.client, wfID, run.GetRunID()), evStarted, evWTSched, evSignaled)
	if got := describeWorkflow(t, e.client, wfID, run.GetRunID()).RawResponse.GetWorkflowExecutionInfo().GetHistoryLength(); got != 3 {
		t.Fatalf("HistoryLength %d, want 3", got)
	}
	wt := h.poll(1)
	requireHistory(t, "the task", wt.GetHistory().GetEvents(), evStarted, evWTSched, evSignaled, evWTStarted)
}

// TestSignalWithStartThenLateSignal: SignalWithStart's signal comes before
// the first task's scheduled event, a later one after it.
func TestSignalWithStartThenLateSignal(t *testing.T) {
	t.Parallel()
	e := newEnv(t, func(worker.Registry) {})
	h := newHandWorker(t, e)
	const wfID = "late-signal-with-start"
	ctx, cancel := rpcCtx(5 * time.Second)
	defer cancel()
	run, err := e.client.SignalWithStartWorkflow(ctx, wfID, "first", nil, client.StartWorkflowOptions{TaskQueue: idleTaskQueue}, "late-workflow")
	if err != nil {
		t.Fatalf("signal with start: %v", err)
	}
	terminateAtEnd(t, e, wfID, run.GetRunID())
	if err := h.signal(wfID, "second"); err != nil {
		t.Fatalf("signal: %v", err)
	}
	wt := h.poll(1)
	events := wt.GetHistory().GetEvents()
	requireHistory(t, "the task", events, evStarted, evSignaled, evWTSched, evSignaled, evWTStarted)
	if a, b := events[1].GetWorkflowExecutionSignaledEventAttributes().GetSignalName(), events[3].GetWorkflowExecutionSignaledEventAttributes().GetSignalName(); a != "first" || b != "second" {
		t.Fatalf("signals %q and %q, want first and second", a, b)
	}
}

// TestRetryWithLateInputIsAttemptOne is the Temporal server's
// TestTransientWorkflowTaskTimeout: a signal that comes while a retry
// waits for a worker makes it a normal attempt 1 whose scheduled event
// follows the signal; when that one times out, the next is attempt 2. As
// on a Temporal server (AddWorkflowTaskStartedEvent), the scheduled event
// is written at the start and names the queue the worker polled, the task
// keeps the retry's scheduled time, and the history size leaves out the
// new scheduled event.
func TestRetryWithLateInputIsAttemptOne(t *testing.T) {
	t.Parallel()
	e := newEnv(t, func(worker.Registry) {})
	h := newHandWorker(t, e)
	const wfID = "late-retry"
	run := startWorkflow(t, e, client.StartWorkflowOptions{ID: wfID, TaskQueue: idleTaskQueue, WorkflowTaskTimeout: 2 * time.Second}, "late-workflow")
	terminateAtEnd(t, e, wfID, run.GetRunID())
	h.fail(h.poll(1))
	if err := h.signal(wfID, "signalA"); err != nil {
		t.Fatalf("signal: %v", err)
	}
	wt := h.poll(1) // dropped: it times out
	events := wt.GetHistory().GetEvents()
	requireHistory(t, "the task after the signal", events,
		evStarted, evWTSched, evWTStarted, evWTFailed, evSignaled, evWTSched, evWTStarted)
	sched := events[5].GetWorkflowTaskScheduledEventAttributes()
	if sched.GetAttempt() != 1 {
		t.Fatalf("scheduled attempt %d, want 1", sched.GetAttempt())
	}
	if want := (&taskqueuepb.TaskQueue{Name: idleTaskQueue, Kind: enumspb.TASK_QUEUE_KIND_NORMAL}); !proto.Equal(sched.GetTaskQueue(), want) {
		t.Fatalf("scheduled on %v, want %v", sched.GetTaskQueue(), want)
	}
	signaled, schedAt, startedAt := events[4].GetEventTime().AsTime(), events[5].GetEventTime().AsTime(), events[6].GetEventTime().AsTime()
	if !schedAt.Equal(startedAt) || schedAt.Before(signaled) {
		t.Fatalf("scheduled at %v and started at %v after the signal at %v: want both at the start", schedAt, startedAt, signaled)
	}
	if st := wt.GetScheduledTime().AsTime(); !st.Before(signaled) {
		t.Fatalf("ScheduledTime %v, want the retry's, before the signal at %v", st, signaled)
	}
	requireHistorySize(t, events[6], events[:5])
	wt = h.poll(2)
	if err := h.complete(wt, completeCommand(nil)); err != nil {
		t.Fatalf("complete: %v", err)
	}
	requireHistory(t, "the history", collectHistory(t, e.client, wfID, run.GetRunID()),
		evStarted, evWTSched, evWTStarted, evWTFailed, evSignaled, evWTSched, evWTStarted, evWTTimeout,
		evWTSched, evWTStarted, evWTDone, evClosed)
}

// TestInputsDuringAFailingTaskMakeAttemptOne: as on a Temporal server, a
// signal that came while a task ran makes the task after its failure a
// normal attempt 1, after the signal.
func TestInputsDuringAFailingTaskMakeAttemptOne(t *testing.T) {
	t.Parallel()
	e := newEnv(t, func(worker.Registry) {})
	h := newHandWorker(t, e)
	const wfID = "late-failing"
	run := startWorkflow(t, e, client.StartWorkflowOptions{ID: wfID, TaskQueue: idleTaskQueue}, "late-workflow")
	terminateAtEnd(t, e, wfID, run.GetRunID())
	wt := h.poll(1)
	if err := h.signal(wfID, "s"); err != nil {
		t.Fatalf("signal: %v", err)
	}
	h.fail(wt)
	wt = h.poll(1)
	requireHistory(t, "the task after the failure", wt.GetHistory().GetEvents(),
		evStarted, evWTSched, evWTStarted, evWTFailed, evSignaled, evWTSched, evWTStarted)
}

// TestActivityCompletingWhileTaskQueued: an activity that completes while
// the task another one's completion scheduled waits for a worker is in
// that task, after its scheduled event.
func TestActivityCompletingWhileTaskQueued(t *testing.T) {
	t.Parallel()
	e := newEnv(t, func(worker.Registry) {})
	h := newHandWorker(t, e)
	const wfID = "late-activity"
	run := startWorkflow(t, e, client.StartWorkflowOptions{ID: wfID, TaskQueue: idleTaskQueue}, "late-workflow")
	terminateAtEnd(t, e, wfID, run.GetRunID())
	if err := h.complete(h.poll(1), scheduleActivityCommand("a", nil), scheduleActivityCommand("b", nil)); err != nil {
		t.Fatalf("complete: %v", err)
	}
	first, second := h.pollActivity(1), h.pollActivity(1)
	h.completeActivity(first.GetTaskToken())
	waitForCondition(t, "a workflow task is scheduled", 5*time.Second, func() (bool, error) {
		return describeWorkflow(t, e.client, wfID, run.GetRunID()).RawResponse.GetPendingWorkflowTask() != nil, nil
	})
	h.completeActivity(second.GetTaskToken())
	wt := h.poll(1)
	requireHistory(t, "the task", wt.GetHistory().GetEvents(),
		evStarted, evWTSched, evWTStarted, evWTDone, evATSched, evATSched,
		evATStarted, evATDone, evWTSched, evATStarted, evATDone, evWTStarted)
}

// TestTimerFiringWhileTaskQueued: a timer that fires while a task waits for
// a worker is in that task, after its scheduled event.
func TestTimerFiringWhileTaskQueued(t *testing.T) {
	t.Parallel()
	e := newEnv(t, func(worker.Registry) {})
	h := newHandWorker(t, e)
	const wfID = "late-timer"
	run := startWorkflow(t, e, client.StartWorkflowOptions{ID: wfID, TaskQueue: idleTaskQueue}, "late-workflow")
	terminateAtEnd(t, e, wfID, run.GetRunID())
	timer := &commandpb.Command{
		CommandType: enumspb.COMMAND_TYPE_START_TIMER,
		Attributes: &commandpb.Command_StartTimerCommandAttributes{StartTimerCommandAttributes: &commandpb.StartTimerCommandAttributes{
			TimerId: "t", StartToFireTimeout: durationpb.New(time.Second),
		}},
	}
	if err := h.complete(h.poll(1), timer); err != nil {
		t.Fatalf("complete: %v", err)
	}
	if err := h.signal(wfID, "s"); err != nil {
		t.Fatalf("signal: %v", err)
	}
	waitForCondition(t, "the timer fires", 5*time.Second, func() (bool, error) {
		return len(eventsOf(collectHistory(t, e.client, wfID, run.GetRunID()), evFired)) == 1, nil
	})
	wt := h.poll(1)
	requireHistory(t, "the task", wt.GetHistory().GetEvents(),
		evStarted, evWTSched, evWTStarted, evWTDone, evTimer, evSignaled, evWTSched, evFired, evWTStarted)
}

// TestTransientTaskSizeLeavesOutItsEvents: as on a Temporal server
// (getHistorySizeInfo), a retry's started event counts the history written
// before it, without the retry's own scheduled event, and its length up to
// that event: one short of the count limit suggests no continue-as-new.
func TestTransientTaskSizeLeavesOutItsEvents(t *testing.T) {
	t.Parallel()
	e := newEnvWith(t, func(o *temporalcompat.Options) { o.HistoryCountSuggestContinueAsNew = 6 }, worker.Options{}, func(worker.Registry) {})
	h := newHandWorker(t, e)
	const wfID = "late-transient-size"
	run := startWorkflow(t, e, client.StartWorkflowOptions{ID: wfID, TaskQueue: idleTaskQueue}, "late-workflow")
	terminateAtEnd(t, e, wfID, run.GetRunID())
	h.fail(h.poll(1))
	events := h.poll(2).GetHistory().GetEvents()
	requireHistory(t, "the retry", events, evStarted, evWTSched, evWTStarted, evWTFailed, evWTSched, evWTStarted)
	requireHistorySize(t, events[5], events[:4])
	if a := events[5].GetWorkflowTaskStartedEventAttributes(); a.GetSuggestContinueAsNew() {
		t.Fatalf("the retry suggests continue-as-new (%v) at 5 events, below the limit of 6", a.GetSuggestContinueAsNewReasons())
	}
}

// speculativeTask makes a hand worker's workflow idle and sends an update,
// which a Temporal server hands out in a speculative workflow task. The
// update's call returns when the test ends.
func speculativeTask(t *testing.T, e *env, h *handWorker, wfID string) string {
	t.Helper()
	run := startWorkflow(t, e, client.StartWorkflowOptions{ID: wfID, TaskQueue: idleTaskQueue}, "late-workflow")
	terminateAtEnd(t, e, wfID, run.GetRunID())
	if err := h.complete(h.poll(1)); err != nil {
		t.Fatalf("complete the first task: %v", err)
	}
	go func() { _ = h.update(wfID, "u") }()
	waitForCondition(t, "the update's task is pending", 5*time.Second, func() (bool, error) {
		return describeWorkflow(t, e.client, wfID, run.GetRunID()).RawResponse.GetPendingWorkflowTask() != nil, nil
	})
	return run.GetRunID()
}

// TestSpeculativeTaskStaysOutOfHistory: as on a Temporal server, a
// speculative task's events are in no history read until an input comes,
// which writes its scheduled event, before the input.
func TestSpeculativeTaskStaysOutOfHistory(t *testing.T) {
	t.Parallel()
	e := newEnv(t, func(worker.Registry) {})
	h := newHandWorker(t, e)
	const wfID = "late-speculative"
	runID := speculativeTask(t, e, h, wfID)
	idle := []enumspb.EventType{evStarted, evWTSched, evWTStarted, evWTDone}
	requireHistory(t, "with the speculative task", collectHistory(t, e.client, wfID, runID), idle...)
	if n := describeWorkflow(t, e.client, wfID, runID).RawResponse.GetWorkflowExecutionInfo().GetHistoryLength(); n != 4 {
		t.Fatalf("HistoryLength %d with the speculative task, want 4", n)
	}
	if err := h.signal(wfID, "s"); err != nil {
		t.Fatalf("signal: %v", err)
	}
	waitForCondition(t, "the signal converts the task", 5*time.Second, func() (bool, error) {
		return len(collectHistory(t, e.client, wfID, runID)) == 6, nil
	})
	requireHistory(t, "after the signal", collectHistory(t, e.client, wfID, runID), append(idle, evWTSched, evSignaled)...)
	wt := h.poll(1)
	requireHistory(t, "the task", wt.GetHistory().GetEvents(), append(idle, evWTSched, evSignaled, evWTStarted)...)
	if len(wt.GetMessages()) != 1 {
		t.Fatalf("the task delivers %d messages, want the update", len(wt.GetMessages()))
	}
}

// TestSpeculativeTaskTakenThenSignal: a speculative task that a worker has
// stays out of history reads until an input comes; then its scheduled and
// started events are written, and the input waits for the next task, as on
// a Temporal server.
func TestSpeculativeTaskTakenThenSignal(t *testing.T) {
	t.Parallel()
	e := newEnv(t, func(worker.Registry) {})
	h := newHandWorker(t, e)
	const wfID = "late-speculative-taken"
	runID := speculativeTask(t, e, h, wfID)
	idle := []enumspb.EventType{evStarted, evWTSched, evWTStarted, evWTDone}
	wt := h.poll(1)
	requireHistory(t, "the task", wt.GetHistory().GetEvents(), append(idle, evWTSched, evWTStarted)...)
	requireHistory(t, "with the task taken", collectHistory(t, e.client, wfID, runID), idle...)
	if err := h.signal(wfID, "s"); err != nil {
		t.Fatalf("signal: %v", err)
	}
	waitForCondition(t, "the signal converts the task", 5*time.Second, func() (bool, error) {
		return len(collectHistory(t, e.client, wfID, runID)) == 6, nil
	})
	requireHistory(t, "after the signal", collectHistory(t, e.client, wfID, runID), append(idle, evWTSched, evWTStarted)...)
}
