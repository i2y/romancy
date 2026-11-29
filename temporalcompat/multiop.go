package temporalcompat

import (
	"context"
	"errors"

	commonpb "go.temporal.io/api/common/v1"
	enumspb "go.temporal.io/api/enums/v1"
	"go.temporal.io/api/serviceerror"
	updatepb "go.temporal.io/api/update/v1"
	"go.temporal.io/api/workflowservice/v1"
	"google.golang.org/protobuf/proto"
)

// Update-with-start (ExecuteMultiOperation).
//
// A Temporal server (v1.28) takes one multi-operation: exactly [Start,
// Update], both on one workflow ID. When the ID has an open run that the
// start leaves in place (the conflict policy USE_EXISTING, the request that
// started the run sent again, or an update the run already has), the update
// goes to that run, as UpdateWorkflowExecution sends it. Otherwise the
// start's policies apply, and the transaction that creates the new run puts
// the update into its inbox, so that the run's first workflow task delivers
// it. An update ID that the current run has completed gets that outcome,
// and nothing else happens. Errors are a MultiOperationExecution with an
// error for each operation: the operation that failed has its own, the
// other "Operation was aborted.".

const multiOpMessage = "Update-with-Start could not be executed."

func errMultiOpAborted() error {
	return serviceerror.NewMultiOperationAborted("Operation was aborted.")
}

func multiOpError(startErr, updateErr error) error {
	return serviceerror.NewMultiOperationExecution(multiOpMessage, []error{startErr, updateErr})
}

// startOpError and updateOpError tell which operation a transaction error
// belongs to.
type startOpError struct{ err error }

func (e *startOpError) Error() string { return e.err.Error() }
func (e *startOpError) Unwrap() error { return e.err }

type updateOpError struct{ err error }

func (e *updateOpError) Error() string { return e.err.Error() }
func (e *updateOpError) Unwrap() error { return e.err }

func (s *service) ExecuteMultiOperation(ctx context.Context, req *workflowservice.ExecuteMultiOperationRequest) (*workflowservice.ExecuteMultiOperationResponse, error) {
	f := s.f
	if err := f.checkNamespace(req.GetNamespace()); err != nil {
		return nil, err
	}
	ops := req.GetOperations()
	if len(ops) != 2 || ops[0].GetStartWorkflow() == nil || ops[1].GetUpdateWorkflow() == nil {
		return nil, serviceerror.NewInvalidArgument("Operations have to be exactly [Start, Update].")
	}
	start := proto.Clone(ops[0].GetStartWorkflow()).(*workflowservice.StartWorkflowExecutionRequest)
	upd := proto.Clone(ops[1].GetUpdateWorkflow()).(*workflowservice.UpdateWorkflowExecutionRequest)
	if err := checkUpdateWithStart(ctx, f, start, upd); err != nil {
		return nil, err
	}
	resp, started, err := f.updateWithStart(ctx, start, upd)
	if err == nil || started || !updateAbortedByClose(err) {
		return resp, err
	}
	// The run the update went to closed before it took the update: once
	// more, which starts a run if the policies let it. A second time the
	// update's error becomes Aborted, which the client retries, as on a
	// Temporal server.
	resp, started, err = f.updateWithStart(ctx, start, upd)
	if err == nil || started || !updateAbortedByClose(err) {
		return resp, err
	}
	var me *serviceerror.MultiOperationExecution
	errors.As(err, &me)
	errs := me.OperationErrors()
	return nil, multiOpError(errs[0], serviceerror.NewAborted(errs[1].Error()))
}

// checkUpdateWithStart checks the operations as a Temporal server's
// frontend does, and fills in what it fills in: the start's request ID, the
// update's ID and wait stage.
func checkUpdateWithStart(ctx context.Context, f *Frontend, start *workflowservice.StartWorkflowExecutionRequest, upd *workflowservice.UpdateWorkflowExecutionRequest) error {
	errs := []error{checkStartOp(ctx, f, start), checkUpdateOp(upd)}
	if errs[0] == nil && errs[1] == nil {
		if start.GetWorkflowId() == upd.GetWorkflowExecution().GetWorkflowId() {
			return nil
		}
		errs[1] = serviceerror.NewInvalidArgument("WorkflowId is not consistent with previous operation(s).")
	}
	for i, err := range errs {
		if err == nil {
			errs[i] = errMultiOpAborted()
		}
	}
	return serviceerror.NewMultiOperationExecution(multiOpMessage, errs)
}

func checkStartOp(ctx context.Context, f *Frontend, req *workflowservice.StartWorkflowExecutionRequest) error {
	if err := validateStart(req); err != nil {
		return err
	}
	// The start operation uses prepareStartWorkflowRequest, whose search
	// attribute validation is inside it, before the multi-operation checks.
	sa, err := f.validateSearchAttributes(ctx, req.GetNamespace(), req.GetSearchAttributes())
	if err != nil {
		return err
	}
	req.SearchAttributes = sa
	if err := validateLinks(req.GetLinks()); err != nil {
		return err
	}
	switch {
	case req.GetCronSchedule() != "":
		return serviceerror.NewInvalidArgument("CronSchedule is not allowed.")
	case req.GetRequestEagerExecution():
		return serviceerror.NewInvalidArgument("RequestEagerExecution is not supported.")
	case req.GetWorkflowStartDelay().AsDuration() > 0:
		return serviceerror.NewInvalidArgument("WorkflowStartDelay is not supported.")
	}
	// The history's ValidateStart, after the frontend's checks: its error
	// is the start operation's, and the update is aborted.
	return f.checkStartSizes(req.GetInput(), req.GetMemo(), req.GetWorkflowId(), "ExecuteMultiOperation")
}

func checkUpdateOp(req *workflowservice.UpdateWorkflowExecutionRequest) error {
	if err := validateUpdate(req); err != nil {
		return err
	}
	switch {
	case req.GetFirstExecutionRunId() != "":
		return serviceerror.NewInvalidArgument("FirstExecutionRunId is not allowed.")
	case req.GetWorkflowExecution().GetRunId() != "":
		return serviceerror.NewInvalidArgument("RunId is not allowed.")
	}
	return nil
}

// updateAbortedByClose reports whether only the update failed, because
// the run it went to closed before taking it.
func updateAbortedByClose(err error) bool {
	var me *serviceerror.MultiOperationExecution
	if !errors.As(err, &me) || len(me.OperationErrors()) != 2 {
		return false
	}
	var nf *serviceerror.NotFound
	return errors.As(me.OperationErrors()[1], &nf) && nf.Message == abortedByCloseMessage
}

// updateWithStart carries out the operations once. started reports whether
// it started a run.
func (f *Frontend) updateWithStart(ctx context.Context, start *workflowservice.StartWorkflowExecutionRequest, upd *workflowservice.UpdateWorkflowExecutionRequest) (*workflowservice.ExecuteMultiOperationResponse, bool, error) {
	ns, wfID := f.opts.Namespace, start.GetWorkflowId()
	id := upd.GetRequest().GetMeta().GetUpdateId()
	st := f.app.Storage()
	var res startResult
	var sent *sentMessage
	var startResp *workflowservice.StartWorkflowExecutionResponse
	var outcome *updatepb.Outcome // the update had completed
	// A start that terminates the open run holds its driver still, as
	// StartWorkflowExecution does.
	err := f.withFrozen(ctx, f.terminatedByStart(ctx, start), func(ctx context.Context) error {
		return f.inTx(ctx, func(tx context.Context) error {
			res, sent, startResp, outcome = startResult{}, nil, nil, nil
			rec, _, err := lockRecord[wfRecord](tx, st, wfPath(ns, wfID))
			if err != nil {
				return err
			}
			if rec != nil {
				ur, version, err := readUpdate(tx, st, updPath(ns, rec.RunID, id))
				if err != nil {
					return err
				}
				if ur != nil && ur.Stage == updCompleted {
					outcome = &updatepb.Outcome{}
					startResp = &workflowservice.StartWorkflowExecutionResponse{RunId: rec.RunID, Status: statusEnums[rec.Status]}
					return decodeInto(ur.Outcome, outcome)
				}
				has := ur != nil && !ur.gone()
				if rec.Open && (has || rec.RequestID == start.GetRequestId() ||
					start.GetWorkflowIdConflictPolicy() == enumspb.WORKFLOW_ID_CONFLICT_POLICY_USE_EXISTING) {
					if err := f.updateBlocked(rec.RunID); err != nil {
						return &updateOpError{err}
					}
					if !has {
						if err := f.checkUpdateLimits(tx, ns, rec.RunID, upd.GetRequest()); err != nil {
							return &updateOpError{err}
						}
						if sent, err = admitIn(tx, st, ns, rec.RunID, upd.GetRequest(), version); err != nil {
							return &updateOpError{err}
						}
					}
					// No namespace in this link, as on a Temporal server.
					startResp = &workflowservice.StartWorkflowExecutionResponse{
						RunId: rec.RunID, Status: enumspb.WORKFLOW_EXECUTION_STATUS_RUNNING, Link: startedEventLink("", wfID, rec.RunID),
					}
					return nil
				}
			}
			if res, err = f.startIn(tx, start, nil, nil, ""); err != nil {
				return &startOpError{err}
			}
			if res.outcome != "" {
				// As a Temporal server's startAndUpdateWorkflow: the update
				// went to no run; the client tries both again.
				return &startOpError{serviceerror.NewUnavailablef("Workflow was not started: %v", res.outcome)}
			}
			if sent, err = admitIn(tx, st, ns, res.runID, upd.GetRequest(), 0); err != nil {
				return &updateOpError{err}
			}
			startResp = &workflowservice.StartWorkflowExecutionResponse{
				RunId: res.runID, Started: true, Status: enumspb.WORKFLOW_EXECUTION_STATUS_RUNNING, Link: startedEventLink(ns, wfID, res.runID),
			}
			return nil
		})
	})
	if err != nil {
		var ue *updateOpError
		if errors.As(err, &ue) {
			return nil, false, multiOpError(errMultiOpAborted(), ue.err)
		}
		var se *startOpError
		if errors.As(err, &se) {
			err = se.err
		}
		return nil, false, multiOpError(err, errMultiOpAborted())
	}
	if res.started {
		f.started(res)
	} else if sent != nil {
		f.wakeRun(ctx, sent.runID)
	}
	ref := &updatepb.UpdateRef{WorkflowExecution: &commonpb.WorkflowExecution{WorkflowId: wfID, RunId: startResp.GetRunId()}, UpdateId: id}
	if outcome != nil {
		return uwsResponse(startResp, &workflowservice.UpdateWorkflowExecutionResponse{
			UpdateRef: ref, Outcome: outcome, Stage: enumspb.UPDATE_WORKFLOW_EXECUTION_LIFECYCLE_STAGE_COMPLETED,
		}), false, nil
	}
	stage, outcome, err := f.waitUpdate(ctx, startResp.GetRunId(), id, upd.GetWaitPolicy().GetLifecycleStage())
	if err != nil {
		if res.started {
			return nil, true, multiOpError(nil, err)
		}
		return nil, false, multiOpError(errMultiOpAborted(), err)
	}
	return uwsResponse(startResp, &workflowservice.UpdateWorkflowExecutionResponse{UpdateRef: ref, Outcome: outcome, Stage: stage}), res.started, nil
}

func uwsResponse(start *workflowservice.StartWorkflowExecutionResponse, upd *workflowservice.UpdateWorkflowExecutionResponse) *workflowservice.ExecuteMultiOperationResponse {
	return &workflowservice.ExecuteMultiOperationResponse{Responses: []*workflowservice.ExecuteMultiOperationResponse_Response{
		{Response: &workflowservice.ExecuteMultiOperationResponse_Response_StartWorkflow{StartWorkflow: start}},
		{Response: &workflowservice.ExecuteMultiOperationResponse_Response_UpdateWorkflow{UpdateWorkflow: upd}},
	}}
}

// startedEventLink links to a run's WorkflowExecutionStarted event, as a
// Temporal server's start responses do.
func startedEventLink(ns, wfID, runID string) *commonpb.Link {
	return &commonpb.Link{Variant: &commonpb.Link_WorkflowEvent_{WorkflowEvent: &commonpb.Link_WorkflowEvent{
		Namespace: ns, WorkflowId: wfID, RunId: runID,
		Reference: &commonpb.Link_WorkflowEvent_EventRef{EventRef: &commonpb.Link_WorkflowEvent_EventReference{
			EventId: 1, EventType: enumspb.EVENT_TYPE_WORKFLOW_EXECUTION_STARTED,
		}},
	}}}
}
