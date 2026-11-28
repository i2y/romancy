package temporalcompat

import (
	"context"
	"fmt"
	"time"

	"github.com/google/uuid"
	commonpb "go.temporal.io/api/common/v1"
	enumspb "go.temporal.io/api/enums/v1"
	historypb "go.temporal.io/api/history/v1"
	querypb "go.temporal.io/api/query/v1"
	"go.temporal.io/api/serviceerror"
	taskqueuepb "go.temporal.io/api/taskqueue/v1"
	"go.temporal.io/api/workflowservice/v1"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// Queries.
//
// A query goes to a worker as a legacy query task: a workflow task that
// carries the query and no new events, which the worker answers from the
// workflow's state after the last completed workflow task
// (RespondQueryTaskCompleted). As on a Temporal server, a query waits for
// what came before it: while the run has a workflow task in flight or due
// (a signal in its inbox, an activity outcome), the query waits for that
// task to complete. It then goes to the sticky queue of the worker that ran
// the last task, with no history (the worker answers from its cache), or,
// when nobody polls that queue within 5s, to the normal queue with the full
// history (the worker replays it).

// queryFirstTaskWait is how long a query waits for a run's first workflow
// task to complete (a Temporal server waits as long as the call's deadline
// allows, less a second, and at least a second).
func queryFirstTaskWait(ctx context.Context) time.Duration {
	wait := time.Second
	if d, ok := ctx.Deadline(); ok && time.Until(d)-time.Second > wait {
		wait = time.Until(d) - time.Second
	}
	return wait
}

func (s *service) QueryWorkflow(ctx context.Context, req *workflowservice.QueryWorkflowRequest) (*workflowservice.QueryWorkflowResponse, error) {
	f := s.f
	if err := validateExecution(req.GetExecution()); err != nil {
		return nil, err
	}
	switch {
	case req.GetQuery() == nil:
		return nil, serviceerror.NewInvalidArgument("WorkflowQuery is not set on request.")
	case req.GetQuery().GetQueryType() == "":
		return nil, serviceerror.NewInvalidArgument("QueryType is not set on request.")
	}
	if err := f.checkNamespace(req.GetNamespace()); err != nil {
		return nil, err
	}
	// As the server's QueryWorkflow: oversized query args are rejected
	// before the query is sent.
	if err := f.checkBlobSize(protoSize(req.GetQuery().GetQueryArgs()), f.opts.BlobSizeLimitWarn, f.opts.BlobSizeLimitError,
		"QueryWorkflow", req.GetExecution().GetWorkflowId(), req.GetExecution().GetRunId()); err != nil {
		return nil, err
	}
	wfID, runID := req.GetExecution().GetWorkflowId(), req.GetExecution().GetRunId()
	if runID == "" {
		var err error
		if runID, err = f.currentRun(ctx, wfID); err != nil {
			return nil, err
		}
	}
	firstTask := time.Now().Add(queryFirstTaskWait(ctx))
	notReady := func() error {
		return serviceerror.NewWorkflowNotReady("workflow execution has not completed its first workflow task")
	}
	for {
		rr, err := readRecord[runRecord](ctx, f.app.Storage(), runPath(f.opts.Namespace, runID))
		if err != nil {
			return nil, err
		}
		if rr == nil || rr.WorkflowID != wfID {
			return nil, serviceerror.NewNotFoundf("workflow execution not found for workflow ID %q and run ID %q", wfID, runID)
		}
		status := statusEnums[rr.Status]
		if queryRejected(req.GetQueryRejectCondition(), status) {
			return &workflowservice.QueryWorkflowResponse{QueryRejected: &querypb.QueryRejected{Status: status}}, nil
		}
		if rr.Status == statusRunning {
			settled, err := f.settled(ctx, wfID, runID)
			if err != nil {
				return nil, err
			}
			if !settled {
				if time.Now().After(firstTask) {
					// Still waiting: report a run that never completed a
					// task as not ready, as a Temporal server does.
					if v, err := f.view(ctx, wfID, runID); err == nil && lastCompletedStarted(v.events) == 0 {
						return nil, notReady()
					}
				}
				if err := sleepCtx(ctx, 10*time.Millisecond); err != nil {
					return nil, err
				}
				continue
			}
		}
		v, err := f.view(ctx, wfID, runID)
		if err != nil {
			return nil, err
		}
		last := lastCompletedStarted(v.events)
		if last == 0 {
			if v.closed != nil || time.Now().After(firstTask) {
				return nil, notReady()
			}
			if err := sleepCtx(ctx, 20*time.Millisecond); err != nil {
				return nil, err
			}
			continue
		}
		res, err := f.dispatchQuery(ctx, v, last, req.GetQuery())
		if err != nil {
			return nil, err
		}
		switch res.GetCompletedType() {
		case enumspb.QUERY_RESULT_TYPE_ANSWERED:
			return &workflowservice.QueryWorkflowResponse{QueryResult: res.GetQueryResult()}, nil
		case enumspb.QUERY_RESULT_TYPE_FAILED:
			return nil, serviceerror.NewQueryFailedWithFailure(res.GetErrorMessage(), res.GetFailure())
		default:
			return nil, serviceerror.NewInternalf("query task completed with result type %s", res.GetCompletedType())
		}
	}
}

func queryRejected(cond enumspb.QueryRejectCondition, status enumspb.WorkflowExecutionStatus) bool {
	switch cond {
	case enumspb.QUERY_REJECT_CONDITION_NOT_OPEN:
		return status != enumspb.WORKFLOW_EXECUTION_STATUS_RUNNING
	case enumspb.QUERY_REJECT_CONDITION_NOT_COMPLETED_CLEANLY:
		return status != enumspb.WORKFLOW_EXECUTION_STATUS_COMPLETED
	}
	return false
}

// settled reports whether an open run has nothing in flight or due that
// came before now: every message of its inbox is in a recorded round, and
// when this process runs it, it waits for inputs with none taken (no
// workflow task in flight, no activity outcome or timer waiting for one).
// A run that another process runs may still wait there with an activity
// outcome or a timer that came before the query.
func (f *Frontend) settled(ctx context.Context, wfID, runID string) (bool, error) {
	if lr := f.local(runID); lr != nil && !lr.idle.Load() {
		return false, nil
	}
	st := f.app.Storage()
	rec, err := readRecord[wfRecord](ctx, st, wfPath(f.opts.Namespace, wfID))
	if err != nil {
		return false, err
	}
	if rec != nil && rec.RunID == runID && rec.Open {
		later, err := st.ChannelMessagesAfter(ctx, inboxChannel(runID), rec.Inbox)
		if err != nil {
			return false, err
		}
		if len(later) > 0 {
			return false, nil
		}
	}
	if lr := f.local(runID); lr != nil && !lr.idle.Load() {
		return false, nil
	}
	return true, nil
}

// lastCompletedStarted is the started event ID of the last completed
// workflow task (0 when none completed).
func lastCompletedStarted(events []*historypb.HistoryEvent) int64 {
	for i := len(events) - 1; i >= 0; i-- {
		if a := events[i].GetWorkflowTaskCompletedEventAttributes(); a != nil {
			return a.GetStartedEventId()
		}
	}
	return 0
}

// dispatchQuery hands a query task to a worker and waits for its answer.
func (f *Frontend) dispatchQuery(ctx context.Context, v *execView, last int64, q *querypb.WorkflowQuery) (*workflowservice.RespondQueryTaskCompletedRequest, error) {
	runID, queueName := v.in.RunID, v.attrs.GetTaskQueue().GetName()
	token := fmt.Sprintf(`{"k":"query","wf":%q,"run":%q,"n":%q}`, v.in.WorkflowID, runID, uuid.NewString()[:8])
	now := timestamppb.New(time.Now().UTC())
	full := &historypb.History{Events: v.events}
	it := &wtItem{
		token: token, runID: runID,
		taken: make(chan struct{}), result: make(chan wtResult), gone: make(chan struct{}),
		resp: &workflowservice.PollWorkflowTaskQueueResponse{
			TaskToken:                  []byte(token),
			WorkflowExecution:          &commonpb.WorkflowExecution{WorkflowId: v.in.WorkflowID, RunId: runID},
			WorkflowType:               v.attrs.GetWorkflowType(),
			PreviousStartedEventId:     last,
			Attempt:                    1,
			WorkflowExecutionTaskQueue: &taskqueuepb.TaskQueue{Name: queueName, Kind: enumspb.TASK_QUEUE_KIND_NORMAL},
			ScheduledTime:              now,
			Query:                      q,
			History:                    full,
		},
	}
	f.addWT(it)
	defer f.dropWT(it)
	defer close(it.gone)
	queue, kind := f.wtQueue(queueName), "full"
	var stickyC <-chan time.Time
	if si, ok := f.stickyFor(runID); ok && v.closed == nil && si.lastStarted == last {
		// The worker that ran the last task answers from its cache.
		queue, kind = f.wtQueue(si.queue), "sticky"
		it.resp.History = &historypb.History{}
		t := time.NewTimer(stickyScheduleToStart)
		defer t.Stop()
		stickyC = t.C
	}
	queue.push(it)
	defer func() { queue.remove(it) }()
	f.log.Debug("query task", "wf", v.in.WorkflowID, "run", shortID(runID), "query", q.GetQueryType(), "history", kind, "previous_started", last)
	taken := it.taken
	for {
		select {
		case <-taken:
			taken, stickyC = nil, nil
		case res := <-it.result:
			res.ack <- nil
			if res.query == nil {
				return nil, serviceerror.NewInternal("query task answered as a workflow task")
			}
			return res.query, nil
		case <-stickyC:
			if queue.remove(it) {
				f.forgetSticky(runID)
				it.resp.History = full
				queue = f.wtQueue(queueName)
				queue.push(it)
			}
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
}

func (s *service) RespondQueryTaskCompleted(ctx context.Context, req *workflowservice.RespondQueryTaskCompletedRequest) (*workflowservice.RespondQueryTaskCompletedResponse, error) {
	// As the server's RespondQueryTaskCompleted: an oversized result becomes
	// a failed query answer with no result and the size error as its message.
	if err := s.f.checkBlobSize(protoSize(req.GetQueryResult()), s.f.opts.BlobSizeLimitWarn, s.f.opts.BlobSizeLimitError,
		"RespondQueryTaskCompleted", "", ""); err != nil {
		req = &workflowservice.RespondQueryTaskCompletedRequest{
			TaskToken:     req.GetTaskToken(),
			CompletedType: enumspb.QUERY_RESULT_TYPE_FAILED,
			QueryResult:   nil,
			ErrorMessage:  err.Error(),
		}
	}
	it := s.f.claimQuery(req.GetTaskToken())
	if it == nil {
		if wfID, _ := tokenWorkflowIDs(req.GetTaskToken()); wfID == "" {
			return nil, errInvalid("Error deserializing task token.")
		}
		return nil, serviceerror.NewNotFound(msgQueryTaskNotFound)
	}
	if err := respond(ctx, it.result, it.gone, wtResult{query: req, ack: make(chan error, 1)}, "query task"); err != nil {
		return nil, s.gone(ctx, err, req.GetTaskToken(), msgQueryTaskNotFound, false)
	}
	return &workflowservice.RespondQueryTaskCompletedResponse{}, nil
}

func sleepCtx(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}
