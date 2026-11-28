package temporalcompat

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	commonpb "go.temporal.io/api/common/v1"
	enumspb "go.temporal.io/api/enums/v1"
	historypb "go.temporal.io/api/history/v1"
	namespacepb "go.temporal.io/api/namespace/v1"
	"go.temporal.io/api/serviceerror"
	taskqueuepb "go.temporal.io/api/taskqueue/v1"
	workflowpb "go.temporal.io/api/workflow/v1"
	"go.temporal.io/api/workflowservice/v1"
	"google.golang.org/protobuf/types/known/durationpb"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/i2y/romancy/internal/storage"
)

// service implements the RPCs the Go SDK's client and worker use. Every
// other RPC answers Unimplemented.
type service struct {
	workflowservice.UnimplementedWorkflowServiceServer
	f *Frontend
}

func (s *service) store() storage.Storage { return s.f.app.Storage() }

// --- connection ----------------------------------------------------------------

func (s *service) GetSystemInfo(context.Context, *workflowservice.GetSystemInfoRequest) (*workflowservice.GetSystemInfoResponse, error) {
	return &workflowservice.GetSystemInfoResponse{
		ServerVersion: "romancy-temporal-frontend-spike",
		Capabilities: &workflowservice.GetSystemInfoResponse_Capabilities{
			SignalAndQueryHeader:            true,
			InternalErrorDifferentiation:    true,
			ActivityFailureIncludeHeartbeat: true,
			EncodedFailureAttributes:        true,
			SdkMetadata:                     true,
		},
	}, nil
}

func (s *service) DescribeNamespace(_ context.Context, req *workflowservice.DescribeNamespaceRequest) (*workflowservice.DescribeNamespaceResponse, error) {
	if n := req.GetNamespace(); n != "" && n != Namespace {
		return nil, serviceerror.NewNamespaceNotFound(n)
	}
	return &workflowservice.DescribeNamespaceResponse{
		NamespaceInfo: &namespacepb.NamespaceInfo{
			Name: Namespace, State: enumspb.NAMESPACE_STATE_REGISTERED, Id: "romancy",
			Capabilities: &namespacepb.NamespaceInfo_Capabilities{},
		},
		Config: &namespacepb.NamespaceConfig{WorkflowExecutionRetentionTtl: durationpb.New(72 * time.Hour)},
	}, nil
}

// --- workers -------------------------------------------------------------------

func (s *service) PollWorkflowTaskQueue(ctx context.Context, req *workflowservice.PollWorkflowTaskQueueRequest) (*workflowservice.PollWorkflowTaskQueueResponse, error) {
	it, ok := s.f.wtQueue(req.GetTaskQueue().GetName()).pop(ctx, pollWait)
	if !ok {
		return &workflowservice.PollWorkflowTaskQueueResponse{}, nil
	}
	it.take(req.GetIdentity())
	return it.resp, nil
}

func (s *service) RespondWorkflowTaskCompleted(ctx context.Context, req *workflowservice.RespondWorkflowTaskCompletedRequest) (*workflowservice.RespondWorkflowTaskCompletedResponse, error) {
	it := s.f.claimWT(req.GetTaskToken())
	if it == nil {
		return nil, serviceerror.NewNotFound("workflow task not found")
	}
	if err := respond(ctx, it.result, it.gone, wtResult{completed: req, ack: make(chan error, 1)}, "workflow task"); err != nil {
		return nil, err
	}
	return &workflowservice.RespondWorkflowTaskCompletedResponse{}, nil
}

func (s *service) RespondWorkflowTaskFailed(ctx context.Context, req *workflowservice.RespondWorkflowTaskFailedRequest) (*workflowservice.RespondWorkflowTaskFailedResponse, error) {
	it := s.f.claimWT(req.GetTaskToken())
	if it == nil {
		return nil, serviceerror.NewNotFound("workflow task not found")
	}
	if err := respond(ctx, it.result, it.gone, wtResult{failed: req, ack: make(chan error, 1)}, "workflow task"); err != nil {
		return nil, err
	}
	return &workflowservice.RespondWorkflowTaskFailedResponse{}, nil
}

func (s *service) PollActivityTaskQueue(ctx context.Context, req *workflowservice.PollActivityTaskQueueRequest) (*workflowservice.PollActivityTaskQueueResponse, error) {
	it, ok := s.f.atQueue(req.GetTaskQueue().GetName()).pop(ctx, pollWait)
	if !ok {
		return &workflowservice.PollActivityTaskQueueResponse{}, nil
	}
	it.take(req.GetIdentity())
	return it.resp, nil
}

func (s *service) RecordActivityTaskHeartbeat(_ context.Context, req *workflowservice.RecordActivityTaskHeartbeatRequest) (*workflowservice.RecordActivityTaskHeartbeatResponse, error) {
	it := s.f.lookupAT(req.GetTaskToken())
	if it == nil {
		// The execution closed or was terminated: the SDK cancels the
		// activity's context, as with a Temporal server.
		return nil, serviceerror.NewNotFound("activity task not found")
	}
	return &workflowservice.RecordActivityTaskHeartbeatResponse{CancelRequested: it.beat(req.GetDetails())}, nil
}

func (s *service) RespondActivityTaskCompleted(ctx context.Context, req *workflowservice.RespondActivityTaskCompletedRequest) (*workflowservice.RespondActivityTaskCompletedResponse, error) {
	it := s.f.claimAT(req.GetTaskToken())
	if it == nil {
		return nil, serviceerror.NewNotFound("activity task not found")
	}
	if err := respond(ctx, it.result, it.gone, atResult{completed: req, ack: make(chan error, 1)}, "activity task"); err != nil {
		return nil, err
	}
	return &workflowservice.RespondActivityTaskCompletedResponse{}, nil
}

func (s *service) RespondActivityTaskFailed(ctx context.Context, req *workflowservice.RespondActivityTaskFailedRequest) (*workflowservice.RespondActivityTaskFailedResponse, error) {
	it := s.f.claimAT(req.GetTaskToken())
	if it == nil {
		return nil, serviceerror.NewNotFound("activity task not found")
	}
	if err := respond(ctx, it.result, it.gone, atResult{failed: req, ack: make(chan error, 1)}, "activity task"); err != nil {
		return nil, err
	}
	return &workflowservice.RespondActivityTaskFailedResponse{}, nil
}

func (s *service) RespondActivityTaskCanceled(ctx context.Context, req *workflowservice.RespondActivityTaskCanceledRequest) (*workflowservice.RespondActivityTaskCanceledResponse, error) {
	it := s.f.claimAT(req.GetTaskToken())
	if it == nil {
		return nil, serviceerror.NewNotFound("activity task not found")
	}
	if err := respond(ctx, it.result, it.gone, atResult{canceled: req, ack: make(chan error, 1)}, "activity task"); err != nil {
		return nil, err
	}
	return &workflowservice.RespondActivityTaskCanceledResponse{}, nil
}

type acked interface{ ackChan() chan error }

func (r wtResult) ackChan() chan error { return r.ack }
func (r atResult) ackChan() chan error { return r.ack }

// respond hands a worker's response to the task's waiter and returns once
// the waiter recorded it. A task whose waiter is gone (timed out, execution
// closed) is not found, as on a Temporal server.
func respond[T acked](ctx context.Context, ch chan<- T, gone <-chan struct{}, res T, what string) error {
	select {
	case ch <- res:
	case <-gone:
		return serviceerror.NewNotFound(what + " not found")
	case <-ctx.Done():
		return ctx.Err()
	}
	select {
	case err := <-res.ackChan():
		if err != nil {
			return serviceerror.NewNotFound(what + " not recorded: " + err.Error())
		}
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (s *service) ShutdownWorker(_ context.Context, req *workflowservice.ShutdownWorkerRequest) (*workflowservice.ShutdownWorkerResponse, error) {
	if q := req.GetStickyTaskQueue(); q != "" {
		s.f.forgetStickyQueue(q)
	}
	return &workflowservice.ShutdownWorkerResponse{}, nil
}

func (s *service) ResetStickyTaskQueue(_ context.Context, req *workflowservice.ResetStickyTaskQueueRequest) (*workflowservice.ResetStickyTaskQueueResponse, error) {
	s.f.forgetSticky(req.GetExecution().GetRunId())
	return &workflowservice.ResetStickyTaskQueueResponse{}, nil
}

// --- clients -------------------------------------------------------------------

func (s *service) StartWorkflowExecution(ctx context.Context, req *workflowservice.StartWorkflowExecutionRequest) (*workflowservice.StartWorkflowExecutionResponse, error) {
	runID, started, err := s.start(ctx, req, nil)
	if err != nil {
		return nil, err
	}
	return &workflowservice.StartWorkflowExecutionResponse{RunId: runID, Started: started}, nil
}

func (s *service) SignalWithStartWorkflowExecution(ctx context.Context, req *workflowservice.SignalWithStartWorkflowExecutionRequest) (*workflowservice.SignalWithStartWorkflowExecutionResponse, error) {
	sig := &InboxMessage{Kind: "signal", Name: req.GetSignalName(), Input: pj(req.GetSignalInput()), Header: pj(req.GetHeader()), Identity: req.GetIdentity()}
	v, err := s.f.view(ctx, req.GetWorkflowId(), "")
	if err == nil && v.closed == nil {
		if err := s.f.send(ctx, req.GetWorkflowId(), *sig); err != nil {
			return nil, err
		}
		return &workflowservice.SignalWithStartWorkflowExecutionResponse{RunId: v.in.RunID, Started: false}, nil
	}
	start := &workflowservice.StartWorkflowExecutionRequest{
		Namespace: req.GetNamespace(), WorkflowId: req.GetWorkflowId(), WorkflowType: req.GetWorkflowType(),
		TaskQueue: req.GetTaskQueue(), Input: req.GetInput(), WorkflowExecutionTimeout: req.GetWorkflowExecutionTimeout(),
		WorkflowRunTimeout: req.GetWorkflowRunTimeout(), WorkflowTaskTimeout: req.GetWorkflowTaskTimeout(),
		Identity: req.GetIdentity(), RequestId: req.GetRequestId(), RetryPolicy: req.GetRetryPolicy(),
		CronSchedule: req.GetCronSchedule(), Memo: req.GetMemo(), SearchAttributes: req.GetSearchAttributes(), Header: req.GetHeader(),
	}
	runID, started, err := s.start(ctx, start, sig)
	if err != nil {
		return nil, err
	}
	return &workflowservice.SignalWithStartWorkflowExecutionResponse{RunId: runID, Started: started}, nil
}

// start creates the romancy instance of a new execution. A worker of the
// task queue claims it. A workflow ID is used once: reusing the ID of a
// closed execution is not supported by the spike.
func (s *service) start(ctx context.Context, req *workflowservice.StartWorkflowExecutionRequest, sig *InboxMessage) (runID string, started bool, err error) {
	if req.GetWorkflowId() == "" || req.GetTaskQueue().GetName() == "" || req.GetWorkflowType().GetName() == "" {
		return "", false, serviceerror.NewInvalidArgument("workflow ID, type and task queue are required")
	}
	if v, err := s.f.view(ctx, req.GetWorkflowId(), ""); err == nil {
		if v.closed == nil && req.GetWorkflowIdConflictPolicy() == enumspb.WORKFLOW_ID_CONFLICT_POLICY_USE_EXISTING {
			return v.in.RunID, false, nil
		}
		return "", false, serviceerror.NewWorkflowExecutionAlreadyStarted("workflow execution already started", req.GetRequestId(), v.in.RunID)
	} else if !isNotFound(err) {
		return "", false, err
	}
	in := StartInput{Request: pj(req), RunID: uuid.NewString(), StartTime: time.Now().UTC(), Signal: sig}
	data, err := json.Marshal(in)
	if err != nil {
		return "", false, err
	}
	now := time.Now().UTC()
	if err := s.f.createExecution(ctx, &storage.WorkflowInstance{
		InstanceID: req.GetWorkflowId(), WorkflowName: WorkflowName(req.GetTaskQueue().GetName()),
		Status: storage.StatusRunning, InputData: data, StartedAt: now, UpdatedAt: now,
	}); err != nil {
		if v, verr := s.f.view(ctx, req.GetWorkflowId(), ""); verr == nil {
			return "", false, serviceerror.NewWorkflowExecutionAlreadyStarted("workflow execution already started", req.GetRequestId(), v.in.RunID)
		}
		return "", false, err
	}
	s.f.log.Info("execution started", "wf", req.GetWorkflowId(), "type", req.GetWorkflowType().GetName(), "run", in.RunID)
	return in.RunID, true, nil
}

func (s *service) SignalWorkflowExecution(ctx context.Context, req *workflowservice.SignalWorkflowExecutionRequest) (*workflowservice.SignalWorkflowExecutionResponse, error) {
	if err := s.f.mustBeOpen(ctx, req.GetWorkflowExecution()); err != nil {
		return nil, err
	}
	m := InboxMessage{Kind: "signal", Name: req.GetSignalName(), Input: pj(req.GetInput()), Header: pj(req.GetHeader()), Identity: req.GetIdentity()}
	if err := s.f.send(ctx, req.GetWorkflowExecution().GetWorkflowId(), m); err != nil {
		return nil, err
	}
	return &workflowservice.SignalWorkflowExecutionResponse{}, nil
}

func (s *service) RequestCancelWorkflowExecution(ctx context.Context, req *workflowservice.RequestCancelWorkflowExecutionRequest) (*workflowservice.RequestCancelWorkflowExecutionResponse, error) {
	if err := s.f.mustBeOpen(ctx, req.GetWorkflowExecution()); err != nil {
		return nil, err
	}
	m := InboxMessage{Kind: "cancel", Identity: req.GetIdentity(), Reason: req.GetReason()}
	if err := s.f.send(ctx, req.GetWorkflowExecution().GetWorkflowId(), m); err != nil {
		return nil, err
	}
	return &workflowservice.RequestCancelWorkflowExecutionResponse{}, nil
}

// terminateRecord is the history row a terminate leaves.
type terminateRecord struct {
	Reason   string          `json:"reason"`
	Identity string          `json:"identity"`
	Details  json.RawMessage `json:"details,omitempty"`
	At       time.Time       `json:"at"`
}

// TerminateWorkflowExecution ends the execution without running workflow
// code: a history row for the Terminated event, then romancy's
// storage-level cancel. The run that holds the lock is not fenced off by
// it; the driver reads the status before it records a round and while it
// waits in the process.
func (s *service) TerminateWorkflowExecution(ctx context.Context, req *workflowservice.TerminateWorkflowExecutionRequest) (*workflowservice.TerminateWorkflowExecutionResponse, error) {
	id := req.GetWorkflowExecution().GetWorkflowId()
	if err := s.f.mustBeOpen(ctx, req.GetWorkflowExecution()); err != nil {
		return nil, err
	}
	data, err := json.Marshal(terminateRecord{Reason: req.GetReason(), Identity: req.GetIdentity(), Details: pj(req.GetDetails()), At: time.Now().UTC()})
	if err != nil {
		return nil, err
	}
	if err := s.store().AppendHistory(ctx, &storage.HistoryEvent{
		InstanceID: id, ActivityID: "terminate", EventType: storage.HistoryActivityCompleted, EventData: data, DataType: "json",
	}); err != nil {
		return nil, err
	}
	if err := s.store().CancelInstance(ctx, id, "temporal: terminated: "+req.GetReason()); err != nil {
		return nil, err
	}
	s.f.log.Info("execution terminated", "wf", id, "reason", req.GetReason())
	return &workflowservice.TerminateWorkflowExecutionResponse{}, nil
}

func (s *service) GetWorkflowExecutionHistory(ctx context.Context, req *workflowservice.GetWorkflowExecutionHistoryRequest) (*workflowservice.GetWorkflowExecutionHistoryResponse, error) {
	exec := req.GetExecution()
	closeOnly := req.GetHistoryEventFilterType() == enumspb.HISTORY_EVENT_FILTER_TYPE_CLOSE_EVENT
	deadline := time.Now().Add(pollWait)
	for {
		// The worker of this process asks while it handles a workflow task
		// (a sticky cache miss): the task's history includes the events of
		// the round in flight.
		if !closeOnly {
			if full := s.f.inflightHistory(exec.GetRunId()); full != nil {
				s.f.log.Info("history served to the worker (sticky cache miss)", "wf", exec.GetWorkflowId(), "events", len(full))
				return &workflowservice.GetWorkflowExecutionHistoryResponse{History: &historypb.History{Events: full}}, nil
			}
		}
		v, err := s.f.view(ctx, exec.GetWorkflowId(), exec.GetRunId())
		if err != nil {
			return nil, err
		}
		switch {
		case !closeOnly:
			return &workflowservice.GetWorkflowExecutionHistoryResponse{History: &historypb.History{Events: v.events}}, nil
		case v.closed != nil:
			return &workflowservice.GetWorkflowExecutionHistoryResponse{History: &historypb.History{Events: []*historypb.HistoryEvent{v.closed}}}, nil
		case !req.GetWaitNewEvent() || !time.Now().Before(deadline):
			return &workflowservice.GetWorkflowExecutionHistoryResponse{History: &historypb.History{}, NextPageToken: []byte("wait")}, nil
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(250 * time.Millisecond):
		}
	}
}

func (s *service) DescribeWorkflowExecution(ctx context.Context, req *workflowservice.DescribeWorkflowExecutionRequest) (*workflowservice.DescribeWorkflowExecutionResponse, error) {
	v, err := s.f.view(ctx, req.GetExecution().GetWorkflowId(), req.GetExecution().GetRunId())
	if err != nil {
		return nil, err
	}
	searchAttrs, memo := attributesOf(v.events)
	info := &workflowpb.WorkflowExecutionInfo{
		Execution:     &commonpb.WorkflowExecution{WorkflowId: req.GetExecution().GetWorkflowId(), RunId: v.in.RunID},
		Type:          v.req.GetWorkflowType(),
		StartTime:     timestamppb.New(v.in.StartTime),
		ExecutionTime: timestamppb.New(v.in.StartTime),
		Status:        enumspb.WORKFLOW_EXECUTION_STATUS_RUNNING,
		HistoryLength: int64(len(v.events)),
		TaskQueue:     v.req.GetTaskQueue().GetName(),
		FirstRunId:    v.in.RunID,
		// The SDK reads SearchAttributes.IndexedFields without a nil check:
		// a Temporal server always sends the message.
		SearchAttributes: searchAttrs,
		Memo:             memo,
	}
	if v.closed != nil {
		info.Status = closeStatus(v.closed.EventType)
		info.CloseTime = v.closed.EventTime
	}
	return &workflowservice.DescribeWorkflowExecutionResponse{
		ExecutionConfig: &workflowpb.WorkflowExecutionConfig{
			TaskQueue:                  &taskqueuepb.TaskQueue{Name: v.req.GetTaskQueue().GetName(), Kind: enumspb.TASK_QUEUE_KIND_NORMAL},
			WorkflowExecutionTimeout:   v.req.GetWorkflowExecutionTimeout(),
			WorkflowRunTimeout:         v.req.GetWorkflowRunTimeout(),
			DefaultWorkflowTaskTimeout: durationpb.New(workflowTaskTimeout(v.req)),
		},
		WorkflowExecutionInfo: info,
		PendingActivities:     pendingActivities(v.events),
	}, nil
}

// attributesOf is the execution's search attributes and memo: those of
// the start, then the upserts and memo changes in event order. A nil value
// (an empty payload) removes an attribute, as on a Temporal server.
func attributesOf(events []*historypb.HistoryEvent) (*commonpb.SearchAttributes, *commonpb.Memo) {
	sa := map[string]*commonpb.Payload{}
	memo := map[string]*commonpb.Payload{}
	merge := func(dst, src map[string]*commonpb.Payload) {
		for k, p := range src {
			if p == nil || len(p.GetData()) == 0 || string(p.GetData()) == "null" {
				delete(dst, k)
				continue
			}
			dst[k] = p
		}
	}
	for _, e := range events {
		switch a := e.Attributes.(type) {
		case *historypb.HistoryEvent_WorkflowExecutionStartedEventAttributes:
			merge(sa, a.WorkflowExecutionStartedEventAttributes.GetSearchAttributes().GetIndexedFields())
			merge(memo, a.WorkflowExecutionStartedEventAttributes.GetMemo().GetFields())
		case *historypb.HistoryEvent_UpsertWorkflowSearchAttributesEventAttributes:
			merge(sa, a.UpsertWorkflowSearchAttributesEventAttributes.GetSearchAttributes().GetIndexedFields())
		case *historypb.HistoryEvent_WorkflowPropertiesModifiedEventAttributes:
			merge(memo, a.WorkflowPropertiesModifiedEventAttributes.GetUpsertedMemo().GetFields())
		}
	}
	return &commonpb.SearchAttributes{IndexedFields: sa}, &commonpb.Memo{Fields: memo}
}

func closeStatus(t enumspb.EventType) enumspb.WorkflowExecutionStatus {
	switch t {
	case enumspb.EVENT_TYPE_WORKFLOW_EXECUTION_COMPLETED:
		return enumspb.WORKFLOW_EXECUTION_STATUS_COMPLETED
	case enumspb.EVENT_TYPE_WORKFLOW_EXECUTION_FAILED:
		return enumspb.WORKFLOW_EXECUTION_STATUS_FAILED
	case enumspb.EVENT_TYPE_WORKFLOW_EXECUTION_CANCELED:
		return enumspb.WORKFLOW_EXECUTION_STATUS_CANCELED
	case enumspb.EVENT_TYPE_WORKFLOW_EXECUTION_TERMINATED:
		return enumspb.WORKFLOW_EXECUTION_STATUS_TERMINATED
	case enumspb.EVENT_TYPE_WORKFLOW_EXECUTION_TIMED_OUT:
		return enumspb.WORKFLOW_EXECUTION_STATUS_TIMED_OUT
	}
	return enumspb.WORKFLOW_EXECUTION_STATUS_UNSPECIFIED
}

func pendingActivities(events []*historypb.HistoryEvent) []*workflowpb.PendingActivityInfo {
	var out []*workflowpb.PendingActivityInfo
	open := map[int64]*workflowpb.PendingActivityInfo{}
	for _, e := range events {
		if a := e.GetActivityTaskScheduledEventAttributes(); a != nil {
			p := &workflowpb.PendingActivityInfo{ActivityId: a.GetActivityId(), ActivityType: a.GetActivityType(),
				State: enumspb.PENDING_ACTIVITY_STATE_SCHEDULED, Attempt: 1}
			open[e.EventId] = p
			out = append(out, p)
			continue
		}
		if s := activityScheduledID(e); s != 0 && e.EventType != enumspb.EVENT_TYPE_ACTIVITY_TASK_CANCEL_REQUESTED &&
			e.EventType != enumspb.EVENT_TYPE_ACTIVITY_TASK_STARTED {
			delete(open, s)
		} else if s != 0 && e.EventType == enumspb.EVENT_TYPE_ACTIVITY_TASK_CANCEL_REQUESTED && open[s] != nil {
			open[s].State = enumspb.PENDING_ACTIVITY_STATE_CANCEL_REQUESTED
		}
	}
	res := out[:0]
	for _, p := range out {
		for _, q := range open {
			if p == q {
				res = append(res, p)
			}
		}
	}
	return res
}

// --- reading executions ----------------------------------------------------------

// execView is an execution as the database has it.
type execView struct {
	inst   *storage.WorkflowInstance
	in     StartInput
	req    *workflowservice.StartWorkflowExecutionRequest
	events []*historypb.HistoryEvent
	closed *historypb.HistoryEvent
}

func isNotFound(err error) bool {
	var nf *serviceerror.NotFound
	return errors.As(err, &nf)
}

// view reads an execution: event 1 from its input, then the events of the
// recorded rounds, then a Terminated event if it was terminated.
func (f *Frontend) view(ctx context.Context, wfID, runID string) (*execView, error) {
	st := f.app.Storage()
	inst, err := st.GetInstance(ctx, wfID)
	if err != nil {
		return nil, err
	}
	if inst == nil || !strings.HasPrefix(inst.WorkflowName, "temporal/") {
		return nil, serviceerror.NewNotFoundf("workflow execution %s not found", wfID)
	}
	v := &execView{inst: inst, req: &workflowservice.StartWorkflowExecutionRequest{}}
	if err := json.Unmarshal(inst.InputData, &v.in); err != nil {
		return nil, fmt.Errorf("decode input of %s: %w", wfID, err)
	}
	if runID != "" && runID != v.in.RunID {
		return nil, serviceerror.NewNotFoundf("workflow execution %s/%s not found", wfID, runID)
	}
	if err := decodeInto(v.in.Request, v.req); err != nil {
		return nil, err
	}
	v.events = []*historypb.HistoryEvent{startedEvent(v.req, v.in)}
	var term *terminateRecord
	var after int64
	for {
		rows, more, err := st.GetHistoryPaginated(ctx, wfID, after, 1000)
		if err != nil {
			return nil, err
		}
		for _, row := range rows {
			after = row.ID
			switch {
			case strings.HasPrefix(row.ActivityID, "round:"):
				var rec Round
				if err := json.Unmarshal(row.EventData, &rec); err != nil {
					return nil, fmt.Errorf("decode %s of %s: %w", row.ActivityID, wfID, err)
				}
				evs, err := decodeEvents(rec.History)
				if err != nil {
					return nil, err
				}
				v.events = append(v.events, evs...)
			case row.ActivityID == "terminate" && term == nil:
				term = &terminateRecord{}
				_ = json.Unmarshal(row.EventData, term)
			}
		}
		if !more || len(rows) == 0 {
			break
		}
	}
	if last := v.events[len(v.events)-1]; isClose(last.EventType) {
		v.closed = last
	} else if term != nil {
		e := newEvent(term.At, &historypb.WorkflowExecutionTerminatedEventAttributes{
			Reason: term.Reason, Identity: term.Identity, Details: payloads(term.Details),
		})
		e.EventId = last.EventId + 1
		v.events = append(v.events, e)
		v.closed = e
	}
	return v, nil
}

// mustBeOpen answers NotFound for an execution that is closed or unknown.
func (f *Frontend) mustBeOpen(ctx context.Context, exec *commonpb.WorkflowExecution) error {
	v, err := f.view(ctx, exec.GetWorkflowId(), exec.GetRunId())
	if err != nil {
		return err
	}
	if v.closed != nil || isTerminal(v.inst.Status) {
		return serviceerror.NewNotFound("workflow execution already completed")
	}
	return nil
}

// createExecution creates the instance of an execution and subscribes it
// to its inbox in one transaction. A direct channel is a broadcast channel
// inside romancy: a subscription reads the messages published after it. The
// run subscribes again when it starts, which keeps this cursor, so a signal
// sent between the start and the run's first task is not lost.
func (f *Frontend) createExecution(ctx context.Context, inst *storage.WorkflowInstance) (err error) {
	st := f.app.Storage()
	txCtx, err := st.BeginTransaction(ctx)
	if err != nil {
		return err
	}
	defer func() {
		if err != nil {
			_ = st.RollbackTransaction(txCtx)
		}
	}()
	if err := st.CreateInstance(txCtx, inst); err != nil {
		return err
	}
	if err := st.SubscribeToChannel(txCtx, inst.InstanceID, inboxChannel(inst.InstanceID), storage.ChannelModeBroadcast); err != nil {
		return err
	}
	return st.CommitTransaction(txCtx)
}

// send puts a message into the execution's inbox and wakes the run if it
// waits there, as romancy's Publish does.
func (f *Frontend) send(ctx context.Context, wfID string, m InboxMessage) error {
	data, err := json.Marshal(m)
	if err != nil {
		return err
	}
	st := f.app.Storage()
	ch := inboxChannel(wfID)
	msgID, err := st.PublishToChannel(ctx, ch, data, nil)
	if err != nil {
		return err
	}
	subs, err := st.GetChannelSubscribersWaiting(ctx, ch)
	if err != nil {
		return err
	}
	for _, sub := range subs {
		if _, err := st.DeliverChannelMessageWithLock(ctx, sub.InstanceID, ch,
			&storage.ChannelMessage{ID: msgID, Channel: ch, Data: data},
			storage.NewLockIdentity(f.app.WorkerID()), 300); err != nil {
			return fmt.Errorf("wake %s: %w", sub.InstanceID, err)
		}
	}
	return nil
}

// ExpireLease ends the lease of a run whose process died, as waiting for
// LockLeaseSeconds (300s) would (spike helper).
func (f *Frontend) ExpireLease(ctx context.Context, wfID string) error {
	_, err := f.app.Storage().DB().ExecContext(ctx,
		`UPDATE workflow_instances SET lock_expires_at = '2000-01-01 00:00:00' WHERE instance_id = ? AND locked_by IS NOT NULL`, wfID)
	return err
}
