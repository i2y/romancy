package temporalcompat_test

import (
	"errors"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"
	batchpb "go.temporal.io/api/batch/v1"
	commonpb "go.temporal.io/api/common/v1"
	enumspb "go.temporal.io/api/enums/v1"
	historypb "go.temporal.io/api/history/v1"
	"go.temporal.io/api/serviceerror"
	"go.temporal.io/api/workflowservice/v1"
	"go.temporal.io/sdk/client"
	"go.temporal.io/sdk/worker"
	"go.temporal.io/sdk/workflow"
	"google.golang.org/protobuf/types/known/emptypb"

	"github.com/i2y/romancy/temporalcompat"
)

// batchReleasableWorkflow waits for the signal "release", or for a cancel.
// A Receive by itself does not return on a cancel, so the cancel is selected
// on ctx.Done.
func batchReleasableWorkflow(ctx workflow.Context) error {
	sel := workflow.NewSelector(ctx)
	sel.AddReceive(workflow.GetSignalChannel(ctx, "release"), func(c workflow.ReceiveChannel, _ bool) { c.Receive(ctx, nil) })
	sel.AddReceive(ctx.Done(), func(workflow.ReceiveChannel, bool) {})
	sel.Select(ctx)
	return ctx.Err()
}

// batchInputWorkflow completes with the string its "batch-input" signal carries.
func batchInputWorkflow(ctx workflow.Context) (string, error) {
	var input string
	workflow.GetSignalChannel(ctx, "batch-input").Receive(ctx, &input)
	return input, nil
}

func batchImmediateWorkflow(workflow.Context) error { return nil }

func registerBatchReleasable(reg worker.Registry, name string) {
	registerWorkflow(reg, name, batchReleasableWorkflow)
}

func batchTermination(identity string) *workflowservice.StartBatchOperationRequest_TerminationOperation {
	return &workflowservice.StartBatchOperationRequest_TerminationOperation{
		TerminationOperation: &batchpb.BatchOperationTermination{Identity: identity},
	}
}

func validBatchStartRequest(jobID string) *workflowservice.StartBatchOperationRequest {
	return &workflowservice.StartBatchOperationRequest{
		Namespace:       temporalcompat.Namespace,
		VisibilityQuery: "WorkflowType = 'batch-no-such-type'",
		JobId:           jobID,
		Reason:          "batch test reason",
		Operation:       batchTermination("batch-test-user"),
	}
}

func waitBatchState(t *testing.T, ws workflowservice.WorkflowServiceClient, jobID string, want enumspb.BatchOperationState) *workflowservice.DescribeBatchOperationResponse {
	t.Helper()
	var out *workflowservice.DescribeBatchOperationResponse
	waitForCondition(t, "batch "+jobID+" "+want.String(), 10*time.Second, func() (bool, error) {
		ctx, cancel := rpcCtx(3 * time.Second)
		defer cancel()
		res, err := ws.DescribeBatchOperation(ctx, &workflowservice.DescribeBatchOperationRequest{
			Namespace: temporalcompat.Namespace, JobId: jobID,
		})
		if err != nil {
			return false, err
		}
		if res.GetState() == want {
			out = res
			return true, nil
		}
		return false, nil
	})
	return out
}

func startBatch(t *testing.T, ws workflowservice.WorkflowServiceClient, req *workflowservice.StartBatchOperationRequest) {
	t.Helper()
	ctx, cancel := rpcCtx(5 * time.Second)
	defer cancel()
	if _, err := ws.StartBatchOperation(ctx, req); err != nil {
		t.Fatalf("start batch %q: %v", req.GetJobId(), err)
	}
}

func TestBatchTerminateByQuery(t *testing.T) {
	t.Parallel()
	const wfType = "batch-terminate-target"
	e := newEnv(t, func(reg worker.Registry) { registerBatchReleasable(reg, wfType) })
	ws := e.client.WorkflowService()

	runs := make([]client.WorkflowRun, 0, 3)
	for i := range 3 {
		runs = append(runs, startWorkflow(t, e, client.StartWorkflowOptions{ID: fmt.Sprintf("batch-term-%d", i)}, wfType))
	}
	closed := startWorkflow(t, e, client.StartWorkflowOptions{ID: "batch-term-closed"}, wfType)
	ctx, cancel := rpcCtx(5 * time.Second)
	if err := e.client.SignalWorkflow(ctx, closed.GetID(), closed.GetRunID(), "release", nil); err != nil {
		cancel()
		t.Fatalf("release closed target: %v", err)
	}
	cancel()
	if err := getWorkflowResult(t, closed, nil); err != nil {
		t.Fatalf("closed target: %v", err)
	}

	req := validBatchStartRequest("batch-terminate-job")
	req.VisibilityQuery = "WorkflowType = '" + wfType + "'"
	startBatch(t, ws, req)
	desc := waitBatchState(t, ws, req.GetJobId(), enumspb.BATCH_OPERATION_STATE_COMPLETED)
	if desc.GetOperationType() != enumspb.BATCH_OPERATION_TYPE_TERMINATE { //nolint:staticcheck // v1.28.1 reports this enum value
		t.Fatalf("operation type = %s, want TERMINATE", desc.GetOperationType())
	}
	if desc.GetTotalOperationCount() != 3 || desc.GetCompleteOperationCount() != 3 || desc.GetFailureOperationCount() != 0 {
		t.Fatalf("counts = total %d complete %d failure %d, want 3/3/0",
			desc.GetTotalOperationCount(), desc.GetCompleteOperationCount(), desc.GetFailureOperationCount())
	}
	if desc.GetIdentity() != "batch-test-user" || desc.GetReason() != "batch test reason" {
		t.Fatalf("identity/reason = %q/%q", desc.GetIdentity(), desc.GetReason())
	}
	if desc.GetQuery() != req.GetVisibilityQuery() || len(desc.GetExecutions()) != 0 {
		t.Fatalf("query/executions = %q/%v", desc.GetQuery(), desc.GetExecutions())
	}
	if desc.GetStartTime() == nil || desc.GetCloseTime() == nil || desc.GetCloseTime().AsTime().Before(desc.GetStartTime().AsTime()) {
		t.Fatalf("start/close = %v/%v", desc.GetStartTime(), desc.GetCloseTime())
	}

	for i, run := range runs {
		d := describeWorkflow(t, e.client, run.GetID(), run.GetRunID())
		if d.Status != enumspb.WORKFLOW_EXECUTION_STATUS_TERMINATED {
			t.Fatalf("target %d status = %s, want TERMINATED", i, d.Status)
		}
		var terminated *historyTerminatedAttrs
		for _, ev := range collectHistory(t, e.client, run.GetID(), run.GetRunID()) {
			if attrs := ev.GetWorkflowExecutionTerminatedEventAttributes(); attrs != nil {
				terminated = &historyTerminatedAttrs{reason: attrs.GetReason(), identity: attrs.GetIdentity()}
			}
		}
		if terminated == nil {
			t.Fatalf("target %d has no terminated event", i)
		}
		if terminated.reason != "batch test reason" || terminated.identity != "temporal-sys-batcher" {
			t.Fatalf("target %d terminated event = reason %q identity %q", i, terminated.reason, terminated.identity)
		}
	}
	if d := describeWorkflow(t, e.client, closed.GetID(), closed.GetRunID()); d.Status != enumspb.WORKFLOW_EXECUTION_STATUS_COMPLETED {
		t.Fatalf("closed target status = %s, want still COMPLETED", d.Status)
	}
}

type historyTerminatedAttrs struct {
	reason   string
	identity string
}

func TestBatchSignalByExplicitExecutions(t *testing.T) {
	t.Parallel()
	const wfType = "batch-signal-target"
	e := newEnv(t, func(reg worker.Registry) { registerWorkflow(reg, wfType, batchInputWorkflow) })
	ws := e.client.WorkflowService()

	first := startWorkflow(t, e, client.StartWorkflowOptions{ID: "batch-signal-0"}, wfType)
	second := startWorkflow(t, e, client.StartWorkflowOptions{ID: "batch-signal-1"}, wfType)
	missing := &commonpb.WorkflowExecution{WorkflowId: "batch-signal-missing", RunId: uuid.NewString()}
	req := validBatchStartRequest("batch-signal-job")
	req.VisibilityQuery = ""
	req.Executions = []*commonpb.WorkflowExecution{ //nolint:staticcheck // v1.28.1 batch requests use this field
		{WorkflowId: first.GetID(), RunId: first.GetRunID()},
		{WorkflowId: second.GetID(), RunId: second.GetRunID()},
		missing,
	}
	req.Operation = &workflowservice.StartBatchOperationRequest_SignalOperation{
		SignalOperation: &batchpb.BatchOperationSignal{Signal: "batch-input", Input: mustPayloads(t, "payload from batch"), Identity: "signal-user"},
	}
	startBatch(t, ws, req)

	for i, run := range []client.WorkflowRun{first, second} {
		var out string
		if err := getWorkflowResult(t, run, &out); err != nil {
			t.Fatalf("target %d: %v", i, err)
		}
		if out != "payload from batch" {
			t.Fatalf("target %d result = %q", i, out)
		}
	}
	desc := waitBatchState(t, ws, req.GetJobId(), enumspb.BATCH_OPERATION_STATE_COMPLETED)
	if desc.GetTotalOperationCount() != 3 || desc.GetCompleteOperationCount() != 3 || desc.GetFailureOperationCount() != 0 {
		t.Fatalf("counts = total %d complete %d failure %d, want 3/3/0 (the missing execution is a success)",
			desc.GetTotalOperationCount(), desc.GetCompleteOperationCount(), desc.GetFailureOperationCount())
	}
	if desc.GetOperationType() != enumspb.BATCH_OPERATION_TYPE_SIGNAL || desc.GetIdentity() != "signal-user" { //nolint:staticcheck // v1.28.1 reports this enum value
		t.Fatalf("type/identity = %s/%q", desc.GetOperationType(), desc.GetIdentity())
	}
	targets := make([]string, 0, len(desc.GetExecutions()))
	for _, x := range desc.GetExecutions() {
		if x.GetType() != enumspb.EXECUTION_TYPE_WORKFLOW {
			t.Fatalf("target %v: type %s", x, x.GetType())
		}
		targets = append(targets, x.GetBusinessId()+"/"+x.GetRunId())
	}
	want := []string{first.GetID() + "/" + first.GetRunID(), second.GetID() + "/" + second.GetRunID(), missing.GetWorkflowId() + "/" + missing.GetRunId()}
	if !slices.Equal(targets, want) || desc.GetQuery() != "" {
		t.Fatalf("executions/query = %v/%q, want %v and no query", targets, desc.GetQuery(), want)
	}
}

// TestBatchTargetExecutions: the target executions of later clients name
// workflows as the deprecated executions do; a standalone activity among
// them is refused, since this frontend serves none.
func TestBatchTargetExecutions(t *testing.T) {
	t.Parallel()
	const wfType = "batch-target-executions"
	e := newEnv(t, func(reg worker.Registry) { registerBatchReleasable(reg, wfType) })
	ws := e.client.WorkflowService()

	run := startWorkflow(t, e, client.StartWorkflowOptions{ID: "batch-target-0"}, wfType)
	req := validBatchStartRequest("batch-target-activity")
	req.VisibilityQuery = ""
	req.TargetExecutions = []*commonpb.Execution{
		{Type: enumspb.EXECUTION_TYPE_WORKFLOW, BusinessId: run.GetID()},
		{Type: enumspb.EXECUTION_TYPE_ACTIVITY, BusinessId: "an-activity"},
	}
	ctx, cancel := rpcCtx(5 * time.Second)
	_, err := ws.StartBatchOperation(ctx, req)
	cancel()
	var unimplemented *serviceerror.Unimplemented
	if !errors.As(asServiceError(err), &unimplemented) {
		t.Fatalf("activity target: %v, want Unimplemented", err)
	}

	req.JobId = "batch-target-workflow"
	req.TargetExecutions = req.TargetExecutions[:1]
	startBatch(t, ws, req)
	desc := waitBatchState(t, ws, req.GetJobId(), enumspb.BATCH_OPERATION_STATE_COMPLETED)
	if desc.GetTotalOperationCount() != 1 || desc.GetCompleteOperationCount() != 1 {
		t.Fatalf("counts = total %d complete %d, want 1/1", desc.GetTotalOperationCount(), desc.GetCompleteOperationCount())
	}
	if d := describeWorkflow(t, e.client, run.GetID(), run.GetRunID()); d.Status != enumspb.WORKFLOW_EXECUTION_STATUS_TERMINATED {
		t.Fatalf("target status = %s, want TERMINATED", d.Status)
	}
}

func TestBatchCancelByQuery(t *testing.T) {
	t.Parallel()
	const wfType = "batch-cancel-target"
	e := newEnv(t, func(reg worker.Registry) { registerBatchReleasable(reg, wfType) })
	ws := e.client.WorkflowService()

	runs := make([]client.WorkflowRun, 0, 2)
	for i := range 2 {
		runs = append(runs, startWorkflow(t, e, client.StartWorkflowOptions{ID: fmt.Sprintf("batch-cancel-%d", i)}, wfType))
	}
	req := validBatchStartRequest("batch-cancel-job")
	req.VisibilityQuery = "WorkflowType = '" + wfType + "'"
	req.Operation = &workflowservice.StartBatchOperationRequest_CancellationOperation{
		CancellationOperation: &batchpb.BatchOperationCancellation{Identity: "cancel-user"},
	}
	startBatch(t, ws, req)
	desc := waitBatchState(t, ws, req.GetJobId(), enumspb.BATCH_OPERATION_STATE_COMPLETED)
	if desc.GetTotalOperationCount() != 2 || desc.GetCompleteOperationCount() != 2 || desc.GetFailureOperationCount() != 0 {
		t.Fatalf("counts = total %d complete %d failure %d, want 2/2/0",
			desc.GetTotalOperationCount(), desc.GetCompleteOperationCount(), desc.GetFailureOperationCount())
	}
	for i, run := range runs {
		waitForCondition(t, fmt.Sprintf("target %d canceled", i), 5*time.Second, func() (bool, error) {
			d := describeWorkflow(t, e.client, run.GetID(), run.GetRunID())
			return d.Status == enumspb.WORKFLOW_EXECUTION_STATUS_CANCELED, nil
		})
	}
}

func TestBatchDeleteClosedExecutions(t *testing.T) {
	t.Parallel()
	const wfType = "batch-delete-target"
	e := newEnv(t, func(reg worker.Registry) { registerWorkflow(reg, wfType, batchImmediateWorkflow) })
	ws := e.client.WorkflowService()

	executions := make([]*commonpb.WorkflowExecution, 0, 2)
	for i := range 2 {
		run := startWorkflow(t, e, client.StartWorkflowOptions{ID: fmt.Sprintf("batch-delete-%d", i)}, wfType)
		if err := getWorkflowResult(t, run, nil); err != nil {
			t.Fatalf("target %d: %v", i, err)
		}
		executions = append(executions, &commonpb.WorkflowExecution{WorkflowId: run.GetID(), RunId: run.GetRunID()})
	}
	req := validBatchStartRequest("batch-delete-job")
	req.VisibilityQuery = ""
	req.Executions = executions //nolint:staticcheck // v1.28.1 batch requests use this field
	req.Operation = &workflowservice.StartBatchOperationRequest_DeletionOperation{
		DeletionOperation: &batchpb.BatchOperationDeletion{Identity: "delete-user"},
	}
	startBatch(t, ws, req)
	desc := waitBatchState(t, ws, req.GetJobId(), enumspb.BATCH_OPERATION_STATE_COMPLETED)
	if desc.GetTotalOperationCount() != 2 || desc.GetCompleteOperationCount() != 2 || desc.GetFailureOperationCount() != 0 {
		t.Fatalf("counts = total %d complete %d failure %d, want 2/2/0",
			desc.GetTotalOperationCount(), desc.GetCompleteOperationCount(), desc.GetFailureOperationCount())
	}
	for _, execution := range executions {
		ctx, cancel := rpcCtx(5 * time.Second)
		_, err := ws.DescribeWorkflowExecution(ctx, &workflowservice.DescribeWorkflowExecutionRequest{
			Namespace: temporalcompat.Namespace, Execution: execution,
		})
		cancel()
		requireNotFound(t, err, "describe deleted "+execution.GetWorkflowId())
	}
}

func TestBatchOperationFailureCounts(t *testing.T) {
	t.Parallel()
	e := newEnv(t, nil)
	ws := e.client.WorkflowService()
	req := validBatchStartRequest("batch-failure-job")
	req.VisibilityQuery = ""
	req.Executions = []*commonpb.WorkflowExecution{{WorkflowId: ""}} //nolint:staticcheck // v1.28.1 batch requests use this field
	startBatch(t, ws, req)
	desc := waitBatchState(t, ws, req.GetJobId(), enumspb.BATCH_OPERATION_STATE_COMPLETED)
	if desc.GetTotalOperationCount() != 1 || desc.GetCompleteOperationCount() != 0 || desc.GetFailureOperationCount() != 1 {
		t.Fatalf("counts = total %d complete %d failure %d, want 1/0/1",
			desc.GetTotalOperationCount(), desc.GetCompleteOperationCount(), desc.GetFailureOperationCount())
	}
}

func TestBatchSignalWithEmptyNameFails(t *testing.T) {
	t.Parallel()
	e := newEnv(t, nil)
	ws := e.client.WorkflowService()
	req := validBatchStartRequest("batch-empty-signal-job")
	req.Operation = &workflowservice.StartBatchOperationRequest_SignalOperation{
		SignalOperation: &batchpb.BatchOperationSignal{Input: mustPayloads(t, "unused"), Identity: "signal-user"},
	}
	startBatch(t, ws, req)
	desc := waitBatchState(t, ws, req.GetJobId(), enumspb.BATCH_OPERATION_STATE_FAILED)
	if desc.GetTotalOperationCount() != 0 || desc.GetCompleteOperationCount() != 0 || desc.GetFailureOperationCount() != 0 {
		t.Fatalf("counts = total %d complete %d failure %d, want all zero",
			desc.GetTotalOperationCount(), desc.GetCompleteOperationCount(), desc.GetFailureOperationCount())
	}
	if desc.GetCloseTime() == nil {
		t.Fatal("failed job has no close time")
	}
}

func TestBatchStartValidation(t *testing.T) {
	t.Parallel()
	e := newEnv(t, nil)
	ws := e.client.WorkflowService()
	many := make([]*commonpb.WorkflowExecution, 1001)
	for i := range many {
		many[i] = &commonpb.WorkflowExecution{WorkflowId: fmt.Sprintf("too-many-%d", i)}
	}
	cases := []struct {
		name string
		edit func(*workflowservice.StartBatchOperationRequest)
		want string
	}{
		{"job ID before reason", func(r *workflowservice.StartBatchOperationRequest) { r.JobId, r.Reason = "", "" }, "JobId is not set on request."},
		{"namespace before reason", func(r *workflowservice.StartBatchOperationRequest) { r.Namespace, r.Reason = "", "" }, "Namespace is not set on request."},
		{"no target before reason", func(r *workflowservice.StartBatchOperationRequest) { r.VisibilityQuery, r.Reason = "", "" },
			"Workflow executions and visibility filter are not set on request."},
		{"both targets before reason", func(r *workflowservice.StartBatchOperationRequest) {
			r.Executions = []*commonpb.WorkflowExecution{{WorkflowId: "x"}} //nolint:staticcheck // v1.28.1 batch requests use this field
			r.Reason = ""
		}, "Workflow executions and visibility filter are both set on request. Only one of them is allowed."},
		{"too many before reason", func(r *workflowservice.StartBatchOperationRequest) {
			r.VisibilityQuery, r.Executions, r.Reason = "", many, "" //nolint:staticcheck // v1.28.1 batch requests use this field
		}, "Workflow executions count exceeded."},
		{"empty reason", func(r *workflowservice.StartBatchOperationRequest) { r.Reason = "" }, "Reason is not set on request."},
		{"operation missing", func(r *workflowservice.StartBatchOperationRequest) { r.Operation = nil }, "Batch operation is not set on request."},
	}
	for _, c := range cases {
		req := validBatchStartRequest("batch-validation")
		c.edit(req)
		ctx, cancel := rpcCtx(5 * time.Second)
		_, err := ws.StartBatchOperation(ctx, req)
		cancel()
		requireInvalidArgumentMessage(t, c.name, err, c.want)
	}

	// A reset names its point: the options' target, or the old reset type.
	resets := []struct {
		name string
		op   *batchpb.BatchOperationReset
		want string
	}{
		{"reset without a type", &batchpb.BatchOperationReset{}, "unknown batch reset type Unspecified"},
		{"reset with an unknown type", &batchpb.BatchOperationReset{ResetType: enumspb.ResetType(99)}, "unknown batch reset type 99"}, //nolint:staticcheck // the old field
		{"reset options without a target", &batchpb.BatchOperationReset{Options: &commonpb.ResetOptions{}}, "batch reset missing target"},
	}
	for _, c := range resets {
		req := validBatchStartRequest("batch-reset-validation")
		req.Operation = &workflowservice.StartBatchOperationRequest_ResetOperation{ResetOperation: c.op}
		ctx, cancel := rpcCtx(5 * time.Second)
		_, err := ws.StartBatchOperation(ctx, req)
		cancel()
		requireInvalidArgumentMessage(t, c.name, err, c.want)
	}

	// The operations this frontend does not serve are named in an
	// Unimplemented refusal.
	req := validBatchStartRequest("batch-unimplemented")
	req.Operation = &workflowservice.StartBatchOperationRequest_UpdateWorkflowOptionsOperation{
		UpdateWorkflowOptionsOperation: &batchpb.BatchOperationUpdateWorkflowExecutionOptions{},
	}
	ctx, cancel := rpcCtx(5 * time.Second)
	_, err := ws.StartBatchOperation(ctx, req)
	cancel()
	var unimplemented *serviceerror.Unimplemented
	if !errors.As(asServiceError(err), &unimplemented) || unimplemented.Message != "batch operation update workflow options is not implemented" {
		t.Fatalf("update workflow options operation: %v, want Unimplemented", err)
	}
}

func TestBatchRPCValidation(t *testing.T) {
	t.Parallel()
	e := newEnv(t, nil)
	ws := e.client.WorkflowService()

	ctx, cancel := rpcCtx(5 * time.Second)
	_, err := ws.DescribeBatchOperation(ctx, &workflowservice.DescribeBatchOperationRequest{Namespace: ""})
	cancel()
	requireInvalidArgumentMessage(t, "describe without job ID", err, "JobId is not set on request.")
	ctx, cancel = rpcCtx(5 * time.Second)
	_, err = ws.DescribeBatchOperation(ctx, &workflowservice.DescribeBatchOperationRequest{JobId: "x"})
	cancel()
	requireInvalidArgumentMessage(t, "describe without namespace", err, "Namespace is not set on request.")

	ctx, cancel = rpcCtx(5 * time.Second)
	_, err = ws.ListBatchOperations(ctx, &workflowservice.ListBatchOperationsRequest{})
	cancel()
	requireInvalidArgumentMessage(t, "list without namespace", err, "Namespace is not set on request.")

	ctx, cancel = rpcCtx(5 * time.Second)
	_, err = ws.StopBatchOperation(ctx, &workflowservice.StopBatchOperationRequest{})
	cancel()
	requireInvalidArgumentMessage(t, "stop without anything", err, "JobId is not set on request.")
	ctx, cancel = rpcCtx(5 * time.Second)
	_, err = ws.StopBatchOperation(ctx, &workflowservice.StopBatchOperationRequest{JobId: "x"})
	cancel()
	requireInvalidArgumentMessage(t, "stop without namespace", err, "Namespace is not set on request.")
	ctx, cancel = rpcCtx(5 * time.Second)
	_, err = ws.StopBatchOperation(ctx, &workflowservice.StopBatchOperationRequest{JobId: "x", Namespace: temporalcompat.Namespace})
	cancel()
	requireInvalidArgumentMessage(t, "stop without reason", err, "Reason is not set on request.")

	missingMessage := "workflow not found for ID: batch-no-such-job"
	ctx, cancel = rpcCtx(5 * time.Second)
	_, err = ws.DescribeBatchOperation(ctx, &workflowservice.DescribeBatchOperationRequest{
		Namespace: temporalcompat.Namespace, JobId: "batch-no-such-job",
	})
	cancel()
	requireNotFoundMessage(t, "describe a missing job", err, missingMessage)
	ctx, cancel = rpcCtx(5 * time.Second)
	_, err = ws.StopBatchOperation(ctx, &workflowservice.StopBatchOperationRequest{
		Namespace: temporalcompat.Namespace, JobId: "batch-no-such-job", Reason: "stop",
	})
	cancel()
	requireNotFoundMessage(t, "stop a missing job", err, missingMessage)
}

func TestBatchConcurrentOperationAndStop(t *testing.T) {
	t.Parallel()
	const wfType = "batch-stop-target"
	e := newEnv(t, func(reg worker.Registry) { registerBatchReleasable(reg, wfType) })
	ws := e.client.WorkflowService()

	runs := make([]client.WorkflowRun, 0, 5)
	for i := range 5 {
		runs = append(runs, startWorkflow(t, e, client.StartWorkflowOptions{ID: fmt.Sprintf("batch-stop-%d", i)}, wfType))
	}
	slow := validBatchStartRequest("batch-slow-job")
	slow.VisibilityQuery = "WorkflowType = '" + wfType + "'"
	slow.MaxOperationsPerSecond = 1
	startBatch(t, ws, slow)

	other := validBatchStartRequest("batch-other-job")
	ctx, cancel := rpcCtx(5 * time.Second)
	_, err := ws.StartBatchOperation(ctx, other)
	cancel()
	var exhausted *serviceerror.ResourceExhausted
	if !errors.As(asServiceError(err), &exhausted) {
		t.Fatalf("second start: %v, want ResourceExhausted", err)
	}
	if exhausted.Cause != enumspb.RESOURCE_EXHAUSTED_CAUSE_CONCURRENT_LIMIT || exhausted.Scope != enumspb.RESOURCE_EXHAUSTED_SCOPE_NAMESPACE ||
		exhausted.Message != "Max concurrent batch operations is reached" {
		t.Fatalf("resource exhausted = cause %s scope %s message %q", exhausted.Cause, exhausted.Scope, exhausted.Message)
	}

	// The first operation is immediate; the next four are one second apart.
	time.Sleep(200 * time.Millisecond)
	ctx, cancel = rpcCtx(5 * time.Second)
	_, err = ws.StopBatchOperation(ctx, &workflowservice.StopBatchOperationRequest{
		Namespace: temporalcompat.Namespace, JobId: slow.GetJobId(), Reason: "stop the batch", Identity: "tester",
	})
	cancel()
	if err != nil {
		t.Fatalf("stop batch: %v", err)
	}
	desc := waitBatchState(t, ws, slow.GetJobId(), enumspb.BATCH_OPERATION_STATE_FAILED)
	if desc.GetTotalOperationCount() != 0 || desc.GetCompleteOperationCount() != 0 || desc.GetFailureOperationCount() != 0 {
		t.Fatalf("stopped counts = total %d complete %d failure %d, want all zero",
			desc.GetTotalOperationCount(), desc.GetCompleteOperationCount(), desc.GetFailureOperationCount())
	}
	terminated := 0
	for _, run := range runs {
		if describeWorkflow(t, e.client, run.GetID(), run.GetRunID()).Status == enumspb.WORKFLOW_EXECUTION_STATUS_TERMINATED {
			terminated++
		}
	}
	if terminated >= 5 {
		t.Fatalf("all 5 targets were terminated before the stop took effect")
	}

	ctx, cancel = rpcCtx(5 * time.Second)
	_, err = ws.StopBatchOperation(ctx, &workflowservice.StopBatchOperationRequest{
		Namespace: temporalcompat.Namespace, JobId: slow.GetJobId(), Reason: "stop again",
	})
	cancel()
	requireNotFoundMessage(t, "second stop", err, "workflow execution already completed")

	// A failed job no longer counts toward the namespace's one running batch.
	replacement := validBatchStartRequest("batch-replacement-job")
	replacement.VisibilityQuery = "WorkflowType = '" + wfType + "'"
	startBatch(t, ws, replacement)
	waitBatchState(t, ws, replacement.GetJobId(), enumspb.BATCH_OPERATION_STATE_COMPLETED)
}

func TestBatchDuplicateJobIDs(t *testing.T) {
	t.Parallel()
	const wfType = "batch-duplicate-target"
	e := newEnv(t, func(reg worker.Registry) { registerBatchReleasable(reg, wfType) })
	ws := e.client.WorkflowService()

	// A batch job ID is a workflow ID with reject-duplicate reuse: a batch
	// record with the ID rejects a second job, running or closed.
	for i := range 2 {
		startWorkflow(t, e, client.StartWorkflowOptions{ID: fmt.Sprintf("batch-duplicate-target-%d", i)}, wfType)
	}
	running := validBatchStartRequest("batch-duplicate-job")
	running.VisibilityQuery = "WorkflowType = '" + wfType + "'"
	running.MaxOperationsPerSecond = 1
	startBatch(t, ws, running)
	ctx, cancel := rpcCtx(5 * time.Second)
	_, stopErr := ws.StopBatchOperation(ctx, &workflowservice.StopBatchOperationRequest{
		Namespace: temporalcompat.Namespace, JobId: running.GetJobId(), Reason: "stop duplicate test",
	})
	cancel()
	if stopErr != nil {
		t.Fatalf("stop duplicate job: %v", stopErr)
	}
	waitBatchState(t, ws, running.GetJobId(), enumspb.BATCH_OPERATION_STATE_FAILED)
	ctx, cancel = rpcCtx(5 * time.Second)
	_, err := ws.StartBatchOperation(ctx, running)
	cancel()
	var started *serviceerror.WorkflowExecutionAlreadyStarted
	if !errors.As(asServiceError(err), &started) {
		t.Fatalf("duplicate closed job: %v, want WorkflowExecutionAlreadyStarted", err)
	}
	wantMessage := fmt.Sprintf("Workflow execution already finished. WorkflowId: %s, RunId: %s. Workflow Id reuse policy: reject duplicate workflow Id.", running.GetJobId(), started.RunId)
	if started.Message != wantMessage {
		t.Fatalf("duplicate closed job message = %q, want %q", started.Message, wantMessage)
	}

	// So does an ordinary workflow ID record with the same ID.
	run := startWorkflow(t, e, client.StartWorkflowOptions{ID: "batch-id-collision"}, wfType)
	collision := validBatchStartRequest(run.GetID())
	ctx, cancel = rpcCtx(5 * time.Second)
	_, err = ws.StartBatchOperation(ctx, collision)
	cancel()
	started = nil
	if !errors.As(asServiceError(err), &started) {
		t.Fatalf("job ID colliding with a workflow: %v, want WorkflowExecutionAlreadyStarted", err)
	}
	wantMessage = fmt.Sprintf("Workflow execution is already running. WorkflowId: %s, RunId: %s.", run.GetID(), run.GetRunID())
	if started.Message != wantMessage {
		t.Fatalf("workflow collision message = %q, want %q", started.Message, wantMessage)
	}
}

func TestBatchListOperationsPagesNewestFirst(t *testing.T) {
	t.Parallel()
	e := newEnv(t, nil)
	ws := e.client.WorkflowService()
	ids := make([]string, 0, 3)
	for i := range 3 {
		req := validBatchStartRequest(fmt.Sprintf("batch-list-%d", i))
		req.Operation = &workflowservice.StartBatchOperationRequest_DeletionOperation{
			DeletionOperation: &batchpb.BatchOperationDeletion{Identity: "lister"},
		}
		startBatch(t, ws, req)
		waitBatchState(t, ws, req.GetJobId(), enumspb.BATCH_OPERATION_STATE_COMPLETED)
		ids = append(ids, req.GetJobId())
		time.Sleep(5 * time.Millisecond)
	}

	var got []string
	var token []byte
	for page := 0; ; page++ {
		if page > 3 {
			t.Fatalf("list did not finish after %d pages", page)
		}
		ctx, cancel := rpcCtx(5 * time.Second)
		res, err := ws.ListBatchOperations(ctx, &workflowservice.ListBatchOperationsRequest{
			Namespace: temporalcompat.Namespace, PageSize: 1, NextPageToken: token,
		})
		cancel()
		if err != nil {
			t.Fatalf("list page %d: %v", page, err)
		}
		if len(res.GetOperationInfo()) != 1 {
			t.Fatalf("list page %d has %d jobs, want 1", page, len(res.GetOperationInfo()))
		}
		info := res.GetOperationInfo()[0]
		if info.GetState() != enumspb.BATCH_OPERATION_STATE_COMPLETED || info.GetStartTime() == nil || info.GetCloseTime() == nil {
			t.Fatalf("list info = %v", info)
		}
		got = append(got, info.GetJobId())
		token = res.GetNextPageToken()
		if len(token) == 0 {
			break
		}
	}
	want := []string{ids[2], ids[1], ids[0]}
	if len(got) != len(want) {
		t.Fatalf("listed %d jobs, want %d", len(got), len(want))
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("listed order = %v, want %v", got, want)
		}
	}

	ctx, cancel := rpcCtx(5 * time.Second)
	_, err := ws.ListBatchOperations(ctx, &workflowservice.ListBatchOperationsRequest{
		Namespace: temporalcompat.Namespace, PageSize: 1, NextPageToken: []byte("not-json"),
	})
	cancel()
	requireInvalidArgument(t, err, "invalid list token")
}

// TestBatchResetTargets resets through the reset options' targets, as a
// Temporal server's batcher does: the last workflow task, a workflow task
// event ID, and a build ID whose reset point the run does not have (a
// failure, after the batcher's attempts).
func TestBatchResetTargets(t *testing.T) {
	t.Parallel()
	const wfType = "batch-reset-target"
	e := newEnv(t, func(reg worker.Registry) { registerBatchReleasable(reg, wfType) })
	ws := e.client.WorkflowService()
	run := startWorkflow(t, e, client.StartWorkflowOptions{ID: "batch-reset-0"}, wfType)
	// The workflow task that starts the wait has completed.
	waitForCondition(t, "first workflow task completed", 10*time.Second, func() (bool, error) {
		for _, ev := range collectHistory(t, e.client, run.GetID(), run.GetRunID()) {
			if ev.GetEventType() == enumspb.EVENT_TYPE_WORKFLOW_TASK_COMPLETED {
				return true, nil
			}
		}
		return false, nil
	})

	reset := func(job string, o *commonpb.ResetOptions) *workflowservice.DescribeBatchOperationResponse {
		t.Helper()
		req := validBatchStartRequest(job)
		req.VisibilityQuery = ""
		req.Executions = []*commonpb.WorkflowExecution{{WorkflowId: run.GetID()}} //nolint:staticcheck // v1.28.1 batch requests use this field
		req.Operation = &workflowservice.StartBatchOperationRequest_ResetOperation{
			ResetOperation: &batchpb.BatchOperationReset{Identity: "reset-user", Options: o},
		}
		startBatch(t, ws, req)
		return waitBatchState(t, ws, job, enumspb.BATCH_OPERATION_STATE_COMPLETED)
	}
	current := func() string {
		t.Helper()
		return describeRaw(t, e, run.GetID(), "").GetWorkflowExecutionInfo().GetExecution().GetRunId()
	}
	resetEvent := func(runID string) *historypb.HistoryEvent {
		t.Helper()
		for _, ev := range collectHistory(t, e.client, run.GetID(), runID) {
			if ev.GetEventType() == enumspb.EVENT_TYPE_WORKFLOW_TASK_FAILED &&
				ev.GetWorkflowTaskFailedEventAttributes().GetCause() == enumspb.WORKFLOW_TASK_FAILED_CAUSE_RESET_WORKFLOW {
				return ev
			}
		}
		t.Fatalf("run %s has no reset workflow task failure", runID)
		return nil
	}

	desc := reset("batch-reset-last", &commonpb.ResetOptions{Target: &commonpb.ResetOptions_LastWorkflowTask{LastWorkflowTask: &emptypb.Empty{}}})
	if desc.GetCompleteOperationCount() != 1 || desc.GetFailureOperationCount() != 0 || desc.GetOperationType() != enumspb.BATCH_OPERATION_TYPE_RESET { //nolint:staticcheck // v1.28.1 reports this enum value
		t.Fatalf("last workflow task: complete %d failure %d type %s", desc.GetCompleteOperationCount(), desc.GetFailureOperationCount(), desc.GetOperationType())
	}
	afterLast := current()
	if afterLast == run.GetRunID() {
		t.Fatal("the reset to the last workflow task made no new run")
	}
	if got := describeRaw(t, e, run.GetID(), run.GetRunID()).GetWorkflowExecutionInfo().GetStatus(); got != enumspb.WORKFLOW_EXECUTION_STATUS_TERMINATED {
		t.Fatalf("reset base status %s, want terminated", got)
	}
	// The last workflow task the base completed was event 4: the new run
	// keeps events 1-3 and fails the task it started.
	if ev := resetEvent(afterLast); ev.GetEventId() != 4 || ev.GetWorkflowTaskFailedEventAttributes().GetBaseRunId() != run.GetRunID() {
		t.Fatalf("reset event %d base %s, want 4 and %s", ev.GetEventId(), ev.GetWorkflowTaskFailedEventAttributes().GetBaseRunId(), run.GetRunID())
	}

	desc = reset("batch-reset-event", &commonpb.ResetOptions{Target: &commonpb.ResetOptions_WorkflowTaskId{WorkflowTaskId: 4}})
	if desc.GetCompleteOperationCount() != 1 || desc.GetFailureOperationCount() != 0 {
		t.Fatalf("workflow task ID: complete %d failure %d", desc.GetCompleteOperationCount(), desc.GetFailureOperationCount())
	}
	afterEvent := current()
	if afterEvent == afterLast {
		t.Fatal("the reset to a workflow task ID made no new run")
	}
	if ev := resetEvent(afterEvent); ev.GetWorkflowTaskFailedEventAttributes().GetBaseRunId() != afterLast {
		t.Fatalf("reset base %s, want %s", ev.GetWorkflowTaskFailedEventAttributes().GetBaseRunId(), afterLast)
	}

	desc = reset("batch-reset-build", &commonpb.ResetOptions{Target: &commonpb.ResetOptions_BuildId{BuildId: "no-such-build"}})
	if desc.GetCompleteOperationCount() != 0 || desc.GetFailureOperationCount() != 1 {
		t.Fatalf("build ID without a reset point: complete %d failure %d, want a failure", desc.GetCompleteOperationCount(), desc.GetFailureOperationCount())
	}
	if got := current(); got != afterEvent {
		t.Fatalf("a failed reset changed the current run to %s", got)
	}
}
