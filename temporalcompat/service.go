package temporalcompat

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
	commonpb "go.temporal.io/api/common/v1"
	enumspb "go.temporal.io/api/enums/v1"
	historypb "go.temporal.io/api/history/v1"
	"go.temporal.io/api/serviceerror"
	taskqueuepb "go.temporal.io/api/taskqueue/v1"
	workflowpb "go.temporal.io/api/workflow/v1"
	"go.temporal.io/api/workflowservice/v1"
	"google.golang.org/protobuf/proto"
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

// --- workers -------------------------------------------------------------------

// longPollWait is how long a long poll waits for a task, as on a Temporal
// server (common.ValidateLongPollContextTimeout, then the matching
// service's newChildContext): the poll needs a deadline at least
// MinLongPollTimeout (2s) away, and it answers empty a second
// (returnEmptyTaskTimeBudget) before the deadline, so that a task handed
// over at the last moment still reaches the poller; taskPollWait at most.
func longPollWait(ctx context.Context) (time.Duration, error) {
	deadline, ok := ctx.Deadline()
	if !ok {
		return 0, serviceerror.NewInvalidArgument("Context timeout is not set.")
	}
	left := time.Until(deadline)
	if left < 2*time.Second {
		return 0, serviceerror.NewFailedPrecondition("Context timeout is too short.")
	}
	return min(taskPollWait, left-time.Second), nil
}

// warnUnserved logs, once per task queue, that a worker polls this process
// for the workflow tasks of a queue whose executions the process does not
// run (Options.TaskQueues). No run here makes a task for that queue, so
// the poll gets only the queries that reach this process. On a Temporal
// server a task queue spans the cluster, so this cannot happen there.
func (f *Frontend) warnUnserved(queue, identity string) {
	if slices.Contains(f.opts.TaskQueues, queue) {
		return
	}
	if _, warned := f.unservedPolls.LoadOrStore(queue, struct{}{}); warned {
		return
	}
	f.log.Warn("a worker polls for the workflow tasks of a task queue whose executions this process does not run (Options.TaskQueues): "+
		"it gets no workflow tasks here, only the queries that reach this process",
		"task_queue", queue, "identity", identity)
}

func (s *service) PollWorkflowTaskQueue(ctx context.Context, req *workflowservice.PollWorkflowTaskQueueRequest) (*workflowservice.PollWorkflowTaskQueueResponse, error) {
	wait, err := longPollWait(ctx)
	if err != nil {
		return nil, err
	}
	s.f.pollers.record(req.GetTaskQueue().GetName(), enumspb.TASK_QUEUE_TYPE_WORKFLOW, req.GetIdentity(), time.Now().UTC())
	// As on a Temporal server (tqid.NormalizeAndValidate), a poll that
	// names no kind polls a normal queue.
	tq := proto.Clone(req.GetTaskQueue()).(*taskqueuepb.TaskQueue)
	if tq.GetKind() == enumspb.TASK_QUEUE_KIND_UNSPECIFIED {
		tq.Kind = enumspb.TASK_QUEUE_KIND_NORMAL
	}
	if tq.GetKind() == enumspb.TASK_QUEUE_KIND_NORMAL {
		s.f.warnUnserved(tq.GetName(), req.GetIdentity())
	}
	deadline := time.Now().Add(wait)
	for {
		it, ok := s.f.wtQueue(tq.GetName()).pop(ctx, time.Until(deadline))
		if !ok {
			return &workflowservice.PollWorkflowTaskQueueResponse{}, nil
		}
		if s.f.handOver(ctx, it, req.GetIdentity(), tq, pollStamp(req.GetWorkerVersionCapabilities())) { //nolint:staticcheck // as the server
			return s.f.typedTask(ctx, it.resp), nil
		}
	}
}

func (s *service) RespondWorkflowTaskCompleted(ctx context.Context, req *workflowservice.RespondWorkflowTaskCompletedRequest) (*workflowservice.RespondWorkflowTaskCompletedResponse, error) {
	it := s.f.claimWT(req.GetTaskToken())
	if it == nil {
		return nil, s.taskGone(ctx, req.GetTaskToken(), msgWorkflowTaskNotFound, false)
	}
	reply := &workflowservice.RespondWorkflowTaskCompletedResponse{}
	if err := respond(ctx, it.result, it.gone, wtResult{completed: req, reply: reply, ack: make(chan error, 1)}, "workflow task"); err != nil {
		return nil, s.gone(ctx, err, req.GetTaskToken(), msgWorkflowTaskNotFound, false)
	}
	if reply.WorkflowTask != nil {
		reply.WorkflowTask = s.f.typedTask(ctx, reply.WorkflowTask)
	}
	return reply, nil
}

func (s *service) RespondWorkflowTaskFailed(ctx context.Context, req *workflowservice.RespondWorkflowTaskFailedRequest) (*workflowservice.RespondWorkflowTaskFailedResponse, error) {
	it := s.f.claimWT(req.GetTaskToken())
	if it == nil {
		return nil, s.taskGone(ctx, req.GetTaskToken(), msgWorkflowTaskNotFound, true)
	}
	// As the server's RespondWorkflowTaskFailed: an oversized failure is
	// replaced by a server failure whose cause is the truncated original.
	wfID, runID := tokenWorkflowIDs(req.GetTaskToken())
	if err := s.f.checkBlobSize(protoSize(req.GetFailure()), s.f.opts.BlobSizeLimitWarn, s.f.opts.BlobSizeLimitError,
		"RespondWorkflowTaskFailed", wfID, runID); err != nil {
		replacement := serverFailure(failureReasonFailureExceedsLimit, true)
		replacement.Cause = truncateFailure(req.GetFailure(), s.f.opts.BlobSizeLimitWarn)
		req.Failure = replacement
	}
	if err := respond(ctx, it.result, it.gone, wtResult{failed: req, ack: make(chan error, 1)}, "workflow task"); err != nil {
		return nil, s.gone(ctx, err, req.GetTaskToken(), msgWorkflowTaskNotFound, true)
	}
	return &workflowservice.RespondWorkflowTaskFailedResponse{}, nil
}

func (s *service) PollActivityTaskQueue(ctx context.Context, req *workflowservice.PollActivityTaskQueueRequest) (*workflowservice.PollActivityTaskQueueResponse, error) {
	wait, err := longPollWait(ctx)
	if err != nil {
		return nil, err
	}
	s.f.pollers.record(req.GetTaskQueue().GetName(), enumspb.TASK_QUEUE_TYPE_ACTIVITY, req.GetIdentity(), time.Now().UTC())
	deadline := time.Now().Add(wait)
	for {
		it, ok := s.f.atQueue(req.GetTaskQueue().GetName()).pop(ctx, time.Until(deadline))
		if !ok {
			return &workflowservice.PollActivityTaskQueueResponse{}, nil
		}
		if s.f.atTerminated(it) {
			continue // its attempt ends when the driver stops
		}
		// As on a Temporal server (RecordActivityTaskStarted), the start is
		// a change to the run, which numbers nothing (the started event
		// waits for the attempt's end): past a history limit the run is
		// terminated instead, and the poll goes on without the task.
		if err := s.f.activityHistoryLimit(ctx, it, whenIdle(0)); err != nil {
			var breach *serviceerror.InvalidArgument
			if errors.As(err, &breach) {
				continue
			}
			s.f.atQueue(req.GetTaskQueue().GetName()).push(it) // the next poll takes it
			return nil, err
		}
		it.take(req.GetIdentity())
		return it.resp, nil
	}
}

func (s *service) RecordActivityTaskHeartbeat(ctx context.Context, req *workflowservice.RecordActivityTaskHeartbeatRequest) (*workflowservice.RecordActivityTaskHeartbeatResponse, error) {
	// As the server's RecordActivityTaskHeartbeat: oversized details fail
	// the attempt at once, record no heartbeat, and report cancellation.
	wfID, runID := tokenWorkflowIDs(req.GetTaskToken())
	if err := s.f.checkBlobSize(protoSize(req.GetDetails()), s.f.opts.BlobSizeLimitWarn, s.f.opts.BlobSizeLimitError,
		"RecordActivityTaskHeartbeat", wfID, runID); err != nil {
		it := s.f.claimAT(req.GetTaskToken())
		if it == nil {
			return nil, s.taskGone(ctx, req.GetTaskToken(), msgActivityTaskNotFound, true)
		}
		if err := s.f.activityHistoryLimit(ctx, it, closingAttempt); err != nil {
			return nil, err
		}
		failed := &workflowservice.RespondActivityTaskFailedRequest{
			TaskToken: req.GetTaskToken(),
			Failure:   serverFailure(failureReasonHeartbeatExceedsLimit, true),
			Identity:  req.GetIdentity(),
		}
		if err := failActivityAttempt(ctx, it, failed); err != nil {
			return nil, s.gone(ctx, err, req.GetTaskToken(), msgActivityTaskNotFound, true)
		}
		return &workflowservice.RecordActivityTaskHeartbeatResponse{CancelRequested: true}, nil
	}
	it := s.f.lookupAT(req.GetTaskToken())
	if it == nil {
		// The attempt timed out, or the execution closed: the SDK cancels
		// the activity's context, as with a Temporal server.
		return nil, s.taskGone(ctx, req.GetTaskToken(), msgActivityTaskNotFound, true)
	}
	if err := s.f.activityHistoryLimit(ctx, it, whenIdle(0)); err != nil {
		return nil, err
	}
	return &workflowservice.RecordActivityTaskHeartbeatResponse{CancelRequested: it.beat(req.GetDetails(), req.GetIdentity())}, nil
}

func (s *service) RespondActivityTaskCompleted(ctx context.Context, req *workflowservice.RespondActivityTaskCompletedRequest) (*workflowservice.RespondActivityTaskCompletedResponse, error) {
	it := s.f.claimAT(req.GetTaskToken())
	if it == nil {
		return nil, s.taskGone(ctx, req.GetTaskToken(), msgActivityTaskNotFound, true)
	}
	if err := s.f.activityHistoryLimit(ctx, it, closingAttempt); err != nil {
		return nil, err
	}
	// As the server's RespondActivityTaskCompleted: an oversized result is
	// recorded as a non-retryable server failure of the attempt.
	wfID, runID := tokenWorkflowIDs(req.GetTaskToken())
	if err := s.f.checkBlobSize(protoSize(req.GetResult()), s.f.opts.BlobSizeLimitWarn, s.f.opts.BlobSizeLimitError,
		"RespondActivityTaskCompleted", wfID, runID); err != nil {
		failed := &workflowservice.RespondActivityTaskFailedRequest{
			TaskToken: req.GetTaskToken(),
			Failure:   serverFailure(failureReasonCompleteResultExceedsLimit, true),
			Identity:  req.GetIdentity(),
		}
		if err := failActivityAttempt(ctx, it, failed); err != nil {
			return nil, s.gone(ctx, err, req.GetTaskToken(), msgActivityTaskNotFound, true)
		}
		return &workflowservice.RespondActivityTaskCompletedResponse{}, nil
	}
	if err := respond(ctx, it.result, it.gone, atResult{completed: req, ack: make(chan error, 1)}, "activity task"); err != nil {
		return nil, s.gone(ctx, err, req.GetTaskToken(), msgActivityTaskNotFound, true)
	}
	return &workflowservice.RespondActivityTaskCompletedResponse{}, nil
}

func (s *service) RespondActivityTaskFailed(ctx context.Context, req *workflowservice.RespondActivityTaskFailedRequest) (*workflowservice.RespondActivityTaskFailedResponse, error) {
	it := s.f.claimAT(req.GetTaskToken())
	if it == nil {
		return nil, s.taskGone(ctx, req.GetTaskToken(), msgActivityTaskNotFound, true)
	}
	// As the server's RespondActivityTaskFailed: oversized heartbeat
	// details are dropped and reported, and an oversized failure is
	// replaced by a server failure with the truncated original as its cause.
	resp := &workflowservice.RespondActivityTaskFailedResponse{}
	wfID, runID := tokenWorkflowIDs(req.GetTaskToken())
	if req.GetLastHeartbeatDetails() != nil {
		if err := s.f.checkBlobSize(protoSize(req.GetLastHeartbeatDetails()), s.f.opts.BlobSizeLimitWarn, s.f.opts.BlobSizeLimitError,
			"RespondActivityTaskFailed", wfID, runID); err != nil {
			resp.Failures = append(resp.Failures, serverFailure(failureReasonHeartbeatExceedsLimit, true))
			req.LastHeartbeatDetails = nil
		}
	}
	if err := s.f.checkBlobSize(protoSize(req.GetFailure()), s.f.opts.BlobSizeLimitWarn, s.f.opts.BlobSizeLimitError,
		"RespondActivityTaskFailed", wfID, runID); err != nil {
		replacement := serverFailure(failureReasonFailureExceedsLimit, true)
		replacement.Cause = truncateFailure(req.GetFailure(), s.f.opts.BlobSizeLimitWarn)
		req.Failure = replacement
		resp.Failures = append(resp.Failures, replacement)
	}
	if err := s.f.activityHistoryLimit(ctx, it, failedAttempt(it, req.GetFailure())); err != nil {
		return nil, err
	}
	if err := respond(ctx, it.result, it.gone, atResult{failed: req, ack: make(chan error, 1)}, "activity task"); err != nil {
		return nil, s.gone(ctx, err, req.GetTaskToken(), msgActivityTaskNotFound, true)
	}
	return resp, nil
}

func (s *service) RespondActivityTaskCanceled(ctx context.Context, req *workflowservice.RespondActivityTaskCanceledRequest) (*workflowservice.RespondActivityTaskCanceledResponse, error) {
	it := s.f.claimAT(req.GetTaskToken())
	if it == nil {
		return nil, s.taskGone(ctx, req.GetTaskToken(), msgActivityTaskNotFound, true)
	}
	if err := s.f.activityHistoryLimit(ctx, it, closingAttempt); err != nil {
		return nil, err
	}
	// As the server's RespondActivityTaskCanceled: oversized cancel details
	// are recorded as a non-retryable server failure of the attempt.
	wfID, runID := tokenWorkflowIDs(req.GetTaskToken())
	if err := s.f.checkBlobSize(protoSize(req.GetDetails()), s.f.opts.BlobSizeLimitWarn, s.f.opts.BlobSizeLimitError,
		"RespondActivityTaskCanceled", wfID, runID); err != nil {
		failed := &workflowservice.RespondActivityTaskFailedRequest{
			TaskToken: req.GetTaskToken(),
			Failure:   serverFailure(failureReasonCancelDetailsExceedsLimit, true),
			Identity:  req.GetIdentity(),
		}
		if err := failActivityAttempt(ctx, it, failed); err != nil {
			return nil, s.gone(ctx, err, req.GetTaskToken(), msgActivityTaskNotFound, true)
		}
		return &workflowservice.RespondActivityTaskCanceledResponse{}, nil
	}
	if err := respond(ctx, it.result, it.gone, atResult{canceled: req, ack: make(chan error, 1)}, "activity task"); err != nil {
		return nil, s.gone(ctx, err, req.GetTaskToken(), msgActivityTaskNotFound, true)
	}
	return &workflowservice.RespondActivityTaskCanceledResponse{}, nil
}

// failActivityAttempt hands a server-generated failure to the attempt's
// waiter exactly as a worker's RespondActivityTaskFailed does.
func failActivityAttempt(ctx context.Context, it *atItem, req *workflowservice.RespondActivityTaskFailedRequest) error {
	return respond(ctx, it.result, it.gone, atResult{failed: req, ack: make(chan error, 1)}, "activity task")
}

type acked interface{ ackChan() chan error }

func (r wtResult) ackChan() chan error { return r.ack }
func (r atResult) ackChan() chan error { return r.ack }

// The answers of a Temporal server to a response whose task is gone
// (service/history/consts and the workflow task APIs).
const (
	msgWorkflowTaskNotFound = "Workflow task not found."
	msgActivityTaskNotFound = "invalid activityID or activity already timed out or invoking workflow is completed"
	msgWorkflowCompleted    = "workflow execution already completed"
	msgQueryTaskNotFound    = "query task not found, or already expired" // matching's
)

// errTaskGone: the task a response is for stopped waiting (it timed out, or
// its execution closed) while the response was handed over.
var errTaskGone = errors.New("task gone")

// taskGone is the server's answer to a response whose task is gone:
// ErrWorkflowCompleted when the token's run has closed and closedToo
// (RespondWorkflowTaskCompleted answers "Workflow task not found." either
// way), else NotFound notFound. A token that is none of ours does not
// deserialize.
func (s *service) taskGone(ctx context.Context, token []byte, notFound string, closedToo bool) error {
	wfID, runID := tokenWorkflowIDs(token)
	if wfID == "" {
		return errInvalid("Error deserializing task token.") // the frontend's errDeserializingToken
	}
	if closedToo {
		rec, err := readRecord[wfRecord](ctx, s.store(), wfPath(s.f.opts.Namespace, wfID))
		if err == nil && (rec == nil || !rec.Open || rec.RunID != runID) {
			return errWorkflowCompleted()
		}
	}
	return serviceerror.NewNotFound(notFound)
}

// gone answers respond's errors as a Temporal server does: errTaskGone as
// taskGone, and so a response the run could not record because the run
// closed meanwhile (a terminate, say), which the server's workflow lock
// orders after the close. Other errors pass.
func (s *service) gone(ctx context.Context, err error, token []byte, notFound string, closedToo bool) error {
	var nr notRecorded
	switch {
	case errors.Is(err, errTaskGone):
		return s.taskGone(ctx, token, notFound, closedToo)
	case errors.As(err, &nr):
		wfID, runID := tokenWorkflowIDs(token)
		if rec, rerr := readRecord[wfRecord](ctx, s.store(), wfPath(s.f.opts.Namespace, wfID)); rerr == nil && (rec == nil || !rec.Open || rec.RunID != runID) {
			return s.taskGone(ctx, token, notFound, closedToo)
		}
		return serviceerror.NewNotFound(nr.Error())
	}
	return err
}

// notRecorded: the task's waiter took the response but could not record it.
type notRecorded struct {
	what string
	err  error
}

func (e notRecorded) Error() string { return e.what + " not recorded: " + e.err.Error() }

// respond hands a worker's response to the task's waiter and returns once
// the waiter recorded it. A task whose waiter is gone (timed out, execution
// closed) is errTaskGone, which the caller answers as a Temporal server
// does (taskGone).
func respond[T acked](ctx context.Context, ch chan<- T, gone <-chan struct{}, res T, what string) error {
	select {
	case ch <- res:
	case <-gone:
		return errTaskGone
	case <-ctx.Done():
		return ctx.Err()
	}
	select {
	case err := <-res.ackChan():
		var refused *serviceerror.InvalidArgument
		if errors.As(err, &refused) {
			return refused // the server refused the response: a workflow task's command
		}
		var answered taskAnswer
		if errors.As(err, &answered) {
			return answered.err // a dropped refusal's own answer (badCommand.answer)
		}
		if err != nil {
			return notRecorded{what: what, err: err} // the caller answers it (gone)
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

func (s *service) ResetStickyTaskQueue(ctx context.Context, req *workflowservice.ResetStickyTaskQueueRequest) (*workflowservice.ResetStickyTaskQueueResponse, error) {
	if err := validateExecution(req.GetExecution()); err != nil {
		return nil, err
	}
	if err := s.f.checkNamespace(req.GetNamespace()); err != nil {
		return nil, err
	}
	// As a Temporal server's history service (resetstickytaskqueue.Invoke):
	// the run, the current one when the request names none, must be open.
	wfID, runID := req.GetExecution().GetWorkflowId(), req.GetExecution().GetRunId()
	if runID == "" {
		var err error
		if runID, err = s.f.currentRun(ctx, wfID); err != nil {
			return nil, err
		}
	}
	rr, err := readRecord[runRecord](ctx, s.f.app.Storage(), runPath(s.f.opts.Namespace, runID))
	switch {
	case err != nil:
		return nil, err
	case rr == nil || rr.WorkflowID != wfID:
		return nil, errWorkflowNotFound(wfID, runID)
	case rr.Status != statusRunning:
		return nil, serviceerror.NewNotFound(msgWorkflowCompleted)
	}
	s.f.forgetSticky(runID)
	return &workflowservice.ResetStickyTaskQueueResponse{}, nil
}

// --- clients -------------------------------------------------------------------

// checkNamespace answers NamespaceNotFound for a namespace this frontend
// does not serve.
func (f *Frontend) checkNamespace(ns string) error {
	if ns != "" && ns != f.opts.Namespace {
		return serviceerror.NewNamespaceNotFound(ns)
	}
	return nil
}

func errInvalid(format string, a ...any) error {
	return serviceerror.NewInvalidArgument(fmt.Sprintf(format, a...))
}

func (s *service) StartWorkflowExecution(ctx context.Context, req *workflowservice.StartWorkflowExecutionRequest) (*workflowservice.StartWorkflowExecutionResponse, error) {
	if err := validateStart(req); err != nil {
		return nil, err
	}
	// prepareStartWorkflowRequest unaliases and validates the search
	// attributes after the checks above, before the callback and link checks.
	sa, err := s.f.validateSearchAttributes(ctx, req.GetNamespace(), req.GetSearchAttributes())
	if err != nil {
		return nil, err
	}
	if sa != req.SearchAttributes {
		req = proto.Clone(req).(*workflowservice.StartWorkflowExecutionRequest)
		req.SearchAttributes = sa
	}
	if err := validateLinks(req.GetLinks()); err != nil {
		return nil, err
	}
	if err := s.f.checkNamespace(req.GetNamespace()); err != nil {
		return nil, err
	}
	// As the server's history ValidateStart, called at the end of start
	// validation by ValidateStartWorkflowExecutionRequest.
	if err := s.f.checkStartSizes(req.GetInput(), req.GetMemo(), req.GetWorkflowId(), "StartWorkflowExecution"); err != nil {
		return nil, err
	}
	var res startResult
	eager := s.f.eagerStart(req)
	var claim *eagerClaim // the new run's first task, which its driver takes for this start
	err = s.f.withFrozen(ctx, s.f.terminatedByStart(ctx, req), func(ctx context.Context) error {
		return s.f.inTx(ctx, func(tx context.Context) (err error) {
			s.f.dropEager(claim) // the claim of an attempt that did not commit
			claim = nil
			res, err = s.f.startIn(tx, req, nil, nil, "")
			if err == nil && eager && res.started && res.outcome == "" {
				claim = s.f.claimEager(res.runID, req)
			}
			return err
		})
	})
	if err != nil {
		s.f.dropEager(claim)
		return nil, err
	}
	s.f.started(res)
	resp := s.f.startResponse(req, res)
	switch {
	case claim != nil:
		resp.EagerWorkflowTask = s.f.awaitEager(ctx, claim)
	case eager && res.started && res.outcome == startDeduped:
		// A retried request (respondToRetriedRequest).
		resp.EagerWorkflowTask = s.f.firstTaskAgain(ctx, res.runID)
	}
	if resp.EagerWorkflowTask != nil {
		resp.EagerWorkflowTask = s.f.typedTask(ctx, resp.EagerWorkflowTask)
	}
	return resp, nil
}

func (s *service) SignalWithStartWorkflowExecution(ctx context.Context, req *workflowservice.SignalWithStartWorkflowExecutionRequest) (*workflowservice.SignalWithStartWorkflowExecutionResponse, error) {
	if err := validateSignalWithStart(req); err != nil {
		return nil, err
	}
	// SignalWithStartWorkflowExecution unaliases and validates the search
	// attributes after the checks above, before it validates the links.
	sa, err := s.f.validateSearchAttributes(ctx, req.GetNamespace(), req.GetSearchAttributes())
	if err != nil {
		return nil, err
	}
	if sa != req.GetSearchAttributes() {
		req = proto.Clone(req).(*workflowservice.SignalWithStartWorkflowExecutionRequest)
		req.SearchAttributes = sa
	}
	if err := validateLinks(req.GetLinks()); err != nil {
		return nil, err
	}
	if err := s.f.checkNamespace(req.GetNamespace()); err != nil {
		return nil, err
	}
	// As the server's history ValidateStart for SignalWithStartWorkflowExecution.
	if err := s.f.checkStartSizes(req.GetInput(), req.GetMemo(), req.GetWorkflowId(), "SignalWithStartWorkflowExecution"); err != nil {
		return nil, err
	}
	// As the server's history ValidateSignal; its signal-count check needs
	// the run, below.
	if err := s.f.checkBlobSize(protoSize(req.GetSignalInput()), s.f.opts.BlobSizeLimitWarn, s.f.opts.BlobSizeLimitError,
		"SignalWithStartWorkflowExecution", req.GetWorkflowId(), ""); err != nil {
		return nil, err
	}
	// As on a Temporal server, the request's links go on the signaled event
	// and, for a run it starts, on event 1.
	sig := &InboxMessage{Kind: "signal", Name: req.GetSignalName(), Input: pj(req.GetSignalInput()), Header: pj(req.GetHeader()), Identity: req.GetIdentity(),
		Links: linksJSON(req.GetLinks())}
	start := &workflowservice.StartWorkflowExecutionRequest{
		Namespace: req.GetNamespace(), WorkflowId: req.GetWorkflowId(), WorkflowType: req.GetWorkflowType(),
		TaskQueue: req.GetTaskQueue(), Input: req.GetInput(), WorkflowExecutionTimeout: req.GetWorkflowExecutionTimeout(),
		WorkflowRunTimeout: req.GetWorkflowRunTimeout(), WorkflowTaskTimeout: req.GetWorkflowTaskTimeout(),
		Identity: req.GetIdentity(), RequestId: req.GetRequestId(), WorkflowIdReusePolicy: req.GetWorkflowIdReusePolicy(),
		WorkflowIdConflictPolicy: req.GetWorkflowIdConflictPolicy(), RetryPolicy: req.GetRetryPolicy(),
		CronSchedule: req.GetCronSchedule(), Memo: req.GetMemo(), SearchAttributes: req.GetSearchAttributes(), Header: req.GetHeader(),
		WorkflowStartDelay: req.GetWorkflowStartDelay(), Priority: req.GetPriority(), UserMetadata: req.GetUserMetadata(),
		Links: req.GetLinks(),
	}
	var res startResult
	var sent *sentMessage
	// As on a Temporal server (MigrateWorkflowIdReusePolicyForRunningWorkflow),
	// TERMINATE_IF_RUNNING is TERMINATE_EXISTING for a running workflow.
	terminating := start.GetWorkflowIdConflictPolicy() == enumspb.WORKFLOW_ID_CONFLICT_POLICY_TERMINATE_EXISTING ||
		start.GetWorkflowIdReusePolicy() == enumspb.WORKFLOW_ID_REUSE_POLICY_TERMINATE_IF_RUNNING //nolint:staticcheck // deprecated, still sent by older clients
	var frozen string
	if terminating {
		frozen = s.f.terminatedByStart(ctx, start)
	}
	err = s.f.settledFor(ctx, func(settled bool) error {
		return s.f.withFrozen(ctx, frozen, func(ctx context.Context) error {
			return s.signalWithStartIn(ctx, req, start, sig, terminating, settled, &res, &sent)
		})
	})
	if err != nil {
		return nil, s.f.overLimit(ctx, err)
	}
	if sent != nil {
		s.f.wakeRun(ctx, sent.runID)
	}
	s.f.started(res)
	return &workflowservice.SignalWithStartWorkflowExecutionResponse{RunId: res.runID, Started: res.started}, nil
}

// signalWithStartIn is SignalWithStartWorkflowExecution's transaction.
func (s *service) signalWithStartIn(ctx context.Context, req *workflowservice.SignalWithStartWorkflowExecutionRequest,
	start *workflowservice.StartWorkflowExecutionRequest, sig *InboxMessage, terminating, settled bool, res *startResult, sent **sentMessage) error {
	return s.f.inTx(ctx, func(tx context.Context) error {
		*res, *sent = startResult{}, nil
		st := s.store()
		rec, version, err := lockRecord[wfRecord](tx, st, wfPath(s.f.opts.Namespace, req.GetWorkflowId()))
		if err != nil {
			return err
		}
		if rec != nil && rec.Open && !terminating {
			// As the server's signalWorkflow: the signal count first, then
			// a request whose ID the run took is a no-op.
			if s.f.signalsLimitReached(rec) {
				return errSignalsLimitExceeded()
			}
			if s.f.workflowClosing(rec.RunID) {
				s.f.log.Info("Signal rejected because workflow is closing", "wf", rec.WorkflowID, "run", rec.RunID)
				return errWorkflowClosing()
			}
			*res = startResult{runID: rec.RunID}
			if dup, err := signalRequested(tx, st, s.f.opts.Namespace, rec.RunID, req.GetRequestId()); err != nil || dup {
				return err
			}
			if err := s.f.checkHistoryLimit(tx, rec.WorkflowID, rec.RunID, whenIdle(2), settled); err != nil {
				return err
			}
			toRun := *sig
			toRun.SkipDelay = true
			*sent, err = s.f.takeSignal(tx, rec, version, toRun, req.GetRequestId())
			return err
		}
		*res, err = s.f.startIn(tx, start, sig, nil, "")
		return err
	})
}

type sentMessage struct {
	runID string
}

type startResult struct {
	runID string
	// started: a new run was created, or the request is the one that
	// created the run (a Temporal server's respondToRetriedRequest).
	started    bool
	terminated string // the run TERMINATE_EXISTING ended
	// outcome is a Temporal server's StartOutcome when no run was created
	// (startDeduped, startReused), status the run's status then, and
	// attached tells that the run took the request ID with
	// OnConflictOptions: the response links to it (requestIDRefLink).
	outcome  string
	status   string
	attached bool
}

// A Temporal server's StartOutcome of a start that created no run.
const (
	startDeduped = "StartDeduped" // the current run took the request ID
	startReused  = "StartReused"  // the conflict policy USE_EXISTING used the open run
)

// startResponse is the response of a start whose transaction gave res, as
// a Temporal server's history StartWorkflowExecution makes it.
func (f *Frontend) startResponse(req *workflowservice.StartWorkflowExecutionRequest, res startResult) *workflowservice.StartWorkflowExecutionResponse {
	status := enumspb.WORKFLOW_EXECUTION_STATUS_RUNNING
	if res.status != "" {
		status = statusEnums[res.status]
	}
	link := startedEventLink(f.opts.Namespace, req.GetWorkflowId(), res.runID)
	if res.attached {
		link = f.requestIDRefLink(req.GetWorkflowId(), res.runID, req.GetRequestId())
	}
	return &workflowservice.StartWorkflowExecutionResponse{RunId: res.runID, Started: res.started, Status: status, Link: link}
}

// requestIDRefLink is a Temporal server's generateRequestIdRefLink: a
// reference to the request ID a run took with OnConflictOptions, when
// Options.EnableRequestIdRefLinks is on, else the run's started event.
func (f *Frontend) requestIDRefLink(wfID, runID, requestID string) *commonpb.Link {
	if !f.requestIDRefLinks.Load() {
		return startedEventLink(f.opts.Namespace, wfID, runID)
	}
	return &commonpb.Link{Variant: &commonpb.Link_WorkflowEvent_{WorkflowEvent: &commonpb.Link_WorkflowEvent{
		Namespace: f.opts.Namespace, WorkflowId: wfID, RunId: runID,
		Reference: &commonpb.Link_WorkflowEvent_RequestIdRef{RequestIdRef: &commonpb.Link_WorkflowEvent_RequestIdReference{
			RequestId: requestID, EventType: enumspb.EVENT_TYPE_WORKFLOW_EXECUTION_OPTIONS_UPDATED,
		}},
	}}}
}

// terminatedByStart is the open run a start would terminate under its
// policies (startIn), read outside a transaction, whose driver the start
// holds still (withFrozen): empty when there is none.
func (f *Frontend) terminatedByStart(ctx context.Context, req *workflowservice.StartWorkflowExecutionRequest) string {
	switch req.GetWorkflowIdConflictPolicy() {
	case enumspb.WORKFLOW_ID_CONFLICT_POLICY_USE_EXISTING:
		return ""
	case enumspb.WORKFLOW_ID_CONFLICT_POLICY_TERMINATE_EXISTING:
	default:
		if req.GetWorkflowIdReusePolicy() != enumspb.WORKFLOW_ID_REUSE_POLICY_TERMINATE_IF_RUNNING { //nolint:staticcheck // deprecated, still sent by older clients
			return ""
		}
	}
	return f.openRunID(ctx, &commonpb.WorkflowExecution{WorkflowId: req.GetWorkflowId()})
}

// started wakes the resumption loop for a new run, so that its first task
// does not wait for the loop's next poll.
func (f *Frontend) started(res startResult) {
	if res.terminated != "" {
		f.poke(res.terminated)
	}
	if res.started {
		f.app.WakeResumption()
	}
}

// startIn starts a run in tx under the workflow ID's policies: the
// conflict policy when a run is open, the reuse policy when the last one
// closed. A repeated request (a request ID the current run took, open or
// closed) gets that run, unless it is a SignalWithStart (sig) that
// restarts the run. A child's start (link) records its parent and root in
// event 1. sched is the instance of the schedule that starts the chain, if
// one does.
func (f *Frontend) startIn(tx context.Context, req *workflowservice.StartWorkflowExecutionRequest, sig *InboxMessage, link *childLink, sched string) (startResult, error) {
	ns, wfID := f.opts.Namespace, req.GetWorkflowId()
	if wfID == "" || req.GetTaskQueue().GetName() == "" || req.GetWorkflowType().GetName() == "" {
		return startResult{}, errInvalid("workflow ID, type and task queue are required")
	}
	st := f.app.Storage()
	path := wfPath(ns, wfID)
	rec, version, err := lockRecord[wfRecord](tx, st, path)
	if err != nil {
		return startResult{}, err
	}
	runID := uuid.NewString()
	var res startResult
	if rec != nil {
		// As a Temporal server's handleConflict, before the policies. A
		// repeated SignalWithStart that restarts the run starts it again
		// (startAndSignalWorkflow).
		if sig == nil && req.GetRequestId() != "" {
			if rec.RequestID == req.GetRequestId() {
				return startResult{runID: rec.RunID, started: true, outcome: startDeduped, status: rec.Status}, nil
			}
			if slices.Contains(rec.Attached, req.GetRequestId()) {
				return startResult{runID: rec.RunID, outcome: startDeduped, status: rec.Status, attached: true}, nil
			}
		}
		if rec.Open {
			terminate := false
			switch req.GetWorkflowIdConflictPolicy() {
			case enumspb.WORKFLOW_ID_CONFLICT_POLICY_USE_EXISTING:
				return f.useExisting(tx, req, rec, version)
			case enumspb.WORKFLOW_ID_CONFLICT_POLICY_TERMINATE_EXISTING:
				terminate = true
			default:
				terminate = req.GetWorkflowIdReusePolicy() == enumspb.WORKFLOW_ID_REUSE_POLICY_TERMINATE_IF_RUNNING //nolint:staticcheck // deprecated, still sent by older clients
			}
			if !terminate {
				return startResult{}, alreadyStarted("Workflow execution is already running. WorkflowId: %s, RunId: %s.", rec)
			}
			if err := f.checkRestart(tx, rec); err != nil {
				return startResult{}, err
			}
			// As the server's terminateWorkflowAction.
			if err := f.terminateIn(tx, rec, "TerminateIfRunning WorkflowIdReusePolicy", identityHistoryService,
				encodeString("terminated by new runID: "+runID), nil); err != nil {
				return startResult{}, err
			}
			res.terminated = rec.RunID
		} else {
			switch req.GetWorkflowIdReusePolicy() {
			case enumspb.WORKFLOW_ID_REUSE_POLICY_REJECT_DUPLICATE:
				return startResult{}, alreadyStarted(msgRejectDuplicate, rec)
			case enumspb.WORKFLOW_ID_REUSE_POLICY_ALLOW_DUPLICATE_FAILED_ONLY:
				if rec.Status == statusCompleted || rec.Status == statusContinuedAsNew {
					return startResult{}, alreadyStarted("Workflow execution already finished successfully. WorkflowId: %s, RunId: %s. Workflow Id reuse policy: allow duplicate workflow Id if last run failed.", rec)
				}
			}
		}
	}
	now := time.Now().UTC()
	attrs, err := startAttrs(req, runID, now)
	if err != nil {
		return startResult{}, err
	}
	if link != nil {
		attrs.ParentWorkflowNamespace, attrs.ParentWorkflowNamespaceId = ns, namespaceID(ns)
		attrs.ParentWorkflowExecution, attrs.ParentInitiatedEventId = link.parent, link.initiated
		attrs.RootWorkflowExecution = link.root
	}
	in := StartInput{
		Namespace: ns, WorkflowID: wfID, RunID: runID, Attrs: pj(attrs), StartTime: now, Signal: sig,
		UserMetadata: pj(req.GetUserMetadata()), RequestID: req.GetRequestId(), Links: linksJSON(req.GetLinks()),
	}
	if err := createRun(tx, st, newRun{in: in, attrs: attrs}); err != nil {
		return startResult{}, err
	}
	next := &wfRecord{Namespace: ns, WorkflowID: wfID, RunID: runID, FirstRunID: runID, Open: true, Status: statusRunning, RequestID: req.GetRequestId(), Schedule: sched}
	if sig != nil {
		// As the server's NewWorkflowWithSignal: the run took the signal
		// and its request.
		next.Signals = 1
		if err := addSignalRequested(tx, st, ns, runID, req.GetRequestId()); err != nil {
			return startResult{}, err
		}
	}
	if err := writeRecord(tx, st, path, next, version); err != nil {
		return startResult{}, err
	}
	f.log.Info("execution started", "wf", wfID, "type", req.GetWorkflowType().GetName(), "run", runID)
	res.runID, res.started = runID, true
	return res, nil
}

// useExisting is a start that the conflict policy USE_EXISTING gives the
// open run of rec, as a Temporal server's
// handleUseExistingWorkflowOnConflictOptions: with OnConflictOptions, the
// run gets a WorkflowExecutionOptionsUpdated event, with the request ID,
// the completion callbacks and the links the options attach; with
// AttachRequestId, a repeated request is deduplicated (startIn) and the
// response links to the request ID.
func (f *Frontend) useExisting(tx context.Context, req *workflowservice.StartWorkflowExecutionRequest, rec *wfRecord, version int64) (startResult, error) {
	res := startResult{runID: rec.RunID, outcome: startReused, status: statusRunning}
	o := req.GetOnConflictOptions()
	if o == nil {
		return res, nil
	}
	attrs := &historypb.WorkflowExecutionOptionsUpdatedEventAttributes{}
	if o.GetAttachRequestId() {
		attrs.AttachedRequestId = req.GetRequestId()
		res.attached = true
	}
	if o.GetAttachCompletionCallbacks() {
		attrs.AttachedCompletionCallbacks = req.GetCompletionCallbacks()
	}
	ev := newEvent(time.Now(), attrs)
	if o.GetAttachLinks() {
		ev.Links = req.GetLinks()
	}
	ev.WorkerMayIgnore = true
	st := f.app.Storage()
	id, err := publishInbox(tx, st, rec.RunID, InboxMessage{Kind: "options", Event: pj(ev)})
	if err != nil {
		return startResult{}, err
	}
	if res.attached && !slices.Contains(rec.Attached, attrs.AttachedRequestId) {
		rec.Attached = append(rec.Attached, attrs.AttachedRequestId)
	}
	rec.Options = id
	if err := writeRecord(tx, st, wfPath(rec.Namespace, rec.WorkflowID), rec, version); err != nil {
		return startResult{}, err
	}
	afterCommit(tx, st, func(ctx context.Context) { f.wakeRun(ctx, rec.RunID) })
	return res, nil
}

// msgRejectDuplicate is the server's refusal of a start under the reject
// duplicate reuse policy.
const msgRejectDuplicate = "Workflow execution already finished. WorkflowId: %s, RunId: %s. Workflow Id reuse policy: reject duplicate workflow Id."

// alreadyStarted is the start refusal msg (with the workflow and run IDs)
// of the workflow ID of rec, which carries the request ID that started the
// current run, as the server's generateWorkflowAlreadyStartedError.
func alreadyStarted(msg string, rec *wfRecord) error {
	return serviceerror.NewWorkflowExecutionAlreadyStarted(fmt.Sprintf(msg, rec.WorkflowID, rec.RunID), rec.RequestID, rec.RunID)
}

// checkRestart refuses, as a Temporal server does
// (resolveDuplicateWorkflowStart), a start that would terminate the open
// run of rec when that run started no longer than
// Options.WorkflowIDReuseMinimalInterval ago: only with
// Options.EnableWorkflowIDReuseStartTimeValidation, without which a
// Temporal server takes the run's start time as zero
// (Starter.resolveDuplicateWorkflowID).
func (f *Frontend) checkRestart(tx context.Context, rec *wfRecord) error {
	interval := f.minimalReuseInterval()
	if interval == 0 || !f.opts.EnableWorkflowIDReuseStartTimeValidation {
		return nil
	}
	rr, err := readRecord[runRecord](tx, f.app.Storage(), runPath(rec.Namespace, rec.RunID))
	if err != nil || rr == nil {
		return err
	}
	since := time.Since(rr.StartTime)
	if interval < since {
		return nil
	}
	return &serviceerror.ResourceExhausted{
		Cause: enumspb.RESOURCE_EXHAUSTED_CAUSE_BUSY_WORKFLOW, Scope: enumspb.RESOURCE_EXHAUSTED_SCOPE_NAMESPACE,
		Message: fmt.Sprintf("Too many restarts for workflow %s. Time since last start: %d ms", rec.WorkflowID, since.Milliseconds()),
	}
}

// openRun takes the workflow ID's record lock in tx and returns the open
// run the request names, or NotFound: no such workflow, or its run (the one
// named, or the current one) closed.
func (f *Frontend) openRun(tx context.Context, exec *commonpb.WorkflowExecution) (*wfRecord, int64, error) {
	rec, version, open, err := f.findRun(tx, exec)
	if err != nil {
		return nil, 0, err
	}
	if !open {
		return nil, 0, errWorkflowCompleted()
	}
	return rec, version, nil
}

// findRun takes the workflow ID's record lock in tx and reports whether the
// run the request names (or the current one) is open. Only the current run
// can be: rec is the workflow ID's record. A run that does not exist is
// NotFound.
func (f *Frontend) findRun(tx context.Context, exec *commonpb.WorkflowExecution) (rec *wfRecord, version int64, open bool, err error) {
	st := f.app.Storage()
	rec, version, err = lockRecord[wfRecord](tx, st, wfPath(f.opts.Namespace, exec.GetWorkflowId()))
	if err != nil {
		return nil, 0, false, err
	}
	if rec == nil {
		return nil, 0, false, errWorkflowNotFound(exec.GetWorkflowId(), exec.GetRunId())
	}
	if run := exec.GetRunId(); run != "" && run != rec.RunID {
		rr, err := readRecord[runRecord](tx, st, runPath(f.opts.Namespace, run))
		if err != nil {
			return nil, 0, false, err
		}
		if rr == nil || rr.WorkflowID != exec.GetWorkflowId() {
			return nil, 0, false, serviceerror.NewNotFoundf("workflow execution not found for workflow ID %q and run ID %q", exec.GetWorkflowId(), run)
		}
		return rec, version, false, nil
	}
	return rec, version, rec.Open, nil
}

// chainRun is the execution a cancel or terminate request names. With the
// first run of a chain, it is the workflow ID's current run, whatever run
// ID the request has, as on a Temporal server; the caller checks that the
// current run belongs to that chain.
func chainRun(exec *commonpb.WorkflowExecution, firstRunID string) *commonpb.WorkflowExecution {
	if firstRunID == "" {
		return exec
	}
	return &commonpb.WorkflowExecution{WorkflowId: exec.GetWorkflowId()}
}

// errNotInChain is the error for a current run that is not of the chain a
// request names.
func errNotInChain() error {
	return serviceerror.NewNotFound("workflow execution not found")
}

// signal puts a signal into the inbox of the run a request names, as the
// server's history SignalWorkflowExecution: a request whose ID the run
// already took is a no-op, even once the run closed; then a closed run is
// NotFound, a run that took MaximumSignalsPerExecution signals takes no
// more, and one that is closing takes none for now (workflowClosing).
func (f *Frontend) signal(ctx context.Context, exec *commonpb.WorkflowExecution, m InboxMessage, requestID string) error {
	var sent *sentMessage
	err := f.settledFor(ctx, func(settled bool) error {
		return f.signalIn(ctx, exec, m, requestID, settled, &sent)
	})
	if err != nil {
		return f.overLimit(ctx, err)
	}
	if sent != nil {
		f.wakeRun(ctx, sent.runID)
	}
	return nil
}

// signalIn is signal's transaction.
func (f *Frontend) signalIn(ctx context.Context, exec *commonpb.WorkflowExecution, m InboxMessage, requestID string, settled bool, out **sentMessage) error {
	return f.inTx(ctx, func(tx context.Context) error {
		*out = nil
		rec, version, open, err := f.findRun(tx, exec)
		if err != nil {
			return err
		}
		runID := exec.GetRunId()
		if runID == "" {
			runID = rec.RunID
		}
		if dup, err := signalRequested(tx, f.app.Storage(), f.opts.Namespace, runID, requestID); err != nil || dup {
			return err
		}
		if !open {
			return errWorkflowCompleted()
		}
		if f.signalsLimitReached(rec) {
			return errSignalsLimitExceeded()
		}
		if f.workflowClosing(runID) {
			f.log.Info("Signal rejected because workflow is closing", "wf", rec.WorkflowID, "run", runID)
			return errWorkflowClosing()
		}
		if err := f.checkHistoryLimit(tx, rec.WorkflowID, runID, whenIdle(2), settled); err != nil {
			return err
		}
		*out, err = f.takeSignal(tx, rec, version, m, requestID)
		return err
	})
}

func (s *service) SignalWorkflowExecution(ctx context.Context, req *workflowservice.SignalWorkflowExecutionRequest) (*workflowservice.SignalWorkflowExecutionResponse, error) {
	if err := validateExecution(req.GetWorkflowExecution()); err != nil {
		return nil, err
	}
	if err := validateSignalName(req.GetSignalName()); err != nil {
		return nil, err
	}
	if len(req.GetRequestId()) > maxIDLength {
		return nil, serviceerror.NewInvalidArgument("RequestId length exceeds limit.")
	}
	if err := validateLinks(req.GetLinks()); err != nil {
		return nil, err
	}
	if err := s.f.checkNamespace(req.GetNamespace()); err != nil {
		return nil, err
	}
	// As the server's SignalWorkflowExecution: reject oversized signal
	// input before anything is sent.
	if err := s.f.checkBlobSize(protoSize(req.GetInput()), s.f.opts.BlobSizeLimitWarn, s.f.opts.BlobSizeLimitError,
		"SignalWorkflowExecution", req.GetWorkflowExecution().GetWorkflowId(), req.GetWorkflowExecution().GetRunId()); err != nil {
		return nil, err
	}
	m := InboxMessage{Kind: "signal", Name: req.GetSignalName(), Input: pj(req.GetInput()), Header: pj(req.GetHeader()), Identity: req.GetIdentity(),
		Links: linksJSON(req.GetLinks())}
	if err := s.f.signal(ctx, req.GetWorkflowExecution(), m, req.GetRequestId()); err != nil {
		return nil, err
	}
	return &workflowservice.SignalWorkflowExecutionResponse{}, nil
}

// RequestCancelWorkflowExecution puts a cancel request into the run's
// inbox. As on a Temporal server, a request for a run that has closed
// succeeds and changes nothing, and so does a second request (the run adds
// no second event).
func (s *service) RequestCancelWorkflowExecution(ctx context.Context, req *workflowservice.RequestCancelWorkflowExecutionRequest) (*workflowservice.RequestCancelWorkflowExecutionResponse, error) {
	if err := validateExecution(req.GetWorkflowExecution()); err != nil {
		return nil, err
	}
	if err := validateLinks(req.GetLinks()); err != nil {
		return nil, err
	}
	if err := s.f.checkNamespace(req.GetNamespace()); err != nil {
		return nil, err
	}
	first := req.GetFirstExecutionRunId()
	exec := chainRun(req.GetWorkflowExecution(), first)
	m := InboxMessage{Kind: "cancel", Identity: req.GetIdentity(), Reason: req.GetReason(), Links: linksJSON(req.GetLinks())}
	var sent *sentMessage
	err := s.f.settledFor(ctx, func(settled bool) error {
		return s.f.inTx(ctx, func(tx context.Context) error {
			sent = nil
			rec, _, open, err := s.f.findRun(tx, exec)
			if err != nil || !open {
				return err
			}
			if first != "" && rec.FirstRunID != first {
				return errNotInChain()
			}
			if err := s.f.checkHistoryLimit(tx, rec.WorkflowID, rec.RunID, whenIdle(2), settled); err != nil {
				return err
			}
			if _, err := publishInbox(tx, s.store(), rec.RunID, m); err != nil {
				return err
			}
			sent = &sentMessage{runID: rec.RunID}
			return nil
		})
	})
	if err != nil {
		return nil, s.f.overLimit(ctx, err)
	}
	if sent != nil {
		s.f.wakeRun(ctx, sent.runID)
	}
	return &workflowservice.RequestCancelWorkflowExecutionResponse{}, nil
}

// TerminateWorkflowExecution ends the execution without running workflow
// code (terminateIn). The run that holds the romancy lock, if any, is not
// fenced off by it: it stops when it reads the status (while it waits in
// the process) or when it records its next round and finds the workflow
// ID's record changed.
func (s *service) TerminateWorkflowExecution(ctx context.Context, req *workflowservice.TerminateWorkflowExecutionRequest) (*workflowservice.TerminateWorkflowExecutionResponse, error) {
	if err := validateExecution(req.GetWorkflowExecution()); err != nil {
		return nil, err
	}
	if err := validateLinks(req.GetLinks()); err != nil {
		return nil, err
	}
	if err := s.f.checkNamespace(req.GetNamespace()); err != nil {
		return nil, err
	}
	runID, err := s.f.terminateRun(ctx, req.GetWorkflowExecution(), req.GetFirstExecutionRunId(), req.GetReason(), req.GetIdentity(), req.GetDetails(), req.GetLinks())
	if err != nil {
		return nil, err
	}
	s.f.log.Info("execution terminated", "wf", req.GetWorkflowExecution().GetWorkflowId(), "run", runID, "reason", req.GetReason())
	return &workflowservice.TerminateWorkflowExecutionResponse{}, nil
}

func (s *service) GetWorkflowExecutionHistory(ctx context.Context, req *workflowservice.GetWorkflowExecutionHistoryRequest) (*workflowservice.GetWorkflowExecutionHistoryResponse, error) {
	if err := validateExecution(req.GetExecution()); err != nil {
		return nil, err
	}
	if err := s.f.checkNamespace(req.GetNamespace()); err != nil {
		return nil, err
	}
	wfID, runID := req.GetExecution().GetWorkflowId(), req.GetExecution().GetRunId()
	var tok *historyToken
	if b := req.GetNextPageToken(); len(b) > 0 {
		t, err := decodeHistoryToken(b)
		if err != nil {
			return nil, serviceerror.NewInvalidArgument("Invalid NextPageToken.")
		}
		if runID != "" && t.RunID != "" && runID != t.RunID {
			return nil, serviceerror.NewInvalidArgument("RunId in the request does not match the NextPageToken.")
		}
		if t.RunID != "" {
			runID = t.RunID // the pages follow the run of the first one
		}
		tok = t
	}
	if runID == "" {
		// A long poll follows the run that is current now.
		current, err := s.f.currentRun(ctx, wfID)
		if err != nil {
			return nil, err
		}
		runID = current
	}
	if req.GetHistoryEventFilterType() == enumspb.HISTORY_EVENT_FILTER_TYPE_CLOSE_EVENT {
		return s.closeEvent(ctx, wfID, runID, req.GetWaitNewEvent())
	}
	// As on a Temporal server, the history has what the requests that
	// returned before this one wrote.
	s.f.awaitSettled(ctx, runID)
	changed := s.f.hist.changed() // before reading: a change after the read wakes the long poll
	events, open, err := s.f.historyNow(ctx, wfID, runID)
	if err != nil {
		return nil, err
	}
	longPoll := req.GetWaitNewEvent()
	running := false // whether the run was open when looked at now
	switch {
	case tok == nil:
		running = open
		tok = &historyToken{RunID: runID, First: 1, Next: nextEventID(events), Running: open}
	case !tok.Paging && longPoll && tok.Running:
		// A long poll waits, at most pollWait, for an event after the
		// ones handed out, or the close.
		// As a Temporal server's history long poll, it wakes when the
		// history changes here; another process's changes reach it at its
		// next look.
		deadline := time.Now().Add(pollWait)
		for open && nextEventID(events) <= tok.Next && time.Now().Before(deadline) {
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-changed:
			case <-time.After(250 * time.Millisecond):
			}
			changed = s.f.hist.changed()
			if events, open, err = s.f.historyNow(ctx, wfID, runID); err != nil {
				return nil, err
			}
		}
		running = open
		tok.First, tok.Next, tok.Running = tok.Next, nextEventID(events), open
	}
	resp := &workflowservice.GetWorkflowExecutionHistoryResponse{History: &historypb.History{Events: []*historypb.HistoryEvent{}}}
	if tok.First >= tok.Next {
		if !running {
			tok = nil
		}
	} else {
		page, more := historyPage(events, tok.First, tok.Next, historyPageSize(req.GetMaximumPageSize()))
		resp.History.Events = page
		switch {
		case more:
			tok.First, tok.Paging = page[len(page)-1].GetEventId()+1, true
		case !tok.Running || !longPoll:
			// The last page. That of a workflow task's history ends with
			// the task's events the history does not have.
			suffix, err := tok.suffix()
			if err != nil {
				return nil, serviceerror.NewInvalidArgument("Invalid NextPageToken.")
			}
			resp.History.Events = append(resp.History.Events, suffix...)
			tok = nil
		default:
			tok.Paging = false // the next long poll waits for what comes after Next
		}
	}
	if tok != nil {
		resp.NextPageToken = tok.encode()
	}
	if resp.History.Events, _, err = s.f.typedEvents(ctx, resp.History.Events); err != nil {
		return nil, err
	}
	return resp, nil
}

// closeEvent is a read of the close event only. As on a Temporal server,
// it waits for the close, for at most pollWait, even when it is not a long
// poll; a long poll that finds the run open gets a token to wait again.
func (s *service) closeEvent(ctx context.Context, wfID, runID string, longPoll bool) (*workflowservice.GetWorkflowExecutionHistoryResponse, error) {
	deadline := time.Now().Add(pollWait)
	for {
		changed := s.f.hist.changed() // before reading: a change after the read wakes the wait
		v, err := s.f.view(ctx, wfID, runID)
		if err != nil {
			return nil, err
		}
		if v.closed != nil {
			closed := v.closed
			if !followsNextRunID(ctx) {
				closed = followEvent(closed)
			}
			events, _, err := s.f.typedEvents(ctx, []*historypb.HistoryEvent{closed})
			if err != nil {
				return nil, err
			}
			return &workflowservice.GetWorkflowExecutionHistoryResponse{History: &historypb.History{Events: events}}, nil
		}
		if !time.Now().Before(deadline) {
			resp := &workflowservice.GetWorkflowExecutionHistoryResponse{History: &historypb.History{}}
			if longPoll {
				resp.NextPageToken = (&historyToken{RunID: runID, Running: true}).encode()
			}
			return resp, nil
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-changed:
		case <-time.After(250 * time.Millisecond): // another process's changes
		}
	}
}

func (s *service) DescribeWorkflowExecution(ctx context.Context, req *workflowservice.DescribeWorkflowExecutionRequest) (*workflowservice.DescribeWorkflowExecutionResponse, error) {
	if err := s.f.checkNamespace(req.GetNamespace()); err != nil {
		return nil, err
	}
	if err := validateExecution(req.GetExecution()); err != nil {
		return nil, err
	}
	if runID := req.GetExecution().GetRunId(); runID != "" {
		s.f.awaitSettled(ctx, runID)
	} else if runID, err := s.f.currentRun(ctx, req.GetExecution().GetWorkflowId()); err == nil {
		s.f.awaitSettled(ctx, runID)
	}
	v, err := s.f.view(ctx, req.GetExecution().GetWorkflowId(), req.GetExecution().GetRunId())
	if err != nil {
		return nil, err
	}
	pending, err := s.f.pendingActivities(v, time.Now())
	if err != nil {
		return nil, err
	}
	a := v.attrs
	start := v.events[0]
	searchAttrs, memo := attributesOf(v.events)
	if searchAttrs, err = s.f.typedSearchAttributes(ctx, searchAttrs); err != nil {
		return nil, err
	}
	// As a Temporal server's mutable state: the history counts the events
	// of the task in flight that the server has persisted, and the cancel
	// request shows as soon as it is taken, even while its event waits.
	var task *workflowpb.PendingWorkflowTaskInfo
	events := v.events
	if v.closed == nil {
		var inflight []*historypb.HistoryEvent
		task, inflight = s.f.pendingTask(v.in.RunID, v.events[len(v.events)-1].EventId)
		events = append(slices.Clip(v.events), inflight...)
	}
	var size int64
	cancelRequested := false
	for _, e := range events {
		size += eventBytes(e)
		cancelRequested = cancelRequested || e.EventType == enumspb.EVENT_TYPE_WORKFLOW_EXECUTION_CANCEL_REQUESTED
	}
	if !cancelRequested && v.closed == nil {
		if cancelRequested, err = s.f.cancelPending(ctx, v.in.RunID); err != nil {
			return nil, err
		}
	}
	info := &workflowpb.WorkflowExecutionInfo{
		Execution:        &commonpb.WorkflowExecution{WorkflowId: v.in.WorkflowID, RunId: v.in.RunID},
		Type:             a.GetWorkflowType(),
		StartTime:        timestamppb.New(v.in.StartTime),
		ExecutionTime:    timestamppb.New(v.in.StartTime.Add(a.GetFirstWorkflowTaskBackoff().AsDuration())),
		Status:           enumspb.WORKFLOW_EXECUTION_STATUS_RUNNING,
		HistoryLength:    int64(len(events)),
		HistorySizeBytes: size,
		TaskQueue:        a.GetTaskQueue().GetName(),
		FirstRunId:       a.GetFirstExecutionRunId(),
		Priority:         a.GetPriority(),
		// The SDK reads SearchAttributes.IndexedFields without a nil check:
		// a Temporal server always sends the message.
		SearchAttributes:  searchAttrs,
		Memo:              memo,
		ParentExecution:   a.GetParentWorkflowExecution(),
		ParentNamespaceId: a.GetParentWorkflowNamespaceId(),
		RootExecution:     a.GetRootWorkflowExecution(),
	}
	if info.RootExecution == nil { // a run that no parent started is its own root
		info.RootExecution = info.Execution
	}
	ext := &workflowpb.WorkflowExecutionExtendedInfo{
		OriginalStartTime: start.GetEventTime(),
		CancelRequested:   cancelRequested,
		RequestIdInfos:    map[string]*workflowpb.RequestIdInfo{},
	}
	if v.in.RequestID != "" {
		ext.RequestIdInfos[v.in.RequestID] = &workflowpb.RequestIdInfo{EventType: enumspb.EVENT_TYPE_WORKFLOW_EXECUTION_STARTED, EventId: 1}
	}
	if err := s.f.attachedRequestIDs(ctx, v, events, ext.RequestIdInfos); err != nil {
		return nil, err
	}
	if v.closed != nil {
		info.Status = closeStatus(v.closed.EventType)
		info.CloseTime = v.closed.EventTime
		info.ExecutionDuration = durationpb.New(v.closed.EventTime.AsTime().Sub(info.ExecutionTime.AsTime()))
	}
	// As a Temporal server's mutable state: the run expiration time is
	// the zero time without a run timeout. A reset run counts both from
	// the reset, shows its time as the last reset's, and the run it reset
	// points at it.
	ext.ExecutionExpirationTime = stampOrNil(executionExpiration(v.in, a))
	ext.RunExpirationTime = timestamppb.New(runExpiration(v.in, a))
	if orig := a.GetOriginalExecutionRunId(); orig != "" && orig != v.in.RunID {
		ext.LastResetTime = info.StartTime
	}
	ext.ResetRunId = v.resetRunID
	return &workflowservice.DescribeWorkflowExecutionResponse{
		ExecutionConfig: &workflowpb.WorkflowExecutionConfig{
			TaskQueue:                  &taskqueuepb.TaskQueue{Name: a.GetTaskQueue().GetName(), Kind: enumspb.TASK_QUEUE_KIND_NORMAL},
			WorkflowExecutionTimeout:   a.GetWorkflowExecutionTimeout(),
			WorkflowRunTimeout:         a.GetWorkflowRunTimeout(),
			DefaultWorkflowTaskTimeout: a.GetWorkflowTaskTimeout(),
			UserMetadata:               start.GetUserMetadata(),
		},
		WorkflowExecutionInfo: info,
		WorkflowExtendedInfo:  ext,
		PendingActivities:     pending,
		PendingChildren:       pendingChildren(v.events),
		PendingWorkflowTask:   task,
	}, nil
}

// attributesOf is a run's search attributes and memo: those of the start,
// then the upserts and memo changes in event order. An upserted empty
// payload removes an attribute, as on a Temporal server; the start's are
// kept as they are.
func attributesOf(events []*historypb.HistoryEvent) (*commonpb.SearchAttributes, *commonpb.Memo) {
	sa := map[string]*commonpb.Payload{}
	memo := map[string]*commonpb.Payload{}
	for _, e := range events {
		switch a := e.Attributes.(type) {
		case *historypb.HistoryEvent_WorkflowExecutionStartedEventAttributes:
			maps.Copy(sa, a.WorkflowExecutionStartedEventAttributes.GetSearchAttributes().GetIndexedFields())
			maps.Copy(memo, a.WorkflowExecutionStartedEventAttributes.GetMemo().GetFields())
		case *historypb.HistoryEvent_UpsertWorkflowSearchAttributesEventAttributes:
			sa = mergePayloads(sa, a.UpsertWorkflowSearchAttributesEventAttributes.GetSearchAttributes().GetIndexedFields())
		case *historypb.HistoryEvent_WorkflowPropertiesModifiedEventAttributes:
			memo = mergePayloads(memo, a.WorkflowPropertiesModifiedEventAttributes.GetUpsertedMemo().GetFields())
		}
	}
	return &commonpb.SearchAttributes{IndexedFields: sa}, &commonpb.Memo{Fields: memo}
}

func closeStatus(t enumspb.EventType) enumspb.WorkflowExecutionStatus {
	return statusEnums[closeStatusName(t)]
}

// --- reading executions ----------------------------------------------------------

// execView is a run as the database has it.
type execView struct {
	inst   *storage.WorkflowInstance
	in     StartInput
	attrs  *historypb.WorkflowExecutionStartedEventAttributes
	events []*historypb.HistoryEvent
	closed *historypb.HistoryEvent
	// attempts are the recorded activity attempts, by scheduled event ID.
	attempts map[int64]*activityAttempts
	// resetRunID is the run that the last reset of this run created.
	resetRunID string
}

// attachedRequestIDs adds to infos the request IDs that the run of v took
// with OnConflictOptions, as a Temporal server's execution state has them:
// at their WorkflowExecutionOptionsUpdated event in events, or buffered
// while the event waits for the run's next workflow task.
func (f *Frontend) attachedRequestIDs(ctx context.Context, v *execView, events []*historypb.HistoryEvent, infos map[string]*workflowpb.RequestIdInfo) error {
	for _, e := range events {
		if id := e.GetWorkflowExecutionOptionsUpdatedEventAttributes().GetAttachedRequestId(); id != "" {
			infos[id] = &workflowpb.RequestIdInfo{EventType: enumspb.EVENT_TYPE_WORKFLOW_EXECUTION_OPTIONS_UPDATED, EventId: e.GetEventId()}
		}
	}
	if v.closed != nil {
		return nil
	}
	rec, err := readRecord[wfRecord](ctx, f.app.Storage(), wfPath(f.opts.Namespace, v.in.WorkflowID))
	if err != nil || rec == nil || rec.RunID != v.in.RunID {
		return err
	}
	for _, id := range rec.Attached {
		if infos[id] == nil {
			infos[id] = &workflowpb.RequestIdInfo{EventType: enumspb.EVENT_TYPE_WORKFLOW_EXECUTION_OPTIONS_UPDATED, Buffered: true}
		}
	}
	return nil
}

// currentRun is the run ID of a workflow ID's current run.
func (f *Frontend) currentRun(ctx context.Context, wfID string) (string, error) {
	rec, err := readRecord[wfRecord](ctx, f.app.Storage(), wfPath(f.opts.Namespace, wfID))
	if err != nil {
		return "", err
	}
	if rec == nil {
		return "", errWorkflowNotFound(wfID, "")
	}
	return rec.RunID, nil
}

// errWorkflowNotFound is a Temporal server's NotFound for a workflow ID with
// no execution (the persistence's GetCurrentExecution), and for a run ID
// that names none (GetWorkflowExecution).
func errWorkflowNotFound(wfID, runID string) error {
	if runID == "" {
		return serviceerror.NewNotFoundf("workflow not found for ID: %v", wfID)
	}
	return serviceerror.NewNotFoundf("workflow execution not found for workflow ID %q and run ID %q", wfID, runID)
}

// view reads a run (the current one when runID is empty): event 1 from its
// input, then the events of the recorded rounds, then a Terminated event if
// it was terminated.
func (f *Frontend) view(ctx context.Context, wfID, runID string) (*execView, error) {
	f.viewCalls.Add(1)
	if runID == "" {
		var err error
		if runID, err = f.currentRun(ctx, wfID); err != nil {
			return nil, err
		}
	}
	st := f.app.Storage()
	notFound := serviceerror.NewNotFoundf("workflow execution not found for workflow ID %q and run ID %q", wfID, runID)
	vis, err := readRecord[runRecord](ctx, st, runPath(f.opts.Namespace, runID))
	if err != nil {
		return nil, err
	}
	if vis == nil || vis.WorkflowID != wfID || vis.Namespace != f.opts.Namespace {
		return nil, notFound
	}
	inst, err := st.GetInstance(ctx, runID)
	if err != nil {
		return nil, err
	}
	if inst == nil || !strings.HasPrefix(inst.WorkflowName, "temporal/") {
		return nil, notFound
	}
	v := &execView{inst: inst, attrs: &historypb.WorkflowExecutionStartedEventAttributes{}, resetRunID: vis.ResetRunID}
	if err := json.Unmarshal(inst.InputData, &v.in); err != nil {
		return nil, fmt.Errorf("decode input of %s: %w", runID, err)
	}
	if v.in.WorkflowID != wfID || v.in.Namespace != f.opts.Namespace {
		return nil, notFound
	}
	if err := decodeInto(v.in.Attrs, v.attrs); err != nil {
		return nil, err
	}
	if v.events, err = firstEvents(v.in, v.attrs); err != nil {
		return nil, fmt.Errorf("decode first events of %s: %w", runID, err)
	}
	var term *terminateRecord
	var after int64
	for {
		rows, more, err := st.GetHistoryPaginated(ctx, runID, after, 1000)
		if err != nil {
			return nil, err
		}
		for _, row := range rows {
			after = row.ID
			switch {
			case strings.HasPrefix(row.ActivityID, "round:"):
				var rec Round
				if err := json.Unmarshal(row.EventData, &rec); err != nil {
					return nil, fmt.Errorf("decode %s of %s: %w", row.ActivityID, runID, err)
				}
				evs, err := decodeEvents(rec.History)
				if err != nil {
					return nil, err
				}
				v.events = append(v.events, evs...)
			case row.ActivityID == "terminate" && term == nil:
				term = &terminateRecord{}
				_ = json.Unmarshal(row.EventData, term)
			default:
				v.addAttempt(row)
			}
		}
		if !more || len(rows) == 0 {
			break
		}
	}
	if last := v.events[len(v.events)-1]; isClose(last.EventType) {
		v.closed = last
	} else if term != nil {
		if len(term.Events) > 0 {
			held, err := decodeEvents(term.Events)
			if err != nil {
				return nil, fmt.Errorf("decode terminate of %s: %w", runID, err)
			}
			v.events = append(v.events, held...)
			last = v.events[len(v.events)-1]
		}
		e := newEvent(term.At, &historypb.WorkflowExecutionTerminatedEventAttributes{
			Reason: term.Reason, Identity: term.Identity, Details: payloads(term.Details),
		})
		e.EventId, e.TaskId, e.Links = last.EventId+1, term.TaskID, decodeLinks(term.Links)
		v.events = append(v.events, e)
		v.closed = e
	}
	return v, nil
}

// CurrentRunID is the run ID of a workflow ID's current (open or last) run.
func (f *Frontend) CurrentRunID(ctx context.Context, wfID string) (string, error) {
	return f.currentRun(ctx, wfID)
}

// ExpireLease ends the lease of the current run of a workflow ID whose
// process died, as waiting out the lease (WithStaleLockTimeout, 5 minutes
// by default) would (for tests).
func (f *Frontend) ExpireLease(ctx context.Context, wfID string) error {
	runID, err := f.currentRun(ctx, wfID)
	if err != nil {
		return err
	}
	s := f.app.Storage()
	_, err = s.DB().ExecContext(ctx, storage.Rebind(s,
		`UPDATE workflow_instances SET lock_expires_at = '2000-01-01 00:00:00' WHERE instance_id = ? AND locked_by IS NOT NULL`), runID)
	return err
}
