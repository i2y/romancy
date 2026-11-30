package temporalcompat

import (
	"encoding/json"
	"fmt"
	"strings"
	"time"

	commonpb "go.temporal.io/api/common/v1"
	enumspb "go.temporal.io/api/enums/v1"
	historypb "go.temporal.io/api/history/v1"
	sdkpb "go.temporal.io/api/sdk/v1"
	taskqueuepb "go.temporal.io/api/taskqueue/v1"
	"go.temporal.io/api/workflowservice/v1"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/durationpb"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// newEvent wraps event attributes into a history event without an ID.
func newEvent(t time.Time, attrs proto.Message) *historypb.HistoryEvent {
	e := &historypb.HistoryEvent{EventTime: timestamppb.New(t.UTC())}
	switch a := attrs.(type) {
	case *historypb.WorkflowExecutionStartedEventAttributes:
		e.EventType = enumspb.EVENT_TYPE_WORKFLOW_EXECUTION_STARTED
		e.Attributes = &historypb.HistoryEvent_WorkflowExecutionStartedEventAttributes{WorkflowExecutionStartedEventAttributes: a}
	case *historypb.WorkflowTaskScheduledEventAttributes:
		e.EventType = enumspb.EVENT_TYPE_WORKFLOW_TASK_SCHEDULED
		e.Attributes = &historypb.HistoryEvent_WorkflowTaskScheduledEventAttributes{WorkflowTaskScheduledEventAttributes: a}
	case *historypb.WorkflowTaskStartedEventAttributes:
		e.EventType = enumspb.EVENT_TYPE_WORKFLOW_TASK_STARTED
		e.Attributes = &historypb.HistoryEvent_WorkflowTaskStartedEventAttributes{WorkflowTaskStartedEventAttributes: a}
	case *historypb.WorkflowTaskCompletedEventAttributes:
		e.EventType = enumspb.EVENT_TYPE_WORKFLOW_TASK_COMPLETED
		e.Attributes = &historypb.HistoryEvent_WorkflowTaskCompletedEventAttributes{WorkflowTaskCompletedEventAttributes: a}
	case *historypb.WorkflowTaskFailedEventAttributes:
		e.EventType = enumspb.EVENT_TYPE_WORKFLOW_TASK_FAILED
		e.Attributes = &historypb.HistoryEvent_WorkflowTaskFailedEventAttributes{WorkflowTaskFailedEventAttributes: a}
	case *historypb.WorkflowTaskTimedOutEventAttributes:
		e.EventType = enumspb.EVENT_TYPE_WORKFLOW_TASK_TIMED_OUT
		e.Attributes = &historypb.HistoryEvent_WorkflowTaskTimedOutEventAttributes{WorkflowTaskTimedOutEventAttributes: a}
	case *historypb.ActivityTaskScheduledEventAttributes:
		e.EventType = enumspb.EVENT_TYPE_ACTIVITY_TASK_SCHEDULED
		e.Attributes = &historypb.HistoryEvent_ActivityTaskScheduledEventAttributes{ActivityTaskScheduledEventAttributes: a}
	case *historypb.ActivityTaskStartedEventAttributes:
		e.EventType = enumspb.EVENT_TYPE_ACTIVITY_TASK_STARTED
		e.Attributes = &historypb.HistoryEvent_ActivityTaskStartedEventAttributes{ActivityTaskStartedEventAttributes: a}
	case *historypb.ActivityTaskCompletedEventAttributes:
		e.EventType = enumspb.EVENT_TYPE_ACTIVITY_TASK_COMPLETED
		e.Attributes = &historypb.HistoryEvent_ActivityTaskCompletedEventAttributes{ActivityTaskCompletedEventAttributes: a}
	case *historypb.ActivityTaskFailedEventAttributes:
		e.EventType = enumspb.EVENT_TYPE_ACTIVITY_TASK_FAILED
		e.Attributes = &historypb.HistoryEvent_ActivityTaskFailedEventAttributes{ActivityTaskFailedEventAttributes: a}
	case *historypb.ActivityTaskTimedOutEventAttributes:
		e.EventType = enumspb.EVENT_TYPE_ACTIVITY_TASK_TIMED_OUT
		e.Attributes = &historypb.HistoryEvent_ActivityTaskTimedOutEventAttributes{ActivityTaskTimedOutEventAttributes: a}
	case *historypb.ActivityTaskCancelRequestedEventAttributes:
		e.EventType = enumspb.EVENT_TYPE_ACTIVITY_TASK_CANCEL_REQUESTED
		e.Attributes = &historypb.HistoryEvent_ActivityTaskCancelRequestedEventAttributes{ActivityTaskCancelRequestedEventAttributes: a}
	case *historypb.ActivityTaskCanceledEventAttributes:
		e.EventType = enumspb.EVENT_TYPE_ACTIVITY_TASK_CANCELED
		e.Attributes = &historypb.HistoryEvent_ActivityTaskCanceledEventAttributes{ActivityTaskCanceledEventAttributes: a}
	case *historypb.TimerStartedEventAttributes:
		e.EventType = enumspb.EVENT_TYPE_TIMER_STARTED
		e.Attributes = &historypb.HistoryEvent_TimerStartedEventAttributes{TimerStartedEventAttributes: a}
	case *historypb.TimerFiredEventAttributes:
		e.EventType = enumspb.EVENT_TYPE_TIMER_FIRED
		e.Attributes = &historypb.HistoryEvent_TimerFiredEventAttributes{TimerFiredEventAttributes: a}
	case *historypb.TimerCanceledEventAttributes:
		e.EventType = enumspb.EVENT_TYPE_TIMER_CANCELED
		e.Attributes = &historypb.HistoryEvent_TimerCanceledEventAttributes{TimerCanceledEventAttributes: a}
	case *historypb.MarkerRecordedEventAttributes:
		e.EventType = enumspb.EVENT_TYPE_MARKER_RECORDED
		e.Attributes = &historypb.HistoryEvent_MarkerRecordedEventAttributes{MarkerRecordedEventAttributes: a}
	case *historypb.WorkflowExecutionSignaledEventAttributes:
		e.EventType = enumspb.EVENT_TYPE_WORKFLOW_EXECUTION_SIGNALED
		e.Attributes = &historypb.HistoryEvent_WorkflowExecutionSignaledEventAttributes{WorkflowExecutionSignaledEventAttributes: a}
	case *historypb.WorkflowExecutionCancelRequestedEventAttributes:
		e.EventType = enumspb.EVENT_TYPE_WORKFLOW_EXECUTION_CANCEL_REQUESTED
		e.Attributes = &historypb.HistoryEvent_WorkflowExecutionCancelRequestedEventAttributes{WorkflowExecutionCancelRequestedEventAttributes: a}
	case *historypb.WorkflowExecutionCompletedEventAttributes:
		e.EventType = enumspb.EVENT_TYPE_WORKFLOW_EXECUTION_COMPLETED
		e.Attributes = &historypb.HistoryEvent_WorkflowExecutionCompletedEventAttributes{WorkflowExecutionCompletedEventAttributes: a}
	case *historypb.WorkflowExecutionFailedEventAttributes:
		e.EventType = enumspb.EVENT_TYPE_WORKFLOW_EXECUTION_FAILED
		e.Attributes = &historypb.HistoryEvent_WorkflowExecutionFailedEventAttributes{WorkflowExecutionFailedEventAttributes: a}
	case *historypb.WorkflowExecutionCanceledEventAttributes:
		e.EventType = enumspb.EVENT_TYPE_WORKFLOW_EXECUTION_CANCELED
		e.Attributes = &historypb.HistoryEvent_WorkflowExecutionCanceledEventAttributes{WorkflowExecutionCanceledEventAttributes: a}
	case *historypb.WorkflowExecutionContinuedAsNewEventAttributes:
		e.EventType = enumspb.EVENT_TYPE_WORKFLOW_EXECUTION_CONTINUED_AS_NEW
		e.Attributes = &historypb.HistoryEvent_WorkflowExecutionContinuedAsNewEventAttributes{WorkflowExecutionContinuedAsNewEventAttributes: a}
	case *historypb.WorkflowExecutionTimedOutEventAttributes:
		e.EventType = enumspb.EVENT_TYPE_WORKFLOW_EXECUTION_TIMED_OUT
		e.Attributes = &historypb.HistoryEvent_WorkflowExecutionTimedOutEventAttributes{WorkflowExecutionTimedOutEventAttributes: a}
	case *historypb.WorkflowExecutionTerminatedEventAttributes:
		e.EventType = enumspb.EVENT_TYPE_WORKFLOW_EXECUTION_TERMINATED
		e.Attributes = &historypb.HistoryEvent_WorkflowExecutionTerminatedEventAttributes{WorkflowExecutionTerminatedEventAttributes: a}
	case *historypb.UpsertWorkflowSearchAttributesEventAttributes:
		e.EventType = enumspb.EVENT_TYPE_UPSERT_WORKFLOW_SEARCH_ATTRIBUTES
		e.Attributes = &historypb.HistoryEvent_UpsertWorkflowSearchAttributesEventAttributes{UpsertWorkflowSearchAttributesEventAttributes: a}
	case *historypb.WorkflowPropertiesModifiedEventAttributes:
		e.EventType = enumspb.EVENT_TYPE_WORKFLOW_PROPERTIES_MODIFIED
		e.Attributes = &historypb.HistoryEvent_WorkflowPropertiesModifiedEventAttributes{WorkflowPropertiesModifiedEventAttributes: a}
	case *historypb.StartChildWorkflowExecutionInitiatedEventAttributes:
		e.EventType = enumspb.EVENT_TYPE_START_CHILD_WORKFLOW_EXECUTION_INITIATED
		e.Attributes = &historypb.HistoryEvent_StartChildWorkflowExecutionInitiatedEventAttributes{StartChildWorkflowExecutionInitiatedEventAttributes: a}
	case *historypb.StartChildWorkflowExecutionFailedEventAttributes:
		e.EventType = enumspb.EVENT_TYPE_START_CHILD_WORKFLOW_EXECUTION_FAILED
		e.Attributes = &historypb.HistoryEvent_StartChildWorkflowExecutionFailedEventAttributes{StartChildWorkflowExecutionFailedEventAttributes: a}
	case *historypb.ChildWorkflowExecutionStartedEventAttributes:
		e.EventType = enumspb.EVENT_TYPE_CHILD_WORKFLOW_EXECUTION_STARTED
		e.Attributes = &historypb.HistoryEvent_ChildWorkflowExecutionStartedEventAttributes{ChildWorkflowExecutionStartedEventAttributes: a}
	case *historypb.ChildWorkflowExecutionCompletedEventAttributes:
		e.EventType = enumspb.EVENT_TYPE_CHILD_WORKFLOW_EXECUTION_COMPLETED
		e.Attributes = &historypb.HistoryEvent_ChildWorkflowExecutionCompletedEventAttributes{ChildWorkflowExecutionCompletedEventAttributes: a}
	case *historypb.ChildWorkflowExecutionFailedEventAttributes:
		e.EventType = enumspb.EVENT_TYPE_CHILD_WORKFLOW_EXECUTION_FAILED
		e.Attributes = &historypb.HistoryEvent_ChildWorkflowExecutionFailedEventAttributes{ChildWorkflowExecutionFailedEventAttributes: a}
	case *historypb.ChildWorkflowExecutionCanceledEventAttributes:
		e.EventType = enumspb.EVENT_TYPE_CHILD_WORKFLOW_EXECUTION_CANCELED
		e.Attributes = &historypb.HistoryEvent_ChildWorkflowExecutionCanceledEventAttributes{ChildWorkflowExecutionCanceledEventAttributes: a}
	case *historypb.ChildWorkflowExecutionTimedOutEventAttributes:
		e.EventType = enumspb.EVENT_TYPE_CHILD_WORKFLOW_EXECUTION_TIMED_OUT
		e.Attributes = &historypb.HistoryEvent_ChildWorkflowExecutionTimedOutEventAttributes{ChildWorkflowExecutionTimedOutEventAttributes: a}
	case *historypb.ChildWorkflowExecutionTerminatedEventAttributes:
		e.EventType = enumspb.EVENT_TYPE_CHILD_WORKFLOW_EXECUTION_TERMINATED
		e.Attributes = &historypb.HistoryEvent_ChildWorkflowExecutionTerminatedEventAttributes{ChildWorkflowExecutionTerminatedEventAttributes: a}
	case *historypb.SignalExternalWorkflowExecutionInitiatedEventAttributes:
		e.EventType = enumspb.EVENT_TYPE_SIGNAL_EXTERNAL_WORKFLOW_EXECUTION_INITIATED
		e.Attributes = &historypb.HistoryEvent_SignalExternalWorkflowExecutionInitiatedEventAttributes{SignalExternalWorkflowExecutionInitiatedEventAttributes: a}
	case *historypb.SignalExternalWorkflowExecutionFailedEventAttributes:
		e.EventType = enumspb.EVENT_TYPE_SIGNAL_EXTERNAL_WORKFLOW_EXECUTION_FAILED
		e.Attributes = &historypb.HistoryEvent_SignalExternalWorkflowExecutionFailedEventAttributes{SignalExternalWorkflowExecutionFailedEventAttributes: a}
	case *historypb.ExternalWorkflowExecutionSignaledEventAttributes:
		e.EventType = enumspb.EVENT_TYPE_EXTERNAL_WORKFLOW_EXECUTION_SIGNALED
		e.Attributes = &historypb.HistoryEvent_ExternalWorkflowExecutionSignaledEventAttributes{ExternalWorkflowExecutionSignaledEventAttributes: a}
	case *historypb.RequestCancelExternalWorkflowExecutionInitiatedEventAttributes:
		e.EventType = enumspb.EVENT_TYPE_REQUEST_CANCEL_EXTERNAL_WORKFLOW_EXECUTION_INITIATED
		e.Attributes = &historypb.HistoryEvent_RequestCancelExternalWorkflowExecutionInitiatedEventAttributes{RequestCancelExternalWorkflowExecutionInitiatedEventAttributes: a}
	case *historypb.RequestCancelExternalWorkflowExecutionFailedEventAttributes:
		e.EventType = enumspb.EVENT_TYPE_REQUEST_CANCEL_EXTERNAL_WORKFLOW_EXECUTION_FAILED
		e.Attributes = &historypb.HistoryEvent_RequestCancelExternalWorkflowExecutionFailedEventAttributes{RequestCancelExternalWorkflowExecutionFailedEventAttributes: a}
	case *historypb.ExternalWorkflowExecutionCancelRequestedEventAttributes:
		e.EventType = enumspb.EVENT_TYPE_EXTERNAL_WORKFLOW_EXECUTION_CANCEL_REQUESTED
		e.Attributes = &historypb.HistoryEvent_ExternalWorkflowExecutionCancelRequestedEventAttributes{ExternalWorkflowExecutionCancelRequestedEventAttributes: a}
	case *historypb.WorkflowExecutionUpdateAdmittedEventAttributes:
		e.EventType = enumspb.EVENT_TYPE_WORKFLOW_EXECUTION_UPDATE_ADMITTED
		e.Attributes = &historypb.HistoryEvent_WorkflowExecutionUpdateAdmittedEventAttributes{WorkflowExecutionUpdateAdmittedEventAttributes: a}
	case *historypb.WorkflowExecutionUpdateAcceptedEventAttributes:
		e.EventType = enumspb.EVENT_TYPE_WORKFLOW_EXECUTION_UPDATE_ACCEPTED
		e.Attributes = &historypb.HistoryEvent_WorkflowExecutionUpdateAcceptedEventAttributes{WorkflowExecutionUpdateAcceptedEventAttributes: a}
	case *historypb.WorkflowExecutionUpdateCompletedEventAttributes:
		e.EventType = enumspb.EVENT_TYPE_WORKFLOW_EXECUTION_UPDATE_COMPLETED
		e.Attributes = &historypb.HistoryEvent_WorkflowExecutionUpdateCompletedEventAttributes{WorkflowExecutionUpdateCompletedEventAttributes: a}
	case *historypb.WorkflowExecutionOptionsUpdatedEventAttributes:
		e.EventType = enumspb.EVENT_TYPE_WORKFLOW_EXECUTION_OPTIONS_UPDATED
		e.Attributes = &historypb.HistoryEvent_WorkflowExecutionOptionsUpdatedEventAttributes{WorkflowExecutionOptionsUpdatedEventAttributes: a}
	default:
		panic(fmt.Sprintf("newEvent: unsupported attributes %T", attrs))
	}
	return e
}

// startedEvent is event 1 of a run.
func startedEvent(in StartInput, attrs *historypb.WorkflowExecutionStartedEventAttributes) *historypb.HistoryEvent {
	e := newEvent(in.StartTime, proto.Clone(attrs).(*historypb.WorkflowExecutionStartedEventAttributes))
	e.EventId, e.TaskId = 1, in.TaskID
	e.Links = decodeLinks(in.Links)
	if len(in.UserMetadata) > 0 {
		md := &sdkpb.UserMetadata{}
		if err := protojson.Unmarshal(in.UserMetadata, md); err == nil {
			e.UserMetadata = md
		}
	}
	return e
}

// maxWorkflowTaskTimeout is the server's cap on a workflow task timeout.
const maxWorkflowTaskTimeout = 120 * time.Second

// startAttrs are event 1 of a run a client starts: the request, with the
// server's defaults filled in. The first task waits for a start delay or
// for a cron schedule's first time.
func startAttrs(req *workflowservice.StartWorkflowExecutionRequest, runID string, now time.Time) (*historypb.WorkflowExecutionStartedEventAttributes, error) {
	wt := req.GetWorkflowTaskTimeout().AsDuration()
	if wt <= 0 {
		wt = defaultWorkflowTaskTimeout
	}
	wt = min(wt, maxWorkflowTaskTimeout)
	exec, runT := req.GetWorkflowExecutionTimeout().AsDuration(), req.GetWorkflowRunTimeout().AsDuration()
	if exec > 0 && (runT <= 0 || runT > exec) {
		runT = exec // the run timeout defaults to, and is capped by, the execution timeout
	}
	attrs := &historypb.WorkflowExecutionStartedEventAttributes{
		WorkflowId:             req.GetWorkflowId(),
		WorkflowType:           req.GetWorkflowType(),
		TaskQueue:              &taskqueuepb.TaskQueue{Name: req.GetTaskQueue().GetName(), Kind: enumspb.TASK_QUEUE_KIND_NORMAL},
		Header:                 req.GetHeader(),
		Input:                  req.GetInput(),
		WorkflowTaskTimeout:    durationpb.New(wt),
		OriginalExecutionRunId: runID,
		FirstExecutionRunId:    runID,
		Identity:               req.GetIdentity(),
		Attempt:                1,
		CronSchedule:           req.GetCronSchedule(),
		Memo:                   req.GetMemo(),
		SearchAttributes:       req.GetSearchAttributes(),
		Priority:               req.GetPriority(),
		// A schedule's start carries the last completion state.
		LastCompletionResult: req.GetLastCompletionResult(),
		ContinuedFailure:     req.GetContinuedFailure(),
	}
	if req.GetCronSchedule() != "" {
		// As a Temporal server (CreateHistoryStartWorkflowRequest): the
		// first run of a cron workflow is the cron schedule's.
		attrs.Initiator = enumspb.CONTINUE_AS_NEW_INITIATOR_CRON_SCHEDULE
	}
	if exec > 0 {
		attrs.WorkflowExecutionTimeout = durationpb.New(exec)
	}
	if runT > 0 {
		attrs.WorkflowRunTimeout = durationpb.New(runT)
	}
	if p := req.GetRetryPolicy(); p != nil {
		attrs.RetryPolicy = withRetryDefaults(p)
	}
	var wait time.Duration
	switch {
	case req.GetCronSchedule() != "" && req.GetWorkflowStartDelay().AsDuration() > 0:
		return nil, errInvalid("CronSchedule and WorkflowStartDelay may not be used together")
	case req.GetCronSchedule() != "":
		d, err := cronBackoff(req.GetCronSchedule(), now, now)
		if err != nil {
			return nil, errInvalid("invalid CronSchedule %q: %v", req.GetCronSchedule(), err)
		}
		wait = d
	default:
		wait = req.GetWorkflowStartDelay().AsDuration()
	}
	if wait > 0 {
		attrs.FirstWorkflowTaskBackoff = durationpb.New(wait)
	}
	if exec > 0 {
		attrs.WorkflowExecutionExpirationTime = timestamppb.New(now.Add(wait + exec))
	}
	return attrs, nil
}

// linkStarted points each activity close event at the ActivityTaskStarted
// event just before it: both are written when the last attempt ends, as on
// a Temporal server.
func linkStarted(events []*historypb.HistoryEvent) {
	for i := 1; i < len(events); i++ {
		prev := events[i-1].GetActivityTaskStartedEventAttributes()
		if prev == nil {
			continue
		}
		sched, started := prev.GetScheduledEventId(), events[i-1].GetEventId()
		switch a := events[i].Attributes.(type) {
		case *historypb.HistoryEvent_ActivityTaskCompletedEventAttributes:
			if a.ActivityTaskCompletedEventAttributes.ScheduledEventId == sched {
				a.ActivityTaskCompletedEventAttributes.StartedEventId = started
			}
		case *historypb.HistoryEvent_ActivityTaskFailedEventAttributes:
			if a.ActivityTaskFailedEventAttributes.ScheduledEventId == sched {
				a.ActivityTaskFailedEventAttributes.StartedEventId = started
			}
		case *historypb.HistoryEvent_ActivityTaskTimedOutEventAttributes:
			if a.ActivityTaskTimedOutEventAttributes.ScheduledEventId == sched {
				a.ActivityTaskTimedOutEventAttributes.StartedEventId = started
			}
		case *historypb.HistoryEvent_ActivityTaskCanceledEventAttributes:
			if a.ActivityTaskCanceledEventAttributes.ScheduledEventId == sched {
				a.ActivityTaskCanceledEventAttributes.StartedEventId = started
			}
		}
	}
}

// activityScheduledID is the ScheduledEventId an activity event refers to.
func activityScheduledID(e *historypb.HistoryEvent) int64 {
	switch a := e.Attributes.(type) {
	case *historypb.HistoryEvent_ActivityTaskStartedEventAttributes:
		return a.ActivityTaskStartedEventAttributes.GetScheduledEventId()
	case *historypb.HistoryEvent_ActivityTaskCompletedEventAttributes:
		return a.ActivityTaskCompletedEventAttributes.GetScheduledEventId()
	case *historypb.HistoryEvent_ActivityTaskFailedEventAttributes:
		return a.ActivityTaskFailedEventAttributes.GetScheduledEventId()
	case *historypb.HistoryEvent_ActivityTaskTimedOutEventAttributes:
		return a.ActivityTaskTimedOutEventAttributes.GetScheduledEventId()
	case *historypb.HistoryEvent_ActivityTaskCanceledEventAttributes:
		return a.ActivityTaskCanceledEventAttributes.GetScheduledEventId()
	case *historypb.HistoryEvent_ActivityTaskCancelRequestedEventAttributes:
		return a.ActivityTaskCancelRequestedEventAttributes.GetScheduledEventId()
	}
	return 0
}

func isClose(t enumspb.EventType) bool {
	switch t {
	case enumspb.EVENT_TYPE_WORKFLOW_EXECUTION_COMPLETED, enumspb.EVENT_TYPE_WORKFLOW_EXECUTION_FAILED,
		enumspb.EVENT_TYPE_WORKFLOW_EXECUTION_CANCELED, enumspb.EVENT_TYPE_WORKFLOW_EXECUTION_TERMINATED,
		enumspb.EVENT_TYPE_WORKFLOW_EXECUTION_TIMED_OUT, enumspb.EVENT_TYPE_WORKFLOW_EXECUTION_CONTINUED_AS_NEW:
		return true
	}
	return false
}

// withRetryDefaults fills a retry policy the way the server does.
func withRetryDefaults(p *commonpb.RetryPolicy) *commonpb.RetryPolicy {
	out := &commonpb.RetryPolicy{}
	if p != nil {
		out = proto.Clone(p).(*commonpb.RetryPolicy)
	}
	if out.InitialInterval == nil || out.InitialInterval.AsDuration() <= 0 {
		out.InitialInterval = durationpb.New(time.Second)
	}
	if out.BackoffCoefficient < 1 {
		out.BackoffCoefficient = 2
	}
	if out.MaximumInterval == nil || out.MaximumInterval.AsDuration() <= 0 {
		out.MaximumInterval = durationpb.New(100 * out.InitialInterval.AsDuration())
	}
	return out
}

// describe is a compact form of an event for logs and reports.
func describe(e *historypb.HistoryEvent) string {
	name := e.EventType.String()
	switch a := e.Attributes.(type) {
	case *historypb.HistoryEvent_ActivityTaskScheduledEventAttributes:
		return fmt.Sprintf("%d %s(%s)", e.EventId, name, a.ActivityTaskScheduledEventAttributes.GetActivityType().GetName())
	case *historypb.HistoryEvent_ActivityTaskStartedEventAttributes:
		at := a.ActivityTaskStartedEventAttributes
		if f := at.GetLastFailure(); f != nil {
			return fmt.Sprintf("%d %s(attempt %d, last failure: %s)", e.EventId, name, at.GetAttempt(), f.GetMessage())
		}
		return fmt.Sprintf("%d %s(attempt %d)", e.EventId, name, at.GetAttempt())
	case *historypb.HistoryEvent_TimerStartedEventAttributes:
		return fmt.Sprintf("%d %s(%s)", e.EventId, name, a.TimerStartedEventAttributes.GetStartToFireTimeout().AsDuration())
	case *historypb.HistoryEvent_MarkerRecordedEventAttributes:
		return fmt.Sprintf("%d %s(%s)", e.EventId, name, a.MarkerRecordedEventAttributes.GetMarkerName())
	case *historypb.HistoryEvent_WorkflowExecutionSignaledEventAttributes:
		return fmt.Sprintf("%d %s(%s)", e.EventId, name, a.WorkflowExecutionSignaledEventAttributes.GetSignalName())
	case *historypb.HistoryEvent_WorkflowTaskScheduledEventAttributes:
		var parts []string
		if a.WorkflowTaskScheduledEventAttributes.GetTaskQueue().GetKind() == enumspb.TASK_QUEUE_KIND_STICKY {
			parts = append(parts, "sticky")
		}
		if n := a.WorkflowTaskScheduledEventAttributes.GetAttempt(); n > 1 {
			parts = append(parts, fmt.Sprintf("attempt %d", n))
		}
		if len(parts) > 0 {
			return fmt.Sprintf("%d %s(%s)", e.EventId, name, strings.Join(parts, ", "))
		}
	case *historypb.HistoryEvent_WorkflowTaskFailedEventAttributes:
		return fmt.Sprintf("%d %s(%s)", e.EventId, name, a.WorkflowTaskFailedEventAttributes.GetCause())
	case *historypb.HistoryEvent_WorkflowTaskTimedOutEventAttributes:
		return fmt.Sprintf("%d %s(%s)", e.EventId, name, a.WorkflowTaskTimedOutEventAttributes.GetTimeoutType())
	case *historypb.HistoryEvent_ActivityTaskTimedOutEventAttributes:
		at := a.ActivityTaskTimedOutEventAttributes
		return fmt.Sprintf("%d %s(%s, %s)", e.EventId, name,
			at.GetFailure().GetTimeoutFailureInfo().GetTimeoutType(), at.GetRetryState())
	case *historypb.HistoryEvent_ActivityTaskFailedEventAttributes:
		return fmt.Sprintf("%d %s(%s)", e.EventId, name, a.ActivityTaskFailedEventAttributes.GetRetryState())
	case *historypb.HistoryEvent_StartChildWorkflowExecutionInitiatedEventAttributes:
		at := a.StartChildWorkflowExecutionInitiatedEventAttributes
		return fmt.Sprintf("%d %s(%s %s)", e.EventId, name, at.GetWorkflowType().GetName(), at.GetWorkflowId())
	case *historypb.HistoryEvent_SignalExternalWorkflowExecutionInitiatedEventAttributes:
		at := a.SignalExternalWorkflowExecutionInitiatedEventAttributes
		return fmt.Sprintf("%d %s(%s to %s)", e.EventId, name, at.GetSignalName(), at.GetWorkflowExecution().GetWorkflowId())
	case *historypb.HistoryEvent_RequestCancelExternalWorkflowExecutionInitiatedEventAttributes:
		return fmt.Sprintf("%d %s(%s)", e.EventId, name, a.RequestCancelExternalWorkflowExecutionInitiatedEventAttributes.GetWorkflowExecution().GetWorkflowId())
	case *historypb.HistoryEvent_WorkflowExecutionUpdateAcceptedEventAttributes:
		at := a.WorkflowExecutionUpdateAcceptedEventAttributes
		return fmt.Sprintf("%d %s(%s %s)", e.EventId, name, at.GetAcceptedRequest().GetInput().GetName(), at.GetProtocolInstanceId())
	case *historypb.HistoryEvent_WorkflowExecutionUpdateCompletedEventAttributes:
		return fmt.Sprintf("%d %s(%s)", e.EventId, name, a.WorkflowExecutionUpdateCompletedEventAttributes.GetMeta().GetUpdateId())
	}
	return fmt.Sprintf("%d %s", e.EventId, name)
}

func describeAll(events []*historypb.HistoryEvent) string {
	parts := make([]string, len(events))
	for i, e := range events {
		parts[i] = describe(e)
	}
	return strings.Join(parts, ", ")
}

// eventBytes is what an event adds to the size of a history as a Temporal
// server counts it: the server adds up the encoded batches of events
// (temporal.api.history.v1.History messages), in which each event is a
// length-delimited field.
func eventBytes(e *historypb.HistoryEvent) int64 {
	return int64(protowire.SizeTag(1) + protowire.SizeBytes(proto.Size(e)))
}

// suggestContinueAsNew reports whether a workflow task whose started event
// has ID startedID, after size bytes of history, suggests continue-as-new:
// as on a Temporal server (getHistorySizeInfo), a size or a length at the
// frontend's limit. A Temporal server v1.28 gives no reasons
// (SuggestContinueAsNewReasons).
func (f *Frontend) suggestContinueAsNew(size, startedID int64) bool {
	return size >= f.suggestSize.Load() || startedID >= f.opts.HistoryCountSuggestContinueAsNew
}

// encodeString is the server's payloads.EncodeString: s in a json/plain
// payload.
func encodeString(s string) *commonpb.Payloads {
	data, _ := json.Marshal(s)
	return &commonpb.Payloads{Payloads: []*commonpb.Payload{{Metadata: map[string][]byte{"encoding": []byte("json/plain")}, Data: data}}}
}

// stampOrNil is t as a timestamp, nil for the zero time.
func stampOrNil(t time.Time) *timestamppb.Timestamp {
	if t.IsZero() {
		return nil
	}
	return timestamppb.New(t)
}

func pj(m proto.Message) json.RawMessage {
	if m == nil || !m.ProtoReflect().IsValid() {
		return nil
	}
	b, err := protojson.Marshal(m)
	if err != nil {
		panic(err)
	}
	return b
}

func decodeInto(raw json.RawMessage, m proto.Message) error {
	if len(raw) == 0 {
		return nil
	}
	return protojson.Unmarshal(raw, m)
}

func payloads(raw json.RawMessage) *commonpb.Payloads {
	if len(raw) == 0 {
		return nil
	}
	p := &commonpb.Payloads{}
	if err := protojson.Unmarshal(raw, p); err != nil {
		return nil
	}
	return p
}

// encodeEvents is the proto binary of a History of events: the form in
// which rounds, reset runs and terminates store their events (decodeEvents).
func encodeEvents(events []*historypb.HistoryEvent) []byte {
	b, err := proto.Marshal(&historypb.History{Events: events})
	if err != nil {
		panic(err)
	}
	return b
}

func decodeEvents(raw []byte) ([]*historypb.HistoryEvent, error) {
	if len(raw) == 0 {
		return nil, nil
	}
	h := &historypb.History{}
	if err := proto.Unmarshal(raw, h); err != nil {
		return nil, fmt.Errorf("decode history events: %w", err)
	}
	return h.Events, nil
}

// DescribeEvent is the compact form of an event the reports use.
func DescribeEvent(e *historypb.HistoryEvent) string { return describe(e) }
