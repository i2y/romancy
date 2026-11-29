package temporalcompat

import (
	"errors"
	"testing"
	"time"

	commonpb "go.temporal.io/api/common/v1"
	enumspb "go.temporal.io/api/enums/v1"
	failurepb "go.temporal.io/api/failure/v1"
	historypb "go.temporal.io/api/history/v1"
	"go.temporal.io/api/serviceerror"
	taskqueuepb "go.temporal.io/api/taskqueue/v1"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/durationpb"
)

var (
	resetAt        = time.Unix(1_800_000_000, 0).UTC()
	childExecution = &commonpb.WorkflowExecution{WorkflowId: "c1", RunId: "c1-run"}
	// childInitiated is what the reset run knows of the child: its
	// namespace and type are the ones the reapplied events name.
	childInitiated = &historypb.StartChildWorkflowExecutionInitiatedEventAttributes{
		Namespace: "default", NamespaceId: "ns-id", WorkflowId: "c1", WorkflowType: &commonpb.WorkflowType{Name: "ct"},
		TaskQueue: &taskqueuepb.TaskQueue{Name: "tq"}, WorkflowTaskCompletedEventId: 4,
		Control: "ctl", //nolint:staticcheck // as an SDK's command sets it
	}
)

// numbered gives events the IDs 1, 2, ...
func numbered(events ...*historypb.HistoryEvent) []*historypb.HistoryEvent {
	for i, e := range events {
		e.EventId = int64(i + 1)
	}
	return events
}

// childBase is a base run whose first task initiated the child at 5; with
// started, the child's start is event 6. The reset point is the task
// scheduled last (the prefix's end).
func childBase(started bool) []*historypb.HistoryEvent {
	events := []*historypb.HistoryEvent{
		newEvent(resetAt, &historypb.WorkflowExecutionStartedEventAttributes{
			TaskQueue: &taskqueuepb.TaskQueue{Name: "tq"}, WorkflowTaskTimeout: durationpb.New(10 * time.Second),
		}),
		newEvent(resetAt, &historypb.WorkflowTaskScheduledEventAttributes{Attempt: 1}),
		newEvent(resetAt, &historypb.WorkflowTaskStartedEventAttributes{ScheduledEventId: 2}),
		newEvent(resetAt, &historypb.WorkflowTaskCompletedEventAttributes{ScheduledEventId: 2, StartedEventId: 3}),
		newEvent(resetAt, childInitiated),
	}
	if started {
		events = append(events, newEvent(resetAt, &historypb.ChildWorkflowExecutionStartedEventAttributes{
			Namespace: "default", NamespaceId: "ns-id", InitiatedEventId: 5, WorkflowExecution: childExecution,
			WorkflowType: &commonpb.WorkflowType{Name: "ct"},
		}))
	} else {
		events = append(events, newEvent(resetAt, &historypb.WorkflowExecutionSignaledEventAttributes{SignalName: "s"}))
	}
	return numbered(append(events, newEvent(resetAt, &historypb.WorkflowTaskScheduledEventAttributes{Attempt: 1}))...)
}

// resetOf builds the reset run of base at its end, with later the events
// after the point; it returns the events after the reset's failed task.
func resetOf(t *testing.T, base, later []*historypb.HistoryEvent, ex map[enumspb.ResetReapplyExcludeType]bool) ([]*historypb.HistoryEvent, error) {
	t.Helper()
	events, _, err := resetEvents(base, taskAt(base), later, ex, "reset", "base-run", "reset-run", resetAt,
		func(int64, int64) bool { return false })
	if err != nil {
		return nil, err
	}
	n := len(base) + 2 // the reset's started and failed events
	if len(events) < n || events[n-1].GetEventType() != enumspb.EVENT_TYPE_WORKFLOW_TASK_FAILED {
		t.Fatalf("the reset run: %v", events)
	}
	return events[n:], nil
}

// requireEvents checks events against want, event for event, apart from
// their task IDs.
func requireEvents(t *testing.T, what string, events []*historypb.HistoryEvent, want ...*historypb.HistoryEvent) {
	t.Helper()
	if len(events) != len(want) {
		t.Fatalf("%s: %d events, want %d: %v", what, len(events), len(want), events)
	}
	for i, e := range events {
		got := proto.Clone(e).(*historypb.HistoryEvent)
		got.TaskId = 0
		if !proto.Equal(got, want[i]) {
			t.Fatalf("%s: event %d is\n%v\nwant\n%v", what, i, got, want[i])
		}
	}
}

func eventWithID(id int64, attrs proto.Message) *historypb.HistoryEvent {
	e := newEvent(resetAt, attrs)
	e.EventId = id
	return e
}

// TestResetReappliesChildEvents: as the server's reapplyChildEvents, the
// events after the reset point of a child that the reset run has pending
// are written again through the child's info: its start, with the run's
// namespace and the event's type and header, then its close, with the
// run's namespace, the child's type and the run's started event.
func TestResetReappliesChildEvents(t *testing.T) {
	header := &commonpb.Header{Fields: map[string]*commonpb.Payload{"h": {Data: []byte("v")}}}
	result := &commonpb.Payloads{Payloads: []*commonpb.Payload{{Data: []byte("r")}}}
	failure := &failurepb.Failure{Message: "broke"}
	details := &commonpb.Payloads{Payloads: []*commonpb.Payload{{Data: []byte("d")}}}
	started := newEvent(resetAt, &historypb.ChildWorkflowExecutionStartedEventAttributes{
		Namespace: "elsewhere", InitiatedEventId: 5, WorkflowExecution: childExecution,
		WorkflowType: &commonpb.WorkflowType{Name: "ct-as-started"}, Header: header,
	})
	other := &commonpb.WorkflowType{Name: "ct-as-closed"}
	for _, c := range []struct {
		name        string
		close, want proto.Message
	}{
		{"completed",
			&historypb.ChildWorkflowExecutionCompletedEventAttributes{Namespace: "elsewhere", InitiatedEventId: 5, StartedEventId: 99, WorkflowExecution: childExecution, WorkflowType: other, Result: result},
			&historypb.ChildWorkflowExecutionCompletedEventAttributes{Namespace: "default", NamespaceId: "ns-id", InitiatedEventId: 5, StartedEventId: 10, WorkflowExecution: childExecution, WorkflowType: &commonpb.WorkflowType{Name: "ct"}, Result: result}},
		{"failed",
			&historypb.ChildWorkflowExecutionFailedEventAttributes{InitiatedEventId: 5, StartedEventId: 99, WorkflowExecution: childExecution, WorkflowType: other, Failure: failure, RetryState: enumspb.RETRY_STATE_NON_RETRYABLE_FAILURE},
			&historypb.ChildWorkflowExecutionFailedEventAttributes{Namespace: "default", NamespaceId: "ns-id", InitiatedEventId: 5, StartedEventId: 10, WorkflowExecution: childExecution, WorkflowType: &commonpb.WorkflowType{Name: "ct"}, Failure: failure, RetryState: enumspb.RETRY_STATE_NON_RETRYABLE_FAILURE}},
		{"canceled",
			&historypb.ChildWorkflowExecutionCanceledEventAttributes{InitiatedEventId: 5, StartedEventId: 99, WorkflowExecution: childExecution, WorkflowType: other, Details: details},
			&historypb.ChildWorkflowExecutionCanceledEventAttributes{Namespace: "default", NamespaceId: "ns-id", InitiatedEventId: 5, StartedEventId: 10, WorkflowExecution: childExecution, WorkflowType: &commonpb.WorkflowType{Name: "ct"}, Details: details}},
		{"timed out",
			&historypb.ChildWorkflowExecutionTimedOutEventAttributes{InitiatedEventId: 5, StartedEventId: 99, WorkflowExecution: childExecution, WorkflowType: other, RetryState: enumspb.RETRY_STATE_TIMEOUT},
			&historypb.ChildWorkflowExecutionTimedOutEventAttributes{Namespace: "default", NamespaceId: "ns-id", InitiatedEventId: 5, StartedEventId: 10, WorkflowExecution: childExecution, WorkflowType: &commonpb.WorkflowType{Name: "ct"}, RetryState: enumspb.RETRY_STATE_TIMEOUT}},
		{"terminated",
			&historypb.ChildWorkflowExecutionTerminatedEventAttributes{InitiatedEventId: 5, StartedEventId: 99, WorkflowExecution: childExecution, WorkflowType: other},
			&historypb.ChildWorkflowExecutionTerminatedEventAttributes{Namespace: "default", NamespaceId: "ns-id", InitiatedEventId: 5, StartedEventId: 10, WorkflowExecution: childExecution, WorkflowType: &commonpb.WorkflowType{Name: "ct"}}},
	} {
		t.Run(c.name, func(t *testing.T) {
			base := childBase(false) // the prefix: 1..7, the child initiated at 5 and not started
			later := []*historypb.HistoryEvent{
				started,
				newEvent(resetAt, &historypb.WorkflowTaskStartedEventAttributes{ScheduledEventId: 7}),
				newEvent(resetAt, &historypb.WorkflowTaskCompletedEventAttributes{ScheduledEventId: 7, StartedEventId: 9}),
				newEvent(resetAt, c.close),
				newEvent(resetAt, &historypb.WorkflowTaskScheduledEventAttributes{Attempt: 1}),
			}
			// The reset run: 1..7, 8 started, 9 failed, then the child's
			// start at 10 and its close at 11, whatever the exclusions.
			got, err := resetOf(t, base, later, map[enumspb.ResetReapplyExcludeType]bool{
				enumspb.RESET_REAPPLY_EXCLUDE_TYPE_SIGNAL: true,
			})
			if err != nil {
				t.Fatalf("reset: %v", err)
			}
			requireEvents(t, "the reapplied events", got,
				eventWithID(10, &historypb.ChildWorkflowExecutionStartedEventAttributes{
					Namespace: "default", NamespaceId: "ns-id", InitiatedEventId: 5, WorkflowExecution: childExecution,
					WorkflowType: &commonpb.WorkflowType{Name: "ct-as-started"}, Header: header,
				}),
				eventWithID(11, c.want))
		})
	}
}

// TestResetReappliesAChildStartFailure: a child's start failure after the
// point is written again with the run's namespace and no workflow task
// completed event ID, as AddStartChildWorkflowExecutionFailedEvent writes
// it; the child is then no longer pending.
func TestResetReappliesAChildStartFailure(t *testing.T) {
	failed := newEvent(resetAt, &historypb.StartChildWorkflowExecutionFailedEventAttributes{
		Namespace: "elsewhere", WorkflowId: "c1", WorkflowType: &commonpb.WorkflowType{Name: "ct-as-failed"},
		Cause:            enumspb.START_CHILD_WORKFLOW_EXECUTION_FAILED_CAUSE_WORKFLOW_ALREADY_EXISTS,
		Control:          "ctl-as-failed",                    //nolint:staticcheck // as the server writes it
		InitiatedEventId: 5, WorkflowTaskCompletedEventId: 4, //nolint:staticcheck // as the server wrote it
	})
	later := []*historypb.HistoryEvent{failed, newEvent(resetAt, &historypb.ChildWorkflowExecutionStartedEventAttributes{
		InitiatedEventId: 5, WorkflowExecution: childExecution,
	})}
	got, err := resetOf(t, childBase(false), later, nil)
	if err != nil {
		t.Fatalf("reset: %v", err)
	}
	requireEvents(t, "the reapplied events", got, eventWithID(10, &historypb.StartChildWorkflowExecutionFailedEventAttributes{
		Namespace: "default", NamespaceId: "ns-id", WorkflowId: "c1", WorkflowType: &commonpb.WorkflowType{Name: "ct-as-failed"},
		Cause:            enumspb.START_CHILD_WORKFLOW_EXECUTION_FAILED_CAUSE_WORKFLOW_ALREADY_EXISTS,
		Control:          "ctl-as-failed", //nolint:staticcheck // as the server writes it
		InitiatedEventId: 5,
	}))
}

// TestResetSkipsChildEventsItHasNoChildFor: the events of a child the
// reset run does not have pending, and a start of a child it has the
// start of, are not reapplied; with every type excluded nothing is.
func TestResetSkipsChildEventsItHasNoChildFor(t *testing.T) {
	unknown := newEvent(resetAt, &historypb.ChildWorkflowExecutionCompletedEventAttributes{InitiatedEventId: 3, WorkflowExecution: childExecution})
	again := newEvent(resetAt, &historypb.ChildWorkflowExecutionStartedEventAttributes{InitiatedEventId: 5, WorkflowExecution: childExecution})
	got, err := resetOf(t, childBase(true), []*historypb.HistoryEvent{unknown, again}, nil)
	if err != nil {
		t.Fatalf("reset: %v", err)
	}
	requireEvents(t, "the reapplied events", got)
	all := map[enumspb.ResetReapplyExcludeType]bool{}
	for v := range enumspb.ResetReapplyExcludeType_name {
		if v != 0 {
			all[enumspb.ResetReapplyExcludeType(v)] = true
		}
	}
	closed := newEvent(resetAt, &historypb.ChildWorkflowExecutionTerminatedEventAttributes{InitiatedEventId: 5, WorkflowExecution: childExecution})
	if got, err = resetOf(t, childBase(true), []*historypb.HistoryEvent{closed}, all); err != nil {
		t.Fatalf("reset excluding all: %v", err)
	}
	requireEvents(t, "the reapplied events with all types excluded", got)
}

// TestResetFailsOnAChildEventItCannotApply: as on the server, whose
// mutable state refuses the event (createInternalServerError), a start
// failure of a child the reset run has the start of, and a close of a
// child it has no start of, fail the reset. Such events come from a run
// that continued the base run as new and initiated a child with the same
// event ID.
func TestResetFailsOnAChildEventItCannotApply(t *testing.T) {
	for _, c := range []struct {
		started bool
		event   proto.Message
		message string
	}{
		{true, &historypb.StartChildWorkflowExecutionFailedEventAttributes{InitiatedEventId: 5}, "add-childworkflow-initiation-failed-event operation failed"},
		{false, &historypb.ChildWorkflowExecutionCompletedEventAttributes{InitiatedEventId: 5}, "add-childworkflow-completed-event operation failed"},
		{false, &historypb.ChildWorkflowExecutionFailedEventAttributes{InitiatedEventId: 5}, "add-childworkflow-failed-event operation failed"},
		{false, &historypb.ChildWorkflowExecutionCanceledEventAttributes{InitiatedEventId: 5}, "add-childworkflow-canceled-event operation failed"},
		{false, &historypb.ChildWorkflowExecutionTimedOutEventAttributes{InitiatedEventId: 5}, "add-childworkflow-timedout-event operation failed"},
		{false, &historypb.ChildWorkflowExecutionTerminatedEventAttributes{InitiatedEventId: 5}, "add-childworkflow-terminated-event operation failed"},
	} {
		_, err := resetOf(t, childBase(c.started), []*historypb.HistoryEvent{newEvent(resetAt, c.event)}, nil)
		var internal *serviceerror.Internal
		if !errors.As(err, &internal) || internal.Message != c.message {
			t.Errorf("reset with %T: %v, want Internal %q", c.event, err, c.message)
		}
	}
}
