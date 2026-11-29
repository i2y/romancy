package temporalcompat

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"slices"
	"time"

	"github.com/google/uuid"
	batchpb "go.temporal.io/api/batch/v1"
	commonpb "go.temporal.io/api/common/v1"
	enumspb "go.temporal.io/api/enums/v1"
	"go.temporal.io/api/serviceerror"
	"go.temporal.io/api/workflowservice/v1"
	"golang.org/x/time/rate"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/i2y/romancy"
	"github.com/i2y/romancy/internal/replay"
	"github.com/i2y/romancy/internal/storage"
)

// Batch operations.
//
// On a Temporal server a batch job is a system workflow whose activity
// pages through visibility and applies the operation to every execution.
// Here the job is this record in romancy's actor FS and a romancy instance
// of the batch workflow. The record is the activity's heartbeat: every page
// adds its counts and the next page token to it in one transaction. Stop
// rewrites the record; the step sees the rewrite before another operation
// or before it writes the page, and the workflow ends.
//
// The step activity is not transactional: it applies every operation in
// the operation handler's own transaction. One transaction around a page
// would hold many workflow-ID records, and can deadlock with the parent and
// child transactions of the workflows it touches.

const batchWorkflowName = "temporalcompat/batch"

const (
	// batcherIdentity is the identity a server's batcher gives terminate
	// and cancel requests.
	batcherIdentity = "temporal-sys-batcher"
	// batchRecurAfter is the number of pages after which the batch
	// workflow recurs, keeping its history bounded.
	batchRecurAfter = 50
	// batchPageSize is a server batcher's page size.
	batchPageSize = 1000
	// batchMaxRPS is the server's worker.batcherRPS default.
	batchMaxRPS = 50.0
	// batchOperationAttempts is the server's AttemptsOnRetryableError
	// default: an operation that fails is attempted again until its attempt
	// count exceeds it, 51 attempts in all.
	batchOperationAttempts = 50
)

// batchRecord is the record of a batch job.
type batchRecord struct {
	Namespace     string          `json:"namespace"`
	JobID         string          `json:"job_id"`
	InstanceID    string          `json:"instance_id"`
	Operation     string          `json:"operation"` // terminate | cancel | signal | delete | reset
	Reason        string          `json:"reason"`
	Identity      string          `json:"identity"`
	Query         string          `json:"query"`
	Executions    json.RawMessage `json:"executions,omitempty"` // JSON list of batchExecution
	SignalName    string          `json:"signal_name,omitempty"`
	SignalInput   json.RawMessage `json:"signal_input,omitempty"` // protojson Payloads
	Reset         json.RawMessage `json:"reset,omitempty"`        // protojson BatchOperationReset
	RPS           float64         `json:"rps"`
	State         string          `json:"state"` // running | completed | failed
	StartTime     time.Time       `json:"start_time"`
	CloseTime     *time.Time      `json:"close_time,omitempty"`
	TotalEstimate int64           `json:"total_estimate"`
	Success       int64           `json:"success"`
	Failure       int64           `json:"failure"`
	Pages         int             `json:"pages"`
	PageToken     []byte          `json:"page_token,omitempty"`
	Estimated     bool            `json:"estimated"`
}

func batchPrefix(ns string) string { return "/temporal/" + nsKey(ns) + "/batch/" }

func batchPath(ns, id string) string {
	h := sha256.Sum256([]byte(id))
	return batchPrefix(ns) + hex.EncodeToString(h[:])
}

// batchExecution is one explicit target of a batch job.
type batchExecution struct {
	WorkflowID string `json:"workflow_id"`
	RunID      string `json:"run_id,omitempty"`
}

// batchIn is the input of the batch workflow.
type batchIn struct {
	Namespace string `json:"namespace"`
	JobID     string `json:"job_id"`
}

type batchStepIn struct {
	Namespace  string `json:"namespace"`
	JobID      string `json:"job_id"`
	InstanceID string `json:"instance_id"`
}

type batchStepOut struct {
	Done bool `json:"done,omitempty"`
}

func batchStepID(k int) string { return fmt.Sprintf("batch_page:%d", k) }

// runBatch is the batch workflow.
func (f *Frontend) runBatch(ctx *romancy.WorkflowContext, in batchIn) (struct{}, error) {
	err := f.batchLoop(ctx, in)
	if sig := replay.AsSuspendSignal(err); sig != nil {
		if sig.Type == replay.SuspendForRecur {
			f.resumeRecurred(ctx.InstanceID())
		} else {
			f.recheckSuspended(ctx.InstanceID())
		}
	}
	return struct{}{}, err
}

// batchLoop runs one step per page. Every decision depends on the recorded
// steps, so a replay takes the same path; after batchRecurAfter of them the
// workflow recurs and starts the count again.
func (f *Frontend) batchLoop(ctx *romancy.WorkflowContext, in batchIn) error {
	step := batchStepIn{Namespace: in.Namespace, JobID: in.JobID, InstanceID: ctx.InstanceID()}
	for k := 1; ; k++ {
		out, err := f.batchStepAct.Execute(ctx, step, romancy.WithActivityID(batchStepID(k)))
		if err != nil {
			return err
		}
		if out.Done {
			return nil
		}
		if k >= batchRecurAfter {
			_, err := romancy.Recur(ctx, in)
			return err
		}
	}
}

// batchStep processes one page of a batch job. It is the body of
// Frontend.batchStepAct.
func (f *Frontend) batchStep(ctx context.Context, in batchStepIn) (batchStepOut, error) {
	abort := func(err error) error { return abortOn("batch step", err) }
	st := f.app.Storage()
	path := batchPath(in.Namespace, in.JobID)
	rec, err := readRecord[batchRecord](ctx, st, path)
	if err != nil {
		return batchStepOut{}, abort(err)
	}
	if rec == nil || rec.InstanceID != in.InstanceID || rec.State != "running" {
		return batchStepOut{Done: true}, nil
	}

	if !rec.Estimated {
		if rec.Operation == "signal" && rec.SignalName == "" {
			// The server's validateParams fails the batch workflow. The
			// record is the workflow's outcome here.
			if err := f.failBatchJob(ctx, in); err != nil {
				return batchStepOut{}, abort(err)
			}
			return batchStepOut{Done: true}, nil
		}
		estimate, err := f.batchEstimate(ctx, rec)
		if err != nil {
			return batchStepOut{}, abort(err)
		}
		running, err := f.writeBatchEstimate(ctx, in, estimate)
		if err != nil {
			return batchStepOut{}, abort(err)
		}
		if !running {
			return batchStepOut{Done: true}, nil
		}
		rec.TotalEstimate, rec.Estimated = estimate, true
	}

	executions, next, err := f.batchPage(ctx, rec)
	if err != nil {
		return batchStepOut{}, abort(err)
	}

	limiter := rate.NewLimiter(rate.Limit(rec.RPS), int(math.Ceil(rec.RPS)))
	var success, failure int64
	lastCheck := time.Time{}
	for _, execution := range executions {
		// Look at the record before an operation, but not more than once a
		// second. A stopped job ends here without the page's partial counts.
		if time.Since(lastCheck) >= time.Second {
			cur, err := readRecord[batchRecord](ctx, st, path)
			if err != nil {
				return batchStepOut{}, abort(err)
			}
			lastCheck = time.Now()
			if cur == nil || cur.InstanceID != in.InstanceID || cur.State != "running" {
				return batchStepOut{Done: true}, nil
			}
		}

		outcome, err := f.applyBatchOperationWithRetries(ctx, limiter, rec, execution)
		if err != nil {
			return batchStepOut{}, abort(err)
		}
		if outcome {
			success++
		} else {
			failure++
		}
	}

	finished, stopped, err := f.writeBatchPage(ctx, in, success, failure, next)
	if err != nil {
		return batchStepOut{}, abort(err)
	}
	return batchStepOut{Done: finished || stopped}, nil
}

// failBatchJob marks a job failed when it is still this instance's running
// job.
func (f *Frontend) failBatchJob(ctx context.Context, in batchStepIn) error {
	return f.inTx(ctx, func(tx context.Context) error {
		st := f.app.Storage()
		cur, version, err := lockRecord[batchRecord](tx, st, batchPath(in.Namespace, in.JobID))
		if err != nil {
			return err
		}
		if cur == nil || cur.InstanceID != in.InstanceID || cur.State != "running" {
			return nil
		}
		now := time.Now().UTC()
		cur.State, cur.CloseTime = "failed", &now
		cur.Success, cur.Failure = 0, 0
		return writeRecord(tx, st, batchPath(in.Namespace, in.JobID), cur, version)
	})
}

// batchEstimate is the job's total count estimate: the explicit executions,
// or the visibility count of the adjusted query.
func (f *Frontend) batchEstimate(ctx context.Context, rec *batchRecord) (int64, error) {
	executions, err := rec.explicitExecutions()
	if err != nil {
		return 0, err
	}
	if len(rec.Executions) > 0 {
		return int64(len(executions)), nil
	}
	s := &service{f: f}
	res, err := s.CountWorkflowExecutions(ctx, &workflowservice.CountWorkflowExecutionsRequest{
		Namespace: rec.Namespace, Query: adjustBatchQuery(rec.Operation, rec.Query),
	})
	if err != nil {
		return 0, err
	}
	return res.GetCount(), nil
}

// writeBatchEstimate stores the estimate, unless the job was stopped
// meanwhile. It returns whether the job is still this instance's running job.
func (f *Frontend) writeBatchEstimate(ctx context.Context, in batchStepIn, estimate int64) (bool, error) {
	running := false
	err := f.inTx(ctx, func(tx context.Context) error {
		running = false
		st := f.app.Storage()
		path := batchPath(in.Namespace, in.JobID)
		cur, version, err := lockRecord[batchRecord](tx, st, path)
		if err != nil {
			return err
		}
		if cur == nil || cur.InstanceID != in.InstanceID || cur.State != "running" {
			return nil
		}
		cur.TotalEstimate, cur.Estimated = estimate, true
		running = true
		return writeRecord(tx, st, path, cur, version)
	})
	return running, err
}

// explicitExecutions decodes the record's explicit executions.
func (rec *batchRecord) explicitExecutions() ([]batchExecution, error) {
	if len(rec.Executions) == 0 {
		return nil, nil
	}
	var executions []batchExecution
	if err := json.Unmarshal(rec.Executions, &executions); err != nil {
		return nil, fmt.Errorf("decode batch executions: %w", err)
	}
	return executions, nil
}

// adjustBatchQuery is the server's batcher adjustQuery: every operation but
// delete applies only to running executions.
func adjustBatchQuery(operation, query string) string {
	if query == "" {
		return query
	}
	switch operation {
	case "terminate", "signal", "cancel":
		return "(" + query + ") AND (ExecutionStatus='Running')"
	default:
		return query
	}
}

// batchPage is the step's page: every explicit execution in the first (and
// only) page, or the next visibility page of the adjusted query.
func (f *Frontend) batchPage(ctx context.Context, rec *batchRecord) ([]batchExecution, []byte, error) {
	executions, err := rec.explicitExecutions()
	if err != nil {
		return nil, nil, err
	}
	if len(rec.Executions) > 0 {
		return executions, nil, nil
	}
	s := &service{f: f}
	res, err := s.ListWorkflowExecutions(ctx, &workflowservice.ListWorkflowExecutionsRequest{
		Namespace: rec.Namespace, PageSize: batchPageSize, NextPageToken: rec.PageToken,
		Query: adjustBatchQuery(rec.Operation, rec.Query),
	})
	if err != nil {
		return nil, nil, err
	}
	executions = make([]batchExecution, 0, len(res.GetExecutions()))
	for _, info := range res.GetExecutions() {
		executions = append(executions, batchExecution{
			WorkflowID: info.GetExecution().GetWorkflowId(), RunID: info.GetExecution().GetRunId(),
		})
	}
	return executions, res.GetNextPageToken(), nil
}

// applyBatchOperationWithRetries applies one operation. A NotFound is a
// success, as on a server (the execution is already gone or closed); any
// other error is retried at once, batchOperationAttempts more times. It
// returns whether the execution counts as a success. An error it returns is
// the activity's context ending, not the operation's outcome.
func (f *Frontend) applyBatchOperationWithRetries(ctx context.Context, limiter *rate.Limiter, rec *batchRecord, execution batchExecution) (bool, error) {
	for attempt := 1; ; attempt++ {
		if err := limiter.Wait(ctx); err != nil {
			return false, err
		}
		err := f.applyBatchOperation(ctx, rec, execution)
		if err == nil {
			return true, nil
		}
		var notFound *serviceerror.NotFound
		if errors.As(err, &notFound) {
			return true, nil
		}
		if attempt > batchOperationAttempts {
			f.log.Warn("batch operation failed", "job", rec.JobID, "workflow", execution.WorkflowID, "run", execution.RunID, "error", err)
			return false, nil
		}
	}
}

// applyBatchOperation applies the job's operation to one execution through
// the same handlers as the RPCs.
func (f *Frontend) applyBatchOperation(ctx context.Context, rec *batchRecord, execution batchExecution) error {
	s := &service{f: f}
	we := &commonpb.WorkflowExecution{WorkflowId: execution.WorkflowID, RunId: execution.RunID}
	var err error
	switch rec.Operation {
	case "terminate":
		_, err = s.TerminateWorkflowExecution(ctx, &workflowservice.TerminateWorkflowExecutionRequest{
			Namespace: rec.Namespace, WorkflowExecution: we, Reason: rec.Reason, Identity: batcherIdentity,
		})
	case "cancel":
		_, err = s.RequestCancelWorkflowExecution(ctx, &workflowservice.RequestCancelWorkflowExecutionRequest{
			Namespace: rec.Namespace, WorkflowExecution: we, Identity: batcherIdentity,
		})
	case "signal":
		_, err = s.SignalWorkflowExecution(ctx, &workflowservice.SignalWorkflowExecutionRequest{
			Namespace: rec.Namespace, WorkflowExecution: we, SignalName: rec.SignalName, Input: payloads(rec.SignalInput),
		})
	case "delete":
		_, err = s.DeleteWorkflowExecution(ctx, &workflowservice.DeleteWorkflowExecutionRequest{
			Namespace: rec.Namespace, WorkflowExecution: we,
		})
	case "reset":
		err = s.batchReset(ctx, rec, we)
	default:
		err = fmt.Errorf("unsupported batch operation %q", rec.Operation)
	}
	return err
}

// batchReset is a Temporal server batcher's reset of one execution: the
// point the options' target (or the old reset type) names, then a
// ResetWorkflowExecution with a new request ID.
func (s *service) batchReset(ctx context.Context, rec *batchRecord, we *commonpb.WorkflowExecution) error {
	op := &batchpb.BatchOperationReset{}
	if err := protojson.Unmarshal(rec.Reset, op); err != nil {
		return err
	}
	var eventID int64
	var err error
	var reapply enumspb.ResetReapplyType //nolint:staticcheck // the batcher passes it on
	var exclude []enumspb.ResetReapplyExcludeType
	if o := op.GetOptions(); o != nil {
		eventID, err = s.resetPointByOptions(ctx, rec.Namespace, o, we)
		reapply, exclude = o.GetResetReapplyType(), o.GetResetReapplyExcludeTypes() //nolint:staticcheck // the batcher passes it on
	} else {
		eventID, err = s.resetPointByType(ctx, rec.Namespace, op.GetResetType(), we) //nolint:staticcheck // the old fields
		reapply = op.GetResetReapplyType()                                           //nolint:staticcheck // as above
	}
	if err != nil {
		return err
	}
	_, err = s.ResetWorkflowExecution(ctx, &workflowservice.ResetWorkflowExecutionRequest{
		Namespace: rec.Namespace, WorkflowExecution: we, Reason: rec.Reason, RequestId: uuid.NewString(),
		WorkflowTaskFinishEventId: eventID,
		ResetReapplyType:          reapply, //nolint:staticcheck // the batcher passes it on
		ResetReapplyExcludeTypes:  exclude,
		PostResetOperations:       op.GetPostResetOperations(),
	})
	return err
}

// resetPointByType is the batcher's getResetEventIDByType.
func (s *service) resetPointByType(ctx context.Context, ns string, t enumspb.ResetType, we *commonpb.WorkflowExecution) (int64, error) {
	switch t {
	case enumspb.RESET_TYPE_FIRST_WORKFLOW_TASK:
		return s.firstTaskResetPoint(ctx, ns, we)
	case enumspb.RESET_TYPE_LAST_WORKFLOW_TASK:
		return s.lastTaskResetPoint(ctx, ns, we)
	default:
		return 0, serviceerror.NewInvalidArgumentf("provided reset type (%v) is not supported.", t)
	}
}

// resetPointByOptions is the batcher's getResetEventIDByOptions. A build
// ID's point may be in an earlier run, which then becomes we's run.
func (s *service) resetPointByOptions(ctx context.Context, ns string, o *commonpb.ResetOptions, we *commonpb.WorkflowExecution) (int64, error) {
	switch target := o.GetTarget().(type) {
	case *commonpb.ResetOptions_FirstWorkflowTask:
		return s.firstTaskResetPoint(ctx, ns, we)
	case *commonpb.ResetOptions_LastWorkflowTask:
		return s.lastTaskResetPoint(ctx, ns, we)
	case *commonpb.ResetOptions_WorkflowTaskId:
		return target.WorkflowTaskId, nil
	case *commonpb.ResetOptions_BuildId:
		return s.buildIDResetPoint(ctx, ns, we, target.BuildId, o.GetCurrentRunOnly())
	default:
		return 0, serviceerror.NewInvalidArgumentf("provided reset target (%+v) is not supported.", o.GetTarget())
	}
}

// firstTaskResetPoint is the batcher's getFirstWorkflowTaskEventID: the
// first completed workflow task, else one past the first scheduled one.
func (s *service) firstTaskResetPoint(ctx context.Context, ns string, we *commonpb.WorkflowExecution) (int64, error) {
	req := &workflowservice.GetWorkflowExecutionHistoryRequest{Namespace: ns, Execution: we, MaximumPageSize: 1000}
	var id int64
	for {
		res, err := s.GetWorkflowExecutionHistory(ctx, req)
		if err != nil {
			s.f.log.Error("failed to run GetWorkflowExecutionHistory", "error", err)
			return 0, errors.New("GetWorkflowExecutionHistory failed")
		}
		for _, e := range res.GetHistory().GetEvents() {
			switch e.GetEventType() {
			case enumspb.EVENT_TYPE_WORKFLOW_TASK_COMPLETED:
				return e.GetEventId(), nil
			case enumspb.EVENT_TYPE_WORKFLOW_TASK_SCHEDULED:
				if id == 0 {
					id = e.GetEventId() + 1
				}
			}
		}
		if len(res.GetNextPageToken()) == 0 {
			break
		}
		req.NextPageToken = res.GetNextPageToken()
	}
	if id == 0 {
		return 0, errors.New("unable to find any scheduled or completed task")
	}
	return id, nil
}

// lastTaskResetPoint is the batcher's getLastWorkflowTaskEventID: the last
// completed workflow task, else one past the earliest scheduled one after
// it (read backwards).
func (s *service) lastTaskResetPoint(ctx context.Context, ns string, we *commonpb.WorkflowExecution) (int64, error) {
	req := &workflowservice.GetWorkflowExecutionHistoryReverseRequest{Namespace: ns, Execution: we, MaximumPageSize: 1000}
	var id int64
	for {
		res, err := s.GetWorkflowExecutionHistoryReverse(ctx, req)
		if err != nil {
			s.f.log.Error("failed to run GetWorkflowExecutionHistoryReverse", "error", err)
			return 0, errors.New("failed to get workflow execution history")
		}
		for _, e := range res.GetHistory().GetEvents() {
			switch e.GetEventType() {
			case enumspb.EVENT_TYPE_WORKFLOW_TASK_COMPLETED:
				return e.GetEventId(), nil
			case enumspb.EVENT_TYPE_WORKFLOW_TASK_SCHEDULED:
				id = e.GetEventId() + 1
			}
		}
		if len(res.GetNextPageToken()) == 0 {
			break
		}
		req.NextPageToken = res.GetNextPageToken()
	}
	if id == 0 {
		return 0, errors.New("unable to find any scheduled or completed task")
	}
	return id, nil
}

// buildIDResetPoint is the batcher's getResetPoint: the run's auto-reset
// point for the build ID. This frontend keeps no auto-reset points, so it
// finds none.
func (s *service) buildIDResetPoint(ctx context.Context, ns string, we *commonpb.WorkflowExecution, buildID string, currentRunOnly bool) (int64, error) {
	res, err := s.DescribeWorkflowExecution(ctx, &workflowservice.DescribeWorkflowExecutionRequest{Namespace: ns, Execution: we})
	if err != nil {
		return 0, err
	}
	for _, p := range res.GetWorkflowExecutionInfo().GetAutoResetPoints().GetPoints() {
		if p.GetBuildId() != buildID {
			continue
		}
		switch {
		case !p.GetResettable():
			return 0, fmt.Errorf("Reset point for %v is not resettable", buildID) //nolint:staticcheck // the server's text
		case p.GetExpireTime() != nil && p.GetExpireTime().AsTime().Before(time.Now()):
			return 0, fmt.Errorf("Reset point for %v is expired", buildID) //nolint:staticcheck // the server's text
		case we.GetRunId() != p.GetRunId() && currentRunOnly:
			return 0, fmt.Errorf("Reset point for %v points to previous run and CurrentRunOnly is set", buildID) //nolint:staticcheck // the server's text
		}
		we.RunId = p.GetRunId()
		return p.GetFirstWorkflowTaskCompletedId(), nil
	}
	return 0, fmt.Errorf("Can't find reset point for %v", buildID) //nolint:staticcheck // the server's text
}

// writeBatchPage records a page. It returns finished when the page was the
// last one, and stopped when the record is no longer this instance's running
// job (and is not changed).
func (f *Frontend) writeBatchPage(ctx context.Context, in batchStepIn, success, failure int64, next []byte) (finished, stopped bool, err error) {
	err = f.inTx(ctx, func(tx context.Context) error {
		finished, stopped = false, false
		st := f.app.Storage()
		path := batchPath(in.Namespace, in.JobID)
		cur, version, err := lockRecord[batchRecord](tx, st, path)
		if err != nil {
			return err
		}
		if cur == nil || cur.InstanceID != in.InstanceID || cur.State != "running" {
			stopped = true
			return nil
		}
		cur.Success += success
		cur.Failure += failure
		cur.Pages++
		cur.PageToken = next
		if len(next) == 0 {
			now := time.Now().UTC()
			cur.State, cur.CloseTime = "completed", &now
			finished = true
		}
		return writeRecord(tx, st, path, cur, version)
	})
	return finished, stopped, err
}

// --- RPCs -------------------------------------------------------------------

// batchExplicitExecutions are the request's explicit executions. Current
// clients may use either the deprecated workflow-execution list or target
// executions; both name a workflow ID and a run ID here. activities tells
// whether a target is a standalone activity, which this frontend does not
// serve.
func batchExplicitExecutions(req *workflowservice.StartBatchOperationRequest) (executions []batchExecution, activities bool) {
	deprecated := req.GetExecutions() //nolint:staticcheck // server v1.28 clients use this field
	executions = make([]batchExecution, 0, len(deprecated)+len(req.GetTargetExecutions()))
	for _, execution := range deprecated {
		executions = append(executions, batchExecution{WorkflowID: execution.GetWorkflowId(), RunID: execution.GetRunId()})
	}
	for _, target := range req.GetTargetExecutions() {
		if target.GetType() != enumspb.EXECUTION_TYPE_UNSPECIFIED && target.GetType() != enumspb.EXECUTION_TYPE_WORKFLOW {
			activities = true
		}
		executions = append(executions, batchExecution{WorkflowID: target.GetBusinessId(), RunID: target.GetRunId()})
	}
	return executions, activities
}

// batchAlreadyStarted is the start failure of the job ID's system workflow
// with reject-duplicate reuse.
func batchAlreadyStarted(jobID, runID string, running bool) error {
	var msg string
	if running {
		msg = fmt.Sprintf("Workflow execution is already running. WorkflowId: %s, RunId: %s.", jobID, runID)
	} else {
		msg = fmt.Sprintf(msgRejectDuplicate, jobID, runID)
	}
	return serviceerror.NewWorkflowExecutionAlreadyStarted(msg, "", runID)
}

func (s *service) StartBatchOperation(ctx context.Context, req *workflowservice.StartBatchOperationRequest) (*workflowservice.StartBatchOperationResponse, error) {
	f := s.f
	if req.GetJobId() == "" {
		return nil, serviceerror.NewInvalidArgument("JobId is not set on request.")
	}
	if req.GetNamespace() == "" {
		return nil, serviceerror.NewInvalidArgument("Namespace is not set on request.")
	}
	executions, activities := batchExplicitExecutions(req)
	if req.GetVisibilityQuery() == "" && len(executions) == 0 {
		return nil, serviceerror.NewInvalidArgument("Workflow executions and visibility filter are not set on request.")
	}
	if req.GetVisibilityQuery() != "" && len(executions) != 0 {
		return nil, serviceerror.NewInvalidArgument("Workflow executions and visibility filter are both set on request. Only one of them is allowed.")
	}
	if len(executions) > 1000 {
		return nil, serviceerror.NewInvalidArgument("Workflow executions count exceeded.")
	}
	if req.GetReason() == "" {
		return nil, serviceerror.NewInvalidArgument("Reason is not set on request.")
	}
	if req.GetOperation() == nil {
		return nil, serviceerror.NewInvalidArgument("Batch operation is not set on request.")
	}

	running, err := f.countRunningBatchOperations(ctx, req.GetNamespace())
	if err != nil {
		return nil, err
	}
	if running >= 1 {
		return nil, &serviceerror.ResourceExhausted{
			Cause: enumspb.RESOURCE_EXHAUSTED_CAUSE_CONCURRENT_LIMIT, Scope: enumspb.RESOURCE_EXHAUSTED_SCOPE_NAMESPACE,
			Message: "Max concurrent batch operations is reached",
		}
	}
	if err := f.checkNamespace(req.GetNamespace()); err != nil {
		return nil, err
	}

	var operation, identity, signalName string
	var signalInput, reset json.RawMessage
	switch op := req.GetOperation().(type) {
	case *workflowservice.StartBatchOperationRequest_TerminationOperation:
		operation, identity = "terminate", op.TerminationOperation.GetIdentity()
	case *workflowservice.StartBatchOperationRequest_SignalOperation:
		operation, identity = "signal", op.SignalOperation.GetIdentity()
		signalName = op.SignalOperation.GetSignal()
		signalInput = pj(op.SignalOperation.GetInput())
	case *workflowservice.StartBatchOperationRequest_CancellationOperation:
		operation, identity = "cancel", op.CancellationOperation.GetIdentity()
	case *workflowservice.StartBatchOperationRequest_DeletionOperation:
		operation, identity = "delete", op.DeletionOperation.GetIdentity()
	case *workflowservice.StartBatchOperationRequest_ResetOperation:
		operation, identity = "reset", op.ResetOperation.GetIdentity()
		if o := op.ResetOperation.GetOptions(); o != nil {
			if o.GetTarget() == nil {
				return nil, serviceerror.NewInvalidArgument("batch reset missing target")
			}
		} else {
			t := op.ResetOperation.GetResetType() //nolint:staticcheck // a server still takes the old fields
			if _, ok := enumspb.ResetType_name[int32(t)]; !ok || t == enumspb.RESET_TYPE_UNSPECIFIED {
				return nil, serviceerror.NewInvalidArgumentf("unknown batch reset type %v", t)
			}
		}
		reset = pj(op.ResetOperation)
	default:
		return nil, unimplementedBatchOperation(op)
	}
	if activities {
		return nil, serviceerror.NewUnimplemented("batch operations on standalone activities are not implemented")
	}

	rps := float64(req.GetMaxOperationsPerSecond())
	if !(rps > 0 && rps <= batchMaxRPS) {
		rps = batchMaxRPS
	}
	var explicit json.RawMessage
	if len(executions) > 0 {
		explicit, err = json.Marshal(executions)
		if err != nil {
			return nil, err
		}
	}

	jobID, ns := req.GetJobId(), req.GetNamespace()
	rec := &batchRecord{
		Namespace: ns, JobID: jobID, InstanceID: uuid.NewString(), Operation: operation,
		Reason: req.GetReason(), Identity: identity, Query: req.GetVisibilityQuery(), Executions: explicit,
		SignalName: signalName, SignalInput: signalInput, Reset: reset, RPS: rps,
		State: "running", StartTime: time.Now().UTC(),
	}
	err = f.inTx(ctx, func(tx context.Context) error {
		st := f.app.Storage()
		path := batchPath(ns, jobID)
		cur, _, err := lockRecord[batchRecord](tx, st, path)
		if err != nil {
			return err
		}
		if cur != nil {
			return batchAlreadyStarted(jobID, cur.InstanceID, cur.State == "running")
		}
		wf, err := readRecord[wfRecord](tx, st, wfPath(ns, jobID))
		if err != nil {
			return err
		}
		if wf != nil {
			return batchAlreadyStarted(jobID, wf.RunID, wf.Open)
		}
		data, err := json.Marshal(batchIn{Namespace: ns, JobID: jobID})
		if err != nil {
			return err
		}
		now := time.Now().UTC()
		if err := st.CreateInstance(tx, &storage.WorkflowInstance{
			InstanceID: rec.InstanceID, WorkflowName: batchWorkflowName, Status: storage.StatusRunning,
			InputData: data, StartedAt: now, UpdatedAt: now,
		}); err != nil {
			return err
		}
		return writeRecord(tx, st, path, rec, 0)
	})
	if err != nil {
		return nil, err
	}
	f.app.WakeResumption()
	return &workflowservice.StartBatchOperationResponse{}, nil
}

// unimplementedBatchOperation is the refusal for the batch operations this
// frontend does not serve yet.
func unimplementedBatchOperation(op any) error {
	name := fmt.Sprintf("%T", op)
	switch op.(type) {
	case *workflowservice.StartBatchOperationRequest_UpdateWorkflowOptionsOperation:
		name = "update workflow options"
	case *workflowservice.StartBatchOperationRequest_UnpauseActivitiesOperation:
		name = "unpause activities"
	case *workflowservice.StartBatchOperationRequest_ResetActivitiesOperation:
		name = "reset activities"
	case *workflowservice.StartBatchOperationRequest_UpdateActivityOptionsOperation:
		name = "update activity options"
	case *workflowservice.StartBatchOperationRequest_CancelActivitiesOperation:
		name = "cancel activities"
	case *workflowservice.StartBatchOperationRequest_TerminateActivitiesOperation:
		name = "terminate activities"
	case *workflowservice.StartBatchOperationRequest_DeleteActivitiesOperation:
		name = "delete activities"
	}
	return serviceerror.NewUnimplementedf("batch operation %s is not implemented", name)
}

// countRunningBatchOperations counts the namespace's running job records.
func (f *Frontend) countRunningBatchOperations(ctx context.Context, ns string) (int, error) {
	records, err := f.listBatchRecords(ctx, ns)
	if err != nil {
		return 0, err
	}
	count := 0
	for _, rec := range records {
		if rec.State == "running" {
			count++
		}
	}
	return count, nil
}

// listBatchRecords reads every batch record of the namespace, newest first.
func (f *Frontend) listBatchRecords(ctx context.Context, ns string) ([]*batchRecord, error) {
	objs, err := f.app.Storage().FSListData(ctx, batchPrefix(ns))
	if err != nil {
		return nil, err
	}
	records := make([]*batchRecord, 0, len(objs))
	for _, obj := range objs {
		rec := &batchRecord{}
		if err := json.Unmarshal(obj.Data, rec); err != nil {
			f.log.Warn("batch: a record does not decode", "path", obj.Path, "error", err)
			continue
		}
		records = append(records, rec)
	}
	slices.SortStableFunc(records, func(a, b *batchRecord) int {
		if c := b.StartTime.Compare(a.StartTime); c != 0 {
			return c
		}
		return cmp.Compare(a.JobID, b.JobID)
	})
	return records, nil
}

func batchOperationType(operation string) enumspb.BatchOperationType {
	switch operation {
	case "terminate":
		return enumspb.BATCH_OPERATION_TYPE_TERMINATE //nolint:staticcheck // v1.28.1 reports this enum value
	case "cancel":
		return enumspb.BATCH_OPERATION_TYPE_CANCEL //nolint:staticcheck // v1.28.1 reports this enum value
	case "signal":
		return enumspb.BATCH_OPERATION_TYPE_SIGNAL //nolint:staticcheck // v1.28.1 reports this enum value
	case "delete":
		return enumspb.BATCH_OPERATION_TYPE_DELETE //nolint:staticcheck // v1.28.1 reports this enum value
	case "reset":
		return enumspb.BATCH_OPERATION_TYPE_RESET //nolint:staticcheck // v1.28.1 reports this enum value
	default:
		return enumspb.BATCH_OPERATION_TYPE_UNSPECIFIED
	}
}

func batchOperationState(state string) enumspb.BatchOperationState {
	switch state {
	case "running":
		return enumspb.BATCH_OPERATION_STATE_RUNNING
	case "completed":
		return enumspb.BATCH_OPERATION_STATE_COMPLETED
	default:
		return enumspb.BATCH_OPERATION_STATE_FAILED
	}
}

// readBatchRecord reads a job's record, or the NotFound a server answers
// for the job's missing system workflow.
func (f *Frontend) readBatchRecord(ctx context.Context, ns, jobID string) (*batchRecord, error) {
	if err := f.checkNamespace(ns); err != nil {
		return nil, err
	}
	rec, err := readRecord[batchRecord](ctx, f.app.Storage(), batchPath(ns, jobID))
	if err != nil {
		return nil, err
	}
	if rec == nil {
		return nil, errWorkflowNotFound(jobID, "")
	}
	return rec, nil
}

func (s *service) DescribeBatchOperation(ctx context.Context, req *workflowservice.DescribeBatchOperationRequest) (*workflowservice.DescribeBatchOperationResponse, error) {
	if req.GetJobId() == "" {
		return nil, serviceerror.NewInvalidArgument("JobId is not set on request.")
	}
	if req.GetNamespace() == "" {
		return nil, serviceerror.NewInvalidArgument("Namespace is not set on request.")
	}
	rec, err := s.f.readBatchRecord(ctx, req.GetNamespace(), req.GetJobId())
	if err != nil {
		return nil, err
	}
	res := &workflowservice.DescribeBatchOperationResponse{
		OperationType: batchOperationType(rec.Operation), JobId: rec.JobID, State: batchOperationState(rec.State),
		StartTime: timestamppb.New(rec.StartTime), Identity: rec.Identity, Reason: rec.Reason, Query: rec.Query,
	}
	// The targets, as later servers report them.
	executions, err := rec.explicitExecutions()
	if err != nil {
		return nil, err
	}
	for _, e := range executions {
		res.Executions = append(res.Executions, &commonpb.Execution{
			Type: enumspb.EXECUTION_TYPE_WORKFLOW, BusinessId: e.WorkflowID, RunId: e.RunID,
		})
	}
	if rec.State != "running" && rec.CloseTime != nil {
		res.CloseTime = timestamppb.New(*rec.CloseTime)
	}
	switch rec.State {
	case "completed":
		res.TotalOperationCount = rec.Success + rec.Failure
		res.CompleteOperationCount = rec.Success
		res.FailureOperationCount = rec.Failure
	case "running":
		res.TotalOperationCount = rec.TotalEstimate
		res.CompleteOperationCount = rec.Success
		res.FailureOperationCount = rec.Failure
	}
	return res, nil
}

// batchPageToken is where the next page of ListBatchOperations starts.
type batchPageToken struct {
	Offset int `json:"offset"`
}

func (s *service) ListBatchOperations(ctx context.Context, req *workflowservice.ListBatchOperationsRequest) (*workflowservice.ListBatchOperationsResponse, error) {
	f := s.f
	if req.GetNamespace() == "" {
		return nil, serviceerror.NewInvalidArgument("Namespace is not set on request.")
	}
	if err := f.checkNamespace(req.GetNamespace()); err != nil {
		return nil, err
	}
	var token batchPageToken
	if len(req.GetNextPageToken()) > 0 {
		if err := json.Unmarshal(req.GetNextPageToken(), &token); err != nil || token.Offset < 0 {
			return nil, serviceerror.NewInvalidArgument("invalid next page token")
		}
	}
	records, err := f.listBatchRecords(ctx, req.GetNamespace())
	if err != nil {
		return nil, err
	}
	size := int(req.GetPageSize())
	if size < 1 || size > 1000 {
		size = 1000
	}
	start := min(token.Offset, len(records))
	end := min(start+size, len(records))
	res := &workflowservice.ListBatchOperationsResponse{}
	for _, rec := range records[start:end] {
		info := &batchpb.BatchOperationInfo{
			JobId: rec.JobID, State: batchOperationState(rec.State), StartTime: timestamppb.New(rec.StartTime),
		}
		if rec.CloseTime != nil {
			info.CloseTime = timestamppb.New(*rec.CloseTime)
		}
		res.OperationInfo = append(res.OperationInfo, info)
	}
	if end < len(records) {
		res.NextPageToken, _ = json.Marshal(batchPageToken{Offset: end})
	}
	return res, nil
}

func (s *service) StopBatchOperation(ctx context.Context, req *workflowservice.StopBatchOperationRequest) (*workflowservice.StopBatchOperationResponse, error) {
	f := s.f
	if req.GetJobId() == "" {
		return nil, serviceerror.NewInvalidArgument("JobId is not set on request.")
	}
	if req.GetNamespace() == "" {
		return nil, serviceerror.NewInvalidArgument("Namespace is not set on request.")
	}
	if req.GetReason() == "" {
		return nil, serviceerror.NewInvalidArgument("Reason is not set on request.")
	}
	if err := f.checkNamespace(req.GetNamespace()); err != nil {
		return nil, err
	}
	err := f.inTx(ctx, func(tx context.Context) error {
		st := f.app.Storage()
		path := batchPath(req.GetNamespace(), req.GetJobId())
		rec, version, err := lockRecord[batchRecord](tx, st, path)
		if err != nil {
			return err
		}
		if rec == nil {
			return errWorkflowNotFound(req.GetJobId(), "")
		}
		if rec.State != "running" {
			return errWorkflowCompleted()
		}
		now := time.Now().UTC()
		rec.State, rec.CloseTime = "failed", &now
		return writeRecord(tx, st, path, rec, version)
	})
	if err != nil {
		return nil, err
	}
	return &workflowservice.StopBatchOperationResponse{}, nil
}
