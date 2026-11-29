package temporalcompat

import (
	"context"
	"fmt"
	"os"

	"go.temporal.io/api/serviceerror"
	taskqueuepb "go.temporal.io/api/taskqueue/v1"
	"go.temporal.io/api/workflowservice/v1"
)

// activityByID finds the in-flight attempt a by-ID request names: one a
// worker took, or with untaken also one no worker took yet. An empty run ID
// names the workflow ID's current run, as on a Temporal server; only the
// current run can be open.
func (s *service) activityByID(ctx context.Context, namespace, wfID, runID, activityID string, untaken bool) (*atItem, error) {
	if err := s.f.checkNamespace(namespace); err != nil {
		return nil, err
	}
	if wfID == "" {
		return nil, errInvalid("WorkflowId is not set on request.")
	}
	if activityID == "" {
		return nil, errInvalid("ActivityId is not set on request.")
	}
	rec, err := readRecord[wfRecord](ctx, s.f.app.Storage(), wfPath(s.f.opts.Namespace, wfID))
	if err != nil {
		return nil, err
	}
	if rec == nil || !rec.Open || (runID != "" && runID != rec.RunID) {
		return nil, errWorkflowCompleted()
	}
	if runID == "" {
		runID = rec.RunID
	}
	it := s.f.awaitATByID(ctx, wfID, runID, activityID)
	if it == nil {
		return nil, serviceerror.NewNotFound(fmt.Sprintf("cannot find pending activity with ActivityID %s, check workflow execution history for more details", activityID))
	}
	if !untaken {
		select {
		case <-it.taken:
		default:
			// As on a Temporal server: an activity no attempt of which has
			// started (it is queued, or waits for its retry) has nothing to
			// heartbeat, fail or cancel.
			return nil, serviceerror.NewNotFound(msgActivityTaskNotFound)
		}
	}
	return it, nil
}

// claimActivityByID is activityByID plus the token handlers' claim: the
// first response removes the attempt, so a second response finds nothing.
// With untaken (RespondActivityTaskCompletedById), an attempt no worker took
// is taken on identity's behalf, as a Temporal server completes an activity
// no attempt of which has started.
func (s *service) claimActivityByID(ctx context.Context, namespace, wfID, runID, activityID, identity string, untaken bool) (*atItem, error) {
	for {
		it, err := s.activityByID(ctx, namespace, wfID, runID, activityID, untaken)
		if err != nil {
			return nil, err
		}
		select {
		case <-it.taken:
			if s.f.claimAT([]byte(it.token)) != it {
				return nil, serviceerror.NewNotFound(msgActivityTaskNotFound)
			}
			return it, nil
		default:
		}
		if s.f.takeOnBehalf(it, identity) {
			return it, nil
		}
		// A poller, a timeout or a cancel request got the attempt first:
		// look again once it is taken or gone.
		select {
		case <-it.taken:
		case <-it.gone:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
}

func (s *service) RespondActivityTaskCompletedById(ctx context.Context, req *workflowservice.RespondActivityTaskCompletedByIdRequest) (*workflowservice.RespondActivityTaskCompletedByIdResponse, error) {
	// As the server's RespondActivityTaskCompletedById: a result in the
	// limit completes the activity, also one no attempt of which a worker
	// took; an oversized result is recorded as a non-retryable server
	// failure of the attempt, which fails as RespondActivityTaskFailed does
	// when no worker took it.
	oversized := s.f.checkBlobSize(protoSize(req.GetResult()), s.f.opts.BlobSizeLimitWarn, s.f.opts.BlobSizeLimitError,
		"RespondActivityTaskCompletedById", req.GetWorkflowId(), req.GetRunId())
	it, err := s.claimActivityByID(ctx, req.GetNamespace(), req.GetWorkflowId(), req.GetRunId(), req.GetActivityId(), req.GetIdentity(), oversized == nil)
	if err != nil {
		return nil, err
	}
	if err := s.f.activityHistoryLimit(ctx, it, closingAttempt); err != nil {
		return nil, err
	}
	if oversized != nil {
		failed := &workflowservice.RespondActivityTaskFailedRequest{
			TaskToken: []byte(it.token),
			Failure:   serverFailure(failureReasonCompleteResultExceedsLimit, true),
			Identity:  req.GetIdentity(),
		}
		if err := failActivityAttempt(ctx, it, failed); err != nil {
			return nil, s.gone(ctx, err, []byte(it.token), msgActivityTaskNotFound, true)
		}
		return &workflowservice.RespondActivityTaskCompletedByIdResponse{}, nil
	}
	completed := &workflowservice.RespondActivityTaskCompletedRequest{
		TaskToken:  []byte(it.token),
		Namespace:  req.GetNamespace(),
		ResourceId: req.GetResourceId(),
		Result:     req.GetResult(),
		Identity:   req.GetIdentity(),
	}
	if err := respond(ctx, it.result, it.gone, atResult{completed: completed, ack: make(chan error, 1)}, "activity task"); err != nil {
		return nil, s.gone(ctx, err, []byte(it.token), msgActivityTaskNotFound, true)
	}
	return &workflowservice.RespondActivityTaskCompletedByIdResponse{}, nil
}

func (s *service) RespondActivityTaskFailedById(ctx context.Context, req *workflowservice.RespondActivityTaskFailedByIdRequest) (*workflowservice.RespondActivityTaskFailedByIdResponse, error) {
	it, err := s.claimActivityByID(ctx, req.GetNamespace(), req.GetWorkflowId(), req.GetRunId(), req.GetActivityId(), req.GetIdentity(), false)
	if err != nil {
		return nil, err
	}
	// As the server's RespondActivityTaskFailedById: oversized heartbeat
	// details are dropped and reported, and an oversized failure is replaced
	// by a server failure with the truncated original as its cause.
	resp := &workflowservice.RespondActivityTaskFailedByIdResponse{}
	if req.GetLastHeartbeatDetails() != nil {
		if err := s.f.checkBlobSize(protoSize(req.GetLastHeartbeatDetails()), s.f.opts.BlobSizeLimitWarn, s.f.opts.BlobSizeLimitError,
			"RespondActivityTaskFailedById", req.GetWorkflowId(), req.GetRunId()); err != nil {
			resp.Failures = append(resp.Failures, serverFailure(failureReasonHeartbeatExceedsLimit, true))
			req.LastHeartbeatDetails = nil
		}
	}
	if err := s.f.checkBlobSize(protoSize(req.GetFailure()), s.f.opts.BlobSizeLimitWarn, s.f.opts.BlobSizeLimitError,
		"RespondActivityTaskFailedById", req.GetWorkflowId(), req.GetRunId()); err != nil {
		replacement := serverFailure(failureReasonFailureExceedsLimit, true)
		replacement.Cause = truncateFailure(req.GetFailure(), s.f.opts.BlobSizeLimitWarn)
		req.Failure = replacement
		resp.Failures = append(resp.Failures, replacement)
	}
	if err := s.f.activityHistoryLimit(ctx, it, failedAttempt(it, req.GetFailure())); err != nil {
		return nil, err
	}
	failed := &workflowservice.RespondActivityTaskFailedRequest{
		TaskToken:            []byte(it.token),
		Namespace:            req.GetNamespace(),
		ResourceId:           req.GetResourceId(),
		Failure:              req.GetFailure(),
		Identity:             req.GetIdentity(),
		LastHeartbeatDetails: req.GetLastHeartbeatDetails(),
		Cause:                req.GetCause(),
	}
	if err := respond(ctx, it.result, it.gone, atResult{failed: failed, ack: make(chan error, 1)}, "activity task"); err != nil {
		return nil, s.gone(ctx, err, []byte(it.token), msgActivityTaskNotFound, true)
	}
	return resp, nil
}

func (s *service) RespondActivityTaskCanceledById(ctx context.Context, req *workflowservice.RespondActivityTaskCanceledByIdRequest) (*workflowservice.RespondActivityTaskCanceledByIdResponse, error) {
	it, err := s.claimActivityByID(ctx, req.GetNamespace(), req.GetWorkflowId(), req.GetRunId(), req.GetActivityId(), req.GetIdentity(), false)
	if err != nil {
		return nil, err
	}
	if err := s.f.activityHistoryLimit(ctx, it, closingAttempt); err != nil {
		return nil, err
	}
	// As the server's RespondActivityTaskCanceledById: oversized cancel
	// details are recorded as a non-retryable server failure of the attempt.
	if err := s.f.checkBlobSize(protoSize(req.GetDetails()), s.f.opts.BlobSizeLimitWarn, s.f.opts.BlobSizeLimitError,
		"RespondActivityTaskCanceledById", req.GetWorkflowId(), req.GetRunId()); err != nil {
		failed := &workflowservice.RespondActivityTaskFailedRequest{
			TaskToken: []byte(it.token),
			Failure:   serverFailure(failureReasonCancelDetailsExceedsLimit, true),
			Identity:  req.GetIdentity(),
		}
		if err := failActivityAttempt(ctx, it, failed); err != nil {
			return nil, s.gone(ctx, err, []byte(it.token), msgActivityTaskNotFound, true)
		}
		return &workflowservice.RespondActivityTaskCanceledByIdResponse{}, nil
	}
	canceled := &workflowservice.RespondActivityTaskCanceledRequest{
		TaskToken:         []byte(it.token),
		Namespace:         req.GetNamespace(),
		ResourceId:        req.GetResourceId(),
		Details:           req.GetDetails(),
		Identity:          req.GetIdentity(),
		DeploymentOptions: req.GetDeploymentOptions(),
	}
	if err := respond(ctx, it.result, it.gone, atResult{canceled: canceled, ack: make(chan error, 1)}, "activity task"); err != nil {
		return nil, s.gone(ctx, err, []byte(it.token), msgActivityTaskNotFound, true)
	}
	return &workflowservice.RespondActivityTaskCanceledByIdResponse{}, nil
}

func (s *service) RecordActivityTaskHeartbeatById(ctx context.Context, req *workflowservice.RecordActivityTaskHeartbeatByIdRequest) (*workflowservice.RecordActivityTaskHeartbeatByIdResponse, error) {
	it, err := s.activityByID(ctx, req.GetNamespace(), req.GetWorkflowId(), req.GetRunId(), req.GetActivityId(), false)
	if err != nil {
		return nil, err
	}
	// As the server's RecordActivityTaskHeartbeatById: oversized details
	// fail the attempt at once, record no heartbeat, and report cancellation.
	if err := s.f.checkBlobSize(protoSize(req.GetDetails()), s.f.opts.BlobSizeLimitWarn, s.f.opts.BlobSizeLimitError,
		"RecordActivityTaskHeartbeatById", req.GetWorkflowId(), req.GetRunId()); err != nil {
		claimed, err := s.claimActivityByID(ctx, req.GetNamespace(), req.GetWorkflowId(), req.GetRunId(), req.GetActivityId(), req.GetIdentity(), false)
		if err != nil {
			return nil, err
		}
		if err := s.f.activityHistoryLimit(ctx, claimed, closingAttempt); err != nil {
			return nil, err
		}
		failed := &workflowservice.RespondActivityTaskFailedRequest{
			TaskToken: []byte(claimed.token),
			Failure:   serverFailure(failureReasonHeartbeatExceedsLimit, true),
			Identity:  req.GetIdentity(),
		}
		if err := failActivityAttempt(ctx, claimed, failed); err != nil {
			return nil, s.gone(ctx, err, []byte(claimed.token), msgActivityTaskNotFound, true)
		}
		return &workflowservice.RecordActivityTaskHeartbeatByIdResponse{CancelRequested: true}, nil
	}
	if err := s.f.activityHistoryLimit(ctx, it, whenIdle(0)); err != nil {
		return nil, err
	}
	return &workflowservice.RecordActivityTaskHeartbeatByIdResponse{CancelRequested: it.beat(req.GetDetails(), req.GetIdentity())}, nil
}

// ListTaskQueuePartitions answers one partition of each type, which this
// process owns. The task queue is checked first, as on a Temporal server.
func (s *service) ListTaskQueuePartitions(_ context.Context, req *workflowservice.ListTaskQueuePartitionsRequest) (*workflowservice.ListTaskQueuePartitionsResponse, error) {
	name := req.GetTaskQueue().GetName()
	switch {
	case req.GetTaskQueue() == nil:
		return nil, serviceerror.NewInvalidArgument("taskQueue is not set")
	case name == "":
		return nil, serviceerror.NewInvalidArgument("missing task queue name")
	}
	if err := s.f.checkNamespace(req.GetNamespace()); err != nil {
		return nil, err
	}
	host, err := os.Hostname()
	if err != nil {
		host = "localhost"
	}
	return &workflowservice.ListTaskQueuePartitionsResponse{
		ActivityTaskQueuePartitions: []*taskqueuepb.TaskQueuePartitionMetadata{{Key: name, OwnerHostName: host}},
		WorkflowTaskQueuePartitions: []*taskqueuepb.TaskQueuePartitionMetadata{{Key: name, OwnerHostName: host}},
	}, nil
}
