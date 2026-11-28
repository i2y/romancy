package temporalcompat_test

import (
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	commonpb "go.temporal.io/api/common/v1"
	enumspb "go.temporal.io/api/enums/v1"
	"go.temporal.io/api/serviceerror"
	taskqueuepb "go.temporal.io/api/taskqueue/v1"
	updatepb "go.temporal.io/api/update/v1"
	"go.temporal.io/api/workflowservice/v1"
	"go.temporal.io/sdk/client"
	"go.temporal.io/sdk/converter"
	"google.golang.org/protobuf/types/known/durationpb"

	"github.com/i2y/romancy/temporalcompat"
)

// updateWithStart sends "add" v with update-with-start through the SDK and
// returns the update's result and the run it went to. It does not fail the
// test, so that a goroutine can call it.
func updateWithStart(e *env, opts client.StartWorkflowOptions, updateID string, v int) (int, string, error) {
	if opts.TaskQueue == "" {
		opts.TaskQueue = testTaskQueue
	}
	ctx, cancel := rpcCtx(15 * time.Second)
	defer cancel()
	op := e.client.NewWithStartWorkflowOperation(opts, counterName, false)
	h, err := e.client.UpdateWithStartWorkflow(ctx, client.UpdateWithStartWorkflowOptions{
		StartWorkflowOperation: op,
		UpdateOptions: client.UpdateWorkflowOptions{
			UpdateID: updateID, UpdateName: "add", Args: []any{v}, WaitForStage: client.WorkflowUpdateStageCompleted,
		},
	})
	if err != nil {
		return 0, "", err
	}
	run, err := op.Get(ctx)
	if err != nil {
		return 0, "", fmt.Errorf("start operation: %w", err)
	}
	var out int
	err = h.Get(ctx, &out)
	return out, run.GetRunID(), err
}

// uwsRequest is an update-with-start of the counter workflow that waits for
// the update to complete.
func uwsRequest(t *testing.T, wfID, requestID, updateID string, v int, policy enumspb.WorkflowIdConflictPolicy) *workflowservice.ExecuteMultiOperationRequest {
	t.Helper()
	return &workflowservice.ExecuteMultiOperationRequest{
		Namespace: temporalcompat.Namespace,
		Operations: []*workflowservice.ExecuteMultiOperationRequest_Operation{
			{Operation: &workflowservice.ExecuteMultiOperationRequest_Operation_StartWorkflow{StartWorkflow: &workflowservice.StartWorkflowExecutionRequest{
				Namespace: temporalcompat.Namespace, WorkflowId: wfID, WorkflowType: &commonpb.WorkflowType{Name: counterName},
				TaskQueue: &taskqueuepb.TaskQueue{Name: testTaskQueue}, Input: mustPayloads(t, false), RequestId: requestID,
				WorkflowIdConflictPolicy: policy,
			}}},
			{Operation: &workflowservice.ExecuteMultiOperationRequest_Operation_UpdateWorkflow{UpdateWorkflow: &workflowservice.UpdateWorkflowExecutionRequest{
				Namespace: temporalcompat.Namespace, WorkflowExecution: &commonpb.WorkflowExecution{WorkflowId: wfID},
				WaitPolicy: &updatepb.WaitPolicy{LifecycleStage: enumspb.UPDATE_WORKFLOW_EXECUTION_LIFECYCLE_STAGE_COMPLETED},
				Request:    &updatepb.Request{Meta: &updatepb.Meta{UpdateId: updateID}, Input: &updatepb.Input{Name: "add", Args: mustPayloads(t, v)}},
			}}},
		},
	}
}

// uwsResult reads an update-with-start response: the start's and the
// update's parts, and the update's result.
func uwsResult(t *testing.T, resp *workflowservice.ExecuteMultiOperationResponse) (*workflowservice.StartWorkflowExecutionResponse, *workflowservice.UpdateWorkflowExecutionResponse, int) {
	t.Helper()
	if n := len(resp.GetResponses()); n != 2 {
		t.Fatalf("%d responses, want 2", n)
	}
	start, upd := resp.GetResponses()[0].GetStartWorkflow(), resp.GetResponses()[1].GetUpdateWorkflow()
	if start == nil || upd == nil {
		t.Fatalf("responses %v, want [start, update]", resp.GetResponses())
	}
	if upd.GetStage() != enumspb.UPDATE_WORKFLOW_EXECUTION_LIFECYCLE_STAGE_COMPLETED {
		t.Fatalf("update stage %v, want COMPLETED", upd.GetStage())
	}
	var out int
	if err := converter.GetDefaultDataConverter().FromPayloads(upd.GetOutcome().GetSuccess(), &out); err != nil {
		t.Fatalf("update outcome %v: %v", upd.GetOutcome(), err)
	}
	return start, upd, out
}

// opErrors returns the per-operation errors of a failed update-with-start.
func opErrors(t *testing.T, err error) []error {
	t.Helper()
	var me *serviceerror.MultiOperationExecution
	if !errors.As(err, &me) {
		t.Fatalf("error %v (%T), want MultiOperationExecution", err, err)
	}
	if me.Error() != "Update-with-Start could not be executed." {
		t.Fatalf("message %q", me.Error())
	}
	if n := len(me.OperationErrors()); n != 2 {
		t.Fatalf("%d operation errors, want 2", n)
	}
	return me.OperationErrors()
}

func isOpAborted(err error) bool {
	var aborted *serviceerror.MultiOperationAborted
	return errors.As(err, &aborted) && aborted.Message == "Operation was aborted."
}

func isInvalid(err error, msg string) bool {
	var bad *serviceerror.InvalidArgument
	return errors.As(err, &bad) && bad.Message == msg
}

// TestUpdateWithStart starts the workflow with the update, whose first
// workflow task delivers it, then sends a second update-with-start that goes
// to the running workflow (USE_EXISTING).
func TestUpdateWithStart(t *testing.T) {
	t.Parallel()
	e := newCounterEnv(t)
	const id = "uws-new"
	opts := client.StartWorkflowOptions{ID: id, WorkflowIDConflictPolicy: enumspb.WORKFLOW_ID_CONFLICT_POLICY_USE_EXISTING}
	got, runID, err := updateWithStart(e, opts, "first", 5)
	if err != nil || got != 5 {
		t.Fatalf("first update-with-start = %d, %v; want 5", got, err)
	}
	events := collectHistory(t, e.client, id, runID)
	want := []enumspb.EventType{
		enumspb.EVENT_TYPE_WORKFLOW_EXECUTION_STARTED,
		enumspb.EVENT_TYPE_WORKFLOW_TASK_SCHEDULED,
		enumspb.EVENT_TYPE_WORKFLOW_TASK_STARTED,
		enumspb.EVENT_TYPE_WORKFLOW_TASK_COMPLETED,
		enumspb.EVENT_TYPE_WORKFLOW_EXECUTION_UPDATE_ACCEPTED,
		enumspb.EVENT_TYPE_WORKFLOW_EXECUTION_UPDATE_COMPLETED,
	}
	if len(events) < len(want) {
		t.Fatalf("%d events, want at least %d", len(events), len(want))
	}
	for i, typ := range want {
		if events[i].GetEventType() != typ {
			t.Fatalf("event %d is %v, want %v (the first task delivers the update)", i+1, events[i].GetEventType(), typ)
		}
	}
	if pid := events[4].GetWorkflowExecutionUpdateAcceptedEventAttributes().GetProtocolInstanceId(); pid != "first" {
		t.Fatalf("accepted update %q, want first", pid)
	}
	got, again, err := updateWithStart(e, opts, "second", 3)
	if err != nil || got != 8 || again != runID {
		t.Fatalf("second update-with-start = %d on %s, %v; want 8 on %s", got, again, err, runID)
	}
	signalWorkflow(t, e, id, "finish", nil)
	var result int
	if err := getWorkflowResult(t, e.client.GetWorkflow(t.Context(), id, runID), &result); err != nil || result != 8 {
		t.Fatalf("result = %d, %v; want 8", result, err)
	}
}

// TestUpdateWithStartConflict: FAIL refuses a running workflow, and
// TERMINATE_EXISTING replaces it with a new run that gets the update.
func TestUpdateWithStartConflict(t *testing.T) {
	t.Parallel()
	e := newCounterEnv(t)
	const id = "uws-conflict"
	old := startWorkflow(t, e, client.StartWorkflowOptions{ID: id}, counterName, false)
	waitForTask(t, e, id)
	_, _, err := updateWithStart(e, client.StartWorkflowOptions{ID: id, WorkflowIDConflictPolicy: enumspb.WORKFLOW_ID_CONFLICT_POLICY_FAIL}, "u", 1)
	var already *serviceerror.WorkflowExecutionAlreadyStarted
	if !errors.As(err, &already) {
		t.Fatalf("FAIL on a running workflow: %v (%T), want WorkflowExecutionAlreadyStarted", err, err)
	}
	if n := queryInt(t, e, id, "runs"); n != 0 {
		t.Fatalf("the refused update ran %d times", n)
	}
	got, runID, err := updateWithStart(e, client.StartWorkflowOptions{ID: id, WorkflowIDConflictPolicy: enumspb.WORKFLOW_ID_CONFLICT_POLICY_TERMINATE_EXISTING}, "u", 2)
	if err != nil || got != 2 || runID == old.GetRunID() {
		t.Fatalf("TERMINATE_EXISTING = %d on %s, %v; want 2 on a new run", got, runID, err)
	}
	if st := describeWorkflow(t, e.client, id, old.GetRunID()).Status; st != enumspb.WORKFLOW_EXECUTION_STATUS_TERMINATED {
		t.Fatalf("the old run is %v, want TERMINATED", st)
	}
	signalWorkflow(t, e, id, "finish", nil)
}

// TestUpdateWithStartResponses checks the responses: a new run, the same
// request again, and the request after the workflow closed, which gets the
// recorded outcome without starting a run.
func TestUpdateWithStartResponses(t *testing.T) {
	t.Parallel()
	e := newCounterEnv(t)
	const id = "uws-responses"
	svc := e.client.WorkflowService()
	ctx, cancel := rpcCtx(20 * time.Second)
	defer cancel()
	req := uwsRequest(t, id, "req-1", "upd-1", 5, enumspb.WORKFLOW_ID_CONFLICT_POLICY_FAIL)
	resp, err := svc.ExecuteMultiOperation(ctx, req)
	if err != nil {
		t.Fatal(err)
	}
	start, upd, got := uwsResult(t, resp)
	runID := start.GetRunId()
	if !start.GetStarted() || start.GetStatus() != enumspb.WORKFLOW_EXECUTION_STATUS_RUNNING || got != 5 {
		t.Fatalf("new run: started %v, status %v, result %d", start.GetStarted(), start.GetStatus(), got)
	}
	link := start.GetLink().GetWorkflowEvent()
	if link.GetNamespace() != temporalcompat.Namespace || link.GetWorkflowId() != id || link.GetRunId() != runID ||
		link.GetEventRef().GetEventId() != 1 || link.GetEventRef().GetEventType() != enumspb.EVENT_TYPE_WORKFLOW_EXECUTION_STARTED {
		t.Fatalf("link %v", start.GetLink())
	}
	if ref := upd.GetUpdateRef(); ref.GetUpdateId() != "upd-1" || ref.GetWorkflowExecution().GetRunId() != runID {
		t.Fatalf("update ref %v", ref)
	}

	// The same request again (FAIL does not refuse it): the run it started,
	// and the update's outcome, without running the handler again.
	resp, err = svc.ExecuteMultiOperation(ctx, req)
	if err != nil {
		t.Fatal(err)
	}
	start, _, got = uwsResult(t, resp)
	if start.GetStarted() || start.GetRunId() != runID || got != 5 {
		t.Fatalf("repeated: started %v, run %s, result %d", start.GetStarted(), start.GetRunId(), got)
	}
	if n := queryInt(t, e, id, "runs"); n != 1 {
		t.Fatalf("the handler ran %d times, want 1", n)
	}

	signalWorkflow(t, e, id, "finish", nil)
	if err := getWorkflowResult(t, e.client.GetWorkflow(ctx, id, runID), nil); err != nil {
		t.Fatal(err)
	}
	// A new request with the completed update's ID: its outcome, and no
	// new run.
	resp, err = svc.ExecuteMultiOperation(ctx, uwsRequest(t, id, "req-2", "upd-1", 9, enumspb.WORKFLOW_ID_CONFLICT_POLICY_USE_EXISTING))
	if err != nil {
		t.Fatal(err)
	}
	start, _, got = uwsResult(t, resp)
	if start.GetStarted() || start.GetRunId() != runID || start.GetStatus() != enumspb.WORKFLOW_EXECUTION_STATUS_COMPLETED || got != 5 {
		t.Fatalf("after close: started %v, run %s, status %v, result %d", start.GetStarted(), start.GetRunId(), start.GetStatus(), got)
	}
	if cur := describeWorkflow(t, e.client, id, "").WorkflowExecution.RunID; cur != runID {
		t.Fatalf("current run %s, want the closed %s", cur, runID)
	}
	// A new update ID starts a new run (the reuse policy allows it).
	resp, err = svc.ExecuteMultiOperation(ctx, uwsRequest(t, id, "req-3", "upd-2", 4, enumspb.WORKFLOW_ID_CONFLICT_POLICY_USE_EXISTING))
	if err != nil {
		t.Fatal(err)
	}
	start, _, got = uwsResult(t, resp)
	if !start.GetStarted() || start.GetRunId() == runID || got != 4 {
		t.Fatalf("new update after close: started %v, run %s, result %d", start.GetStarted(), start.GetRunId(), got)
	}
	signalWorkflow(t, e, id, "finish", nil)
}

// TestUpdateWithStartRejected: the worker rejects the update in the first
// task; the workflow runs on.
func TestUpdateWithStartRejected(t *testing.T) {
	t.Parallel()
	e := newCounterEnv(t)
	const id = "uws-rejected"
	_, runID, err := updateWithStart(e, client.StartWorkflowOptions{ID: id, WorkflowIDConflictPolicy: enumspb.WORKFLOW_ID_CONFLICT_POLICY_FAIL}, "neg", -1)
	if err == nil || !strings.Contains(err.Error(), "invalid addend: -1") {
		t.Fatalf("rejected update: %v", err)
	}
	if st := describeWorkflow(t, e.client, id, runID).Status; st != enumspb.WORKFLOW_EXECUTION_STATUS_RUNNING {
		t.Fatalf("workflow %v, want RUNNING", st)
	}
	if n := len(eventsOf(collectHistory(t, e.client, id, runID), enumspb.EVENT_TYPE_WORKFLOW_EXECUTION_UPDATE_ACCEPTED)); n != 0 {
		t.Fatalf("%d accepted updates", n)
	}
	signalWorkflow(t, e, id, "finish", nil)
}

// TestUpdateWithStartRetriesOnClose: the update goes to a running workflow
// (USE_EXISTING) on a task queue no worker polls, which is terminated before it takes
// the update; the request then starts a new run with the update, as a
// Temporal server retries it.
func TestUpdateWithStartRetriesOnClose(t *testing.T) {
	t.Parallel()
	e := newCounterEnv(t)
	const id = "uws-retry"
	old := startWorkflow(t, e, client.StartWorkflowOptions{ID: id, TaskQueue: idleTaskQueue}, counterName, false)
	type result struct {
		got   int
		runID string
		err   error
	}
	done := make(chan result, 1)
	go func() {
		got, runID, err := updateWithStart(e, client.StartWorkflowOptions{ID: id, WorkflowIDConflictPolicy: enumspb.WORKFLOW_ID_CONFLICT_POLICY_USE_EXISTING}, "u", 4)
		done <- result{got, runID, err}
	}()
	ctx, cancel := rpcCtx(15 * time.Second)
	defer cancel()
	waitForCondition(t, "the update admitted to the old run", 10*time.Second, func() (bool, error) {
		_, err := e.client.WorkflowService().PollWorkflowExecutionUpdate(ctx, &workflowservice.PollWorkflowExecutionUpdateRequest{
			Namespace: temporalcompat.Namespace,
			UpdateRef: &updatepb.UpdateRef{WorkflowExecution: &commonpb.WorkflowExecution{WorkflowId: id, RunId: old.GetRunID()}, UpdateId: "u"},
		})
		return err == nil, nil
	})
	if err := e.client.TerminateWorkflow(ctx, id, old.GetRunID(), "before the update"); err != nil {
		t.Fatal(err)
	}
	r := receiveWithTimeout(t, done, "update-with-start")
	if r.err != nil || r.got != 4 || r.runID == old.GetRunID() {
		t.Fatalf("update-with-start = %d on %s, %v; want 4 on a new run", r.got, r.runID, r.err)
	}
	signalWorkflow(t, e, id, "finish", nil)
}

// TestUpdateWithStartErrors checks the requests a Temporal server refuses,
// and the policies' refusals.
func TestUpdateWithStartErrors(t *testing.T) {
	t.Parallel()
	e := newCounterEnv(t)
	svc := e.client.WorkflowService()
	ctx, cancel := rpcCtx(20 * time.Second)
	defer cancel()
	const id = "uws-errors"

	req := uwsRequest(t, id, "r", "u", 1, enumspb.WORKFLOW_ID_CONFLICT_POLICY_FAIL)
	req.Operations[0], req.Operations[1] = req.Operations[1], req.Operations[0]
	if _, err := svc.ExecuteMultiOperation(ctx, req); !isInvalid(err, "Operations have to be exactly [Start, Update].") {
		t.Fatalf("[Update, Start]: %v", err)
	}
	req = uwsRequest(t, id, "r", "u", 1, enumspb.WORKFLOW_ID_CONFLICT_POLICY_FAIL)
	req.Operations = req.Operations[:1]
	if _, err := svc.ExecuteMultiOperation(ctx, req); !isInvalid(err, "Operations have to be exactly [Start, Update].") {
		t.Fatalf("[Start]: %v", err)
	}

	for _, c := range []struct {
		name     string
		edit     func(*workflowservice.StartWorkflowExecutionRequest, *workflowservice.UpdateWorkflowExecutionRequest)
		startMsg string // "" when the start is the aborted operation
		updMsg   string
	}{
		{"cron", func(s *workflowservice.StartWorkflowExecutionRequest, _ *workflowservice.UpdateWorkflowExecutionRequest) {
			s.CronSchedule = "@every 1m"
		}, "CronSchedule is not allowed.", ""},
		{"start delay", func(s *workflowservice.StartWorkflowExecutionRequest, _ *workflowservice.UpdateWorkflowExecutionRequest) {
			s.WorkflowStartDelay = durationpb.New(time.Minute)
		}, "WorkflowStartDelay is not supported.", ""},
		{"eager", func(s *workflowservice.StartWorkflowExecutionRequest, _ *workflowservice.UpdateWorkflowExecutionRequest) {
			s.RequestEagerExecution = true
		}, "RequestEagerExecution is not supported.", ""},
		{"no workflow type", func(s *workflowservice.StartWorkflowExecutionRequest, _ *workflowservice.UpdateWorkflowExecutionRequest) {
			s.WorkflowType = nil
		}, "WorkflowType is not set on request.", ""},
		{"run ID", func(_ *workflowservice.StartWorkflowExecutionRequest, u *workflowservice.UpdateWorkflowExecutionRequest) {
			u.WorkflowExecution.RunId = "0b9b2f50-4f2e-4a37-9d3e-8a3c8b2f9d11"
		}, "", "RunId is not allowed."},
		{"first execution run ID", func(_ *workflowservice.StartWorkflowExecutionRequest, u *workflowservice.UpdateWorkflowExecutionRequest) {
			u.FirstExecutionRunId = "0b9b2f50-4f2e-4a37-9d3e-8a3c8b2f9d11"
		}, "", "FirstExecutionRunId is not allowed."},
		{"no update name", func(_ *workflowservice.StartWorkflowExecutionRequest, u *workflowservice.UpdateWorkflowExecutionRequest) {
			u.Request.Input.Name = ""
		}, "", "Update name is not set on request."},
		{"other workflow ID", func(_ *workflowservice.StartWorkflowExecutionRequest, u *workflowservice.UpdateWorkflowExecutionRequest) {
			u.WorkflowExecution.WorkflowId = "other"
		}, "", "WorkflowId is not consistent with previous operation(s)."},
	} {
		req := uwsRequest(t, id, "r", "u", 1, enumspb.WORKFLOW_ID_CONFLICT_POLICY_FAIL)
		c.edit(req.Operations[0].GetStartWorkflow(), req.Operations[1].GetUpdateWorkflow())
		_, err := svc.ExecuteMultiOperation(ctx, req)
		errs := opErrors(t, err)
		if c.startMsg != "" && (!isInvalid(errs[0], c.startMsg) || !isOpAborted(errs[1])) {
			t.Fatalf("%s: %v", c.name, errs)
		}
		if c.updMsg != "" && (!isOpAborted(errs[0]) || !isInvalid(errs[1], c.updMsg)) {
			t.Fatalf("%s: %v", c.name, errs)
		}
	}
	req = uwsRequest(t, id, "r", "u", 1, enumspb.WORKFLOW_ID_CONFLICT_POLICY_FAIL)
	req.Operations[1].GetUpdateWorkflow().WaitPolicy.LifecycleStage = enumspb.UPDATE_WORKFLOW_EXECUTION_LIFECYCLE_STAGE_ADMITTED
	_, err := svc.ExecuteMultiOperation(ctx, req)
	var denied *serviceerror.PermissionDenied
	if errs := opErrors(t, err); !isOpAborted(errs[0]) || !errors.As(errs[1], &denied) {
		t.Fatalf("wait for ADMITTED: %v", errs)
	}
	if _, err := svc.DescribeWorkflowExecution(ctx, &workflowservice.DescribeWorkflowExecutionRequest{
		Namespace: temporalcompat.Namespace, Execution: &commonpb.WorkflowExecution{WorkflowId: id},
	}); err == nil {
		t.Fatal("a refused request started the workflow")
	}

	// The policies: FAIL on a running workflow, REJECT_DUPLICATE after it
	// closed.
	run := startWorkflow(t, e, client.StartWorkflowOptions{ID: id}, counterName, false)
	_, err = svc.ExecuteMultiOperation(ctx, uwsRequest(t, id, "other-request", "u", 1, enumspb.WORKFLOW_ID_CONFLICT_POLICY_FAIL))
	var already *serviceerror.WorkflowExecutionAlreadyStarted
	if errs := opErrors(t, err); !errors.As(errs[0], &already) || !isOpAborted(errs[1]) {
		t.Fatalf("FAIL on a running workflow: %v", errs)
	}
	signalWorkflow(t, e, id, "finish", nil)
	if err := getWorkflowResult(t, run, nil); err != nil {
		t.Fatal(err)
	}
	req = uwsRequest(t, id, "late-request", "u", 1, enumspb.WORKFLOW_ID_CONFLICT_POLICY_FAIL)
	req.Operations[0].GetStartWorkflow().WorkflowIdReusePolicy = enumspb.WORKFLOW_ID_REUSE_POLICY_REJECT_DUPLICATE
	_, err = svc.ExecuteMultiOperation(ctx, req)
	if errs := opErrors(t, err); !errors.As(errs[0], &already) || !isOpAborted(errs[1]) {
		t.Fatalf("REJECT_DUPLICATE after close: %v", errs)
	}
}
