package temporalcompat_test

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/dgryski/go-farm"
	commandpb "go.temporal.io/api/command/v1"
	commonpb "go.temporal.io/api/common/v1"
	enumspb "go.temporal.io/api/enums/v1"
	failurepb "go.temporal.io/api/failure/v1"
	historypb "go.temporal.io/api/history/v1"
	"go.temporal.io/api/serviceerror"
	taskqueuepb "go.temporal.io/api/taskqueue/v1"
	"go.temporal.io/api/workflowservice/v1"
	"go.temporal.io/sdk/client"
	"go.temporal.io/sdk/worker"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/durationpb"

	"github.com/i2y/romancy/temporalcompat"
)

// TestRefusedCommands completes a workflow task with a command a Temporal
// server refuses, one row per command type: the worker hears
// InvalidArgument with the server's message, and the WorkflowTaskFailed
// event carries the server's cause and server failure.
func TestRefusedCommands(t *testing.T) {
	t.Parallel()
	e := newEnv(t, func(worker.Registry) {})
	h := newHandWorker(t, e)

	long := strings.Repeat("x", 1001)
	rows := []struct {
		name  string
		cmd   *commandpb.Command
		cause enumspb.WorkflowTaskFailedCause
		want  string
	}{
		{
			name:  "schedule activity without a type",
			cause: enumspb.WORKFLOW_TASK_FAILED_CAUSE_BAD_SCHEDULE_ACTIVITY_ATTRIBUTES,
			want:  "BadScheduleActivityAttributes: ActivityType is not set on ScheduleActivityTaskCommand. ActivityID=a1",
			cmd: &commandpb.Command{
				CommandType: enumspb.COMMAND_TYPE_SCHEDULE_ACTIVITY_TASK,
				Attributes: &commandpb.Command_ScheduleActivityTaskCommandAttributes{ScheduleActivityTaskCommandAttributes: &commandpb.ScheduleActivityTaskCommandAttributes{
					ActivityId: "a1", TaskQueue: &taskqueuepb.TaskQueue{Name: idleTaskQueue},
					StartToCloseTimeout: durationpb.New(time.Hour),
				}},
			},
		},
		{
			name:  "schedule activity without an ID",
			cause: enumspb.WORKFLOW_TASK_FAILED_CAUSE_BAD_SCHEDULE_ACTIVITY_ATTRIBUTES,
			want:  "BadScheduleActivityAttributes: ActivityId is not set on ScheduleActivityTaskCommand. ActivityType=hand-activity",
			cmd: &commandpb.Command{
				CommandType: enumspb.COMMAND_TYPE_SCHEDULE_ACTIVITY_TASK,
				Attributes: &commandpb.Command_ScheduleActivityTaskCommandAttributes{ScheduleActivityTaskCommandAttributes: &commandpb.ScheduleActivityTaskCommandAttributes{
					ActivityType: &commonpb.ActivityType{Name: "hand-activity"}, TaskQueue: &taskqueuepb.TaskQueue{Name: idleTaskQueue},
					StartToCloseTimeout: durationpb.New(time.Hour),
				}},
			},
		},
		{
			name:  "schedule activity without timeouts",
			cause: enumspb.WORKFLOW_TASK_FAILED_CAUSE_BAD_SCHEDULE_ACTIVITY_ATTRIBUTES,
			want:  "BadScheduleActivityAttributes: A valid StartToClose or ScheduleToCloseTimeout is not set on ScheduleActivityTaskCommand. ActivityId=a1 ActivityType=hand-activity",
			cmd: &commandpb.Command{
				CommandType: enumspb.COMMAND_TYPE_SCHEDULE_ACTIVITY_TASK,
				Attributes: &commandpb.Command_ScheduleActivityTaskCommandAttributes{ScheduleActivityTaskCommandAttributes: &commandpb.ScheduleActivityTaskCommandAttributes{
					ActivityId: "a1", ActivityType: &commonpb.ActivityType{Name: "hand-activity"},
					TaskQueue: &taskqueuepb.TaskQueue{Name: idleTaskQueue},
				}},
			},
		},
		{
			name:  "schedule activity ID over the length limit",
			cause: enumspb.WORKFLOW_TASK_FAILED_CAUSE_BAD_SCHEDULE_ACTIVITY_ATTRIBUTES,
			want:  "BadScheduleActivityAttributes: ActivityId on ScheduleActivityTaskCommand exceeds length limit. ActivityId=" + long + " ActivityType=hand-activity Length=1001 Limit=1000",
			cmd: &commandpb.Command{
				CommandType: enumspb.COMMAND_TYPE_SCHEDULE_ACTIVITY_TASK,
				Attributes: &commandpb.Command_ScheduleActivityTaskCommandAttributes{ScheduleActivityTaskCommandAttributes: &commandpb.ScheduleActivityTaskCommandAttributes{
					ActivityId: long, ActivityType: &commonpb.ActivityType{Name: "hand-activity"},
					TaskQueue: &taskqueuepb.TaskQueue{Name: idleTaskQueue}, StartToCloseTimeout: durationpb.New(time.Hour),
				}},
			},
		},
		{
			name:  "cancel activity without a scheduled event ID",
			cause: enumspb.WORKFLOW_TASK_FAILED_CAUSE_BAD_REQUEST_CANCEL_ACTIVITY_ATTRIBUTES,
			want:  "BadRequestCancelActivityAttributes: ScheduledEventId is not set on RequestCancelActivityTaskCommand.",
			cmd: &commandpb.Command{
				CommandType: enumspb.COMMAND_TYPE_REQUEST_CANCEL_ACTIVITY_TASK,
				Attributes:  &commandpb.Command_RequestCancelActivityTaskCommandAttributes{RequestCancelActivityTaskCommandAttributes: &commandpb.RequestCancelActivityTaskCommandAttributes{}},
			},
		},
		{
			name:  "cancel an unknown activity",
			cause: enumspb.WORKFLOW_TASK_FAILED_CAUSE_BAD_REQUEST_CANCEL_ACTIVITY_ATTRIBUTES,
			want:  "BadRequestCancelActivityAttributes: invalid history builder state for action: add-activitytask-cancel-requested-event, ScheduledEventID: 97",
			cmd: &commandpb.Command{
				CommandType: enumspb.COMMAND_TYPE_REQUEST_CANCEL_ACTIVITY_TASK,
				Attributes: &commandpb.Command_RequestCancelActivityTaskCommandAttributes{RequestCancelActivityTaskCommandAttributes: &commandpb.RequestCancelActivityTaskCommandAttributes{
					ScheduledEventId: 97,
				}},
			},
		},
		{
			name:  "start timer without an ID",
			cause: enumspb.WORKFLOW_TASK_FAILED_CAUSE_BAD_START_TIMER_ATTRIBUTES,
			want:  "BadStartTimerAttributes: TimerId is not set on StartTimerCommand.",
			cmd: &commandpb.Command{
				CommandType: enumspb.COMMAND_TYPE_START_TIMER,
				Attributes: &commandpb.Command_StartTimerCommandAttributes{StartTimerCommandAttributes: &commandpb.StartTimerCommandAttributes{
					StartToFireTimeout: durationpb.New(time.Hour),
				}},
			},
		},
		{
			name:  "cancel timer without an ID",
			cause: enumspb.WORKFLOW_TASK_FAILED_CAUSE_BAD_CANCEL_TIMER_ATTRIBUTES,
			want:  "BadCancelTimerAttributes: TimerId is not set on CancelTimerCommand.",
			cmd: &commandpb.Command{
				CommandType: enumspb.COMMAND_TYPE_CANCEL_TIMER,
				Attributes:  &commandpb.Command_CancelTimerCommandAttributes{CancelTimerCommandAttributes: &commandpb.CancelTimerCommandAttributes{}},
			},
		},
		{
			name:  "cancel an unknown timer",
			cause: enumspb.WORKFLOW_TASK_FAILED_CAUSE_BAD_CANCEL_TIMER_ATTRIBUTES,
			want:  "BadCancelTimerAttributes: invalid history builder state for action: add-timer-canceled-event, TimerID: no-such-timer",
			cmd: &commandpb.Command{
				CommandType: enumspb.COMMAND_TYPE_CANCEL_TIMER,
				Attributes: &commandpb.Command_CancelTimerCommandAttributes{CancelTimerCommandAttributes: &commandpb.CancelTimerCommandAttributes{
					TimerId: "no-such-timer",
				}},
			},
		},
		{
			name:  "record marker without a name",
			cause: enumspb.WORKFLOW_TASK_FAILED_CAUSE_BAD_RECORD_MARKER_ATTRIBUTES,
			want:  "BadRecordMarkerAttributes: MarkerName is not set on RecordMarkerCommand.",
			cmd: &commandpb.Command{
				CommandType: enumspb.COMMAND_TYPE_RECORD_MARKER,
				Attributes:  &commandpb.Command_RecordMarkerCommandAttributes{RecordMarkerCommandAttributes: &commandpb.RecordMarkerCommandAttributes{}},
			},
		},
		{
			name:  "complete without attributes",
			cause: enumspb.WORKFLOW_TASK_FAILED_CAUSE_BAD_COMPLETE_WORKFLOW_EXECUTION_ATTRIBUTES,
			want:  "BadCompleteWorkflowExecutionAttributes: CompleteWorkflowExecutionCommandAttributes is not set on CompleteWorkflowExecutionCommand.",
			cmd:   &commandpb.Command{CommandType: enumspb.COMMAND_TYPE_COMPLETE_WORKFLOW_EXECUTION},
		},
		{
			name:  "fail without a failure",
			cause: enumspb.WORKFLOW_TASK_FAILED_CAUSE_BAD_FAIL_WORKFLOW_EXECUTION_ATTRIBUTES,
			want:  "BadFailWorkflowExecutionAttributes: Failure is not set on FailWorkflowExecutionCommand.",
			cmd: &commandpb.Command{
				CommandType: enumspb.COMMAND_TYPE_FAIL_WORKFLOW_EXECUTION,
				Attributes:  &commandpb.Command_FailWorkflowExecutionCommandAttributes{FailWorkflowExecutionCommandAttributes: &commandpb.FailWorkflowExecutionCommandAttributes{}},
			},
		},
		{
			name:  "cancel workflow without attributes",
			cause: enumspb.WORKFLOW_TASK_FAILED_CAUSE_BAD_CANCEL_WORKFLOW_EXECUTION_ATTRIBUTES,
			want:  "BadCancelWorkflowExecutionAttributes: CancelWorkflowExecutionCommandAttributes is not set on CancelWorkflowExecutionCommand.",
			cmd:   &commandpb.Command{CommandType: enumspb.COMMAND_TYPE_CANCEL_WORKFLOW_EXECUTION},
		},
		{
			name:  "modify properties without a memo",
			cause: enumspb.WORKFLOW_TASK_FAILED_CAUSE_BAD_MODIFY_WORKFLOW_PROPERTIES_ATTRIBUTES,
			want:  "BadModifyWorkflowPropertiesAttributes: UpsertedMemo is not set on ModifyWorkflowPropertiesCommand.",
			cmd: &commandpb.Command{
				CommandType: enumspb.COMMAND_TYPE_MODIFY_WORKFLOW_PROPERTIES,
				Attributes:  &commandpb.Command_ModifyWorkflowPropertiesCommandAttributes{ModifyWorkflowPropertiesCommandAttributes: &commandpb.ModifyWorkflowPropertiesCommandAttributes{}},
			},
		},
		{
			name:  "upsert without search attributes",
			cause: enumspb.WORKFLOW_TASK_FAILED_CAUSE_BAD_SEARCH_ATTRIBUTES,
			want:  "BadSearchAttributes: SearchAttributes is not set on UpsertWorkflowSearchAttributesCommand.",
			cmd: &commandpb.Command{
				CommandType: enumspb.COMMAND_TYPE_UPSERT_WORKFLOW_SEARCH_ATTRIBUTES,
				Attributes:  &commandpb.Command_UpsertWorkflowSearchAttributesCommandAttributes{UpsertWorkflowSearchAttributesCommandAttributes: &commandpb.UpsertWorkflowSearchAttributesCommandAttributes{}},
			},
		},
		{
			name:  "upsert without indexed fields",
			cause: enumspb.WORKFLOW_TASK_FAILED_CAUSE_BAD_SEARCH_ATTRIBUTES,
			want:  "BadSearchAttributes: IndexedFields is not set on UpsertWorkflowSearchAttributesCommand.",
			cmd: &commandpb.Command{
				CommandType: enumspb.COMMAND_TYPE_UPSERT_WORKFLOW_SEARCH_ATTRIBUTES,
				Attributes: &commandpb.Command_UpsertWorkflowSearchAttributesCommandAttributes{UpsertWorkflowSearchAttributesCommandAttributes: &commandpb.UpsertWorkflowSearchAttributesCommandAttributes{
					SearchAttributes: &commonpb.SearchAttributes{},
				}},
			},
		},
		{
			name:  "cancel external without a workflow ID",
			cause: enumspb.WORKFLOW_TASK_FAILED_CAUSE_BAD_REQUEST_CANCEL_EXTERNAL_WORKFLOW_EXECUTION_ATTRIBUTES,
			want:  "BadRequestCancelExternalWorkflowExecutionAttributes: WorkflowId is not set on RequestCancelExternalWorkflowExecutionCommand. Namespace= RunId=",
			cmd: &commandpb.Command{
				CommandType: enumspb.COMMAND_TYPE_REQUEST_CANCEL_EXTERNAL_WORKFLOW_EXECUTION,
				Attributes:  &commandpb.Command_RequestCancelExternalWorkflowExecutionCommandAttributes{RequestCancelExternalWorkflowExecutionCommandAttributes: &commandpb.RequestCancelExternalWorkflowExecutionCommandAttributes{}},
			},
		},
		{
			name:  "signal external without an execution",
			cause: enumspb.WORKFLOW_TASK_FAILED_CAUSE_BAD_SIGNAL_WORKFLOW_EXECUTION_ATTRIBUTES,
			want:  "BadSignalWorkflowExecutionAttributes: Execution is not set on SignalExternalWorkflowExecutionCommand.",
			cmd: &commandpb.Command{
				CommandType: enumspb.COMMAND_TYPE_SIGNAL_EXTERNAL_WORKFLOW_EXECUTION,
				Attributes: &commandpb.Command_SignalExternalWorkflowExecutionCommandAttributes{SignalExternalWorkflowExecutionCommandAttributes: &commandpb.SignalExternalWorkflowExecutionCommandAttributes{
					SignalName: "sig",
				}},
			},
		},
		{
			name:  "signal external with an invalid run ID",
			cause: enumspb.WORKFLOW_TASK_FAILED_CAUSE_BAD_SIGNAL_WORKFLOW_EXECUTION_ATTRIBUTES,
			want:  "BadSignalWorkflowExecutionAttributes: Invalid RunId set on SignalExternalWorkflowExecutionCommand. WorkflowId=w1 Namespace= RunId=not-a-uuid SignalName=sig",
			cmd: &commandpb.Command{
				CommandType: enumspb.COMMAND_TYPE_SIGNAL_EXTERNAL_WORKFLOW_EXECUTION,
				Attributes: &commandpb.Command_SignalExternalWorkflowExecutionCommandAttributes{SignalExternalWorkflowExecutionCommandAttributes: &commandpb.SignalExternalWorkflowExecutionCommandAttributes{
					Execution: &commonpb.WorkflowExecution{WorkflowId: "w1", RunId: "not-a-uuid"}, SignalName: "sig",
				}},
			},
		},
		{
			name:  "continue as new without attributes",
			cause: enumspb.WORKFLOW_TASK_FAILED_CAUSE_BAD_CONTINUE_AS_NEW_ATTRIBUTES,
			want:  "BadContinueAsNewAttributes: ContinueAsNewWorkflowExecutionCommandAttributes is not set on ContinueAsNewWorkflowExecutionCommand.",
			cmd:   &commandpb.Command{CommandType: enumspb.COMMAND_TYPE_CONTINUE_AS_NEW_WORKFLOW_EXECUTION},
		},
		{
			name:  "start child without a type",
			cause: enumspb.WORKFLOW_TASK_FAILED_CAUSE_BAD_START_CHILD_EXECUTION_ATTRIBUTES,
			want:  "BadStartChildExecutionAttributes: Required field WorkflowType is not set on StartChildWorkflowExecutionCommand. WorkflowId=c1 Namespace=default",
			cmd: &commandpb.Command{
				CommandType: enumspb.COMMAND_TYPE_START_CHILD_WORKFLOW_EXECUTION,
				Attributes: &commandpb.Command_StartChildWorkflowExecutionCommandAttributes{StartChildWorkflowExecutionCommandAttributes: &commandpb.StartChildWorkflowExecutionCommandAttributes{
					WorkflowId: "c1",
				}},
			},
		},
		{
			name:  "start child without a workflow ID",
			cause: enumspb.WORKFLOW_TASK_FAILED_CAUSE_BAD_START_CHILD_EXECUTION_ATTRIBUTES,
			want:  "BadStartChildExecutionAttributes: Required field WorkflowId is not set on StartChildWorkflowExecutionCommand. WorkflowType=ct Namespace=default",
			cmd: &commandpb.Command{
				CommandType: enumspb.COMMAND_TYPE_START_CHILD_WORKFLOW_EXECUTION,
				Attributes: &commandpb.Command_StartChildWorkflowExecutionCommandAttributes{StartChildWorkflowExecutionCommandAttributes: &commandpb.StartChildWorkflowExecutionCommandAttributes{
					WorkflowType: &commonpb.WorkflowType{Name: "ct"},
				}},
			},
		},
		{
			name:  "protocol message without a message ID",
			cause: enumspb.WORKFLOW_TASK_FAILED_CAUSE_BAD_UPDATE_WORKFLOW_EXECUTION_MESSAGE,
			want:  "BadUpdateWorkflowExecutionMessage: MessageID is not set on ProtocolMessageCommand.",
			cmd: &commandpb.Command{
				CommandType: enumspb.COMMAND_TYPE_PROTOCOL_MESSAGE,
				Attributes:  &commandpb.Command_ProtocolMessageCommandAttributes{ProtocolMessageCommandAttributes: &commandpb.ProtocolMessageCommandAttributes{}},
			},
		},
		{
			name:  "upsert of an unknown search attribute",
			cause: enumspb.WORKFLOW_TASK_FAILED_CAUSE_BAD_SEARCH_ATTRIBUTES,
			want:  "BadSearchAttributes: Namespace default has no mapping defined for search attribute MissingField",
			cmd:   upsertCommand(oneSearchAttribute("MissingField", typedSAPayload(t, "x", enumspb.INDEXED_VALUE_TYPE_KEYWORD))),
		},
		{
			name:  "upsert of a value of the wrong type",
			cause: enumspb.WORKFLOW_TASK_FAILED_CAUSE_BAD_SEARCH_ATTRIBUTES,
			want:  "BadSearchAttributes: invalid value for search attribute CustomIntField of type Int: not-an-int",
			cmd:   upsertCommand(oneSearchAttribute("CustomIntField", typedSAPayload(t, "not-an-int", enumspb.INDEXED_VALUE_TYPE_INT))),
		},
		{
			name:  "upsert of a system search attribute",
			cause: enumspb.WORKFLOW_TASK_FAILED_CAUSE_BAD_SEARCH_ATTRIBUTES,
			want:  "BadSearchAttributes: WorkflowId attribute can't be set in SearchAttributes",
			cmd:   upsertCommand(oneSearchAttribute("WorkflowId", typedSAPayload(t, "x", enumspb.INDEXED_VALUE_TYPE_KEYWORD))),
		},
		{
			name:  "continue-as-new with an unknown search attribute",
			cause: enumspb.WORKFLOW_TASK_FAILED_CAUSE_BAD_SEARCH_ATTRIBUTES,
			want:  "BadSearchAttributes: Namespace default has no mapping defined for search attribute MissingField",
			cmd: continueAsNewCommand(&commandpb.ContinueAsNewWorkflowExecutionCommandAttributes{
				SearchAttributes: oneSearchAttribute("MissingField", typedSAPayload(t, "x", enumspb.INDEXED_VALUE_TYPE_KEYWORD)),
			}),
		},
		{
			name:  "continue-as-new with a compatible version on another task queue",
			cause: enumspb.WORKFLOW_TASK_FAILED_CAUSE_BAD_CONTINUE_AS_NEW_ATTRIBUTES,
			want:  "BadContinueAsNewAttributes: ContinueAsNew with UseCompatibleVersion cannot run on different task queue.",
			cmd: continueAsNewCommand(&commandpb.ContinueAsNewWorkflowExecutionCommandAttributes{
				TaskQueue: &taskqueuepb.TaskQueue{Name: "another-task-queue"}, InheritBuildId: true, //nolint:staticcheck // the server still checks it
			}),
		},
		{
			name:  "child with an unknown search attribute",
			cause: enumspb.WORKFLOW_TASK_FAILED_CAUSE_BAD_SEARCH_ATTRIBUTES,
			want:  "BadSearchAttributes: Namespace default has no mapping defined for search attribute MissingField",
			cmd: childCommand(&commandpb.StartChildWorkflowExecutionCommandAttributes{
				SearchAttributes: oneSearchAttribute("MissingField", typedSAPayload(t, "x", enumspb.INDEXED_VALUE_TYPE_KEYWORD)),
			}),
		},
		{
			name:  "child with a compatible version on another task queue",
			cause: enumspb.WORKFLOW_TASK_FAILED_CAUSE_BAD_START_CHILD_EXECUTION_ATTRIBUTES,
			want:  "BadStartChildExecutionAttributes: StartChildWorkflowExecution with UseCompatibleVersion cannot run on different task queue.",
			cmd: childCommand(&commandpb.StartChildWorkflowExecutionCommandAttributes{
				TaskQueue: &taskqueuepb.TaskQueue{Name: "another-task-queue"}, InheritBuildId: true, //nolint:staticcheck // the server still checks it
			}),
		},
	}
	for _, row := range rows {
		run := startWorkflow(t, e, client.StartWorkflowOptions{
			ID: "refused-" + strings.ReplaceAll(strings.ToLower(row.name), " ", "-"), TaskQueue: idleTaskQueue,
		}, "refused-row-workflow")
		requireInvalidArgumentMessage(t, row.name, h.complete(h.poll(1), row.cmd), row.want)
		var failed []*historypb.HistoryEvent
		for _, ev := range collectHistory(t, e.client, run.GetID(), run.GetRunID()) {
			if ev.GetWorkflowTaskFailedEventAttributes() != nil {
				failed = append(failed, ev)
			}
		}
		if len(failed) != 1 {
			t.Fatalf("%s: workflow task failed events = %d, want 1", row.name, len(failed))
		}
		requireServerFailedTask(t, failed[0], row.cause, row.want)
		if err := h.complete(h.poll(2)); err != nil { // the failed task's retry: no commands, nothing new
			t.Fatalf("%s: empty completion: %v", row.name, err)
		}
		if err := e.client.TerminateWorkflow(h.ctx, run.GetID(), "", "done"); err != nil {
			t.Fatalf("%s: terminate: %v", row.name, err)
		}
	}
}

// TestDroppedRefusals: the server's validators wrap task queue errors with
// fmt.Errorf, so handleCommands returns them without failing the task —
// the worker hears InvalidArgument with the whole wrapped text, nothing is
// recorded, and the task times out. A command naming another namespace
// answers the namespace lookup's NotFound the same way.
func TestDroppedRefusals(t *testing.T) {
	t.Parallel()
	// The wrapped errors' texts, unmasked (TestDroppedRefusalIsMasked).
	e := newEnvWith(t, func(o *temporalcompat.Options) { o.ShowInternalErrorDetails = true }, worker.Options{}, func(worker.Registry) {})
	h := newHandWorker(t, e)

	// wrapped: the validator's fmt.Errorf-wrapped error is no
	// *serviceerror.InvalidArgument, so the server records nothing, the
	// task times out, and the worker hears Unknown with its text.
	wrapped := func(t *testing.T, id string, bad *commandpb.Command, want string) {
		t.Helper()
		run := startWorkflow(t, e, client.StartWorkflowOptions{
			ID: id, TaskQueue: idleTaskQueue, WorkflowTaskTimeout: time.Second,
		}, "dropped-row-workflow")
		first := h.poll(1)
		polledAt := time.Now()
		err := h.complete(first, bad)
		if _, ok := err.(serviceerror.ServiceError); ok || status.Code(err) != codes.Unknown || !strings.HasPrefix(err.Error(), want) {
			t.Fatalf("%s: %v (%T), want Unknown %q...", id, err, err, want)
		}
		second := h.poll(2)
		if waited := time.Since(polledAt); waited < 900*time.Millisecond {
			t.Fatalf("attempt 2 went out %v after attempt 1 started, want its timeout (1s)", waited)
		}
		for _, ev := range second.GetHistory().GetEvents() {
			switch ev.GetEventType() {
			case enumspb.EVENT_TYPE_WORKFLOW_TASK_FAILED, enumspb.EVENT_TYPE_ACTIVITY_TASK_SCHEDULED,
				enumspb.EVENT_TYPE_START_CHILD_WORKFLOW_EXECUTION_INITIATED, enumspb.EVENT_TYPE_WORKFLOW_EXECUTION_CONTINUED_AS_NEW:
				t.Fatalf("a dropped refusal records nothing, got %v", ev)
			}
		}
		if err := h.complete(second, completeCommand(nil)); err != nil {
			t.Fatalf("complete: %v", err)
		}
		if err := getWorkflowResult(t, run, nil); err != nil {
			t.Fatalf("workflow result: %v", err)
		}
	}

	t.Run("wrapped task queue error", func(t *testing.T) {
		wrapped(t, "dropped-task-queue", reservedQueueCommand(), reservedQueueRefusal)
	})

	t.Run("wrapped search attribute error on a child", func(t *testing.T) {
		bad := childCommand(&commandpb.StartChildWorkflowExecutionCommandAttributes{
			SearchAttributes: oneSearchAttribute("CustomIntField", typedSAPayload(t, "not-an-int", enumspb.INDEXED_VALUE_TYPE_INT)),
		})
		wrapped(t, "dropped-child-search-attribute", bad,
			"invalid SearchAttributes on StartChildWorkflowCommand: invalid value for search attribute CustomIntField of type Int: not-an-int. WorkflowId=c1 WorkflowType=ct Namespace=default")
	})

	t.Run("wrapped search attribute error on continue-as-new", func(t *testing.T) {
		bad := continueAsNewCommand(&commandpb.ContinueAsNewWorkflowExecutionCommandAttributes{
			SearchAttributes: oneSearchAttribute("CustomIntField", typedSAPayload(t, "not-an-int", enumspb.INDEXED_VALUE_TYPE_INT)),
		})
		// The rest names the task queue in the proto's text form.
		wrapped(t, "dropped-continue-as-new-search-attribute", bad,
			"invalid SearchAttributes on ContinueAsNewWorkflowExecutionCommand: invalid value for search attribute CustomIntField of type Int: not-an-int. WorkflowType=dropped-row-workflow TaskQueue=")
	})

	t.Run("unknown namespace on a signal", func(t *testing.T) {
		run := startWorkflow(t, e, client.StartWorkflowOptions{
			ID: "dropped-namespace", TaskQueue: idleTaskQueue, WorkflowTaskTimeout: time.Second,
		}, "dropped-row-workflow")
		bad := &commandpb.Command{
			CommandType: enumspb.COMMAND_TYPE_SIGNAL_EXTERNAL_WORKFLOW_EXECUTION,
			Attributes: &commandpb.Command_SignalExternalWorkflowExecutionCommandAttributes{SignalExternalWorkflowExecutionCommandAttributes: &commandpb.SignalExternalWorkflowExecutionCommandAttributes{
				Namespace: "another-namespace", SignalName: "sig", //nolint:staticcheck // the SDK still sends the namespace
				Execution: &commonpb.WorkflowExecution{WorkflowId: "w1"},
			}},
		}
		first := h.poll(1)
		polledAt := time.Now()
		err := h.complete(first, bad)
		var nsNotFound *serviceerror.NamespaceNotFound
		if !errors.As(err, &nsNotFound) || nsNotFound.Message != "Namespace another-namespace is not found." {
			t.Fatalf("another namespace: %v (%T), want NamespaceNotFound \"Namespace another-namespace is not found.\"", err, err)
		}
		second := h.poll(2)
		if waited := time.Since(polledAt); waited < 900*time.Millisecond {
			t.Fatalf("attempt 2 went out %v after attempt 1 started, want its timeout (1s)", waited)
		}
		for _, ev := range second.GetHistory().GetEvents() {
			if ev.GetWorkflowTaskFailedEventAttributes() != nil || ev.GetSignalExternalWorkflowExecutionInitiatedEventAttributes() != nil {
				t.Fatalf("a dropped refusal records nothing, got %v", ev)
			}
		}
		if err := h.complete(second, completeCommand(nil)); err != nil {
			t.Fatalf("complete: %v", err)
		}
		if err := getWorkflowResult(t, run, nil); err != nil {
			t.Fatalf("workflow result: %v", err)
		}
	})
}

// TestActivityScheduleNormalization: the server's
// ValidateActivityScheduleAttributes fills in the timeouts the command
// leaves out and caps them at the run's timeout, and the
// ActivityTaskScheduled event carries the normalized values.
func TestActivityScheduleNormalization(t *testing.T) {
	t.Parallel()
	e := newEnv(t, func(worker.Registry) {})
	h := newHandWorker(t, e)

	schedule := func(run client.WorkflowRun, mutate func(a *commandpb.ScheduleActivityTaskCommandAttributes)) *historypb.ActivityTaskScheduledEventAttributes {
		t.Helper()
		cmd := scheduleActivityCommand("a1", nil)
		cmd.GetScheduleActivityTaskCommandAttributes().StartToCloseTimeout = nil
		mutate(cmd.GetScheduleActivityTaskCommandAttributes())
		if err := h.complete(h.poll(1), cmd); err != nil {
			t.Fatalf("complete: %v", err)
		}
		for _, ev := range collectHistory(t, e.client, run.GetID(), run.GetRunID()) {
			if a := ev.GetActivityTaskScheduledEventAttributes(); a != nil {
				return a
			}
		}
		t.Fatal("no ActivityTaskScheduled event")
		return nil
	}
	start := func(id string, runTimeout time.Duration) client.WorkflowRun {
		return startWorkflow(t, e, client.StartWorkflowOptions{
			ID: id, TaskQueue: idleTaskQueue, WorkflowRunTimeout: runTimeout,
		}, "normalize-row-workflow")
	}

	t.Run("only schedule-to-close set", func(t *testing.T) {
		run := start("norm-s2c", 0)
		a := schedule(run, func(a *commandpb.ScheduleActivityTaskCommandAttributes) {
			a.ScheduleToCloseTimeout = durationpb.New(30 * time.Second)
		})
		if a.GetScheduleToCloseTimeout().AsDuration() != 30*time.Second ||
			a.GetScheduleToStartTimeout().AsDuration() != 30*time.Second ||
			a.GetStartToCloseTimeout().AsDuration() != 30*time.Second ||
			a.GetHeartbeatTimeout().AsDuration() != 0 {
			t.Fatalf("timeouts = %v %v %v %v", a.GetScheduleToCloseTimeout(), a.GetScheduleToStartTimeout(), a.GetStartToCloseTimeout(), a.GetHeartbeatTimeout())
		}
		p := a.GetRetryPolicy()
		if p == nil || p.GetInitialInterval().AsDuration() != time.Second || p.GetBackoffCoefficient() != 2 ||
			p.GetMaximumInterval().AsDuration() != 100*time.Second || p.GetMaximumAttempts() != 0 {
			t.Fatalf("retry policy = %v, want the server's defaults", p)
		}
		if a.GetTaskQueue().GetName() != idleTaskQueue || a.GetTaskQueue().GetKind() != enumspb.TASK_QUEUE_KIND_NORMAL {
			t.Fatalf("task queue = %v", a.GetTaskQueue())
		}
		if err := e.client.TerminateWorkflow(h.ctx, run.GetID(), "", "done"); err != nil {
			t.Fatalf("terminate: %v", err)
		}
	})

	t.Run("only start-to-close set with a run timeout", func(t *testing.T) {
		run := start("norm-stc", time.Hour)
		a := schedule(run, func(a *commandpb.ScheduleActivityTaskCommandAttributes) {
			a.StartToCloseTimeout = durationpb.New(30 * time.Second)
		})
		if a.GetScheduleToCloseTimeout().AsDuration() != time.Hour ||
			a.GetScheduleToStartTimeout().AsDuration() != time.Hour ||
			a.GetStartToCloseTimeout().AsDuration() != 30*time.Second {
			t.Fatalf("timeouts = %v %v %v", a.GetScheduleToCloseTimeout(), a.GetScheduleToStartTimeout(), a.GetStartToCloseTimeout())
		}
		if err := e.client.TerminateWorkflow(h.ctx, run.GetID(), "", "done"); err != nil {
			t.Fatalf("terminate: %v", err)
		}
	})

	t.Run("heartbeat above start-to-close", func(t *testing.T) {
		run := start("norm-hb", 0)
		a := schedule(run, func(a *commandpb.ScheduleActivityTaskCommandAttributes) {
			a.StartToCloseTimeout = durationpb.New(10 * time.Second)
			a.HeartbeatTimeout = durationpb.New(time.Hour)
		})
		if a.GetHeartbeatTimeout().AsDuration() != 10*time.Second {
			t.Fatalf("heartbeat = %v, want the start-to-close 10s", a.GetHeartbeatTimeout())
		}
		if err := e.client.TerminateWorkflow(h.ctx, run.GetID(), "", "done"); err != nil {
			t.Fatalf("terminate: %v", err)
		}
	})

	t.Run("timeouts above the run timeout", func(t *testing.T) {
		run := start("norm-cap", 30*time.Second)
		a := schedule(run, func(a *commandpb.ScheduleActivityTaskCommandAttributes) {
			a.ScheduleToCloseTimeout = durationpb.New(time.Hour)
		})
		if a.GetScheduleToCloseTimeout().AsDuration() != 30*time.Second ||
			a.GetScheduleToStartTimeout().AsDuration() != 30*time.Second ||
			a.GetStartToCloseTimeout().AsDuration() != 30*time.Second {
			t.Fatalf("timeouts = %v %v %v, want the run timeout 30s",
				a.GetScheduleToCloseTimeout(), a.GetScheduleToStartTimeout(), a.GetStartToCloseTimeout())
		}
		if err := e.client.TerminateWorkflow(h.ctx, run.GetID(), "", "done"); err != nil {
			t.Fatalf("terminate: %v", err)
		}
	})
}

// TestDuplicateActivityID: the server's AddActivityTaskScheduledEvent
// refuses an activity ID a pending activity has, in one task and across
// tasks, and allows it again once the activity ended.
func TestDuplicateActivityID(t *testing.T) {
	t.Parallel()
	e := newEnv(t, func(worker.Registry) {})
	h := newHandWorker(t, e)

	const want = "ScheduleActivityDuplicateId: invalid history builder state for action: add-activitytask-scheduled-event, ActivityID: dup"

	t.Run("in one task", func(t *testing.T) {
		run := startWorkflow(t, e, client.StartWorkflowOptions{ID: "dup-activity-one-task", TaskQueue: idleTaskQueue}, "dup-row-workflow")
		requireInvalidArgumentMessage(t, "two activities with one ID", h.complete(h.poll(1),
			scheduleActivityCommand("dup", nil), scheduleActivityCommand("dup", nil)), want)
		failed := 0
		for _, ev := range collectHistory(t, e.client, run.GetID(), run.GetRunID()) {
			if ev.GetWorkflowTaskFailedEventAttributes() != nil {
				failed++
				requireServerFailedTask(t, ev, enumspb.WORKFLOW_TASK_FAILED_CAUSE_SCHEDULE_ACTIVITY_DUPLICATE_ID, want)
			}
			if ev.GetActivityTaskScheduledEventAttributes() != nil {
				t.Fatalf("the whole batch is dropped, but event %d schedules an activity", ev.GetEventId())
			}
		}
		if failed != 1 {
			t.Fatalf("workflow task failed events = %d, want 1", failed)
		}
		if err := h.complete(h.poll(2)); err != nil { // the failed task's retry
			t.Fatalf("empty completion: %v", err)
		}
		if err := e.client.TerminateWorkflow(h.ctx, run.GetID(), "", "done"); err != nil {
			t.Fatalf("terminate: %v", err)
		}
	})

	t.Run("across tasks and reuse after the activity ended", func(t *testing.T) {
		run := startWorkflow(t, e, client.StartWorkflowOptions{ID: "dup-activity-across-tasks", TaskQueue: idleTaskQueue}, "dup-row-workflow")
		if err := h.complete(h.poll(1), scheduleActivityCommand("dup", nil)); err != nil {
			t.Fatalf("schedule: %v", err)
		}
		// The activity waits on the idle queue. A signal wakes the run for
		// the next task.
		if err := e.client.SignalWorkflow(h.ctx, run.GetID(), "", "wake", nil); err != nil {
			t.Fatalf("signal: %v", err)
		}
		requireInvalidArgumentMessage(t, "the same ID in the next task", h.complete(h.poll(1), scheduleActivityCommand("dup", nil)), want)
		if err := h.complete(h.poll(2)); err != nil { // the failed task's retry
			t.Fatalf("empty completion: %v", err)
		}

		// Canceling the not-started activity ends it; the ID is free then.
		var schedID int64
		for _, ev := range collectHistory(t, e.client, run.GetID(), run.GetRunID()) {
			if a := ev.GetActivityTaskScheduledEventAttributes(); a != nil {
				schedID = ev.GetEventId()
			}
		}
		if schedID == 0 {
			t.Fatal("no ActivityTaskScheduled event")
		}
		if err := e.client.SignalWorkflow(h.ctx, run.GetID(), "", "wake", nil); err != nil {
			t.Fatalf("signal: %v", err)
		}
		cancel := &commandpb.Command{
			CommandType: enumspb.COMMAND_TYPE_REQUEST_CANCEL_ACTIVITY_TASK,
			Attributes: &commandpb.Command_RequestCancelActivityTaskCommandAttributes{RequestCancelActivityTaskCommandAttributes: &commandpb.RequestCancelActivityTaskCommandAttributes{
				ScheduledEventId: schedID,
			}},
		}
		if err := h.complete(h.poll(1), cancel); err != nil {
			t.Fatalf("cancel: %v", err)
		}
		if err := e.client.SignalWorkflow(h.ctx, run.GetID(), "", "wake", nil); err != nil {
			t.Fatalf("signal: %v", err)
		}
		if err := h.complete(h.poll(1), scheduleActivityCommand("dup", nil)); err != nil {
			t.Fatalf("the ID of an ended activity is free: %v", err)
		}
		if err := e.client.TerminateWorkflow(h.ctx, run.GetID(), "", "done"); err != nil {
			t.Fatalf("terminate: %v", err)
		}
	})
}

// TestDuplicateTimerID: the server's AddTimerStartedEvent refuses a timer
// ID an open timer has, in one task and across tasks.
func TestDuplicateTimerID(t *testing.T) {
	t.Parallel()
	e := newEnv(t, func(worker.Registry) {})
	h := newHandWorker(t, e)

	const want = "StartTimerDuplicateId: invalid history builder state for action: add-timer-started-event, TimerID: dup"

	t.Run("in one task", func(t *testing.T) {
		run := startWorkflow(t, e, client.StartWorkflowOptions{ID: "dup-timer-one-task", TaskQueue: idleTaskQueue}, "dup-row-workflow")
		requireInvalidArgumentMessage(t, "two timers with one ID", h.complete(h.poll(1),
			startTimerCommand("dup"), startTimerCommand("dup")), want)
		for _, ev := range collectHistory(t, e.client, run.GetID(), run.GetRunID()) {
			if ev.GetWorkflowTaskFailedEventAttributes() != nil {
				requireServerFailedTask(t, ev, enumspb.WORKFLOW_TASK_FAILED_CAUSE_START_TIMER_DUPLICATE_ID, want)
			}
			if ev.GetTimerStartedEventAttributes() != nil {
				t.Fatalf("the whole batch is dropped, but event %d starts a timer", ev.GetEventId())
			}
		}
		if err := h.complete(h.poll(2)); err != nil { // the failed task's retry
			t.Fatalf("empty completion: %v", err)
		}
		if err := e.client.TerminateWorkflow(h.ctx, run.GetID(), "", "done"); err != nil {
			t.Fatalf("terminate: %v", err)
		}
	})

	t.Run("across tasks", func(t *testing.T) {
		run := startWorkflow(t, e, client.StartWorkflowOptions{ID: "dup-timer-across-tasks", TaskQueue: idleTaskQueue}, "dup-row-workflow")
		if err := h.complete(h.poll(1), startTimerCommand("dup")); err != nil {
			t.Fatalf("start: %v", err)
		}
		if err := e.client.SignalWorkflow(h.ctx, run.GetID(), "", "wake", nil); err != nil {
			t.Fatalf("signal: %v", err)
		}
		requireInvalidArgumentMessage(t, "the same ID in the next task", h.complete(h.poll(1), startTimerCommand("dup")), want)
		if err := h.complete(h.poll(2)); err != nil { // the failed task's retry
			t.Fatalf("empty completion: %v", err)
		}
		if err := e.client.TerminateWorkflow(h.ctx, run.GetID(), "", "done"); err != nil {
			t.Fatalf("terminate: %v", err)
		}
	})
}

func upsertCommand(sa *commonpb.SearchAttributes) *commandpb.Command {
	return &commandpb.Command{
		CommandType: enumspb.COMMAND_TYPE_UPSERT_WORKFLOW_SEARCH_ATTRIBUTES,
		Attributes: &commandpb.Command_UpsertWorkflowSearchAttributesCommandAttributes{UpsertWorkflowSearchAttributesCommandAttributes: &commandpb.UpsertWorkflowSearchAttributesCommandAttributes{
			SearchAttributes: sa,
		}},
	}
}

// continueAsNewCommand continues the run as a new one of the same type on
// the same task queue, unless a says otherwise.
func continueAsNewCommand(a *commandpb.ContinueAsNewWorkflowExecutionCommandAttributes) *commandpb.Command {
	if a.TaskQueue == nil {
		a.TaskQueue = &taskqueuepb.TaskQueue{Name: idleTaskQueue}
	}
	return &commandpb.Command{
		CommandType: enumspb.COMMAND_TYPE_CONTINUE_AS_NEW_WORKFLOW_EXECUTION,
		Attributes:  &commandpb.Command_ContinueAsNewWorkflowExecutionCommandAttributes{ContinueAsNewWorkflowExecutionCommandAttributes: a},
	}
}

// childCommand starts child c1 of type ct on the parent's task queue,
// unless a says otherwise.
func childCommand(a *commandpb.StartChildWorkflowExecutionCommandAttributes) *commandpb.Command {
	if a.WorkflowId == "" {
		a.WorkflowId = "c1"
	}
	if a.WorkflowType == nil {
		a.WorkflowType = &commonpb.WorkflowType{Name: "ct"}
	}
	if a.TaskQueue == nil {
		a.TaskQueue = &taskqueuepb.TaskQueue{Name: idleTaskQueue}
	}
	return &commandpb.Command{
		CommandType: enumspb.COMMAND_TYPE_START_CHILD_WORKFLOW_EXECUTION,
		Attributes:  &commandpb.Command_StartChildWorkflowExecutionCommandAttributes{StartChildWorkflowExecutionCommandAttributes: a},
	}
}

// lastTaskFailedCause is the cause of the run's last WorkflowTaskFailed.
func lastTaskFailedCause(t *testing.T, e *env, wfID, runID string) enumspb.WorkflowTaskFailedCause {
	t.Helper()
	var cause enumspb.WorkflowTaskFailedCause
	for _, ev := range collectHistory(t, e.client, wfID, runID) {
		if a := ev.GetWorkflowTaskFailedEventAttributes(); a != nil {
			cause = a.GetCause()
		}
	}
	return cause
}

func cancelTimerCommand(id string) *commandpb.Command {
	return &commandpb.Command{
		CommandType: enumspb.COMMAND_TYPE_CANCEL_TIMER,
		Attributes: &commandpb.Command_CancelTimerCommandAttributes{CancelTimerCommandAttributes: &commandpb.CancelTimerCommandAttributes{
			TimerId: id,
		}},
	}
}

func timerEvents(t *testing.T, e *env, wfID, runID string) (startedID, canceledStartedID int64, fired int) {
	t.Helper()
	for _, ev := range collectHistory(t, e.client, wfID, runID) {
		switch {
		case ev.GetTimerStartedEventAttributes() != nil:
			startedID = ev.GetEventId()
		case ev.GetTimerFiredEventAttributes() != nil:
			fired++
		case ev.GetTimerCanceledEventAttributes() != nil:
			canceledStartedID = ev.GetTimerCanceledEventAttributes().GetStartedEventId()
		}
	}
	return startedID, canceledStartedID, fired
}

// requireUnknownMessage: an Unknown gRPC status, which the SDK's client
// turns into a plain error with the status message.
func requireUnknownMessage(t *testing.T, what string, err error, want string) {
	t.Helper()
	if _, ok := err.(serviceerror.ServiceError); ok || err == nil || status.Code(err) != codes.Unknown || err.Error() != want {
		t.Fatalf("%s: %v (%T), want Unknown %q", what, err, err, want)
	}
}

const reservedQueueRefusal = "invalid TaskQueue on ScheduleActivityTaskCommand: task queue name cannot start with reserved prefix /_sys/. ActivityId=a1 ActivityType=hand-activity"

func reservedQueueCommand() *commandpb.Command {
	bad := scheduleActivityCommand("a1", nil)
	bad.GetScheduleActivityTaskCommandAttributes().TaskQueue = &taskqueuepb.TaskQueue{Name: "/_sys/reserved"}
	return bad
}

// TestDroppedRefusalIsMasked: a Temporal server's frontend masks the
// Unknown answer of a dropped refusal (frontend.maskInternalErrorDetails is
// on by default), with the hash of the original message.
func TestDroppedRefusalIsMasked(t *testing.T) {
	t.Parallel()
	e := newEnv(t, func(worker.Registry) {})
	h := newHandWorker(t, e)
	run := startWorkflow(t, e, client.StartWorkflowOptions{ID: "dropped-masked", TaskQueue: idleTaskQueue}, "dropped-row-workflow")
	want := fmt.Sprintf("something went wrong, please retry (%08x)", farm.Fingerprint32([]byte(reservedQueueRefusal)))
	requireUnknownMessage(t, "masked refusal", h.complete(h.poll(1), reservedQueueCommand()), want)
	if err := e.client.TerminateWorkflow(h.ctx, run.GetID(), "", "done"); err != nil {
		t.Fatalf("terminate: %v", err)
	}
}

// TestDroppedTaskStaysStarted: a task whose response the server dropped
// stays started until it times out, as on a Temporal server: a response
// sent again is handled again (and refused again), a history read ends with
// the task's started event, and a failure the worker reports fails the
// task at once.
func TestDroppedTaskStaysStarted(t *testing.T) {
	t.Parallel()
	e := newEnvWith(t, func(o *temporalcompat.Options) { o.ShowInternalErrorDetails = true }, worker.Options{}, func(worker.Registry) {})
	h := newHandWorker(t, e)
	run := startWorkflow(t, e, client.StartWorkflowOptions{
		ID: "dropped-stays-started", TaskQueue: idleTaskQueue, WorkflowTaskTimeout: 10 * time.Second,
	}, "dropped-row-workflow")
	wt := h.poll(1)
	for i := range 3 { // the response, and the same response sent twice more
		requireUnknownMessage(t, fmt.Sprintf("response %d", i+1), h.complete(wt, reservedQueueCommand()), reservedQueueRefusal)
	}
	events := collectHistory(t, e.client, run.GetID(), run.GetRunID())
	if last := events[len(events)-1]; last.GetEventType() != enumspb.EVENT_TYPE_WORKFLOW_TASK_STARTED {
		t.Fatalf("history ends with %v, want the dropped task's WorkflowTaskStarted", last.GetEventType())
	}
	if _, err := h.ws.RespondWorkflowTaskFailed(h.ctx, &workflowservice.RespondWorkflowTaskFailedRequest{
		Namespace: temporalcompat.Namespace, TaskToken: wt.GetTaskToken(), Identity: handIdentity,
		Cause:   enumspb.WORKFLOW_TASK_FAILED_CAUSE_WORKFLOW_WORKER_UNHANDLED_FAILURE,
		Failure: &failurepb.Failure{Message: "gave up"},
	}); err != nil {
		t.Fatalf("fail the dropped task: %v", err)
	}
	failedAt := time.Now()
	second := h.poll(2)
	if waited := time.Since(failedAt); waited > 5*time.Second {
		t.Fatalf("attempt 2 went out %v after the failure, want at once (the task timeout is 10s)", waited)
	}
	if cause := lastTaskFailedCause(t, e, run.GetID(), run.GetRunID()); cause != enumspb.WORKFLOW_TASK_FAILED_CAUSE_WORKFLOW_WORKER_UNHANDLED_FAILURE {
		t.Fatalf("workflow task failed with %v, want WORKFLOW_WORKER_UNHANDLED_FAILURE", cause)
	}
	requireNotFoundMessage(t, "the failed task's token", h.complete(wt, completeCommand(nil)), "")
	if err := h.complete(second, completeCommand(nil)); err != nil {
		t.Fatalf("complete: %v", err)
	}
	if err := getWorkflowResult(t, run, nil); err != nil {
		t.Fatalf("workflow result: %v", err)
	}
}

// TestCancelTimerDueWhileTaskRan: a timer that came due while the workflow
// task ran is still canceled, as on the server, which removes the buffered
// TimerFired (GetAndRemoveTimerFireEvent): TimerCanceled names the started
// event, and the timer never fires.
func TestCancelTimerDueWhileTaskRan(t *testing.T) {
	t.Parallel()
	e := newEnv(t, func(worker.Registry) {})
	h := newHandWorker(t, e)
	run := startWorkflow(t, e, client.StartWorkflowOptions{ID: "cancel-due-timer", TaskQueue: idleTaskQueue}, "cancel-due-row-workflow")

	fire := startTimerCommand("t1")
	fire.GetStartTimerCommandAttributes().StartToFireTimeout = durationpb.New(800 * time.Millisecond)
	if err := h.complete(h.poll(1), fire); err != nil {
		t.Fatalf("start timer: %v", err)
	}
	if err := e.client.SignalWorkflow(h.ctx, run.GetID(), "", "wake", nil); err != nil {
		t.Fatalf("signal: %v", err)
	}
	wt := h.poll(1) // before the timer is due
	time.Sleep(time.Second)
	if err := h.complete(wt, cancelTimerCommand("t1")); err != nil {
		t.Fatalf("cancel: %v", err)
	}
	// Another task shows what came in since: the signal, no fire.
	if err := e.client.SignalWorkflow(h.ctx, run.GetID(), "", "wake", nil); err != nil {
		t.Fatalf("signal: %v", err)
	}
	if err := h.complete(h.poll(1)); err != nil {
		t.Fatalf("complete: %v", err)
	}
	startedID, canceledID, fired := timerEvents(t, e, run.GetID(), run.GetRunID())
	if startedID == 0 || canceledID != startedID || fired != 0 {
		t.Fatalf("TimerCanceled names started event %d (want %d), %d TimerFired (want none)", canceledID, startedID, fired)
	}
	if err := e.client.TerminateWorkflow(h.ctx, run.GetID(), "", "done"); err != nil {
		t.Fatalf("terminate: %v", err)
	}
}

// TestCancelTimerFiredInTaskHistory: a timer whose TimerFired is in the
// task's history is not pending any more, and a recorded fire cannot be
// removed: the server's AddTimerCanceledEvent fails the task.
func TestCancelTimerFiredInTaskHistory(t *testing.T) {
	t.Parallel()
	e := newEnv(t, func(worker.Registry) {})
	h := newHandWorker(t, e)
	run := startWorkflow(t, e, client.StartWorkflowOptions{ID: "cancel-fired-timer", TaskQueue: idleTaskQueue}, "cancel-fired-row-workflow")

	fire := startTimerCommand("t1")
	fire.GetStartTimerCommandAttributes().StartToFireTimeout = durationpb.New(200 * time.Millisecond)
	if err := h.complete(h.poll(1), fire); err != nil {
		t.Fatalf("start timer: %v", err)
	}
	wt := h.poll(1) // the fire's task
	if !slices.ContainsFunc(wt.GetHistory().GetEvents(), func(ev *historypb.HistoryEvent) bool { return ev.GetTimerFiredEventAttributes() != nil }) {
		t.Fatal("the task after the timer's fire has no TimerFired")
	}
	const msg = "BadCancelTimerAttributes: invalid history builder state for action: add-timer-canceled-event, TimerID: t1"
	requireInvalidArgumentMessage(t, "cancel of a fired timer", h.complete(wt, cancelTimerCommand("t1")), msg)
	if cause := lastTaskFailedCause(t, e, run.GetID(), run.GetRunID()); cause != enumspb.WORKFLOW_TASK_FAILED_CAUSE_BAD_CANCEL_TIMER_ATTRIBUTES {
		t.Fatalf("workflow task failed with %v, want BAD_CANCEL_TIMER_ATTRIBUTES", cause)
	}
	if err := e.client.TerminateWorkflow(h.ctx, run.GetID(), "", "done"); err != nil {
		t.Fatalf("terminate: %v", err)
	}
}

// TestCancelFinishedActivity: an activity whose ActivityTaskCompleted is in
// the task's history is not pending any more, and the server's
// AddActivityTaskCancelRequestedEvent fails the task that requests its
// cancel (the completion is not buffered, so HasActivityFinishEvent is
// false).
func TestCancelFinishedActivity(t *testing.T) {
	t.Parallel()
	e := newEnv(t, func(worker.Registry) {})
	h := newHandWorker(t, e)
	run := startWorkflow(t, e, client.StartWorkflowOptions{ID: "cancel-finished-activity", TaskQueue: idleTaskQueue}, "cancel-finished-row-workflow")

	if err := h.complete(h.poll(1), scheduleActivityCommand("a1", nil)); err != nil {
		t.Fatalf("schedule activity: %v", err)
	}
	at, err := h.ws.PollActivityTaskQueue(h.ctx, &workflowservice.PollActivityTaskQueueRequest{
		Namespace: temporalcompat.Namespace, TaskQueue: &taskqueuepb.TaskQueue{Name: idleTaskQueue}, Identity: handIdentity,
	})
	if err != nil {
		t.Fatalf("poll activity: %v", err)
	}
	if _, err := h.ws.RespondActivityTaskCompleted(h.ctx, &workflowservice.RespondActivityTaskCompletedRequest{
		Namespace: temporalcompat.Namespace, TaskToken: at.GetTaskToken(), Identity: handIdentity,
	}); err != nil {
		t.Fatalf("complete activity: %v", err)
	}
	wt := h.poll(1)
	var scheduled int64
	for _, ev := range wt.GetHistory().GetEvents() {
		if a := ev.GetActivityTaskCompletedEventAttributes(); a != nil {
			scheduled = a.GetScheduledEventId()
		}
	}
	if scheduled == 0 {
		t.Fatal("the task after the activity's completion has no ActivityTaskCompleted")
	}
	cancel := &commandpb.Command{
		CommandType: enumspb.COMMAND_TYPE_REQUEST_CANCEL_ACTIVITY_TASK,
		Attributes: &commandpb.Command_RequestCancelActivityTaskCommandAttributes{RequestCancelActivityTaskCommandAttributes: &commandpb.RequestCancelActivityTaskCommandAttributes{
			ScheduledEventId: scheduled,
		}},
	}
	want := fmt.Sprintf("BadRequestCancelActivityAttributes: invalid history builder state for action: add-activitytask-cancel-requested-event, ScheduledEventID: %d", scheduled)
	requireInvalidArgumentMessage(t, "cancel of a finished activity", h.complete(wt, cancel), want)
	if cause := lastTaskFailedCause(t, e, run.GetID(), run.GetRunID()); cause != enumspb.WORKFLOW_TASK_FAILED_CAUSE_BAD_REQUEST_CANCEL_ACTIVITY_ATTRIBUTES {
		t.Fatalf("workflow task failed with %v, want BAD_REQUEST_CANCEL_ACTIVITY_ATTRIBUTES", cause)
	}
	if err := e.client.TerminateWorkflow(h.ctx, run.GetID(), "", "done"); err != nil {
		t.Fatalf("terminate: %v", err)
	}
}

// TestChildDefaultsInEvent: the server's ValidateStartChildExecutionAttributes
// inherits the parent's task queue and applies its timeout and policy
// defaults; the initiated event carries them.
func TestChildDefaultsInEvent(t *testing.T) {
	t.Parallel()
	e := newEnv(t, func(worker.Registry) {})
	h := newHandWorker(t, e)
	run := startWorkflow(t, e, client.StartWorkflowOptions{ID: "child-defaults", TaskQueue: idleTaskQueue}, "child-defaults-row-workflow")
	child := &commandpb.Command{
		CommandType: enumspb.COMMAND_TYPE_START_CHILD_WORKFLOW_EXECUTION,
		Attributes: &commandpb.Command_StartChildWorkflowExecutionCommandAttributes{StartChildWorkflowExecutionCommandAttributes: &commandpb.StartChildWorkflowExecutionCommandAttributes{
			WorkflowId: "c1", WorkflowType: &commonpb.WorkflowType{Name: "ct"},
			TaskQueue: &taskqueuepb.TaskQueue{Name: idleTaskQueue}, // no kind: the validator normalizes it
		}},
	}
	if err := h.complete(h.poll(1), child); err != nil {
		t.Fatalf("start child: %v", err)
	}
	for _, ev := range collectHistory(t, e.client, run.GetID(), run.GetRunID()) {
		a := ev.GetStartChildWorkflowExecutionInitiatedEventAttributes()
		if a == nil {
			continue
		}
		if a.GetNamespace() != "default" || a.GetTaskQueue().GetName() != idleTaskQueue ||
			a.GetTaskQueue().GetKind() != enumspb.TASK_QUEUE_KIND_NORMAL ||
			a.GetParentClosePolicy() != enumspb.PARENT_CLOSE_POLICY_TERMINATE ||
			a.GetWorkflowIdReusePolicy() != enumspb.WORKFLOW_ID_REUSE_POLICY_ALLOW_DUPLICATE ||
			a.GetWorkflowTaskTimeout().AsDuration() != 10*time.Second ||
			a.GetWorkflowRunTimeout().AsDuration() != 0 {
			t.Fatalf("initiated event: %v", a)
		}
		if err := e.client.TerminateWorkflow(h.ctx, run.GetID(), "", "done"); err != nil {
			t.Fatalf("terminate: %v", err)
		}
		return
	}
	t.Fatal("no StartChildWorkflowExecutionInitiated event")
}

// TestContinueAsNewDefaultsInEvent: the server's
// ValidateContinueAsNewWorkflowExecutionAttributes inherits the type, task
// queue and timeouts of the run; the continued-as-new event carries them.
func TestContinueAsNewDefaultsInEvent(t *testing.T) {
	t.Parallel()
	e := newEnv(t, func(worker.Registry) {})
	h := newHandWorker(t, e)
	run := startWorkflow(t, e, client.StartWorkflowOptions{ID: "can-defaults", TaskQueue: idleTaskQueue}, "can-defaults-row-workflow")
	can := &commandpb.Command{
		CommandType: enumspb.COMMAND_TYPE_CONTINUE_AS_NEW_WORKFLOW_EXECUTION,
		Attributes: &commandpb.Command_ContinueAsNewWorkflowExecutionCommandAttributes{ContinueAsNewWorkflowExecutionCommandAttributes: &commandpb.ContinueAsNewWorkflowExecutionCommandAttributes{
			WorkflowTaskTimeout: durationpb.New(200 * time.Second), // over the server's 120s maximum: capped
		}},
	}
	if err := h.complete(h.poll(1), can); err != nil {
		t.Fatalf("continue as new: %v", err)
	}
	var continued *historypb.HistoryEvent
	for _, ev := range collectHistory(t, e.client, run.GetID(), run.GetRunID()) {
		if ev.GetWorkflowExecutionContinuedAsNewEventAttributes() != nil {
			continued = ev
		}
	}
	if continued == nil {
		t.Fatal("no ContinuedAsNew event")
	}
	a := continued.GetWorkflowExecutionContinuedAsNewEventAttributes()
	if a.GetWorkflowType().GetName() != "can-defaults-row-workflow" ||
		a.GetTaskQueue().GetName() != idleTaskQueue || a.GetTaskQueue().GetKind() != enumspb.TASK_QUEUE_KIND_NORMAL ||
		a.GetWorkflowTaskTimeout().AsDuration() != 120*time.Second || a.GetNewExecutionRunId() == "" {
		t.Fatalf("continued-as-new event: %v", a)
	}
	// The successor starts with the same inherited attributes.
	next := collectHistory(t, e.client, "can-defaults", a.GetNewExecutionRunId())
	first := next[0].GetWorkflowExecutionStartedEventAttributes()
	if first == nil || first.GetWorkflowType().GetName() != "can-defaults-row-workflow" ||
		first.GetTaskQueue().GetName() != idleTaskQueue || first.GetWorkflowTaskTimeout().AsDuration() != 120*time.Second {
		t.Fatalf("successor's started event: %v", first)
	}
	if err := e.client.TerminateWorkflow(h.ctx, "can-defaults", "", "done"); err != nil {
		t.Fatalf("terminate: %v", err)
	}
}

// TestCancelAndStartChildInOneTask: the server's
// ValidateCancelExternalWorkflowExecutionAttributes refuses a cancel of a
// child started earlier in the same workflow task.
func TestCancelAndStartChildInOneTask(t *testing.T) {
	t.Parallel()
	e := newEnv(t, func(worker.Registry) {})
	h := newHandWorker(t, e)
	run := startWorkflow(t, e, client.StartWorkflowOptions{ID: "cancel-started-child", TaskQueue: idleTaskQueue}, "cancel-child-row-workflow")
	child := &commandpb.Command{
		CommandType: enumspb.COMMAND_TYPE_START_CHILD_WORKFLOW_EXECUTION,
		Attributes: &commandpb.Command_StartChildWorkflowExecutionCommandAttributes{StartChildWorkflowExecutionCommandAttributes: &commandpb.StartChildWorkflowExecutionCommandAttributes{
			WorkflowId: "c1", WorkflowType: &commonpb.WorkflowType{Name: "ct"},
			TaskQueue: &taskqueuepb.TaskQueue{Name: idleTaskQueue}, // no kind: the validator normalizes it
		}},
	}
	cancel := &commandpb.Command{
		CommandType: enumspb.COMMAND_TYPE_REQUEST_CANCEL_EXTERNAL_WORKFLOW_EXECUTION,
		Attributes: &commandpb.Command_RequestCancelExternalWorkflowExecutionCommandAttributes{RequestCancelExternalWorkflowExecutionCommandAttributes: &commandpb.RequestCancelExternalWorkflowExecutionCommandAttributes{
			WorkflowId: "c1",
		}},
	}
	const want = "BadRequestCancelExternalWorkflowExecutionAttributes: Start and RequestCancel for child workflow is not allowed in same workflow task. WorkflowId=c1 RunId= Namespace="
	requireInvalidArgumentMessage(t, "cancel of a child started in the same task", h.complete(h.poll(1), child, cancel), want)
	for _, ev := range collectHistory(t, e.client, run.GetID(), run.GetRunID()) {
		if a := ev.GetWorkflowTaskFailedEventAttributes(); a != nil {
			requireServerFailedTask(t, ev, enumspb.WORKFLOW_TASK_FAILED_CAUSE_BAD_REQUEST_CANCEL_EXTERNAL_WORKFLOW_EXECUTION_ATTRIBUTES, want)
		}
	}
	if err := e.client.TerminateWorkflow(h.ctx, run.GetID(), "", "done"); err != nil {
		t.Fatalf("terminate: %v", err)
	}
}
