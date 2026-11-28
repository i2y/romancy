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
	historypb "go.temporal.io/api/history/v1"
	taskqueuepb "go.temporal.io/api/taskqueue/v1"
	"go.temporal.io/api/workflowservice/v1"
	"go.temporal.io/sdk/client"
	"go.temporal.io/sdk/temporal"
	"go.temporal.io/sdk/worker"
	"google.golang.org/protobuf/types/known/durationpb"

	"github.com/i2y/romancy/temporalcompat"
)

// handWorker completes workflow tasks on idleTaskQueue by hand, with
// commands the Go SDK would not send.
type handWorker struct {
	t   *testing.T
	ws  workflowservice.WorkflowServiceClient
	ctx context.Context
}

const handIdentity = "hand-worker"

func newHandWorker(t *testing.T, e *env) *handWorker {
	ctx, cancel := rpcCtx(30 * time.Second)
	t.Cleanup(cancel)
	return &handWorker{t: t, ws: e.client.WorkflowService(), ctx: ctx}
}

func (h *handWorker) poll(attempt int32) *workflowservice.PollWorkflowTaskQueueResponse {
	h.t.Helper()
	wt, err := h.ws.PollWorkflowTaskQueue(h.ctx, &workflowservice.PollWorkflowTaskQueueRequest{
		Namespace: temporalcompat.Namespace, TaskQueue: &taskqueuepb.TaskQueue{Name: idleTaskQueue}, Identity: handIdentity,
	})
	if err != nil {
		h.t.Fatalf("poll attempt %d: %v", attempt, err)
	}
	if wt.GetAttempt() != attempt {
		h.t.Fatalf("polled attempt %d, want %d", wt.GetAttempt(), attempt)
	}
	return wt
}

func (h *handWorker) complete(wt *workflowservice.PollWorkflowTaskQueueResponse, commands ...*commandpb.Command) error {
	_, err := h.ws.RespondWorkflowTaskCompleted(h.ctx, &workflowservice.RespondWorkflowTaskCompletedRequest{
		Namespace: temporalcompat.Namespace, TaskToken: wt.GetTaskToken(), Identity: handIdentity, Commands: commands,
	})
	return err
}

func scheduleActivityCommand(id string, input *commonpb.Payloads) *commandpb.Command {
	return &commandpb.Command{
		CommandType: enumspb.COMMAND_TYPE_SCHEDULE_ACTIVITY_TASK,
		Attributes: &commandpb.Command_ScheduleActivityTaskCommandAttributes{ScheduleActivityTaskCommandAttributes: &commandpb.ScheduleActivityTaskCommandAttributes{
			ActivityId: id, ActivityType: &commonpb.ActivityType{Name: "hand-activity"},
			TaskQueue: &taskqueuepb.TaskQueue{Name: idleTaskQueue}, Input: input,
			StartToCloseTimeout: durationpb.New(time.Hour),
		}},
	}
}

func completeCommand(result *commonpb.Payloads) *commandpb.Command {
	return &commandpb.Command{
		CommandType: enumspb.COMMAND_TYPE_COMPLETE_WORKFLOW_EXECUTION,
		Attributes: &commandpb.Command_CompleteWorkflowExecutionCommandAttributes{CompleteWorkflowExecutionCommandAttributes: &commandpb.CompleteWorkflowExecutionCommandAttributes{
			Result: result,
		}},
	}
}

func startTimerCommand(id string) *commandpb.Command {
	return &commandpb.Command{
		CommandType: enumspb.COMMAND_TYPE_START_TIMER,
		Attributes: &commandpb.Command_StartTimerCommandAttributes{StartTimerCommandAttributes: &commandpb.StartTimerCommandAttributes{
			TimerId: id, StartToFireTimeout: durationpb.New(time.Hour),
		}},
	}
}

// requireServerFailedTask checks a WorkflowTaskFailed event the server
// recorded for a refused command.
func requireServerFailedTask(t *testing.T, e *historypb.HistoryEvent, cause enumspb.WorkflowTaskFailedCause, msg string) {
	t.Helper()
	a := e.GetWorkflowTaskFailedEventAttributes()
	f := a.GetFailure()
	if a == nil || a.GetCause() != cause || f.GetMessage() != msg || f.GetServerFailureInfo() == nil ||
		f.GetServerFailureInfo().GetNonRetryable() || f.GetSource() != "" || a.GetIdentity() != handIdentity {
		t.Fatalf("event %d = %v, want WorkflowTaskFailed %v with the server failure %q", e.GetEventId(), e, cause, msg)
	}
}

func requireTerminatedBy(t *testing.T, e *historypb.HistoryEvent, reason string) {
	t.Helper()
	a := e.GetWorkflowExecutionTerminatedEventAttributes()
	if a == nil || a.GetReason() != reason || a.GetIdentity() != "history-service" || a.GetDetails() != nil {
		t.Fatalf("event %d = %v, want WorkflowExecutionTerminated by history-service with reason %q", e.GetEventId(), e, reason)
	}
}

// TestCommandOverSizeLimitTerminates sends a command whose payload is over
// the blob size limit: as on a Temporal server the worker hears
// InvalidArgument, the task fails with the server's failure, and the
// workflow is terminated in the same batch, after the signal that came
// while the task ran.
func TestCommandOverSizeLimitTerminates(t *testing.T) {
	t.Parallel()
	e := newLimitEnv(t, func(worker.Registry) {})
	h := newHandWorker(t, e)
	run := startWorkflow(t, e, client.StartWorkflowOptions{ID: "command-over-size", TaskQueue: idleTaskQueue}, "command-over-size-workflow")
	wt := h.poll(1)
	if err := e.client.SignalWorkflow(h.ctx, run.GetID(), "", "while-the-task-runs", "hello"); err != nil {
		t.Fatalf("signal: %v", err)
	}
	time.Sleep(200 * time.Millisecond) // the signal reaches the run's inbox

	const want = "BadScheduleActivityAttributes: ScheduleActivityTaskCommandAttributes.Input exceeds size limit."
	requireInvalidArgumentMessage(t, "oversized activity input", h.complete(wt, scheduleActivityCommand("big", oversizedPayloads(t))), want)

	var terminated *temporal.TerminatedError
	if err := getWorkflowResult(t, run, nil); !errors.As(err, &terminated) {
		t.Fatalf("workflow result: %v, want terminated", err)
	}
	events := collectHistory(t, e.client, run.GetID(), run.GetRunID())
	if len(events) < 4 {
		t.Fatalf("history has %d events", len(events))
	}
	tail := events[len(events)-3:]
	requireServerFailedTask(t, tail[0], enumspb.WORKFLOW_TASK_FAILED_CAUSE_BAD_SCHEDULE_ACTIVITY_ATTRIBUTES, want)
	if s := tail[1].GetWorkflowExecutionSignaledEventAttributes(); s == nil || s.GetSignalName() != "while-the-task-runs" {
		t.Fatalf("event %d = %v, want the signal that came while the task ran", tail[1].GetEventId(), tail[1])
	}
	requireTerminatedBy(t, tail[2], want)
	for _, ev := range events {
		if ev.GetActivityTaskScheduledEventAttributes() != nil {
			t.Fatalf("event %d schedules the refused activity", ev.GetEventId())
		}
	}
	if st := describeWorkflow(t, e.client, run.GetID(), run.GetRunID()).Status; st != enumspb.WORKFLOW_EXECUTION_STATUS_TERMINATED {
		t.Fatalf("status = %v, want terminated", st)
	}
}

// TestClosingCommandOverSizeLimitWithNewEvents: a command that closes the
// workflow is first checked against what came while the task ran, so a
// close over the size limit with a signal waiting fails the task with
// UNHANDLED_COMMAND, and a new task delivers the signal.
func TestClosingCommandOverSizeLimitWithNewEvents(t *testing.T) {
	t.Parallel()
	e := newLimitEnv(t, func(worker.Registry) {})
	h := newHandWorker(t, e)
	run := startWorkflow(t, e, client.StartWorkflowOptions{ID: "closing-over-size", TaskQueue: idleTaskQueue}, "closing-over-size-workflow")
	wt := h.poll(1)
	if err := e.client.SignalWorkflow(h.ctx, run.GetID(), "", "while-the-task-runs", "hello"); err != nil {
		t.Fatalf("signal: %v", err)
	}
	time.Sleep(200 * time.Millisecond)
	requireInvalidArgumentMessage(t, "oversized result with a signal waiting", h.complete(wt, completeCommand(oversizedPayloads(t))), "UnhandledCommand")

	next := h.poll(1)
	signaled := false
	for _, ev := range next.GetHistory().GetEvents() {
		if ev.GetWorkflowExecutionSignaledEventAttributes() != nil {
			signaled = true
		}
	}
	if !signaled {
		t.Fatalf("the next task has no signal: %v", next.GetHistory().GetEvents())
	}
	if err := h.complete(next, completeCommand(nil)); err != nil {
		t.Fatalf("complete: %v", err)
	}
	if err := getWorkflowResult(t, run, nil); err != nil {
		t.Fatalf("workflow result: %v", err)
	}
	failed := 0
	for _, ev := range collectHistory(t, e.client, run.GetID(), run.GetRunID()) {
		if a := ev.GetWorkflowTaskFailedEventAttributes(); a != nil {
			failed++
			requireServerFailedTask(t, ev, enumspb.WORKFLOW_TASK_FAILED_CAUSE_UNHANDLED_COMMAND, "UnhandledCommand")
		}
	}
	if failed != 1 {
		t.Fatalf("workflow task failed events = %d, want 1", failed)
	}
}

// TestPendingActivitiesLimit: a task that would schedule more activities
// than the per-workflow limit fails, counting those scheduled before.
func TestPendingActivitiesLimit(t *testing.T) {
	t.Parallel()
	e := newEnvWith(t, func(o *temporalcompat.Options) { o.NumPendingActivitiesLimit = 2 }, worker.Options{}, func(worker.Registry) {})
	h := newHandWorker(t, e)
	run := startWorkflow(t, e, client.StartWorkflowOptions{
		ID: "pending-activities-limit", TaskQueue: idleTaskQueue, WorkflowTaskTimeout: time.Second,
	}, "pending-activities-limit-workflow")

	const want = "PendingActivitiesLimitExceeded: the number of pending activities, 2, has reached the per-workflow limit of 2"
	requireInvalidArgumentMessage(t, "three activities", h.complete(h.poll(1),
		scheduleActivityCommand("a1", nil), scheduleActivityCommand("a2", nil), scheduleActivityCommand("a3", nil)), want)
	if err := h.complete(h.poll(2), scheduleActivityCommand("a1", nil), scheduleActivityCommand("a2", nil)); err != nil {
		t.Fatalf("two activities: %v", err)
	}
	if err := e.client.SignalWorkflow(h.ctx, run.GetID(), "", "more", nil); err != nil {
		t.Fatalf("signal: %v", err)
	}
	requireInvalidArgumentMessage(t, "one more activity", h.complete(h.poll(1), scheduleActivityCommand("a3", nil)), want)

	var failed []*historypb.HistoryEvent
	for _, ev := range collectHistory(t, e.client, run.GetID(), run.GetRunID()) {
		if ev.GetWorkflowTaskFailedEventAttributes() != nil {
			failed = append(failed, ev)
		}
	}
	if len(failed) != 2 {
		t.Fatalf("workflow task failed events = %d, want 2", len(failed))
	}
	for _, ev := range failed {
		requireServerFailedTask(t, ev, enumspb.WORKFLOW_TASK_FAILED_CAUSE_PENDING_ACTIVITIES_LIMIT_EXCEEDED, want)
	}
	if err := e.client.TerminateWorkflow(h.ctx, run.GetID(), "", "done"); err != nil {
		t.Fatalf("terminate: %v", err)
	}
}

// TestInvalidCommandSequence: a command after one that closes the
// workflow is refused outright, as by the server's
// ValidateCommandSequence: InvalidArgument, nothing recorded, and the task
// times out.
func TestInvalidCommandSequence(t *testing.T) {
	t.Parallel()
	e := newEnv(t, func(worker.Registry) {})
	h := newHandWorker(t, e)
	run := startWorkflow(t, e, client.StartWorkflowOptions{
		ID: "invalid-command-sequence", TaskQueue: idleTaskQueue, WorkflowTaskTimeout: time.Second,
	}, "invalid-command-sequence-workflow")
	first := h.poll(1)
	polledAt := time.Now()
	requireInvalidArgumentMessage(t, "close, then a timer", h.complete(first, completeCommand(nil), startTimerCommand("late")),
		"invalid command sequence: [CompleteWorkflowExecution, StartTimer], command CompleteWorkflowExecution must be the last command.")
	second := h.poll(2)
	if waited := time.Since(polledAt); waited < 900*time.Millisecond {
		t.Fatalf("attempt 2 went out %v after attempt 1 started, want its timeout (1s)", waited)
	}
	if err := h.complete(second, completeCommand(nil)); err != nil {
		t.Fatalf("complete: %v", err)
	}
	if err := getWorkflowResult(t, run, nil); err != nil {
		t.Fatalf("workflow result: %v", err)
	}
	events := collectHistory(t, e.client, run.GetID(), run.GetRunID())
	types := make([]string, 0, len(events))
	for _, ev := range events {
		types = append(types, ev.GetEventType().String())
	}
	want := "WorkflowExecutionStarted WorkflowTaskScheduled WorkflowTaskStarted WorkflowTaskTimedOut " +
		"WorkflowTaskScheduled WorkflowTaskStarted WorkflowTaskCompleted WorkflowExecutionCompleted"
	if got := strings.Join(types, " "); got != want {
		t.Fatalf("history = %s, want %s", got, want)
	}
}

// TestSearchAttributeValueOverLimit: a search attribute value over the
// server's 2 KiB limit refuses a start, and terminates a workflow that
// upserts it.
func TestSearchAttributeValueOverLimit(t *testing.T) {
	t.Parallel()
	e := newEnv(t, func(worker.Registry) {})
	h := newHandWorker(t, e)
	big := &commonpb.Payload{
		Metadata: map[string][]byte{"encoding": []byte("json/plain"), "type": []byte("Keyword")},
		Data:     []byte(`"` + strings.Repeat("k", 2047) + `"`),
	}
	const want = "search attribute CustomKeywordField value size 2049 exceeds size limit 2048"
	_, err := h.ws.StartWorkflowExecution(h.ctx, &workflowservice.StartWorkflowExecutionRequest{
		Namespace: temporalcompat.Namespace, WorkflowId: "search-attribute-start", WorkflowType: &commonpb.WorkflowType{Name: "sa-workflow"},
		TaskQueue: &taskqueuepb.TaskQueue{Name: idleTaskQueue}, RequestId: "search-attribute-start",
		SearchAttributes: &commonpb.SearchAttributes{IndexedFields: map[string]*commonpb.Payload{"CustomKeywordField": big}},
	})
	requireInvalidArgumentMessage(t, "start", err, want)

	run := startWorkflow(t, e, client.StartWorkflowOptions{ID: "search-attribute-upsert", TaskQueue: idleTaskQueue}, "sa-workflow")
	upsert := &commandpb.Command{
		CommandType: enumspb.COMMAND_TYPE_UPSERT_WORKFLOW_SEARCH_ATTRIBUTES,
		Attributes: &commandpb.Command_UpsertWorkflowSearchAttributesCommandAttributes{UpsertWorkflowSearchAttributesCommandAttributes: &commandpb.UpsertWorkflowSearchAttributesCommandAttributes{
			SearchAttributes: &commonpb.SearchAttributes{IndexedFields: map[string]*commonpb.Payload{"CustomKeywordField": big}},
		}},
	}
	requireInvalidArgumentMessage(t, "upsert", h.complete(h.poll(1), upsert), "BadSearchAttributes: "+want)
	events := collectHistory(t, e.client, run.GetID(), run.GetRunID())
	requireServerFailedTask(t, events[len(events)-2], enumspb.WORKFLOW_TASK_FAILED_CAUSE_BAD_SEARCH_ATTRIBUTES, "BadSearchAttributes: "+want)
	requireTerminatedBy(t, events[len(events)-1], "BadSearchAttributes: "+want)
}
