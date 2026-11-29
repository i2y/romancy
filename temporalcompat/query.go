package temporalcompat

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"slices"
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
// A query follows a Temporal server's QueryWorkflow (queryworkflow.Invoke),
// and sees what came before it. While its run has a workflow task scheduled
// or started, or one due (an input the driver took in, a retry, the first
// task after its backoff), the run's query registry holds the query
// (bufferedQuery): the workflow task a worker starts next carries it in its
// Queries, and the worker answers it in the completion's QueryResults. A
// completion that leaves no workflow task due unblocks the queries it did
// not answer, as does a run that waits for inputs with none taken. A
// completion the server refuses, and a terminate past a history limit,
// clear the registry as they clear the server's mutable state: its queries
// fail with ErrBufferedQueryCleared, which the frontend tries once more.
//
// A query to a run with no workflow task in flight or due, an unblocked one,
// and one to a closed run go to a worker as a query task: a workflow task
// that carries the query and no new events, which the worker answers from
// the workflow's state after the last completed workflow task
// (RespondQueryTaskCompleted). It goes to the sticky queue of the worker
// that ran the last task, with no history (the worker answers from its
// cache), or, when nobody polls that queue within 5s, to the normal queue
// with the full history (the worker replays it).

// maxBufferedQueryCount is a Temporal server's history.MaxBufferedQueryCount:
// the queries a run's registry holds at once.
const maxBufferedQueryCount = 1

// failQueryWorkflowTaskAttemptCount is the server's: a query to a run whose
// workflow task keeps failing fails at once.
const failQueryWorkflowTaskAttemptCount = 3

// The server's errors of a query (service/history/consts).
func errWorkflowTaskNotScheduled() error {
	return serviceerror.NewWorkflowNotReady("Workflow task is not scheduled yet.")
}

func errWorkflowClosedBeforeWorkflowTaskStarted() error {
	return serviceerror.NewWorkflowNotReady("Workflow execution closed before WorkflowTaskStarted event")
}

func errConsistentQueryBufferExceeded() error {
	return &serviceerror.ResourceExhausted{
		Cause:   enumspb.RESOURCE_EXHAUSTED_CAUSE_BUSY_WORKFLOW,
		Scope:   enumspb.RESOURCE_EXHAUSTED_SCOPE_NAMESPACE,
		Message: "consistent query buffer is full, this may be caused by too many queries and workflow not able to process query fast enough",
	}
}

func errBufferedQueryCleared() error {
	return serviceerror.NewUnavailable("buffered query cleared, please retry")
}

func errQueryEnteredInvalidState() error {
	return serviceerror.NewInvalidArgument("query entered invalid state, this should be impossible")
}

// queryCompletion is how a buffered query ended: the server's
// QueryCompletionType, and queryRetry.
type queryCompletion int

const (
	// querySucceeded: a worker answered it in the completion of a workflow
	// task (bufferedQuery.result).
	querySucceeded queryCompletion = iota + 1
	// queryUnblocked: no workflow task is due; it goes to a worker as a
	// query task.
	queryUnblocked
	// queryFailed: the server failed it (bufferedQuery.err).
	queryFailed
	// queryRetry: the run's driver left this process before the run closed
	// (the run suspended, or another process took it over); the query looks
	// at the run again.
	queryRetry
)

// bufferedQuery is a query in its run's registry (Frontend.queries, the
// server's queryImpl), from QueryWorkflow until its completion closes done.
type bufferedQuery struct {
	id    string
	input *querypb.WorkflowQuery
	done  chan struct{}
	// attached: a workflow task that a worker started carries it (under
	// f.mu).
	attached bool
	// Set under f.mu before done closes.
	completion queryCompletion
	result     *querypb.WorkflowQueryResult
	err        error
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
	resp, err := f.queryWorkflow(ctx, req)
	if err != nil && historyClientTransient(err) {
		// As the frontend's history client (history.NewRetryableClient with
		// CreateHistoryClientRetryPolicy, run by backoff.ThrottleRetryContext):
		// a transient answer, such as a buffered query that was cleared, gets
		// one more attempt 40-50ms later, unless the deadline comes first;
		// the client hears the last answer.
		delay := 40*time.Millisecond + rand.N(10*time.Millisecond)
		if deadline, ok := ctx.Deadline(); !ok || !time.Now().Add(delay).After(deadline) {
			if sleepCtx(ctx, delay) == nil {
				resp, err = f.queryWorkflow(ctx, req)
			}
		}
	}
	// As the server's frontend QueryWorkflow (common.IsContextDeadlineExceededErr):
	// a query whose deadline passed before a worker answered it says so.
	var deadline *serviceerror.DeadlineExceeded
	if errors.Is(err, context.DeadlineExceeded) || errors.As(err, &deadline) {
		return nil, serviceerror.NewDeadlineExceeded("query timed out before a worker could process it")
	}
	return resp, err
}

// historyClientTransient is the server's IsServiceClientTransientError, by
// which the frontend's history client retries a call: Unavailable,
// Internal, and ResourceExhausted that is not the namespace's (a full query
// buffer is the namespace's).
func historyClientTransient(err error) bool {
	switch err := err.(type) {
	case *serviceerror.Unavailable, *serviceerror.Internal:
		return true
	case *serviceerror.ResourceExhausted:
		return err.Scope != enumspb.RESOURCE_EXHAUSTED_SCOPE_NAMESPACE
	}
	return false
}

// queryWorkflow is the history service's QueryWorkflow
// (queryworkflow.Invoke) for the run the request names, else the current
// one.
func (f *Frontend) queryWorkflow(ctx context.Context, req *workflowservice.QueryWorkflowRequest) (*workflowservice.QueryWorkflowResponse, error) {
	wfID, runID := req.GetExecution().GetWorkflowId(), req.GetExecution().GetRunId()
	if runID == "" {
		var err error
		if runID, err = f.currentRun(ctx, wfID); err != nil {
			return nil, err
		}
	}
	for {
		resp, again, err := f.queryRun(ctx, wfID, runID, req)
		if err != nil || !again {
			return resp, err
		}
		if err := sleepCtx(ctx, 10*time.Millisecond); err != nil {
			return nil, err
		}
	}
}

// queryRun looks at the run once, as the server does under the workflow
// lease, in the server's order: the reject condition of a run that is not
// running, a closed run that completed no workflow task, a first task
// whose backoff outlasts the query, a workflow task that keeps failing, and
// then whether the query goes to a worker at once or waits in the run's
// registry. again reports that the query must look again: the run has an
// input its driver has not taken in, or completed no workflow task yet
// with no driver of this process, its driver left before the run closed,
// or the run closed while the query went into the registry.
func (f *Frontend) queryRun(ctx context.Context, wfID, runID string, req *workflowservice.QueryWorkflowRequest) (_ *workflowservice.QueryWorkflowResponse, again bool, _ error) {
	// The run's state shows what came before the query first.
	f.awaitSettled(ctx, runID)
	rr, err := readRecord[runRecord](ctx, f.app.Storage(), runPath(f.opts.Namespace, runID))
	if err != nil {
		return nil, false, err
	}
	if rr == nil || rr.WorkflowID != wfID {
		return nil, false, serviceerror.NewNotFoundf("workflow execution not found for workflow ID %q and run ID %q", wfID, runID)
	}
	status := statusEnums[rr.Status]
	if queryRejected(req.GetQueryRejectCondition(), status) {
		return &workflowservice.QueryWorkflowResponse{QueryRejected: &querypb.QueryRejected{Status: status}}, false, nil
	}
	v, err := f.view(ctx, wfID, runID)
	if err != nil {
		return nil, false, err
	}
	running := rr.Status == statusRunning
	// The server's HasCompletedAnyWorkflowTask.
	last := lastCompletedStarted(v.events)
	if !running && last == 0 {
		return nil, false, errWorkflowClosedBeforeWorkflowTaskStarted()
	}
	if last == 0 && !f.hadOrHasWorkflowTask(v) && queryWillTimeoutBeforeFirstWorkflowTaskStart(ctx, v) {
		return nil, false, errWorkflowTaskNotScheduled()
	}
	if lr := f.local(runID); lr != nil && lr.wtAttempt.Load() >= failQueryWorkflowTaskAttemptCount {
		f.log.Info("Fail query fast due to WorkflowTask in failed state.", "wf", wfID, "run", shortID(runID))
		return nil, false, serviceerror.NewWorkflowNotReady("Unable to query workflow due to Workflow Task in failed state.")
	}
	if last > 0 && !running {
		resp, err := f.queryDirectly(ctx, v, last, req.GetQuery())
		return resp, false, err
	}
	q, err := f.bufferQuery(runID, req.GetQuery())
	if err != nil {
		return nil, false, err
	}
	if q == nil {
		// The run has no workflow task in flight or due in this process:
		// its driver waits for inputs with none taken, it waits for inputs
		// suspended, it is about to run here, or it runs in another
		// process, whose workflow tasks cannot carry the query. Once its
		// inbox holds nothing its driver has not taken in (nothing came
		// before the query that a workflow task has yet to deliver), the
		// query goes to a worker at once, with the history read now (the
		// driver may have recorded a round since the read above); until
		// then, and until the run completed a workflow task, it looks
		// again.
		if last > 0 {
			settled, err := f.settled(ctx, wfID, runID)
			if err != nil {
				return nil, false, err
			}
			if settled {
				if v, err = f.view(ctx, wfID, runID); err != nil {
					return nil, false, err
				}
				resp, err := f.queryDirectly(ctx, v, lastCompletedStarted(v.events), req.GetQuery())
				return resp, false, err
			}
		}
		return nil, true, nil
	}
	defer f.removeQuery(runID, q)
	return f.awaitQuery(ctx, wfID, runID, q)
}

// queryRejected is the server's QueryRejectCondition check, which applies
// only to a run that is not running.
func queryRejected(cond enumspb.QueryRejectCondition, status enumspb.WorkflowExecutionStatus) bool {
	if status == enumspb.WORKFLOW_EXECUTION_STATUS_RUNNING {
		return false
	}
	switch cond {
	case enumspb.QUERY_REJECT_CONDITION_NOT_OPEN:
		return true
	case enumspb.QUERY_REJECT_CONDITION_NOT_COMPLETED_CLEANLY:
		return status != enumspb.WORKFLOW_EXECUTION_STATUS_COMPLETED
	}
	return false
}

// hadOrHasWorkflowTask is the server's HadOrHasWorkflowTask for a run that
// completed no workflow task: false only while the run waits for the
// backoff of its first task (cron, retry, a delayed start), before the
// task is scheduled.
func (f *Frontend) hadOrHasWorkflowTask(v *execView) bool {
	if v.attrs.GetFirstWorkflowTaskBackoff().AsDuration() <= 0 ||
		slices.ContainsFunc(v.events, func(e *historypb.HistoryEvent) bool {
			return e.GetEventType() == enumspb.EVENT_TYPE_WORKFLOW_TASK_SCHEDULED
		}) {
		return true
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.inflight[v.in.RunID] != nil
}

// queryWillTimeoutBeforeFirstWorkflowTaskStart is the server's
// queryWillTimeoutsBeforeFirstWorkflowTaskStart: whether the first task's
// backoff ends after the query's deadline (or the query has none).
func queryWillTimeoutBeforeFirstWorkflowTaskStart(ctx context.Context, v *execView) bool {
	deadline, ok := ctx.Deadline()
	if !ok {
		return true
	}
	return v.in.StartTime.Add(v.attrs.GetFirstWorkflowTaskBackoff().AsDuration()).After(deadline)
}

// bufferQuery is the server's choice, under the workflow lease, to hold a
// query to an open run in the run's registry: while the run's driver in
// this process has a workflow task in flight or due. The query is not
// held for a run no driver of this process holds, nor for one whose driver
// waits for inputs with none taken (localRun.idle), and fails with the
// server's ErrConsistentQueryBufferExceeded when the registry holds
// maxBufferedQueryCount queries already.
func (f *Frontend) bufferQuery(runID string, input *querypb.WorkflowQuery) (*bufferedQuery, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if lr := f.runs[runID]; lr == nil || lr.idle.Load() {
		return nil, nil
	}
	if len(f.queries[runID]) >= maxBufferedQueryCount {
		return nil, errConsistentQueryBufferExceeded()
	}
	q := &bufferedQuery{id: uuid.NewString(), input: input, done: make(chan struct{})}
	if f.queries[runID] == nil {
		f.queries[runID] = map[string]*bufferedQuery{}
	}
	f.queries[runID][q.id] = q
	return q, nil
}

// awaitQuery waits for the completion of a buffered query, as the server's
// QueryWorkflow waits on its completion channel, and answers the query.
func (f *Frontend) awaitQuery(ctx context.Context, wfID, runID string, q *bufferedQuery) (_ *workflowservice.QueryWorkflowResponse, again bool, _ error) {
	// The server reads the run and buffers the query under one lease. A run
	// that closed between the read and the buffering looks again, unless a
	// workflow task that started before the close carries the query; a run
	// that closes from now on finds the query buffered.
	rr, err := readRecord[runRecord](ctx, f.app.Storage(), runPath(f.opts.Namespace, runID))
	if err != nil {
		return nil, false, err
	}
	if rr == nil || rr.Status != statusRunning {
		f.mu.Lock()
		attached := q.attached
		f.mu.Unlock()
		select {
		case <-q.done:
		default:
			if !attached {
				return nil, true, nil
			}
		}
	}
	select {
	case <-q.done:
	case <-ctx.Done():
		return nil, false, ctx.Err()
	}
	switch q.completion {
	case querySucceeded:
		switch q.result.GetResultType() {
		case enumspb.QUERY_RESULT_TYPE_ANSWERED:
			return &workflowservice.QueryWorkflowResponse{QueryResult: q.result.GetAnswer()}, false, nil
		case enumspb.QUERY_RESULT_TYPE_FAILED:
			return nil, false, serviceerror.NewQueryFailedWithFailure(q.result.GetErrorMessage(), q.result.GetFailure())
		}
	case queryUnblocked:
		// As the server: the query goes to a worker with what the run's
		// state is now, without another look at it.
		v, err := f.view(ctx, wfID, runID)
		if err != nil {
			return nil, false, err
		}
		resp, err := f.queryDirectly(ctx, v, lastCompletedStarted(v.events), q.input)
		return resp, false, err
	case queryFailed:
		return nil, false, q.err
	case queryRetry:
		return nil, true, nil
	}
	return nil, false, errQueryEnteredInvalidState()
}

// bufferedQueriesLocked is what a workflow task that a worker starts now
// carries in its Queries: every query its run's registry holds (the
// server's CreateRecordWorkflowTaskStartedResponseWithRawHistory). f.mu is
// held.
func (f *Frontend) bufferedQueriesLocked(runID string) map[string]*querypb.WorkflowQuery {
	reg := f.queries[runID]
	if len(reg) == 0 {
		return nil
	}
	out := make(map[string]*querypb.WorkflowQuery, len(reg))
	for id, q := range reg {
		out[id], q.attached = q.input, true
	}
	return out
}

// answerQueries is the server's handleBufferedQueries, once a worker's
// completion of a workflow task is written: the queries the worker
// answered in QueryResults have their answer, or fail when it is over the
// blob size limit; when no workflow task is due next (newTask), the others
// are unblocked. An answer to no query the registry holds, and one that is
// not a valid answer, are logged and left out, as the server's
// SetCompletionState refuses them: their query stays buffered.
func (f *Frontend) answerQueries(wfID, runID string, results map[string]*querypb.WorkflowQueryResult, newTask bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	reg := f.queries[runID]
	if len(reg) == 0 {
		return
	}
	for id, res := range results {
		q := reg[id]
		if err := f.checkBlobSize(protoSize(res.GetAnswer()), f.opts.BlobSizeLimitWarn, f.opts.BlobSizeLimitError,
			"ConsistentQuery", wfID, runID); err != nil {
			f.log.Info("failing query because query result size is too large", "wf", wfID, "run", shortID(runID), "query_id", id, "error", err)
			if q == nil {
				f.log.Error("failed to set query completion state to failed", "wf", wfID, "run", shortID(runID), "query_id", id,
					"error", "query does not exist")
				continue
			}
			f.endQueryLocked(runID, q, queryFailed, nil, err)
			continue
		}
		switch {
		case q == nil:
			f.log.Error("failed to set query completion state to succeeded", "wf", wfID, "run", shortID(runID), "query_id", id,
				"error", "query does not exist")
		case !validQueryResult(res):
			f.log.Error("failed to set query completion state to succeeded", "wf", wfID, "run", shortID(runID), "query_id", id,
				"error", "query completion state invalid")
		default:
			f.endQueryLocked(runID, q, querySucceeded, res, nil)
		}
	}
	if !newTask {
		f.endQueriesLocked(runID, queryUnblocked, nil)
	}
}

// holdsQueries reports whether runID's query registry holds a query.
func (f *Frontend) holdsQueries(runID string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.queries[runID]) > 0
}

// validQueryResult is the server's validateCompletionState of a worker's
// answer: an answer with no error message, or an error message with no
// answer.
func validQueryResult(res *querypb.WorkflowQueryResult) bool {
	switch res.GetResultType() {
	case enumspb.QUERY_RESULT_TYPE_ANSWERED:
		return res.GetAnswer() != nil && res.GetErrorMessage() == ""
	case enumspb.QUERY_RESULT_TYPE_FAILED:
		return res.GetAnswer() == nil && res.GetErrorMessage() != ""
	}
	return false
}

// clearQueries fails the queries runID's registry holds with the server's
// ErrBufferedQueryCleared, as clearing a run's mutable state does
// (ContextImpl.Clear): when the server fails a workflow task a worker
// completed (failWorkflowTask), refuses the completion outright, or
// terminates the run past a history limit (forceTerminateWorkflow). The
// client retries them.
func (f *Frontend) clearQueries(runID string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.endQueriesLocked(runID, queryFailed, errBufferedQueryCleared())
}

// endQueriesLocked ends every query runID's registry holds with c. f.mu is
// held.
func (f *Frontend) endQueriesLocked(runID string, c queryCompletion, err error) {
	for _, q := range f.queries[runID] {
		f.endQueryLocked(runID, q, c, nil, err)
	}
}

// endQueryLocked gives q its completion and takes it out of its run's
// registry. f.mu is held.
func (f *Frontend) endQueryLocked(runID string, q *bufferedQuery, c queryCompletion, result *querypb.WorkflowQueryResult, err error) {
	q.completion, q.result, q.err = c, result, err
	close(q.done)
	f.removeQueryLocked(runID, q)
}

// removeQuery takes q out of its run's registry as its QueryWorkflow
// returns (the server's RemoveQuery).
func (f *Frontend) removeQuery(runID string, q *bufferedQuery) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.removeQueryLocked(runID, q)
}

func (f *Frontend) removeQueryLocked(runID string, q *bufferedQuery) {
	reg := f.queries[runID]
	if reg[q.id] != q {
		return
	}
	delete(reg, q.id)
	if len(reg) == 0 {
		delete(f.queries, runID)
	}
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

// queryDirectly is the server's queryDirectlyThroughMatching: the query
// goes to a worker as a query task, and the worker's answer is the
// query's.
func (f *Frontend) queryDirectly(ctx context.Context, v *execView, last int64, q *querypb.WorkflowQuery) (*workflowservice.QueryWorkflowResponse, error) {
	res, err := f.dispatchQuery(ctx, v, last, q)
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

// dispatchQuery hands a query task to a worker and waits for its answer.
func (f *Frontend) dispatchQuery(ctx context.Context, v *execView, last int64, q *querypb.WorkflowQuery) (*workflowservice.RespondQueryTaskCompletedRequest, error) {
	runID, queueName := v.in.RunID, v.attrs.GetTaskQueue().GetName()
	token := fmt.Sprintf(`{"k":"query","wf":%q,"run":%q,"n":%q}`, v.in.WorkflowID, runID, uuid.NewString()[:8])
	now := timestamppb.New(time.Now().UTC())
	// As a Temporal server (getHistoryForQueryTask): a query task carries
	// the first page of the history, with a token for the rest.
	full, fullToken := taskHistory(runID, v.events, 0, v.closed == nil)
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
			NextPageToken:              fullToken,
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
		it.resp.History, it.resp.NextPageToken = &historypb.History{}, nil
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
				it.resp.History, it.resp.NextPageToken = full, fullToken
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
