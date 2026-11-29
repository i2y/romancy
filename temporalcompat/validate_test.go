package temporalcompat_test

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	commonpb "go.temporal.io/api/common/v1"
	enumspb "go.temporal.io/api/enums/v1"
	querypb "go.temporal.io/api/query/v1"
	"go.temporal.io/api/serviceerror"
	taskqueuepb "go.temporal.io/api/taskqueue/v1"
	updatepb "go.temporal.io/api/update/v1"
	workflowpb "go.temporal.io/api/workflow/v1"
	"go.temporal.io/api/workflowservice/v1"
	"go.temporal.io/sdk/client"
	"go.temporal.io/sdk/temporal"
	"go.temporal.io/sdk/worker"
	"go.temporal.io/sdk/workflow"
	"google.golang.org/protobuf/types/known/durationpb"

	"github.com/i2y/romancy/temporalcompat"
)

// firstRunChainWorkflow continues as new once. Its second run waits until
// it is canceled.
func firstRunChainWorkflow(ctx workflow.Context, n int) error {
	if n == 0 {
		return workflow.NewContinueAsNewError(ctx, "first-run-chain", 1)
	}
	return workflow.Await(ctx, func() bool { return false })
}

// cancelIgnoringWorkflow waits for a signal whatever cancel requests come.
func cancelIgnoringWorkflow(ctx workflow.Context) error {
	disconnected, _ := workflow.NewDisconnectedContext(ctx)
	workflow.GetSignalChannel(disconnected, "go").Receive(disconnected, nil)
	return nil
}

func registerValidationWorkflows(reg worker.Registry) {
	registerWorkflow(reg, "first-run-chain", firstRunChainWorkflow)
	registerWorkflow(reg, "cancel-ignoring", cancelIgnoringWorkflow)
}

// startRequest is a valid start on the task queue no worker polls.
func startRequest(wfID string) *workflowservice.StartWorkflowExecutionRequest {
	return &workflowservice.StartWorkflowExecutionRequest{
		Namespace: temporalcompat.Namespace, WorkflowId: wfID,
		WorkflowType: &commonpb.WorkflowType{Name: "never-runs"},
		TaskQueue:    &taskqueuepb.TaskQueue{Name: idleTaskQueue},
		RequestId:    uuid.NewString(),
	}
}

func TestStartValidation(t *testing.T) {
	t.Parallel()
	e := newEnv(t, registerValidationWorkflows)
	ws := e.client.WorkflowService()
	negative := func() *durationpb.Duration { return durationpb.New(-time.Second) }
	cases := []struct {
		name string
		edit func(*workflowservice.StartWorkflowExecutionRequest)
		want string
	}{
		{"no workflow ID", func(r *workflowservice.StartWorkflowExecutionRequest) { r.WorkflowId = "" }, "WorkflowId is not set on request."},
		{"long workflow ID", func(r *workflowservice.StartWorkflowExecutionRequest) { r.WorkflowId = strings.Repeat("w", 1001) },
			"WorkflowId length exceeds limit."},
		{"backoff below 1", func(r *workflowservice.StartWorkflowExecutionRequest) {
			r.RetryPolicy = &commonpb.RetryPolicy{BackoffCoefficient: 0.5}
		}, "BackoffCoefficient cannot be less than 1 on retry policy."},
		{"negative attempts", func(r *workflowservice.StartWorkflowExecutionRequest) {
			r.RetryPolicy = &commonpb.RetryPolicy{MaximumAttempts: -1}
		}, "MaximumAttempts cannot be negative on retry policy."},
		{"maximum below initial", func(r *workflowservice.StartWorkflowExecutionRequest) {
			r.RetryPolicy = &commonpb.RetryPolicy{InitialInterval: durationpb.New(time.Minute), MaximumInterval: durationpb.New(time.Second)}
		}, "MaximumInterval cannot be less than InitialInterval on retry policy."},
		{"negative initial interval", func(r *workflowservice.StartWorkflowExecutionRequest) {
			r.RetryPolicy = &commonpb.RetryPolicy{InitialInterval: negative()}
		}, "invalid InitialInterval set on retry policy: negative duration"},
		{"unknown timeout type", func(r *workflowservice.StartWorkflowExecutionRequest) {
			r.RetryPolicy = &commonpb.RetryPolicy{NonRetryableErrorTypes: []string{"TemporalTimeout:Bogus"}}
		}, "Invalid timeout type value: Bogus."},
		{"cron with a delay", func(r *workflowservice.StartWorkflowExecutionRequest) {
			r.CronSchedule, r.WorkflowStartDelay = "* * * * *", durationpb.New(0)
		}, "CronSchedule and WorkflowStartDelay may not be used together."},
		{"negative delay", func(r *workflowservice.StartWorkflowExecutionRequest) { r.WorkflowStartDelay = negative() },
			"An invalid WorkflowStartDelaySeconds is set on request. cause: negative duration"},
		{"bad cron", func(r *workflowservice.StartWorkflowExecutionRequest) { r.CronSchedule = "every day" }, "invalid CronSchedule."},
		{"bad cron before no type", func(r *workflowservice.StartWorkflowExecutionRequest) {
			r.CronSchedule, r.WorkflowType = "every day", nil
		}, "invalid CronSchedule."},
		{"no type", func(r *workflowservice.StartWorkflowExecutionRequest) { r.WorkflowType = nil }, "WorkflowType is not set on request."},
		{"no task queue", func(r *workflowservice.StartWorkflowExecutionRequest) { r.TaskQueue = nil }, "taskQueue is not set"},
		{"no task queue name", func(r *workflowservice.StartWorkflowExecutionRequest) { r.TaskQueue = &taskqueuepb.TaskQueue{} },
			"missing task queue name"},
		{"reserved task queue", func(r *workflowservice.StartWorkflowExecutionRequest) { r.TaskQueue.Name = "/_sys/tq" },
			"task queue name cannot start with reserved prefix /_sys/"},
		{"negative execution timeout", func(r *workflowservice.StartWorkflowExecutionRequest) { r.WorkflowExecutionTimeout = negative() },
			"An invalid WorkflowExecutionTimeoutSeconds is set on request. cause: negative duration"},
		{"negative run timeout", func(r *workflowservice.StartWorkflowExecutionRequest) { r.WorkflowRunTimeout = negative() },
			"An invalid WorkflowRunTimeoutSeconds is set on request. cause: negative duration"},
		{"negative task timeout", func(r *workflowservice.StartWorkflowExecutionRequest) { r.WorkflowTaskTimeout = negative() },
			"An invalid WorkflowTaskTimeoutSeconds is set on request. cause: negative duration"},
		{"long request ID", func(r *workflowservice.StartWorkflowExecutionRequest) { r.RequestId = strings.Repeat("r", 1001) },
			"RequestId length exceeds limit."},
		{"terminate-if-running with a conflict policy", func(r *workflowservice.StartWorkflowExecutionRequest) {
			r.WorkflowIdReusePolicy = enumspb.WORKFLOW_ID_REUSE_POLICY_TERMINATE_IF_RUNNING //nolint:staticcheck // deprecated, still sent by older clients
			r.WorkflowIdConflictPolicy = enumspb.WORKFLOW_ID_CONFLICT_POLICY_USE_EXISTING
		}, "Invalid WorkflowIDReusePolicy: WORKFLOW_ID_REUSE_POLICY_TERMINATE_IF_RUNNING cannot be used together with a WorkflowIDConflictPolicy"},
		{"callbacks without the request ID", func(r *workflowservice.StartWorkflowExecutionRequest) {
			r.OnConflictOptions = &workflowpb.OnConflictOptions{AttachCompletionCallbacks: true}
		}, "attaching request ID is required for attaching completion callbacks"},
		{"checked before the namespace", func(r *workflowservice.StartWorkflowExecutionRequest) { r.Namespace, r.WorkflowId = "other", "" },
			"WorkflowId is not set on request."},
	}
	for _, c := range cases {
		req := startRequest("start-validation")
		c.edit(req)
		ctx, cancel := rpcCtx(5 * time.Second)
		_, err := ws.StartWorkflowExecution(ctx, req)
		cancel()
		requireInvalidArgumentMessage(t, c.name, err, c.want)
	}

	ctx, cancel := rpcCtx(5 * time.Second)
	defer cancel()
	// With one attempt, nothing else of the retry policy is checked.
	req := startRequest("start-one-attempt")
	req.RetryPolicy = &commonpb.RetryPolicy{MaximumAttempts: 1, BackoffCoefficient: 0.5}
	if _, err := ws.StartWorkflowExecution(ctx, req); err != nil {
		t.Fatalf("start with one attempt: %v", err)
	}

	// Starts without a request ID are two requests: the second finds the
	// first's run.
	for i := range 2 {
		req := startRequest("start-no-request-id")
		req.RequestId = ""
		_, err := ws.StartWorkflowExecution(ctx, req)
		var started *serviceerror.WorkflowExecutionAlreadyStarted
		switch {
		case i == 0 && err != nil:
			t.Fatalf("first start without a request ID: %v", err)
		case i == 1 && !errors.As(asServiceError(err), &started):
			t.Fatalf("second start without a request ID: %v, want WorkflowExecutionAlreadyStarted", err)
		}
	}
}

// TestCronTimeZone starts a cron workflow whose schedule names its zone,
// as robfig/cron v3 (the server's) reads it.
func TestCronTimeZone(t *testing.T) {
	t.Parallel()
	e := newEnv(t, registerValidationWorkflows)
	ws := e.client.WorkflowService()
	ctx, cancel := rpcCtx(5 * time.Second)
	defer cancel()
	req := startRequest("cron-time-zone")
	req.CronSchedule = "CRON_TZ=Asia/Tokyo 0 9 * * *"
	resp, err := ws.StartWorkflowExecution(ctx, req)
	if err != nil {
		t.Fatalf("start: %v", err)
	}
	d, err := ws.DescribeWorkflowExecution(ctx, &workflowservice.DescribeWorkflowExecutionRequest{
		Namespace: temporalcompat.Namespace, Execution: &commonpb.WorkflowExecution{WorkflowId: "cron-time-zone", RunId: resp.GetRunId()},
	})
	if err != nil {
		t.Fatalf("describe: %v", err)
	}
	tokyo, err := time.LoadLocation("Asia/Tokyo")
	if err != nil {
		t.Fatal(err)
	}
	start := d.GetWorkflowExecutionInfo().GetStartTime().AsTime().In(tokyo)
	want := time.Date(start.Year(), start.Month(), start.Day(), 9, 0, 0, 0, tokyo)
	if !want.After(start) {
		want = want.AddDate(0, 0, 1)
	}
	// The backoff is whole seconds, rounded up.
	if got := d.GetWorkflowExecutionInfo().GetExecutionTime().AsTime(); got.Before(want) || got.Sub(want) >= time.Second {
		t.Fatalf("execution time %s, want the next 09:00 in Tokyo (%s)", got.In(tokyo), want)
	}
}

func TestSignalWithStartValidation(t *testing.T) {
	t.Parallel()
	e := newEnv(t, registerValidationWorkflows)
	ws := e.client.WorkflowService()
	request := func() *workflowservice.SignalWithStartWorkflowExecutionRequest {
		return &workflowservice.SignalWithStartWorkflowExecutionRequest{
			Namespace: temporalcompat.Namespace, WorkflowId: "sws-validation", SignalName: "go",
			WorkflowType: &commonpb.WorkflowType{Name: "never-runs"}, TaskQueue: &taskqueuepb.TaskQueue{Name: idleTaskQueue},
		}
	}
	cases := []struct {
		name string
		edit func(*workflowservice.SignalWithStartWorkflowExecutionRequest)
		want string
	}{
		{"no signal name", func(r *workflowservice.SignalWithStartWorkflowExecutionRequest) { r.SignalName = "" },
			"SignalName is not set on request."},
		{"no signal name before no type", func(r *workflowservice.SignalWithStartWorkflowExecutionRequest) {
			r.SignalName, r.WorkflowType = "", nil
		}, "SignalName is not set on request."},
		{"conflict policy FAIL", func(r *workflowservice.SignalWithStartWorkflowExecutionRequest) {
			r.WorkflowIdConflictPolicy = enumspb.WORKFLOW_ID_CONFLICT_POLICY_FAIL
		}, "Invalid WorkflowIDConflictPolicy: WORKFLOW_ID_CONFLICT_POLICY_FAIL is not supported for this operation."},
		{"bad cron", func(r *workflowservice.SignalWithStartWorkflowExecutionRequest) { r.CronSchedule = "bogus" }, "invalid CronSchedule."},
		{"negative run timeout", func(r *workflowservice.SignalWithStartWorkflowExecutionRequest) {
			r.WorkflowRunTimeout = durationpb.New(-time.Second)
		}, "An invalid WorkflowRunTimeoutSeconds is set on request. cause: negative duration"},
	}
	for _, c := range cases {
		req := request()
		c.edit(req)
		ctx, cancel := rpcCtx(5 * time.Second)
		_, err := ws.SignalWithStartWorkflowExecution(ctx, req)
		cancel()
		requireInvalidArgumentMessage(t, c.name, err, c.want)
	}
}

// TestExecutionValidation sends each request that names an execution with
// a missing or malformed one.
func TestExecutionValidation(t *testing.T) {
	t.Parallel()
	e := newEnv(t, registerValidationWorkflows)
	ws := e.client.WorkflowService()
	ns := temporalcompat.Namespace
	update := &updatepb.Request{Meta: &updatepb.Meta{UpdateId: "u"}, Input: &updatepb.Input{Name: "u"}}
	calls := map[string]func(context.Context, *commonpb.WorkflowExecution) error{
		"signal": func(ctx context.Context, x *commonpb.WorkflowExecution) error {
			_, err := ws.SignalWorkflowExecution(ctx, &workflowservice.SignalWorkflowExecutionRequest{Namespace: ns, WorkflowExecution: x, SignalName: "s"})
			return err
		},
		"cancel": func(ctx context.Context, x *commonpb.WorkflowExecution) error {
			_, err := ws.RequestCancelWorkflowExecution(ctx, &workflowservice.RequestCancelWorkflowExecutionRequest{Namespace: ns, WorkflowExecution: x})
			return err
		},
		"terminate": func(ctx context.Context, x *commonpb.WorkflowExecution) error {
			_, err := ws.TerminateWorkflowExecution(ctx, &workflowservice.TerminateWorkflowExecutionRequest{Namespace: ns, WorkflowExecution: x})
			return err
		},
		"history": func(ctx context.Context, x *commonpb.WorkflowExecution) error {
			_, err := ws.GetWorkflowExecutionHistory(ctx, &workflowservice.GetWorkflowExecutionHistoryRequest{Namespace: ns, Execution: x})
			return err
		},
		"reverse history": func(ctx context.Context, x *commonpb.WorkflowExecution) error {
			_, err := ws.GetWorkflowExecutionHistoryReverse(ctx, &workflowservice.GetWorkflowExecutionHistoryReverseRequest{Namespace: ns, Execution: x})
			return err
		},
		"describe": func(ctx context.Context, x *commonpb.WorkflowExecution) error {
			_, err := ws.DescribeWorkflowExecution(ctx, &workflowservice.DescribeWorkflowExecutionRequest{Namespace: ns, Execution: x})
			return err
		},
		"delete": func(ctx context.Context, x *commonpb.WorkflowExecution) error {
			_, err := ws.DeleteWorkflowExecution(ctx, &workflowservice.DeleteWorkflowExecutionRequest{Namespace: ns, WorkflowExecution: x})
			return err
		},
		"reset sticky": func(ctx context.Context, x *commonpb.WorkflowExecution) error {
			_, err := ws.ResetStickyTaskQueue(ctx, &workflowservice.ResetStickyTaskQueueRequest{Namespace: ns, Execution: x})
			return err
		},
		"query": func(ctx context.Context, x *commonpb.WorkflowExecution) error {
			_, err := ws.QueryWorkflow(ctx, &workflowservice.QueryWorkflowRequest{Namespace: ns, Execution: x, Query: &querypb.WorkflowQuery{QueryType: "q"}})
			return err
		},
		"update": func(ctx context.Context, x *commonpb.WorkflowExecution) error {
			_, err := ws.UpdateWorkflowExecution(ctx, &workflowservice.UpdateWorkflowExecutionRequest{Namespace: ns, WorkflowExecution: x, Request: update})
			return err
		},
	}
	bad := []struct {
		exec *commonpb.WorkflowExecution
		want string
	}{
		{nil, "Execution is not set on request."},
		{&commonpb.WorkflowExecution{RunId: uuid.NewString()}, "WorkflowId is not set on request."},
		{&commonpb.WorkflowExecution{WorkflowId: "w", RunId: "not-a-uuid"}, "Invalid RunId."},
	}
	ctx, cancel := rpcCtx(10 * time.Second)
	defer cancel()
	for name, call := range calls {
		for _, b := range bad {
			requireInvalidArgumentMessage(t, name+" ("+b.want+")", call(ctx, b.exec), b.want)
		}
	}

	exec := &commonpb.WorkflowExecution{WorkflowId: "w"}
	_, err := ws.SignalWorkflowExecution(ctx, &workflowservice.SignalWorkflowExecutionRequest{Namespace: ns, WorkflowExecution: exec})
	requireInvalidArgumentMessage(t, "signal without a name", err, "SignalName is not set on request.")
	_, err = ws.QueryWorkflow(ctx, &workflowservice.QueryWorkflowRequest{Namespace: ns, Execution: exec})
	requireInvalidArgumentMessage(t, "query without a query", err, "WorkflowQuery is not set on request.")
	_, err = ws.QueryWorkflow(ctx, &workflowservice.QueryWorkflowRequest{Namespace: ns, Execution: exec, Query: &querypb.WorkflowQuery{}})
	requireInvalidArgumentMessage(t, "query without a type", err, "QueryType is not set on request.")
	// Describe looks at the namespace first, as on a Temporal server.
	_, err = ws.DescribeWorkflowExecution(ctx, &workflowservice.DescribeWorkflowExecutionRequest{
		Namespace: "other", Execution: &commonpb.WorkflowExecution{WorkflowId: "w", RunId: "not-a-uuid"},
	})
	var nsNotFound *serviceerror.NamespaceNotFound
	if !errors.As(asServiceError(err), &nsNotFound) {
		t.Fatalf("describe in another namespace with a malformed run ID: %v, want NamespaceNotFound", err)
	}
}

// TestCancelAndTerminateByFirstRunID names the current run of a chain by
// the chain's first run.
func TestCancelAndTerminateByFirstRunID(t *testing.T) {
	t.Parallel()
	e := newEnv(t, registerValidationWorkflows)
	ws := e.client.WorkflowService()
	ns := temporalcompat.Namespace
	ctx, cancel := rpcCtx(30 * time.Second)
	defer cancel()
	secondRun := func(wfID string) (first, second string) {
		first = startWorkflow(t, e, client.StartWorkflowOptions{ID: wfID}, "first-run-chain", 0).GetRunID()
		waitForCondition(t, wfID+" continued as new", 5*time.Second, func() (bool, error) {
			d, err := e.client.DescribeWorkflow(ctx, wfID, "")
			if err != nil {
				return false, err
			}
			second = d.WorkflowExecution.RunID
			return second != first && d.Status == enumspb.WORKFLOW_EXECUTION_STATUS_RUNNING, nil
		})
		return first, second
	}
	cancelRun := func(exec *commonpb.WorkflowExecution, firstRunID string) error {
		_, err := ws.RequestCancelWorkflowExecution(ctx, &workflowservice.RequestCancelWorkflowExecutionRequest{
			Namespace: ns, WorkflowExecution: exec, FirstExecutionRunId: firstRunID, Identity: "test",
		})
		return err
	}
	terminateRun := func(exec *commonpb.WorkflowExecution, firstRunID string) error {
		_, err := ws.TerminateWorkflowExecution(ctx, &workflowservice.TerminateWorkflowExecutionRequest{
			Namespace: ns, WorkflowExecution: exec, FirstExecutionRunId: firstRunID, Identity: "test",
		})
		return err
	}

	const cancelID = "cancel-by-first-run"
	first, second := secondRun(cancelID)
	other := uuid.NewString()
	requireNotFoundMessage(t, "cancel of another chain", cancelRun(&commonpb.WorkflowExecution{WorkflowId: cancelID}, other), "workflow execution not found")
	requireNotFoundMessage(t, "terminate of another chain", terminateRun(&commonpb.WorkflowExecution{WorkflowId: cancelID}, other), "workflow execution not found")
	// The run ID names the closed first run: the chain's current run gets the cancel.
	if err := cancelRun(&commonpb.WorkflowExecution{WorkflowId: cancelID, RunId: first}, first); err != nil {
		t.Fatalf("cancel by the first run: %v", err)
	}
	var canceled *temporal.CanceledError
	if err := e.client.GetWorkflow(ctx, cancelID, second).Get(ctx, nil); !errors.As(err, &canceled) {
		t.Fatalf("second run's result: %v, want canceled", err)
	}
	// A cancel of a closed run succeeds and changes nothing, whatever chain it names.
	before := len(collectHistory(t, e.client, cancelID, second))
	if err := cancelRun(&commonpb.WorkflowExecution{WorkflowId: cancelID}, other); err != nil {
		t.Fatalf("cancel of a closed run: %v", err)
	}
	if err := cancelRun(&commonpb.WorkflowExecution{WorkflowId: cancelID, RunId: first}, ""); err != nil {
		t.Fatalf("cancel of the closed first run: %v", err)
	}
	if after := len(collectHistory(t, e.client, cancelID, second)); after != before {
		t.Fatalf("history of the closed run has %d events after the cancels, had %d", after, before)
	}
	requireNotFound(t, cancelRun(&commonpb.WorkflowExecution{WorkflowId: cancelID, RunId: uuid.NewString()}, ""), "cancel of an unknown run")

	const terminateID = "terminate-by-first-run"
	first, second = secondRun(terminateID)
	if err := terminateRun(&commonpb.WorkflowExecution{WorkflowId: terminateID, RunId: first}, first); err != nil {
		t.Fatalf("terminate by the first run: %v", err)
	}
	if d := describeWorkflow(t, e.client, terminateID, second); d.Status != enumspb.WORKFLOW_EXECUTION_STATUS_TERMINATED {
		t.Fatalf("second run's status %s, want terminated", d.Status)
	}
	requireNotFoundMessage(t, "terminate of a closed run", terminateRun(&commonpb.WorkflowExecution{WorkflowId: terminateID}, ""), "workflow execution already completed")
}

// TestCancelTwice sends two cancel requests: the run records one.
func TestCancelTwice(t *testing.T) {
	t.Parallel()
	e := newEnv(t, registerValidationWorkflows)
	ctx, cancel := rpcCtx(30 * time.Second)
	defer cancel()
	run := startWorkflow(t, e, client.StartWorkflowOptions{ID: "cancel-twice"}, "cancel-ignoring")
	for range 2 {
		if err := e.client.CancelWorkflow(ctx, run.GetID(), ""); err != nil {
			t.Fatalf("cancel: %v", err)
		}
	}
	if err := e.client.SignalWorkflow(ctx, run.GetID(), "", "go", nil); err != nil {
		t.Fatalf("signal: %v", err)
	}
	if err := getWorkflowResult(t, run, nil); err != nil {
		t.Fatalf("result: %v", err)
	}
	var kinds []enumspb.EventType
	for _, ev := range collectHistory(t, e.client, run.GetID(), run.GetRunID()) {
		switch ev.GetEventType() {
		case enumspb.EVENT_TYPE_WORKFLOW_EXECUTION_CANCEL_REQUESTED, enumspb.EVENT_TYPE_WORKFLOW_EXECUTION_SIGNALED:
			kinds = append(kinds, ev.GetEventType())
		}
	}
	want := []enumspb.EventType{enumspb.EVENT_TYPE_WORKFLOW_EXECUTION_CANCEL_REQUESTED, enumspb.EVENT_TYPE_WORKFLOW_EXECUTION_SIGNALED}
	if len(kinds) != len(want) || kinds[0] != want[0] || kinds[1] != want[1] {
		t.Fatalf("cancel and signal events %v, want %v", kinds, want)
	}
}

// TestResetStickyTaskQueueRefusals checks what ResetStickyTaskQueue answers
// for an execution that does not exist or has closed, as a Temporal
// server's history service does.
func TestResetStickyTaskQueueRefusals(t *testing.T) {
	t.Parallel()
	e := newEnv(t, nil)
	ws := e.client.WorkflowService()
	ctx, cancel := rpcCtx(30 * time.Second)
	defer cancel()
	reset := func(wfID, runID string) error {
		_, err := ws.ResetStickyTaskQueue(ctx, &workflowservice.ResetStickyTaskQueueRequest{
			Namespace: temporalcompat.Namespace,
			Execution: &commonpb.WorkflowExecution{WorkflowId: wfID, RunId: runID},
		})
		return err
	}
	check := func(what string, err error, want string) {
		t.Helper()
		var nf *serviceerror.NotFound
		if !errors.As(err, &nf) || nf.Error() != want {
			t.Fatalf("%s: %v (%T), want NotFound %q", what, err, err, want)
		}
	}
	check("no such workflow", reset("sticky-none", ""), `workflow not found for ID: sticky-none`)
	missing := uuid.NewString()
	check("no such run", reset("sticky-none", missing), fmt.Sprintf("workflow execution not found for workflow ID %q and run ID %q", "sticky-none", missing))

	started, err := ws.StartWorkflowExecution(ctx, startRequest("sticky-closed"))
	if err != nil {
		t.Fatalf("start: %v", err)
	}
	if err := reset("sticky-closed", ""); err != nil {
		t.Fatalf("reset an open run: %v", err)
	}
	if err := e.client.TerminateWorkflow(ctx, "sticky-closed", "", "done"); err != nil {
		t.Fatalf("terminate: %v", err)
	}
	check("closed, current run", reset("sticky-closed", ""), "workflow execution already completed")
	check("closed, by run ID", reset("sticky-closed", started.GetRunId()), "workflow execution already completed")
}
